package dataplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/ratelimit"
)

// Data-plane security tests. No git required: the store and HTTP handlers
// are exercised directly with a fake clock and real Origin-validation
// middleware (the capability URL is the sole credential; no bearer auth).

const (
	aliceSecret = "alice-secret-0000001"
	bobSecret   = "bob-secret-0000001"
)

// fakeClock is a mutex-guarded fake clock: tests advance it while HTTP
// handlers (on server goroutines) read it concurrently.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type testEnv struct {
	store *Store
	url   string
	clock *fakeClock
	audit *strings.Builder
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	auditBuf := &strings.Builder{}
	store, err := NewStore(Options{
		Dir:       t.TempDir(),
		PublicURL: "http://broker.example:8765",
		Audit:     audit.New(auditBuf, "Test Broker <test@host.local>"),
		Now:       clock.Now,
		// Long sweep interval: tests trigger Sweep() explicitly.
		SweepInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(store.Close)
	authenticator, err := auth.New(map[string]string{
		"alice": aliceSecret,
		"bob":   bobSecret,
	}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(UploadPath, authenticator.OriginMiddleware(http.HandlerFunc(store.UploadHandler)))
	mux.Handle(DownloadPath, authenticator.OriginMiddleware(http.HandlerFunc(store.DownloadHandler)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	store.SetPublicURL(srv.URL)
	return &testEnv{store: store, url: srv.URL, clock: clock, audit: auditBuf}
}

func (e *testEnv) advance(d time.Duration) { e.clock.Advance(d) }

func (e *testEnv) do(t *testing.T, method, path, secret string, body []byte, contentLength int64) *http.Response {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.url+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

func readBody(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func metaFor(content []byte) CommitMeta {
	sum := sha256.Sum256(content)
	return CommitMeta{
		Message: "msg",
		Patch: PatchMeta{
			Name:   "p.diff",
			Size:   int64(len(content)),
			SHA256: hex.EncodeToString(sum[:]),
		},
	}
}

func TestUploadFlowHappyPath(t *testing.T) {
	env := newTestEnv(t)
	patch := []byte("diff --git a/f b/f\n...\n")
	state, instructions, err := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if err != nil {
		t.Fatal(err)
	}
	if len(instructions) != 1 {
		t.Fatalf("instructions = %d", len(instructions))
	}
	url := instructions[0].URL
	if !strings.HasPrefix(url, env.url+UploadPath) {
		t.Errorf("URL %q does not point at the test server", url)
	}

	// The capability URL is the sole credential: the upload succeeds with
	// no valid bearer token — a bogus Authorization header is ignored.
	res := env.do(t, http.MethodPut, strings.TrimPrefix(url, env.url), "bogus-secret", patch, -1)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload: HTTP %d: %s", res.StatusCode, readBody(t, res))
	}
	readBody(t, res)

	// Single-use: a second PUT fails, with no bearer header at all.
	res = env.do(t, http.MethodPut, strings.TrimPrefix(url, env.url), "", patch, -1)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("reused upload URL: HTTP %d, want 404", res.StatusCode)
	}
	readBody(t, res)

	// CompleteUpload returns the bytes and consumes the pending request.
	pend, patches, err := env.store.CompleteUpload("alice", "org/app", state)
	if err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	if pend.Branch != "main" || len(patches) != 1 || !bytes.Equal(patches[0], patch) {
		t.Errorf("pend = %+v patches = %d", pend, len(patches))
	}
	// Consumed state cannot be replayed.
	if _, _, err := env.store.CompleteUpload("alice", "org/app", state); err == nil {
		t.Error("replayed request state accepted")
	}
	// Wrong token cannot complete another token's state.
	state2, _, _ := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if _, _, err := env.store.CompleteUpload("bob", "org/app", state2); err == nil {
		t.Error("bob completed alice's request state")
	}

	// Audit: digest and size recorded, never content, capability by prefix.
	log := env.audit.String()
	if !strings.Contains(log, `"tool":"dp_upload"`) {
		t.Errorf("audit missing dp_upload: %s", log)
	}
	if strings.Contains(log, "diff --git") {
		t.Errorf("audit leaked patch content: %s", log)
	}
	if strings.Contains(log, UploadPath) {
		t.Errorf("audit leaked full capability URL: %s", log)
	}
}

func TestUploadDigestMismatch(t *testing.T) {
	env := newTestEnv(t)
	patch := []byte("real patch bytes")
	state, instructions, err := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if err != nil {
		t.Fatal(err)
	}
	// Upload different bytes than declared.
	res := env.do(t, http.MethodPut, strings.TrimPrefix(instructions[0].URL, env.url), aliceSecret, []byte("forged bytes"), -1)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("digest mismatch: HTTP %d, want 400", res.StatusCode)
	}
	readBody(t, res)
	// Pending request invalidated; no artifact left behind.
	if _, _, err := env.store.CompleteUpload("alice", "org/app", state); err == nil {
		t.Error("mismatched request state still completable")
	}
	entries, err := os.ReadDir(env.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("artifact left behind: %v", entries)
	}
}

func TestUploadSizeCap(t *testing.T) {
	env := newTestEnv(t)
	patch := []byte("1234567890") // 10 bytes declared
	_, instructions, err := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimPrefix(instructions[0].URL, env.url)

	// Oversized Content-Length rejected up front.
	res := env.do(t, http.MethodPut, path, aliceSecret, make([]byte, 11), 11)
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized Content-Length: HTTP %d, want 413", res.StatusCode)
	}
	readBody(t, res)

	// Chunked encoding (unknown length) cannot bypass the cap: the handler
	// caps actual bytes read.
	req, err := http.NewRequest(http.MethodPut, env.url+path, bytes.NewReader(make([]byte, 11)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+aliceSecret)
	req.ContentLength = -1 // unknown → chunked
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("chunked oversize: HTTP %d, want 413", res.StatusCode)
	}
	readBody(t, res)

	// No artifact left behind.
	entries, err := os.ReadDir(env.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("artifact left behind: %v", entries)
	}
}

func TestUploadExpiry(t *testing.T) {
	env := newTestEnv(t)
	patch := []byte("patch")
	state, instructions, err := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if err != nil {
		t.Fatal(err)
	}
	env.advance(DefaultUploadTTL + time.Second)
	res := env.do(t, http.MethodPut, strings.TrimPrefix(instructions[0].URL, env.url), aliceSecret, patch, -1)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("expired upload: HTTP %d, want 404", res.StatusCode)
	}
	readBody(t, res)
	if _, _, err := env.store.CompleteUpload("alice", "org/app", state); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired CompleteUpload: err = %v", err)
	}
}

