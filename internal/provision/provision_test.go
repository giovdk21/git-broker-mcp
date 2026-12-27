package provision

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// requireGit skips the test when no git binary is available; real-git
// wizard tests additionally skip in -short mode per the project's test
// tiering (git-free tests run everywhere, real-git ones in full mode).
func requireGit(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping real-git wizard test in -short mode (runs in full mode / CI)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}
}

// newTestOptions builds Options rooted in a temp dir with scripted input.
func newTestOptions(t *testing.T, script string) (Options, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	var out bytes.Buffer
	return Options{
		ConfigPath: filepath.Join(dir, "config.json"),
		HomeDir:    filepath.Join(dir, "home"),
		In:         strings.NewReader(script),
		Out:        &out,
	}, &out
}

func TestDetectFresh(t *testing.T) {
	opts, _ := newTestOptions(t, "")
	st, err := Detect(opts)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if st.ConfigExists || st.HomeExists || st.Gitconfig || st.SSHDir || st.SSHConfig || st.KnownHosts || st.GitCredentials {
		t.Errorf("fresh state should be all-absent: %+v", st)
	}
	if st.ConfigDir != filepath.Dir(opts.ConfigPath) || st.HomeDir != opts.HomeDir {
		t.Errorf("paths: %+v", st)
	}
}

func TestDetectExisting(t *testing.T) {
	opts, _ := newTestOptions(t, "")
	home := opts.HomeDir
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		opts.ConfigPath,
		filepath.Join(home, ".gitconfig"),
		filepath.Join(home, ".ssh", "config"),
		filepath.Join(home, ".ssh", "known_hosts"),
		filepath.Join(home, ".git-credentials"),
	} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := Detect(opts)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !st.ConfigExists || !st.HomeExists || !st.Gitconfig || !st.SSHDir || !st.SSHConfig || !st.KnownHosts || !st.GitCredentials {
		t.Errorf("existing state not detected: %+v", st)
	}
}

func TestDetectRequiresConfigPath(t *testing.T) {
	if _, err := Detect(Options{}); err == nil {
		t.Error("empty ConfigPath: expected an error")
	}
}

func TestValidateHost(t *testing.T) {
	good := []string{"github.com", "git.example.com", "gitlab", "a", "host_name", "my-host.example.org"}
	for _, h := range good {
		if err := validateHost(h); err != nil {
			t.Errorf("validateHost(%q) = %v, want nil", h, err)
		}
	}
	bad := []string{"", "-evil", "has space", "host/path", "host:22", "user@host", ".lead", "trail.", "ho st", "host;rm"}
	for _, h := range bad {
		if err := validateHost(h); err == nil {
			t.Errorf("validateHost(%q) = nil, want error", h)
		}
	}
}

func TestSanitizeHost(t *testing.T) {
	if got := sanitizeHost("git.example.com"); got != "git.example.com" {
		t.Errorf("sanitizeHost = %q", got)
	}
	if got := sanitizeHost("weird$host"); got != "weird_host" {
		t.Errorf("sanitizeHost = %q", got)
	}
}

func TestGuessForge(t *testing.T) {
	for host, want := range map[string]string{
		"github.com":         "github",
		"github.example.org": "github",
		"gitlab.com":         "gitlab",
		"git.internal.io":    "none",
	} {
		if got := guessForge(host); got != want {
			t.Errorf("guessForge(%q) = %q, want %q", host, got, want)
		}
	}
}

