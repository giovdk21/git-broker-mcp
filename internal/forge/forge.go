// Package forge routes merge-tier and forge-read operations to the host's
// forge CLIs: gh for GitHub repos, glab for GitLab repos. Routing is a
// host-side decision derived from the clone's origin URL (internal/repos) —
// clients never supply forge coordinates.
//
// Security properties (inherited from internal/gitx, plus):
//   - Direct argv via the gitx executor: no shell, isolated whitelist
//     environment, null stdin, timeouts, process-tree kill on cancellation.
//   - The environment grows only by deliberate per-CLI additions: the CLI's
//     credential config dir (GH_CONFIG_DIR / GLAB_CONFIG_DIR), prompt
//     suppression (GH_PROMPT_DISABLED / GLAB_NO_PROMPT), and the origin host
//     (GH_HOST / GITLAB_HOST) so self-hosted forges resolve deterministically.
//   - Binary resolution is lazy per CLI (a broker with only GitLab repos
//     starts fine without gh installed) and cached, including failures.
//   - Auth preflight (gh/glab auth status) runs once per CLI+host and caches
//     the success; failures are not cached, so an operator who fixes the host
//     auth needs no broker restart. A tool call never hangs on an auth
//     prompt: stdin is the null device and prompt variables are disabled.
//   - Forge-side permission failures (the host credential lacks the scope
//     for the operation, e.g. a key that can read the repo but not CI
//     status) are detected from CLI output and returned as CodeDenied,
//     distinct from broker-side ACL denials.
//   - stderr is URL-redacted before it reaches clients or the audit log;
//     command environments are never logged.
package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Structured error codes for forge operations. Tools propagate them as-is;
// they are distinct from the broker-side codes in internal/tools.
const (
	// CodeUnsupported: the repo has no GitHub/GitLab forge (git-only).
	CodeUnsupported = "forge_not_supported"
	// CodeAuth: the host CLI is not authenticated (preflight failed, or a
	// call came back 401 — the credential expired or was revoked).
	CodeAuth = "forge_auth"
	// CodeDenied: the forge refused the operation — the host credential
	// lacks the required scope/permission on the forge side (403). The
	// broker ACL already passed; the operator must widen the forge-side
	// credential's scopes.
	CodeDenied = "forge_denied"
	// CodeError: any other forge CLI failure.
	CodeError = "forge_error"
)

// CLI identifies a forge command-line client.
type CLI string

const (
	CLIGH   CLI = "gh"
	CLIGLab CLI = "glab"
)

// CLIFor maps a repo's forge classification to its CLI. ok is false for
// ForgeNone (git-only repos): forge tools refuse those with CodeUnsupported.
func CLIFor(f repos.Forge) (CLI, bool) {
	switch f {
	case repos.ForgeGitHub:
		return CLIGH, true
	case repos.ForgeGitLab:
		return CLIGLab, true
	default:
		return "", false
	}
}

// Kind returns the forge's name for the reviewable artifact: "pr" on
// GitHub, "mr" on GitLab.
func Kind(cli CLI) string {
	if cli == CLIGLab {
		return "mr"
	}
	return "pr"
}

// Options configures an Executor.
type Options struct {
	// Gitx is the hardened subprocess executor whose isolation and timeout
	// machinery the forge CLIs reuse. Required.
	Gitx *gitx.Executor
	// GHPath / GLABPath override the CLI binary paths (must be absolute).
	// Empty means PATH lookup on first use.
	GHPath   string
	GLABPath string
	// GHConfigDir / GLABConfigDir point the CLIs at their host credential
	// configuration (gh: hosts.yml; glab: config.yml) so the broker inherits
	// the host CLI's existing auth. Empty means the broker user's standard
	// per-CLI config directory under os.UserConfigDir. Overrides must be
	// absolute.
	GHConfigDir   string
	GLABConfigDir string
	// Timeout is the per-command timeout (<= 0 means 60s).
	Timeout time.Duration
}

// DefaultTimeout is the forge CLI per-command timeout when unconfigured.
const DefaultTimeout = 60 * time.Second

// Executor runs gh/glab commands with the hardening described in the package
// doc. Construct one per broker process; it is safe for concurrent use.
type Executor struct {
	gitx    *gitx.Executor
	timeout time.Duration

	ghPath, glabPath           string
	ghConfigDir, glabConfigDir string

	mu     sync.Mutex
	paths  map[CLI]cliResolution // lazy binary resolution cache (incl. errors)
	authed map[string]bool       // preflight success cache, key cli + "@" + host
}

type cliResolution struct {
	path string
	err  error
}

