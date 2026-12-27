package provision

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/provision/fakessh"
)

// TestMain turns this test binary into the fake ssh-keygen/ssh-keyscan
// when the wizard under test runs the installed copies (see
// internal/provision/fakessh).
func TestMain(m *testing.M) {
	fakessh.Dispatch(os.Args)
	os.Exit(m.Run())
}

// newSSHTestOptions builds Options with the fake ssh tooling installed and
// returns the options, the output buffer, and the fake bin dir.
func newSSHTestOptions(t *testing.T, script string) (Options, *bytes.Buffer) {
	t.Helper()
	requireGit(t) // identityStep constructs the gitx executor (real git)
	opts, out := newTestOptions(t, script)
	fakebin := filepath.Join(t.TempDir(), "fakebin")
	keygen, keyscan := fakessh.Install(t, fakebin)
	opts.SSHKeygenPath = keygen
	opts.SSHKeyscanPath = keyscan
	return opts, out
}

// callsFor returns the recorded fake calls for one tool.
func callsFor(t *testing.T, home, tool string) []fakessh.CallRecord {
	t.Helper()
	var out []fakessh.CallRecord
	for _, c := range fakessh.ReadCalls(t, home) {
		if c.Tool == tool {
			out = append(out, c)
		}
	}
	return out
}

// TestSSHKeygenArgvSafetyDefaults drives the full guided key generation
// and locks the settled ssh-keygen safety defaults: direct argv, -t
// ed25519, per-host filename, -N "" (empty passphrase), -C comment, -q.
func TestSSHKeygenArgvSafetyDefaults(t *testing.T) {
	// name, email, hosts, forge(default), ssh=yes, keygen=yes, keyscan=no, https=no
	opts, out := newSSHTestOptions(t, "\n\ngithub.com\n\ny\ny\nn\nn\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	home := opts.HomeDir
	keyPath := filepath.Join(home, ".ssh", "id_ed25519_github.com")

	calls := callsFor(t, home, "ssh-keygen")
	if len(calls) != 1 {
		t.Fatalf("ssh-keygen calls = %d, want 1: %+v", len(calls), calls)
	}
	want := []string{"-t", "ed25519", "-f", keyPath, "-N", "", "-C", "git-broker-mcp github.com", "-q"}
	got := calls[0].Argv
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("ssh-keygen argv = %q, want %q", got, want)
	}

	// Keypair written by the fake; private key permissions verified.
	if !exists(keyPath) || !exists(keyPath+".pub") {
		t.Errorf("expected keypair at %s", keyPath)
	}
	if runtime.GOOS != "windows" {
		if err := gitx.CheckPerms(keyPath); err != nil {
			t.Errorf("private key perms: %v", err)
		}
	}

	// Host block appended with absolute IdentityFile + IdentitiesOnly.
	cfg, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		t.Fatalf("read .ssh/config: %v", err)
	}
	for _, want := range []string{"Host github.com", "IdentityFile " + keyPath, "IdentitiesOnly yes"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf(".ssh/config missing %q:\n%s", want, cfg)
		}
	}
	if runtime.GOOS != "windows" {
		if err := gitx.CheckPerms(filepath.Join(home, ".ssh", "config")); err != nil {
			t.Errorf(".ssh/config perms: %v", err)
		}
	}

	// Public key + forge next steps printed.
	outStr := out.String()
	for _, want := range []string{"public key", "ssh-ed25519 AAAAC3", "deploy/user key on github.com"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("output missing %q:\n%s", want, outStr)
		}
	}
}

