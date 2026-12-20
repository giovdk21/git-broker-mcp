package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEscape(t *testing.T) {
	tests := []struct{ in, want string }{
		{"github.com/modelcontextprotocol/go-sdk", "github.com/modelcontextprotocol/go-sdk"},
		{"github.com/Azure/azure-sdk-for-go", "github.com/!azure/azure-sdk-for-go"},
		{"v1.2.3", "v1.2.3"},
		{"V2.0.0", "!v2.0.0"},
	}
	for _, tt := range tests {
		if got := escape(tt.in); got != tt.want {
			t.Errorf("escape(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// fakeProxy serves .info documents for the given module versions.
func fakeProxy(t *testing.T, releases map[string]time.Time) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// URL shape: /<module>/@v/<version>.info
		rest := strings.TrimPrefix(r.URL.Path, "/")
		module, after, ok := strings.Cut(rest, "/@v/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		version := strings.TrimSuffix(after, ".info")
		tm, ok := releases[module+" "+version]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"Version":%q,"Time":%q}`, version, tm.Format(time.RFC3339))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestCheck(t *testing.T) {
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	fresh := now.Add(-2 * 24 * time.Hour)
	srv := fakeProxy(t, map[string]time.Time{
		"example.com/old v1.0.0":   old,
		"example.com/fresh v1.0.0": fresh,
		// example.com/missing deliberately absent -> 404
	})
	deps := []dep{
		{"example.com/old", "v1.0.0"},
		{"example.com/fresh", "v1.0.0"},
		{"example.com/missing", "v1.0.0"},
	}

	var buf bytes.Buffer
	code := check(srv.Client(), srv.URL, deps, 14*24*time.Hour, now, nil, &buf)
	out := buf.String()

	if code != 1 {
		t.Errorf("check with a fresh dep: exit code = %d, want 1\noutput:\n%s", code, out)
	}
	if !strings.Contains(out, "TOO NEW") || !strings.Contains(out, "example.com/fresh") {
		t.Errorf("output should flag the fresh dep:\n%s", out)
	}
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "example.com/missing") {
		t.Errorf("output should warn about the unresolvable dep, not fail on it:\n%s", out)
	}
	if strings.Contains(out, "example.com/old") && strings.Contains(out, "TOO NEW") &&
		strings.Count(out, "TOO NEW") != 1 {
		t.Errorf("only the fresh dep should be flagged:\n%s", out)
	}
}

func TestCheckAllOld(t *testing.T) {
	now := time.Now()
	srv := fakeProxy(t, map[string]time.Time{
		"example.com/a v1.0.0": now.Add(-100 * 24 * time.Hour),
		"example.com/b v2.3.4": now.Add(-20 * 24 * time.Hour),
	})
	deps := []dep{{"example.com/a", "v1.0.0"}, {"example.com/b", "v2.3.4"}}

	var buf bytes.Buffer
	if code := check(srv.Client(), srv.URL, deps, 14*24*time.Hour, now, nil, &buf); code != 0 {
		t.Errorf("all-old deps: exit code = %d, want 0\noutput:\n%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "OK") {
		t.Errorf("expected OK summary:\n%s", buf.String())
	}
}

func TestCheckBoundary(t *testing.T) {
	now := time.Now()
	// Exactly 14 days old: not "less than" the max age, so it passes.
	exactly := now.Add(-14 * 24 * time.Hour)
	srv := fakeProxy(t, map[string]time.Time{"example.com/edge v1.0.0": exactly})
	var buf bytes.Buffer
	if code := check(srv.Client(), srv.URL, []dep{{"example.com/edge", "v1.0.0"}},
		14*24*time.Hour, now, nil, &buf); code != 0 {
		t.Errorf("dep exactly at the age boundary should pass, got code %d\n%s", code, buf.String())
	}
}

func TestCheckExceptionAllowed(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-2 * 24 * time.Hour)
	srv := fakeProxy(t, map[string]time.Time{"example.com/fresh v1.0.0": fresh})
	deps := []dep{{"example.com/fresh", "v1.0.0"}}
	exc := []exception{{
		module: "example.com/fresh", version: "v1.0.0",
		until: now.Add(48 * time.Hour), reason: "reviewed and accepted",
	}}

	var buf bytes.Buffer
	if code := check(srv.Client(), srv.URL, deps, 14*24*time.Hour, now, exc, &buf); code != 0 {
		t.Errorf("active exception should excuse the fresh dep, got code %d\noutput:\n%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "ALLOWED") {
		t.Errorf("expected ALLOWED status:\n%s", buf.String())
	}
}

func TestCheckExceptionExpired(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-2 * 24 * time.Hour)
	srv := fakeProxy(t, map[string]time.Time{"example.com/fresh v1.0.0": fresh})
	deps := []dep{{"example.com/fresh", "v1.0.0"}}
	exc := []exception{{
		module: "example.com/fresh", version: "v1.0.0",
		until: now.Add(-48 * time.Hour), reason: "reviewed and accepted",
	}}

	var buf bytes.Buffer
	if code := check(srv.Client(), srv.URL, deps, 14*24*time.Hour, now, exc, &buf); code != 1 {
		t.Errorf("expired exception must not excuse the fresh dep, got code %d\noutput:\n%s", code, buf.String())
	}
	out := buf.String()
	if !strings.Contains(out, "TOO NEW") {
		t.Errorf("expected TOO NEW status:\n%s", out)
	}
	if !strings.Contains(out, "expired") {
		t.Errorf("expected hygiene warning about the expired exception:\n%s", out)
	}
}

func TestLoadExceptions(t *testing.T) {
	// A missing file means no exceptions, not an error.
	missing := filepath.Join(t.TempDir(), "absent.allow")
	if exc, err := loadExceptions(missing); err != nil || exc != nil {
		t.Errorf("missing file: exc=%v err=%v, want nil, nil", exc, err)
	}

	path := filepath.Join(t.TempDir(), "dep-age-gate.allow")
	good := "# comment\n\nexample.com/fresh@v1.0.0 until=2099-01-01 reason=\"reviewed and accepted\"\n"
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	exc, err := loadExceptions(path)
	if err != nil {
		t.Fatalf("loadExceptions: %v", err)
	}
	if len(exc) != 1 || exc[0].module != "example.com/fresh" || exc[0].version != "v1.0.0" ||
		exc[0].reason != "reviewed and accepted" || exc[0].until.Format("2006-01-02") != "2099-01-01" {
		t.Errorf("unexpected exceptions: %+v", exc)
	}

	// A malformed line fails closed.
	if err := os.WriteFile(path, []byte("not a valid line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadExceptions(path); err == nil {
		t.Error("malformed line should fail closed")
	}
}

func TestFirstProxyFallback(t *testing.T) {
	// With no go command trickery available we only assert the constant is a
	// sane URL; the GOPROXY-parsing path is exercised in CI itself.
	if !strings.HasPrefix(defaultProxy, "https://") {
		t.Errorf("defaultProxy = %q", defaultProxy)
	}
}
