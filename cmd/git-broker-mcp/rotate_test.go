package main

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/config"
)

const (
	oldReaderSecret = "old-reader-secret-0001"
	oldWriterSecret = "old-writer-secret-0002"
)

func writeRotateTestConfig(t *testing.T) (string, *config.Config) {
	t.Helper()
	root := t.TempDir()
	scanRoot := filepath.Join(root, "repos")
	if err := os.Mkdir(scanRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Server: config.ServerConfig{Listen: "127.0.0.1:8765", Endpoint: "/mcp"},
		Scan:   config.ScanConfig{Roots: []string{scanRoot}, MaxDepth: 3},
		HostIdentity: config.HostIdentity{
			Name:  "Test Broker",
			Email: "broker@example.com",
		},
		Tokens: map[string]config.Token{
			"reader": {
				Secret: oldReaderSecret,
				Repos:  map[string]string{"github.com/org/app": "read"},
			},
			"writer": {
				Secret: oldWriterSecret,
				Repos:  map[string]string{"github.com/org/app": "read+commit"},
			},
		},
		Audit: config.AuditConfig{Path: filepath.Join(root, "audit.jsonl")},
	}
	path := filepath.Join(root, "config.json")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("save fixture: %v", err)
	}
	return path, cfg
}

func printedNewSecret(t *testing.T, output string) string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if secret, ok := strings.CutPrefix(line, "New secret: "); ok {
			return secret
		}
	}
	t.Fatalf("output has no new secret line:\n%s", output)
	return ""
}

func TestRotateTokenSecretConfirmed(t *testing.T) {
	path, fixture := writeRotateTestConfig(t)
	var stdout, stderr bytes.Buffer
	code := runRotateToken(
		[]string{"--config-file", path, "reader"},
		strings.NewReader("yes\n"),
		&stdout,
		&stderr,
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("unexpected stderr:\n%s", stderr.String())
	}
	output := stdout.String()
	if !strings.Contains(output, `Rotate secret for token "reader"? [y/N]:`) {
		t.Errorf("confirmation prompt missing:\n%s", output)
	}
	if !strings.Contains(output, "Restart the broker") {
		t.Errorf("restart reminder missing:\n%s", output)
	}
	newSecret := printedNewSecret(t, output)
	decoded, err := hex.DecodeString(newSecret)
	if err != nil || len(decoded) != tokenSecretBytes {
		t.Fatalf("new secret is not %d random bytes encoded as hex: %q", tokenSecretBytes, newSecret)
	}
	if newSecret == oldReaderSecret {
		t.Fatal("secret was not changed")
	}

	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("load rotated config: %v", err)
	}
	if got := loaded.Tokens["reader"].Secret; got != newSecret {
		t.Errorf("saved secret does not match printed secret")
	}
	if got := loaded.Tokens["writer"].Secret; got != oldWriterSecret {
		t.Errorf("unrelated token secret changed")
	}
	if got := loaded.Tokens["reader"].Repos["github.com/org/app"]; got != "read" {
		t.Errorf("token grants changed: %q", got)
	}
	if len(loaded.Scan.Roots) != 1 || loaded.Scan.Roots[0] != fixture.Scan.Roots[0] {
		t.Errorf("scan roots changed: %v", loaded.Scan.Roots)
	}

	auditData, err := os.ReadFile(fixture.Audit.Path)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	auditText := string(auditData)
	if !strings.Contains(auditText, `"tool":"config_token_rotate"`) ||
		!strings.Contains(auditText, `"token_id":"reader"`) {
		t.Errorf("rotation audit event missing:\n%s", auditText)
	}
	if strings.Contains(auditText, newSecret) || strings.Contains(auditText, oldReaderSecret) {
		t.Errorf("audit log contains a token secret:\n%s", auditText)
	}
}

func TestRotateTokenSecretDeclined(t *testing.T) {
	path, fixture := writeRotateTestConfig(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runRotateToken(
		[]string{"--config-file", path, "reader"},
		strings.NewReader("n\n"),
		&stdout,
		&stderr,
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Cancelled; no changes made.") {
		t.Errorf("cancellation message missing:\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), "New secret:") {
		t.Errorf("secret printed despite cancellation:\n%s", stdout.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("config changed despite cancellation")
	}
	if _, err := os.Stat(fixture.Audit.Path); !os.IsNotExist(err) {
		t.Errorf("audit log created despite cancellation: %v", err)
	}
}

func TestRotateTokenSecretMissingConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	var stdout, stderr bytes.Buffer
	code := runRotateToken(
		[]string{"--config-file", missing, "reader"},
		strings.NewReader("y\n"),
		&stdout,
		&stderr,
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "rotate-token requires an existing config") {
		t.Errorf("missing-config error unclear:\n%s", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("prompted despite missing config:\n%s", stdout.String())
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("missing config was created: %v", err)
	}
}

func TestRotateTokenSecretUnknownToken(t *testing.T) {
	path, _ := writeRotateTestConfig(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runRotateToken(
		[]string{"--config-file", path, "missing"},
		strings.NewReader("y\n"),
		&stdout,
		&stderr,
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), `token "missing" not found`) {
		t.Errorf("unknown-token error unclear:\n%s", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("prompted for unknown token:\n%s", stdout.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("config changed for unknown token")
	}
}

func TestRotateTokenWiring(t *testing.T) {
	code, errOut := captureStderr(t, func() int { return run([]string{"rotate-token"}) })
	if code != 2 || !strings.Contains(errOut, "usage: git-broker-mcp rotate-token") {
		t.Errorf("missing token ID: code=%d stderr=%q", code, errOut)
	}
	code, out := captureStdout(t, func() int { return run([]string{"help"}) })
	if code != 0 || !strings.Contains(out, "rotate-token") {
		t.Errorf("help should list rotate-token: code=%d\n%s", code, out)
	}
}
