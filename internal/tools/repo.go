package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Structured error codes used across the tools (executor codes live in
// internal/gitx). Every tool failure is a *gitx.Error so clients see a stable
// code, a message, and a retryable flag.
const (
	CodeRepoNotFound = "repo_not_found"
	CodeNotFound     = "not_found"
	CodeInvalidArg   = "invalid_argument"
	CodeAuthzDenied  = "authz_denied"
	// Write-tier error codes:
	CodeDiverged   = "diverged"    // base_sha no longer matches host HEAD
	CodeHostDirty  = "host_dirty"  // write refused: host worktree has changes
	CodePushDenied = "push_denied" // branch push rules rejected the push
	CodeTooLarge   = "too_large"   // payload over a size cap
	CodeNoRemote   = "no_remote"   // repo has no origin remote; fetch/push unavailable
)

// repoInput is embedded by every tool input that targets one repo.
type repoInput struct {
	Repo string `json:"repo" jsonschema:"Repository ID, e.g. github.com/org/app (see list_repos)"`
}

// findRepo resolves a repo ID to its discovered on-disk repo.
func (d *Deps) findRepo(id string) (repos.Repo, error) {
	r, ok := d.Scanner.Find(id)
	if !ok {
		return repos.Repo{}, toolErr(CodeRepoNotFound, fmt.Sprintf("repo %q is not discovered on this broker (check list_repos)", id))
	}
	return r, nil
}

// refPattern is the conservative allowlist for client-supplied refs: branch
// and tag names, HEAD, and hex shas, with an optional ~N / ^N suffix. It
// excludes leading dashes (option injection), colons (rev:path syntax),
// ranges, and reflog syntax.
var refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\-/]*([~^][0-9]+)?$`)

// backupNamespace is the short name of the ref namespace the broker uses
// for its own pre-operation snapshots (refs/heads/backup/...). It is
// reserved: client-supplied branch and ref names may not enter it, so
// snapshots cannot be listed, read, switched to, rewritten, deleted, or
// pushed through the tools.
const backupNamespace = "backup"

// isBackupRefName reports whether a client-supplied name falls inside the
// reserved backup namespace, accepting both the short form ("backup/x")
// and the full refname form ("refs/heads/backup/x"). The match is
// case-insensitive: on case-insensitive filesystems (Windows, macOS) a
// differently-cased name could collide with the broker's snapshot refs.
func isBackupRefName(name string) bool {
	n := strings.TrimPrefix(strings.ToLower(name), "refs/heads/")
	return n == backupNamespace || strings.HasPrefix(n, backupNamespace+"/")
}

// validateRef checks a client-supplied ref against the allowlist. Args are
// passed to git directly (no shell), but a ref starting with "-" would still
// be parsed as a git option, so the pattern is the guard.
func validateRef(ref string) error {
	if ref == "" {
		return toolErr(CodeInvalidArg, "ref must not be empty")
	}
	if len(ref) > 200 {
		return toolErr(CodeInvalidArg, "ref is too long (max 200 characters)")
	}
	if strings.Contains(ref, "..") {
		return toolErr(CodeInvalidArg, fmt.Sprintf("invalid ref %q: ranges (a..b) are not accepted", ref))
	}
	if isBackupRefName(ref) {
		return toolErr(CodeInvalidArg, fmt.Sprintf("invalid ref %q: the %q namespace is reserved for broker-internal snapshots", ref, backupNamespace))
	}
	if !refPattern.MatchString(ref) {
		return toolErr(CodeInvalidArg, fmt.Sprintf("invalid ref %q: use a branch name, tag, HEAD, or hex sha (optionally with ~N or ^N)", ref))
	}
	return nil
}

// validateRepoPath checks a client-supplied repo-relative file path: relative,
// no traversal, no .git internals, no pathspec magic, no backslashes or
// colons (ambiguous on Windows and in rev:path syntax).
func validateRepoPath(p string) error {
	if p == "" {
		return toolErr(CodeInvalidArg, "path must not be empty")
	}
	if len(p) > 1024 {
		return toolErr(CodeInvalidArg, "path is too long (max 1024 characters)")
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || regexp.MustCompile(`^[A-Za-z]:`).MatchString(p) {
		return toolErr(CodeInvalidArg, fmt.Sprintf("path %q must be repo-relative", p))
	}
	if strings.ContainsAny(p, `\:`) {
		return toolErr(CodeInvalidArg, fmt.Sprintf("path %q must not contain backslashes or colons", p))
	}
	for _, seg := range strings.Split(p, "/") {
		switch {
		case seg == "", seg == ".":
			return toolErr(CodeInvalidArg, fmt.Sprintf("path %q contains an empty or '.' segment", p))
		case seg == "..":
			return toolErr(CodeInvalidArg, fmt.Sprintf("path %q contains '..' traversal", p))
		case strings.EqualFold(seg, ".git"):
			return toolErr(CodeInvalidArg, fmt.Sprintf("path %q touches .git internals", p))
		}
	}
	return nil
}

// validateWritePath checks a client-supplied repo-relative path on a write
// path (patches, archive imports): everything validateRepoPath checks, plus
// .gitmodules — it configures submodule URLs and update commands, and a
// submitted change must never create or modify it. Read paths (show_file,
// diff) use validateRepoPath only, so an operator-managed .gitmodules stays
// readable and exportable.
func validateWritePath(p string) error {
	if err := validateRepoPath(p); err != nil {
		return err
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.EqualFold(seg, ".gitmodules") {
			return toolErr(CodeInvalidArg, fmt.Sprintf("path %q touches .gitmodules (submodule configuration)", p))
		}
	}
	return nil
}

// git runs a git command in the repo with the default timeout, redacting
// credentials from any stderr that reaches clients or logs.
func (d *Deps) git(ctx context.Context, repo repos.Repo, args ...string) (gitx.Result, error) {
	return d.gitTimeout(ctx, repo, d.Git.Timeout, args...)
}

// gitTimeout is git with an explicit timeout.
func (d *Deps) gitTimeout(ctx context.Context, repo repos.Repo, timeout time.Duration, args ...string) (gitx.Result, error) {
	return d.runGit(ctx, repo, timeout, nil, args...)
}

// gitStdin runs a git command with input fed to stdin (git apply,
// git update-ref --stdin). The input must be broker-validated content.
func (d *Deps) gitStdin(ctx context.Context, repo repos.Repo, input []byte, args ...string) (gitx.Result, error) {
	return d.runGit(ctx, repo, d.Git.Timeout, input, args...)
}

// gitCaptureLimit runs a git command capturing at most limit bytes of
// stdout (Truncated reports overflow). Use when the output size is unknown
// but bounded by the caller's own cap, so a huge output never buffers
// fully in memory.
func (d *Deps) gitCaptureLimit(ctx context.Context, repo repos.Repo, limit int64, args ...string) (gitx.Result, error) {
	if d.Git == nil {
		return gitx.Result{}, toolErr(gitx.CodeGitError, "git executor is not configured")
	}
	res, err := d.Git.GitCaptureLimit(ctx, repo.Path, d.Git.Timeout, limit, args...)
	res.Stderr = gitx.RedactURLs(res.Stderr)
	return res, err
}

// toolErr builds a message-only tool error through gitx.NewError — the only
// construction path — so every client-bound error is URL-userinfo-redacted
// at construction (threat model G8). Errors that carry git stderr use
// gitx.NewError directly with the stderr argument.
func toolErr(code, message string) *gitx.Error {
	return gitx.NewError(code, message, "", false)
}

// runGit is the shared git invocation path: nil executor check, execution,
// and URL redaction of anything that reaches clients or the audit log.
func (d *Deps) runGit(ctx context.Context, repo repos.Repo, timeout time.Duration, stdin []byte, args ...string) (gitx.Result, error) {
	if d.Git == nil {
		return gitx.Result{}, toolErr(gitx.CodeGitError, "git executor is not configured")
	}
	var res gitx.Result
	var err error
	if stdin != nil {
		res, err = d.Git.GitStdinTimeout(ctx, repo.Path, timeout, stdin, args...)
	} else {
		res, err = d.Git.GitTimeout(ctx, repo.Path, timeout, args...)
	}
	res.Stderr = gitx.RedactURLs(res.Stderr)
	return res, err
}

// disarmArgs prepends the -c options that keep broker-driven mutations from
// executing anything operator- or clone-side: hooks (core.hooksPath points at
// an empty broker-owned directory) and fsmonitor. Append the subcommand and
// its arguments after these.
func (d *Deps) disarmArgs(args ...string) []string {
	if d.Git == nil || d.Git.NoHooksDir == "" {
		return args
	}
	out := []string{
		"-c", "core.hooksPath=" + d.Git.NoHooksDir,
		"-c", "core.fsmonitor=false",
	}
	return append(out, args...)
}

// localConfig reads one repo-local config value (git config --local --get).
// git exits non-zero when the key is unset; callers treat any error as
// "unset" (same pattern as the init wizard's optional config reads).
func (d *Deps) localConfig(ctx context.Context, repo repos.Repo, key string) (string, error) {
	r, err := d.git(ctx, repo, "config", "--local", "--get", key)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(r.Stdout), nil
}

// auditEvent logs one operator-only audit event. Nil-safe: incomplete Deps
// fixtures may have no auditor.
func (d *Deps) auditEvent(tokenID, repoID, tool, status string, params map[string]any) {
	if d.Audit == nil {
		return
	}
	d.Audit.Log(audit.Event{Token: tokenID, Repo: repoID, Tool: tool, Status: status, Params: params})
}

// branchUpstreamConfigPresence reports whether the branch's upstream tracking
// keys (branch.<name>.remote, branch.<name>.merge) are present in the config
// git actually reads — all scopes, like @{upstream} resolution, not just the
// repo-local file. The last return value is false when the config could not
// be read at all; callers must then treat the state as unknown and not act
// (ADR 0024: act only when 100% confident). Presence matches the exact key
// (bare line, "key=" or "key " prefix), so branch names containing '=' cannot
// collide with another key's line.
func (d *Deps) branchUpstreamConfigPresence(ctx context.Context, repo repos.Repo, branch string) (remotePresent, mergePresent, ok bool) {
	res, err := d.git(ctx, repo, "config", "--list")
	if err != nil {
		return false, false, false
	}
	has := func(key string) bool {
		for _, line := range strings.Split(res.Stdout, "\n") {
			line = strings.TrimRight(line, "\r")
			if line == key || strings.HasPrefix(line, key+"=") || strings.HasPrefix(line, key+" ") {
				return true
			}
		}
		return false
	}
	return has("branch." + branch + ".remote"), has("branch." + branch + ".merge"), true
}

// identityArgs returns the -c user.name / user.email pins for a commit in
// repo. Resolution is per field and git-native: a field the repo sets
// locally (e.g. via the set_repo_identity tool) wins and is left to git; a
// field the repo does not set is pinned to the configured host identity
// (the config host_identity fallback). Callers resolve once per mutating
// operation, under the repo lock, so an identity change cannot interleave
// with a commit batch.
func (d *Deps) identityArgs(ctx context.Context, repo repos.Repo) []string {
	var args []string
	if name, err := d.localConfig(ctx, repo, "user.name"); err != nil || name == "" {
		args = append(args, "-c", "user.name="+d.AuthorName)
	}
	if email, err := d.localConfig(ctx, repo, "user.email"); err != nil || email == "" {
		args = append(args, "-c", "user.email="+d.AuthorEmail)
	}
	return args
}

// lock acquires the per-repo mutex; a nil Locker (incomplete Deps, e.g. old
// fixtures) degrades to a no-op instead of panicking.
func (d *Deps) lock(repoID string) func() {
	if d.Locks == nil {
		return func() {}
	}
	return d.Locks.Lock(repoID)
}

// hexSHAPattern matches a full commit sha (sha1 or sha256 repos).
var hexSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}([0-9a-fA-F]{24})?$`)

