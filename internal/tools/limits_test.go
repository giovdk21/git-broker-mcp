package tools

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
)

// Resource-bound tests for the HTTP layer: slow-trickle request bodies,
// idle session expiry (and streams held open on a session), and the global
// apply semaphore.

// newLimitTestServer builds the full handler chain (read-deadline wrapper,
// bearer auth, SDK Streamable HTTP transport) around a minimal one-token
// configuration, so the tests exercise the same wiring production uses.
func newLimitTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	aclDB, err := acl.New([]acl.TokenConfig{
		{ID: "reader", Repos: map[string]string{"org/app": "read"}},
	})
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	const secret = "reader-secret-00001"
	authenticator, err := auth.New(map[string]string{"reader": secret}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	var auditBuf bytes.Buffer
	handler := NewHandler(&Deps{
		ACL:      aclDB,
		Auth:     authenticator,
		Audit:    audit.New(&auditBuf, "Test Broker <test@host.local>"),
		Endpoint: "/mcp",
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, secret
}

// trickleReader dribbles out one byte at a time, mimicking a client that
// never finishes its request body.
type trickleReader struct{ remaining int }

func (r *trickleReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	time.Sleep(50 * time.Millisecond)
	p[0] = 'x'
	r.remaining--
	return 1, nil
}

// TestMCPBodyReadDeadlineStopsTrickle checks that a request whose body
// trickles in forever is abandoned at mcpBodyReadTimeout instead of pinning
// the handler goroutine and connection indefinitely.
func TestMCPBodyReadDeadlineStopsTrickle(t *testing.T) {
	old := mcpBodyReadTimeout
	mcpBodyReadTimeout = time.Second
	t.Cleanup(func() { mcpBodyReadTimeout = old })

	srv, secret := newLimitTestServer(t)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", &trickleReader{remaining: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 1 << 20
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	// The client timeout is the tripwire: if the server never gives up on
	// the body, the client times out first and the test fails.
	client := &http.Client{Timeout: 10 * time.Second}
	start := time.Now()
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("server never abandoned the trickling body (client error): %v", err)
	}
	defer res.Body.Close()
	io.Copy(io.Discard, res.Body)
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("server took %v to abandon the trickling body", elapsed)
	}
}

// TestMCPSessionIdleExpiry checks that a session with no request in flight
// is closed after mcpSessionTimeout: a stream held open on it is released,
// and further requests carrying its ID get 404 "session not found".
func TestMCPSessionIdleExpiry(t *testing.T) {
	old := mcpSessionTimeout
	mcpSessionTimeout = 1500 * time.Millisecond
	t.Cleanup(func() { mcpSessionTimeout = old })

	srv, secret := newLimitTestServer(t)
	client := &http.Client{Timeout: 10 * time.Second}
	post := func(payload, sessionID string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		return res
	}

	res := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("initialize: HTTP %d", res.StatusCode)
	}
	sessionID := res.Header.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("initialize returned no Mcp-Session-Id header")
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()

	res = post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted && res.StatusCode != http.StatusOK {
		t.Fatalf("initialized notification: HTTP %d", res.StatusCode)
	}

	// Hold a standing SSE stream open on the session. It must be released
	// when the idle timer closes the session (~1.5s); the client timeout
	// is the tripwire if it never is.
	getReq, err := http.NewRequest(http.MethodGet, srv.URL+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	getReq.Header.Set("Authorization", "Bearer "+secret)
	getReq.Header.Set("Accept", "text/event-stream")
	getReq.Header.Set("Mcp-Session-Id", sessionID)
	getClient := &http.Client{Timeout: 8 * time.Second}
	gres, err := getClient.Do(getReq)
	if err != nil {
		t.Fatalf("held stream was never released (client error): %v", err)
	}
	if gres.StatusCode != http.StatusOK {
		t.Fatalf("GET stream: HTTP %d", gres.StatusCode)
	}
	if _, err := io.Copy(io.Discard, gres.Body); err != nil {
		t.Fatalf("held stream was not released by session expiry: %v", err)
	}
	gres.Body.Close()

	// After expiry the session ID answers 404.
	res = post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)
	defer res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("post-expiry request: HTTP %d, want 404", res.StatusCode)
	}
}

// TestAcquireApplySlotCapsConcurrency checks the global apply semaphore:
// at most maxConcurrentApplies holders, blockers wait for a release, and a
// cancelled context never acquires.
func TestAcquireApplySlotCapsConcurrency(t *testing.T) {
	// Safety net: leave the semaphore drained for other tests.
	t.Cleanup(func() {
		for {
			select {
			case <-applySem:
			default:
				return
			}
		}
	})
	ctx := context.Background()
	r1, err := acquireApplySlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := acquireApplySlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		rel func()
		err error
	}
	acquired := make(chan result, 1)
	go func() {
		rel, err := acquireApplySlot(ctx)
		acquired <- result{rel, err}
	}()
	select {
	case r := <-acquired:
		if r.rel != nil {
			r.rel()
		}
		t.Fatal("third slot acquired while two were held")
	case <-time.After(300 * time.Millisecond):
	}
	r1()
	select {
	case r := <-acquired:
		if r.err != nil {
			t.Fatalf("acquire after release: %v", r.err)
		}
		r.rel()
	case <-time.After(2 * time.Second):
		t.Fatal("slot not acquired after release")
	}
	r2()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := acquireApplySlot(cancelled); err == nil {
		t.Fatal("acquire with cancelled context succeeded")
	}
}
