package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/config"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// captureStderr runs f with os.Stderr redirected to a pipe and returns
// f's result plus everything written to stderr.
func captureStderr(t *testing.T, f func() int) (int, string) {
	t.Helper()
	return captureStream(t, &os.Stderr, f)
}

// captureStream redirects *stream to a pipe, runs f, and returns f's
// result plus everything written to it. The pipe is drained in a
// goroutine: writing more than the OS pipe buffer while nobody reads
// would block f forever (this deadlocked TestInitWiring once init's
// --no-input output grew past the buffer).
func captureStream(t *testing.T, stream **os.File, f func() int) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := *stream
	*stream = w
	defer func() { *stream = old }()

	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	code := f()
	w.Close()
	*stream = old
	out := <-done
	r.Close()
	return code, out
}

func TestUnknownSubcommand(t *testing.T) {
	code, out := captureStderr(t, func() int { return run([]string{"bogus"}) })
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if !strings.Contains(out, "unknown subcommand") {
		t.Errorf("stderr = %q", out)
	}
}

// TestConfigRefusesCorruptConfig checks the config subcommand fails fast on
// an unparseable existing config, before any server starts (the happy path
// — editor serves, saves, exits — is covered in internal/configui).
func TestConfigRefusesCorruptConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := captureStderr(t, func() int {
		return run([]string{"config", "--config-file", path, "--no-browser"})
	})
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(out, "unusable") {
		t.Errorf("stderr should refuse the corrupt config, got: %q", out)
	}
}

func TestConfigListenAddr(t *testing.T) {
	tests := []struct {
		port    int
		want    string
		wantErr bool
	}{
		{port: 0, want: "127.0.0.1:0"},
		{port: 8877, want: "127.0.0.1:8877"},
		{port: 65535, want: "127.0.0.1:65535"},
		{port: -1, wantErr: true},
		{port: 65536, wantErr: true},
	}
	for _, tt := range tests {
		got, err := configListenAddr(tt.port)
		if tt.wantErr {
			if err == nil {
				t.Errorf("configListenAddr(%d) = %q, want error", tt.port, got)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("configListenAddr(%d) = %q, %v; want %q", tt.port, got, err, tt.want)
		}
	}
}

// TestConfigListenAddrFixedPort proves the --port feature end to end at unit
// level: the address configListenAddr builds for a fixed port must actually
// bind, not merely string-match (TestConfigListenAddr pins the string form).
// Keep this test — without it the fixed-port bind path stays unverified.
// The free port comes from binding port 0 and releasing it, so another process
// can grab it before the re-bind; retry with a fresh port (capped) rather than
// flake.
func TestConfigListenAddrFixedPort(t *testing.T) {
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserve port: %v", err)
		}
		port := probe.Addr().(*net.TCPAddr).Port
		if err := probe.Close(); err != nil {
			t.Fatalf("release port: %v", err)
		}

		addr, err := configListenAddr(port)
		if err != nil {
			t.Fatalf("configListenAddr: %v", err)
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			if attempt < maxAttempts {
				continue // port stolen between release and re-bind; try a fresh one
			}
			t.Fatalf("listen on selected fixed port after %d attempts: %v", maxAttempts, err)
		}
		defer ln.Close()
		if got := ln.Addr().String(); got != addr {
			t.Errorf("listener address = %q, want %q", got, addr)
		}
		return
	}
}

func TestConfigRejectsInvalidPort(t *testing.T) {
	for _, args := range [][]string{
		{"config", "--port", "-1"},
		{"config", "--port", "65536"},
		{"config", "--port", "not-a-number"},
	} {
		code, out := captureStderr(t, func() int { return run(args) })
		if code != 2 {
			t.Errorf("run(%v) exit code = %d, want 2; stderr=%q", args, code, out)
		}
		if out == "" {
			t.Errorf("run(%v) produced no error output", args)
		}
	}
}

func TestServeMissingConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-config.json")
	code, out := captureStderr(t, func() int {
		return run([]string{"serve", "--config-file", missing})
	})
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(out, "config file not found") || !strings.Contains(out, missing) {
		t.Errorf("stderr should name the missing file, got: %q", out)
	}
	if !strings.Contains(out, "--config-file") {
		t.Errorf("stderr should suggest the --config-file override, got: %q", out)
	}
	if !strings.Contains(out, "git-broker-mcp init") {
		t.Errorf("stderr should mention init before config, got: %q", out)
	}
}

