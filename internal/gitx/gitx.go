// Package gitx is the hardened subprocess executor for git (and later gh /
// glab). Every repo operation in the broker flows through here.
//
// Security properties:
//   - Direct argv via os/exec, never a shell: metacharacters in arguments are
//     treated literally.
//   - Isolated environment: a whitelist (PATH, broker-owned HOME, non-
//     interactive git settings, LC_ALL=C), never the server's full
//     environment. The whitelist grows only by deliberate, reviewed
//     additions (e.g. a GH_CONFIG_DIR for gh auth) — never by inheriting
//     everything.
//   - Non-interactive: GIT_TERMINAL_PROMPT=0, askpass helpers pointed at a
//     no-op script that exits 1 (fail closed), ssh BatchMode via
//     GIT_SSH_COMMAND.
//   - Explicit binary resolution: configured absolute path wins, else
//     LookPath; .exe-aware on Windows; clear error when missing.
//   - Context timeout on every command; on timeout or cancellation the whole
//     process tree is killed (git spawns ssh, helpers, hooks), and a non-zero
//     exit becomes a structured *Error.
//   - stdin is the null device by default (git must never read it); the
//     explicit GitStdin/GitStdinTimeout methods feed broker-controlled input
//     (validated patches, update-ref transactions) to commands that need it.
//   - Command environments are never logged (they may hold credentials).
//
// Error is also the broker-wide structured error type: tools use it for
// repo_not_found, invalid_argument, throttled, etc., so every tool failure
// carries a stable code, a message, and a retryable flag.
package gitx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Structured error codes. Tools add their own (repo_not_found,
// invalid_argument, not_found, throttled, authz_denied) using the same type.
const (
	CodeTimeout        = "timeout"
	CodeCancelled      = "cancelled"
	CodeGitError       = "git_error"
	CodeBinaryNotFound = "binary_not_found"
)

// Error is a structured tool/executor failure: stable code, human message,
// retryable hint, and capped stderr.
//
// Fields are unexported: the only way to construct an Error outside this
// package is NewError, which URL-userinfo-redacts message and stderr at
// construction, so no call site can leak origin credentials to clients or
// the audit log by forgetting to scrub (threat model G8). The compiler
// rejects any direct construction outside gitx.
//
// Error() returns the client-safe text (code, message, retryable) and never
// includes stderr; Stderr() exposes the redacted stderr for server-side use
// (audit log, doctor classification) only.
type Error struct {
	code      string
	message   string
	retryable bool
	stderr    string
}

// NewError is the only constructor for Error. It URL-userinfo-redacts
// message and stderr at construction. Every executor error path goes
// through it, so redaction cannot be forgotten at a call site.
func NewError(code, message, stderr string, retryable bool) *Error {
	return &Error{
		code:      code,
		message:   RedactURLs(message),
		retryable: retryable,
		stderr:    RedactURLs(stderr),
	}
}

// Code returns the stable error code.
func (e *Error) Code() string { return e.code }

// Message returns the redacted human message.
func (e *Error) Message() string { return e.message }

// Retryable reports whether the operation can be retried.
func (e *Error) Retryable() bool { return e.retryable }

// Stderr returns the redacted captured stderr. Server-side only (audit
// log, doctor classification): Error() never includes it, so raw
// subprocess output cannot reach MCP clients through error text.
func (e *Error) Stderr() string { return e.stderr }

// Error returns the client-safe text: code, message, retryable hint. It
// never includes stderr (threat model G8).
func (e *Error) Error() string {
	s := e.code + ": " + e.message
	if e.retryable {
		s += " (retryable)"
	}
	return s
}

// Result is the captured output of one command.
type Result struct {
	Stdout string
	Stderr string
	// Truncated reports that stdout exceeded the capture cap and was cut.
	Truncated bool
}

const (
	// MaxCaptureBytes caps captured stdout per command (diff protection;
	// tools apply their own smaller caps on top). Exported so callers can
	// reason about truncation.
	MaxCaptureBytes = 64 << 20
	// maxStderr caps captured stderr kept in memory and in errors.
	maxStderr = 64 << 10
	// stderrInError caps the stderr fragment embedded in an Error.
	stderrInError = 4 << 10
)

// capWriter discards writes beyond limit and records the overflow.
type capWriter struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		w.truncated = true
		if room := w.limit - w.buf.Len(); room > 0 {
			w.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

// Options configures an Executor.
type Options struct {
	// GitPath is a configured absolute path to the git binary. Empty means
	// resolve via LookPath. On Windows a missing .exe suffix is retried.
	GitPath string
	// Timeout is the default per-command timeout (<= 0 means 30s).
	Timeout time.Duration
	// FetchTimeout is the timeout for fetch operations (<= 0 means 120s).
	FetchTimeout time.Duration
	// HomeDir is the broker-owned HOME for subprocesses. Empty means a
	// directory under the user config dir (a sibling of the default
	// config.json). Tests override it with t.TempDir().
	HomeDir string
}

// Executor runs git commands with the hardened settings above.
type Executor struct {
	gitPath string
	env     []string
	Timeout time.Duration

	// Home is the broker-owned HOME subprocesses run with (HomeDir, or the
	// default under the user config dir). Exported so callers (e.g. the
	// config editor's identity prefill) can use it as a working directory.
	Home string

	FetchTimeout time.Duration

	// NoHooksDir is an empty directory created under the broker HOME.
	// Mutating commands pass -c core.hooksPath=<NoHooksDir> so that hooks
	// from the operator's gitconfig or the clone's .git/hooks never run
	// inside broker-driven operations.
	NoHooksDir string

	// stdin is nil in production (children get the null device — git must
	// never read stdin). Tests set it to exercise timeout kills.
	stdin io.Reader
}

// New resolves the git binary, prepares the broker-owned HOME (including a
// no-op askpass script), and builds the whitelist environment.
func New(opts Options) (*Executor, error) {
	gitPath, err := ResolveBinary(opts.GitPath, "git")
	if err != nil {
		return nil, err
	}
	home := opts.HomeDir
	if home == "" {
		home, err = DefaultHomeDir()
		if err != nil {
			return nil, err
		}
	}
	askpass, noHooks, err := PrepareHome(home)
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	fetchTimeout := opts.FetchTimeout
	if fetchTimeout <= 0 {
		fetchTimeout = 120 * time.Second
	}
	return &Executor{
		gitPath:      gitPath,
		env:          buildEnv(home, askpass),
		Home:         home,
		Timeout:      timeout,
		FetchTimeout: fetchTimeout,
		NoHooksDir:   noHooks,
	}, nil
}

// MinGitVersion is the minimum git version the broker requires at startup:
// delete_local_branch's content check uses `git merge-tree --write-tree`,
// added in git 2.38 (ADR 0022).
const MinGitVersion = "2.38"

// parseGitVersion extracts (major, minor) from `git version` output, e.g.
// "git version 2.39.2" or "git version 2.39.2.windows.1".
func parseGitVersion(out string) (major, minor int, err error) {
	fields := strings.Fields(out)
	if len(fields) < 3 || fields[0] != "git" || fields[1] != "version" {
		return 0, 0, fmt.Errorf("unparseable git version output %q", strings.TrimSpace(out))
	}
	parts := strings.Split(fields[2], ".")
	if len(parts) < 2 {
		return 0, 0, fmt.Errorf("unparseable git version %q", fields[2])
	}
	major, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("unparseable git major version %q", parts[0])
	}
	minorStr := parts[1]
	for i, r := range minorStr {
		if r < '0' || r > '9' {
			minorStr = minorStr[:i]
			break
		}
	}
	minor, err = strconv.Atoi(minorStr)
	if err != nil {
		return 0, 0, fmt.Errorf("unparseable git minor version %q", parts[1])
	}
	return major, minor, nil
}

// CheckMinVersion runs `git version` through the hardened executor and
// fails loud when the resolved git is older than MinGitVersion, so an
// unsupported host is refused at startup rather than mid-session.
func (e *Executor) CheckMinVersion(ctx context.Context) error {
	res, err := e.Git(ctx, e.Home, "version")
	if err != nil {
		return fmt.Errorf("gitx: run git version: %w", err)
	}
	major, minor, err := parseGitVersion(res.Stdout)
	if err != nil {
		return fmt.Errorf("gitx: %w", err)
	}
	wantMajor, wantMinor, _ := parseGitVersion("git version " + MinGitVersion)
	if major < wantMajor || (major == wantMajor && minor < wantMinor) {
		return fmt.Errorf("gitx: git >= %s required (found %d.%d); upgrade git on the broker host", MinGitVersion, major, minor)
	}
	return nil
}

// DefaultHomeDir returns the default broker-owned HOME: a home/ sibling of
// the default config.json under the user config dir (%APPDATA%\git-broker-mcp\home
// on Windows, ~/Library/Application Support/git-broker-mcp/home on macOS,
// ~/.config/git-broker-mcp/home on Linux). Exported so the init wizard
// (internal/provision) targets exactly the directory New uses.
func DefaultHomeDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("gitx: user config dir for broker HOME: %w", err)
	}
	return filepath.Join(dir, "git-broker-mcp", "home"), nil
}

