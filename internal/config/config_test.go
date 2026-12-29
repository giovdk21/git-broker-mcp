package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// validConfig returns a config that passes Validate, rooted at a real temp
// directory.
func validConfig(t *testing.T) *Config {
	t.Helper()
	root := t.TempDir()
	return &Config{
		Server: ServerConfig{
			Listen:         "127.0.0.1:8765",
			Endpoint:       "/mcp",
			AllowedOrigins: []string{"https://app.example.com"},
		},
		Scan: ScanConfig{
			Roots:    []string{root},
			MaxDepth: 3,
			Exclude:  []string{"**/node_modules/**"},
		},
		ForgeOverrides: map[string]string{"git.example.com": "gitlab"},
		HostIdentity:   HostIdentity{Name: "Host Broker", Email: "broker@host.local"},
		Tokens: map[string]Token{
			"agent-readonly": {
				Secret: "readonly-secret-0001",
				Repos:  map[string]string{"org/app": "read"},
			},
			"agent-ci": {
				Secret: "ci-secret-000000002",
				Repos:  map[string]string{"org/app": "read+commit+push+merge"},
				Push: &PushRules{
					Allow: []string{"feature/*", "agent/**"},
					Deny:  []string{"main", "master"},
				},
			},
		},
		Audit: AuditConfig{Path: filepath.Join(root, "audit.jsonl")},
	}
}

func writeConfigFile(t *testing.T, cfg *Config) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatalf("chmod: %v", err)
		}
	}
	return path
}

func TestDefaultPath(t *testing.T) {
	p, err := DefaultPath()
	if err != nil {
		t.Skipf("no user config dir on this system: %v", err)
	}
	if !filepath.IsAbs(p) {
		t.Errorf("DefaultPath() = %q, want absolute", p)
	}
	if filepath.Base(p) != "config.json" {
		t.Errorf("DefaultPath() = %q, want base name config.json", p)
	}
	if dir := filepath.Base(filepath.Dir(p)); dir != "git-broker-mcp" {
		t.Errorf("DefaultPath() = %q, want parent dir git-broker-mcp", p)
	}
	t.Logf("default config path on this system: %s", p)
}

func TestLoadValid(t *testing.T) {
	cfg := validConfig(t)
	path := writeConfigFile(t, cfg)
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Server.Listen != "127.0.0.1:8765" || got.Server.Endpoint != "/mcp" {
		t.Errorf("server config not round-tripped: %+v", got.Server)
	}
	if len(got.Tokens) != 2 {
		t.Errorf("expected 2 tokens, got %d", len(got.Tokens))
	}
	if got.Tokens["agent-ci"].Push == nil {
		t.Error("push rules missing after load")
	}
	if got.HostIdentity.String() != "Host Broker <broker@host.local>" {
		t.Errorf("host identity: %q", got.HostIdentity.String())
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	cfg := validConfig(t)
	path := writeConfigFile(t, cfg)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	raw["typo_field"] = true
	out, _ := json.Marshal(raw)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o600)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("expected unknown field error, got %v", err)
	}
}

