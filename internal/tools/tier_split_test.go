package tools_test

import (
	"bytes"
	"context"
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
	"github.com/giovdk21/git-broker-mcp/internal/config"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
	"github.com/giovdk21/git-broker-mcp/internal/tools"
)

// Four-tier ACL model (ADR 0005): read < read+commit < read+commit+push <
// read+commit+push+merge. These tests lock the tool-to-tier mapping at the
// MCP handler level — the tier constants registered in registerTools, not
// re-specified copies.
//
// Fully offline (local bare remote in t.TempDir); skipped in -short mode.

const (
	tierReaderSecret    = "tier-reader-secret-0001"
	tierCommitterSecret = "tier-committer-secret-001"
	tierPusherSecret    = "tier-pusher-secret-0001"
	tierMergerSecret    = "tier-merger-secret-0001"
)

type tierFixture struct {
	url     string
	audit   *bytes.Buffer
	host    string
	baseSHA string
}

func newTierFixture(t *testing.T) *tierFixture {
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

	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	gitOutW(t, "", "init", "-q", "--bare", "-b", "main", remote)

	host := filepath.Join(root, "host")
	gitOutW(t, "", "clone", "-q", remote, host)
	gitOutW(t, host, "checkout", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(host, "file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, host, "add", "-A")
	gitOutW(t, host, "-c", "user.name=Test", "-c", "user.email=test@host.local", "commit", "-qm", "initial")
	gitOutW(t, host, "push", "-q", "origin", "main")

	// Scan root layout: <root>/scan/org/app → repo ID "github.com/org/app".
	scanRoot := filepath.Join(root, "scan")
	repoDir := filepath.Join(scanRoot, "org", "app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, "", "clone", "-q", host, repoDir)
	gitOutW(t, repoDir, "remote", "set-url", "origin", "git@github.com:org/app.git")

	scanner, err := repos.NewScanner([]string{scanRoot}, 4, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := scanner.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if _, ok := scanner.Find("github.com/org/app"); !ok {
		t.Fatalf("org/app not discovered: %+v", scanner.Repos())
	}

	aclDB, err := acl.New([]acl.TokenConfig{
		{ID: "reader", Repos: map[string]string{"github.com/org/app": "read"}},
		{ID: "committer", Repos: map[string]string{"github.com/org/app": "read+commit"}},
		{ID: "pusher", Repos: map[string]string{"github.com/org/app": "read+commit+push"}},
		{ID: "merger", Repos: map[string]string{"github.com/org/app": "read+commit+push+merge"}},
	})
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	authenticator, err := auth.New(map[string]string{
		"reader":    tierReaderSecret,
		"committer": tierCommitterSecret,
		"pusher":    tierPusherSecret,
		"merger":    tierMergerSecret,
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
		ACL:           aclDB,
		Scanner:       scanner,
		Audit:         auditLog,
		Auth:          authenticator,
		Author:        "Test Broker <test@host.local>",
		AuthorName:    "Test Broker",
		AuthorEmail:   "test@host.local",
		Version:       "test",
		Git:           executor,
		Locks:         gitx.NewLocker(),
		Fetch:         tools.NewFetchThrottle(time.Minute),
		DataPlane:     store,
		Endpoint:      "/mcp",
		IdentityTools: config.IdentityToolsConfig{Enabled: true},
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	store.SetPublicURL(srv.URL)

	return &tierFixture{
		url:     srv.URL,
		audit:   auditBuf,
		host:    repoDir,
		baseSHA: gitOutW(t, repoDir, "rev-parse", "main"),
	}
}

func (f *tierFixture) connect(t *testing.T, secret string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "tier-test-client", Version: "0"}, nil)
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

// callToolRaw calls an MCP tool and returns the raw result. The boolean
// reports whether the call was denied by the ACL guard (authz_denied) —
// distinguished from other tool errors by the denial message signature.
func (f *tierFixture) callToolRaw(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (denied bool, res *mcp.CallToolResult) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if !res.IsError {
		return false, res
	}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && strings.Contains(tc.Text, "does not have") {
			return true, res
		}
	}
	return false, res
}

// requireDenied asserts the ACL guard rejected the call.
func (f *tierFixture) requireDenied(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) {
	t.Helper()
	denied, res := f.callToolRaw(t, cs, tool, args)
	if !denied {
		t.Errorf("%s: want authz_denied, got IsError=%v content=%s", tool, res.IsError, res.Content)
	}
}

// requireAllowed asserts the ACL guard passed (the call may still fail
// later for other reasons — invalid input, missing forge CLI — but NOT
// with authz_denied).
func (f *tierFixture) requireAllowed(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) {
	t.Helper()
	denied, res := f.callToolRaw(t, cs, tool, args)
	if denied {
		t.Errorf("%s: want ACL pass, got authz_denied: %s", tool, res.Content)
	}
}

func tierArgs(extra map[string]any) map[string]any {
	args := map[string]any{"repo": "github.com/org/app"}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

// TestTierSplitReadTier locks the read-tier tool set: pull and pr_status
// moved DOWN to read (both are read-only on the host); the
// commit/push/merge tools stay denied.
func TestTierSplitReadTier(t *testing.T) {
	f := newTierFixture(t)
	cs := f.connect(t, tierReaderSecret)

	// pull is read-only on the host (diff + download URL) — read tier.
	// base_sha = current HEAD → "no changes" success, proving the guard passed.
	{
		denied, res := f.callToolRaw(t, cs, "pull", tierArgs(map[string]any{"branch": "main", "base_sha": f.baseSHA}))
		if denied {
			t.Errorf("pull as reader: want ACL pass, got authz_denied: %s", res.Content)
		}
		if res.IsError {
			t.Errorf("pull as reader with base_sha=HEAD: want success, got error: %s", res.Content)
		}
	}

	// pr_status is a read-only forge view — read tier. The fixture wires no
	// forge executor, so the call fails AFTER the ACL guard with a forge
	// error, not authz_denied.
	f.requireAllowed(t, cs, "pr_status", tierArgs(map[string]any{"number": 1}))

	// Read-only tools still work.
	f.requireAllowed(t, cs, "status", tierArgs(nil))
	f.requireAllowed(t, cs, "log", tierArgs(nil))
	f.requireAllowed(t, cs, "diff", tierArgs(nil))
	f.requireAllowed(t, cs, "list_branches", tierArgs(nil))
	f.requireAllowed(t, cs, "verify", tierArgs(map[string]any{"branch": "main", "head_tree_sha": strings.Repeat("0", 40), "dirty": false}))
	f.requireAllowed(t, cs, "clone_repo", tierArgs(nil))

	// Commit-tier tools are denied.
	f.requireDenied(t, cs, "apply_commits", tierArgs(map[string]any{
		"base_sha": f.baseSHA,
		"commits":  []map[string]any{{"message": "m", "patch": map[string]any{"name": "p", "size": 1, "sha256": strings.Repeat("a", 64)}}},
	}))
	f.requireDenied(t, cs, "bootstrap_import", tierArgs(map[string]any{
		"message": "m",
		"archive": map[string]any{"name": "a.tar.gz", "size": 1, "sha256": strings.Repeat("a", 64)},
	}))
	f.requireDenied(t, cs, "create_branch", tierArgs(map[string]any{"branch": "feature/x"}))
	f.requireDenied(t, cs, "switch_branch", tierArgs(map[string]any{"branch": "main"}))
	f.requireDenied(t, cs, "sync_branch", tierArgs(map[string]any{"branch": "main"}))
	f.requireDenied(t, cs, "delete_local_branch", tierArgs(map[string]any{"branch": "main"}))
	f.requireDenied(t, cs, "set_repo_identity", tierArgs(map[string]any{"name": "A U", "email": "a@example.com", "confirm": true}))
	f.requireDenied(t, cs, "rewrite_unpushed_identity", tierArgs(map[string]any{"confirm": false}))

	// Push-tier tools are denied.
	f.requireDenied(t, cs, "push", tierArgs(map[string]any{"branch": "main"}))
	f.requireDenied(t, cs, "add_pr_comment", tierArgs(map[string]any{"number": 1, "body": "hi"}))

	// Merge-tier tools are denied.
	f.requireDenied(t, cs, "create_pr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireDenied(t, cs, "create_mr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireDenied(t, cs, "update_pr", tierArgs(map[string]any{"number": 1}))
	f.requireDenied(t, cs, "approve_pr", tierArgs(map[string]any{"number": 1}))
	f.requireDenied(t, cs, "merge_pr", tierArgs(map[string]any{"number": 1}))
}

// TestTierSplitCommitTier locks the commit-tier boundary: the committer can
// mutate the host clone (apply_commits, create_branch, switch_branch,
// bootstrap_import) but gets authz_denied on push, add_pr_comment, and all
// merge-tier tools.
func TestTierSplitCommitTier(t *testing.T) {
	f := newTierFixture(t)
	cs := f.connect(t, tierCommitterSecret)

	// create_branch succeeds (real mutation on the host clone).
	{
		denied, res := f.callToolRaw(t, cs, "create_branch", tierArgs(map[string]any{"branch": "feature/commit-tier"}))
		if denied {
			t.Fatalf("create_branch as committer: want ACL pass, got authz_denied: %s", res.Content)
		}
		if res.IsError {
			t.Fatalf("create_branch as committer: want success, got error: %s", res.Content)
		}
	}

	// switch_branch succeeds (back to main).
	{
		denied, res := f.callToolRaw(t, cs, "switch_branch", tierArgs(map[string]any{"branch": "main"}))
		if denied {
			t.Fatalf("switch_branch as committer: want ACL pass, got authz_denied: %s", res.Content)
		}
		if res.IsError {
			t.Fatalf("switch_branch as committer: want success, got error: %s", res.Content)
		}
	}

	// set_repo_identity succeeds (real mutation on the host clone).
	{
		denied, res := f.callToolRaw(t, cs, "set_repo_identity", tierArgs(map[string]any{"name": "Tier Committer", "email": "committer@example.com", "confirm": true}))
		if denied {
			t.Fatalf("set_repo_identity as committer: want ACL pass, got authz_denied: %s", res.Content)
		}
		if res.IsError {
			t.Fatalf("set_repo_identity as committer: want success, got error: %s", res.Content)
		}
	}

	// rewrite_unpushed_identity plan mode passes the guard (no mutation;
	// the fixture has no unpushed commits, so it returns an empty plan).
	f.requireAllowed(t, cs, "rewrite_unpushed_identity", tierArgs(map[string]any{"confirm": false}))

	// sync_branch passes the guard (the fixture's main has no upstream
	// configured, so the handler errors after the ACL check — not authz).
	f.requireAllowed(t, cs, "sync_branch", tierArgs(map[string]any{"branch": "main"}))

	// delete_local_branch passes the guard (refuses main as the default
	// branch after the ACL check — not authz).
	f.requireAllowed(t, cs, "delete_local_branch", tierArgs(map[string]any{"branch": "main"}))

	// apply_commits passes the ACL guard. With base_sha = current HEAD and a
	// well-formed (empty-tree) patch metadata list, step 1 returns
	// upload_required — proving the guard passed and the handler ran.
	{
		denied, res := f.callToolRaw(t, cs, "apply_commits", tierArgs(map[string]any{
			"base_sha": f.baseSHA,
			"branch":   "main",
			"commits": []map[string]any{{
				"message": "m",
				"patch":   map[string]any{"name": "p.diff", "size": 1, "sha256": strings.Repeat("a", 64)},
			}},
		}))
		if denied {
			t.Errorf("apply_commits as committer: want ACL pass, got authz_denied: %s", res.Content)
		}
	}

	// bootstrap_import passes the ACL guard (fails later on archive upload,
	// not on ACL).
	f.requireAllowed(t, cs, "bootstrap_import", tierArgs(map[string]any{
		"message": "m",
		"archive": map[string]any{"name": "a.tar.gz", "size": 1, "sha256": strings.Repeat("a", 64)},
	}))

	// Push-tier tools are denied.
	f.requireDenied(t, cs, "push", tierArgs(map[string]any{"branch": "main"}))
	f.requireDenied(t, cs, "add_pr_comment", tierArgs(map[string]any{"number": 1, "body": "hi"}))

	// Merge-tier tools are denied.
	f.requireDenied(t, cs, "create_pr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireDenied(t, cs, "create_mr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireDenied(t, cs, "update_pr", tierArgs(map[string]any{"number": 1}))
	f.requireDenied(t, cs, "approve_pr", tierArgs(map[string]any{"number": 1}))
	f.requireDenied(t, cs, "merge_pr", tierArgs(map[string]any{"number": 1}))

	// Read-tier tools still work (hierarchy: commit implies read).
	f.requireAllowed(t, cs, "status", tierArgs(nil))
	f.requireAllowed(t, cs, "pull", tierArgs(map[string]any{"branch": "main", "base_sha": f.baseSHA}))
}

// TestTierSplitPushTier locks the push-tier boundary: the pusher can push to
// origin and comment on PRs (both spend host credentials against the external
// world) but gets authz_denied on every merge-tier tool.
func TestTierSplitPushTier(t *testing.T) {
	f := newTierFixture(t)
	cs := f.connect(t, tierPusherSecret)

	// push passes the ACL guard. Pushing main would be denied by the default
	// push rules (deny: main, master) — a push_denied error, NOT authz_denied.
	// That still proves the ACL guard passed. Use a feature branch that
	// doesn't exist on the remote: git itself rejects it, again not authz.
	{
		denied, res := f.callToolRaw(t, cs, "push", tierArgs(map[string]any{"branch": "feature/nonexistent"}))
		if denied {
			t.Errorf("push as pusher: want ACL pass, got authz_denied: %s", res.Content)
		}
		_ = res
	}

	// add_pr_comment passes the ACL guard (fails later: no forge executor
	// wired in this fixture — a forge error, not authz_denied).
	f.requireAllowed(t, cs, "add_pr_comment", tierArgs(map[string]any{"number": 1, "body": "hi"}))

	// Merge-tier tools are denied.
	f.requireDenied(t, cs, "create_pr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireDenied(t, cs, "create_mr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireDenied(t, cs, "update_pr", tierArgs(map[string]any{"number": 1}))
	f.requireDenied(t, cs, "approve_pr", tierArgs(map[string]any{"number": 1}))
	f.requireDenied(t, cs, "merge_pr", tierArgs(map[string]any{"number": 1}))

	// Commit-tier and read-tier tools still work (hierarchy).
	f.requireAllowed(t, cs, "status", tierArgs(nil))
	f.requireAllowed(t, cs, "create_branch", tierArgs(map[string]any{"branch": "feature/pusher"}))
	f.requireAllowed(t, cs, "set_repo_identity", tierArgs(map[string]any{"name": "P U", "email": "p@example.com", "confirm": true}))
	f.requireAllowed(t, cs, "rewrite_unpushed_identity", tierArgs(map[string]any{"confirm": false}))
	f.requireAllowed(t, cs, "pull", tierArgs(map[string]any{"branch": "main", "base_sha": f.baseSHA}))
}

// TestTierSplitMergeTier locks the top tier: the merger can call every tool.
// Forge tools fail later (no forge executor wired) but never with
// authz_denied.
func TestTierSplitMergeTier(t *testing.T) {
	f := newTierFixture(t)
	cs := f.connect(t, tierMergerSecret)

	// Merge-tier tools pass the ACL guard.
	f.requireAllowed(t, cs, "create_pr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireAllowed(t, cs, "create_mr", tierArgs(map[string]any{"title": "t", "source_branch": "a", "target_branch": "b"}))
	f.requireAllowed(t, cs, "update_pr", tierArgs(map[string]any{"number": 1}))
	f.requireAllowed(t, cs, "approve_pr", tierArgs(map[string]any{"number": 1}))
	f.requireAllowed(t, cs, "merge_pr", tierArgs(map[string]any{"number": 1}))

	// Push-tier tools pass.
	f.requireAllowed(t, cs, "push", tierArgs(map[string]any{"branch": "feature/nonexistent"}))
	f.requireAllowed(t, cs, "add_pr_comment", tierArgs(map[string]any{"number": 1, "body": "hi"}))

	// Commit-tier tools pass.
	f.requireAllowed(t, cs, "create_branch", tierArgs(map[string]any{"branch": "feature/merger"}))
	f.requireAllowed(t, cs, "set_repo_identity", tierArgs(map[string]any{"name": "M U", "email": "m@example.com", "confirm": true}))
	f.requireAllowed(t, cs, "rewrite_unpushed_identity", tierArgs(map[string]any{"confirm": false}))

	// Read-tier tools pass.
	f.requireAllowed(t, cs, "status", tierArgs(nil))
	f.requireAllowed(t, cs, "pull", tierArgs(map[string]any{"branch": "main", "base_sha": f.baseSHA}))
	f.requireAllowed(t, cs, "pr_status", tierArgs(map[string]any{"number": 1}))
}

// TestTierSplitAuditDenied locks that ACL denials are audit-logged with the
// required tier named in the new four-tier vocabulary.
func TestTierSplitAuditDenied(t *testing.T) {
	f := newTierFixture(t)
	cs := f.connect(t, tierCommitterSecret)

	f.requireDenied(t, cs, "push", tierArgs(map[string]any{"branch": "main"}))
	f.requireDenied(t, cs, "merge_pr", tierArgs(map[string]any{"number": 1}))

	log := f.audit.String()
	if !strings.Contains(log, `"status":"denied"`) {
		t.Errorf("audit log missing denial events: %s", log)
	}
	if !strings.Contains(log, "read+commit+push") {
		t.Errorf("audit log missing new tier string in denial params: %s", log)
	}
	if strings.Contains(log, "read+write") {
		t.Errorf("audit log contains old tier string: %s", log)
	}
}