// advanceReader advances the fake clock on its first Read, simulating a
// transfer already in progress when the original TTL passes.
type advanceReader struct {
	r    io.Reader
	env  *testEnv
	d    time.Duration
	done bool
}

func (a *advanceReader) Read(p []byte) (int, error) {
	if !a.done {
		a.env.advance(a.d)
		a.done = true
	}
	return a.r.Read(p)
}

// TestUploadClaimExtendsExpiry checks that the TTL bounds only the window
// before the transfer STARTS: a PUT claimed before the upload TTL expires
// keeps streaming past it (the claim extends the capability's and the
// pending request's expiry to maxUploadDuration), and the retry can still
// complete the pending request. The handler is invoked directly (not via
// the HTTP server) so the body read — and thus the clock advance — happens
// strictly after the claim, with no client/server ordering race.
func TestUploadClaimExtendsExpiry(t *testing.T) {
	env := newTestEnv(t)
	patch := []byte("patch bytes streaming slowly")
	state, instructions, err := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(instructions[0].URL, env.url+UploadPath)

	// The body reader advances the fake clock past the original upload TTL
	// (5 min) while the PUT is already in progress — still within
	// maxUploadDuration (10 min), so the transfer must succeed.
	body := &advanceReader{r: bytes.NewReader(patch), env: env, d: DefaultUploadTTL + time.Minute}
	req := httptest.NewRequest(http.MethodPut, UploadPath+token, body)
	rec := httptest.NewRecorder()
	env.store.UploadHandler(rec, req)
	res := rec.Result()
	readBody(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("in-progress upload past original TTL: HTTP %d, want 200", res.StatusCode)
	}

	// The pending request's expiry was extended too: the retry completes.
	if _, _, err := env.store.CompleteUpload("alice", "org/app", state); err != nil {
		t.Errorf("CompleteUpload after extended stream: %v", err)
	}
}