func TestServeBadConfig(t *testing.T) {
	// A malformed config must fail with the parse error, not the not-found hint.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := captureStderr(t, func() int {
		return run([]string{"serve", "--config-file", path})
	})
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if strings.Contains(out, "config file not found") {
		t.Errorf("parse error must not be reported as not-found: %q", out)
	}
	if !strings.Contains(out, "parse config") {
		t.Errorf("stderr should contain the parse error, got: %q", out)
	}
}

func TestLogServeStartup(t *testing.T) {
	tests := []struct {
		name       string
		server     config.ServerConfig
		publicURL  string
		wantSource string
	}{
		{
			name: "configured public URL",
			server: config.ServerConfig{
				Listen:    "127.0.0.1:8765",
				Endpoint:  "/mcp",
				PublicURL: "https://192.168.1.203:8443",
			},
			publicURL:  "https://192.168.1.203:8443",
			wantSource: "config",
		},
		{
			name: "derived public URL",
			server: config.ServerConfig{
				Listen:   "127.0.0.1:8765",
				Endpoint: "/mcp",
			},
			publicURL:  "http://127.0.0.1:8765",
			wantSource: "derived",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(previous)

			logServeStartup(tt.server, tt.publicURL)
			out := buf.String()
			listenAt := strings.Index(out, "serving MCP")
			urlAt := strings.Index(out, "data-plane URL")
			if listenAt < 0 || urlAt < 0 || listenAt >= urlAt {
				t.Fatalf("startup logs missing or out of order:\n%s", out)
			}
			if strings.Count(out, "data-plane URL") != 1 {
				t.Errorf("expected one data-plane URL log:\n%s", out)
			}
			for _, want := range []string{"public_url=" + tt.publicURL, "source=" + tt.wantSource} {
				if !strings.Contains(out, want) {
					t.Errorf("startup log missing %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestPublicURLForLog(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"http://127.0.0.1:8765", "http://127.0.0.1:8765"},
		{
			"https://user:password@example.com:8443/private?token=secret#fragment",
			"https://example.com:8443",
		},
		{"://bad", "<invalid>"},
	}
	for _, tt := range tests {
		if got := publicURLForLog(tt.raw); got != tt.want {
			t.Errorf("publicURLForLog(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

// captureStdout runs f with os.Stdout redirected to a pipe and returns
// f's result plus everything written to stdout. Drained concurrently —
// see captureStream.
func captureStdout(t *testing.T, f func() int) (int, string) {
	t.Helper()
	return captureStream(t, &os.Stdout, f)
}

// TestHelpListsSubcommands checks the top-level help (any spelling) exits 0
// and mentions both subcommands plus the serve default.
func TestHelpListsSubcommands(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}} {
		code, out := captureStdout(t, func() int { return run(args) })
		if code != 0 {
			t.Errorf("run(%v) exit code = %d, want 0", args, code)
		}
		for _, want := range []string{"serve", "config", "rotate-token", "--port", "default subcommand"} {
			if !strings.Contains(out, want) {
				t.Errorf("run(%v) help missing %q:\n%s", args, want, out)
			}
		}
	}
}

// TestVersionFlag checks --version (any spelling) exits 0 and prints the
// build-time Version string ("dev" outside release builds, the release tag
// when GoReleaser's -X main.Version ldflag is set).
func TestVersionFlag(t *testing.T) {
	for _, args := range [][]string{{"--version"}, {"-version"}, {"version"}} {
		code, out := captureStdout(t, func() int { return run(args) })
		if code != 0 {
			t.Errorf("run(%v) exit code = %d, want 0", args, code)
		}
		if want := "git-broker-mcp " + Version; !strings.Contains(out, want) {
			t.Errorf("run(%v) output missing %q: %q", args, want, out)
		}
	}
}

// TestPrintUsageConfigFirst checks the usage text tells the user to run the
// config editor first when the config file is missing.
func TestPrintUsageConfigFirst(t *testing.T) {
	var buf bytes.Buffer
	printUsage(&buf)
	if !strings.Contains(buf.String(), "git-broker-mcp config") {
		t.Errorf("usage missing config hint:\n%s", buf.String())
	}
}

// TestGitIdentityHint checks the host_identity prefill helper: it reads
// user.name/user.email from the broker HOME's .gitconfig through the
// isolated executor, and yields empty fields when nothing is provisioned.
func TestGitIdentityHint(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}
	home := t.TempDir()
	gx, err := gitx.New(gitx.Options{HomeDir: home})
	if err != nil {
		t.Skipf("gitx.New: %v", err)
	}
	cfg := "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	hint := gitIdentityHint(context.Background(), gx)
	if hint.Name != "Ada Lovelace" || hint.Email != "ada@example.com" {
		t.Errorf("hint = %+v, want Ada Lovelace <ada@example.com>", hint)
	}

	// Empty broker HOME: unset keys yield empty fields, no error.
	gx2, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	hint2 := gitIdentityHint(context.Background(), gx2)
	if hint2.Name != "" || hint2.Email != "" {
		t.Errorf("hint = %+v, want empty", hint2)
	}
}

// TestInitWiring checks the init subcommand: help and the
// unknown-subcommand message list it, and a --no-input run creates the
// structure without writing the config file.
func TestInitWiring(t *testing.T) {
	code, out := captureStdout(t, func() int { return run([]string{"help"}) })
	if code != 0 || !strings.Contains(out, "init") {
		t.Errorf("help should list init: code=%d\n%s", code, out)
	}

	code, errOut := captureStderr(t, func() int { return run([]string{"bogus"}) })
	if code != 2 || !strings.Contains(errOut, "init") {
		t.Errorf("unknown-subcommand message should list init: code=%d stderr=%q", code, errOut)
	}

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	home := filepath.Join(dir, "home")
	code, out = captureStdout(t, func() int {
		return run([]string{"init", "--config-file", configPath, "--home-dir", home, "--no-input"})
	})
	if code != 0 {
		t.Errorf("init --no-input exit code = %d, want 0", code)
	}
	for _, p := range []string{home, filepath.Join(home, ".ssh"), filepath.Join(home, "askpass")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s: %v", p, err)
		}
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Errorf("init must not write the config file, stat err = %v", err)
	}
	if !strings.Contains(out, "docs/reverse-proxy.md") {
		t.Errorf("init output missing reverse-proxy pointer:\n%s", out)
	}
}

// TestBrokerHomeUnprovisioned checks the unprovisioned-HOME detection: no
// .gitconfig and no .ssh/ means unprovisioned; either one means provisioned.
func TestBrokerHomeUnprovisioned(t *testing.T) {
	home := t.TempDir()
	if !brokerHomeUnprovisioned(home) {
		t.Error("empty home should be unprovisioned")
	}
	if !brokerHomeUnprovisioned(filepath.Join(home, "missing")) {
		t.Error("nonexistent home should be unprovisioned")
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if brokerHomeUnprovisioned(home) {
		t.Error("home with .gitconfig should be provisioned")
	}
	if err := os.Remove(filepath.Join(home, ".gitconfig")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if brokerHomeUnprovisioned(home) {
		t.Error("home with .ssh/ should be provisioned")
	}
}

// TestInitHint checks the soft config-editor hint: it fires only when the
// config file is missing AND the broker HOME is unprovisioned, and it
// points at init without blocking (manual provisioning stays valid).
func TestInitHint(t *testing.T) {
	home := t.TempDir()
	notice := initHint(home, true)
	if !strings.Contains(notice, "git-broker-mcp init") {
		t.Errorf("notice should point at init, got: %q", notice)
	}
	if notice := initHint(home, false); notice != "" {
		t.Errorf("existing config must not hint, got: %q", notice)
	}
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if notice := initHint(home, true); notice != "" {
		t.Errorf("provisioned home must not hint, got: %q", notice)
	}
}

// TestInitKeyscanFlag checks the repeatable --keyscan flag: the list type
// accumulates values, and the wiring reaches provision (an invalid hostname
// is skipped before any binary resolves, so this test needs no network).
func TestInitKeyscanFlag(t *testing.T) {
	var f stringListFlag
	if err := f.Set("github.com"); err != nil {
		t.Fatal(err)
	}
	if err := f.Set("git.example.com"); err != nil {
		t.Fatal(err)
	}
	if got := f.String(); got != "github.com,git.example.com" {
		t.Errorf("String() = %q", got)
	}
	if len(f) != 2 {
		t.Errorf("len = %d, want 2", len(f))
	}

	dir := t.TempDir()
	code, out := captureStdout(t, func() int {
		return run([]string{"init", "--no-input",
			"--config-file", filepath.Join(dir, "config.json"),
			"--home-dir", filepath.Join(dir, "home"),
			"--keyscan", "bad host"}) // invalid: skipped before any scan
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if !strings.Contains(out, `skipping --keyscan "bad host"`) {
		t.Errorf("output should report the skipped --keyscan host:\n%s", out)
	}
}
