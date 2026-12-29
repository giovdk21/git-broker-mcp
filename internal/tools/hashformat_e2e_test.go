package tools_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/tools"
)

// Hash-format verification: the full read+commit+push loop against
// a real sha256 repo (git init --object-format=sha256, git >= 2.29; skipped
// with a clear message on older git). Every parser of git output must stay
// format-agnostic — shas are opaque strings, never parsed by length. This
// test asserts the loop works end to end on sha256 and that every sha the
// broker reports is a 64-hex string.
//
// Fully offline (the remote is a local bare repo); skipped in -short mode.

var sha256HexRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func requireSHA256Hex(t *testing.T, what, sha string) {
	t.Helper()
	if !sha256HexRE.MatchString(sha) {
		t.Errorf("%s = %q, want a 64-char lowercase hex sha (sha256 repo)", what, sha)
	}
}

// TestSHA256RepoLoop runs status → log → create_branch → apply_commits
// (metadata → upload → retry) → verify → diff → show_file → push → pull →
// switch_branch against a sha256 host repo, over real MCP HTTP + the data
// plane, mirroring TestWriteLoopEndToEnd.
func TestSHA256RepoLoop(t *testing.T) {
	f := newWriteFixtureFormat(t, "sha256")

	// Sanity: the fixture really is a sha256 repo.
	if got := gitOutW(t, f.host, "rev-parse", "--show-object-format"); got != "sha256" {
		t.Fatalf("host object format = %q, want sha256", got)
	}
	requireSHA256Hex(t, "fixture baseSHA", f.baseSHA)

	cs := f.connect(t, e2eWriterSecret)

	// status: HEAD sha is 64-hex, tree clean.
	st, res := callReadTool[tools.StatusOutput](t, cs, "status", map[string]any{
		"repo": "no-remote/org/app",
	})
	if res.IsError {
		t.Fatalf("status error: %s", res.Content)
	}
	requireSHA256Hex(t, "status head_sha", st.HeadSHA)
	if !st.Clean || st.Branch != "main" {
		t.Errorf("status = %+v, want clean on main", st)
	}

	// log: commit shas are 64-hex.
	lg, res := callReadTool[tools.LogOutput](t, cs, "log", map[string]any{
		"repo": "no-remote/org/app",
	})
	if res.IsError {
		t.Fatalf("log error: %s", res.Content)
	}
	if len(lg.Commits) == 0 {
		t.Fatal("log returned no commits")
	}
	for i, c := range lg.Commits {
		requireSHA256Hex(t, fmt.Sprintf("log commits[%d].sha", i), c.SHA)
	}

	// create_branch.
	cb, res := callReadTool[tools.CreateBranchOutput](t, cs, "create_branch", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/sha256",
	})
	if res.IsError {
		t.Fatalf("create_branch error: %s", res.Content)
	}
	if cb.HeadSHA != f.baseSHA {
		t.Errorf("create_branch head = %s, want base %s", cb.HeadSHA, f.baseSHA)
	}
	requireSHA256Hex(t, "create_branch head_sha", cb.HeadSHA)
	requireSHA256Hex(t, "create_branch tree_sha", cb.TreeSHA)

	// The client works on the branch and makes one commit.
	gitOutW(t, f.client, "checkout", "-q", "-b", "feature/sha256")
	if err := os.WriteFile(filepath.Join(f.client, "file.txt"), []byte("hello sha256\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, f.client, "add", "-A")
	gitOutW(t, f.client, "commit", "-qm", "sha256 work")

	clientSHA := gitOutW(t, f.client, "rev-parse", "HEAD")
	requireSHA256Hex(t, "client HEAD", clientSHA)
	patch := []byte(gitOutW(t, f.client, "format-patch", "-1", "--stdout", "HEAD"))
	sum := sha256.Sum256(patch)
	commitsMeta := []map[string]any{{
		"message": "sha256 work",
		"patch": map[string]any{
			"name":   "patch-0.diff",
			"size":   len(patch),
			"sha256": hex.EncodeToString(sum[:]),
		},
	}}

	// apply_commits step 1: metadata only → upload_required.
	req1, res := callReadTool[tools.ApplyCommitsOutput](t, cs, "apply_commits", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/sha256", "base_sha": f.baseSHA, "commits": commitsMeta,
	})
	if res.IsError {
		t.Fatalf("apply_commits metadata error: %s", res.Content)
	}
	if req1.Status != "upload_required" || req1.RequestState == "" || len(req1.Uploads) != 1 {
		t.Fatalf("apply_commits step 1 = %+v, want upload_required with 1 URL", req1)
	}

	// Stream the patch to its upload URL.
	code, _, _ := f.httpDo(t, http.MethodPut, req1.Uploads[0].URL, e2eWriterSecret, patch)
	if code != http.StatusOK {
		t.Fatalf("upload patch: HTTP %d", code)
	}

	// apply_commits step 2: retry with request_state.
	applied, res := callReadTool[tools.ApplyCommitsOutput](t, cs, "apply_commits", map[string]any{
		"repo": "no-remote/org/app", "request_state": req1.RequestState,
	})
	if res.IsError {
		t.Fatalf("apply_commits retry error: %s", res.Content)
	}
	if applied.Status != "applied" || applied.Applied != 1 {
		t.Fatalf("applied = %+v", applied)
	}
	requireSHA256Hex(t, "apply head_sha", applied.HeadSHA)
	requireSHA256Hex(t, "apply tree_sha", applied.TreeSHA)
	if len(applied.Commits) != 1 {
		t.Fatalf("applied commits = %+v", applied.Commits)
	}
	requireSHA256Hex(t, "apply commits[0].commit_sha", applied.Commits[0].CommitSHA)
	requireSHA256Hex(t, "apply commits[0].tree_sha", applied.Commits[0].TreeSHA)

	// Tree-level equality with the client (host re-authors, so commit
	// shas differ by design; trees must match).
	clientTree := gitOutW(t, f.client, "rev-parse", "HEAD^{tree}")
	requireSHA256Hex(t, "client tree", clientTree)
	if applied.TreeSHA != clientTree {
		t.Errorf("host tree = %s, want client tree %s", applied.TreeSHA, clientTree)
	}

	// verify: match on tree sha + clean flags.
	verify, res := callReadTool[tools.VerifyOutput](t, cs, "verify", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/sha256", "head_tree_sha": clientTree, "dirty": false,
	})
	if res.IsError {
		t.Fatalf("verify error: %s", res.Content)
	}
	if !verify.Match {
		t.Errorf("verify = %+v, want match", verify)
	}
	requireSHA256Hex(t, "verify host head_sha", verify.Host.HeadSHA)
	requireSHA256Hex(t, "verify host tree_sha", verify.Host.TreeSHA)

	// diff between the base and the new tip: one modified file.
	df, res := callReadTool[tools.DiffOutput](t, cs, "diff", map[string]any{
		"repo": "no-remote/org/app", "base_ref": f.baseSHA, "target_ref": applied.HeadSHA,
	})
	if res.IsError {
		t.Fatalf("diff error: %s", res.Content)
	}
	if df.Totals.Files != 1 || len(df.Files) != 1 || df.Files[0].Path != "file.txt" || df.Files[0].Status != "M" {
		t.Errorf("diff = %+v, want one modified file.txt", df)
	}

	// show_file at the new tip: 64-hex blob sha, correct size/lines.
	sf, res := callReadTool[tools.ShowFileOutput](t, cs, "show_file", map[string]any{
		"repo": "no-remote/org/app", "ref": "feature/sha256", "path": "file.txt",
	})
	if res.IsError {
		t.Fatalf("show_file error: %s", res.Content)
	}
	requireSHA256Hex(t, "show_file blob_sha", sf.BlobSHA)
	if sf.Size != int64(len("hello sha256\n")) || sf.Lines != 1 || sf.Binary {
		t.Errorf("show_file = %+v", sf)
	}

	// push (feature/* is allowed for the writer token).
	pushed, res := callReadTool[tools.PushOutput](t, cs, "push", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/sha256",
	})
	if res.IsError {
		t.Fatalf("push error: %s", res.Content)
	}
	if pushed.PushedSHA != applied.HeadSHA {
		t.Errorf("pushed sha = %s, want %s", pushed.PushedSHA, applied.HeadSHA)
	}

	// A fresh clone of the remote has the client's content.
	fresh := filepath.Join(t.TempDir(), "fresh")
	gitOutW(t, "", "clone", "-q", "-b", "feature/sha256", f.remote, fresh)
	if got := gitOutW(t, fresh, "rev-parse", "HEAD^{tree}"); got != clientTree {
		t.Errorf("fresh clone tree = %s, want %s", got, clientTree)
	}

	// pull: the host advances, the client syncs via the download URL.
	if err := os.WriteFile(filepath.Join(f.host, "host-note.txt"), []byte("host side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOutW(t, f.host, "add", "-A")
	gitOutW(t, f.host, "commit", "-qm", "host work")

	pull, res := callReadTool[tools.PullOutput](t, cs, "pull", map[string]any{
		"repo": "no-remote/org/app", "branch": "feature/sha256", "base_sha": applied.HeadSHA,
	})
	if res.IsError {
		t.Fatalf("pull error: %s", res.Content)
	}
	if !pull.Changed || pull.Download == nil {
		t.Fatalf("pull = %+v, want changed with download URL", pull)
	}
	requireSHA256Hex(t, "pull head_sha", pull.HeadSHA)
	requireSHA256Hex(t, "pull head_tree_sha", pull.HeadTreeSHA)

	code, patchBytes, hdr := f.httpDo(t, http.MethodGet, pull.Download.URL, e2eWriterSecret, nil)
	if code != http.StatusOK {
		t.Fatalf("pull download: HTTP %d", code)
	}
	dlSum := sha256.Sum256(patchBytes)
	if pull.Download.SHA256 != hex.EncodeToString(dlSum[:]) || hdr.Get("X-Content-SHA256") != pull.Download.SHA256 {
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

	// switch_branch back to main.
	sw, res := callReadTool[tools.SwitchBranchOutput](t, cs, "switch_branch", map[string]any{
		"repo": "no-remote/org/app", "branch": "main",
	})
	if res.IsError {
		t.Fatalf("switch_branch error: %s", res.Content)
	}
	if sw.Branch != "main" || sw.PreviousBranch != "feature/sha256" {
		t.Errorf("switch = %+v", sw)
	}

	// The audit log recorded the loop without leaking patch content.
	log := f.audit.String()
	for _, tool := range []string{"status", "log", "create_branch", "apply_commits", "verify", "diff", "show_file", "push", "pull", "switch_branch", "dp_upload", "dp_download"} {
		if !strings.Contains(log, `"tool":"`+tool+`"`) {
			t.Errorf("audit log missing %s event", tool)
		}
	}
	if strings.Contains(log, "hello sha256") || strings.Contains(log, "diff --git") {
		t.Errorf("audit log leaked patch content")
	}
}