// TestDataPlaneOriginValidation checks that the data-plane endpoints keep
// Origin validation even without bearer auth: a browser cross-origin
// request is rejected, a non-browser request (no Origin header) is allowed.
func TestDataPlaneOriginValidation(t *testing.T) {
	env := newTestEnv(t)
	ins, err := env.store.BeginDownload("alice", "org/app", "pull", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimPrefix(ins.URL, env.url)

	req, err := http.NewRequest(http.MethodGet, env.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "http://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, res)
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin download: HTTP %d, want 403", res.StatusCode)
	}

	// The same request without an Origin header is allowed (non-browser).
	res = env.do(t, http.MethodGet, path, "", nil, -1)
	readBody(t, res)
	if res.StatusCode != http.StatusOK {
		t.Errorf("no-Origin download: HTTP %d, want 200", res.StatusCode)
	}
}

func TestUploadNotYetUploaded(t *testing.T) {
	env := newTestEnv(t)
	patch := []byte("patch")
	state, _, err := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.store.CompleteUpload("alice", "org/app", state); err == nil || !strings.Contains(err.Error(), "not been uploaded") {
		t.Errorf("CompleteUpload without upload: err = %v", err)
	}
}

func TestDownloadFlow(t *testing.T) {
	env := newTestEnv(t)
	content := []byte("file content\nwith lines\n")
	ins, err := env.store.BeginDownload("alice", "org/app", "show_file", content)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	if ins.SHA256 != hex.EncodeToString(sum[:]) || ins.Size != int64(len(content)) {
		t.Errorf("instruction = %+v", ins)
	}
	path := strings.TrimPrefix(ins.URL, env.url)

	// The capability URL is the sole credential: the download succeeds
	// with no Authorization header at all.
	res := env.do(t, http.MethodGet, path, "", nil, -1)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("download: HTTP %d", res.StatusCode)
	}
	body := readBody(t, res)
	if body != string(content) {
		t.Errorf("body = %q", body)
	}
	if res.Header.Get("X-Content-SHA256") != ins.SHA256 {
		t.Errorf("sha256 header = %q", res.Header.Get("X-Content-SHA256"))
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff")
	}
	if !strings.Contains(res.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("missing attachment disposition")
	}

	// Single-use, and the artifact file is removed after serving.
	res = env.do(t, http.MethodGet, path, "", nil, -1)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("reused download URL: HTTP %d, want 404", res.StatusCode)
	}
	readBody(t, res)
	entries, err := os.ReadDir(env.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("download artifact left behind: %v", entries)
	}

	// Audit: digest recorded, no content, no full URL.
	log := env.audit.String()
	if !strings.Contains(log, `"tool":"dp_download"`) {
		t.Errorf("audit missing dp_download: %s", log)
	}
	if strings.Contains(log, "file content") || strings.Contains(log, DownloadPath) {
		t.Errorf("audit leaked content or URL: %s", log)
	}
}

func TestDownloadExpiry(t *testing.T) {
	env := newTestEnv(t)
	ins, err := env.store.BeginDownload("alice", "org/app", "pull", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	env.advance(DefaultDownloadTTL + time.Second)
	res := env.do(t, http.MethodGet, strings.TrimPrefix(ins.URL, env.url), aliceSecret, nil, -1)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("expired download: HTTP %d, want 404", res.StatusCode)
	}
	readBody(t, res)
}

func TestSweeper(t *testing.T) {
	env := newTestEnv(t)
	patch := []byte("patch")
	// An uploaded patch (artifact on disk) and a download artifact.
	state, instructions, err := env.store.BeginUpload("alice", "org/app", "main", "base", false, []CommitMeta{metaFor(patch)})
	if err != nil {
		t.Fatal(err)
	}
	res := env.do(t, http.MethodPut, strings.TrimPrefix(instructions[0].URL, env.url), aliceSecret, patch, -1)
	readBody(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload: HTTP %d", res.StatusCode)
	}
	dl, err := env.store.BeginDownload("alice", "org/app", "pull", []byte("download me"))
	if err != nil {
		t.Fatal(err)
	}
	_ = dl

	entries, err := os.ReadDir(env.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("artifacts = %d, want 2", len(entries))
	}

	// Advance past every TTL and sweep: everything goes. The claimed upload
	// capability and its pending request were extended to maxUploadDuration
	// at claim time, so the advance must clear that bound (which also
	// covers DefaultUploadTTL and DefaultDownloadTTL).
	env.advance(maxUploadDuration + time.Second)
	env.store.Sweep()
	entries, err = os.ReadDir(env.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("artifacts after sweep: %v", entries)
	}
	if _, _, err := env.store.CompleteUpload("alice", "org/app", state); err == nil {
		t.Error("swept request state still completable")
	}
	// Capability maps are empty.
	env.store.mu.Lock()
	nCaps, nPending := len(env.store.caps), len(env.store.pending)
	env.store.mu.Unlock()
	if nCaps != 0 || nPending != 0 {
		t.Errorf("caps=%d pending=%d after sweep", nCaps, nPending)
	}
}

