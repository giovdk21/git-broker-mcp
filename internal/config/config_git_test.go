package config

import (
	"strings"
	"testing"
	"time"
)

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
}

func TestGitConfigValidation(t *testing.T) {
	cfg := validConfig(t)
	cfg.Git = GitConfig{Binary: "C:/tools/git.exe", TimeoutSeconds: 10, FetchTimeoutSeconds: 60, FetchThrottleSeconds: 5}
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
	cfg.Git = GitConfig{HomeDir: "C:/broker/home"}
	if err := Validate(cfg); err != nil {
		t.Errorf("absolute git.home_dir rejected: %v", err)
	}

	cfg = validConfig(t)
	cfg.Git = GitConfig{HomeDir: "relative/home"}
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "git.home_dir") {
		t.Errorf("relative git.home_dir: err = %v, want mention of git.home_dir", err)
	}
}
