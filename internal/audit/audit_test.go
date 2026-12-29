package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLogToBuffer(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "Host Broker <broker@host.local>")
	l.Log(Event{Token: "alice", Repo: "github.com/org/app", Tool: "list_repos", Status: "ok"})
	l.Log(Event{Token: "bob", Tool: "status", Status: "error", Error: "boom",
		Params: map[string]any{"branch": "main"}})

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d: %q", len(lines), buf.String())
	}
	var ev Event
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatalf("line 1 not valid JSON: %v", err)
	}
	if ev.Token != "alice" || ev.Repo != "github.com/org/app" || ev.Tool != "list_repos" || ev.Status != "ok" {
		t.Errorf("unexpected event: %+v", ev)
	}
	if ev.Author != "Host Broker <broker@host.local>" {
		t.Errorf("default author not applied: %q", ev.Author)
	}
	if ev.Time.IsZero() {
		t.Error("timestamp not set")
	}
	var ev2 Event
	if err := json.Unmarshal([]byte(lines[1]), &ev2); err != nil {
		t.Fatalf("line 2 not valid JSON: %v", err)
	}
	if ev2.Error != "boom" || ev2.Params["branch"] != "main" {
		t.Errorf("unexpected event 2: %+v", ev2)
	}
}

func TestOpenCreatesParentsAndAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "dir", "audit.jsonl")
	l, err := Open(path, "tester")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	l.Log(Event{Tool: "serve", Status: "ok"})
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen: must append, not truncate.
	l2, err := Open(path, "tester")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	l2.Log(Event{Tool: "list_repos", Status: "ok"})
	if err := l2.Close(); err != nil {
		t.Fatalf("close 2: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	n := 0
	for sc.Scan() {
		n++
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Errorf("line %d not valid JSON: %v", n, err)
		}
	}
	if n != 2 {
		t.Errorf("expected 2 appended lines, got %d", n)
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("audit log mode = %04o, want 0600", fi.Mode().Perm())
		}
	}
}

func TestOpenTightensExistingFilePerms(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode-bit enforcement is POSIX-only")
	}
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(path, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, "tester")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %04o, want 0600 after Open", fi.Mode().Perm())
	}
}

type errWriter struct{}

func (errWriter) Write(p []byte) (int, error) { return 0, errors.New("disk full") }

func TestWriteFailureDoesNotPanic(t *testing.T) {
	l := New(errWriter{}, "tester")
	l.Log(Event{Tool: "x", Status: "ok"}) // must not panic; error goes to slog
}
