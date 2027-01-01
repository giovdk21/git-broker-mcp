package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Push/pull/branch-tool integration tests. Fully offline: the "remote" is a
// local bare repo, so the repo ID falls back to the path under the scan root.

// remoteFixture sets up root/remote.git (bare) and root/org/app (clone whose
// origin is the bare repo's local path, so the discovered repo ID is
// "no-remote/org/app").
type remoteFixture struct {
	root   string
	remote string
	host   string
}

func newRemoteFixture(t *testing.T) *remoteFixture {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	gitOut(t, "", "init", "-q", "--bare", "-b", "main", remote)
	host := filepath.Join(root, "org", "app")
	if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, "", "clone", "-q", remote, host)
	gitOut(t, host, "config", "user.name", "Test User")
	gitOut(t, host, "config", "user.email", "test@example.com")
	writeFile(t, host, "file.txt", "hello\n")
	commitAll(t, host, "initial")
	gitOut(t, host, "push", "-q", "origin", "main")
	return &remoteFixture{root: root, remote: remote, host: host}
}

func (f *remoteFixture) deps(t *testing.T, tokens ...acl.TokenConfig) (*Deps, *dpEnv) {
	t.Helper()
	d, _, env := newWriteDeps(t, f.root, tokens)
	return d, env
}

func pushTokens() []acl.TokenConfig {
	return []acl.TokenConfig{
		{
			ID:    "writer",
			Repos: map[string]string{"no-remote/org/app": "read+commit+push"},
			Push:  &acl.PushConfig{Allow: []string{"feature/*"}},
		},
		{
			ID:    "agent",
			Repos: map[string]string{"no-remote/org/app": "read+commit+push"},
			Push:  &acl.PushConfig{Allow: []string{"agent/*"}},
		},
	}
}

func pushInput(branch string) PushInput {
	return PushInput{repoInput: repoInput{Repo: "no-remote/org/app"}, Branch: branch}
}

// writerTokensLocal is writerTokens (apply_test.go) for fixtures whose
// origin is a local path, so the discovered repo ID is no-remote/org/app
// instead of github.com/org/app.
func writerTokensLocal() []acl.TokenConfig {
	return []acl.TokenConfig{
		{
			ID:    "writer",
			Repos: map[string]string{"no-remote/org/app": "read+commit"},
			Push:  &acl.PushConfig{Allow: []string{"feature/*"}},
		},
	}
}

func TestPushAllowedBranch(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _ := f.deps(t, pushTokens()...)

	gitOut(t, f.host, "checkout", "-q", "-b", "feature/x")
	writeFile(t, f.host, "x.txt", "x\n")
	commitAll(t, f.host, "x work")
	want := gitOut(t, f.host, "rev-parse", "HEAD")

	out, err := callTool(t, pushTool(d, "writer"), pushInput("feature/x"))
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if out.PushedSHA != want {
		t.Errorf("pushed_sha = %s, want %s", out.PushedSHA, want)
	}
	if got := gitOut(t, f.remote, "rev-parse", "refs/heads/feature/x"); got != want {
		t.Errorf("remote branch = %s, want %s", got, want)
	}
}

