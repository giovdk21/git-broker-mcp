package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureStderr runs f with os.Stderr redirected to a pipe and returns
// f's result plus everything written to stderr.
func captureStderr(t *testing.T, f func() int) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()

	code := f()
	w.Close()
	os.Stderr = old

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("read stderr: %v", err)
	}
	r.Close()
	return code, buf.String()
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