// PrepareHome ensures the broker-owned HOME shape exists under dir: the
// directory itself (0700), the no-op askpass helper (0700), and the empty
// no-hooks/ directory (0700). It is the single source of truth for that
// shape, shared by New and the init wizard (internal/provision). The
// askpass script is broker machinery with deterministic content and is
// rewritten to the canonical form on every call, exactly as New always did;
// operator-provisioned files (.gitconfig, .ssh/, keys) are never touched.
// It returns the askpass and no-hooks paths.
func PrepareHome(dir string) (askpass, noHooks string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("gitx: create broker HOME %s: %w", dir, err)
	}
	// No-op askpass: exits 1 so any prompt attempt fails closed instead of
	// blocking. Git for Windows runs askpass helpers through its bundled
	// sh, so the shebang script works there too.
	askpass = filepath.Join(dir, "askpass")
	if err := os.WriteFile(askpass, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		return "", "", fmt.Errorf("gitx: write askpass helper: %w", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(askpass, 0o700); err != nil {
			return "", "", fmt.Errorf("gitx: chmod askpass helper: %w", err)
		}
	}
	// Empty hooks directory: mutating commands point core.hooksPath here so
	// no hook from the operator's gitconfig or the clone ever executes.
	noHooks = filepath.Join(dir, "no-hooks")
	if err := os.MkdirAll(noHooks, 0o700); err != nil {
		return "", "", fmt.Errorf("gitx: create no-hooks dir: %w", err)
	}
	return askpass, noHooks, nil
}

