package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// requireGit skips when no git binary is available.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}
}

// integrationTest gates a real-git integration test: skipped in -short mode
// (push/PR CI and quick local runs) and when git is unavailable, and isolates
// the fixture git environment. Full runs happen in pre-release CI (manual
// workflow dispatch and the release workflow) and local `go test ./...`.
func integrationTest(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping real-git integration test in -short mode (runs in pre-release CI)")
	}
	requireGit(t)
	isolateGitEnv(t)
}

// isolateGitEnv points HOME/XDG at a temp dir and disables system git config
// for the whole test, so fixture git commands never read the developer's
// global config (autocrlf, identity, etc.).
func isolateGitEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// gitOut runs git directly (fixture setup only — never the code under test).
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// writeFile writes a file inside dir, creating parent directories.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// commitAll stages everything and commits with msg.
func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	gitOut(t, dir, "add", "-A")
	gitOut(t, dir, "commit", "-m", msg)
}

// initRepo creates a repo at dir with local identity, one commit on main,
// and the given origin URL.
func initRepo(t *testing.T, dir, origin string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "init", "-b", "main")
	gitOut(t, dir, "config", "user.name", "Test User")
	gitOut(t, dir, "config", "user.email", "test@example.com")
	writeFile(t, dir, "file.txt", "hello\n")
	commitAll(t, dir, "initial")
	if origin != "" {
		gitOut(t, dir, "remote", "add", "origin", origin)
	}
}

// newReadDeps builds a Deps over root whose scanner has already run, with a
// "reader" token holding the given repo grants.
func newReadDeps(t *testing.T, root string, grants map[string]string, fetchInterval time.Duration) *Deps {
	t.Helper()
	scanner, err := repos.NewScanner([]string{root}, 4, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := scanner.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	aclDB, err := acl.New([]acl.TokenConfig{{ID: "reader", Repos: grants}})
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	executor, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	return &Deps{
		ACL:     aclDB,
		Scanner: scanner,
		Audit:   audit.New(&strings.Builder{}, "Test Broker <test@host.local>"),
		Author:  "Test Broker <test@host.local>",
		Version: "test",
		Git:     executor,
		Locks:   gitx.NewLocker(),
		Fetch:   NewFetchThrottle(fetchInterval),
	}
}

// callTool invokes a tool handler directly (white-box; the MCP wiring is
// covered by the e2e tests).
func callTool[In, Out any](t *testing.T, h mcp.ToolHandlerFor[In, Out], in In) (Out, error) {
	t.Helper()
	_, out, err := h(context.Background(), nil, in)
	return out, err
}

// wantCode asserts err is a *gitx.Error with the given code.
func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %q, got nil", code)
	}
	var gerr *gitx.Error
	if !errors.As(err, &gerr) {
		t.Fatalf("err = %v, want *gitx.Error with code %q", err, code)
	}
	if gerr.Code() != code {
		t.Errorf("code = %q, want %q (err: %v)", gerr.Code(), code, err)
	}
}

// repoInputFor builds the embedded repo input.
func ri(id string) repoInput { return repoInput{Repo: id} }

func TestStatusTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)

	// Clean repo.
	out, err := callTool(t, status(d, "reader"), StatusInput{ri("github.com/org/app")})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !out.Clean {
		t.Errorf("clean repo reported dirty: %+v", out.Entries)
	}
	if out.Branch != "main" || out.Detached {
		t.Errorf("branch = %q detached=%v, want main/false", out.Branch, out.Detached)
	}
	if out.HeadSHA == "" {
		t.Error("head_sha empty on clean repo with commits")
	}
	if len(out.Entries) != 0 {
		t.Errorf("entries = %+v, want none", out.Entries)
	}

	// Dirty repo: modified tracked file + untracked file.
	writeFile(t, dir, "file.txt", "hello\nworld\n")
	writeFile(t, dir, "untracked.txt", "new\n")
	out, err = callTool(t, status(d, "reader"), StatusInput{ri("github.com/org/app")})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if out.Clean {
		t.Error("dirty repo reported clean")
	}
	statuses := map[string]string{}
	for _, e := range out.Entries {
		statuses[e.Path] = e.Status
	}
	if statuses["file.txt"] != ".M" {
		t.Errorf("file.txt status = %q, want '.M' (porcelain v2 uses '.' for unmodified; all entries: %v)", statuses["file.txt"], statuses)
	}
	if statuses["untracked.txt"] != "??" {
		t.Errorf("untracked.txt status = %q, want '??'", statuses["untracked.txt"])
	}

	// Unknown repo.
	_, err = callTool(t, status(d, "reader"), StatusInput{ri("org/nope")})
	wantCode(t, err, CodeRepoNotFound)
}

func TestLogTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	writeFile(t, dir, "file.txt", "hello\nsecond\n")
	commitAll(t, dir, "second commit")
	writeFile(t, dir, "file.txt", "hello\nsecond\nthird\n")
	commitAll(t, dir, "third commit")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)

	// Page 1: limit 2 of 3 commits.
	out, err := callTool(t, logTool(d, "reader"), LogInput{repoInput: ri("github.com/org/app"), Limit: 2})
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	if len(out.Commits) != 2 {
		t.Fatalf("commits = %d, want 2", len(out.Commits))
	}
	if out.Commits[0].Subject != "third commit" || out.Commits[1].Subject != "second commit" {
		t.Errorf("unexpected order: %+v", out.Commits)
	}
	if !out.HasMore || out.NextOffset != 2 {
		t.Errorf("has_more=%v next_offset=%d, want true/2", out.HasMore, out.NextOffset)
	}
	if out.Commits[0].SHA == "" {
		t.Errorf("commit sha empty: %+v", out.Commits[0])
	}

	// Page 2.
	out, err = callTool(t, logTool(d, "reader"), LogInput{repoInput: ri("github.com/org/app"), Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("log page 2: %v", err)
	}
	if len(out.Commits) != 1 || out.Commits[0].Subject != "initial" {
		t.Errorf("page 2 = %+v, want just 'initial'", out.Commits)
	}
	if out.HasMore {
		t.Error("has_more true on last page")
	}

	// Ref with ~N suffix.
	out, err = callTool(t, logTool(d, "reader"), LogInput{repoInput: ri("github.com/org/app"), Ref: "HEAD~2", Limit: 1})
	if err != nil {
		t.Fatalf("log HEAD~2: %v", err)
	}
	if len(out.Commits) != 1 || out.Commits[0].Subject != "initial" {
		t.Errorf("HEAD~2 log = %+v, want 'initial'", out.Commits)
	}

	// Option-injection ref is rejected.
	_, err = callTool(t, logTool(d, "reader"), LogInput{repoInput: ri("github.com/org/app"), Ref: "--all"})
	wantCode(t, err, CodeInvalidArg)

	// Limit is capped.
	out, err = callTool(t, logTool(d, "reader"), LogInput{repoInput: ri("github.com/org/app"), Limit: 5000})
	if err != nil {
		t.Fatalf("log capped limit: %v", err)
	}
	if len(out.Commits) > maxLogLimit {
		t.Errorf("limit not capped: got %d commits", len(out.Commits))
	}

	// Commit content is attacker-controlled: a subject embedding \x1e/\x1f
	// control bytes (which git emits raw in %s) must not forge or truncate
	// records — it stays inside the one real commit's subject.
	evil := "evil \x1eFAKESHA\x1fForged Name\x1fforged@x\x1f2026-01-02T00:00:00Z\x1fForged subject\x1e trailing"
	writeFile(t, dir, "file.txt", "hello\nsecond\nthird\nfourth\n")
	commitAll(t, dir, evil)
	out, err = callTool(t, logTool(d, "reader"), LogInput{repoInput: ri("github.com/org/app"), Limit: 10})
	if err != nil {
		t.Fatalf("log with control-char subject: %v", err)
	}
	if len(out.Commits) != 4 {
		t.Fatalf("commits = %d, want 4 (no forged records)", len(out.Commits))
	}
	if out.Commits[0].Subject != evil {
		t.Errorf("control-char subject mangled: %q", out.Commits[0].Subject)
	}
	for _, c := range out.Commits {
		if c.SHA == "FAKESHA" {
			t.Errorf("forged record injected from commit content: %+v", c)
		}
	}
}

func TestDiffTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	writeFile(t, dir, "other.txt", "other\n")
	commitAll(t, dir, "add other")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)
	env := newDPEnv(t, d.Audit, "reader")
	d.DataPlane = env.store

	// Working tree vs HEAD: compact numstat, no diff text.
	writeFile(t, dir, "file.txt", "hello\nchanged\n")
	out, err := callTool(t, diffTool(d, "reader"), DiffInput{repoInput: ri("github.com/org/app"), BaseRef: "HEAD"})
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	if len(out.Files) != 1 || out.Files[0].Path != "file.txt" || out.Files[0].Status != "M" ||
		out.Files[0].Added != 1 || out.Files[0].Deleted != 0 {
		t.Errorf("files = %+v, want one M file.txt +1/-0", out.Files)
	}
	if out.Totals.Files != 1 || out.Totals.Insertions != 1 || out.Totals.Deletions != 0 {
		t.Errorf("totals = %+v", out.Totals)
	}
	if out.Download != nil {
		t.Error("download present without want_patch")
	}

	// Between two refs: added file.
	out, err = callTool(t, diffTool(d, "reader"), DiffInput{repoInput: ri("github.com/org/app"), BaseRef: "HEAD~1", TargetRef: "HEAD"})
	if err != nil {
		t.Fatalf("diff refs: %v", err)
	}
	if len(out.Files) != 1 || out.Files[0].Path != "other.txt" || out.Files[0].Status != "A" {
		t.Errorf("files = %+v, want one A other.txt", out.Files)
	}

	// Path filter limits output to that file.
	out, err = callTool(t, diffTool(d, "reader"), DiffInput{repoInput: ri("github.com/org/app"), BaseRef: "HEAD~1", TargetRef: "HEAD", Path: "file.txt"})
	if err != nil {
		t.Fatalf("diff path: %v", err)
	}
	if len(out.Files) != 0 {
		t.Errorf("path filter leaked files: %+v", out.Files)
	}

	// target_ref without base_ref.
	_, err = callTool(t, diffTool(d, "reader"), DiffInput{repoInput: ri("github.com/org/app"), TargetRef: "HEAD"})
	wantCode(t, err, CodeInvalidArg)

	// Traversal path rejected.
	_, err = callTool(t, diffTool(d, "reader"), DiffInput{repoInput: ri("github.com/org/app"), BaseRef: "HEAD", Path: "../secret"})
	wantCode(t, err, CodeInvalidArg)

	// want_patch: full patch over a single-use download URL.
	out, err = callTool(t, diffTool(d, "reader"), DiffInput{repoInput: ri("github.com/org/app"), BaseRef: "HEAD", WantPatch: true})
	if err != nil {
		t.Fatalf("diff want_patch: %v", err)
	}
	if out.Download == nil {
		t.Fatal("want_patch produced no download URL")
	}
	code, body, hdr := env.get(t, "reader", out.Download.URL)
	if code != http.StatusOK {
		t.Fatalf("download: HTTP %d", code)
	}
	if !strings.Contains(string(body), "+changed") {
		t.Errorf("downloaded patch missing worktree change:\n%s", body)
	}
	sum := sha256.Sum256(body)
	if hdr.Get("X-Content-SHA256") != hex.EncodeToString(sum[:]) || out.Download.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 mismatch: header %q output %q", hdr.Get("X-Content-SHA256"), out.Download.SHA256)
	}
	if int64(len(body)) != out.Download.Size {
		t.Errorf("size = %d, want %d", len(body), out.Download.Size)
	}
	// Single-use: a second GET fails.
	code, _, _ = env.get(t, "reader", out.Download.URL)
	if code == http.StatusOK {
		t.Error("download URL was reusable")
	}

	// Big change: compact response stays small; totals stay exact.
	big := strings.Repeat("aaa line of text\n", 40000) // ~680KB
	writeFile(t, dir, "big.txt", big)
	commitAll(t, dir, "add big")
	writeFile(t, dir, "big.txt", strings.Repeat("bbb different line\n", 40000))
	out, err = callTool(t, diffTool(d, "reader"), DiffInput{repoInput: ri("github.com/org/app"), BaseRef: "HEAD"})
	if err != nil {
		t.Fatalf("diff big: %v", err)
	}
	if len(out.Files) > maxDiffFiles {
		t.Errorf("file list not capped: %d", len(out.Files))
	}
	if out.Totals.Insertions < 40000 {
		t.Errorf("totals not exact for big change: %+v", out.Totals)
	}
}

func TestShowFileTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	writeFile(t, dir, "sub/nested.txt", "nested content\n")
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0xff, 0xfe, 0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, dir, "add nested and binary")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)
	env := newDPEnv(t, d.Audit, "reader")
	d.DataPlane = env.store

	// Text file: metadata only, no content inline.
	out, err := callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: "file.txt"})
	if err != nil {
		t.Fatalf("show_file: %v", err)
	}
	if out.Size != int64(len("hello\n")) || out.Lines != 1 || out.Binary {
		t.Errorf("metadata = %+v, want size 6, lines 1, text", out)
	}
	if out.BlobSHA == "" {
		t.Errorf("blob_sha empty")
	}
	if out.Download != nil {
		t.Error("download present without want_content")
	}
	if out.Ref != "HEAD" {
		t.Errorf("ref = %q, want HEAD default", out.Ref)
	}

	// Nested path.
	out, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: "sub/nested.txt"})
	if err != nil {
		t.Fatalf("show nested: %v", err)
	}
	if out.Lines != 1 || out.Size != int64(len("nested content\n")) {
		t.Errorf("nested metadata = %+v", out)
	}

	// Binary file (NUL byte in the first 8000 bytes): binary flag, no lines.
	out, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: "bin.dat"})
	if err != nil {
		t.Fatalf("show binary: %v", err)
	}
	if !out.Binary || out.Lines != -1 {
		t.Errorf("binary metadata = %+v, want binary with unknown lines", out)
	}

	// A file over the scan cap reports unknown lines but still detects
	// binary from the first 8000 bytes.
	big := bytes.Repeat([]byte("A"), maxFileScanBytes)
	big = append(big, 0x00) // NUL past the scan cap but inside the sniff window? no — past it
	writeFile(t, dir, "big.dat", string(big))
	commitAll(t, dir, "add big")
	out, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: "big.dat"})
	if err != nil {
		t.Fatalf("show big: %v", err)
	}
	if out.Lines != -1 {
		t.Errorf("big file lines = %d, want -1 (over scan cap)", out.Lines)
	}
	if out.Size != int64(len(big)) {
		t.Errorf("size = %d, want %d", out.Size, len(big))
	}

	// want_content: content over a single-use download URL.
	out, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: "file.txt", WantContent: true})
	if err != nil {
		t.Fatalf("show_file want_content: %v", err)
	}
	if out.Download == nil {
		t.Fatal("want_content produced no download URL")
	}
	code, body, hdr := env.get(t, "reader", out.Download.URL)
	if code != http.StatusOK {
		t.Fatalf("download: HTTP %d", code)
	}
	if string(body) != "hello\n" {
		t.Errorf("downloaded content = %q, want hello\\n", body)
	}
	sum := sha256.Sum256(body)
	if out.Download.SHA256 != hex.EncodeToString(sum[:]) || hdr.Get("X-Content-SHA256") != out.Download.SHA256 {
		t.Errorf("sha256 mismatch")
	}
	if hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff header")
	}
	// Single-use.
	code, _, _ = env.get(t, "reader", out.Download.URL)
	if code == http.StatusOK {
		t.Error("download URL was reusable")
	}

	// Missing file.
	_, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: "nope.txt"})
	wantCode(t, err, CodeNotFound)

	// Directory is not a file.
	_, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: "sub"})
	wantCode(t, err, CodeInvalidArg)

	// Path validation rejections.
	for _, bad := range []string{"../secret", "sub/../../x", ".git/config", ".GIT/config", "/etc/passwd", `a\b`, "C:/windows/win.ini", "a:b", ""} {
		_, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: bad})
		wantCode(t, err, CodeInvalidArg)
	}

	// Ref validation.
	_, err = callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Ref: "--output=/tmp/x", Path: "file.txt"})
	wantCode(t, err, CodeInvalidArg)
}

