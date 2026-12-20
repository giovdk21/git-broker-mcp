package dataplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
)

// Data-plane security tests. No git required: the store and HTTP handlers
// are exercised directly with a fake clock and real bearer auth middleware.

const (
	aliceSecret = "alice-secret-0000001"
	bobSecret   = "bob-secret-0000001"
)

type testEnv struct {
	store *Store
	url   string
	now   *time.Time
	audit *strings.Builder
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	auditBuf := &strings.Builder{}
	store, err := NewStore(Options{
		Dir:       t.TempDir(),
		PublicURL: "http://broker.example:8765",
		Audit:     audit.New(auditBuf, "Test Broker <test@host.local>"),
		Now:       func() time.Time { return now },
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
	mux.Handle(UploadPath, authenticator.Middleware(http.HandlerFunc(store.UploadHandler)))
	mux.Handle(DownloadPath, authenticator.Middleware(http.HandlerFunc(store.DownloadHandler)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	store.SetPublicURL(srv.URL)
	return &testEnv{store: store, url: srv.URL, now: &now, audit: auditBuf}
}

func (e *testEnv) advance(d time.Duration) { *e.now = e.now.Add(d) }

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

	// Wrong token is rejected.
	res := env.do(t, http.MethodPut, strings.TrimPrefix(url, env.url), bobSecret, patch, -1)
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("bob upload: HTTP %d, want 403", res.StatusCode)
	}
	readBody(t, res)

	// No bearer at all: the auth middleware rejects before the handler.
	res = env.do(t, http.MethodPut, strings.TrimPrefix(url, env.url), "", patch, -1)
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("no bearer: HTTP %d, want 401", res.StatusCode)
	}
	readBody(t, res)

	// Correct upload.
	res = env.do(t, http.MethodPut, strings.TrimPrefix(url, env.url), aliceSecret, patch, -1)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload: HTTP %d: %s", res.StatusCode, readBody(t, res))
	}
	readBody(t, res)

	// Single-use: a second PUT fails.
	res = env.do(t, http.MethodPut, strings.TrimPrefix(url, env.url), aliceSecret, patch, -1)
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

	// Wrong token.
	res := env.do(t, http.MethodGet, path, bobSecret, nil, -1)
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("bob download: HTTP %d, want 403", res.StatusCode)
	}
	readBody(t, res)

	// Correct download: bytes, digest header, nosniff, attachment.
	res = env.do(t, http.MethodGet, path, aliceSecret, nil, -1)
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
	res = env.do(t, http.MethodGet, path, aliceSecret, nil, -1)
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

	// Advance past both TTLs and sweep: everything goes.
	env.advance(DefaultUploadTTL + time.Second)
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

func TestRateLimit(t *testing.T) {
	lim := &rateLimiter{window: time.Minute, max: 3, hits: map[string][]time.Time{}}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if !lim.allow("alice", now) {
			t.Fatalf("request %d rejected early", i)
		}
	}
	if lim.allow("alice", now) {
		t.Error("4th request within the window accepted")
	}
	// A different key is unaffected.
	if !lim.allow("bob", now) {
		t.Error("bob limited by alice's usage")
	}
	// After the window slides, alice is allowed again.
	if !lim.allow("alice", now.Add(time.Minute+time.Second)) {
		t.Error("alice still limited after the window")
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