func TestExtractToken(t *testing.T) {
	if tok, ok := extractToken(UploadPath+"abc123", UploadPath); !ok || tok != "abc123" {
		t.Errorf("extractToken = %q/%v", tok, ok)
	}
	for _, bad := range []string{
		UploadPath,            // empty token
		UploadPath + "a/b",    // extra segment
		UploadPath + "../etc", // traversal
		"/other/path",         // wrong prefix
	} {
		if tok, ok := extractToken(bad, UploadPath); ok {
			t.Errorf("extractToken(%q) accepted %q", bad, tok)
		}
	}
	// Encoded slash: net/http decodes %2F in URL.Path before the handler
	// runs, so it arrives as a real slash and is rejected by the segment
	// check above; extractToken itself never sees the encoded form.
	if _, ok := extractToken(UploadPath+"a/b", UploadPath); ok {
		t.Error("multi-segment token accepted")
	}
}

func TestCapabilityTokenEntropy(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		tok, err := randomToken()
		if err != nil {
			t.Fatal(err)
		}
		if len(tok) != 64 {
			t.Fatalf("token length = %d, want 64 hex chars (256 bits)", len(tok))
		}
		if seen[tok] {
			t.Fatal("duplicate token")
		}
		seen[tok] = true
	}
}

func TestArtifactPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits are not meaningful on Windows")
	}
	env := newTestEnv(t)
	ins, err := env.store.BeginDownload("alice", "org/app", "pull", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimPrefix(ins.URL, env.url+DownloadPath)
	fi, err := os.Stat(filepath.Join(env.store.Dir(), "dl-"+tok))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("artifact mode = %o, want 600", fi.Mode().Perm())
	}
	dirFi, err := os.Stat(env.store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if dirFi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %o, want 700", dirFi.Mode().Perm())
	}
}

// TestDownloadFileFlow checks BeginDownloadFile: an existing spooled file is
// renamed and registered as a single-use download, served with the declared
// digest headers, consumed on first GET, and removed afterwards.
func TestDownloadFileFlow(t *testing.T) {
	env := newTestEnv(t)
	content := []byte("spooled archive bytes\x00\x01\x02")
	sum := sha256.Sum256(content)
	sumHex := hex.EncodeToString(sum[:])
	path := filepath.Join(env.store.Dir(), "dl-spool-1")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	instr, err := env.store.BeginDownloadFile("alice", "org/app", "clone", path, int64(len(content)), sumHex)
	if err != nil {
		t.Fatalf("BeginDownloadFile: %v", err)
	}
	if instr.Size != int64(len(content)) || instr.SHA256 != sumHex {
		t.Errorf("instruction = %+v", instr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("original spool path should be renamed away, stat err = %v", err)
	}
	token := strings.TrimPrefix(instr.URL, env.url+DownloadPath)
	res := env.do(t, "GET", DownloadPath+token, aliceSecret, nil, -1)
	body := readBody(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("GET status = %d: %s", res.StatusCode, body)
	}
	if body != string(content) {
		t.Errorf("body = %q", body)
	}
	if res.Header.Get("X-Content-SHA256") != sumHex {
		t.Errorf("X-Content-SHA256 = %q", res.Header.Get("X-Content-SHA256"))
	}
	// Single-use: second GET is 404 and the artifact file is gone.
	res2 := env.do(t, "GET", DownloadPath+token, aliceSecret, nil, -1)
	readBody(t, res2)
	if res2.StatusCode != 404 {
		t.Errorf("second GET status = %d, want 404", res2.StatusCode)
	}
	entries, _ := os.ReadDir(env.store.Dir())
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "dl-") {
			t.Errorf("artifact file %s left behind after download", e.Name())
		}
	}
}

