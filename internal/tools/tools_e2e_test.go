package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
	"github.com/giovdk21/git-broker-mcp/internal/tools"
)

const (
	readerSecret = "reader-secret-00001"
	writerSecret = "writer-secret-00002"
)

// bearerTransport injects the Authorization header on every request,
// including the session-establishing GET.
type bearerTransport struct {
	secret string
	base   http.RoundTripper
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.secret)
	return t.base.RoundTrip(req)
}

type fixture struct {
	handler http.Handler
	audit   *bytes.Buffer
	url     string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()

	// Two repos with GitHub origins.
	for _, id := range []string{"org/app", "org/other"} {
		dir := filepath.Join(root, filepath.FromSlash(id))
		gitDir := filepath.Join(dir, ".git")
		if err := os.MkdirAll(gitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		config := "[remote \"origin\"]\n\turl = git@github.com:" + id + ".git\n"
		if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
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
		{ID: "writer", Repos: map[string]string{"github.com/org/app": "read+commit", "github.com/org/other": "read"}},
	})
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}

	authenticator, err := auth.New(map[string]string{
		"reader": readerSecret,
		"writer": writerSecret,
	}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	auditBuf := &bytes.Buffer{}
	handler := tools.NewHandler(&tools.Deps{
		ACL:     aclDB,
		Scanner: scanner,
		Audit:   audit.New(auditBuf, "Test Broker <test@host.local>"),
		Auth:    authenticator,
		Author:  "Test Broker <test@host.local>",
		Version: "test",
	})

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &fixture{handler: handler, audit: auditBuf, url: srv.URL}
}

func (f *fixture) connect(t *testing.T, secret string) *mcp.ClientSession {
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

func callListRepos(t *testing.T, cs *mcp.ClientSession) tools.ListReposOutput {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "list_repos",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool returned error: %s", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out tools.ListReposOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	return out
}

func TestListReposEndToEnd(t *testing.T) {
	f := newFixture(t)

	// Reader sees only github.com/org/app at read tier.
	out := callListRepos(t, f.connect(t, readerSecret))
	if len(out.Repos) != 1 {
		t.Fatalf("reader: expected 1 repo, got %+v", out.Repos)
	}
	if r := out.Repos[0]; r.ID != "github.com/org/app" || r.Forge != "github" || r.Tier != "read" {
		t.Errorf("reader: unexpected repo entry: %+v", r)
	}
	// The fixture wires no forge executor: the CLI is still named from the
	// repo's forge classification, but availability is false.
	if r := out.Repos[0]; r.ForgeCLI != "gh" || r.ForgeCLIAvailable {
		t.Errorf("reader: forge CLI advertisement = %+v, want gh named, unavailable (no executor)", r)
	}

	// Writer sees both repos with their tiers.
	out = callListRepos(t, f.connect(t, writerSecret))
	if len(out.Repos) != 2 {
		t.Fatalf("writer: expected 2 repos, got %+v", out.Repos)
	}
	tiers := map[string]string{}
	for _, r := range out.Repos {
		tiers[r.ID] = r.Tier
	}
	if tiers["github.com/org/app"] != "read+commit" || tiers["github.com/org/other"] != "read" {
		t.Errorf("writer: unexpected tiers: %v", tiers)
	}

	// Every call was audited with the caller's token ID.
	log := f.audit.String()
	if !strings.Contains(log, `"token":"reader"`) || !strings.Contains(log, `"tool":"list_repos"`) {
		t.Errorf("audit log missing reader list_repos event: %s", log)
	}
	if !strings.Contains(log, `"token":"writer"`) {
		t.Errorf("audit log missing writer event: %s", log)
	}
	// Go's json.Marshal HTML-escapes < >, so match on the parts.
	if !strings.Contains(log, "Test Broker") || !strings.Contains(log, "test@host.local") {
		t.Errorf("audit log missing host author identity: %s", log)
	}
}

func TestInvalidTokenRejected(t *testing.T) {
	f := newFixture(t)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: f.url + "/mcp",
		HTTPClient: &http.Client{Transport: &bearerTransport{
			secret: "wrong-secret-000000",
			base:   http.DefaultTransport,
		}},
	}
	if _, err := client.Connect(context.Background(), transport, nil); err == nil {
		t.Fatal("connect with invalid token should fail")
	}
}

func TestNoTokenGets401(t *testing.T) {
	f := newFixture(t)
	resp, err := http.Post(f.url+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
	if resp.Header.Get("WWW-Authenticate") == "" {
		t.Error("WWW-Authenticate header missing on 401")
	}
}

func TestCrossOriginBrowserRequestRejected(t *testing.T) {
	f := newFixture(t)
	req, err := http.NewRequest("POST", f.url+"/mcp", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+readerSecret)
	req.Header.Set("Origin", "https://evil.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}
