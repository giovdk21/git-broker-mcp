package tools

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// TestDeleteLocalBranchTool covers the guarded local delete: merge-commit
// landing, squash landing (content-based check — the tip is NOT an
// ancestor), unmerged refusal, conflict refusal, checked-out refusal,
// default-branch refusal, backup namespace, unknown branch, and the
// advisory note when the remote branch still exists.
func TestDeleteLocalBranchTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	workDir, _, cloneDir := setupFetchRepo(t, root)
	d := newReadDeps(t, root, map[string]string{"no-remote/org/app": "read+commit"}, time.Minute)

	del := func(branch string) (DeleteLocalBranchOutput, error) {
		return callTool(t, deleteLocalBranchTool(d, "reader"), DeleteLocalBranchInput{repoInput: ri("no-remote/org/app"), Branch: branch})
	}
	refExists := func(ref string) bool {
		return gitOut(t, workDir, "for-each-ref", ref) != ""
	}
	isAncestor := func(a, b string) bool {
		cmd := exec.Command("git", "-C", workDir, "merge-base", "--is-ancestor", a, b)
		return cmd.Run() == nil
	}
	var gerr *gitx.Error

	// Case A: merge-commit landing — feature tip IS an ancestor of origin/main.
	gitOut(t, cloneDir, "checkout", "-q", "-b", "feature-merge")
	writeFile(t, cloneDir, "merged.txt", "merged\n")
	commitAll(t, cloneDir, "merged work")
	gitOut(t, cloneDir, "push", "-u", "origin", "feature-merge")
	gitOut(t, cloneDir, "checkout", "-q", "main")
	gitOut(t, cloneDir, "merge", "-q", "--no-ff", "-m", "merge feature-merge", "feature-merge")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	gitOut(t, workDir, "checkout", "-q", "-b", "feature-merge", "origin/feature-merge")
	gitOut(t, workDir, "checkout", "-q", "main")
	out, err := del("feature-merge")
	if err != nil {
		t.Fatalf("delete merge-merged branch: %v", err)
	}
	if out.Target != "origin/main" {
		t.Errorf("target = %q, want origin/main", out.Target)
	}
	if refExists("refs/heads/feature-merge") {
		t.Error("branch ref still exists after delete")
	}
	if out.Note == "" {
		t.Error("expected advisory note: origin/feature-merge still exists on the remote")
	}

	// Case B: squash landing — the feature tip is NOT an ancestor of
	// origin/main, but its content is contained (trial merge is a no-op).
	gitOut(t, cloneDir, "checkout", "-q", "-b", "feature-squash")
	writeFile(t, cloneDir, "squashed.txt", "squashed\n")
	commitAll(t, cloneDir, "squash work")
	gitOut(t, cloneDir, "push", "-u", "origin", "feature-squash")
	gitOut(t, cloneDir, "checkout", "-q", "main")
	gitOut(t, cloneDir, "merge", "-q", "--squash", "feature-squash")
	gitOut(t, cloneDir, "commit", "-q", "-m", "squash feature-squash")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	gitOut(t, workDir, "checkout", "-q", "-b", "feature-squash", "origin/feature-squash")
	gitOut(t, workDir, "checkout", "-q", "main")
	if isAncestor("refs/heads/feature-squash", "refs/remotes/origin/main") {
		t.Fatal("fixture error: squashed feature tip should not be an ancestor of origin/main")
	}
	out, err = del("feature-squash")
	if err != nil {
		t.Fatalf("delete squash-merged branch (content-based check): %v", err)
	}
	if refExists("refs/heads/feature-squash") {
		t.Error("squash-merged branch ref still exists after delete")
	}

	// Case C: unmerged unique content — refused, ref untouched.
	gitOut(t, cloneDir, "checkout", "-q", "-b", "feature-unmerged")
	writeFile(t, cloneDir, "unique.txt", "unique\n")
	commitAll(t, cloneDir, "unmerged work")
	gitOut(t, cloneDir, "push", "-u", "origin", "feature-unmerged")
	gitOut(t, cloneDir, "checkout", "-q", "main")
	gitOut(t, workDir, "fetch", "origin")
	gitOut(t, workDir, "checkout", "-q", "-b", "feature-unmerged", "origin/feature-unmerged")
	gitOut(t, workDir, "checkout", "-q", "main")
	_, err = del("feature-unmerged")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Errorf("unmerged delete: err = %v, want CodeInvalidArg", err)
	}
	if !refExists("refs/heads/feature-unmerged") {
		t.Error("unmerged branch was deleted despite refusal")
	}

	// Case D: conflicting content — merge-tree exits non-zero, refused.
	gitOut(t, cloneDir, "checkout", "-q", "-b", "feature-conflict")
	writeFile(t, cloneDir, "file.txt", "conflicting feature content\n")
	commitAll(t, cloneDir, "conflicting feature change")
	gitOut(t, cloneDir, "push", "-u", "origin", "feature-conflict")
	gitOut(t, cloneDir, "checkout", "-q", "main")
	writeFile(t, cloneDir, "file.txt", "conflicting main content\n")
	commitAll(t, cloneDir, "conflicting main change")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")
	gitOut(t, workDir, "checkout", "-q", "-b", "feature-conflict", "origin/feature-conflict")
	gitOut(t, workDir, "checkout", "-q", "main")
	_, err = del("feature-conflict")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Errorf("conflicting delete: err = %v, want CodeInvalidArg", err)
	}
	if !refExists("refs/heads/feature-conflict") {
		t.Error("conflicting branch was deleted despite refusal")
	}

	// Case E: checked-out branch — refused.
	gitOut(t, workDir, "checkout", "-q", "feature-unmerged")
	_, err = del("feature-unmerged")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg || !strings.Contains(gerr.Message(), "checked out") {
		t.Errorf("checked-out delete: err = %v, want checked-out refusal", err)
	}
	gitOut(t, workDir, "checkout", "-q", "main")

	// Case F: default branch — refused (with main NOT checked out, so the
	// default-branch guard fires, not the checked-out guard).
	gitOut(t, workDir, "checkout", "-q", "feature-unmerged")
	_, err = del("main")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg || !strings.Contains(gerr.Message(), "default branch") {
		t.Errorf("default-branch delete: err = %v, want default-branch refusal", err)
	}
	gitOut(t, workDir, "checkout", "-q", "main")

	// Case G: backup namespace — refused by checkBranchName.
	_, err = del("backup/x")
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Errorf("backup namespace delete: err = %v, want CodeInvalidArg", err)
	}

	// Case H: unknown branch — not_found.
	_, err = del("nonexistent")
	if !errors.As(err, &gerr) || gerr.Code() != CodeNotFound {
		t.Errorf("unknown branch delete: err = %v, want CodeNotFound", err)
	}
}