// TestDownloadFileStaleRevocation checks that a second BeginDownloadFile for
// the same token+repo+op revokes the first: its URL 404s and its artifact
// file is removed.
func TestDownloadFileStaleRevocation(t *testing.T) {
	env := newTestEnv(t)
	write := func(name, content string) (string, string) {
		path := filepath.Join(env.store.Dir(), name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		return path, hex.EncodeToString(sum[:])
	}
	p1, s1 := write("dl-spool-a", "first")
	instr1, err := env.store.BeginDownloadFile("alice", "org/app", "clone", p1, 5, s1)
	if err != nil {
		t.Fatalf("first BeginDownloadFile: %v", err)
	}
	p2, s2 := write("dl-spool-b", "second")
	if _, err := env.store.BeginDownloadFile("alice", "org/app", "clone", p2, 6, s2); err != nil {
		t.Fatalf("second BeginDownloadFile: %v", err)
	}
	token1 := strings.TrimPrefix(instr1.URL, env.url+DownloadPath)
	res := env.do(t, "GET", DownloadPath+token1, aliceSecret, nil, -1)
	readBody(t, res)
	if res.StatusCode != 404 {
		t.Errorf("revoked download status = %d, want 404", res.StatusCode)
	}
	// The revoked artifact is removed; the live second download's artifact
	// remains (exactly one dl-* file).
	if _, err := os.Stat(filepath.Join(env.store.Dir(), "dl-"+token1)); !os.IsNotExist(err) {
		t.Errorf("revoked artifact not removed, stat err = %v", err)
	}
	entries, _ := os.ReadDir(env.store.Dir())
	live := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "dl-") {
			live++
		}
	}
	if live != 1 {
		t.Errorf("live dl-* artifacts = %d, want 1 (the second download)", live)
	}
}

// TestArchiveUploadFlow checks BeginArchiveUpload + PUT + CompleteUploadArtifact:
// the pending request carries branch/message/allow_nonempty, the artifact is
// digest-verified by streaming, and the caller owns the returned path.
func TestArchiveUploadFlow(t *testing.T) {
	env := newTestEnv(t)
	archive := []byte("fake tar.gz content\x00\x01")
	sum := sha256.Sum256(archive)
	meta := PatchMeta{Name: "tree.tar.gz", Size: int64(len(archive)), SHA256: hex.EncodeToString(sum[:])}
	state, instr, err := env.store.BeginArchiveUpload("alice", "org/app", "bootstrap_import", "main", "initial import", true, meta)
	if err != nil {
		t.Fatalf("BeginArchiveUpload: %v", err)
	}
	token := strings.TrimPrefix(instr.URL, env.url+UploadPath)
	res := env.do(t, "PUT", UploadPath+token, aliceSecret, archive, int64(len(archive)))
	body := readBody(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("PUT status = %d: %s", res.StatusCode, body)
	}
	pend, path, err := env.store.CompleteUploadArtifact("alice", "org/app", state)
	if err != nil {
		t.Fatalf("CompleteUploadArtifact: %v", err)
	}
	defer os.Remove(path)
	if pend.Branch != "main" || !pend.AllowNonempty || len(pend.Commits) != 1 || pend.Commits[0].Message != "initial import" {
		t.Errorf("pend = %+v", pend)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, archive) {
		t.Errorf("artifact content mismatch: %v", err)
	}
	// Consumed: a second complete fails.
	if _, _, err := env.store.CompleteUploadArtifact("alice", "org/app", state); err == nil {
		t.Error("second CompleteUploadArtifact should fail (state consumed)")
	}
}