// TestShowFileReadsGitmodules checks that read paths still serve an
// operator-managed .gitmodules: only write paths refuse it.
func TestShowFileReadsGitmodules(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	content := "[sub \"sub\"]\n\tpath = sub\n\turl = https://example.com/sub.git\n"
	writeFile(t, dir, ".gitmodules", content)
	commitAll(t, dir, "add gitmodules")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)
	env := newDPEnv(t, d.Audit, "reader")
	d.DataPlane = env.store

	out, err := callTool(t, showFile(d, "reader"), ShowFileInput{repoInput: ri("github.com/org/app"), Path: ".gitmodules"})
	if err != nil {
		t.Fatalf("show_file .gitmodules: %v", err)
	}
	if out.Size != int64(len(content)) || out.Binary {
		t.Errorf("metadata = %+v, want size %d, text", out, len(content))
	}
}

func TestListBranchesTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	gitOut(t, dir, "branch", "feature/x")
	gitOut(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	gitOut(t, dir, "update-ref", "refs/remotes/origin/feature/x", "HEAD")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)

	out, err := callTool(t, listBranches(d, "reader"), ListBranchesInput{ri("github.com/org/app")})
	if err != nil {
		t.Fatalf("list_branches: %v", err)
	}
	if out.HeadBranch != "main" {
		t.Errorf("head_branch = %q, want main", out.HeadBranch)
	}
	local := map[string]bool{}
	for _, b := range out.Local {
		local[b.Name] = true
		if b.SHA == "" {
			t.Errorf("local branch %q has empty sha", b.Name)
		}
	}
	if !local["main"] || !local["feature/x"] {
		t.Errorf("local branches = %v, want main and feature/x", local)
	}
	remote := map[string]bool{}
	for _, b := range out.Remote {
		remote[b.Name] = true
	}
	if !remote["origin/main"] || !remote["origin/feature/x"] {
		t.Errorf("remote branches = %v, want origin/main and origin/feature/x", remote)
	}
}

// setupFetchRepo builds a working repo at root/org/app whose origin is a
// local bare repo (outside the scan root), pushes main, and returns the
// bare path and a second clone for making upstream changes.
func setupFetchRepo(t *testing.T, root string) (workDir, bareDir, cloneDir string) {
	t.Helper()
	base := t.TempDir()
	bareDir = filepath.Join(base, "origin.git")
	gitOut(t, base, "init", "--bare", "-b", "main", bareDir)

	workDir = filepath.Join(root, "org", "app")
	initRepo(t, workDir, bareDir)
	gitOut(t, workDir, "push", "-u", "origin", "main")

	cloneDir = filepath.Join(base, "clone")
	gitOut(t, base, "clone", bareDir, cloneDir)
	gitOut(t, cloneDir, "config", "user.name", "Other User")
	gitOut(t, cloneDir, "config", "user.email", "other@example.com")
	return workDir, bareDir, cloneDir
}

func TestFetchTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	workDir, _, cloneDir := setupFetchRepo(t, root)
	d := newReadDeps(t, root, map[string]string{"no-remote/org/app": "read"}, 200*time.Millisecond)

	// First fetch succeeds and creates remote-tracking refs.
	out, err := callTool(t, fetchTool(d, "reader"), FetchInput{repoInput: ri("no-remote/org/app")})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if out.Throttled {
		t.Error("first fetch throttled")
	}
	if out.FetchedAt == "" {
		t.Error("fetched_at empty")
	}
	if sha := gitOut(t, workDir, "rev-parse", "refs/remotes/origin/main"); sha == "" {
		t.Error("no remote-tracking ref after fetch")
	}

	// Immediate second fetch is throttled.
	out, err = callTool(t, fetchTool(d, "reader"), FetchInput{repoInput: ri("no-remote/org/app")})
	if err != nil {
		t.Fatalf("fetch 2: %v", err)
	}
	if !out.Throttled {
		t.Error("second fetch not throttled")
	}
	if out.RetryAfterSeconds < 1 {
		t.Errorf("retry_after = %d, want >= 1", out.RetryAfterSeconds)
	}
	if !out.Pruned {
		t.Error("throttled fetch should still report the effective prune setting (true)")
	}

	// After the throttle window, fetch runs again and picks up new upstream
	// commits made through the other clone.
	writeFile(t, cloneDir, "upstream.txt", "from upstream\n")
	commitAll(t, cloneDir, "upstream change")
	gitOut(t, cloneDir, "push", "origin", "main")
	oldSha := gitOut(t, workDir, "rev-parse", "refs/remotes/origin/main")

	time.Sleep(250 * time.Millisecond)
	out, err = callTool(t, fetchTool(d, "reader"), FetchInput{repoInput: ri("no-remote/org/app")})
	if err != nil {
		t.Fatalf("fetch 3: %v", err)
	}
	if out.Throttled {
		t.Error("fetch after throttle window still throttled")
	}
	newSha := gitOut(t, workDir, "rev-parse", "refs/remotes/origin/main")
	if newSha == oldSha {
		t.Error("remote-tracking ref did not move after upstream push + fetch")
	}

	// Prune: a branch deleted on origin disappears from remote-tracking
	// refs on the next default fetch, but is kept with prune=false.
	gitOut(t, cloneDir, "checkout", "-b", "feature")
	writeFile(t, cloneDir, "feature.txt", "feature\n")
	commitAll(t, cloneDir, "feature work")
	gitOut(t, cloneDir, "push", "-u", "origin", "feature")
	gitOut(t, cloneDir, "checkout", "main")

	time.Sleep(250 * time.Millisecond)
	out, err = callTool(t, fetchTool(d, "reader"), FetchInput{repoInput: ri("no-remote/org/app")})
	if err != nil {
		t.Fatalf("fetch feature: %v", err)
	}
	if !out.Pruned {
		t.Error("default fetch not pruned")
	}
	if got := gitOut(t, workDir, "for-each-ref", "refs/remotes/origin/feature"); got == "" {
		t.Error("no remote-tracking ref for feature after fetch")
	}

	// Delete the branch on origin (via the other clone).
	gitOut(t, cloneDir, "push", "origin", "--delete", "feature")

	// prune=false keeps the stale tracking ref.
	no := false
	time.Sleep(250 * time.Millisecond)
	out, err = callTool(t, fetchTool(d, "reader"), FetchInput{repoInput: ri("no-remote/org/app"), Prune: &no})
	if err != nil {
		t.Fatalf("fetch no-prune: %v", err)
	}
	if out.Pruned {
		t.Error("prune=false fetch reports pruned")
	}
	if got := gitOut(t, workDir, "for-each-ref", "refs/remotes/origin/feature"); got == "" {
		t.Error("stale tracking ref wrongly pruned with prune=false")
	}

	// The default fetch prunes it.
	time.Sleep(250 * time.Millisecond)
	out, err = callTool(t, fetchTool(d, "reader"), FetchInput{repoInput: ri("no-remote/org/app")})
	if err != nil {
		t.Fatalf("fetch prune: %v", err)
	}
	if !out.Pruned {
		t.Error("default fetch not pruned (2)")
	}
	if got := gitOut(t, workDir, "for-each-ref", "refs/remotes/origin/feature"); got != "" {
		t.Error("stale tracking ref not pruned by default fetch")
	}
}