// TestSSHKeygenRefusesExistingKey checks a pre-existing key is never
// overwritten and no keygen runs; the Host block is still added for it.
func TestSSHKeygenRefusesExistingKey(t *testing.T) {
	opts, out := newSSHTestOptions(t, "\n\ngithub.com\n\ny\nn\nn\n")
	sshDir := filepath.Join(opts.HomeDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(sshDir, "id_ed25519_github.com")
	orig := "OPERATOR-KEY\n"
	if err := os.WriteFile(keyPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath+".pub", []byte("ssh-ed25519 AAAA operator\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// name, email, hosts, forge(default), ssh=yes, keyscan=no, https=no
	// (no keygen prompt: the key already exists)
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if calls := callsFor(t, opts.HomeDir, "ssh-keygen"); len(calls) != 0 {
		t.Errorf("ssh-keygen must not run for an existing key: %+v", calls)
	}
	b, err := os.ReadFile(keyPath)
	if err != nil || string(b) != orig {
		t.Errorf("existing key modified: %q err=%v", b, err)
	}
	if !strings.Contains(out.String(), "already exists") {
		t.Errorf("output should note the existing key:\n%s", out.String())
	}
	cfg, err := os.ReadFile(filepath.Join(sshDir, "config"))
	if err != nil || !strings.Contains(string(cfg), "Host github.com") {
		t.Errorf("Host block should be added for the pre-existing key: %q err=%v", cfg, err)
	}
}

// TestGenerateKeyRefusesClobber is the defense-in-depth unit check:
// generateKey itself refuses an existing target before resolving binaries.
func TestGenerateKeyRefusesClobber(t *testing.T) {
	home := t.TempDir()
	keyPath := filepath.Join(home, "id_ed25519_x")
	if err := os.WriteFile(keyPath, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w := &wizard{
		ctx:  context.Background(),
		opts: Options{ConfigPath: filepath.Join(home, "config.json"), HomeDir: home},
		st:   State{HomeDir: home},
		in:   bufio.NewReader(strings.NewReader("")),
		out:  &out,
	}
	if err := w.generateKey("example.com", keyPath); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Errorf("err = %v, want refusal", err)
	}
}

// TestSSHHostBlockIdempotent re-runs the wizard: the Host block is not
// duplicated and .ssh/config is byte-identical after the second run.
func TestSSHHostBlockIdempotent(t *testing.T) {
	opts, _ := newSSHTestOptions(t, "\n\ngithub.com\n\ny\ny\nn\nn\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("first run: %v", err)
	}
	cfgPath := filepath.Join(opts.HomeDir, ".ssh", "config")
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Second run: key exists (no keygen prompt), keyscan=no, https=no.
	opts2, out2 := newSSHTestOptions(t, "\n\ngithub.com\n\ny\nn\nn\n")
	opts2.ConfigPath = opts.ConfigPath
	opts2.HomeDir = opts.HomeDir
	opts2.SSHKeygenPath = opts.SSHKeygenPath
	opts2.SSHKeyscanPath = opts.SSHKeyscanPath
	if err := Run(context.Background(), opts2); err != nil {
		t.Fatalf("second run: %v", err)
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf(".ssh/config changed across re-run:\nbefore %q\nafter  %q", before, after)
	}
	if n := strings.Count(string(after), "Host github.com"); n != 1 {
		t.Errorf("Host block count = %d, want 1", n)
	}
	if !strings.Contains(out2.String(), "leaving it untouched") {
		t.Errorf("second run should note the existing Host block:\n%s", out2.String())
	}
}

// TestSSHKeyscanDefaultNo locks the manual-first default: an empty answer
// at the keyscan prompt (default No) declines automation, prints the full
// manual procedure with out-of-band verification emphasis and the docs
// link, and runs no scan.
func TestSSHKeyscanDefaultNo(t *testing.T) {
	// name, email, hosts, forge(default), ssh=yes, keygen=yes, keyscan=EMPTY
	// (accepts the default No), https=no
	opts, out := newSSHTestOptions(t, "\n\ngithub.com\n\ny\ny\n\nn\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	home := opts.HomeDir
	if calls := callsFor(t, home, "ssh-keyscan"); len(calls) != 0 {
		t.Errorf("default No must not scan: %+v", calls)
	}
	if exists(filepath.Join(home, ".ssh", "known_hosts")) {
		t.Error("known_hosts must not be created when keyscan is declined")
	}
	outStr := out.String()
	for _, want := range []string{
		"via ssh-keyscan (network; trust-on-first-use", // risk stated in the prompt
		"[y/N]",             // default No visible in the prompt
		"OUT OF BAND",       // manual procedure emphasizes out-of-band verification
		"man-in-the-middle", // TOFU/MITM risk stated
		"ssh-keygen -lf",    // verification command
		"docs/configuration.md#manually-provisioning-ssh-known_hosts", // docs link
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("output missing %q:\n%s", want, outStr)
		}
	}
}

// TestSSHKeyscanFlow checks the guided known_hosts step (explicit Yes):
// ssh-keyscan argv, fingerprint display via ssh-keygen -lf, TOFU warning,
// and the appended known_hosts entry (0600).
func TestSSHKeyscanFlow(t *testing.T) {
	// name, email, hosts, forge(default), ssh=yes, keygen=yes, keyscan=yes, https=no
	opts, out := newSSHTestOptions(t, "\n\ngithub.com\n\ny\ny\ny\nn\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	home := opts.HomeDir

	scan := callsFor(t, home, "ssh-keyscan")
	if len(scan) != 1 || len(scan[0].Argv) != 1 || scan[0].Argv[0] != "github.com" {
		t.Errorf("ssh-keyscan calls = %+v, want one call with argv [github.com]", scan)
	}
	// Fingerprint display: ssh-keygen -lf <tempfile> after the scan.
	keygenCalls := callsFor(t, home, "ssh-keygen")
	if len(keygenCalls) != 2 {
		t.Fatalf("ssh-keygen calls = %d, want 2 (keygen + -lf): %+v", len(keygenCalls), keygenCalls)
	}
	if keygenCalls[1].Argv[0] != "-lf" {
		t.Errorf("second ssh-keygen call argv = %q, want -lf first", keygenCalls[1].Argv)
	}

	khPath := filepath.Join(home, ".ssh", "known_hosts")
	b, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	if !strings.Contains(string(b), "github.com ssh-ed25519 AAAAC3") {
		t.Errorf("known_hosts missing the scanned entry:\n%s", b)
	}
	if runtime.GOOS != "windows" {
		if err := gitx.CheckPerms(khPath); err != nil {
			t.Errorf("known_hosts perms: %v", err)
		}
	}
	outStr := out.String()
	for _, want := range []string{"trust-on-first-use", "fingerprint:", "verify it against"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("output missing %q:\n%s", want, outStr)
		}
	}
}

// TestSSHKeyscanIdempotent checks a host that already has a known_hosts
// entry is left untouched and not re-scanned.
func TestSSHKeyscanIdempotent(t *testing.T) {
	opts, out := newSSHTestOptions(t, "\n\ngithub.com\n\ny\nn\ny\nn\n")
	sshDir := filepath.Join(opts.HomeDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	khPath := filepath.Join(sshDir, "known_hosts")
	orig := "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAlreadyThere\n"
	if err := os.WriteFile(khPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	// name, email, hosts, forge(default), ssh=yes, keygen=no, keyscan=yes, https=no
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if calls := callsFor(t, opts.HomeDir, "ssh-keyscan"); len(calls) != 0 {
		t.Errorf("ssh-keyscan must not run for a known host: %+v", calls)
	}
	b, err := os.ReadFile(khPath)
	if err != nil || string(b) != orig {
		t.Errorf("known_hosts modified: %q err=%v", b, err)
	}
	if !strings.Contains(out.String(), "already has an entry") {
		t.Errorf("output should note the existing entry:\n%s", out.String())
	}
}

// TestSSHKeyscanFailure checks a failed scan aborts with a clear error
// (re-run is idempotent).
func TestSSHKeyscanFailure(t *testing.T) {
	opts, _ := newSSHTestOptions(t, "\n\ngithub.com\n\ny\ny\ny\nn\n")
	if err := os.MkdirAll(opts.HomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.HomeDir, "fakessh-keyscan-fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "ssh-keyscan") {
		t.Errorf("err = %v, want an ssh-keyscan failure", err)
	}
}

// TestSSHManualPath checks the skip path: manual instructions printed, no
// fake tooling invoked, no .ssh/config written.
func TestSSHManualPath(t *testing.T) {
	opts, out := newSSHTestOptions(t, "\n\ngithub.com\n\nn\nn\n")
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	outStr := out.String()
	for _, want := range []string{"ssh-keygen -t ed25519", "known_hosts", "BatchMode=yes"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("manual instructions missing %q:\n%s", want, outStr)
		}
	}
	if calls := fakessh.ReadCalls(t, opts.HomeDir); len(calls) != 0 {
		t.Errorf("no fake tooling should run on the manual path: %+v", calls)
	}
	if exists(filepath.Join(opts.HomeDir, ".ssh", "config")) {
		t.Error(".ssh/config must not be created on the manual path")
	}
}

// TestNoInputSkipsKeyscanByDefault locks the --no-input default: no host
// loop, no scan, manual known_hosts instructions with the docs link.
// Needs no git (no executor is constructed on this path).
func TestNoInputSkipsKeyscanByDefault(t *testing.T) {
	opts, out := newTestOptions(t, "")
	opts.NoInput = true
	fakebin := filepath.Join(t.TempDir(), "fakebin")
	keygen, keyscan := fakessh.Install(t, fakebin)
	opts.SSHKeygenPath = keygen
	opts.SSHKeyscanPath = keyscan
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if calls := fakessh.ReadCalls(t, opts.HomeDir); len(calls) != 0 {
		t.Errorf("--no-input must not scan without explicit opt-in: %+v", calls)
	}
	if exists(filepath.Join(opts.HomeDir, ".ssh", "known_hosts")) {
		t.Error("known_hosts must not be created by default in --no-input mode")
	}
	outStr := out.String()
	for _, want := range []string{
		"docs/configuration.md#manually-provisioning-ssh-known_hosts",
		"trust-on-first-use",
		"--keyscan <host>", // opt-in mentioned
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("output missing %q:\n%s", want, outStr)
		}
	}
}

// TestNoInputKeyscanOptIn checks the explicit opt-in: --no-input with
// --keyscan hosts scans exactly those hosts (warning + fingerprint
// displayed), skips invalid hostnames, and still prints manual instructions.
func TestNoInputKeyscanOptIn(t *testing.T) {
	opts, out := newSSHTestOptions(t, "")
	opts.NoInput = true
	opts.KeyscanHosts = []string{"github.com", "bad host"}
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	home := opts.HomeDir
	scan := callsFor(t, home, "ssh-keyscan")
	if len(scan) != 1 || len(scan[0].Argv) != 1 || scan[0].Argv[0] != "github.com" {
		t.Errorf("ssh-keyscan calls = %+v, want one call for github.com only", scan)
	}
	khPath := filepath.Join(home, ".ssh", "known_hosts")
	b, err := os.ReadFile(khPath)
	if err != nil || !strings.Contains(string(b), "github.com ssh-ed25519") {
		t.Errorf("known_hosts missing the scanned entry: %q err=%v", b, err)
	}
	outStr := out.String()
	for _, want := range []string{
		"explicitly enabled for github.com via --keyscan",
		"skipping --keyscan \"bad host\"", // invalid hostname skipped, not fatal
		"trust-on-first-use",              // warning printed before scanning
		"fingerprint:",                    // fingerprint displayed
		"docs/configuration.md#manually-provisioning-ssh-known_hosts",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("output missing %q:\n%s", want, outStr)
		}
	}
}

func TestHasHostBlock(t *testing.T) {
	cfg := "# comment\nHost github.com\n    IdentityFile /x\n\nHost git.example.com other.org\n    IdentitiesOnly yes\n"
	for _, host := range []string{"github.com", "GITHub.com", "git.example.com", "other.org"} {
		if !hasHostBlock(cfg, host) {
			t.Errorf("hasHostBlock(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"gitlab.com", "github.com.evil.org", "ample.com"} {
		if hasHostBlock(cfg, host) {
			t.Errorf("hasHostBlock(%q) = true, want false", host)
		}
	}
	if hasHostBlock("", "github.com") {
		t.Error("empty config: want false")
	}
}

func TestKnownHostsHas(t *testing.T) {
	data := "# comment\ngithub.com ssh-ed25519 AAAA\n|1|hashed== ssh-ed25519 BBBB\n"
	if !knownHostsHas(data, "github.com") {
		t.Error("plaintext entry not found")
	}
	if knownHostsHas(data, "gitlab.com") {
		t.Error("unexpected match")
	}
	// Hashed entries cannot be matched lexically (documented limitation):
	// their first field is the |1| marker, never a real hostname, so they
	// neither match nor block a plaintext re-scan of the same host.
	if knownHostsHas(data, "some-host.example.com") {
		t.Error("hashed line must not match a real hostname")
	}
}