// validateHexSHA checks a client-supplied commit sha.
func validateHexSHA(sha, what string) error {
	if !hexSHAPattern.MatchString(sha) {
		return toolErr(CodeInvalidArg, fmt.Sprintf("%s must be a full hex commit sha (40 or 64 characters), got %q", what, sha))
	}
	return nil
}

// requireClean refuses a write operation when the host worktree has any
// modified, staged, or untracked paths. Write tools require a clean tree so
// that checkouts are safe and rollbacks restore the exact prior state.
func (d *Deps) requireClean(ctx context.Context, repo repos.Repo) error {
	res, err := d.git(ctx, repo, "status", "--porcelain")
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.Stdout) != "" {
		return toolErr(CodeHostDirty, "host working tree is not clean; write operations are refused until the host tree is clean")
	}
	return nil
}

// checkBranchName validates a client-supplied branch name with git's own
// validator (git check-ref-format --branch), plus broker-specific rules:
// no leading dash (option injection before git even sees it) and no
// sha-looking names (ambiguous with commit shas in rev-parse).
func (d *Deps) checkBranchName(ctx context.Context, repo repos.Repo, name string) error {
	if name == "" {
		return toolErr(CodeInvalidArg, "branch must not be empty")
	}
	if len(name) > 200 {
		return toolErr(CodeInvalidArg, "branch name is too long (max 200 characters)")
	}
	if strings.HasPrefix(name, "-") {
		return toolErr(CodeInvalidArg, fmt.Sprintf("invalid branch name %q: must not start with '-'", name))
	}
	if hexSHAPattern.MatchString(name) {
		return toolErr(CodeInvalidArg, fmt.Sprintf("invalid branch name %q: looks like a commit sha", name))
	}
	if isBackupRefName(name) {
		return toolErr(CodeInvalidArg, fmt.Sprintf("invalid branch name %q: the %q namespace is reserved for broker-internal snapshots", name, backupNamespace))
	}
	if _, err := d.git(ctx, repo, "check-ref-format", "--branch", name); err != nil {
		return toolErr(CodeInvalidArg, fmt.Sprintf("invalid branch name %q", name))
	}
	return nil
}

