package gitx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// requireGit skips the test when no git binary is available.
func requireGit(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available on PATH")
	}
	return path
}

// newTestExecutor builds an Executor against the real git with a temp HOME.
// Gated to pre-release CI / full local runs via -short.
func newTestExecutor(t *testing.T) *Executor {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping real-git integration test in -short mode (runs in pre-release CI)")
	}
	gitPath := requireGit(t)
	ex, err := New(Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if ex.gitPath != gitPath {
		// LookPath and New may resolve differently (e.g. shims); only warn.
		t.Logf("resolved git %q, LookPath gave %q", ex.gitPath, gitPath)
	}
	return ex
}

// initRepo creates a real git repo with one commit and local identity config.
func initRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "Repo User")
	run("config", "user.email", "repo@example.com")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "file.txt")
	run("commit", "-m", "initial")
}

func TestNewMissingConfiguredBinary(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-git")
	_, err := New(Options{GitPath: missing, HomeDir: t.TempDir()})
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if gerr.Code() != CodeBinaryNotFound {
		t.Errorf("code = %q, want %q", gerr.Code(), CodeBinaryNotFound)
	}
	if !strings.Contains(gerr.Message(), "no-such-git") {
		t.Errorf("message %q should name the missing path", gerr.Message())
	}
}

func TestNewResolvesConfiguredBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git integration test in -short mode (runs in pre-release CI)")
	}
	gitPath := requireGit(t)
	ex, err := New(Options{GitPath: gitPath, HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New with valid configured path: %v", err)
	}
	if ex.gitPath == "" {
		t.Error("gitPath empty")
	}
}

func TestNewResolvesExeSuffixOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only behavior")
	}
	dir := t.TempDir()
	// A dummy file is enough: New only stats the configured path.
	fake := filepath.Join(dir, "fakegit.exe")
	if err := os.WriteFile(fake, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	ex, err := New(Options{GitPath: filepath.Join(dir, "fakegit"), HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New should resolve fakegit.exe from fakegit: %v", err)
	}
	if !strings.HasSuffix(ex.gitPath, "fakegit.exe") {
		t.Errorf("gitPath = %q, want suffix fakegit.exe", ex.gitPath)
	}
}

func TestEnvWhitelist(t *testing.T) {
	t.Setenv("GIT_BROKER_SENTINEL", "super-secret-value")
	home := t.TempDir()
	ex, err := New(Options{HomeDir: home})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	joined := strings.Join(ex.env, "\n")
	if strings.Contains(joined, "super-secret-value") || strings.Contains(joined, "GIT_BROKER_SENTINEL") {
		t.Errorf("env leaks parent environment:\n%s", joined)
	}
	for _, want := range []string{
		"PATH=",
		"HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GIT_SSH_COMMAND=ssh -oBatchMode=yes",
		"GIT_LITERAL_PATHSPECS=1",
		"LC_ALL=C",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("env missing %q:\n%s", want, joined)
		}
	}
	// The askpass helper must exist and be a no-op that fails closed.
	askpass := filepath.Join(home, "askpass")
	if _, err := os.Stat(askpass); err != nil {
		t.Errorf("askpass helper not written: %v", err)
	}
}

