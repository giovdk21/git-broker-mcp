package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
	"github.com/giovdk21/git-broker-mcp/internal/tools"
)

// Read-tier end-to-end tests: real git repo, real MCP client over HTTP,
// real executor. Fully offline (no network). Skipped in -short mode for
// quick local runs; CI runs the full suite on every push.

func requireReadE2E(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping real-git e2e test in -short mode (quick local runs)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func gitOutE2E(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// readFixture is an MCP server backed by one real git repo (org/app) and one
// fake repo (org/other, used for the ACL denial case).
type readFixture struct {
	url     string
	audit   *bytes.Buffer
	workDir string
}

func newReadFixture(t *testing.T) *readFixture {
	t.Helper()
	root := t.TempDir()

	// Real repo org/app with a GitHub origin (identity derivation) — all
	// operations under test are local; the origin is never contacted.
	workDir := filepath.Join(root, "org", "app")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOutE2E(t, workDir, "init", "-b", "main")
	gitOutE2E(t, workDir, "config", "user.name", "Test User")
	gitOutE2E(t, workDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(workDir, "file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutE2E(t, workDir, "add", "file.txt")
	gitOutE2E(t, workDir, "commit", "-m", "initial")
	gitOutE2E(t, workDir, "remote", "add", "origin", "git@github.com:org/app.git")

	// Fake repo org/other: discovered, but the reader token has no grant.
	otherDir := filepath.Join(root, "org", "other")
	if err := os.MkdirAll(filepath.Join(otherDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[remote \"origin\"]\n\turl = git@github.com:org/other.git\n"
	if err := os.WriteFile(filepath.Join(otherDir, ".git", "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	scanner, err := repos.NewScanner([]string{root}, 3, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := scanner.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}

	aclDB, err := acl.New([]acl.TokenConfig{
		{ID: "reader", Repos: map[string]string{"github.com/org/app": "read"}},
	})
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	authenticator, err := auth.New(map[string]string{"reader": readerSecret}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	executor, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}

	auditBuf := &bytes.Buffer{}
	handler := tools.NewHandler(&tools.Deps{
		ACL:     aclDB,
		Scanner: scanner,
		Audit:   audit.New(auditBuf, "Test Broker <test@host.local>"),
		Auth:    authenticator,
		Author:  "Test Broker <test@host.local>",
		Version: "test",
		Git:     executor,
		Locks:   gitx.NewLocker(),
		Fetch:   tools.NewFetchThrottle(time.Minute),
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &readFixture{url: srv.URL, audit: auditBuf, workDir: workDir}
}

// callReadTool calls an MCP tool and decodes its structured content.
func callReadTool[T any](t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (T, *mcp.CallToolResult) {
	t.Helper()
	var out T
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if res.IsError {
		return out, res
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s output: %v", name, err)
	}
	return out, res
}

func TestReadToolsEndToEnd(t *testing.T) {
	requireReadE2E(t)
	f := newReadFixture(t)
	cs := f.connectReader(t)

	// status over MCP.
	status, res := callReadTool[tools.StatusOutput](t, cs, "status", map[string]any{"repo": "github.com/org/app"})
	if res.IsError {
		t.Fatalf("status returned error: %s", res.Content)
	}
	if status.Branch != "main" || !status.Clean || status.HeadSHA == "" {
		t.Errorf("status = %+v, want branch main, clean, head sha set", status)
	}

	// log over MCP.
	log, res := callReadTool[tools.LogOutput](t, cs, "log", map[string]any{"repo": "github.com/org/app", "limit": 10})
	if res.IsError {
		t.Fatalf("log returned error: %s", res.Content)
	}
	if len(log.Commits) != 1 || log.Commits[0].Subject != "initial" {
		t.Errorf("log = %+v, want one 'initial' commit", log.Commits)
	}

	// show_file over MCP: compact metadata (no content inline).
	sf, res := callReadTool[tools.ShowFileOutput](t, cs, "show_file", map[string]any{"repo": "github.com/org/app", "path": "file.txt"})
	if res.IsError {
		t.Fatalf("show_file returned error: %s", res.Content)
	}
	if sf.Size != int64(len("hello\n")) || sf.Lines != 1 || sf.Binary || sf.BlobSHA == "" {
		t.Errorf("show_file = %+v", sf)
	}
	if sf.Download != nil {
		t.Errorf("show_file returned a download URL without want_content")
	}

	// list_branches over MCP.
	lb, res := callReadTool[tools.ListBranchesOutput](t, cs, "list_branches", map[string]any{"repo": "github.com/org/app"})
	if res.IsError {
		t.Fatalf("list_branches returned error: %s", res.Content)
	}
	if lb.HeadBranch != "main" || len(lb.Local) != 1 || lb.Local[0].Name != "main" {
		t.Errorf("list_branches = %+v", lb)
	}

	// verify over MCP: client computes its tree sha locally, broker compares.
	treeSHA := gitOutE2E(t, f.workDir, "rev-parse", "HEAD^{tree}")
	verify, res := callReadTool[tools.VerifyOutput](t, cs, "verify", map[string]any{
		"repo": "github.com/org/app", "branch": "main", "head_tree_sha": treeSHA, "dirty": false,
	})
	if res.IsError {
		t.Fatalf("verify returned error: %s", res.Content)
	}
	if !verify.Match {
		t.Errorf("verify = %+v, want match", verify)
	}

	// verify mismatch: wrong tree sha.
	verify, res = callReadTool[tools.VerifyOutput](t, cs, "verify", map[string]any{
		"repo": "github.com/org/app", "branch": "main",
		"head_tree_sha": "0000000000000000000000000000000000000000", "dirty": false,
	})
	if res.IsError {
		t.Fatalf("verify mismatch returned error: %s", res.Content)
	}
	if verify.Match || len(verify.Mismatches) == 0 || verify.Mismatches[0] != "tree_mismatch" {
		t.Errorf("verify mismatch = %+v, want tree_mismatch", verify)
	}

	// ACL denial: reader has no grant on org/other.
	_, res = callReadTool[tools.StatusOutput](t, cs, "status", map[string]any{"repo": "github.com/org/other"})
	if !res.IsError {
		t.Error("status on ungranted repo should return a tool error")
	}

	// Audit: every call recorded with the caller's token; denial recorded.
	log2 := f.audit.String()
	for _, tool := range []string{"status", "log", "show_file", "list_branches", "verify"} {
		if !strings.Contains(log2, `"tool":"`+tool+`"`) {
			t.Errorf("audit log missing %s event: %s", tool, log2)
		}
	}
	if !strings.Contains(log2, `"token":"reader"`) {
		t.Errorf("audit log missing token identity: %s", log2)
	}
	if !strings.Contains(log2, `"status":"denied"`) {
		t.Errorf("audit log missing denial event: %s", log2)
	}
}

// connectReader connects an MCP client as the reader token.
func (f *readFixture) connectReader(t *testing.T) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: f.url + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerTransport{
			secret: readerSecret,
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

// TestLinkRepoEndToEnd exercises link_repo over real MCP: success on a
// granted repo (file name, exact content, repo echo), ACL denial on an
// ungranted repo, repo_not_found on an unknown ID, and audit records.
func TestLinkRepoEndToEnd(t *testing.T) {
	requireReadE2E(t)
	f := newReadFixture(t)
	cs := f.connectReader(t)

	out, res := callReadTool[tools.LinkRepoOutput](t, cs, "link_repo", map[string]any{"repo": "github.com/org/app"})
	if res.IsError {
		t.Fatalf("link_repo returned error: %s", res.Content)
	}
	if out.File != ".git-broker-mcp.local.json" {
		t.Errorf("file = %q, want .git-broker-mcp.local.json", out.File)
	}
	if out.Content.Version != 1 || !out.Content.Enabled || out.Content.Repo != "github.com/org/app" {
		t.Errorf("content = %+v, want {version:1 enabled:true repo:org/app}", out.Content)
	}
	if out.Repo.ID != "github.com/org/app" || out.Repo.Forge != "github" || out.Repo.Tier != "read" {
		t.Errorf("repo = %+v, want id org/app forge github tier read", out.Repo)
	}
	if !strings.Contains(out.Instructions, ".gitignore") {
		t.Errorf("instructions should mention .gitignore: %s", out.Instructions)
	}

	// ACL denial: reader has no grant on org/other.
	_, res = callReadTool[tools.LinkRepoOutput](t, cs, "link_repo", map[string]any{"repo": "github.com/org/other"})
	if !res.IsError {
		t.Error("link_repo on ungranted repo should return a tool error")
	}

	// Unknown repo ID.
	_, res = callReadTool[tools.LinkRepoOutput](t, cs, "link_repo", map[string]any{"repo": "org/missing"})
	if !res.IsError {
		t.Error("link_repo on unknown repo should return a tool error")
	}

	log2 := f.audit.String()
	if !strings.Contains(log2, `"tool":"link_repo"`) {
		t.Errorf("audit log missing link_repo event: %s", log2)
	}
	if !strings.Contains(log2, `"status":"denied"`) {
		t.Errorf("audit log missing denial event: %s", log2)
	}
}
