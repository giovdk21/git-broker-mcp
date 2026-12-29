package tools_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
	"github.com/giovdk21/git-broker-mcp/internal/tools"
)

// Write-tier end-to-end test: real git repos, real MCP client over HTTP,
// real executor, real data plane (uploads and downloads over HTTP
// with bearer auth). Fully offline (the remote is a local bare repo).
// Skipped in -short mode; CI runs the full suite on every push.

const e2eWriterSecret = "writer-secret-e2e-0001"
const e2eReaderSecret = "reader-secret-e2e-0001"

type writeFixture struct {
	url     string
	audit   *bytes.Buffer
	root    string
	remote  string
	host    string
	client  string
	baseSHA string
	store   *dataplane.Store
}

func gitOutW(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newWriteFixture(t *testing.T) *writeFixture {
	return newWriteFixtureFormat(t, "")
}

// requireObjectFormat skips the test when the installed git cannot create
// repos in the given object format (sha256 needs git >= 2.29).
func requireObjectFormat(t *testing.T, format string) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", "--object-format="+format, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("git does not support --object-format=%s (need git >= 2.29): %v\n%s", format, err, out)
	}
}

// newWriteFixtureFormat builds the write e2e fixture with repos in the
// given git object format ("" = git's default, sha1).
func newWriteFixtureFormat(t *testing.T, objectFormat string) *writeFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping real-git e2e test in -short mode (quick local runs)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}
	if objectFormat != "" {
		requireObjectFormat(t, objectFormat)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	initArgs := []string{"init", "-q", "--bare", "-b", "main"}
	if objectFormat != "" {
		initArgs = append(initArgs, "--object-format="+objectFormat)
	}
	gitOutW(t, "", append(initArgs, remote)...)

	// Host clone: origin is the bare repo's local path, so the discovered
	// repo ID falls back to the path under the scan root: "no-remote/org/app".
	host := filepath.Join(root, "org", "app")
	if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, "", "clone", "-q", remote, host)
	gitOutW(t, host, "config", "user.name", "Operator")
	gitOutW(t, host, "config", "user.email", "operator@host.local")
	if err := os.WriteFile(filepath.Join(host, "file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, host, "add", "-A")
	gitOutW(t, host, "commit", "-qm", "initial")
	gitOutW(t, host, "push", "-q", "origin", "main")

	// Client clone for patch generation (shas match the host's pre-apply).
	client := filepath.Join(t.TempDir(), "client")
	gitOutW(t, "", "clone", "-q", host, client)
	gitOutW(t, client, "config", "user.name", "Client")
	gitOutW(t, client, "config", "user.email", "client@example.com")

	scanner, err := repos.NewScanner([]string{root}, 4, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := scanner.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if _, ok := scanner.Find("no-remote/org/app"); !ok {
		t.Fatalf("org/app not discovered: %+v", scanner.Repos())
	}

	aclDB, err := acl.New([]acl.TokenConfig{
		{
			ID:    "writer",
			Repos: map[string]string{"no-remote/org/app": "read+commit+push"},
			Push:  &acl.PushConfig{Allow: []string{"feature/*"}},
		},
		{ID: "reader", Repos: map[string]string{"no-remote/org/app": "read"}},
	})
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	authenticator, err := auth.New(map[string]string{
		"writer": e2eWriterSecret,
		"reader": e2eReaderSecret,
	}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	executor, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}

	auditBuf := &bytes.Buffer{}
	auditLog := audit.New(auditBuf, "Test Broker <test@host.local>")
	store, err := dataplane.NewStore(dataplane.Options{Dir: t.TempDir(), Audit: auditLog})
	if err != nil {
		t.Fatalf("dataplane.NewStore: %v", err)
	}
	t.Cleanup(store.Close)

	handler := tools.NewHandler(&tools.Deps{
		ACL:         aclDB,
		Scanner:     scanner,
		Audit:       auditLog,
		Auth:        authenticator,
		Author:      "Test Broker <test@host.local>",
		AuthorName:  "Test Broker",
		AuthorEmail: "test@host.local",
		Version:     "test",
		Git:         executor,
		Locks:       gitx.NewLocker(),
		Fetch:       tools.NewFetchThrottle(time.Minute),
		DataPlane:   store,
		Endpoint:    "/mcp",
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	// Capability URLs must point at this server.
	store.SetPublicURL(srv.URL)

	return &writeFixture{
		url:     srv.URL,
		audit:   auditBuf,
		root:    root,
		remote:  remote,
		host:    host,
		client:  client,
		baseSHA: gitOutW(t, host, "rev-parse", "main"),
		store:   store,
	}
}

func (f *writeFixture) connect(t *testing.T, secret string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: f.url + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerTransport{
			secret: secret,
			base:   http.DefaultTransport,
		}},
	}
	cs, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// httpDo performs a data-plane request. The secret parameter is retained
// for call-site compatibility but ignored: the capability URL is the sole
// credential, so no Authorization header is sent.
func (f *writeFixture) httpDo(t *testing.T, method, url, secret string, body []byte) (int, []byte, http.Header) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, data, res.Header
}

// TestWriteLoopEndToEnd runs the full write loop over MCP HTTP +
// the data plane: create_branch → apply_commits (metadata → upload →
// retry) → verify → push → fresh clone matches; pull via download URL.
func TestWriteLoopEndToEnd(t *testing.T) {
	f := newWriteFixture(t)
	cs := f.connect(t, e2eWriterSecret)

	// create_branch.
	cb, res := callReadTool[tools.CreateBranchOutput](t, cs, "create_branch", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/e2e",
	})
	if res.IsError {
		t.Fatalf("create_branch error: %s", res.Content)
	}
	if cb.HeadSHA != f.baseSHA {
		t.Errorf("create_branch head = %s, want base %s", cb.HeadSHA, f.baseSHA)
	}

	// Client works on the branch and makes two commits.
	gitOutW(t, f.client, "checkout", "-q", "-b", "feature/e2e")
	if err := os.WriteFile(filepath.Join(f.client, "file.txt"), []byte("hello v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, f.client, "add", "-A")
	gitOutW(t, f.client, "commit", "-qm", "second")
	if err := os.WriteFile(filepath.Join(f.client, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, f.client, "add", "-A")
	gitOutW(t, f.client, "commit", "-qm", "third")

	shas := strings.Split(gitOutW(t, f.client, "rev-list", "--reverse", f.baseSHA+"..HEAD"), "\n")
	if len(shas) != 2 {
		t.Fatalf("client shas = %v", shas)
	}
	messages := []string{"second", "third"}
	patches := make([][]byte, 2)
	commitsMeta := make([]map[string]any, 2)
	for i, sha := range shas {
		patches[i] = []byte(gitOutW(t, f.client, "format-patch", "-1", "--stdout", sha))
		sum := sha256.Sum256(patches[i])
		commitsMeta[i] = map[string]any{
			"message": messages[i],
			"patch": map[string]any{
				"name":   fmt.Sprintf("patch-%d.diff", i),
				"size":   len(patches[i]),
				"sha256": hex.EncodeToString(sum[:]),
			},
		}
	}

	// apply_commits step 1: metadata only → upload_required.
	req1, res := callReadTool[tools.ApplyCommitsOutput](t, cs, "apply_commits", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/e2e", "base_sha": f.baseSHA, "commits": commitsMeta,
	})
	if res.IsError {
		t.Fatalf("apply_commits metadata error: %s", res.Content)
	}
	if req1.Status != "upload_required" || req1.RequestState == "" || len(req1.Uploads) != 2 {
		t.Fatalf("apply_commits step 1 = %+v, want upload_required with 2 URLs", req1)
	}

	// The model never sees patch text: stream each patch to its URL.
	for _, u := range req1.Uploads {
		code, _, _ := f.httpDo(t, http.MethodPut, u.URL, e2eWriterSecret, patches[u.PatchIndex])
		if code != http.StatusOK {
			t.Fatalf("upload patch %d: HTTP %d", u.PatchIndex, code)
		}
	}
	// A stolen upload URL cannot inject arbitrary content: the bytes must
	// match the sha256 declared in the authenticated MCP call that minted
	// the capability. (The old cross-token bearer binding is gone by
	// design — the capability URL is the sole credential — so this digest
	// binding is the substitute guarantee.) Use a fresh metadata request
	// so the capability is unconsumed.
	reqFresh, res := callReadTool[tools.ApplyCommitsOutput](t, cs, "apply_commits", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/e2e", "base_sha": f.baseSHA, "commits": commitsMeta,
	})
	if res.IsError {
		t.Fatalf("apply_commits fresh metadata error: %s", res.Content)
	}
	code, _, _ := f.httpDo(t, http.MethodPut, reqFresh.Uploads[0].URL, "", []byte("forged bytes"))
	if code != http.StatusBadRequest {
		t.Errorf("forged upload bytes: HTTP %d, want 400", code)
	}

	// apply_commits step 2: retry with request_state.
	applied, res := callReadTool[tools.ApplyCommitsOutput](t, cs, "apply_commits", map[string]any{
		"repo": "no-remote/org/app", "request_state": req1.RequestState,
	})
	if res.IsError {
		t.Fatalf("apply_commits retry error: %s", res.Content)
	}
	if applied.Status != "applied" || applied.Applied != 2 {
		t.Errorf("applied = %+v", applied)
	}
	clientTree := gitOutW(t, f.client, "rev-parse", "HEAD^{tree}")
	if applied.TreeSHA != clientTree {
		t.Errorf("host tree = %s, want client tree %s", applied.TreeSHA, clientTree)
	}

	// verify: client tree + clean flag match host state.
	verify, res := callReadTool[tools.VerifyOutput](t, cs, "verify", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/e2e", "head_tree_sha": clientTree, "dirty": false,
	})
	if res.IsError {
		t.Fatalf("verify error: %s", res.Content)
	}
	if !verify.Match {
		t.Errorf("verify = %+v, want match", verify)
	}

	// push (feature/* is allowed for the writer token).
	pushed, res := callReadTool[tools.PushOutput](t, cs, "push", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/e2e",
	})
	if res.IsError {
		t.Fatalf("push error: %s", res.Content)
	}
	if pushed.PushedSHA != applied.HeadSHA {
		t.Errorf("pushed sha = %s, want %s", pushed.PushedSHA, applied.HeadSHA)
	}

	// A fresh clone of the remote has the client's content.
	fresh := filepath.Join(t.TempDir(), "fresh")
	gitOutW(t, "", "clone", "-q", "-b", "feature/e2e", f.remote, fresh)
	if got := gitOutW(t, fresh, "rev-parse", "HEAD^{tree}"); got != clientTree {
		t.Errorf("fresh clone tree = %s, want %s", got, clientTree)
	}
	// The fixture sets a repo-local identity (Operator), which wins over
	// the config host identity on broker-made commits.
	if got := gitOutW(t, fresh, "log", "--format=%an", "-2"); !strings.Contains(got, "Operator") {
		t.Errorf("fresh clone authors = %q, want repo-local identity Operator", got)
	}

	// pull: host advances, client syncs via the download URL.
	if err := os.WriteFile(filepath.Join(f.host, "host-note.txt"), []byte("host side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, f.host, "add", "-A")
	gitOutW(t, f.host, "commit", "-qm", "host work")
	gitOutW(t, f.host, "checkout", "-q", "feature/e2e")

	pull, res := callReadTool[tools.PullOutput](t, cs, "pull", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/e2e", "base_sha": applied.HeadSHA,
	})
	if res.IsError {
		t.Fatalf("pull error: %s", res.Content)
	}
	if !pull.Changed || pull.Download == nil {
		t.Fatalf("pull = %+v, want changed with download URL", pull)
	}
	code, patchBytes, hdr := f.httpDo(t, http.MethodGet, pull.Download.URL, e2eWriterSecret, nil)
	if code != http.StatusOK {
		t.Fatalf("pull download: HTTP %d", code)
	}
	sum := sha256.Sum256(patchBytes)
	if pull.Download.SHA256 != hex.EncodeToString(sum[:]) || hdr.Get("X-Content-SHA256") != pull.Download.SHA256 {
		t.Errorf("pull download digest mismatch")
	}
	// The client applies the downloaded patch and verifies the tree.
	cmd := exec.Command("git", "apply", "-")
	cmd.Dir = f.client
	cmd.Stdin = bytes.NewReader(patchBytes)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("client git apply: %v\n%s", err, out)
	}
	gitOutW(t, f.client, "add", "-A")
	if got := gitOutW(t, f.client, "write-tree"); got != pull.HeadTreeSHA {
		t.Errorf("client tree after pull = %s, want %s", got, pull.HeadTreeSHA)
	}

	// pull again with the new head: no changes.
	pull2, res := callReadTool[tools.PullOutput](t, cs, "pull", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/e2e", "base_sha": pull.HeadSHA,
	})
	if res.IsError {
		t.Fatalf("pull2 error: %s", res.Content)
	}
	if pull2.Changed || pull2.Download != nil {
		t.Errorf("pull2 = %+v, want unchanged", pull2)
	}

	// switch_branch back to main.
	sw, res := callReadTool[tools.SwitchBranchOutput](t, cs, "switch_branch", map[string]any{
		"repo": "no-remote/org/app", "branch": "main",
	})
	if res.IsError {
		t.Fatalf("switch_branch error: %s", res.Content)
	}
	if sw.Branch != "main" || sw.PreviousBranch != "feature/e2e" {
		t.Errorf("switch = %+v", sw)
	}

	// Audit: every write tool recorded with the writer token; data-plane
	// events recorded with digests only — never patch content, never full
	// capability URLs.
	log := f.audit.String()
	for _, tool := range []string{"create_branch", "apply_commits", "verify", "push", "pull", "switch_branch", "dp_upload", "dp_download"} {
		if !strings.Contains(log, `"tool":"`+tool+`"`) {
			t.Errorf("audit log missing %s event", tool)
		}
	}
	if !strings.Contains(log, `"token":"writer"`) {
		t.Errorf("audit log missing writer token identity")
	}
	if strings.Contains(log, "hello v2") || strings.Contains(log, "diff --git") {
		t.Errorf("audit log leaked patch content")
	}
	if strings.Contains(log, "/dp/upload/") || strings.Contains(log, "/dp/download/") {
		t.Errorf("audit log leaked full capability URLs")
	}
}