func TestPushDeniedByRules(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	// broadwriter's allow list matches everything, so the default deny
	// list (main, master) is the only thing that can block it — this
	// isolates deny-list enforcement from allow-list enforcement.
	tokens := append(pushTokens(), acl.TokenConfig{
		ID:    "broadwriter",
		Repos: map[string]string{"no-remote/org/app": "read+commit+push"},
		Push:  &acl.PushConfig{Allow: []string{"*"}},
	})
	d, _ := f.deps(t, tokens...)

	gitOut(t, f.host, "checkout", "-q", "-b", "feature/x")
	gitOut(t, f.host, "checkout", "-q", "main")
	gitOut(t, f.host, "branch", "master")
	gitOut(t, f.host, "branch", "random")

	denied := []struct {
		name   string
		token  string
		branch string
	}{
		{"deny list main (allow * matches)", "broadwriter", "main"},
		{"deny list master (allow * matches)", "broadwriter", "master"},
		{"not in allow list", "writer", "random"},
		{"per-token isolation", "agent", "feature/x"},
	}
	for _, tc := range denied {
		t.Run(tc.name, func(t *testing.T) {
			_, err := callTool(t, pushTool(d, tc.token), pushInput(tc.branch))
			var gerr *gitx.Error
			if !errors.As(err, &gerr) || gerr.Code() != CodePushDenied {
				t.Fatalf("err = %v, want code %q", err, CodePushDenied)
			}
		})
	}

	// A branch that passes both lists pushes fine — proving the denials
	// above come from the rules, not from a broken push path.
	out, err := callTool(t, pushTool(d, "broadwriter"), pushInput("random"))
	if err != nil {
		t.Fatalf("push random (allowed): %v", err)
	}
	if got := gitOut(t, f.remote, "rev-parse", "refs/heads/random"); got != out.PushedSHA {
		t.Errorf("remote random = %s, want %s", got, out.PushedSHA)
	}

	// Nothing denied reached the remote (main is there from fixture setup).
	refs := gitOut(t, f.remote, "for-each-ref", "--format=%(refname)", "refs/heads")
	if !strings.Contains(refs, "refs/heads/main") {
		t.Errorf("remote lost the setup main branch: %q", refs)
	}
	for _, absent := range []string{"refs/heads/master", "refs/heads/feature"} {
		if strings.Contains(refs, absent) {
			t.Errorf("remote unexpectedly has %s: %q", absent, refs)
		}
	}
}

// TestPushNonFastForwardRejected checks the broker never force-pushes: after
// rewriting local history, the push is a non-fast-forward and git's
// fast-forward-only default rejects it, leaving the remote unchanged.
// (Force-push was removed entirely — see ADR 0003.)
func TestPushNonFastForwardRejected(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _ := f.deps(t, pushTokens()...)

	gitOut(t, f.host, "checkout", "-q", "-b", "feature/y")
	writeFile(t, f.host, "y.txt", "v1\n")
	commitAll(t, f.host, "y v1")
	if _, err := callTool(t, pushTool(d, "writer"), pushInput("feature/y")); err != nil {
		t.Fatalf("initial push: %v", err)
	}
	v1 := gitOut(t, f.remote, "rev-parse", "refs/heads/feature/y")

	// Rewrite local history: the next push is a non-fast-forward.
	gitOut(t, f.host, "reset", "--hard", "-q", "HEAD~1")
	writeFile(t, f.host, "y.txt", "v2 rewritten\n")
	commitAll(t, f.host, "y v2 rewritten")

	if _, err := callTool(t, pushTool(d, "writer"), pushInput("feature/y")); err == nil {
		t.Fatal("non-fast-forward push: expected rejection, got success")
	}
	if got := gitOut(t, f.remote, "rev-parse", "refs/heads/feature/y"); got != v1 {
		t.Errorf("remote = %s, want unchanged %s", got, v1)
	}
}

func TestPushMissingBranch(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _ := f.deps(t, pushTokens()...)

	_, err := callTool(t, pushTool(d, "writer"), pushInput("feature/nope"))
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeNotFound {
		t.Fatalf("err = %v, want code %q", err, CodeNotFound)
	}
}

