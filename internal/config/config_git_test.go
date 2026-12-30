package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// absPath builds a genuinely absolute path for the current platform, so the
// validation tests exercise real absolute paths on every CI OS (a Windows-
// style "C:/..." literal is not absolute on Linux/macOS).
func absPath(t *testing.T, elems ...string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join(elems...))
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if !filepath.IsAbs(p) {
		t.Fatalf("filepath.Abs returned non-absolute %q", p)
	}
	return p
}

func TestGitConfigDefaults(t *testing.T) {
	var g GitConfig
	if g.Timeout() != 30*time.Second {
		t.Errorf("Timeout() = %s, want 30s", g.Timeout())
	}
	if g.FetchTimeout() != 120*time.Second {
		t.Errorf("FetchTimeout() = %s, want 120s", g.FetchTimeout())
	}
	if g.FetchThrottle() != 30*time.Second {
		t.Errorf("FetchThrottle() = %s, want 30s", g.FetchThrottle())
	}

	g = GitConfig{TimeoutSeconds: 5, FetchTimeoutSeconds: 60, FetchThrottleSeconds: 10}
	if g.Timeout() != 5*time.Second || g.FetchTimeout() != time.Minute || g.FetchThrottle() != 10*time.Second {
		t.Errorf("configured values not respected: %s %s %s", g.Timeout(), g.FetchTimeout(), g.FetchThrottle())
	}

	// fetch_prune defaults to true; an explicit false opts out.
	if !g.FetchPruneOr() {
		t.Error("FetchPruneOr() = false on zero config, want true (default)")
	}
	no := false
	g = GitConfig{FetchPrune: &no}
	if g.FetchPruneOr() {
		t.Error("FetchPruneOr() = true with explicit false, want false")
	}
	yes := true
	g = GitConfig{FetchPrune: &yes}
	if !g.FetchPruneOr() {
		t.Error("FetchPruneOr() = false with explicit true, want true")
	}
}

func TestGitConfigValidation(t *testing.T) {
	cfg := validConfig(t)
	cfg.Git = GitConfig{Binary: absPath(t, "tools", "git.exe"), TimeoutSeconds: 10, FetchTimeoutSeconds: 60, FetchThrottleSeconds: 5}
	if err := Validate(cfg); err != nil {
		t.Fatalf("valid git section rejected: %v", err)
	}

	cfg = validConfig(t)
	cfg.Git = GitConfig{Binary: "relative/git"}
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "git.binary") {
		t.Errorf("relative git.binary: err = %v, want mention of git.binary", err)
	}

	cfg = validConfig(t)
	cfg.Git = GitConfig{TimeoutSeconds: -1}
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "git.timeout_seconds") {
		t.Errorf("negative timeout: err = %v, want mention of git.timeout_seconds", err)
	}

	cfg = validConfig(t)
	cfg.Git = GitConfig{FetchThrottleSeconds: -5}
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "git.fetch_throttle_seconds") {
		t.Errorf("negative throttle: err = %v, want mention of git.fetch_throttle_seconds", err)
	}

	cfg = validConfig(t)
	cfg.Git = GitConfig{HomeDir: absPath(t, "broker", "home")}
	if err := Validate(cfg); err != nil {
		t.Errorf("absolute git.home_dir rejected: %v", err)
	}

	cfg = validConfig(t)
	cfg.Git = GitConfig{HomeDir: "relative/home"}
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "git.home_dir") {
		t.Errorf("relative git.home_dir: err = %v, want mention of git.home_dir", err)
	}
}