// TestArchiveUploadDigestMismatch checks that a wrong declared sha256 fails
// the PUT fast (400) and invalidates the pending request.
func TestArchiveUploadDigestMismatch(t *testing.T) {
	env := newTestEnv(t)
	archive := []byte("fake tar.gz content")
	meta := PatchMeta{Name: "tree.tar.gz", Size: int64(len(archive)), SHA256: strings.Repeat("0", 64)}
	state, instr, err := env.store.BeginArchiveUpload("alice", "org/app", "bootstrap_import", "main", "msg", false, meta)
	if err != nil {
		t.Fatalf("BeginArchiveUpload: %v", err)
	}
	token := strings.TrimPrefix(instr.URL, env.url+UploadPath)
	res := env.do(t, "PUT", UploadPath+token, aliceSecret, archive, int64(len(archive)))
	readBody(t, res)
	if res.StatusCode != 400 {
		t.Errorf("PUT status = %d, want 400", res.StatusCode)
	}
	if _, _, err := env.store.CompleteUploadArtifact("alice", "org/app", state); err == nil {
		t.Error("CompleteUploadArtifact should fail after digest-mismatch invalidation")
	}
}

// TestCompleteUploadArtifactRejectsMulti checks that a multi-patch pending
// request (apply_commits shape) is refused by the single-artifact completer.
func TestCompleteUploadArtifactRejectsMulti(t *testing.T) {
	env := newTestEnv(t)
	state, _, err := env.store.BeginUpload("alice", "org/app", "main", "", false,
		[]CommitMeta{metaFor([]byte("a")), metaFor([]byte("b"))})
	if err != nil {
		t.Fatalf("BeginUpload: %v", err)
	}
	if _, _, err := env.store.CompleteUploadArtifact("alice", "org/app", state); err == nil {
		t.Error("expected single-artifact refusal for a multi-patch request")
	}
}

// rawGet opens a raw TCP connection and sends a GET for path, then returns
// the connection without reading anything: the server side blocks in
// io.Copy once the socket buffers fill, which is how a slow-trickle reader
// holds a download slot.
func rawGet(t *testing.T, baseURL, path string) net.Conn {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, u.Host); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	return conn
}