// currentBranch returns the short name of the checked-out branch, or ""
// when HEAD is detached or unborn-detached.
func (d *Deps) currentBranch(ctx context.Context, repo repos.Repo) string {
	res, err := d.git(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return trimLine(res.Stdout)
}

// resolveBranch returns the commit sha of refs/heads/branch, or a not_found
// error when the branch does not exist on the host. Infrastructure failures
// (timeouts, cancellation) are propagated as-is so callers can distinguish
// "branch absent" from "could not check".
func (d *Deps) resolveBranch(ctx context.Context, repo repos.Repo, branch string) (string, error) {
	res, err := d.git(ctx, repo, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		var gerr *gitx.Error
		if errors.As(err, &gerr) && (gerr.Code() == gitx.CodeTimeout || gerr.Code() == gitx.CodeCancelled) {
			return "", err
		}
		return "", gitx.NewError(CodeNotFound, fmt.Sprintf("branch %q does not exist on the host", branch), res.Stderr, false)
	}
	return trimLine(res.Stdout), nil
}

// treeSHAOf returns the tree sha of a commit-ish (already validated ref or
// sha). Fully qualified refs are used by callers so branch names can never
// be confused with shas.
func (d *Deps) treeSHAOf(ctx context.Context, repo repos.Repo, commitish string) (string, error) {
	res, err := d.git(ctx, repo, "rev-parse", "--verify", commitish+"^{tree}")
	if err != nil {
		return "", err
	}
	return trimLine(res.Stdout), nil
}

// checkIgnoredOverwrite refuses a checkout that would silently overwrite
// ignored files. git itself protects untracked non-ignored files, but files
// matched by .gitignore are overwritten without warning when a checkout
// brings a tracked file to the same path. The guard intersects the ignored
// paths present in the worktree with the paths that differ between HEAD and
// the checkout target. targetRev must be an already-validated ref or sha.
func (d *Deps) checkIgnoredOverwrite(ctx context.Context, repo repos.Repo, targetRev string) error {
	dres, err := d.git(ctx, repo, "diff", "--name-only", "-z", "HEAD", targetRev, "--")
	if err != nil {
		// Unborn HEAD (empty repo): no tracked files exist yet, so a
		// checkout cannot overwrite anything.
		return nil
	}
	changing := make(map[string]bool)
	for _, p := range strings.Split(dres.Stdout, "\x00") {
		if p != "" {
			changing[p] = true
		}
	}
	if len(changing) == 0 {
		return nil
	}
	sres, err := d.git(ctx, repo, "status", "--porcelain", "-z", "--ignored")
	if err != nil {
		return err
	}
	var hits []string
	for _, rec := range strings.Split(sres.Stdout, "\x00") {
		if !strings.HasPrefix(rec, "!! ") {
			continue
		}
		p := rec[len("!! "):]
		if changing[p] {
			hits = append(hits, p)
			continue
		}
		// Ignored directories are listed with a trailing slash.
		if strings.HasSuffix(p, "/") {
			for c := range changing {
				if strings.HasPrefix(c, p) {
					hits = append(hits, c)
					break
				}
			}
		}
	}
	if len(hits) > 0 {
		sort.Strings(hits)
		return toolErr(CodeHostDirty, fmt.Sprintf("checkout would overwrite %d ignored file(s) (e.g. %q); move or remove them first", len(hits), hits[0]))
	}
	return nil
}
