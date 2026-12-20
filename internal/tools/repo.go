package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Structured error codes used across the read tools (executor codes live in
// internal/gitx). Every tool failure is a *gitx.Error so clients see a stable
// code, a message, and a retryable flag.
const (
	CodeRepoNotFound = "repo_not_found"
	CodeNotFound     = "not_found"
	CodeInvalidArg   = "invalid_argument"
	CodeAuthzDenied  = "authz_denied"
)

// repoInput is embedded by every tool input that targets one repo.
type repoInput struct {
	Repo string `json:"repo" jsonschema:"Repository ID, e.g. org/app (see list_repos)"`
}

// findRepo resolves a repo ID to its discovered on-disk repo.
func (d *Deps) findRepo(id string) (repos.Repo, error) {
	r, ok := d.Scanner.Find(id)
	if !ok {
		return repos.Repo{}, &gitx.Error{
			Code:    CodeRepoNotFound,
			Message: fmt.Sprintf("repo %q is not discovered on this broker (check list_repos)", id),
		}
	}
	return r, nil
}

// refPattern is the conservative allowlist for client-supplied refs: branch
// and tag names, HEAD, and hex shas, with an optional ~N / ^N suffix. It
// excludes leading dashes (option injection), colons (rev:path syntax),
// ranges, and reflog syntax.
var refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\-/]*([~^][0-9]+)?$`)

// validateRef checks a client-supplied ref against the allowlist. Args are
// passed to git directly (no shell), but a ref starting with "-" would still
// be parsed as a git option, so the pattern is the guard.
func validateRef(ref string) error {
	if ref == "" {
		return &gitx.Error{Code: CodeInvalidArg, Message: "ref must not be empty"}
	}
	if len(ref) > 200 {
		return &gitx.Error{Code: CodeInvalidArg, Message: "ref is too long (max 200 characters)"}
	}
	if strings.Contains(ref, "..") {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("invalid ref %q: ranges (a..b) are not accepted", ref)}
	}
	if !refPattern.MatchString(ref) {
		return &gitx.Error{
			Code:    CodeInvalidArg,
			Message: fmt.Sprintf("invalid ref %q: use a branch name, tag, HEAD, or hex sha (optionally with ~N or ^N)", ref),
		}
	}
	return nil
}

// validateRepoPath checks a client-supplied repo-relative file path: relative,
// no traversal, no .git internals, no pathspec magic, no backslashes or
// colons (ambiguous on Windows and in rev:path syntax).
func validateRepoPath(p string) error {
	if p == "" {
		return &gitx.Error{Code: CodeInvalidArg, Message: "path must not be empty"}
	}
	if len(p) > 1024 {
		return &gitx.Error{Code: CodeInvalidArg, Message: "path is too long (max 1024 characters)"}
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || regexp.MustCompile(`^[A-Za-z]:`).MatchString(p) {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("path %q must be repo-relative", p)}
	}
	if strings.ContainsAny(p, `\:`) {
		return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("path %q must not contain backslashes or colons", p)}
	}
	for _, seg := range strings.Split(p, "/") {
		switch {
		case seg == "", seg == ".":
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("path %q contains an empty or '.' segment", p)}
		case seg == "..":
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("path %q contains '..' traversal", p)}
		case strings.EqualFold(seg, ".git"):
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("path %q touches .git internals", p)}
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
	if d.Git == nil {
		return gitx.Result{}, &gitx.Error{Code: gitx.CodeGitError, Message: "git executor is not configured"}
	}
	res, err := d.Git.GitTimeout(ctx, repo.Path, timeout, args...)
	res.Stderr = gitx.RedactURLs(res.Stderr)
	if err != nil {
		var gerr *gitx.Error
		if errors.As(err, &gerr) {
			cpy := *gerr
			cpy.Stderr = gitx.RedactURLs(gerr.Stderr)
			err = &cpy
		}
	}
	return res, err
}

// lock acquires the per-repo mutex; a nil Locker (incomplete Deps, e.g. old
// fixtures) degrades to a no-op instead of panicking.
func (d *Deps) lock(repoID string) func() {
	if d.Locks == nil {
		return func() {}
	}
	return d.Locks.Lock(repoID)
}