// TestDownloadConcurrencyCap checks that at most maxConcurrentDownloads
// artifact streams are in flight: further requests are rejected with 429
// WITHOUT consuming their capability, and the same URL succeeds once a
// slot frees.
func TestDownloadConcurrencyCap(t *testing.T) {
	env := newTestEnv(t)
	// Large enough that a non-reading client fills the socket buffers and
	// the server blocks in io.Copy, holding its slot.
	content := make([]byte, 4<<20)
	mint := func(op string) string {
		ins, err := env.store.BeginDownload("alice", "org/app", op, content)
		if err != nil {
			t.Fatalf("BeginDownload: %v", err)
		}
		return strings.TrimPrefix(ins.URL, env.url)
	}
	p1, p2, p3 := mint("pull"), mint("diff"), mint("show_file")

	c1 := rawGet(t, env.url, p1)
	defer c1.Close()
	c2 := rawGet(t, env.url, p2)
	defer c2.Close()
	time.Sleep(300 * time.Millisecond) // let both handlers block in io.Copy

	res := env.do(t, http.MethodGet, p3, "", nil, -1)
	readBody(t, res) // always drain+close so a pre-fix 200 cannot leave the handler blocked
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third concurrent download: HTTP %d, want 429", res.StatusCode)
	}

	// Free both slots: closing the raw connections makes the handlers'
	// io.Copy fail and release the semaphore. The rejected capability was
	// not consumed, so the same URL now succeeds.
	c1.Close()
	c2.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		res = env.do(t, http.MethodGet, p3, "", nil, -1)
		body := readBody(t, res)
		if res.StatusCode == http.StatusOK {
			if body != string(content) {
				t.Fatalf("downloaded %d bytes, want %d", len(body), len(content))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("retry after slot release: HTTP %d, want 200", res.StatusCode)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestDownloadWriteDeadline checks that a client which never reads has its
// stream cut at maxDownloadDuration and the artifact file removed by the
// handler's deferred cleanup.
func TestDownloadWriteDeadline(t *testing.T) {
	old := maxDownloadDuration
	maxDownloadDuration = 2 * time.Second
	t.Cleanup(func() { maxDownloadDuration = old })

	env := newTestEnv(t)
	content := make([]byte, 4<<20)
	ins, err := env.store.BeginDownload("alice", "org/app", "pull", content)
	if err != nil {
		t.Fatalf("BeginDownload: %v", err)
	}
	conn := rawGet(t, env.url, strings.TrimPrefix(ins.URL, env.url))
	defer conn.Close()

	deadline := time.Now().Add(15 * time.Second)
	for {
		entries, err := os.ReadDir(env.store.Dir())
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 0 {
			return // deadline fired, io.Copy failed, artifact removed
		}
		if time.Now().After(deadline) {
			t.Fatalf("artifact not removed after the write deadline; entries: %v", entries)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestDataPlaneBudgetsSplitValidFromInvalid checks that requests carrying a
// live capability spend a per-IP+token budget while invalid requests spend a
// separate coarse per-IP budget: an invalid-request flood cannot starve
// legitimate transfers, and two tokens behind the same IP keep independent
// budgets.
func TestDataPlaneBudgetsSplitValidFromInvalid(t *testing.T) {
	env := newTestEnv(t)
	env.store.limiter = ratelimit.New(time.Minute, 1)
	env.store.invalidLimiter = ratelimit.New(time.Minute, 2)

	get := func(url string) int {
		res := env.do(t, http.MethodGet, strings.TrimPrefix(url, env.url), "", nil, -1)
		defer res.Body.Close()
		io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}
	mint := func(tokenID, op string) string {
		ins, err := env.store.BeginDownload(tokenID, "org/app", op, []byte("data-"+op))
		if err != nil {
			t.Fatalf("BeginDownload %s: %v", op, err)
		}
		return ins.URL
	}

	// Invalid flood first: two bad-token requests spend the invalid budget...
	bad := env.url + DownloadPath + "does-not-exist"
	if code := get(bad); code != http.StatusNotFound {
		t.Fatalf("bad token #1: HTTP %d, want 404", code)
	}
	if code := get(bad); code != http.StatusNotFound {
		t.Fatalf("bad token #2: HTTP %d, want 404", code)
	}
	// ...the third is refused on the invalid budget...
	if code := get(bad); code != http.StatusTooManyRequests {
		t.Fatalf("bad token #3: HTTP %d, want 429", code)
	}
	// ...but legitimate downloads are unaffected: they spend the valid budget.
	if code := get(mint("alice", "op1")); code != http.StatusOK {
		t.Fatalf("alice download after invalid flood: HTTP %d, want 200", code)
	}
	// The valid budget is keyed IP+token: alice spends hers...
	if code := get(mint("alice", "op2")); code != http.StatusTooManyRequests {
		t.Fatalf("alice second download: HTTP %d, want 429", code)
	}
	// ...while bob, behind the same IP, keeps his own budget.
	if code := get(mint("bob", "op3")); code != http.StatusOK {
		t.Fatalf("bob download: HTTP %d, want 200", code)
	}
}

// TestPerTokenCapQuota checks that one token cannot hoard the global
// capability pool: each token may hold at most maxCapsPerToken live
// capabilities (uploads + downloads), enforced when minting upload caps and
// download caps, while other tokens keep their own quota.
func TestPerTokenCapQuota(t *testing.T) {
	old := maxCapsPerToken
	maxCapsPerToken = 3
	t.Cleanup(func() { maxCapsPerToken = old })

	env := newTestEnv(t)

	// Upload path: three patch caps fit, a fourth is refused.
	commits := []CommitMeta{metaFor([]byte("a")), metaFor([]byte("b")), metaFor([]byte("c"))}
	if _, _, err := env.store.BeginUpload("alice", "org/app", "main", "", false, commits); err != nil {
		t.Fatalf("BeginUpload within quota: %v", err)
	}
	if _, _, err := env.store.BeginUpload("alice", "org/app", "main", "", false, commits[:1]); err == nil {
		t.Fatal("BeginUpload over quota succeeded, want refusal")
	}

	// Download path: three caps fit, a fourth is refused.
	for _, op := range []string{"op1", "op2", "op3"} {
		if _, err := env.store.BeginDownload("bob", "org/app", op, []byte("x")); err != nil {
			t.Fatalf("BeginDownload %s within quota: %v", op, err)
		}
	}
	if _, err := env.store.BeginDownload("bob", "org/app", "op4", []byte("x")); err == nil {
		t.Fatal("BeginDownload over quota succeeded, want refusal")
	}

	// Another token keeps its own quota.
	if _, err := env.store.BeginDownload("carol", "org/app", "op1", []byte("x")); err != nil {
		t.Fatalf("carol BeginDownload: %v", err)
	}
}