// TestWriteTierACLDenial checks that a read-tier token cannot use
// commit-tier or push-tier tools. (pull is read-only on the host and
// sits in the read tier; see tier_split_test.go for the full
// four-tier boundary matrix.)
func TestWriteTierACLDenial(t *testing.T) {
	f := newWriteFixture(t)
	cs := f.connect(t, e2eReaderSecret)

	for _, tool := range []string{"apply_commits", "push", "switch_branch", "create_branch", "bootstrap_import"} {
		_, res := callReadTool[json.RawMessage](t, cs, tool, map[string]any{
			"repo": "no-remote/org/app", "branch": "feature/x", "base_sha": f.baseSHA,
			"commits": []map[string]any{{
				"message": "m",
				"patch":   map[string]any{"name": "p", "size": 1, "sha256": strings.Repeat("a", 64)},
			}},
		})
		if !res.IsError {
			t.Errorf("%s as reader: want tool error", tool)
		}
	}
	if !strings.Contains(f.audit.String(), `"status":"denied"`) {
		t.Errorf("audit log missing denial events")
	}
	// The host repo is untouched.
	if got := gitOutW(t, f.host, "rev-parse", "main"); got != f.baseSHA {
		t.Errorf("host main moved to %s", got)
	}
}

// TestDataPlaneAuth checks the data-plane endpoints directly: the
// capability URL is the sole credential (no bearer required, no 401
// layer), unknown capability → 404, wrong method → 405.
func TestDataPlaneAuth(t *testing.T) {
	f := newWriteFixture(t)

	// No bearer token at all, unknown capability → 404: the capability
	// lookup is the authentication.
	req, err := http.NewRequest(http.MethodGet, f.url+"/dp/download/abc123", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("no bearer, unknown capability: HTTP %d, want 404", res.StatusCode)
	}

	// Unknown capability token.
	code, _, _ := f.httpDo(t, http.MethodGet, f.url+"/dp/download/"+strings.Repeat("0", 64), "", nil)
	if code != http.StatusNotFound {
		t.Errorf("unknown capability: HTTP %d, want 404", code)
	}

	// Wrong method on a real path shape.
	code, _, _ = f.httpDo(t, http.MethodGet, f.url+"/dp/upload/"+strings.Repeat("0", 64), "", nil)
	if code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
		t.Errorf("GET on upload path: HTTP %d, want 405/404", code)
	}

	// Unknown paths 404.
	code, _, _ = f.httpDo(t, http.MethodGet, f.url+"/nope", "", nil)
	if code != http.StatusNotFound {
		t.Errorf("unknown path: HTTP %d, want 404", code)
	}
}
