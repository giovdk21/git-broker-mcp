package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// newScannedDeps builds a Deps over root (scanner already run) with the
// given token configs. Skips in -short mode and without git.
func newScannedDeps(t *testing.T, root string, tokens []acl.TokenConfig) *Deps {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping real-git integration test in -short mode")
	}
	scanner, err := repos.NewScanner([]string{root}, 4, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := scanner.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	aclDB, err := acl.New(tokens)
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	gx, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	auditBuf := &strings.Builder{}
	return &Deps{
		ACL:     aclDB,
		Scanner: scanner,
		Audit:   audit.New(auditBuf, "Test Broker <test@host.local>"),
		Author:  "Test Broker <test@host.local>",
		Version: "test",
		Git:     gx,
		Locks:   gitx.NewLocker(),
		Fetch:   NewFetchThrottle(time.Minute),
	}
}

// newNoOriginDeps builds a Deps over a scan root containing one REAL git
// repo without an origin remote (repo ID "no-remote/local/app", branch main with one
// commit).
func newNoOriginDeps(t *testing.T) (*Deps, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "local", "app")
	initRepo(t, dir, "") // real repo, no origin (helper in read_tools_test.go)
	d := newScannedDeps(t, root, []acl.TokenConfig{
		{ID: "writer", Repos: map[string]string{"no-remote/local/app": "read+commit+push"}},
	})
	return d, dir
}

// TestFetchNoOrigin checks fetch fails with a clear no_remote error on a
// repo without an origin remote, instead of git's cryptic failure.
func TestFetchNoOrigin(t *testing.T) {
	d, _ := newNoOriginDeps(t)
	_, err := callTool(t, fetchTool(d, "writer"), FetchInput{repoInput: repoInput{Repo: "no-remote/local/app"}})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeNoRemote {
		t.Fatalf("err = %v, want code %q", err, CodeNoRemote)
	}
}

// TestPushNoOrigin checks push fails with no_remote before any git runs.
func TestPushNoOrigin(t *testing.T) {
	d, _ := newNoOriginDeps(t)
	_, err := callTool(t, pushTool(d, "writer"), PushInput{repoInput: repoInput{Repo: "no-remote/local/app"}, Branch: "main"})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeNoRemote {
		t.Fatalf("err = %v, want code %q", err, CodeNoRemote)
	}
}

// TestPullWorksNoOrigin checks the host→client sync path needs no origin:
// pull diffs two LOCAL host commits and hands out a download URL, so an
// operator commit made directly on the host reaches the client without any
// remote configured.
func TestPullWorksNoOrigin(t *testing.T) {
	d, dir := newNoOriginDeps(t)
	auditBuf := &strings.Builder{}
	dp := newDPEnv(t, audit.New(auditBuf, "Test Broker <test@host.local>"), "writer")
	d.DataPlane = dp.store

	base := gitOut(t, dir, "rev-parse", "HEAD")
	// Operator makes a change directly on the host clone (outside MCP).
	writeFile(t, dir, "file.txt", "host change\n")
	gitOut(t, dir, "add", "file.txt")
	gitOut(t, dir, "commit", "-m", "host change")

	out, err := callTool(t, pullTool(d, "writer"), PullInput{
		repoInput: repoInput{Repo: "no-remote/local/app"},
		Branch:    "main",
		BaseSHA:   base,
	})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !out.Changed || out.Download == nil {
		t.Fatalf("pull = %+v, want changed with a download URL", out)
	}
	if out.CommitsBehind != 1 {
		t.Errorf("commits_behind = %d, want 1", out.CommitsBehind)
	}
	// The download actually serves the patch.
	status, body, _ := dp.get(t, "writer", out.Download.URL)
	if status != 200 {
		t.Fatalf("download GET status = %d", status)
	}
	if !strings.Contains(string(body), "host change") {
		t.Errorf("patch missing the host change:\n%s", body)
	}
}

// TestListReposHasOrigin checks list_repos advertises has_origin per repo.
func TestListReposHasOrigin(t *testing.T) {
	d, _ := newNoOriginDeps(t)
	out, err := callTool(t, listRepos(d, "writer"), ListReposInput{})
	if err != nil {
		t.Fatalf("list_repos: %v", err)
	}
	if len(out.Repos) != 1 {
		t.Fatalf("repos = %+v, want 1", out.Repos)
	}
	if out.Repos[0].HasOrigin {
		t.Errorf("no-origin repo advertised has_origin=true: %+v", out.Repos[0])
	}
	if out.Repos[0].ID != "no-remote/local/app" {
		t.Errorf("repo ID = %q, want no-remote/local/app (fallback qualifier + relative path)", out.Repos[0].ID)
	}
	if out.Repos[0].DefaultBranch != "main" {
		t.Errorf("default_branch = %q, want main", out.Repos[0].DefaultBranch)
	}
}

// TestListReposDefaultBranchUnborn checks that an EMPTY host repo advertises
// the unborn branch name — the name the host will use for its first commit —
// so a client can git init -b with the same name.
func TestListReposDefaultBranchUnborn(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "local", "empty")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "init", "-b", "trunk") // unborn branch, no commits
	want := gitOut(t, dir, "symbolic-ref", "--short", "HEAD")
	if want != "trunk" {
		t.Fatalf("test setup: symbolic-ref = %q, want trunk", want)
	}
	d := newScannedDeps(t, root, []acl.TokenConfig{
		{ID: "writer", Repos: map[string]string{"no-remote/local/empty": "read+commit+push"}},
	})
	out, err := callTool(t, listRepos(d, "writer"), ListReposInput{})
	if err != nil {
		t.Fatalf("list_repos: %v", err)
	}
	if len(out.Repos) != 1 {
		t.Fatalf("repos = %+v, want 1", out.Repos)
	}
	if out.Repos[0].DefaultBranch != "trunk" {
		t.Errorf("default_branch = %q, want the unborn branch name trunk", out.Repos[0].DefaultBranch)
	}
}
