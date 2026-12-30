package tools

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// sessionLogBuffer serializes writes from HTTP handler goroutines with reads
// from the test goroutine.
type sessionLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *sessionLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *sessionLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSessionInitializedLogging(t *testing.T) {
	var logs sessionLogBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	srv, secret := newLimitTestServer(t)
	client := &http.Client{Timeout: 10 * time.Second}
	drain := func(res *http.Response) {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	initialize := func() string {
		t.Helper()
		res := mcpPost(t, client, srv.URL, secret, testInitialize, "")
		sessionID := res.Header.Get("Mcp-Session-Id")
		drain(res)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("initialize: HTTP %d, want 200", res.StatusCode)
		}
		if sessionID == "" {
			t.Fatal("initialize returned no Mcp-Session-Id header")
		}
		return sessionID
	}
	initialized := func(sessionID string) {
		t.Helper()
		res := mcpPost(t, client, srv.URL, secret, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)
		drain(res)
		if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusAccepted {
			t.Fatalf("initialized notification: HTTP %d", res.StatusCode)
		}
	}
	logCount := func() int {
		return strings.Count(logs.String(), "MCP client session initialized")
	}
	waitForLogCount := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			got := logCount()
			if got == want {
				return
			}
			if got > want || time.Now().After(deadline) {
				t.Fatalf("session log count = %d, want %d; logs:\n%s", got, want, logs.String())
			}
			// Notifications receive HTTP 202 before the SDK's asynchronous
			// handler runs, so wait for the callback rather than racing it.
			time.Sleep(10 * time.Millisecond)
		}
	}

	sessionID := initialize()
	initialized(sessionID)
	waitForLogCount(1)
	if out := logs.String(); !strings.Contains(out, "token_id=reader") {
		t.Errorf("session log missing token ID:\n%s", out)
	}
	if out := logs.String(); strings.Contains(out, secret) {
		t.Errorf("session log contains the bearer secret:\n%s", out)
	}

	// Later requests on the same session must not produce more connection logs.
	res := mcpPost(t, client, srv.URL, secret, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID)
	drain(res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("tools/list: HTTP %d, want 200", res.StatusCode)
	}
	if got := logCount(); got != 1 {
		t.Errorf("session log count after tools/list = %d, want 1; logs:\n%s", got, logs.String())
	}

	// A distinct new session gets its own single entry.
	secondSessionID := initialize()
	initialized(secondSessionID)
	waitForLogCount(2)
	if got := strings.Count(logs.String(), "token_id=reader"); got != 2 {
		t.Errorf("token ID log count = %d, want 2; logs:\n%s", got, logs.String())
	}
}