// TestRunNoInput checks the non-interactive path: structure created
// (config dir, broker HOME shape, .ssh), manual instructions + summary
// printed, no git binary needed. Runs in -short mode.
func TestRunNoInput(t *testing.T) {
	opts, out := newTestOptions(t, "")
	opts.NoInput = true
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, p := range []string{
		filepath.Dir(opts.ConfigPath),
		opts.HomeDir,
		filepath.Join(opts.HomeDir, "askpass"),
		filepath.Join(opts.HomeDir, "no-hooks"),
		filepath.Join(opts.HomeDir, ".ssh"),
	} {
		if !exists(p) {
			t.Errorf("expected %s to exist", p)
		}
	}
	// init never writes the config file itself.
	if exists(opts.ConfigPath) {
		t.Error("init must not write config.json")
	}
	outStr := out.String()
	for _, want := range []string{"Manual provisioning steps", "docs/reverse-proxy.md", "git-broker-mcp config", "docs/configuration.md#manually-provisioning-ssh-known_hosts"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("output missing %q:\n%s", want, outStr)
		}
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{filepath.Dir(opts.ConfigPath), opts.HomeDir, filepath.Join(opts.HomeDir, ".ssh")} {
			if err := gitx.CheckPerms(p); err != nil {
				t.Errorf("CheckPerms(%s): %v", p, err)
			}
		}
	}
}

// TestRunNoInputIdempotent re-runs --no-input over a provisioned tree:
// nothing changes, nothing errors.
func TestRunNoInputIdempotent(t *testing.T) {
	opts, _ := newTestOptions(t, "")
	opts.NoInput = true
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("first run: %v", err)
	}
	askpass := filepath.Join(opts.HomeDir, "askpass")
	before, err := os.ReadFile(askpass)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("second run: %v", err)
	}
	after, err := os.ReadFile(askpass)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("askpass content changed across re-run")
	}
}

// TestPromptEOFAborts checks that exhausted scripted input aborts with a
// clear error instead of silently accepting defaults.
func TestPromptEOFAborts(t *testing.T) {
	opts, _ := newTestOptions(t, "")
	// Interactive mode with zero input lines: the first prompt (identity
	// name) hits EOF. Structure creation needs no git, but identityStep
	// constructs the executor — so this test needs git; gate it.
	requireGit(t)
	err := Run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Errorf("err = %v, want EOF abort", err)
	}
}

// TestWizardIdentity drives the interactive wizard with scripted stdin and
// checks the identity lands in the broker HOME's .gitconfig, readable
// through the isolated executor exactly like the config editor's prefill.
func TestWizardIdentity(t *testing.T) {
	requireGit(t)
	opts, out := newTestOptions(t, "Ada Lovelace\nada@example.com\n\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	gx, err := gitx.New(gitx.Options{HomeDir: opts.HomeDir})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	r, err := gx.Git(context.Background(), gx.Home, "config", "--global", "user.name")
	if err != nil || strings.TrimSpace(r.Stdout) != "Ada Lovelace" {
		t.Errorf("user.name = %q, err=%v", r.Stdout, err)
	}
	r, err = gx.Git(context.Background(), gx.Home, "config", "--global", "user.email")
	if err != nil || strings.TrimSpace(r.Stdout) != "ada@example.com" {
		t.Errorf("user.email = %q, err=%v", r.Stdout, err)
	}
	if !strings.Contains(out.String(), "docs/reverse-proxy.md") {
		t.Errorf("summary missing reverse-proxy pointer:\n%s", out.String())
	}
	if runtime.GOOS != "windows" {
		if err := gitx.CheckPerms(filepath.Join(opts.HomeDir, ".gitconfig")); err != nil {
			t.Errorf("gitconfig perms: %v", err)
		}
	}
}

// TestWizardIdempotent re-runs the wizard over a provisioned HOME: the
// .gitconfig content is unchanged and the run reports no writes.
func TestWizardIdempotent(t *testing.T) {
	requireGit(t)
	script := "Ada Lovelace\nada@example.com\n\n"
	opts, _ := newTestOptions(t, script)
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("first run: %v", err)
	}
	gitconfig := filepath.Join(opts.HomeDir, ".gitconfig")
	before, err := os.ReadFile(gitconfig)
	if err != nil {
		t.Fatal(err)
	}

	opts2, out2 := newTestOptions(t, script)
	opts2.ConfigPath = opts.ConfigPath
	opts2.HomeDir = opts.HomeDir
	if err := Run(context.Background(), opts2); err != nil {
		t.Fatalf("second run: %v", err)
	}
	after, err := os.ReadFile(gitconfig)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("gitconfig changed across idempotent re-run:\nbefore %q\nafter  %q", before, after)
	}
	if !strings.Contains(out2.String(), "identity unchanged") {
		t.Errorf("second run should report identity unchanged:\n%s", out2.String())
	}
}