// CheckPerms verifies that path's mode bits grant no group/other access.
// POSIX only — a no-op on Windows, where ACLs don't map to mode bits —
// mirroring the strictness of config.checkPerms. The init wizard uses it to
// verify permissions after creating directories and files.
func CheckPerms(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o: group/other permissions must be zero", path, fi.Mode().Perm())
	}
	return nil
}

// ResolveBinary applies the configured-path override (absolute, .exe-aware on
// Windows) or falls back to LookPath. A missing binary is a clear,
// structured error. Exported for the forge CLI executor (internal/forge),
// which resolves gh/glab with the same rules.
func ResolveBinary(configured, name string) (string, error) {
	if configured != "" {
		candidates := []string{configured}
		if runtime.GOOS == "windows" && filepath.Ext(configured) == "" {
			candidates = append(candidates, configured+".exe")
		}
		for _, c := range candidates {
			if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
				abs, err := filepath.Abs(c)
				if err != nil {
					return "", NewError(CodeBinaryNotFound, fmt.Sprintf("resolve %s: %v", c, err), "", false)
				}
				return abs, nil
			}
		}
		return "", NewError(CodeBinaryNotFound, fmt.Sprintf("configured %s binary not found at %q (tried %s)", name, configured, strings.Join(candidates, ", ")), "", false)
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", NewError(CodeBinaryNotFound, fmt.Sprintf("%s binary not found on PATH; set git.binary in the config to an absolute path", name), "", false)
	}
	return path, nil
}

// buildEnv returns the whitelist environment for subprocesses. PATH is
// inherited (ssh and remote helpers must be findable); everything else is
// broker-controlled. The server's full environment is never inherited, so
// secrets in the server process cannot leak into git children.
func buildEnv(home, askpass string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=" + askpass,
		"SSH_ASKPASS=" + askpass,
		"GIT_SSH_COMMAND=ssh -oBatchMode=yes",
		"GIT_LITERAL_PATHSPECS=1",
		"LC_ALL=C",
	}
	if runtime.GOOS == "windows" {
		// Windows processes need SYSTEMROOT to start (winsock init).
		if root := os.Getenv("SYSTEMROOT"); root != "" {
			env = append(env, "SYSTEMROOT="+root)
		}
	}
	return env
}

