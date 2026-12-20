package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestForgeConfigDefaults(t *testing.T) {
	var f ForgeConfig
	if f.Timeout() != DefaultForgeTimeout {
		t.Errorf("Timeout() = %v, want %v", f.Timeout(), DefaultForgeTimeout)
	}
	if f.MergeMethodOr() != "merge" {
		t.Errorf("MergeMethodOr() = %q, want merge", f.MergeMethodOr())
	}
	if f.DeleteBranch {
		t.Error("DeleteBranch default = true, want false")
	}

	f = ForgeConfig{MergeMethod: "squash", DeleteBranch: true, TimeoutSeconds: 120}
	if f.MergeMethodOr() != "squash" || !f.DeleteBranch || f.Timeout() != 120*time.Second {
		t.Errorf("configured forge defaults not applied: %+v", f)
	}
}

func TestForgeConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"relative gh_binary", func(c *Config) { c.Forge.GHBinary = "tools/gh" }, "forge.gh_binary"},
		{"relative glab_binary", func(c *Config) { c.Forge.GLABBinary = "tools/glab" }, "forge.glab_binary"},
		{"relative gh_config_dir", func(c *Config) { c.Forge.GHConfigDir = "cfg/gh" }, "forge.gh_config_dir"},
		{"relative glab_config_dir", func(c *Config) { c.Forge.GLABConfigDir = "cfg/glab" }, "forge.glab_config_dir"},
		{"bad merge_method", func(c *Config) { c.Forge.MergeMethod = "banana" }, "forge.merge_method"},
		{"negative timeout", func(c *Config) { c.Forge.TimeoutSeconds = -1 }, "forge.timeout_seconds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig(t)
			tt.mutate(cfg)
			err := Validate(cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Validate err = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}

	// A fully-specified valid forge section passes.
	cfg := validConfig(t)
	dir := t.TempDir()
	cfg.Forge = ForgeConfig{
		GHBinary:       filepath.Join(dir, "gh"),
		GLABBinary:     filepath.Join(dir, "glab"),
		GHConfigDir:    filepath.Join(dir, "ghcfg"),
		GLABConfigDir:  filepath.Join(dir, "glabcfg"),
		MergeMethod:    "rebase",
		DeleteBranch:   true,
		TimeoutSeconds: 90,
	}
	if err := Validate(cfg); err != nil {
		t.Errorf("valid forge config rejected: %v", err)
	}
}

func TestForgeConfigRoundTrip(t *testing.T) {
	cfg := validConfig(t)
	cfg.Forge = ForgeConfig{MergeMethod: "squash", DeleteBranch: true, TimeoutSeconds: 45}
	path := writeConfigFile(t, cfg)
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Forge.MergeMethod != "squash" || !loaded.Forge.DeleteBranch || loaded.Forge.TimeoutSeconds != 45 {
		t.Errorf("loaded forge = %+v", loaded.Forge)
	}
}