// TestDeleteLocalBranchNoOrigin covers the local-default anchor for repos
// without an origin remote: merged branches delete, unmerged refuse, and no
// remote advisory note is produced.
func TestDeleteLocalBranchNoOrigin(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	workDir := filepath.Join(root, "localonly")
	initRepo(t, workDir, "")

	// feature merged into main locally with a merge commit.
	gitOut(t, workDir, "checkout", "-q", "-b", "feature")
	writeFile(t, workDir, "f.txt", "f\n")
	commitAll(t, workDir, "feature work")
	gitOut(t, workDir, "checkout", "-q", "main")
	gitOut(t, workDir, "merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	// unmerged branch with unique content.
	gitOut(t, workDir, "checkout", "-q", "-b", "unmerged")
	writeFile(t, workDir, "u.txt", "u\n")
	commitAll(t, workDir, "unmerged work")
	gitOut(t, workDir, "checkout", "-q", "main")

	d := newReadDeps(t, root, map[string]string{"no-remote/localonly": "read+commit"}, time.Minute)
	del := func(branch string) (DeleteLocalBranchOutput, error) {
		return callTool(t, deleteLocalBranchTool(d, "reader"), DeleteLocalBranchInput{repoInput: ri("no-remote/localonly"), Branch: branch})
	}

	out, err := del("feature")
	if err != nil {
		t.Fatalf("delete merged branch (no origin): %v", err)
	}
	if out.Target != "main" {
		t.Errorf("target = %q, want main (local default)", out.Target)
	}
	if gitOut(t, workDir, "for-each-ref", "refs/heads/feature") != "" {
		t.Error("feature ref still exists after delete")
	}
	if out.Note != "" {
		t.Errorf("no-origin repo should produce no remote note, got %q", out.Note)
	}

	_, err = del("unmerged")
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Errorf("unmerged delete (no origin): err = %v, want CodeInvalidArg", err)
	}
	if gitOut(t, workDir, "for-each-ref", "refs/heads/unmerged") == "" {
		t.Error("unmerged branch was deleted despite refusal")
	}
}