// New builds an Executor. It never fails for missing CLIs — resolution is
// lazy — so a broker without gh installed still serves GitLab repos.
func New(opts Options) (*Executor, error) {
	if opts.Gitx == nil {
		return nil, fmt.Errorf("forge: gitx executor is required")
	}
	for name, p := range map[string]string{
		"gh_binary": opts.GHPath, "glab_binary": opts.GLABPath,
		"gh_config_dir": opts.GHConfigDir, "glab_config_dir": opts.GLABConfigDir,
	} {
		if p != "" && !filepath.IsAbs(p) {
			return nil, fmt.Errorf("forge: %s %q must be an absolute path", name, p)
		}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Executor{
		gitx:          opts.Gitx,
		timeout:       timeout,
		ghPath:        opts.GHPath,
		glabPath:      opts.GLABPath,
		ghConfigDir:   opts.GHConfigDir,
		glabConfigDir: opts.GLABConfigDir,
		paths:         map[CLI]cliResolution{},
		authed:        map[string]bool{},
	}, nil
}

// resolve returns the CLI binary path, resolving and caching on first use.
// A missing binary is a structured binary_not_found error naming the config
// key that fixes it.
func (e *Executor) resolve(cli CLI) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r, ok := e.paths[cli]; ok {
		return r.path, r.err
	}
	var configured, configKey string
	switch cli {
	case CLIGH:
		configured, configKey = e.ghPath, "forge.gh_binary"
	case CLIGLab:
		configured, configKey = e.glabPath, "forge.glab_binary"
	default:
		return "", gitx.NewError(CodeError, fmt.Sprintf("unknown forge CLI %q", cli), "", false)
	}
	path, err := gitx.ResolveBinary(configured, string(cli))
	if err != nil {
		var gerr *gitx.Error
		if errors.As(err, &gerr) && gerr.Code() == gitx.CodeBinaryNotFound {
			err = gitx.NewError(gitx.CodeBinaryNotFound, fmt.Sprintf("%s binary not found; install it on the host PATH or set %s in the config to an absolute path", cli, configKey), "", false)
		}
	}
	e.paths[cli] = cliResolution{path: path, err: err}
	return path, err
}

// Binary returns the resolved CLI binary path (configured forge.*_binary
// override, else PATH lookup), with the same caching as resolve — including
// cached failures, so availability is a startup-time snapshot: installing a
// CLI while the broker runs requires a restart to be picked up.
func (e *Executor) Binary(cli CLI) (string, error) {
	return e.resolve(cli)
}

// Available reports whether the CLI binary is discovered on this host
// (configured override or PATH lookup). The broker advertises this per repo
// in list_repos (forge_cli_available) so clients know whether the merge
// tier can work for a repo of the matching forge before calling it. Binary
// presence only — credential auth is still verified per call (preflight).
func (e *Executor) Available(cli CLI) bool {
	_, err := e.resolve(cli)
	return err == nil
}

// configDir returns the CLI's credential config directory: the configured
// override, else the broker user's standard per-CLI directory so the host's
// existing CLI auth is inherited.
func (e *Executor) configDir(cli CLI) (string, error) {
	var override, sub, configKey string
	switch cli {
	case CLIGH:
		override, sub, configKey = e.ghConfigDir, "gh", "forge.gh_config_dir"
	case CLIGLab:
		override, sub, configKey = e.glabConfigDir, "glab-cli", "forge.glab_config_dir"
	default:
		return "", gitx.NewError(CodeError, fmt.Sprintf("unknown forge CLI %q", cli), "", false)
	}
	if override != "" {
		return override, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", gitx.NewError(CodeError, fmt.Sprintf("cannot determine the user config dir for %s auth: %v (set %s to a provisioned config dir)", cli, err, configKey), "", false)
	}
	return filepath.Join(dir, sub), nil
}

// extraEnv builds the deliberate environment additions for one CLI
// invocation: credential config dir, non-interactive prompt suppression, and
// the origin host so self-hosted forges resolve deterministically.
func (e *Executor) extraEnv(cli CLI, host string) ([]string, error) {
	dir, err := e.configDir(cli)
	if err != nil {
		return nil, err
	}
	var env []string
	switch cli {
	case CLIGH:
		env = append(env, "GH_CONFIG_DIR="+dir, "GH_PROMPT_DISABLED=1")
		if host != "" {
			env = append(env, "GH_HOST="+host)
		}
	case CLIGLab:
		env = append(env, "GLAB_CONFIG_DIR="+dir, "GLAB_NO_PROMPT=1")
		if host != "" {
			env = append(env, "GITLAB_HOST="+host)
		}
	}
	return env, nil
}