// Git runs a git command in dir with the default timeout.
func (e *Executor) Git(ctx context.Context, dir string, args ...string) (Result, error) {
	return e.GitTimeout(ctx, dir, e.Timeout, args...)
}

// GitTimeout runs a git command in dir with an explicit timeout.
func (e *Executor) GitTimeout(ctx context.Context, dir string, timeout time.Duration, args ...string) (Result, error) {
	return e.run(ctx, dir, timeout, e.gitPath, e.stdin, MaxCaptureBytes, e.env, args...)
}

// GitCaptureLimit runs a git command in dir capturing at most limit bytes
// of stdout; Result.Truncated reports overflow. Use for commands whose
// output size is unknown but bounded by the caller's own cap (e.g. reading
// a blob for metadata only), so a huge output never buffers fully in
// memory.
func (e *Executor) GitCaptureLimit(ctx context.Context, dir string, timeout time.Duration, limit int64, args ...string) (Result, error) {
	if limit <= 0 || limit > MaxCaptureBytes {
		limit = MaxCaptureBytes
	}
	return e.run(ctx, dir, timeout, e.gitPath, e.stdin, limit, e.env, args...)
}

// GitStdin runs a git command in dir with input fed to its stdin. Only for
// commands that require stdin (git apply, git update-ref --stdin); the input
// is always broker-controlled content that has been validated first, never
// raw client data passed through unchecked.
func (e *Executor) GitStdin(ctx context.Context, dir string, input []byte, args ...string) (Result, error) {
	return e.GitStdinTimeout(ctx, dir, e.Timeout, input, args...)
}

// GitStdinTimeout is GitStdin with an explicit timeout.
func (e *Executor) GitStdinTimeout(ctx context.Context, dir string, timeout time.Duration, input []byte, args ...string) (Result, error) {
	return e.run(ctx, dir, timeout, e.gitPath, bytes.NewReader(input), MaxCaptureBytes, e.env, args...)
}

// RunExternal runs a non-git broker-approved binary (the forge CLIs gh and
// glab, via internal/forge) with the same hardening as git commands: the
// isolated whitelist environment plus the deliberate additions in extraEnv,
// null stdin, a timeout, and process-tree kill on cancellation. extraEnv
// additions are reviewed per use — the full server environment is never
// inherited.
func (e *Executor) RunExternal(ctx context.Context, dir string, timeout time.Duration, bin string, extraEnv []string, args ...string) (Result, error) {
	env := make([]string, 0, len(e.env)+len(extraEnv))
	env = append(env, e.env...)
	env = append(env, extraEnv...)
	return e.run(ctx, dir, timeout, bin, nil, MaxCaptureBytes, env, args...)
}

// run executes one command with the isolated environment and a timeout,
// capturing stdout in memory up to captureLimit bytes. Cancellation kills
// the whole process tree (see kill_unix.go / kill_windows.go), not just the
// direct child: git spawns ssh, remote helpers, and hooks that would
// otherwise survive a timeout.
func (e *Executor) run(ctx context.Context, dir string, timeout time.Duration, bin string, stdin io.Reader, captureLimit int64, env []string, args ...string) (Result, error) {
	out := &capWriter{limit: int(captureLimit)}
	res, err := e.runWriter(ctx, dir, timeout, bin, stdin, env, out, args...)
	res.Stdout = out.buf.String()
	res.Truncated = out.truncated
	return res, err
}