// TestPushAutoTracksUpstream locks ADR 0024: the first successful broker push
// of a branch establishes its upstream tracking config on the host when both
// branch.<name> keys are entirely absent; later pushes and pre-configured
// (fully or partially) branches are left untouched, and upstream_set is true
// only for the call that performed the auto-track. Audit logging: the set is
// logged, both-keys-present skips are silent, partial-config skips are logged.
func TestPushAutoTracksUpstream(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, auditBuf, _ := newWriteDeps(t, f.root, pushTokens())

	// Fresh branch: checkout -b sets no branch.* config.
	gitOut(t, f.host, "checkout", "-q", "-b", "feature/autotrack")
	writeFile(t, f.host, "at.txt", "v1\n")
	commitAll(t, f.host, "at v1")

	out, err := callTool(t, pushTool(d, "writer"), pushInput("feature/autotrack"))
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if !out.UpstreamSet {
		t.Error("upstream_set = false on first push of an untracked branch, want true")
	}
	if got := gitOut(t, f.host, "config", "--get", "branch.feature/autotrack.remote"); got != "origin" {
		t.Errorf("branch.remote = %q, want origin", got)
	}
	if got := gitOut(t, f.host, "config", "--get", "branch.feature/autotrack.merge"); got != "refs/heads/feature/autotrack" {
		t.Errorf("branch.merge = %q, want refs/heads/feature/autotrack", got)
	}
	if got := gitOut(t, f.host, "rev-parse", "--abbrev-ref", "feature/autotrack@{upstream}"); got != "origin/feature/autotrack" {
		t.Errorf("upstream resolves to %q, want origin/feature/autotrack", got)
	}
	if !strings.Contains(auditBuf.String(), `"auto_track":"set"`) {
		t.Errorf("audit log missing the auto-track event:\n%s", auditBuf.String())
	}

	// Second push: tracking already configured → untouched, upstream_set false,
	// and no auto_track audit event (both keys present skips silently).
	writeFile(t, f.host, "at.txt", "v2\n")
	commitAll(t, f.host, "at v2")
	before := auditBuf.Len()
	out, err = callTool(t, pushTool(d, "writer"), pushInput("feature/autotrack"))
	if err != nil {
		t.Fatalf("second push: %v", err)
	}
	if out.UpstreamSet {
		t.Error("upstream_set = true on second push, want false (already configured)")
	}
	if delta := auditBuf.String()[before:]; strings.Contains(delta, `"auto_track"`) {
		t.Errorf("both-keys-present push logged an auto_track event:\n%s", delta)
	}

	// Pre-configured custom tracking must never be clobbered — and stays silent.
	gitOut(t, f.host, "checkout", "-q", "-b", "feature/custom")
	writeFile(t, f.host, "c.txt", "c\n")
	commitAll(t, f.host, "c work")
	gitOut(t, f.host, "config", "branch.feature/custom.remote", "origin")
	gitOut(t, f.host, "config", "branch.feature/custom.merge", "refs/heads/main")
	before = auditBuf.Len()
	out, err = callTool(t, pushTool(d, "writer"), pushInput("feature/custom"))
	if err != nil {
		t.Fatalf("push custom: %v", err)
	}
	if out.UpstreamSet {
		t.Error("upstream_set = true for a pre-configured branch, want false")
	}
	if got := gitOut(t, f.host, "config", "--get", "branch.feature/custom.merge"); got != "refs/heads/main" {
		t.Errorf("custom merge config clobbered: %q, want refs/heads/main", got)
	}
	if delta := auditBuf.String()[before:]; strings.Contains(delta, `"auto_track"`) {
		t.Errorf("custom-config push logged an auto_track event:\n%s", delta)
	}

	// Partial config (only one key present) must not be clobbered — and is
	// the one skip case that IS audit-logged.
	gitOut(t, f.host, "checkout", "-q", "-b", "feature/partial")
	writeFile(t, f.host, "p.txt", "p\n")
	commitAll(t, f.host, "p work")
	gitOut(t, f.host, "config", "branch.feature/partial.remote", "origin")
	before = auditBuf.Len()
	out, err = callTool(t, pushTool(d, "writer"), pushInput("feature/partial"))
	if err != nil {
		t.Fatalf("push partial: %v", err)
	}
	if out.UpstreamSet {
		t.Error("upstream_set = true for a partially-configured branch, want false")
	}
	if delta := auditBuf.String()[before:]; !strings.Contains(delta, `"auto_track":"skipped-config-partial"`) {
		t.Errorf("partial-config push missing the skip audit event:\n%s", delta)
	}
	list := gitOut(t, f.host, "config", "--local", "--list")
	if strings.Contains(list, "branch.feature/partial.merge") {
		t.Errorf("partial config gained a merge key:\n%s", list)
	}
	if !strings.Contains(list, "branch.feature/partial.remote=origin") {
		t.Errorf("partial config lost its remote key:\n%s", list)
	}
}

// ---- Pull ----

