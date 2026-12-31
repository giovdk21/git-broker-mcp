package forge

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/forge/fakecli"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// TestMain turns this test binary into the fake gh/glab CLI when the executor
// under test runs it (see internal/forge/fakecli).
func TestMain(m *testing.M) {
	fakecli.Dispatch(os.Args)
	os.Exit(m.Run())
}

// testBinary returns the absolute path of this test binary, which the fake
// CLI dispatch turns into a gh/glab stand-in.
func testBinary(t *testing.T) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	return abs
}

// newTestExecutor builds an Executor whose gh and glab both resolve to the
// test binary (fake CLI), with explicit config dirs for deterministic env
// assertions. Skips when git is unavailable (gitx.New resolves it).
func newTestExecutor(t *testing.T) *Executor {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	gx, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	bin := testBinary(t)
	e, err := New(Options{
		Gitx:          gx,
		GHPath:        bin,
		GLABPath:      bin,
		GHConfigDir:   filepath.Join(t.TempDir(), "gh-config"),
		GLABConfigDir: filepath.Join(t.TempDir(), "glab-config"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e
}

func ghRepo(t *testing.T) repos.Repo {
	t.Helper()
	return repos.Repo{
		ID:     "github.com/org/app",
		Slug:   "org/app",
		Path:   t.TempDir(),
		Forge:  repos.ForgeGitHub,
		Host:   "github.com",
		Origin: "git@github.com:org/app.git",
	}
}

func glabRepo(t *testing.T) repos.Repo {
	t.Helper()
	return repos.Repo{
		ID:     "gitlab.example.com/group/sub/repo",
		Slug:   "group/sub/repo",
		Path:   t.TempDir(),
		Forge:  repos.ForgeGitLab,
		Host:   "gitlab.example.com",
		Origin: "git@gitlab.example.com:group/sub/repo.git",
	}
}

func TestCLIFor(t *testing.T) {
	tests := []struct {
		forge repos.Forge
		want  CLI
		ok    bool
	}{
		{repos.ForgeGitHub, CLIGH, true},
		{repos.ForgeGitLab, CLIGLab, true},
		{repos.ForgeNone, "", false},
		{repos.Forge("bitbucket"), "", false},
	}
	for _, tt := range tests {
		got, ok := CLIFor(tt.forge)
		if ok != tt.ok || got != tt.want {
			t.Errorf("CLIFor(%q) = (%q, %v), want (%q, %v)", tt.forge, got, ok, tt.want, tt.ok)
		}
	}
}

func TestKind(t *testing.T) {
	if Kind(CLIGH) != "pr" || Kind(CLIGLab) != "mr" {
		t.Errorf("Kind = (%q, %q), want (pr, mr)", Kind(CLIGH), Kind(CLIGLab))
	}
}

func TestNewRejectsRelativePaths(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	gx, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	if _, err := New(Options{Gitx: gx, GHPath: "relative/gh"}); err == nil {
		t.Error("New with relative GHPath: want error")
	}
	if _, err := New(Options{Gitx: gx, GLABConfigDir: "relative"}); err == nil {
		t.Error("New with relative GLABConfigDir: want error")
	}
	if _, err := New(Options{}); err == nil {
		t.Error("New without Gitx: want error")
	}
}

func TestBinaryNotFound(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	gx, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	e, err := New(Options{Gitx: gx, GHPath: filepath.Join(t.TempDir(), "no-such-gh")})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = e.Run(context.Background(), ghRepo(t), CLIGH, "pr", "view", "1")
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != gitx.CodeBinaryNotFound {
		t.Fatalf("err = %v, want code %q", err, gitx.CodeBinaryNotFound)
	}
	if !strings.Contains(gerr.Message(), "forge.gh_binary") {
		t.Errorf("message %q should name the forge.gh_binary config key", gerr.Message())
	}
}

func TestRunArgvEnvAndRepoSelector(t *testing.T) {
	e := newTestExecutor(t)
	repo := ghRepo(t)
	fakecli.WriteResp(t, repo.Path, 1, "ok\n", "", 0)

	if _, err := e.Run(context.Background(), repo, CLIGH, "pr", "view", "5", "--json", "number"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	calls := fakecli.ReadCalls(t, repo.Path)
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2 (auth preflight + command): %v", len(calls), calls)
	}
	// Preflight: auth status scoped to the origin host.
	if got := strings.Join(calls[0].Argv, " "); got != "auth status --hostname github.com" {
		t.Errorf("preflight argv = %q", got)
	}
	// Command: client args plus the host-derived -R selector appended.
	want := "pr view 5 --json number -R org/app"
	if got := strings.Join(calls[1].Argv, " "); got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
	env := calls[1].Env
	if env["GH_PROMPT_DISABLED"] != "1" {
		t.Errorf("GH_PROMPT_DISABLED = %q, want 1", env["GH_PROMPT_DISABLED"])
	}
	if env["GH_HOST"] != "github.com" {
		t.Errorf("GH_HOST = %q, want github.com", env["GH_HOST"])
	}
	if !strings.HasSuffix(env["GH_CONFIG_DIR"], "gh-config") {
		t.Errorf("GH_CONFIG_DIR = %q, want the configured dir", env["GH_CONFIG_DIR"])
	}
}

func TestGlabEnvAndRepoSelector(t *testing.T) {
	e := newTestExecutor(t)
	repo := glabRepo(t)
	fakecli.WriteResp(t, repo.Path, 1, "ok\n", "", 0)

	if _, err := e.Run(context.Background(), repo, CLIGLab, "mr", "view", "3"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	calls := fakecli.ReadCalls(t, repo.Path)
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	// Preflight: auth status scoped to the origin host (glab supports
	// --hostname like gh).
	if got := strings.Join(calls[0].Argv, " "); got != "auth status --hostname gitlab.example.com" {
		t.Errorf("preflight argv = %q", got)
	}
	want := "mr view 3 -R group/sub/repo"
	if got := strings.Join(calls[1].Argv, " "); got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
	env := calls[1].Env
	if env["GLAB_NO_PROMPT"] != "1" {
		t.Errorf("GLAB_NO_PROMPT = %q, want 1", env["GLAB_NO_PROMPT"])
	}
	if env["GITLAB_HOST"] != "gitlab.example.com" {
		t.Errorf("GITLAB_HOST = %q, want gitlab.example.com", env["GITLAB_HOST"])
	}
	if !strings.HasSuffix(env["GLAB_CONFIG_DIR"], "glab-config") {
		t.Errorf("GLAB_CONFIG_DIR = %q, want the configured dir", env["GLAB_CONFIG_DIR"])
	}
}

func TestPreflightCachesSuccess(t *testing.T) {
	e := newTestExecutor(t)
	repo := ghRepo(t)
	fakecli.WriteResp(t, repo.Path, 1, "one\n", "", 0)
	fakecli.WriteResp(t, repo.Path, 2, "two\n", "", 0)

	for i := 0; i < 2; i++ {
		if _, err := e.Run(context.Background(), repo, CLIGH, "pr", "view", "1"); err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
	}
	calls := fakecli.ReadCalls(t, repo.Path)
	authCalls := 0
	for _, c := range calls {
		if c.Argv[0] == "auth" {
			authCalls++
		}
	}
	if authCalls != 1 {
		t.Errorf("auth preflight ran %d times, want 1 (cached)", authCalls)
	}
	if len(calls) != 3 {
		t.Errorf("total calls = %d, want 3 (1 auth + 2 commands)", len(calls))
	}
}

func TestPreflightFailureNotCached(t *testing.T) {
	e := newTestExecutor(t)
	repo := ghRepo(t)
	if err := os.WriteFile(filepath.Join(repo.Path, "fakecli-auth-fail"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.Run(context.Background(), repo, CLIGH, "pr", "view", "1")
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeAuth {
		t.Fatalf("err = %v, want code %q", err, CodeAuth)
	}
	if !strings.Contains(gerr.Message(), "auth login") {
		t.Errorf("message %q should tell the operator to run auth login", gerr.Message())
	}

	// After the operator fixes auth, the next call succeeds without a
	// restart: the failure was not cached.
	if err := os.Remove(filepath.Join(repo.Path, "fakecli-auth-fail")); err != nil {
		t.Fatal(err)
	}
	fakecli.WriteResp(t, repo.Path, 1, "ok\n", "", 0)
	if _, err := e.Run(context.Background(), repo, CLIGH, "pr", "view", "1"); err != nil {
		t.Fatalf("Run after auth fix: %v", err)
	}
}

func TestClassifyFailures(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		want   string
	}{
		{"github integration scope", "HTTP 403: Resource not accessible by integration", CodeDenied},
		{"gitlab forbidden", "ERROR: 403 Forbidden", CodeDenied},
		{"bad credentials", "HTTP 401: Bad credentials", CodeAuth},
		{"plain failure", "something else broke", CodeError},
		// A status code embedded in an identifier (e.g. a sha) must not
		// trigger a misclassification: only whole-word matches count.
		{"status code inside identifier", "fatal: reference abc403def not found", CodeError},
		{"auth code inside identifier", "fatal: reference abc401def not found", CodeError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestExecutor(t)
			repo := ghRepo(t)
			fakecli.WriteResp(t, repo.Path, 1, "", tt.stderr, 1)
			_, err := e.Run(context.Background(), repo, CLIGH, "pr", "view", "1")
			var gerr *gitx.Error
			if !errors.As(err, &gerr) || gerr.Code() != tt.want {
				t.Fatalf("err = %v, want code %q", err, tt.want)
			}
			if tt.want == CodeDenied && !strings.Contains(gerr.Message(), "broker ACL check passed") {
				t.Errorf("denied message %q should explain the broker ACL already passed", gerr.Message())
			}
		})
	}
}

func TestDeniedMessageOmitsClientContent(t *testing.T) {
	e := newTestExecutor(t)
	repo := ghRepo(t)
	// A forge-side denial on a comment whose body is client-supplied: the
	// error message (which reaches clients and the audit log via
	// withGuard's err.Error()) must not echo the body or other argv values.
	fakecli.WriteResp(t, repo.Path, 1, "", "HTTP 403: Resource not accessible by integration", 1)
	_, err := e.Run(context.Background(), repo, CLIGH, "pr", "comment", "5", "--body", "secret body text")
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeDenied {
		t.Fatalf("err = %v, want code %q", err, CodeDenied)
	}
	if strings.Contains(gerr.Message(), "secret body text") || strings.Contains(gerr.Message(), "--body") {
		t.Errorf("message leaks argv values: %q", gerr.Message())
	}
	if !strings.Contains(gerr.Message(), "gh pr comment") {
		t.Errorf("message %q should name the operation", gerr.Message())
	}
}

func TestStderrRedaction(t *testing.T) {
	e := newTestExecutor(t)
	repo := ghRepo(t)
	fakecli.WriteResp(t, repo.Path, 1, "", "fatal: https://user:secret-token@github.com/org/app.git: broken", 1)
	_, err := e.Run(context.Background(), repo, CLIGH, "pr", "view", "1")
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error leaks credentials: %v", err)
	}
}

func TestRunAPIArgv(t *testing.T) {
	e := newTestExecutor(t)

	gh := ghRepo(t)
	fakecli.WriteResp(t, gh.Path, 1, "{}\n", "", 0)
	if _, err := e.RunAPI(context.Background(), gh, CLIGH, "GET", "repos/org/app/commits/abc/check-runs"); err != nil {
		t.Fatalf("RunAPI gh: %v", err)
	}
	calls := fakecli.ReadCalls(t, gh.Path)
	want := "api --hostname github.com repos/org/app/commits/abc/check-runs"
	if got := strings.Join(calls[1].Argv, " "); got != want {
		t.Errorf("gh api argv = %q, want %q", got, want)
	}

	gl := glabRepo(t)
	fakecli.WriteResp(t, gl.Path, 1, "{}\n", "", 0)
	if _, err := e.RunAPI(context.Background(), gl, CLIGLab, "POST", "projects/group%2Fsub%2Frepo/merge_requests/5/notes", "-f", "body=hi"); err != nil {
		t.Fatalf("RunAPI glab: %v", err)
	}
	calls = fakecli.ReadCalls(t, gl.Path)
	want = "api -X POST projects/group%2Fsub%2Frepo/merge_requests/5/notes -f body=hi"
	if got := strings.Join(calls[1].Argv, " "); got != want {
		t.Errorf("glab api argv = %q, want %q", got, want)
	}
}

// TestAvailable checks forge CLI auto-discovery: a configured existing
// binary is available, a configured missing one is not, and PATH lookup
// discovers binaries placed on PATH (the default when no override is set).
func TestAvailable(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	gx, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	bin := testBinary(t)

	// Configured override pointing at an existing file.
	e, err := New(Options{Gitx: gx, GHPath: bin, GLABPath: filepath.Join(t.TempDir(), "no-such-glab")})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !e.Available(CLIGH) {
		t.Error("gh with existing configured binary: want available")
	}
	if p, err := e.Binary(CLIGH); err != nil || p != bin {
		t.Errorf("Binary(gh) = %q, %v; want %q, nil", p, err, bin)
	}
	if e.Available(CLIGLab) {
		t.Error("glab with missing configured binary: want unavailable")
	}

	// PATH lookup (no override): a fake gh on PATH is discovered.
	dir := t.TempDir()
	fake := filepath.Join(dir, "gh")
	if runtime.GOOS == "windows" {
		fake += ".exe"
	}
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	e2, err := New(Options{Gitx: gx})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !e2.Available(CLIGH) {
		t.Error("gh on PATH: want available")
	}
	if e2.Available(CLIGLab) {
		t.Error("glab not on PATH: want unavailable")
	}
}

// TestRunRefusesRepoWithoutOriginSlug pins the guard: a repo whose origin is
// unparseable (Slug empty, e.g. a no-remote/<path> identity) is refused
// before any CLI invocation, including the auth preflight.
func TestRunRefusesRepoWithoutOriginSlug(t *testing.T) {
	e := newTestExecutor(t)
	repo := ghRepo(t)
	repo.Slug = ""

	_, err := e.Run(context.Background(), repo, CLIGH, "pr", "view", "5")
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeError {
		t.Fatalf("err = %v, want CodeError", err)
	}
	if !strings.Contains(gerr.Message(), "no origin slug") {
		t.Errorf("message = %q, want it to mention the missing origin slug", gerr.Message())
	}
	if calls := fakecli.ReadCalls(t, repo.Path); len(calls) != 0 {
		t.Errorf("calls = %d, want 0 (refused before preflight)", len(calls))
	}
}
