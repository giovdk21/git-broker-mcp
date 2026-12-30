package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRefUpdatesDisarmHooks locks the executor contract that broker-driven
// mutations never run clone/operator hooks (repo.go disarmArgs): a planted
// reference-transaction hook must not fire on the update-ref paths of
// sync_branch and delete_local_branch. The control assertion (a bare
// update-ref DOES fire) proves the hook is live, so the test cannot pass
// vacuously on platforms where hook execution differs.
func TestRefUpdatesDisarmHooks(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	workDir, _, cloneDir := setupFetchRepo(t, root)

	// Fixture prep BEFORE planting the hook (fixture git ops would fire it):
	// advance origin/main, then create (a) "behind": not checked out, one
	// commit behind its upstream -> sync_branch takes the update-ref path;
	// (b) "copied": points at the old main tip, an ancestor of the new
	// origin/main -> delete_local_branch's content check passes.
	writeFile(t, cloneDir, "upstream.txt", "from upstream\n")
	commitAll(t, cloneDir, "upstream change")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	gitOut(t, workDir, "branch", "behind", "main")
	gitOut(t, workDir, "branch", "--set-upstream-to=origin/main", "behind")
	gitOut(t, workDir, "branch", "copied", "main")

	d := newReadDeps(t, root, map[string]string{"no-remote/org/app": "read+commit"}, time.Minute)

	// Plant a reference-transaction hook in the clone that logs every firing.
	logPath := filepath.Join(root, "hooklog")
	hooksDir := filepath.Join(workDir, ".git", "hooks")
	writeFile(t, hooksDir, "reference-transaction",
		"#!/bin/sh\necho \"fired:$1\" >> \""+filepath.ToSlash(logPath)+"\"\n")
	if err := os.Chmod(filepath.Join(hooksDir, "reference-transaction"), 0o755); err != nil {
		t.Fatal(err)
	}
	hookLog := func() string {
		b, err := os.ReadFile(logPath)
		if err != nil {
			return ""
		}
		return string(b)
	}

	// Control: a bare update-ref (no disarm) fires the hook — without this,
	// an empty log below could mean "hooks never run here" rather than
	// "the broker disarmed them".
	gitOut(t, workDir, "update-ref", "refs/heads/hook-control", "HEAD")
	if !strings.Contains(hookLog(), "fired:") {
		t.Skip("control failed: reference-transaction hook did not fire on a bare update-ref on this platform — hook semantics not exercisable here")
	}
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// sync_branch, not-checked-out fast-forward: takes the update-ref path.
	out, err := callTool(t, syncBranchTool(d, "reader"), SyncBranchInput{repoInput: ri("no-remote/org/app"), Branch: "behind"})
	if err != nil {
		t.Fatalf("sync_branch: %v", err)
	}
	if !out.Changed {
		t.Fatal("sync_branch did not move the branch — test would pass vacuously")
	}
	if log := hookLog(); log != "" {
		t.Errorf("sync_branch update-ref fired the hook:\n%s", log)
	}

	// delete_local_branch: takes the update-ref -d path.
	out2, err := callTool(t, deleteLocalBranchTool(d, "reader"), DeleteLocalBranchInput{repoInput: ri("no-remote/org/app"), Branch: "copied"})
	if err != nil {
		t.Fatalf("delete_local_branch: %v", err)
	}
	if gitOut(t, workDir, "for-each-ref", "refs/heads/copied") != "" {
		t.Fatal("delete_local_branch did not delete the branch — test would pass vacuously")
	}
	if log := hookLog(); log != "" {
		t.Errorf("delete_local_branch update-ref fired the hook:\n%s", log)
	}
	_ = out2
}