func pullInput(branch, base string) PullInput {
	return PullInput{repoInput: repoInput{Repo: "no-remote/org/app"}, Branch: branch, BaseSHA: base}
}

func TestPullRoundTrip(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, env := f.deps(t, pushTokens()...)

	// Client clone at the current host state.
	client := filepath.Join(t.TempDir(), "client")
	gitOut(t, "", "clone", "-q", f.host, client)
	gitOut(t, client, "config", "user.name", "C")
	gitOut(t, client, "config", "user.email", "c@example.com")
	base := gitOut(t, f.host, "rev-parse", "main")

	// Host advances (another operator commit).
	writeFile(t, f.host, "file.txt", "hello v2\n")
	writeFile(t, f.host, "new.txt", "new file\n")
	commitAll(t, f.host, "host work")
	head := gitOut(t, f.host, "rev-parse", "main")

	out, err := callTool(t, pullTool(d, "writer"), pullInput("main", base))
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !out.Changed || out.HeadSHA != head || out.CommitsBehind != 1 {
		t.Errorf("out = %+v", out)
	}
	if out.Download == nil {
		t.Fatal("no download URL")
	}

	// Client streams the patch over the download URL, verifies the digest,
	// applies it, and verifies the tree hash.
	code, patch, hdr := env.get(t, "writer", out.Download.URL)
	if code != http.StatusOK {
		t.Fatalf("download: HTTP %d", code)
	}
	sum := sha256.Sum256(patch)
	if out.Download.SHA256 != hex.EncodeToString(sum[:]) || hdr.Get("X-Content-SHA256") != out.Download.SHA256 {
		t.Errorf("download digest mismatch")
	}
	if int64(len(patch)) != out.Download.Size {
		t.Errorf("download size = %d, want %d", len(patch), out.Download.Size)
	}
	applyPatch(t, client, string(patch))
	gitOut(t, client, "add", "-A")
	gotTree := gitOut(t, client, "write-tree")
	if gotTree != out.HeadTreeSHA {
		t.Errorf("client tree after apply = %s, want host tree %s", gotTree, out.HeadTreeSHA)
	}
	// Single-use.
	code, _, _ = env.get(t, "writer", out.Download.URL)
	if code == http.StatusOK {
		t.Error("download URL was reusable")
	}
}

func TestPullNoChanges(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _ := f.deps(t, pushTokens()...)

	head := gitOut(t, f.host, "rev-parse", "main")
	out, err := callTool(t, pullTool(d, "writer"), pullInput("main", head))
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if out.Changed || out.Download != nil {
		t.Errorf("out = %+v, want unchanged with no download", out)
	}
	if out.HeadTreeSHA == "" {
		t.Errorf("head_tree_sha empty")
	}
}

func TestPullUnknownBase(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _ := f.deps(t, pushTokens()...)

	_, err := callTool(t, pullTool(d, "writer"), pullInput("main", "1111111111111111111111111111111111111111"))
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Fatalf("err = %v, want code %q", err, CodeInvalidArg)
	}
	// Malformed base sha.
	_, err = callTool(t, pullTool(d, "writer"), pullInput("main", "not-a-sha"))
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Fatalf("err = %v, want code %q", err, CodeInvalidArg)
	}
}

func TestPullTooLarge(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _ := f.deps(t, pushTokens()...)

	base := gitOut(t, f.host, "rev-parse", "main")
	// A file larger than the pull cap.
	big := strings.Repeat("line of content\n", (maxDownloadBytes/16)+1)
	writeFile(t, f.host, "big.txt", big)
	commitAll(t, f.host, "big file")

	_, err := callTool(t, pullTool(d, "writer"), pullInput("main", base))
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeTooLarge {
		t.Fatalf("err = %v, want code %q", err, CodeTooLarge)
	}
}

// applyPatch applies a patch string to the repo at dir via git apply stdin.
func applyPatch(t *testing.T, dir, patch string) {
	t.Helper()
	gitOutStdin(t, dir, patch, "apply", "-")
}