func TestEnvIsolationIntegration(t *testing.T) {
	ex := newTestExecutor(t)
	dir := t.TempDir()
	initRepo(t, dir)

	// A parent-environment git identity must not leak into the child.
	t.Setenv("GIT_AUTHOR_NAME", "Sentinel Author")
	t.Setenv("GIT_AUTHOR_EMAIL", "sentinel@evil.example")

	res, err := ex.Git(context.Background(), dir, "var", "GIT_AUTHOR_IDENT")
	if err != nil {
		t.Fatalf("git var: %v", err)
	}
	if strings.Contains(res.Stdout, "Sentinel") {
		t.Errorf("parent GIT_AUTHOR_NAME leaked into child env: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "Repo User") {
		t.Errorf("expected repo-config identity, got %q", res.Stdout)
	}
}

func TestGitErrorStructured(t *testing.T) {
	ex := newTestExecutor(t)
	dir := t.TempDir()
	initRepo(t, dir)

	_, err := ex.Git(context.Background(), dir, "rev-parse", "--verify", "refs/heads/nonexistent")
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if gerr.Code() != CodeGitError {
		t.Errorf("code = %q, want %q", gerr.Code(), CodeGitError)
	}
	if gerr.Retryable() {
		t.Error("git_error should not be retryable")
	}
	if gerr.Stderr() == "" {
		t.Error("stderr should be captured in the error")
	}
}

// TestHelperProcess is re-executed as a child process by TestTimeoutKill,
// TestCancelled, and TestTimeoutKillsProcessTree; it sleeps until killed.
// Mode "parent" additionally spawns a "grandchild" sleeper and records its
// PID in GO_HELPER_PID_FILE so the test can verify the tree kill reached it.
func TestHelperProcess(t *testing.T) {
	switch os.Getenv("GO_WANT_HELPER_PROCESS") {
	case "":
		return
	case "1", "grandchild":
		time.Sleep(time.Hour)
		os.Exit(0)
	case "parent":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		cmd := exec.Command(exe, "-test.run=TestHelperProcess")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=grandchild")
		if err := cmd.Start(); err != nil {
			os.Exit(2)
		}
		if f := os.Getenv("GO_HELPER_PID_FILE"); f != "" {
			_ = os.WriteFile(f, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
		}
		time.Sleep(time.Hour)
		os.Exit(0)
	case "prompt":
		// Simulates a git that prompts on stdin. With the executor's null
		// stdin this read returns EOF immediately; if stdin were inherited
		// it would block until the executor timeout killed the process.
		var b [1]byte
		if n, _ := os.Stdin.Read(b[:]); n == 0 {
			os.Exit(0)
		}
		os.Exit(3)
	case "echo-stdin":
		data, _ := io.ReadAll(os.Stdin)
		_, _ = os.Stdout.Write(data)
		os.Exit(0)
	case "leak-url":
		// Simulates a git that echoes an origin URL with embedded
		// credentials in its error output.
		fmt.Fprintln(os.Stderr, "fatal: unable to access 'https://user:topsecret@example.com/org/app.git/': Could not resolve host")
		os.Exit(3)
	}
}

// helperExecutor returns an Executor whose "binary" is the test binary
// itself, running TestHelperProcess.
func helperExecutor(t *testing.T) *Executor {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Executor{
		gitPath: exe,
		env:     append(os.Environ(), "GO_WANT_HELPER_PROCESS=1"),
		Timeout: 5 * time.Second,
	}
}

func TestTimeoutKill(t *testing.T) {
	ex := helperExecutor(t)
	start := time.Now()
	_, err := ex.GitTimeout(context.Background(), t.TempDir(), 300*time.Millisecond,
		"-test.run=TestHelperProcess")
	elapsed := time.Since(start)

	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if gerr.Code() != CodeTimeout {
		t.Errorf("code = %q, want %q", gerr.Code(), CodeTimeout)
	}
	if !gerr.Retryable() {
		t.Error("timeout should be retryable")
	}
	if elapsed > 10*time.Second {
		t.Errorf("command was not killed promptly: took %s", elapsed)
	}
}

func TestExpiredContextIsTimeout(t *testing.T) {
	ex := newTestExecutor(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(10 * time.Millisecond) // let the deadline pass
	_, err := ex.Git(ctx, t.TempDir(), "version")
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if gerr.Code() != CodeTimeout {
		t.Errorf("code = %q, want %q", gerr.Code(), CodeTimeout)
	}
}

func TestCancelledContext(t *testing.T) {
	ex := helperExecutor(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	_, err := ex.GitTimeout(ctx, t.TempDir(), 30*time.Second, "-test.run=TestHelperProcess")
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if gerr.Code() != CodeCancelled {
		t.Errorf("code = %q, want %q", gerr.Code(), CodeCancelled)
	}
}

// TestTimeoutKillsProcessTree verifies that a timeout kills not just the
// direct child but its whole tree: the helper spawns a grandchild sleeper,
// and the grandchild must be gone after the timeout.
func TestTimeoutKillsProcessTree(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	ex := &Executor{
		gitPath: exe,
		env: append(os.Environ(),
			"GO_WANT_HELPER_PROCESS=parent",
			"GO_HELPER_PID_FILE="+pidFile),
		Timeout: 5 * time.Second,
	}
	_, err = ex.GitTimeout(context.Background(), t.TempDir(), 500*time.Millisecond,
		"-test.run=TestHelperProcess")
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if gerr.Code() != CodeTimeout {
		t.Fatalf("code = %q, want %q", gerr.Code(), CodeTimeout)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild PID file not written: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("bad grandchild PID %q: %v", data, err)
	}
	// The kill is asynchronous; poll briefly for the grandchild to disappear.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("grandchild process %d survived the timeout kill", pid)
}

func TestArgvLiteralNoShell(t *testing.T) {
	ex := newTestExecutor(t)
	dir := t.TempDir()
	initRepo(t, dir)
	canary := filepath.Join(dir, "pwned")

	// Metacharacters must be treated literally: no shell runs, so the
	// canary must never be created and the arg must appear verbatim in
	// git's error.
	arg := "; touch " + canary
	_, err := ex.Git(context.Background(), dir, "rev-parse", "--verify", arg)
	if err == nil {
		t.Fatal("expected git to reject the bogus ref")
	}
	if _, statErr := os.Stat(canary); statErr == nil {
		t.Error("canary file created: argument was interpreted by a shell")
	}
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if !strings.Contains(gerr.Message(), arg) && !strings.Contains(gerr.Stderr(), arg) {
		t.Errorf("literal arg missing from error: msg=%q stderr=%q", gerr.Message(), gerr.Stderr())
	}

	// An argument with spaces must stay a single argv element.
	_, err = ex.Git(context.Background(), dir, "rev-parse", "--verify", "my ref with spaces")
	if err == nil {
		t.Fatal("expected git to reject the bogus ref")
	}
	if !strings.Contains(err.Error(), "my ref with spaces") {
		t.Errorf("spaced arg not treated as one literal argument: %v", err)
	}
}

func TestRedactURLs(t *testing.T) {
	cases := []struct{ in, want string }{
		{"fatal: unable to access 'https://user:secret@github.com/org/app.git/'", "fatal: unable to access 'https://<redacted>@github.com/org/app.git/'"},
		{"https://token@gitlab.com/x.git", "https://<redacted>@gitlab.com/x.git"},
		{"ssh://git@github.com/org/app.git", "ssh://<redacted>@github.com/org/app.git"},
		{"no credentials here", "no credentials here"},
		{"https://github.com/org/app.git", "https://github.com/org/app.git"},
		// Passwords containing "@" must be fully consumed, not partially leaked.
		{"https://user:p@ssw0rd@github.com/org/app.git", "https://<redacted>@github.com/org/app.git"},
		{"https://user:p@a@ss@github.com/x.git", "https://<redacted>@github.com/x.git"},
		// An "@" in the path (after the first "/") is not userinfo.
		{"https://github.com/org/app.git@branch", "https://github.com/org/app.git@branch"},
		// Scheme matching is case-insensitive; the original text is preserved.
		{"HTTPS://user:secret@github.com/x.git", "HTTPS://<redacted>@github.com/x.git"},
		// Multiple URLs on one line are each redacted independently.
		{"see https://a:b@c/x and https://d:e@f/y", "see https://<redacted>@c/x and https://<redacted>@f/y"},
	}
	for _, c := range cases {
		if got := RedactURLs(c.in); got != c.want {
			t.Errorf("RedactURLs(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestStdinNullUnlessFed verifies the prompt-safety property:
// a subprocess that tries to read stdin — a prompting git — gets the null
// device and exits immediately instead of blocking forever, while GitStdin
// deliberately feeds broker-controlled input.
func TestStdinNullUnlessFed(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	newEx := func(mode string) *Executor {
		return &Executor{
			gitPath: exe,
			env:     append(os.Environ(), "GO_WANT_HELPER_PROCESS="+mode),
			Timeout: 30 * time.Second,
		}
	}

	// A prompting child must not block: null stdin → immediate EOF → exit 0.
	start := time.Now()
	_, err = newEx("prompt").Git(context.Background(), t.TempDir(), "-test.run=TestHelperProcess")
	if err != nil {
		t.Fatalf("prompt helper: %v (want clean exit on stdin EOF)", err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Errorf("prompt helper blocked on stdin for %s (want immediate EOF)", elapsed)
	}

	// GitStdin deliberately feeds input, and only then.
	res, err := newEx("echo-stdin").GitStdin(context.Background(), t.TempDir(), []byte("hello-stdin"), "-test.run=TestHelperProcess")
	if err != nil {
		t.Fatalf("echo-stdin: %v", err)
	}
	if res.Stdout != "hello-stdin" {
		t.Errorf("echo-stdin stdout = %q, want %q", res.Stdout, "hello-stdin")
	}
}

// TestGitToFile checks the disk-spooled capture: stdout lands in the file
// (mode 0600 on POSIX), the returned byte count and sha256 match the
// content, truncation is reported against a tiny cap, and command failure
// removes the spool file.
func TestGitToFile(t *testing.T) {
	ex := newTestExecutor(t)
	dir := t.TempDir()
	initRepo(t, dir)

	// Happy path: git archive streams to the spool file.
	path := filepath.Join(t.TempDir(), "dl-spool-test")
	n, sum, truncated, err := ex.GitToFile(context.Background(), dir, ex.Timeout, 1<<20, path, "archive", "--format=tar", "HEAD")
	if err != nil {
		t.Fatalf("GitToFile: %v", err)
	}
	if truncated {
		t.Fatal("unexpected truncation under a 1 MiB cap")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read spool: %v", err)
	}
	if int64(len(data)) != n {
		t.Errorf("n = %d, file has %d bytes", n, len(data))
	}
	h := sha256.Sum256(data)
	if hex.EncodeToString(h[:]) != sum {
		t.Errorf("sha256 mismatch: file %x, returned %s", h, sum)
	}
	if len(data) == 0 || !bytes.Contains(data, []byte("file.txt")) {
		t.Errorf("archive missing the file.txt entry")
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err == nil && fi.Mode().Perm() != 0o600 {
			t.Errorf("spool mode = %o, want 600", fi.Mode().Perm())
		}
	}

	// Truncation: a 1-byte cap reports truncated and keeps the partial file.
	path2 := filepath.Join(t.TempDir(), "dl-spool-trunc")
	if _, _, truncated, err = ex.GitToFile(context.Background(), dir, ex.Timeout, 1, path2, "archive", "--format=tar", "HEAD"); err != nil {
		t.Fatalf("GitToFile (trunc): %v", err)
	}
	if !truncated {
		t.Error("expected truncated=true with a 1-byte cap")
	}

	// Command failure removes the spool file.
	path3 := filepath.Join(t.TempDir(), "dl-spool-fail")
	if _, _, _, err = ex.GitToFile(context.Background(), dir, ex.Timeout, 1<<20, path3, "archive", "--format=bogus", "HEAD"); err == nil {
		t.Fatal("expected error for bogus archive format")
	}
	if _, statErr := os.Stat(path3); !os.IsNotExist(statErr) {
		t.Errorf("spool file should be removed on failure, stat err = %v", statErr)
	}
}

// TestPrepareHome checks the shared broker-HOME preparation: the directory
// shape (0700 home + no-op askpass + no-hooks/) is created, and a re-run
// leaves the canonical content in place without touching operator files.
func TestPrepareHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	askpass, noHooks, err := PrepareHome(home)
	if err != nil {
		t.Fatalf("PrepareHome: %v", err)
	}
	if askpass != filepath.Join(home, "askpass") || noHooks != filepath.Join(home, "no-hooks") {
		t.Errorf("paths = %q, %q", askpass, noHooks)
	}
	b, err := os.ReadFile(askpass)
	if err != nil {
		t.Fatalf("read askpass: %v", err)
	}
	if string(b) != "#!/bin/sh\nexit 1\n" {
		t.Errorf("askpass content = %q", b)
	}
	if fi, err := os.Stat(noHooks); err != nil || !fi.IsDir() {
		t.Errorf("no-hooks dir: fi=%v err=%v", fi, err)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{home, askpass, noHooks} {
			if err := CheckPerms(p); err != nil {
				t.Errorf("CheckPerms(%s): %v", p, err)
			}
		}
	}

	// Operator file inside the HOME is never touched by a re-run.
	opFile := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(opFile, []byte("[user]\n\tname = Ada\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := PrepareHome(home); err != nil {
		t.Fatalf("PrepareHome re-run: %v", err)
	}
	b, err = os.ReadFile(opFile)
	if err != nil || string(b) != "[user]\n\tname = Ada\n" {
		t.Errorf("operator file changed: %q err=%v", b, err)
	}
}

// TestCheckPerms checks the POSIX permission verification helper: group/
// other bits are refused, owner-only modes pass. Skipped on Windows (mode
// bits are no-ops there, per the project convention).
func TestCheckPerms(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode-bit checks are POSIX-only")
	}
	dir := t.TempDir()

	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPerms(good); err != nil {
		t.Errorf("0600 file: %v", err)
	}

	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckPerms(bad); err == nil {
		t.Error("0644 file: expected an error")
	}

	goodDir := filepath.Join(dir, "gooddir")
	if err := os.Mkdir(goodDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CheckPerms(goodDir); err != nil {
		t.Errorf("0700 dir: %v", err)
	}

	badDir := filepath.Join(dir, "baddir")
	if err := os.Mkdir(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckPerms(badDir); err == nil {
		t.Error("0755 dir: expected an error")
	}

	if err := CheckPerms(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing path: expected a stat error")
	}
}

// TestDefaultHomeDir checks the exported default broker HOME resolution
// agrees with what New uses when HomeDir is empty.
func TestDefaultHomeDir(t *testing.T) {
	want, err := DefaultHomeDir()
	if err != nil {
		t.Fatalf("DefaultHomeDir: %v", err)
	}
	if !filepath.IsAbs(want) {
		t.Errorf("DefaultHomeDir = %q, want absolute", want)
	}
	gx, err := New(Options{HomeDir: ""})
	if err != nil {
		t.Skipf("New with default home: %v", err)
	}
	if gx.Home != want {
		t.Errorf("New default home = %q, DefaultHomeDir = %q", gx.Home, want)
	}
}

func TestParseGitVersion(t *testing.T) {
	cases := []struct {
		in           string
		major, minor int
		wantErr      bool
	}{
		{"git version 2.39.2", 2, 39, false},
		{"git version 2.38.0", 2, 38, false},
		{"git version 2.39.2.windows.1", 2, 39, false},
		{"git version 2.38.0.rc0", 2, 38, false},
		{"git version 3.0.0", 3, 0, false},
		{"git version 2.38\n", 2, 38, false},
		{"garbage", 0, 0, true},
		{"git version 2", 0, 0, true},
		{"git version x.y", 0, 0, true},
	}
	for _, c := range cases {
		major, minor, err := parseGitVersion(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseGitVersion(%q): want error, got %d.%d", c.in, major, minor)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseGitVersion(%q): %v", c.in, err)
			continue
		}
		if major != c.major || minor != c.minor {
			t.Errorf("parseGitVersion(%q) = %d.%d, want %d.%d", c.in, major, minor, c.major, c.minor)
		}
	}
}

func TestCheckMinVersion(t *testing.T) {
	ex := newTestExecutor(t)
	if err := ex.CheckMinVersion(context.Background()); err != nil {
		t.Fatalf("dev machine git should satisfy the %s floor: %v", MinGitVersion, err)
	}
}

// TestErrorRedactionAtConstruction locks threat model G8: executor errors
// are URL-userinfo-redacted at construction (Message and Stderr), so no
// call site can leak origin credentials to clients or the audit log by
// forgetting to scrub.
func TestErrorRedactionAtConstruction(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	// Stderr path: the helper prints an origin URL with userinfo to stderr.
	ex := &Executor{
		gitPath: exe,
		env:     append(os.Environ(), "GO_WANT_HELPER_PROCESS=leak-url"),
		Timeout: 5 * time.Second,
	}
	_, err = ex.GitTimeout(context.Background(), dir, 5*time.Second, "-test.run=TestHelperProcess")
	var gerr *Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if strings.Contains(gerr.Stderr(), "topsecret") || strings.Contains(gerr.Error(), "topsecret") {
		t.Errorf("stderr not redacted: %q", gerr.Stderr())
	}
	if !strings.Contains(gerr.Stderr(), "<redacted>@") {
		t.Errorf("stderr missing redaction marker: %q", gerr.Stderr())
	}
	// Client-visible text never carries stderr (G8): the raw git output
	// stays server-side via Stderr() only.
	if strings.Contains(gerr.Error(), "Could not resolve host") {
		t.Errorf("client-visible Error() must not include stderr: %q", gerr.Error())
	}

	// Message path: the URL travels in argv, which the timeout Message
	// embeds via strings.Join(args, " ").
	ex2 := &Executor{
		gitPath: exe,
		env:     append(os.Environ(), "GO_WANT_HELPER_PROCESS=1"),
		Timeout: 5 * time.Second,
	}
	_, err = ex2.GitTimeout(context.Background(), dir, 200*time.Millisecond,
		"-test.run=TestHelperProcess", "https://user:topsecret@127.0.0.1:1/x.git")
	if !errors.As(err, &gerr) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if gerr.Code() != CodeTimeout {
		t.Fatalf("code = %q, want %q", gerr.Code(), CodeTimeout)
	}
	if strings.Contains(gerr.Message(), "topsecret") || strings.Contains(gerr.Error(), "topsecret") {
		t.Errorf("message not redacted: %q", gerr.Message())
	}
	if !strings.Contains(gerr.Message(), "<redacted>@") {
		t.Errorf("message missing redaction marker: %q", gerr.Message())
	}
}