func TestValidateFailures(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"missing listen", func(c *Config) { c.Server.Listen = "" }, "server.listen is required"},
		{"bad listen", func(c *Config) { c.Server.Listen = "no-port" }, "server.listen"},
		{"bad port", func(c *Config) { c.Server.Listen = "127.0.0.1:99999" }, "port must be 1-65535"},
		{"missing endpoint", func(c *Config) { c.Server.Endpoint = "" }, "server.endpoint is required"},
		{"relative endpoint", func(c *Config) { c.Server.Endpoint = "mcp" }, "server.endpoint"},
		{"traversal endpoint", func(c *Config) { c.Server.Endpoint = "/../mcp" }, "server.endpoint"},
		{"bad origin", func(c *Config) { c.Server.AllowedOrigins = []string{"nope"} }, "allowed_origins"},
		{"bad public_url scheme", func(c *Config) { c.Server.PublicURL = "ftp://host:8765" }, "public_url"},
		{"bad public_url path", func(c *Config) { c.Server.PublicURL = "http://host:8765/base" }, "public_url"},
		{"bad public_url host", func(c *Config) { c.Server.PublicURL = "http://" }, "public_url"},
		{"no roots", func(c *Config) { c.Scan.Roots = nil }, "scan.roots"},
		{"missing root", func(c *Config) { c.Scan.Roots = []string{filepath.Join(c.Scan.Roots[0], "does-not-exist")} }, "scan root"},
		{"negative depth", func(c *Config) { c.Scan.MaxDepth = -1 }, "max_depth"},
		{"bad exclude glob", func(c *Config) { c.Scan.Exclude = []string{"a/[bc"} }, "scan.exclude"},
		{"bad forge override", func(c *Config) { c.ForgeOverrides = map[string]string{"h": "bitbucket"} }, "forge_overrides"},
		{"missing name", func(c *Config) { c.HostIdentity.Name = "" }, "host_identity.name"},
		{"bad email", func(c *Config) { c.HostIdentity.Email = "not-an-email" }, "host_identity.email"},
		{"no tokens", func(c *Config) { c.Tokens = nil }, "tokens must define"},
		{"short secret", func(c *Config) {
			tok := c.Tokens["agent-ci"]
			tok.Secret = "short"
			c.Tokens["agent-ci"] = tok
		}, "at least 16 characters"},
		{"no repos", func(c *Config) {
			tok := c.Tokens["agent-ci"]
			tok.Repos = nil
			c.Tokens["agent-ci"] = tok
		}, "repos must grant"},
		{"bad tier", func(c *Config) {
			tok := c.Tokens["agent-ci"]
			tok.Repos = map[string]string{"org/app": "admin"}
			c.Tokens["agent-ci"] = tok
		}, "invalid tier"},
		{"old tier read+write", func(c *Config) {
			tok := c.Tokens["agent-ci"]
			tok.Repos = map[string]string{"org/app": "read+write"}
			c.Tokens["agent-ci"] = tok
		}, "invalid tier"},
		{"old tier read+write+merge", func(c *Config) {
			tok := c.Tokens["agent-ci"]
			tok.Repos = map[string]string{"org/app": "read+write+merge"}
			c.Tokens["agent-ci"] = tok
		}, "invalid tier"},
		{"bad push glob", func(c *Config) {
			tok := c.Tokens["agent-ci"]
			tok.Push = &PushRules{Allow: []string{"x/[bd"}}
			c.Tokens["agent-ci"] = tok
		}, "push.allow"},
		{"missing audit path", func(c *Config) { c.Audit.Path = "" }, "audit.path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig(t)
			tt.mutate(cfg)
			err := Validate(cfg)
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestLoadRefusesWorldReadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode-bit check is POSIX-only")
	}
	cfg := validConfig(t)
	path := writeConfigFile(t, cfg)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected refusal for world-readable config")
	}
	if !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("error should tell the operator how to fix it, got: %v", err)
	}
}