// permissionPhrases are lowercased substrings in CLI output that indicate
// the forge refused the operation because the host credential lacks the
// required scope — as opposed to a broker-side ACL denial or a plain error.
// Both CLIs surface the forge's HTTP status in their error text.
var permissionPhrases = []string{
	"resource not accessible",
	"not accessible by integration",
	"insufficient_scope",
	"insufficient scopes",
	"forbidden",
	"permission denied",
	"not permitted",
}

// authPhrases indicate the credential itself was rejected (401) — expired,
// revoked, or wrong — which preflight may have missed if it cached an
// earlier success.
var authPhrases = []string{
	"bad credentials",
	"unauthorized",
}

// HTTP status codes are matched as whole words so a "403" or "401" embedded
// in a sha or other identifier does not trigger a misclassification.
var (
	permissionStatusRE = regexp.MustCompile(`\b403\b`)
	authStatusRE       = regexp.MustCompile(`\b401\b`)
)

func containsAny(haystack string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

// commandDescriptor returns a short description of the CLI invocation for
// error messages: the CLI name plus its leading subcommand words (e.g.
// "gh pr comment"). Flag values and trailing positional arguments — which
// can carry client-supplied comment/PR bodies — are never included, so the
// message is safe to return to clients and write to the audit log.
func commandDescriptor(cli CLI, args []string) string {
	parts := []string{string(cli)}
	for _, a := range args {
		if strings.HasPrefix(a, "-") || len(parts) >= 3 {
			break
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}

// classifyFailure maps a failed CLI run to a structured error code,
// distinguishing forge-side permission denials (CodeDenied) and credential
// rejections (CodeAuth) from plain failures (CodeError).
func classifyFailure(cli CLI, args []string, res gitx.Result, runErr error) error {
	var gerr *gitx.Error
	code := CodeError
	msg := ""
	if errors.As(runErr, &gerr) {
		switch gerr.Code() {
		case gitx.CodeTimeout, gitx.CodeCancelled, gitx.CodeBinaryNotFound:
			return runErr // infrastructure errors propagate unchanged
		}
		msg = gerr.Message()
	}
	haystack := strings.ToLower(res.Stdout + "\n" + res.Stderr + "\n" + msg)
	switch {
	case permissionStatusRE.MatchString(haystack) || containsAny(haystack, permissionPhrases):
		code = CodeDenied
	case authStatusRE.MatchString(haystack) || containsAny(haystack, authPhrases):
		code = CodeAuth
	}
	switch code {
	case CodeDenied:
		return gitx.NewError(CodeDenied, fmt.Sprintf("the forge refused `%s`: the host %s credential lacks the required scope or permission on the forge side (the broker ACL check passed). Ask the operator to widen the credential's scopes/permissions on %s", commandDescriptor(cli, args), cli, cli), res.Stderr, false)
	case CodeAuth:
		return gitx.NewError(CodeAuth, fmt.Sprintf("the host %s credential was rejected by the forge (expired or revoked?): re-run `%s auth login` on the broker host", cli, cli), res.Stderr, false)
	default:
		// Plain CLI failure: re-code git_error (the executor's generic
		// non-zero-exit code) as forge_error so clients can distinguish
		// forge failures from git failures.
		var gerr2 *gitx.Error
		if errors.As(runErr, &gerr2) && gerr2.Code() == gitx.CodeGitError {
			// Re-code through the constructor — the only construction
			// path — preserving the redacted message/stderr (G8).
			return gitx.NewError(CodeError, gerr2.Message(), gerr2.Stderr(), gerr2.Retryable())
		}
		return runErr
	}
}

// runRaw executes one CLI command for the repo: binary resolution,
// environment construction, execution, URL redaction, and failure
// classification. No preflight and no -R selector — used by preflight itself
// and by Run.
func (e *Executor) runRaw(ctx context.Context, repo repos.Repo, cli CLI, args ...string) (gitx.Result, error) {
	path, err := e.resolve(cli)
	if err != nil {
		return gitx.Result{}, err
	}
	env, err := e.extraEnv(cli, repo.Host)
	if err != nil {
		return gitx.Result{}, err
	}
	res, err := e.gitx.RunExternal(ctx, repo.Path, e.timeout, path, env, args...)
	res.Stderr = gitx.RedactURLs(res.Stderr)
	if err != nil {
		// No copy-and-redaction here: the executor redacts stderr at
		// capture and at construction (gitx.NewError); classifyFailure
		// reads it server-side only.
		return res, classifyFailure(cli, args, res, err)
	}
	return res, nil
}

// preflight runs the CLI's auth status check once per CLI+host and caches
// the success. A failure is not cached: after the operator fixes the host
// auth, the next tool call succeeds without a broker restart.
func (e *Executor) preflight(ctx context.Context, repo repos.Repo, cli CLI) error {
	key := string(cli) + "@" + repo.Host
	e.mu.Lock()
	ok := e.authed[key]
	e.mu.Unlock()
	if ok {
		return nil
	}
	args := []string{"auth", "status"}
	if repo.Host != "" {
		// Both CLIs accept --hostname (gh auth status --hostname,
		// glab auth status --hostname), so the preflight checks the
		// origin host rather than whichever instance is the CLI default.
		args = append(args, "--hostname", repo.Host)
	}
	if _, err := e.runRaw(ctx, repo, cli, args...); err != nil {
		var gerr *gitx.Error
		if errors.As(err, &gerr) && (gerr.Code() == gitx.CodeTimeout || gerr.Code() == gitx.CodeCancelled || gerr.Code() == gitx.CodeBinaryNotFound) {
			return err // infrastructure problems are not auth problems
		}
		return gitx.NewError(CodeAuth, fmt.Sprintf("host %s CLI is not authenticated for %s: run `%s auth login` on the broker host (or point forge.%s_config_dir at a provisioned config dir), then retry", cli, repo.Host, cli, cli), "", false)
	}
	e.mu.Lock()
	e.authed[key] = true
	e.mu.Unlock()
	return nil
}

// AuthStatus runs the CLI's auth status check for repo's origin host and
// reports whether the host credential is currently accepted. Unlike the Run
// preflight it neither consults nor populates the success cache: a
// diagnostic must reflect the host's current state, not an earlier success
// (the doctor tool re-checks after the operator fixes auth). Read-only.
func (e *Executor) AuthStatus(ctx context.Context, repo repos.Repo, cli CLI) error {
	args := []string{"auth", "status"}
	if repo.Host != "" {
		// Same host pinning as the preflight: check the origin host
		// rather than whichever instance is the CLI default.
		args = append(args, "--hostname", repo.Host)
	}
	_, err := e.runRaw(ctx, repo, cli, args...)
	return err
}

// Run executes one forge CLI command targeting repo. The repo selector
// (-R <repo slug>, appended so it works as either a persistent or subcommand
// flag on both CLIs) and the host (GH_HOST / GITLAB_HOST) are derived from
// the clone's origin host-side; clients never supply forge coordinates.
// The auth preflight runs first (cached per CLI+host).
func (e *Executor) Run(ctx context.Context, repo repos.Repo, cli CLI, args ...string) (gitx.Result, error) {
	if repo.Slug == "" {
		// Refuse before the auth preflight: a repo without a parseable
		// origin has no forge coordinates to spend credentials against.
		return gitx.Result{}, gitx.NewError(CodeError, "repo has no origin slug; forge commands need a parseable origin", "", false)
	}
	if err := e.preflight(ctx, repo, cli); err != nil {
		return gitx.Result{}, err
	}
	full := make([]string, 0, len(args)+2)
	full = append(full, args...)
	full = append(full, "-R", repo.Slug)
	return e.runRaw(ctx, repo, cli, full...)
}

// RunAPI executes a raw forge API call through the CLI's api command
// (gh api / glab api). The endpoint is fully rendered by the caller —
// broker-constructed, never client-supplied raw: for gh it is an API path
// like "repos/owner/repo/..." (the host travels via --hostname), for glab a
// path like "projects/<url-escaped-full-path>/..." (the host travels via
// GITLAB_HOST). Used for operations without a dedicated CLI subcommand
// (review threads, commit statuses, discussions). extraArgs are appended
// verbatim after the endpoint (e.g. "-f", "key=value" pairs; "-F" for typed
// GraphQL variables on gh).
func (e *Executor) RunAPI(ctx context.Context, repo repos.Repo, cli CLI, method, endpoint string, extraArgs ...string) (gitx.Result, error) {
	if err := e.preflight(ctx, repo, cli); err != nil {
		return gitx.Result{}, err
	}
	var args []string
	switch cli {
	case CLIGH:
		args = []string{"api"}
		if repo.Host != "" {
			args = append(args, "--hostname", repo.Host)
		}
		if method != "" && method != "GET" {
			args = append(args, "-X", method)
		}
		args = append(args, endpoint)
		args = append(args, extraArgs...)
	case CLIGLab:
		args = []string{"api"}
		if method != "" && method != "GET" {
			args = append(args, "-X", method)
		}
		args = append(args, endpoint)
		args = append(args, extraArgs...)
	default:
		return gitx.Result{}, gitx.NewError(CodeError, fmt.Sprintf("unknown forge CLI %q", cli), "", false)
	}
	return e.runRaw(ctx, repo, cli, args...)
}
