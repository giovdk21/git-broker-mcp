package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// TestSyncBranchTool covers the fast-forward-only host-side sync: up-to-date
// no-op, behind → fast-forward (checked out and not), ahead-only no-op,
// missing upstream, dirty worktree refusal, diverged refusal, unknown branch.
// Fixture tracking refs are refreshed with direct git (fixture setup only),
// never through the fetch tool, so the fetch throttle never interferes.
func TestSyncBranchTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	workDir, _, cloneDir := setupFetchRepo(t, root)
	d := newReadDeps(t, root, map[string]string{"no-remote/org/app": "read+commit"}, time.Minute)

	sync := func(branch string) (SyncBranchOutput, error) {
		return callTool(t, syncBranchTool(d, "reader"), SyncBranchInput{repoInput: ri("no-remote/org/app"), Branch: branch})
	}

	// Up to date: no-op.
	out, err := sync("main")
	if err != nil {
		t.Fatalf("sync up-to-date: %v", err)
	}
	if out.Changed {
		t.Error("changed on up-to-date branch")
	}
	if out.Upstream != "origin/main" {
		t.Errorf("upstream = %q, want origin/main", out.Upstream)
	}

	// Unknown branch: not_found.
	_, err = sync("nonexistent")
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeNotFound {
		t.Errorf("unknown branch: err = %v, want code %q", err, CodeNotFound)
	}

	// Behind, checked out: fast-forward moves ref AND worktree.
	writeFile(t, cloneDir, "upstream.txt", "from upstream\n")
	commitAll(t, cloneDir, "upstream change")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	out, err = sync("main")
	if err != nil {
		t.Fatalf("sync behind: %v", err)
	}
	if !out.Changed {
		t.Error("behind branch not fast-forwarded")
	}
	if out.Behind != 1 {
		t.Errorf("behind = %d, want 1", out.Behind)
	}
	if _, err := os.Stat(filepath.Join(workDir, "upstream.txt")); err != nil {
		t.Error("worktree not updated by fast-forward of checked-out branch")
	}
	if head := gitOut(t, workDir, "rev-parse", "refs/heads/main"); head != out.HeadSHA {
		t.Error("head_sha does not match refs/heads/main after sync")
	}

	// Ahead only: no-op report, ref does not move.
	writeFile(t, workDir, "local.txt", "local\n")
	commitAll(t, workDir, "local change")
	out, err = sync("main")
	if err != nil {
		t.Fatalf("sync ahead-only: %v", err)
	}
	if out.Changed {
		t.Error("ahead-only branch should not move")
	}
	if out.Ahead != 1 || out.Behind != 0 {
		t.Errorf("ahead/behind = %d/%d, want 1/0", out.Ahead, out.Behind)
	}
	gitOut(t, workDir, "reset", "--hard", "origin/main")

	// Behind, NOT checked out: ref moves via update-ref, worktree untouched.
	gitOut(t, workDir, "checkout", "-q", "-b", "feature")
	gitOut(t, workDir, "checkout", "-q", "main")
	gitOut(t, workDir, "branch", "--set-upstream-to=origin/main", "feature")
	writeFile(t, cloneDir, "up2.txt", "second\n")
	commitAll(t, cloneDir, "second upstream change")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	out, err = sync("feature")
	if err != nil {
		t.Fatalf("sync feature: %v", err)
	}
	if !out.Changed {
		t.Error("feature not fast-forwarded")
	}
	if got, want := gitOut(t, workDir, "rev-parse", "refs/heads/feature"), gitOut(t, workDir, "rev-parse", "refs/remotes/origin/main"); got != want {
		t.Error("feature tip did not move to origin/main")
	}
	// Bring the checked-out main up to date too, for the next cases.
	if _, err := sync("main"); err != nil {
		t.Fatalf("resync main: %v", err)
	}

	// No upstream configured (both branch.* keys absent): the config-gap
	// message (ADR 0024), not the fetch advice.
	gitOut(t, workDir, "checkout", "-q", "-b", "noup")
	_, err = sync("noup")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Errorf("no-upstream sync: err = %v, want code %q", err, CodeInvalidArg)
	} else if want := `branch "noup" has no upstream tracking config on the host; an operator must set it on the host clone`; gerr.Message() != want {
		t.Errorf("no-upstream message = %q, want %q", gerr.Message(), want)
	}
	gitOut(t, workDir, "checkout", "-q", "main")

	// Upstream config present but the tracking ref does not exist: the
	// existing fetch advice is kept (ADR 0024).
	gitOut(t, workDir, "checkout", "-q", "-b", "stale")
	gitOut(t, workDir, "config", "branch.stale.remote", "origin")
	gitOut(t, workDir, "config", "branch.stale.merge", "refs/heads/gone")
	_, err = sync("stale")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Errorf("stale-ref sync: err = %v, want code %q", err, CodeInvalidArg)
	} else if !strings.Contains(gerr.Message(), "call fetch first") {
		t.Errorf("stale-ref message = %q, want the fetch advice", gerr.Message())
	}
	gitOut(t, workDir, "checkout", "-q", "main")

	// Partial config (exactly one key present): git also reports "no upstream
	// configured" — the operator message applies here too (ADR 0024).
	gitOut(t, workDir, "checkout", "-q", "-b", "partial")
	gitOut(t, workDir, "config", "branch.partial.remote", "origin")
	_, err = sync("partial")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Errorf("partial-config sync: err = %v, want code %q", err, CodeInvalidArg)
	} else if want := `branch "partial" has no upstream tracking config on the host; an operator must set it on the host clone`; gerr.Message() != want {
		t.Errorf("partial-config message = %q, want %q", gerr.Message(), want)
	}
	gitOut(t, workDir, "checkout", "-q", "main")

	// Behind + dirty worktree (checked out): refused with host_dirty.
	writeFile(t, cloneDir, "up3.txt", "third\n")
	commitAll(t, cloneDir, "third upstream change")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	writeFile(t, workDir, "dirty.txt", "dirty\n")
	_, err = sync("main")
	if !errors.As(err, &gerr) || gerr.Code() != CodeHostDirty {
		t.Errorf("dirty sync: err = %v, want code %q", err, CodeHostDirty)
	}
	if err := os.Remove(filepath.Join(workDir, "dirty.txt")); err != nil {
		t.Fatal(err)
	}
	out, err = sync("main")
	if err != nil || !out.Changed {
		t.Errorf("sync after cleaning: changed=%v err=%v", out.Changed, err)
	}

	// Diverged (ahead AND behind): refused, never forced.
	writeFile(t, workDir, "local2.txt", "local2\n")
	commitAll(t, workDir, "local divergent change")
	writeFile(t, cloneDir, "other2.txt", "other2\n")
	commitAll(t, cloneDir, "other divergent change")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	_, err = sync("main")
	if !errors.As(err, &gerr) || gerr.Code() != CodeDiverged {
		t.Errorf("diverged sync: err = %v, want code %q", err, CodeDiverged)
	}
	// The ref must be untouched by the refused sync.
	if head := gitOut(t, workDir, "rev-parse", "refs/heads/main"); head == gitOut(t, workDir, "rev-parse", "refs/remotes/origin/main") {
		t.Error("diverged branch was moved despite refusal")
	}
}

// TestPullReportsUpstreamDivergence locks the pull tool's divergence
// reporting: when the host's local branch lags its upstream tracking ref
// (e.g. after a forge-side merge), the response says so instead of silently
// serving stale content.
func TestPullReportsUpstreamDivergence(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	workDir, _, cloneDir := setupFetchRepo(t, root)
	d := newReadDeps(t, root, map[string]string{"no-remote/org/app": "read"}, time.Minute)

	// Upstream moves; the host's local main lags until synced.
	writeFile(t, cloneDir, "upstream.txt", "from upstream\n")
	commitAll(t, cloneDir, "upstream change")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")

	base := gitOut(t, workDir, "rev-parse", "refs/heads/main")
	out, err := callTool(t, pullTool(d, "reader"), PullInput{repoInput: ri("no-remote/org/app"), Branch: "main", BaseSHA: base})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if out.Upstream != "origin/main" {
		t.Errorf("upstream = %q, want origin/main", out.Upstream)
	}
	if out.Behind != 1 {
		t.Errorf("behind = %d, want 1 (local main lags origin/main)", out.Behind)
	}
	if out.Changed {
		t.Error("changed with base == local tip")
	}
}