func TestSaveRoundTrip(t *testing.T) {
	cfg := validConfig(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	// Save twice: the second save must atomically replace the first
	// (exercises rename-over-existing on all platforms).
	for i := 0; i < 2; i++ {
		if err := Save(path, cfg); err != nil {
			t.Fatalf("Save #%d: %v", i+1, err)
		}
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
	if len(got.Tokens) != len(cfg.Tokens) {
		t.Errorf("tokens not round-tripped")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("saved config mode = %04o, want 0600", fi.Mode().Perm())
		}
	}
	// No temp files left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".config-") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}

func TestSaveRejectsInvalid(t *testing.T) {
	cfg := validConfig(t)
	cfg.Server.Listen = ""
	if err := Save(filepath.Join(t.TempDir(), "config.json"), cfg); err == nil {
		t.Error("expected validation error from Save")
	}
}

// TestSavePreservesExplicitEmptyDeny guards the semantic difference between
// an absent deny list (main/master default applies) and an explicit
// "deny": [] (protects nothing) across a save round-trip.
func TestSavePreservesExplicitEmptyDeny(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	// Explicit empty deny: protects nothing.
	explicit := validConfig(t)
	id := ""
	for k := range explicit.Tokens {
		id = k
	}
	tok := explicit.Tokens[id]
	tok.Push = &PushRules{Deny: []string{}}
	explicit.Tokens[id] = tok
	if err := Save(path, explicit); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"deny": []`) {
		t.Errorf("saved config lost the explicit empty deny:\n%s", data)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	g := got.Tokens[id]
	if g.Push == nil || g.Push.Deny == nil || len(g.Push.Deny) != 0 {
		t.Errorf("reloaded deny = %+v, want explicit empty (non-nil)", g.Push)
	}

	// Absent deny: the default must stay absent (nil) after a round-trip.
	absent := validConfig(t)
	tok = absent.Tokens[id]
	tok.Push = &PushRules{Allow: []string{"feature/*"}}
	absent.Tokens[id] = tok
	if err := Save(path, absent); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err = Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	g = got.Tokens[id]
	if g.Push == nil || g.Push.Deny != nil {
		t.Errorf("reloaded deny = %+v, want absent (nil)", g.Push)
	}
}

// TestWindowsPathJSONRoundTrip verifies that config paths with
// drive letters and backslashes (e.g. `D:\code`) survive
// JSON encoding exactly: no separator mangling, no escaping loss, in both
// directions. Validate is bypassed here (those paths need not exist on the
// test machine); the full Save/Load path is exercised on Windows CI where
// t.TempDir() itself returns backslash paths.
func TestWindowsPathJSONRoundTrip(t *testing.T) {
	cfg := validConfig(t)
	want := []string{`D:\code`, `C:\Users\op\repos`, `D:\code\with space`, "/srv/repos", "relative/dir"}
	cfg.Scan.Roots = want
	cfg.Git.Binary = `C:\tools\git\bin\git.exe`
	cfg.Forge.GHBinary = `C:\tools\gh\bin\gh.exe`
	cfg.Audit.Path = `D:\logs\audit.jsonl`

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// The file must contain the escaped backslashes, not mangled paths.
	if !strings.Contains(string(data), `D:\\code`) {
		t.Errorf("marshaled JSON does not contain escaped D:\\code: %s", data)
	}
	var back Config
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(back.Scan.Roots, want) {
		t.Errorf("roots round-trip = %q, want %q", back.Scan.Roots, want)
	}
	if back.Git.Binary != `C:\tools\git\bin\git.exe` {
		t.Errorf("git.binary round-trip = %q", back.Git.Binary)
	}
	if back.Forge.GHBinary != `C:\tools\gh\bin\gh.exe` {
		t.Errorf("forge.gh_binary round-trip = %q", back.Forge.GHBinary)
	}
	if back.Audit.Path != `D:\logs\audit.jsonl` {
		t.Errorf("audit.path round-trip = %q", back.Audit.Path)
	}

	// Forward-slash spellings of the same Windows paths must also survive
	// (Go's filepath accepts both on Windows; the scanner Cleans roots).
	cfg.Scan.Roots = []string{"D:/code", "C:/Users/op/repos"}
	data, err = json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(back.Scan.Roots, []string{"D:/code", "C:/Users/op/repos"}) {
		t.Errorf("forward-slash roots round-trip = %q", back.Scan.Roots)
	}
}

// TestArchiveConfigCaps checks the MB config fields resolve to byte caps
// with defaults applied, the entry cap resolves with its default, and that
// negative values fail validation.
func TestArchiveConfigCaps(t *testing.T) {
	var zero ArchiveConfig
	if zero.UploadMaxBytes() != 128<<20 || zero.FileMaxBytes() != 64<<20 || zero.TotalMaxBytes() != 512<<20 {
		t.Errorf("defaults = %d/%d/%d", zero.UploadMaxBytes(), zero.FileMaxBytes(), zero.TotalMaxBytes())
	}
	if zero.EntryCap() != DefaultArchiveMaxEntries {
		t.Errorf("EntryCap default = %d, want %d", zero.EntryCap(), DefaultArchiveMaxEntries)
	}
	custom := ArchiveConfig{UploadMaxMB: 1, FileMaxMB: 2, TotalMaxMB: 3, MaxEntries: 7}
	if custom.UploadMaxBytes() != 1<<20 || custom.FileMaxBytes() != 2<<20 || custom.TotalMaxBytes() != 3<<20 {
		t.Errorf("custom = %d/%d/%d", custom.UploadMaxBytes(), custom.FileMaxBytes(), custom.TotalMaxBytes())
	}
	if custom.EntryCap() != 7 {
		t.Errorf("custom EntryCap = %d, want 7", custom.EntryCap())
	}
	cfg := validConfig(t)
	cfg.Archive.UploadMaxMB = -1
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "archive.upload_max_mb") {
		t.Errorf("expected archive.upload_max_mb validation error, got %v", err)
	}
	cfg = validConfig(t)
	cfg.Archive.MaxEntries = -1
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "archive.max_entries") {
		t.Errorf("expected archive.max_entries validation error, got %v", err)
	}
}

// TestLoadArchiveSection checks the archive section round-trips through
// save + load.
func TestLoadArchiveSection(t *testing.T) {
	cfg := validConfig(t)
	cfg.Archive = ArchiveConfig{UploadMaxMB: 256, FileMaxMB: 32, TotalMaxMB: 1024, MaxEntries: 5000}
	path := writeConfigFile(t, cfg)
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Archive.UploadMaxMB != 256 || loaded.Archive.FileMaxMB != 32 || loaded.Archive.TotalMaxMB != 1024 || loaded.Archive.MaxEntries != 5000 {
		t.Errorf("archive = %+v", loaded.Archive)
	}
}

func TestLoadIdentityToolsSection(t *testing.T) {
	// Absent section loads as disabled (the default).
	cfg := validConfig(t)
	if cfg.IdentityTools.Enabled {
		t.Fatalf("validConfig has identity tools enabled")
	}
	path := writeConfigFile(t, cfg)
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.IdentityTools.Enabled {
		t.Errorf("absent identity_tools section loaded as enabled")
	}

	// Explicit section round-trips.
	cfg.IdentityTools = IdentityToolsConfig{Enabled: true}
	path = writeConfigFile(t, cfg)
	loaded, err = Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.IdentityTools.Enabled {
		t.Errorf("identity_tools.enabled = false, want true")
	}
}