// gitOutStdin runs git with input on stdin (fixture setup only).
func gitOutStdin(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// ---- Branch tools ----

func TestSwitchBranch(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, _ := newWriteDeps(t, root, writerTokens())

	gitOut(t, host, "checkout", "-q", "-b", "feature/sw")
	writeFile(t, host, "sw.txt", "sw\n")
	commitAll(t, host, "sw work")
	featureSHA := gitOut(t, host, "rev-parse", "HEAD")
	gitOut(t, host, "checkout", "-q", "main")

	out, err := callTool(t, switchBranchTool(d, "writer"), SwitchBranchInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "feature/sw",
	})
	if err != nil {
		t.Fatalf("switch_branch: %v", err)
	}
	if out.Branch != "feature/sw" || out.PreviousBranch != "main" || out.HeadSHA != featureSHA {
		t.Errorf("out = %+v", out)
	}
	if got := gitOut(t, host, "rev-parse", "--abbrev-ref", "HEAD"); got != "feature/sw" {
		t.Errorf("host now on %q", got)
	}

	// Missing branch.
	_, err = callTool(t, switchBranchTool(d, "writer"), SwitchBranchInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "feature/nope",
	})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeNotFound {
		t.Fatalf("err = %v, want code %q", err, CodeNotFound)
	}

	// Dirty tree refusal.
	writeFile(t, host, "dirty.txt", "dirty\n")
	_, err = callTool(t, switchBranchTool(d, "writer"), SwitchBranchInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "main",
	})
	if !errors.As(err, &gerr) || gerr.Code() != CodeHostDirty {
		t.Fatalf("err = %v, want code %q", err, CodeHostDirty)
	}
}

func TestCreateBranch(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, _ := newWriteDeps(t, root, writerTokens())

	mainSHA := gitOut(t, host, "rev-parse", "main")
	out, err := callTool(t, createBranchTool(d, "writer"), CreateBranchInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "feature/new",
	})
	if err != nil {
		t.Fatalf("create_branch: %v", err)
	}
	if out.Branch != "feature/new" || out.BaseRef != "HEAD" || out.HeadSHA != mainSHA {
		t.Errorf("out = %+v", out)
	}
	if got := gitOut(t, host, "rev-parse", "--abbrev-ref", "HEAD"); got != "feature/new" {
		t.Errorf("host now on %q", got)
	}

	// Already exists.
	_, err = callTool(t, createBranchTool(d, "writer"), CreateBranchInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "feature/new",
	})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Fatalf("err = %v, want code %q", err, CodeInvalidArg)
	}

	// Invalid names (including sha-like names at both hash-format lengths).
	for _, name := range []string{"-dash", "a..b", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222222222222222222222222222", "HEAD"} {
		_, err = callTool(t, createBranchTool(d, "writer"), CreateBranchInput{
			repoInput: repoInput{Repo: "github.com/org/app"}, Branch: name,
		})
		if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
			t.Errorf("branch %q: err = %v, want code %q", name, err, CodeInvalidArg)
		}
	}

	// From an explicit base ref.
	gitOut(t, host, "checkout", "-q", "main")
	out, err = callTool(t, createBranchTool(d, "writer"), CreateBranchInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "feature/from-ref", BaseRef: "main",
	})
	if err != nil {
		t.Fatalf("create from ref: %v", err)
	}
	if out.HeadSHA != mainSHA || out.BaseRef != "main" {
		t.Errorf("out = %+v", out)
	}
}

func TestCreateBranchEmptyRepo(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := emptyHostRepo(t, root)
	d, _, _ := newWriteDeps(t, root, writerTokens())

	// On an empty repo, omitting base_ref creates the first (unborn) branch.
	out, err := callTool(t, createBranchTool(d, "writer"), CreateBranchInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "feature/first",
	})
	if err != nil {
		t.Fatalf("create_branch on empty repo: %v", err)
	}
	if out.HeadSHA != "" {
		t.Errorf("head_sha = %q, want empty on unborn branch", out.HeadSHA)
	}
	if got := gitOut(t, host, "symbolic-ref", "HEAD"); got != "refs/heads/feature/first" {
		t.Errorf("HEAD = %q", got)
	}
}