// runWriter is run with stdout directed to an arbitrary writer (the memory
// capWriter above, or a disk-spooling writer for large outputs). Result
// .Stdout and .Truncated are left for the caller's writer to report.
func (e *Executor) runWriter(ctx context.Context, dir string, timeout time.Duration, bin string, stdin io.Reader, env []string, stdout io.Writer, args ...string) (Result, error) {
	var res Result
	if timeout <= 0 {
		timeout = e.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = stdin // nil → null device: git never reads stdin unless explicitly fed
	errBuf := &capWriter{limit: maxStderr}
	cmd.Stdout = stdout
	cmd.Stderr = errBuf
	setProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		res.Stderr = RedactURLs(errBuf.buf.String())
		return res, NewError(CodeGitError, fmt.Sprintf("start %s: %v", filepath.Base(bin), err), clip(res.Stderr, stderrInError), false)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var runErr error
	select {
	case runErr = <-done:
	case <-ctx.Done():
		killTree(cmd)
		runErr = <-done
	}
	res.Stderr = RedactURLs(errBuf.buf.String())

	if ctx.Err() == context.DeadlineExceeded {
		return res, NewError(CodeTimeout, fmt.Sprintf("command timed out after %s: %s %s", timeout, filepath.Base(bin), strings.Join(args, " ")), clip(res.Stderr, stderrInError), true)
	}
	if ctx.Err() == context.Canceled {
		return res, NewError(CodeCancelled, fmt.Sprintf("command cancelled: %s %s", filepath.Base(bin), strings.Join(args, " ")), clip(res.Stderr, stderrInError), false)
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return res, NewError(CodeGitError, fmt.Sprintf("%s %s failed: %s", filepath.Base(bin), strings.Join(args, " "), exitErr.ProcessState), clip(res.Stderr, stderrInError), false)
		}
		return res, NewError(CodeGitError, fmt.Sprintf("run %s: %v", filepath.Base(bin), runErr), clip(res.Stderr, stderrInError), false)
	}
	return res, nil
}

// spoolWriter streams command stdout to a file up to limit bytes, computing
// sha256 during the write, and records overflow instead of buffering in
// memory.
type spoolWriter struct {
	f         *os.File
	h         hash.Hash
	limit     int64
	n         int64
	truncated bool
}

func (w *spoolWriter) Write(p []byte) (int, error) {
	if w.n+int64(len(p)) > w.limit {
		w.truncated = true
		if room := w.limit - w.n; room > 0 {
			if _, err := w.f.Write(p[:room]); err != nil {
				return 0, err
			}
			w.h.Write(p[:room])
			w.n += room
		}
		return len(p), nil
	}
	if _, err := w.f.Write(p); err != nil {
		return 0, err
	}
	w.h.Write(p)
	w.n += int64(len(p))
	return len(p), nil
}

// GitToFile runs a git command in dir streaming stdout to path (created
// 0600, removed on command failure), capped at limit bytes, computing
// sha256 during the write. Use for outputs too large to buffer in memory
// (e.g. git archive); the caller owns the file on success and must remove
// it when done. Returns the bytes written, the sha256 hex, and whether the
// output exceeded the cap (callers map that to their own too_large error).
func (e *Executor) GitToFile(ctx context.Context, dir string, timeout time.Duration, limit int64, path string, args ...string) (n int64, sha256hex string, truncated bool, err error) {
	if limit <= 0 {
		limit = MaxCaptureBytes
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, "", false, NewError(CodeGitError, fmt.Sprintf("create spool file: %v", err), "", false)
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(path)
		}
	}()
	w := &spoolWriter{f: f, h: sha256.New(), limit: limit}
	if _, runErr := e.runWriter(ctx, dir, timeout, e.gitPath, e.stdin, e.env, w, args...); runErr != nil {
		err = runErr
		return 0, "", false, err
	}
	if err = f.Close(); err != nil {
		return 0, "", false, NewError(CodeGitError, fmt.Sprintf("close spool file: %v", err), "", false)
	}
	return w.n, hex.EncodeToString(w.h.Sum(nil)), w.truncated, nil
}

// clip truncates s to at most n bytes on a UTF-8 boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "..."
}

// urlUserinfo matches a URL through the last "@" before the first path
// segment, so the entire userinfo (user:password@) is consumed even when the
// password itself contains "@" characters. The scheme group is preserved in
// the replacement; everything up to the host is redacted.
var urlUserinfo = regexp.MustCompile(`(?i)(https?://|ssh://|git://)[^/\s]*@`)

// RedactURLs strips userinfo (user:password@) from URLs in s. Origin URLs are
// operator-configured and may embed credentials; git echoes them in error
// messages, which must never reach clients or the audit log.
func RedactURLs(s string) string {
	return urlUserinfo.ReplaceAllString(s, `${1}<redacted>@`)
}
