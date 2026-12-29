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
	"github.com/giovdk21/git-broker-mcp/internal/ratelimit"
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
		{ID: "reader", Repos: map[string]string{"github.com/org/app": "read"}},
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

// newTwoTokenServer builds the full handler chain around a two-token
// configuration, so the HTTP-layer tests exercise the same wiring production
// uses. mutate, when non-nil, adjusts the Deps before NewHandler runs (tests
// use it to shrink rate limits).
func newTwoTokenServer(t *testing.T, mutate func(*Deps)) (*httptest.Server, string, string) {
	t.Helper()
	aclDB, err := acl.New([]acl.TokenConfig{
		{ID: "alice", Repos: map[string]string{"github.com/org/app": "read+commit+push+merge"}},
		{ID: "bob", Repos: map[string]string{"github.com/org/app": "read"}},
	})
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	const aliceSecret = "alice-secret-00001"
	const bobSecret = "bob-secret-00002"
	authenticator, err := auth.New(map[string]string{"alice": aliceSecret, "bob": bobSecret}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	var auditBuf bytes.Buffer
	deps := &Deps{
		ACL:      aclDB,
		Auth:     authenticator,
		Audit:    audit.New(&auditBuf, "Test Broker <test@host.local>"),
		Endpoint: "/mcp",
	}
	if mutate != nil {
		mutate(deps)
	}
	srv := httptest.NewServer(NewHandler(deps))
	t.Cleanup(srv.Close)
	return srv, aliceSecret, bobSecret
}

// newTwoTokenLimitTestServer builds the default two-token server.
func newTwoTokenLimitTestServer(t *testing.T) (*httptest.Server, string, string) {
	return newTwoTokenServer(t, nil)
}

// TestMCPSessionBoundToCreatingToken checks that a session ID is valid only
// together with the token that created it: the creating token keeps using
// its session normally, a different valid token presenting the same session
// ID gets 404 "session not found" (its own handler does not know the ID),
// and the other token can still initialize an independent session.
func TestMCPSessionBoundToCreatingToken(t *testing.T) {
	srv, aliceSecret, bobSecret := newTwoTokenLimitTestServer(t)
	client := &http.Client{Timeout: 10 * time.Second}
	post := func(secret, payload, sessionID string) *http.Response {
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
	drain := func(res *http.Response) {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

	// Alice initializes a session.
	res := post(aliceSecret, initialize, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("initialize: HTTP %d", res.StatusCode)
	}
	sessionID := res.Header.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("initialize returned no Mcp-Session-Id header")
	}
	drain(res)
	res = post(aliceSecret, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)
	if res.StatusCode != http.StatusAccepted && res.StatusCode != http.StatusOK {
		t.Fatalf("initialized notification: HTTP %d", res.StatusCode)
	}
	drain(res)

	// The creating token keeps using the session normally.
	res = post(aliceSecret, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("creating token on its own session: HTTP %d, want 200", res.StatusCode)
	}
	drain(res)

	// A different valid token presenting the same session ID gets 404.
	res = post(bobSecret, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, sessionID)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("different token on the creator's session: HTTP %d, want 404", res.StatusCode)
	}
	drain(res)

	// Bob initializes his own independent session.
	res = post(bobSecret, initialize, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("bob initialize: HTTP %d", res.StatusCode)
	}
	bobSession := res.Header.Get("Mcp-Session-Id")
	drain(res)
	if bobSession == "" || bobSession == sessionID {
		t.Fatalf("bob initialize: Mcp-Session-Id %q, want a fresh distinct ID", bobSession)
	}
}

// mcpPost sends one JSON-RPC POST to a test server's MCP endpoint.
func mcpPost(t *testing.T, client *http.Client, url, secret, payload, sessionID string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/mcp", strings.NewReader(payload))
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

const testInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

// TestMCPPerTokenRateLimit checks that every authenticated /mcp request
// counts against the calling token's sliding window: once the budget is
// spent the token gets 429, while a different token keeps its own budget.
func TestMCPPerTokenRateLimit(t *testing.T) {
	srv, aliceSecret, bobSecret := newTwoTokenServer(t, func(d *Deps) {
		d.MCPRateLimit = ratelimit.New(time.Minute, 3)
	})
	client := &http.Client{Timeout: 10 * time.Second}
	drain := func(res *http.Response) {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}

	for i := 0; i < 3; i++ {
		res := mcpPost(t, client, srv.URL, aliceSecret, testInitialize, "")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("alice request %d: HTTP %d, want 200", i+1, res.StatusCode)
		}
		drain(res)
	}
	res := mcpPost(t, client, srv.URL, aliceSecret, testInitialize, "")
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("alice over budget: HTTP %d, want 429", res.StatusCode)
	}
	drain(res)

	// Bob has an independent budget.
	res = mcpPost(t, client, srv.URL, bobSecret, testInitialize, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("bob first request: HTTP %d, want 200", res.StatusCode)
	}
	drain(res)
}

// TestMCPFailedAuthRateLimit checks that failed bearer authentication is
// rate-limited per client IP: repeated bad-token requests get 401 until the
// failure budget is spent, then 429, while valid tokens still get through.
func TestMCPFailedAuthRateLimit(t *testing.T) {
	srv, aliceSecret, _ := newTwoTokenServer(t, func(d *Deps) {
		d.MCPAnonRateLimit = ratelimit.New(time.Minute, 2)
	})
	client := &http.Client{Timeout: 10 * time.Second}
	drain := func(res *http.Response) {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}

	for i := 0; i < 2; i++ {
		res := mcpPost(t, client, srv.URL, "wrong-secret", testInitialize, "")
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("bad token request %d: HTTP %d, want 401", i+1, res.StatusCode)
		}
		drain(res)
	}
	res := mcpPost(t, client, srv.URL, "wrong-secret", testInitialize, "")
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("bad token over budget: HTTP %d, want 429", res.StatusCode)
	}
	drain(res)

	// The failure limit does not block valid tokens.
	res = mcpPost(t, client, srv.URL, aliceSecret, testInitialize, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("valid token after failures: HTTP %d, want 200", res.StatusCode)
	}
	drain(res)
}