// TestWizardNeverClobbers checks that pre-existing operator files (config
// file, .gitconfig with extra sections) survive the wizard untouched.
func TestWizardNeverClobbers(t *testing.T) {
	requireGit(t)
	opts, _ := newTestOptions(t, "\n\n\n") // accept all defaults, no hosts
	if err := os.MkdirAll(opts.HomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	custom := "[user]\n\tname = Custom Operator\n\temail = custom@example.org\n[core]\n\teditor = vim\n"
	gitconfig := filepath.Join(opts.HomeDir, ".gitconfig")
	if err := os.WriteFile(gitconfig, []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}
	configContent := "{\"server\": {\"listen\": \"127.0.0.1:8765\"}}"
	if err := os.WriteFile(opts.ConfigPath, []byte(configContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	b, err := os.ReadFile(gitconfig)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != custom {
		t.Errorf("existing .gitconfig was modified:\n%s", b)
	}
	b, err = os.ReadFile(opts.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != configContent {
		t.Errorf("existing config file was modified:\n%s", b)
	}
}

// TestWizardHTTPS checks the HTTPS offer: credential.helper=store is set
// when unset, a 0600 .git-credentials is created carrying the inert per-host
// template comment, and the edit/verify guidance is printed.
func TestWizardHTTPS(t *testing.T) {
	requireGit(t)
	// name, email, hosts, forge type (default), ssh=no, https=yes
	opts, out := newTestOptions(t, "\n\ngithub.com\n\nn\ny\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	gx, err := gitx.New(gitx.Options{HomeDir: opts.HomeDir})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	r, err := gx.Git(context.Background(), gx.Home, "config", "--global", "credential.helper")
	if err != nil || strings.TrimSpace(r.Stdout) != "store" {
		t.Errorf("credential.helper = %q, err=%v", r.Stdout, err)
	}
	credPath := filepath.Join(opts.HomeDir, ".git-credentials")
	fi, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf(".git-credentials: %v", err)
	}
	if fi.Size() == 0 {
		t.Errorf(".git-credentials should carry the per-host template comment")
	}
	if runtime.GOOS != "windows" {
		if err := gitx.CheckPerms(credPath); err != nil {
			t.Errorf(".git-credentials perms: %v", err)
		}
	}
	b, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "# github.com: replace this line with https://<your-username>:<your-token>@github.com"
	if !strings.Contains(string(b), want) {
		t.Errorf(".git-credentials missing the github.com template comment:\n%s", b)
	}
	if !strings.Contains(out.String(), "appended inert github.com template comment") {
		t.Errorf("output missing template notice:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "verify: HOME=") {
		t.Errorf("output missing verify command:\n%s", out.String())
	}
}

// TestWizardHTTPSTemplatePerHost checks every host gets its own inert
// template comment in the shared .git-credentials (host #2+ used to get
// nothing), and that re-runs never duplicate or modify them.
func TestWizardHTTPSTemplatePerHost(t *testing.T) {
	requireGit(t)
	// name, email, hosts, then per host: forge type (default), ssh=no, https=yes
	script := "\n\ngithub.com,gitlab.com\n\nn\ny\n\nn\ny\n"
	opts, _ := newTestOptions(t, script)
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	credPath := filepath.Join(opts.HomeDir, ".git-credentials")
	read := func() string {
		b, err := os.ReadFile(credPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	content := read()
	for _, host := range []string{"github.com", "gitlab.com"} {
		if got := strings.Count(content, "# "+host+": replace this line"); got != 1 {
			t.Errorf("template count for %s = %d, want 1:\n%s", host, got, content)
		}
	}
	// Re-run against the same HOME: idempotent, nothing modified.
	opts2, out2 := newTestOptions(t, script)
	opts2.HomeDir = opts.HomeDir
	opts2.ConfigPath = opts.ConfigPath
	if err := Run(context.Background(), opts2); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if content2 := read(); content2 != content {
		t.Errorf("re-run modified .git-credentials:\nbefore:\n%s\nafter:\n%s", content, content2)
	}
	if !strings.Contains(out2.String(), "already has a line for github.com") {
		t.Errorf("re-run output should note existing lines:\n%s", out2.String())
	}
}

// TestWizardHTTPSKeepsRealCredentialLine checks an operator's real credential
// line for a host satisfies the template check (no comment appended for that
// host, line untouched), while other hosts still get their template.
func TestWizardHTTPSKeepsRealCredentialLine(t *testing.T) {
	requireGit(t)
	opts, out := newTestOptions(t, "\n\ngithub.com,gitlab.com\n\nn\ny\n\nn\ny\n")
	if err := os.MkdirAll(opts.HomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	real := "https://alice:secret-token@github.com\n"
	credPath := filepath.Join(opts.HomeDir, ".git-credentials")
	if err := os.WriteFile(credPath, []byte(real), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	b, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(b)
	if !strings.HasPrefix(content, real) {
		t.Errorf("real credential line was modified:\n%s", content)
	}
	if strings.Contains(content, "# github.com:") {
		t.Errorf("template appended despite existing real line:\n%s", content)
	}
	if !strings.Contains(content, "# gitlab.com: replace this line") {
		t.Errorf("gitlab.com template missing:\n%s", content)
	}
	if !strings.Contains(out.String(), "already has a line for github.com") {
		t.Errorf("output should note the existing github.com line:\n%s", out.String())
	}
}

// TestWizardHTTPSKeepsExistingHelper checks an operator's existing
// credential helper is never overridden.
func TestWizardHTTPSKeepsExistingHelper(t *testing.T) {
	requireGit(t)
	opts, out := newTestOptions(t, "\n\ngithub.com\n\nn\ny\n")
	if err := os.MkdirAll(opts.HomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	custom := "[credential]\n\thelper = cache\n"
	if err := os.WriteFile(filepath.Join(opts.HomeDir, ".gitconfig"), []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	gx, err := gitx.New(gitx.Options{HomeDir: opts.HomeDir})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	r, err := gx.Git(context.Background(), gx.Home, "config", "--global", "credential.helper")
	if err != nil || strings.TrimSpace(r.Stdout) != "cache" {
		t.Errorf("credential.helper = %q, err=%v — existing helper must be kept", r.Stdout, err)
	}
	if !strings.Contains(out.String(), "leaving it untouched") {
		t.Errorf("output should note the existing helper:\n%s", out.String())
	}
	// A non-store helper never reads .git-credentials: no template comment
	// may be appended, and the output must not point the operator at the
	// file their setup does not use.
	b, err := os.ReadFile(filepath.Join(opts.HomeDir, ".git-credentials"))
	if err != nil {
		t.Fatalf(".git-credentials: %v", err)
	}
	if strings.Contains(string(b), "# github.com:") {
		t.Errorf("template appended despite non-store helper:\n%s", b)
	}
	if strings.Contains(out.String(), "replace the github.com comment line") {
		t.Errorf("output points at .git-credentials despite non-store helper:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "does not read") {
		t.Errorf("output should explain the helper does not read .git-credentials:\n%s", out.String())
	}
}

// TestWizardInvalidHostSkipped checks an invalid hostname is skipped with a
// message rather than flowing into files or argv.
func TestWizardInvalidHostSkipped(t *testing.T) {
	requireGit(t)
	opts, out := newTestOptions(t, "\n\nbad host;rm\n\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "skipping") {
		t.Errorf("output should report the skipped host:\n%s", out.String())
	}
}
