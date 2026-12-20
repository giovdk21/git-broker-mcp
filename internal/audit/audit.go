// Package audit writes the append-only JSONL audit log. Every tool call and
// (from phase 5) every config change records one line: timestamp, token ID,
// target repo, tool, status, host author identity, and relevant parameters.
// Write failures are logged to stderr and never interrupt the caller.
package audit

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Event is one audit log line.
type Event struct {
	Time   time.Time      `json:"ts"`
	Token  string         `json:"token,omitempty"`
	Repo   string         `json:"repo,omitempty"`
	Tool   string         `json:"tool,omitempty"`
	Status string         `json:"status"` // "ok", "error", "denied"
	Author string         `json:"author,omitempty"`
	Params map[string]any `json:"params,omitempty"`
	Error  string         `json:"error,omitempty"`
}

// Logger appends events to an io.Writer, serialized with a mutex.
type Logger struct {
	mu     sync.Mutex
	w      io.Writer
	f      *os.File
	author string
}

// Open creates the audit log at path (parent directories included) and opens
// it append-only with mode 0600. The mode is enforced even when the file
// already exists with looser permissions (POSIX only — Windows ACLs don't
// map to mode bits). author is the default host identity recorded on events
// that don't set one.
func Open(path string, author string) (*Logger, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("audit: create parent dir: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("audit: open %s: %w", path, err)
	}
	// OpenFile's mode only applies at creation; tighten a pre-existing file.
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			return nil, fmt.Errorf("audit: chmod %s: %w", path, err)
		}
	}
	return &Logger{w: f, f: f, author: author}, nil
}

// New returns a Logger writing to w. Used in tests.
func New(w io.Writer, author string) *Logger {
	return &Logger{w: w, author: author}
}

// Log appends one JSON line. A zero Time is set to now (UTC); an empty Author
// defaults to the logger's host identity. Write failures go to stderr via
// slog and do not panic or fail the caller.
func (l *Logger) Log(ev Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	if ev.Author == "" {
		ev.Author = l.author
	}
	line, err := json.Marshal(ev)
	if err != nil {
		slog.Error("audit: marshal event", "error", err)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.w.Write(append(line, '\n')); err != nil {
		slog.Error("audit: write event", "error", err)
	}
}

// Close closes the underlying file, if any.
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		return l.f.Close()
	}
	return nil
}