func TestVerifyTool(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	workDir, _, cloneDir := setupFetchRepo(t, root)
	d := newReadDeps(t, root, map[string]string{"no-remote/org/app": "read"}, time.Minute)

	treeSHA := gitOut(t, workDir, "rev-parse", "HEAD^{tree}")
	headSHA := gitOut(t, workDir, "rev-parse", "HEAD")

	// Match: same tree, both clean.
	out, err := callTool(t, verifyTool(d, "reader"), VerifyInput{
		repoInput: ri("no-remote/org/app"), Branch: "main", HeadTreeSHA: treeSHA, Dirty: false,
	})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !out.Match {
		t.Errorf("expected match, got mismatches %v (host: %+v)", out.Mismatches, out.Host)
	}
	if out.Host.TreeSHA != treeSHA || out.Host.HeadSHA != headSHA {
		t.Errorf("host state = %+v, want tree %s head %s", out.Host, treeSHA, headSHA)
	}
	if out.Host.Upstream != "origin/main" {
		t.Errorf("upstream = %q, want origin/main", out.Host.Upstream)
	}
	if out.Host.CheckedOutBranch != "main" {
		t.Errorf("checked_out_branch = %q, want main", out.Host.CheckedOutBranch)
	}

	// Tree mismatch.
	out, err = callTool(t, verifyTool(d, "reader"), VerifyInput{
		repoInput: ri("no-remote/org/app"), Branch: "main",
		HeadTreeSHA: "0000000000000000000000000000000000000000", Dirty: false,
	})
	if err != nil {
		t.Fatalf("verify mismatch: %v", err)
	}
	if out.Match || !contains(out.Mismatches, "tree_mismatch") {
		t.Errorf("expected tree_mismatch, got match=%v mismatches=%v", out.Match, out.Mismatches)
	}
	if out.Host.TreeSHA != treeSHA {
		t.Errorf("host tree sha not reported on mismatch: %+v", out.Host)
	}

	// Client dirty.
	out, err = callTool(t, verifyTool(d, "reader"), VerifyInput{
		repoInput: ri("no-remote/org/app"), Branch: "main", HeadTreeSHA: treeSHA, Dirty: true,
	})
	if err != nil {
		t.Fatalf("verify client dirty: %v", err)
	}
	if out.Match || !contains(out.Mismatches, "client_dirty") {
		t.Errorf("expected client_dirty, got %v", out.Mismatches)
	}

	// Host dirty.
	writeFile(t, workDir, "file.txt", "hello\nhost edit\n")
	out, err = callTool(t, verifyTool(d, "reader"), VerifyInput{
		repoInput: ri("no-remote/org/app"), Branch: "main", HeadTreeSHA: treeSHA, Dirty: false,
	})
	if err != nil {
		t.Fatalf("verify host dirty: %v", err)
	}
	if out.Match || !contains(out.Mismatches, "host_dirty") {
		t.Errorf("expected host_dirty, got %v", out.Mismatches)
	}
	gitOut(t, workDir, "checkout", "--", "file.txt")

	// Ahead/behind vs upstream: one local commit, one upstream commit.
	writeFile(t, workDir, "local.txt", "local\n")
	commitAll(t, workDir, "local commit")
	writeFile(t, cloneDir, "up.txt", "upstream\n")
	commitAll(t, cloneDir, "upstream commit")
	gitOut(t, cloneDir, "push", "origin", "main")
	gitOut(t, workDir, "fetch", "origin")

	out, err = callTool(t, verifyTool(d, "reader"), VerifyInput{
		repoInput: ri("no-remote/org/app"), Branch: "main",
		HeadTreeSHA: gitOut(t, workDir, "rev-parse", "HEAD^{tree}"), Dirty: false,
	})
	if err != nil {
		t.Fatalf("verify ahead/behind: %v", err)
	}
	if out.Host.Ahead != 1 || out.Host.Behind != 1 {
		t.Errorf("ahead/behind = %d/%d, want 1/1 (host: %+v)", out.Host.Ahead, out.Host.Behind, out.Host)
	}

	// Missing branch.
	_, err = callTool(t, verifyTool(d, "reader"), VerifyInput{
		repoInput: ri("no-remote/org/app"), Branch: "no-such-branch", HeadTreeSHA: treeSHA,
	})
	wantCode(t, err, CodeNotFound)

	// Invalid branch name.
	_, err = callTool(t, verifyTool(d, "reader"), VerifyInput{
		repoInput: ri("no-remote/org/app"), Branch: "--help", HeadTreeSHA: treeSHA,
	})
	wantCode(t, err, CodeInvalidArg)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestValidateHexSHA(t *testing.T) {
	// Settled rule (plan overview, "Hash-format support"): client-supplied
	// full shas are 40 hex (sha1 repos) or 64 hex (sha256 repos).
	valid := []string{
		strings.Repeat("a", 40),
		strings.Repeat("0123456789abcdef", 4)[:40],
		strings.Repeat("b", 64),
		strings.Repeat("0123456789abcdef", 4),
		strings.ToUpper(strings.Repeat("c", 40)),
		strings.ToUpper(strings.Repeat("d", 64)),
	}
	for _, sha := range valid {
		if err := validateHexSHA(sha, "test_sha"); err != nil {
			t.Errorf("validateHexSHA(%d chars) = %v, want nil", len(sha), err)
		}
	}
	invalid := []string{
		"",
		strings.Repeat("a", 39),
		strings.Repeat("a", 41),
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("g", 40), // non-hex
		strings.Repeat("a", 40) + "~1",
		"HEAD",
	}
	for _, sha := range invalid {
		if err := validateHexSHA(sha, "test_sha"); err == nil {
			t.Errorf("validateHexSHA(%q) = nil, want error", sha)
		}
	}
}

// TestShaLikeBranchNamesRejected confirms the branch-name guard rejects
// names that look like a commit sha at BOTH object-format lengths (40-hex
// sha1 and 64-hex sha256) — such names are ambiguous with shas in
// rev-parse. The pattern check runs before any git invocation.
func TestShaLikeBranchNamesRejected(t *testing.T) {
	for _, name := range []string{
		strings.Repeat("1", 40),
		strings.Repeat("2", 64),
		strings.Repeat("abcdef", 10) + "abcd", // 64 hex
	} {
		if !hexSHAPattern.MatchString(name) {
			t.Errorf("hexSHAPattern does not match %d-char name %q", len(name), name)
		}
	}
	// Near-misses must NOT be treated as shas (they are valid branch names).
	for _, name := range []string{
		strings.Repeat("1", 39),
		strings.Repeat("1", 41),
		strings.Repeat("1", 63),
		strings.Repeat("1", 65),
		"deadbeef", // short hex is a fine branch name
	} {
		if hexSHAPattern.MatchString(name) {
			t.Errorf("hexSHAPattern unexpectedly matches %q", name)
		}
	}
}

func TestValidateRef(t *testing.T) {
	valid := []string{"main", "feature/x", "HEAD", "HEAD~1", "HEAD^2", "v1.2.3", "abc123def", "a/b/c/d"}
	for _, ref := range valid {
		if err := validateRef(ref); err != nil {
			t.Errorf("validateRef(%q) = %v, want nil", ref, err)
		}
	}
	invalid := []string{"", "--all", "-x", "a..b", "a:b", "HEAD@{upstream}", "ref with spaces", "a;rm", strings.Repeat("a", 300)}
	for _, ref := range invalid {
		if err := validateRef(ref); err == nil {
			t.Errorf("validateRef(%q) = nil, want error", ref)
		}
	}
}

func TestValidateRepoPath(t *testing.T) {
	// .gitmodules stays valid here: read paths (show_file, diff) use
	// validateRepoPath only, so an operator-managed .gitmodules remains
	// readable. Write paths use validateWritePath, which refuses it.
	valid := []string{"file.txt", "sub/dir/file.txt", "a.b/c-d_e", ".gitmodules", "sub/.gitmodules"}
	for _, p := range valid {
		if err := validateRepoPath(p); err != nil {
			t.Errorf("validateRepoPath(%q) = %v, want nil", p, err)
		}
	}
	invalid := []string{"", "../x", "a/../b", "./x", "a//b", ".git/config", "x/.Git/y", "/abs", `a\b`, "C:/x", "a:b", "x/"}
	for _, p := range invalid {
		if err := validateRepoPath(p); err == nil {
			t.Errorf("validateRepoPath(%q) = nil, want error", p)
		}
	}
}

// TestValidateWritePath checks the write-path variant: everything
// validateRepoPath rejects, plus .gitmodules in any segment,
// case-insensitive. Names that merely contain the word stay valid.
func TestValidateWritePath(t *testing.T) {
	valid := []string{"file.txt", "sub/dir/file.txt", "a.b/c-d_e", "gitmodules.txt", "sub/gitmodules", "x.gitmodules.y"}
	for _, p := range valid {
		if err := validateWritePath(p); err != nil {
			t.Errorf("validateWritePath(%q) = %v, want nil", p, err)
		}
	}
	invalid := []string{"", "../x", ".git/config", ".gitmodules", "sub/.gitmodules", ".GitModules", "x/.GITMODULES/y"}
	for _, p := range invalid {
		if err := validateWritePath(p); err == nil {
			t.Errorf("validateWritePath(%q) = nil, want error", p)
		}
	}
}
