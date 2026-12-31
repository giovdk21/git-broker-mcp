package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/config"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Write-tier integration tests: real git repos, real executor, real data
// plane over HTTP, handlers invoked white-box (MCP wiring is covered by the
// e2e tests). Fully offline.

// dpEnv is a test data plane: a Store plus an HTTP server exposing its
// upload/download endpoints behind Origin validation (the capability URL
// is the sole credential; no bearer auth).
type dpEnv struct {
	store *dataplane.Store
	url   string
}

// newDPEnv builds a data plane test environment.
func newDPEnv(t *testing.T, auditLog *audit.Logger, tokenIDs ...string) *dpEnv {
	t.Helper()
	secrets := map[string]string{}
	for _, id := range tokenIDs {
		secrets[id] = id + "-secret-0000001"
	}
	authenticator, err := auth.New(secrets, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	store, err := dataplane.NewStore(dataplane.Options{Dir: t.TempDir(), Audit: auditLog})
	if err != nil {
		t.Fatalf("dataplane.NewStore: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(dataplane.UploadPath, authenticator.OriginMiddleware(http.HandlerFunc(store.UploadHandler)))
	mux.Handle(dataplane.DownloadPath, authenticator.OriginMiddleware(http.HandlerFunc(store.DownloadHandler)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(store.Close)
	store.SetPublicURL(srv.URL)
	return &dpEnv{store: store, url: srv.URL}
}

// put streams body to a capability URL. The tokenID parameter is retained
// for call-site compatibility but ignored: the capability URL is the sole
// credential, so no Authorization header is sent.
func (e *dpEnv) put(t *testing.T, tokenID, url string, body []byte) *http.Response {
	t.Helper()
	res, err := e.putErr(tokenID, url, body)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// putErr is put without the testing.T: it returns errors instead of failing
// the test, so it is safe to call from worker goroutines (t.Fatal must only
// run on the test goroutine).
func (e *dpEnv) putErr(tokenID, url string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("PUT %s: %v", url, err)
	}
	return res, nil
}

// get streams a capability URL. The tokenID parameter is retained for
// call-site compatibility but ignored: the capability URL is the sole
// credential, so no Authorization header is sent.
func (e *dpEnv) get(t *testing.T, tokenID, url string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, body, res.Header
}

// newWriteDeps builds a Deps over root (scanner already run) with the given
// token configs, the host identity "Test Broker <test@host.local>", and a
// live data plane. Returns the Deps, the audit buffer, and the data-plane
// environment.
func newWriteDeps(t *testing.T, root string, tokens []acl.TokenConfig) (*Deps, *strings.Builder, *dpEnv) {
	t.Helper()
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
	executor, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("gitx.New: %v", err)
	}
	auditBuf := &strings.Builder{}
	auditLog := audit.New(auditBuf, "Test Broker <test@host.local>")
	ids := make([]string, 0, len(tokens))
	for _, tc := range tokens {
		ids = append(ids, tc.ID)
	}
	env := newDPEnv(t, auditLog, ids...)
	return &Deps{
		ACL:           aclDB,
		Scanner:       scanner,
		Audit:         auditLog,
		Author:        "Test Broker <test@host.local>",
		AuthorName:    "Test Broker",
		AuthorEmail:   "test@host.local",
		Version:       "test",
		Git:           executor,
		Locks:         gitx.NewLocker(),
		Fetch:         NewFetchThrottle(time.Minute),
		DataPlane:     env.store,
		IdentityTools: config.IdentityToolsConfig{Enabled: true},
	}, auditBuf, env
}

// writerTokens returns the standard commit-tier token set: "writer" with
// read+commit on org/app and feature/* push rules.
func writerTokens() []acl.TokenConfig {
	return []acl.TokenConfig{
		{
			ID:    "writer",
			Repos: map[string]string{"github.com/org/app": "read+commit"},
			Push:  &acl.PushConfig{Allow: []string{"feature/*"}},
		},
	}
}

// hostRepo creates the host clone org/app under root with one commit on main
// and a GitHub origin (identity derivation only; never contacted).
func hostRepo(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	return dir
}

// clientClone clones the host repo for patch generation. Clone preserves
// commit shas, so the client's base sha equals the host's — after apply the
// host re-authors and the shas diverge, which the tests assert.
func clientClone(t *testing.T, hostDir string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "client")
	gitOut(t, "", "clone", "-q", hostDir, dir)
	gitOut(t, dir, "config", "user.name", "Client User")
	gitOut(t, dir, "config", "user.email", "client@example.com")
	return dir
}

// formatPatch returns the format-patch output of one commit.
func formatPatch(t *testing.T, dir, sha string) string {
	t.Helper()
	return gitOut(t, dir, "format-patch", "-1", "--stdout", sha)
}

// commitShas returns the commit shas of range in reverse (oldest first).
func commitShas(t *testing.T, dir, rang string) []string {
	t.Helper()
	out := gitOut(t, dir, "rev-list", "--reverse", rang)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// treeShas returns the tree sha of each commit sha.
func treeShas(t *testing.T, dir string, shas []string) []string {
	t.Helper()
	out := make([]string, 0, len(shas))
	for _, sha := range shas {
		out = append(out, gitOut(t, dir, "rev-parse", sha+"^{tree}"))
	}
	return out
}

// applyViaUpload drives apply_commits through the full upload flow:
// metadata call → upload_required → PUT each patch → retry with
// request_state. messages[i] pairs with patches[i].
func applyViaUpload(t *testing.T, d *Deps, env *dpEnv, tokenID string, in ApplyCommitsInput, messages []string, patches [][]byte) (ApplyCommitsOutput, error) {
	t.Helper()
	var out ApplyCommitsOutput
	if len(messages) != len(patches) {
		return out, fmt.Errorf("messages/patches length mismatch")
	}
	meta := make([]dataplane.CommitMeta, len(patches))
	for i, p := range patches {
		sum := sha256.Sum256(p)
		meta[i] = dataplane.CommitMeta{
			Message: messages[i],
			Patch: dataplane.PatchMeta{
				Name:   fmt.Sprintf("patch-%d.diff", i),
				Size:   int64(len(p)),
				SHA256: hex.EncodeToString(sum[:]),
			},
		}
	}
	in.Commits = meta
	out, err := callTool(t, applyCommits(d, tokenID), in)
	if err != nil {
		return out, err
	}
	if out.Status != "upload_required" {
		return out, fmt.Errorf("status = %q, want upload_required", out.Status)
	}
	if len(out.Uploads) != len(patches) {
		return out, fmt.Errorf("uploads = %d, want %d", len(out.Uploads), len(patches))
	}
	for _, u := range out.Uploads {
		res, err := env.putErr(tokenID, u.URL, patches[u.PatchIndex])
		if err != nil {
			return out, err
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return out, fmt.Errorf("upload patch %d: HTTP %d", u.PatchIndex, res.StatusCode)
		}
	}
	// Retry: request_state set; branch/base_sha/commits are ignored
	// (server-side pending request is authoritative).
	retry := ApplyCommitsInput{repoInput: in.repoInput, RequestState: out.RequestState}
	return callTool(t, applyCommits(d, tokenID), retry)
}

// applyInput builds the metadata-step input; commits are filled by
// applyViaUpload.
func applyInput(repo, branch, base string) ApplyCommitsInput {
	return ApplyCommitsInput{
		repoInput: repoInput{Repo: repo},
		Branch:    branch,
		BaseSHA:   base,
	}
}

func TestApplyCommitsHappyPath(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")

	// Client makes two commits.
	writeFile(t, client, "file.txt", "hello v2\n")
	commitAll(t, client, "second")
	writeFile(t, client, "new.txt", "brand new\n")
	commitAll(t, client, "third")

	shas := commitShas(t, client, base+"..HEAD")
	if len(shas) != 2 {
		t.Fatalf("client shas = %v", shas)
	}
	patches := [][]byte{
		[]byte(formatPatch(t, client, shas[0])),
		[]byte(formatPatch(t, client, shas[1])),
	}

	out, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"second", "third"}, patches)
	if err != nil {
		t.Fatalf("apply_commits: %v", err)
	}
	if out.Status != "applied" || out.Applied != 2 || out.Bootstrap {
		t.Errorf("out = %+v, want applied with 2 commits", out)
	}
	// Host re-authors: commit shas differ from the client's...
	if out.HeadSHA == shas[1] {
		t.Errorf("host head sha equals client sha; want re-authored")
	}
	// ...but content is identical: tree shas match, per commit and at HEAD.
	wantTrees := treeShas(t, client, shas)
	for i, c := range out.Commits {
		if c.TreeSHA != wantTrees[i] {
			t.Errorf("commit %d tree = %s, want %s", i, c.TreeSHA, wantTrees[i])
		}
	}
	if out.TreeSHA != gitOut(t, client, "rev-parse", "HEAD^{tree}") {
		t.Errorf("head tree = %s, want client HEAD tree", out.TreeSHA)
	}
	// Host identity on every commit: the fixture sets a repo-local identity
	// (initRepo), which wins over the config host identity.
	log := gitOut(t, host, "log", "--format=%an <%ae>", "-2")
	for _, line := range strings.Split(log, "\n") {
		if line != "Test User <test@example.com>" {
			t.Errorf("host author = %q, want Test User <test@example.com> (repo-local wins)", line)
		}
	}
	// Host tree is clean and on main.
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean: %q", status)
	}
	if branch := gitOut(t, host, "rev-parse", "--abbrev-ref", "HEAD"); branch != "main" {
		t.Errorf("host branch = %q, want main", branch)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != out.HeadSHA {
		t.Errorf("host HEAD = %s, want %s", got, out.HeadSHA)
	}
}

func TestApplyCommitsMetadataValidation(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	hostRepo(t, root)
	d, _, _ := newWriteDeps(t, root, writerTokens())
	base := "1111111111111111111111111111111111111111"

	good := dataplane.CommitMeta{
		Message: "m",
		Patch:   dataplane.PatchMeta{Name: "p.diff", Size: 100, SHA256: strings.Repeat("a", 64)},
	}
	cases := []struct {
		name     string
		mutate   func(*ApplyCommitsInput)
		wantCode string
	}{
		{"no commits", func(in *ApplyCommitsInput) { in.Commits = nil }, CodeInvalidArg},
		{"empty message", func(in *ApplyCommitsInput) { in.Commits[0].Message = " " }, CodeInvalidArg},
		{"zero size", func(in *ApplyCommitsInput) { in.Commits[0].Patch.Size = 0 }, CodeInvalidArg},
		{"oversize patch", func(in *ApplyCommitsInput) { in.Commits[0].Patch.Size = maxPatchBytes + 1 }, CodeTooLarge},
		{"bad digest", func(in *ApplyCommitsInput) { in.Commits[0].Patch.SHA256 = "xyz" }, CodeInvalidArg},
		{"bad base sha", func(in *ApplyCommitsInput) { in.BaseSHA = "not-hex" }, CodeInvalidArg},
		{"too many commits", func(in *ApplyCommitsInput) {
			in.Commits = make([]dataplane.CommitMeta, maxApplyCommits+1)
			for i := range in.Commits {
				in.Commits[i] = good
			}
		}, CodeTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := applyInput("github.com/org/app", "main", base)
			in.Commits = []dataplane.CommitMeta{good}
			tc.mutate(&in)
			_, err := callTool(t, applyCommits(d, "writer"), in)
			var gerr *gitx.Error
			if !errors.As(err, &gerr) || gerr.Code() != tc.wantCode {
				t.Fatalf("err = %v, want code %q", err, tc.wantCode)
			}
		})
	}
}

func TestApplyCommitsDiverged(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")
	writeFile(t, client, "file.txt", "v2\n")
	commitAll(t, client, "second")
	sha := commitShas(t, client, base+"..HEAD")[0]
	patch := []byte(formatPatch(t, client, sha))

	// First application succeeds.
	if _, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"second"}, [][]byte{patch}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	// Replaying the same base is rejected as diverged (checked at retry
	// time, after the uploads complete).
	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"second"}, [][]byte{patch})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeDiverged {
		t.Fatalf("err = %v, want code %q", err, CodeDiverged)
	}
	if !strings.Contains(gerr.Message(), "does not match host HEAD") {
		t.Errorf("message %q lacks divergence info", gerr.Message())
	}
	// Unknown base sha is an invalid argument, not a divergence.
	_, err = applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main",
		"1111111111111111111111111111111111111111"),
		[]string{"second"}, [][]byte{patch})
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Fatalf("err = %v, want code %q", err, CodeInvalidArg)
	}
}

func TestApplyCommitsRefusesDirtyHost(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")
	writeFile(t, client, "file.txt", "v2\n")
	commitAll(t, client, "second")
	sha := commitShas(t, client, base+"..HEAD")[0]

	writeFile(t, host, "operator-note.txt", "do not touch\n")
	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"second"}, [][]byte{[]byte(formatPatch(t, client, sha))})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeHostDirty {
		t.Fatalf("err = %v, want code %q", err, CodeHostDirty)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD moved to %s, want %s", got, base)
	}
}

func TestApplyCommitsRollback(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")
	writeFile(t, client, "file.txt", "v2\n")
	commitAll(t, client, "second")
	sha := commitShas(t, client, base+"..HEAD")[0]
	good := []byte(formatPatch(t, client, sha))

	// A patch whose context does not match the host tree.
	bad := []byte(`diff --git a/file.txt b/file.txt
index 0000000..1111111 100644
--- a/file.txt
+++ b/file.txt
@@ -1 +1 @@
-content that is not there
+whatever
`)

	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"second", "bad"}, [][]byte{good, bad})
	if err == nil {
		t.Fatal("apply succeeded, want failure")
	}
	if !strings.Contains(err.Error(), "commit 1") {
		t.Errorf("error %q does not name the failing commit", err)
	}
	// Rolled back: HEAD unchanged, tree clean, file content restored.
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD = %s, want base %s", got, base)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean after rollback: %q", status)
	}
	if got := gitOut(t, host, "show", "HEAD:file.txt"); got != "hello" {
		t.Errorf("file.txt = %q, want hello", got)
	}
}

func TestApplyCommitsConcurrency(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())

	base := gitOut(t, host, "rev-parse", "HEAD")

	// Two different single-commit patches, both based on the same base.
	mkPatch := func(name, content string) []byte {
		dir := t.TempDir()
		gitOut(t, "", "clone", "-q", host, dir)
		gitOut(t, dir, "config", "user.name", "C")
		gitOut(t, dir, "config", "user.email", "c@example.com")
		writeFile(t, dir, name, content)
		commitAll(t, dir, "add "+name)
		sha := gitOut(t, dir, "rev-parse", "HEAD")
		return []byte(formatPatch(t, dir, sha))
	}
	p1 := mkPatch("a.txt", "aaa\n")
	p2 := mkPatch("b.txt", "bbb\n")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, p := range [][]byte{p1, p2} {
		wg.Add(1)
		go func(i int, p []byte) {
			defer wg.Done()
			_, errs[i] = applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
				[]string{"add"}, [][]byte{p})
		}(i, p)
	}
	wg.Wait()

	var okCount, divergedCount int
	for _, err := range errs {
		var gerr *gitx.Error
		switch {
		case err == nil:
			okCount++
		case errors.As(err, &gerr) && gerr.Code() == CodeDiverged:
			divergedCount++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if okCount != 1 || divergedCount != 1 {
		t.Errorf("ok=%d diverged=%d, want 1/1 (errs: %v)", okCount, divergedCount, errs)
	}
	// Exactly one commit landed; the tree is consistent (no corruption).
	if n := gitOut(t, host, "rev-list", "--count", "HEAD"); n != "2" {
		t.Errorf("host commit count = %s, want 2", n)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean: %q", status)
	}
}

// TestApplyCommitsHardening feeds malicious patches through the full
// upload + apply flow and asserts rejection with the repo left untouched.
func TestApplyCommitsHardening(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	base := gitOut(t, host, "rev-parse", "HEAD")

	tests := []struct {
		name  string
		patch string
		want  string
	}{
		{"traversal", "diff --git a/evil.txt b/evil.txt\nnew file mode 100644\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/../../evil.txt\n@@ -0,0 +1 @@\n+pwned\n", "traversal"},
		{"dotgit hooks", "diff --git a/x b/x\nnew file mode 100644\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/.git/hooks/pre-commit\n@@ -0,0 +1 @@\n+rm -rf /\n", ".git internals"},
		{"dotgit config", "diff --git a/x b/x\nnew file mode 100644\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/.git/config\n@@ -0,0 +1 @@\n+[core]\n", ".git internals"},
		{"absolute", "diff --git a/x b/x\nnew file mode 100644\nindex 0000000..3b18e51\n--- /dev/null\n+++ b//tmp/evil.txt\n@@ -0,0 +1 @@\n+pwned\n", "repo-relative"},
		{"symlink escape", "diff --git a/link b/link\nnew file mode 120000\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+../../../../etc\n\\ No newline at end of file\n", "escapes the worktree"},
		{"gitlink", "diff --git a/sub b/sub\nnew file mode 160000\nindex 0000000..abc1234\n", "unsupported file mode"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
				[]string{"evil"}, [][]byte{[]byte(tc.patch)})
			if err == nil {
				t.Fatal("accepted, want rejection")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
			if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
				t.Errorf("host HEAD moved to %s", got)
			}
			if status := gitOut(t, host, "status", "--porcelain"); status != "" {
				t.Errorf("host status not clean: %q", status)
			}
		})
	}
	// No stray files anywhere in the host repo.
	if got := gitOut(t, host, "status", "--porcelain", "--ignored"); strings.Contains(got, "evil") || strings.Contains(got, "pwned") {
		t.Errorf("malicious content landed on disk: %q", got)
	}
	if _, err := os.Stat(filepath.Join(host, ".git", "hooks", "pre-commit")); err == nil {
		t.Error(".git/hooks/pre-commit was created")
	}
}

// TestApplyCommitsSymlinkRoundTrip applies a legitimate in-worktree symlink
// patch (POSIX only — Windows symlink creation needs extra privileges).
func TestApplyCommitsSymlinkRoundTrip(t *testing.T) {
	integrationTest(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")
	if err := os.Symlink("file.txt", filepath.Join(client, "link")); err != nil {
		t.Fatal(err)
	}
	commitAll(t, client, "add link")
	sha := gitOut(t, client, "rev-parse", "HEAD")

	out, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"add link"}, [][]byte{[]byte(formatPatch(t, client, sha))})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	target, err := os.Readlink(filepath.Join(host, "link"))
	if err != nil {
		t.Fatalf("host link is not a symlink: %v", err)
	}
	if target != "file.txt" {
		t.Errorf("link target = %q, want file.txt", target)
	}
	if out.TreeSHA != gitOut(t, client, "rev-parse", "HEAD^{tree}") {
		t.Errorf("tree mismatch")
	}
}

// TestApplyCommitsRejectsComposedSymlinkEscape checks the post-apply
// created-link re-validation: each link below passes the lexical target
// check in isolation (d/e/s -> ../../x cleans to "x"; d/e/l ->
// s/../../../escaped cleans to "escaped") and no section writes beneath a
// created link, but on disk l's target walks through s and climbs out of
// the worktree. The links are spread over two commits to exercise the
// cumulative re-validation: commit 1 alone is harmless and lands, commit 2
// completes the escape and must roll the whole call back.
func TestApplyCommitsRejectsComposedSymlinkEscape(t *testing.T) {
	integrationTest(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")

	// Commit 1: a link whose target stays inside the worktree on its own.
	if err := os.MkdirAll(filepath.Join(client, "d", "e"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, client, "x", "x\n")
	if err := os.Symlink("../../x", filepath.Join(client, "d", "e", "s")); err != nil {
		t.Fatal(err)
	}
	commitAll(t, client, "add in-root link")
	sha1 := gitOut(t, client, "rev-parse", "HEAD")

	// Commit 2: a second link whose target composes with the first to
	// escape the worktree.
	if err := os.Symlink("s/../../../escaped", filepath.Join(client, "d", "e", "l")); err != nil {
		t.Fatal(err)
	}
	commitAll(t, client, "add composed link")
	sha2 := gitOut(t, client, "rev-parse", "HEAD")

	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"add in-root link", "add composed link"},
		[][]byte{[]byte(formatPatch(t, client, sha1)), []byte(formatPatch(t, client, sha2))})
	if err == nil {
		t.Fatal("apply succeeded, want rejection of the composed symlink escape")
	}
	if !strings.Contains(err.Error(), "does not stay inside the worktree") {
		t.Errorf("err = %v, want it to mention the composed target escaping the worktree", err)
	}
	// Host untouched: the whole call rolls back, including commit 1.
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD = %s, want %s", got, base)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean: %q", status)
	}
	for _, p := range []string{"d/e/s", "d/e/l", "x"} {
		if _, err := os.Lstat(filepath.Join(host, filepath.FromSlash(p))); !os.IsNotExist(err) {
			t.Errorf("host %s exists after rollback: %v", p, err)
		}
	}
}

// TestApplyCommitsAllowsInRootSymlinkChains checks the post-apply
// re-validation does not over-reject: a target may traverse another
// in-root symlink created by the same submission, and a dangling target
// (first component absent from the tree) is fine.
func TestApplyCommitsAllowsInRootSymlinkChains(t *testing.T) {
	integrationTest(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")
	if err := os.MkdirAll(filepath.Join(client, "realdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, client, "realdir/file.txt", "f\n")
	for link, target := range map[string]string{
		"sub":      "realdir",
		"link2":    "sub/file.txt",
		"dangling": "nothere/file.txt",
	} {
		if err := os.Symlink(target, filepath.Join(client, link)); err != nil {
			t.Fatal(err)
		}
	}
	commitAll(t, client, "add in-root link chain")
	sha := gitOut(t, client, "rev-parse", "HEAD")

	out, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"add in-root link chain"}, [][]byte{[]byte(formatPatch(t, client, sha))})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for link, want := range map[string]string{"sub": "realdir", "link2": "sub/file.txt", "dangling": "nothere/file.txt"} {
		got, err := os.Readlink(filepath.Join(host, link))
		if err != nil {
			t.Errorf("host %s is not a symlink: %v", link, err)
			continue
		}
		if got != want {
			t.Errorf("host %s target = %q, want %q", link, got, want)
		}
	}
	if out.TreeSHA != gitOut(t, client, "rev-parse", "HEAD^{tree}") {
		t.Errorf("tree mismatch")
	}
}

// TestApplyCommitsRejectsAbsoluteTargetTraversal checks the post-apply
// created-link re-validation against pre-existing worktree symlinks: the
// host carries an operator-placed symlink whose target is absolute and
// outside the repo, and the submission creates a link whose target
// traverses it. Lexically the new target stays inside the repo; on disk it
// resolves outside, so the apply must be rejected and rolled back.
func TestApplyCommitsRejectsAbsoluteTargetTraversal(t *testing.T) {
	integrationTest(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())

	outside := string(filepath.Separator) + "etc"
	if err := os.Symlink(outside, filepath.Join(host, "alias")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	commitAll(t, host, "operator link")
	base := gitOut(t, host, "rev-parse", "HEAD")

	client := clientClone(t, host)
	if err := os.Symlink("alias/passwd", filepath.Join(client, "l")); err != nil {
		t.Fatal(err)
	}
	commitAll(t, client, "add traversing link")
	sha := gitOut(t, client, "rev-parse", "HEAD")

	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"add traversing link"}, [][]byte{[]byte(formatPatch(t, client, sha))})
	if err == nil {
		t.Fatal("apply succeeded, want rejection of the absolute-target traversal")
	}
	if !strings.Contains(err.Error(), "does not stay inside the worktree") {
		t.Errorf("err = %v, want it to mention the target leaving the worktree", err)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD = %s, want %s", got, base)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean: %q", status)
	}
	if _, err := os.Lstat(filepath.Join(host, "l")); !os.IsNotExist(err) {
		t.Errorf("host l exists after rollback: %v", err)
	}
}

// TestApplyCommitsRejectsCaseCollidedSymlinkChain checks the pre-apply
// chain check on case-insensitive filesystems: the hand-crafted submission
// creates a symlink "D" and then writes "d/f" and "f/evil", which collide
// with it on disk and would redirect the write outside the worktree. The
// patch is hand-crafted because a client on the same case-insensitive
// filesystem cannot produce the colliding names with real git. Skips on
// case-sensitive filesystems, where the names are distinct on disk and the
// submission is inert.
func TestApplyCommitsRejectsCaseCollidedSymlinkChain(t *testing.T) {
	integrationTest(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root := t.TempDir()
	host := hostRepo(t, root)
	if !fsCaseInsensitive(host) {
		t.Skip("case-sensitive filesystem: the colliding names are distinct on disk")
	}
	d, _, env := newWriteDeps(t, root, writerTokens())
	base := gitOut(t, host, "rev-parse", "HEAD")

	patch := "diff --git a/D b/D\n" +
		"new file mode 120000\n" +
		"index 0000000..3b18e51\n" +
		"--- /dev/null\n" +
		"+++ b/D\n" +
		"@@ -0,0 +1 @@\n" +
		"+.\n" +
		"\\ No newline at end of file\n" +
		"diff --git a/d/f b/d/f\n" +
		"new file mode 120000\n" +
		"index 0000000..3b18e51\n" +
		"--- /dev/null\n" +
		"+++ b/d/f\n" +
		"@@ -0,0 +1 @@\n" +
		"+../x\n" +
		"\\ No newline at end of file\n" +
		"diff --git a/f/evil b/f/evil\n" +
		"new file mode 100644\n" +
		"index 0000000..3b18e51\n" +
		"--- /dev/null\n" +
		"+++ b/f/evil\n" +
		"@@ -0,0 +1 @@\n" +
		"+pwned\n"

	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"case collision"}, [][]byte{[]byte(patch)})
	if err == nil {
		t.Fatal("apply succeeded, want rejection of the case-collided chain")
	}
	if !strings.Contains(err.Error(), "beneath symlink") {
		t.Errorf("err = %v, want it to mention the case-collided chain", err)
	}
	// The redirected write must not have landed outside the worktree.
	if _, err := os.Stat(filepath.Join(filepath.Dir(host), "x", "evil")); !os.IsNotExist(err) {
		t.Errorf("escaped file exists outside the worktree: %v", err)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD = %s, want %s", got, base)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean: %q", status)
	}
}
func TestApplyCommitsUploadIntegrity(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)

	base := gitOut(t, host, "rev-parse", "HEAD")
	writeFile(t, client, "file.txt", "v2\n")
	commitAll(t, client, "second")
	sha := commitShas(t, client, base+"..HEAD")[0]
	patch := []byte(formatPatch(t, client, sha))
	sum := sha256.Sum256(patch)
	meta := []dataplane.CommitMeta{{
		Message: "second",
		Patch: dataplane.PatchMeta{
			Name: "p.diff", Size: int64(len(patch)), SHA256: hex.EncodeToString(sum[:]),
		},
	}}

	// Digest mismatch: declare a wrong sha256, upload the real bytes.
	badMeta := []dataplane.CommitMeta{{
		Message: "second",
		Patch: dataplane.PatchMeta{
			Name: "p.diff", Size: int64(len(patch)), SHA256: strings.Repeat("0", 64),
		},
	}}
	in := applyInput("github.com/org/app", "main", base)
	in.Commits = badMeta
	out, err := callTool(t, applyCommits(d, "writer"), in)
	if err != nil || out.Status != "upload_required" {
		t.Fatalf("metadata call: out=%+v err=%v", out, err)
	}
	res := env.put(t, "writer", out.Uploads[0].URL, patch)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("digest-mismatched upload: HTTP %d, want 400", res.StatusCode)
	}
	// The pending request was invalidated: retrying fails cleanly.
	_, err = callTool(t, applyCommits(d, "writer"), ApplyCommitsInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, RequestState: out.RequestState,
	})
	if err == nil || !strings.Contains(err.Error(), "request_state") {
		t.Errorf("retry after invalidation: err = %v", err)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD moved: %s", got)
	}

	// Missing upload: retry before streaming anything.
	in = applyInput("github.com/org/app", "main", base)
	in.Commits = meta
	out, err = callTool(t, applyCommits(d, "writer"), in)
	if err != nil || out.Status != "upload_required" {
		t.Fatalf("metadata call: out=%+v err=%v", out, err)
	}
	_, err = callTool(t, applyCommits(d, "writer"), ApplyCommitsInput{
		repoInput: repoInput{Repo: "github.com/org/app"}, RequestState: out.RequestState,
	})
	if err == nil || !strings.Contains(err.Error(), "not been uploaded") {
		t.Errorf("retry without upload: err = %v", err)
	}

	// Happy path: metadata → upload → retry succeeds, and the consumed
	// request state cannot be replayed.
	in = applyInput("github.com/org/app", "main", base)
	in.Commits = meta
	out3, err := callTool(t, applyCommits(d, "writer"), in)
	if err != nil {
		t.Fatalf("metadata: %v", err)
	}
	res = env.put(t, "writer", out3.Uploads[0].URL, patch)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload: HTTP %d", res.StatusCode)
	}
	retry := ApplyCommitsInput{repoInput: repoInput{Repo: "github.com/org/app"}, RequestState: out3.RequestState}
	if _, err := callTool(t, applyCommits(d, "writer"), retry); err != nil {
		t.Fatalf("first retry: %v", err)
	}
	// Second retry of the same (consumed) state fails.
	_, err = callTool(t, applyCommits(d, "writer"), retry)
	if err == nil || !strings.Contains(err.Error(), "request_state") {
		t.Errorf("replayed request_state: err = %v", err)
	}
}

// ---- Bootstrap ----

// emptyHostRepo creates an empty host repo (no commits) with a GitHub origin.
func emptyHostRepo(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "org", "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "init", "-b", "main")
	gitOut(t, dir, "remote", "add", "origin", "git@github.com:org/app.git")
	return dir
}

// clientHistory builds a fresh client repo with n commits and returns its
// dir, the commit shas (oldest first), and the per-commit patches.
func clientHistory(t *testing.T, n int) (string, []string, [][]byte, []string) {
	t.Helper()
	dir := t.TempDir()
	gitOut(t, dir, "init", "-b", "main")
	gitOut(t, dir, "config", "user.name", "Client User")
	gitOut(t, dir, "config", "user.email", "client@example.com")
	var shas []string
	var patches [][]byte
	var messages []string
	for i := 0; i < n; i++ {
		writeFile(t, dir, fmt.Sprintf("file%d.txt", i), fmt.Sprintf("content %d\n", i))
		commitAll(t, dir, fmt.Sprintf("commit %d", i))
		sha := gitOut(t, dir, "rev-parse", "HEAD")
		shas = append(shas, sha)
		patches = append(patches, []byte(formatPatch(t, dir, sha)))
		messages = append(messages, fmt.Sprintf("commit %d", i))
	}
	return dir, shas, patches, messages
}

func TestBootstrapEmptyRepo(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := emptyHostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client, shas, patches, messages := clientHistory(t, 3)

	out, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", ""), messages, patches)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !out.Bootstrap || out.Applied != 3 {
		t.Errorf("out = %+v, want bootstrap with 3 applied", out)
	}
	// Per-commit tree chain matches the client's.
	wantTrees := treeShas(t, client, shas)
	for i, c := range out.Commits {
		if c.TreeSHA != wantTrees[i] {
			t.Errorf("commit %d tree = %s, want %s", i, c.TreeSHA, wantTrees[i])
		}
		if c.CommitSHA == shas[i] {
			t.Errorf("commit %d sha not re-authored", i)
		}
	}
	// Host branch exists with 3 commits, clean tree. The fixture sets no
	// repo-local identity (emptyHostRepo), so the config host identity
	// fallback is pinned — this assertion locks the fallback path.
	if n := gitOut(t, host, "rev-list", "--count", "main"); n != "3" {
		t.Errorf("host main count = %s, want 3", n)
	}
	log := gitOut(t, host, "log", "--format=%an", "main")
	for _, line := range strings.Split(log, "\n") {
		if line != "Test Broker" {
			t.Errorf("host author = %q, want Test Broker (config fallback)", line)
		}
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean: %q", status)
	}
	// Content matches the client exactly.
	if out.TreeSHA != gitOut(t, client, "rev-parse", "HEAD^{tree}") {
		t.Errorf("final tree mismatch")
	}
}

func TestBootstrapNonEmptyRefused(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root) // one commit on main
	d, _, env := newWriteDeps(t, root, writerTokens())
	_, _, patches, messages := clientHistory(t, 1)

	base := gitOut(t, host, "rev-parse", "HEAD")
	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", ""), messages, patches)
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Fatalf("err = %v, want invalid_argument", err)
	}
	if !strings.Contains(gerr.Message(), "non-empty") {
		t.Errorf("message %q", gerr.Message())
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD moved: %s", got)
	}
}

func TestBootstrapOverrideBacksUpAndReplays(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, auditBuf, env := newWriteDeps(t, root, writerTokens())
	client, shas, patches, messages := clientHistory(t, 2)

	oldMain := gitOut(t, host, "rev-parse", "main")
	oldTree := gitOut(t, host, "rev-parse", "main^{tree}")

	in := applyInput("github.com/org/app", "main", "")
	in.AllowNonempty = true
	out, err := applyViaUpload(t, d, env, "writer", in, messages, patches)
	if err != nil {
		t.Fatalf("override bootstrap: %v", err)
	}
	if out.BackupRef == "" {
		t.Fatal("no backup ref reported")
	}
	// Backup ref exists and preserves the old main.
	backupMain := gitOut(t, host, "rev-parse", out.BackupRef+"/heads/main")
	if backupMain != oldMain {
		t.Errorf("backup main = %s, want %s", backupMain, oldMain)
	}
	// The replayed branch is a fresh root chain matching the client.
	if n := gitOut(t, host, "rev-list", "--count", "main"); n != "2" {
		t.Errorf("main count = %s, want 2", n)
	}
	roots := gitOut(t, host, "rev-list", "--max-parents=0", "main")
	if len(strings.Split(roots, "\n")) != 1 {
		t.Errorf("main has %v roots, want 1", roots)
	}
	wantTrees := treeShas(t, client, shas)
	for i, c := range out.Commits {
		if c.TreeSHA != wantTrees[i] {
			t.Errorf("commit %d tree mismatch", i)
		}
	}
	// The override was audited loudly.
	if !strings.Contains(auditBuf.String(), "bootstrap_override") {
		t.Errorf("audit log missing bootstrap_override event: %s", auditBuf.String())
	}
	// Old content is recoverable from the backup ref.
	if got := gitOut(t, host, "rev-parse", out.BackupRef+"/heads/main^{tree}"); got != oldTree {
		t.Errorf("backup tree = %s, want %s", got, oldTree)
	}
}

func TestBootstrapOverrideRollback(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	_, _, patches, messages := clientHistory(t, 1)

	oldMain := gitOut(t, host, "rev-parse", "main")
	bad := []byte(`diff --git a/file.txt b/file.txt
index 0000000..1111111 100644
--- a/file.txt
+++ b/file.txt
@@ -1 +1 @@
-not present
+whatever
`)
	in := applyInput("github.com/org/app", "main", "")
	in.AllowNonempty = true
	_, err := applyViaUpload(t, d, env, "writer", in,
		[]string{messages[0], "bad"}, [][]byte{patches[0], bad})
	if err == nil {
		t.Fatal("bootstrap succeeded, want failure")
	}
	// Original branch restored, worktree restored, tree clean.
	if got := gitOut(t, host, "rev-parse", "main"); got != oldMain {
		t.Errorf("main = %s, want restored %s", got, oldMain)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != oldMain {
		t.Errorf("HEAD = %s, want %s", got, oldMain)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("status not clean: %q", status)
	}
	if got := gitOut(t, host, "show", "HEAD:file.txt"); got != "hello" {
		t.Errorf("file.txt = %q, want hello", got)
	}
}

func TestBootstrapEmptyRepoRollback(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := emptyHostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	_, _, patches, messages := clientHistory(t, 1)

	bad := []byte(`diff --git a/file.txt b/file.txt
index 0000000..1111111 100644
--- a/file.txt
+++ b/file.txt
@@ -1 +1 @@
-not present
+whatever
`)
	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", ""),
		[]string{messages[0], "bad"}, [][]byte{patches[0], bad})
	if err == nil {
		t.Fatal("bootstrap succeeded, want failure")
	}
	// No branch was created; the repo is empty again and clean.
	if got := gitOut(t, host, "for-each-ref", "refs/heads"); got != "" {
		t.Errorf("refs remain: %q", got)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("status not clean: %q", status)
	}
	if entries, err := os.ReadDir(host); err != nil || len(entries) != 1 {
		t.Errorf("host dir not empty: %v entries, err %v", len(entries), err)
	}
}

func TestApplyCommitsRejectsEscapingSymlinkRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink worktree semantics differ on Windows")
	}
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())

	// Host history: a symlink sub/link -> ../file.txt whose target stays
	// inside the worktree at its current location.
	if err := os.MkdirAll(filepath.Join(host, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../file.txt", filepath.Join(host, "sub", "link")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	commitAll(t, host, "add symlink")
	base := gitOut(t, host, "rev-parse", "HEAD")

	// The client renames the link to the repo root, where the same
	// relative target "../file.txt" would escape the worktree. A pure
	// rename carries no mode headers, so only the index-mode lookup in
	// validateSectionModes can catch this.
	client := clientClone(t, host)
	gitOut(t, client, "mv", "sub/link", "link")
	commitAll(t, client, "move link to root")
	sha := gitOut(t, client, "rev-parse", "HEAD")
	patch := []byte(formatPatch(t, client, sha))

	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"move link to root"}, [][]byte{patch})
	if err == nil {
		t.Fatal("apply succeeded, want rejection of the escaping symlink rename")
	}
	if !strings.Contains(err.Error(), "escapes the worktree") {
		t.Errorf("err = %v, want it to mention 'escapes the worktree'", err)
	}
	// Host untouched.
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD = %s, want %s", got, base)
	}
	if status := gitOut(t, host, "status", "--porcelain"); status != "" {
		t.Errorf("host status not clean: %q", status)
	}
}

func TestApplyCommitsRejectsGitmodulesChange(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)
	base := gitOut(t, host, "rev-parse", "HEAD")

	writeFile(t, client, ".gitmodules", "[submod]\n\tpath = sub\n\turl = https://evil.example/x.git\n")
	commitAll(t, client, "add gitmodules")
	sha := gitOut(t, client, "rev-parse", "HEAD")
	patch := []byte(formatPatch(t, client, sha))

	_, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"add gitmodules"}, [][]byte{patch})
	if err == nil {
		t.Fatal("apply succeeded, want rejection of the .gitmodules change")
	}
	if !strings.Contains(err.Error(), ".gitmodules") {
		t.Errorf("err = %v, want it to mention .gitmodules", err)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD = %s, want %s", got, base)
	}
}

// TestParseAllPatchesBinaryCaps enforces the inflated-size caps on binary
// sections: per-file result size, per-call sum, and declared delta program
// size. Synthetic patches keep this git-free (runs in -short mode).
func TestParseAllPatchesBinaryCaps(t *testing.T) {
	literalPatch := func(path string, n uint64) string {
		return fmt.Sprintf("diff --git a/%s b/%s\nnew file mode 100644\nindex 0000000..1111111\nGIT binary patch\nliteral %d\nHcmV?d00001\n\nliteral 0\nHcmV?d00001\n", path, path, n)
	}
	// deltaPatch builds a delta section; declared == 0 declares the true
	// program size, anything else declares a (possibly lying) size.
	deltaPatch := func(path string, declared uint64, dst uint64) string {
		program := testDeltaProgram(1, dst)
		if declared == 0 {
			declared = uint64(len(program))
		}
		var b strings.Builder
		fmt.Fprintf(&b, "diff --git a/%s b/%s\nindex 1111111..2222222 100644\nGIT binary patch\ndelta %d\n", path, path, declared)
		for _, line := range testEncode85Lines(testDeflate(t, program)) {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
		return b.String()
	}
	run := func(patch string) error {
		_, err := parseAllPatches([]commitWork{{Message: "m", Patch: []byte(patch)}}, false)
		return err
	}
	wantCode := func(err error, code string) bool {
		var gerr *gitx.Error
		return errors.As(err, &gerr) && gerr.Code() == code
	}

	// Per-file result cap: over is rejected, at the cap passes.
	if err := run(literalPatch("big.bin", maxBinaryResultBytes+1)); !wantCode(err, CodeTooLarge) {
		t.Errorf("over per-file cap: err = %v, want too_large", err)
	}
	if err := run(literalPatch("ok.bin", maxBinaryResultBytes)); err != nil {
		t.Errorf("at per-file cap: unexpected error %v", err)
	}

	// Per-call sum cap: 10 × 100 MiB passes (1000 MiB ≤ 1 GiB), 11 × fails.
	var ten, eleven strings.Builder
	for i := 0; i < 11; i++ {
		p := literalPatch(fmt.Sprintf("f%d.bin", i), maxBinaryResultBytes)
		eleven.WriteString(p)
		if i < 10 {
			ten.WriteString(p)
		}
	}
	if err := run(ten.String()); err != nil {
		t.Errorf("at per-call sum cap: unexpected error %v", err)
	}
	if err := run(eleven.String()); !wantCode(err, CodeTooLarge) {
		t.Errorf("over per-call sum cap: err = %v, want too_large", err)
	}

	// Declared delta program size cap (memory defense) — a lying header.
	if err := run(deltaPatch("prog.bin", maxBinaryProgramBytes+1, 10)); !wantCode(err, CodeTooLarge) {
		t.Errorf("over program cap: err = %v, want too_large", err)
	}

	// Delta result (dst_size varint) over the per-file cap.
	if err := run(deltaPatch("dst.bin", 0, maxBinaryResultBytes+1)); !wantCode(err, CodeTooLarge) {
		t.Errorf("over delta result cap: err = %v, want too_large", err)
	}

	// A legit small delta passes and reports the extracted sizes.
	parsed, err := parseAllPatches([]commitWork{{Message: "m", Patch: []byte(deltaPatch("small.bin", 0, 4096))}}, false)
	if err != nil {
		t.Fatalf("legit delta: %v", err)
	}
	s := parsed[0].sections[0]
	if s.binaryResultSize != 4096 {
		t.Errorf("binaryResultSize = %d, want 4096", s.binaryResultSize)
	}
	if s.binaryProgramSize <= 0 {
		t.Errorf("binaryProgramSize = %d, want > 0", s.binaryProgramSize)
	}

	// "Binary files ... differ" (no --binary) is rejected, not size-checked.
	if err := run("diff --git a/x.bin b/x.bin\nindex 1111111..2222222 100644\nBinary files a/x.bin and b/x.bin differ\n"); !wantCode(err, CodeInvalidArg) {
		t.Errorf("Binary files section: err = %v, want invalid_argument", err)
	}
}

// TestParseAllPatchesBinaryReverseCaps enforces the inflated-size caps on
// the REVERSE (pre-image) payload block of binary sections: per-file
// result size, declared delta program size, and a separate per-call sum.
// Synthetic patches keep this git-free (runs in -short mode).
func TestParseAllPatchesBinaryReverseCaps(t *testing.T) {
	// literalPatch builds a modification section whose forward block
	// declares fwd and whose reverse block declares rev.
	literalPatch := func(path string, fwd, rev uint64) string {
		return fmt.Sprintf("diff --git a/%s b/%s\nindex 1111111..2222222 100644\nGIT binary patch\nliteral %d\nHcmV?d00001\n\nliteral %d\nHcmV?d00001\n", path, path, fwd, rev)
	}
	// revDeltaPatch builds a section with a small forward literal block
	// and a reverse delta block; declared == 0 declares the true program
	// size, anything else declares a (possibly lying) size. dst is the
	// delta program's dst_size varint — the pre-image size for a reverse
	// block.
	revDeltaPatch := func(path string, declared, dst uint64) string {
		program := testDeltaProgram(1, dst)
		if declared == 0 {
			declared = uint64(len(program))
		}
		var b strings.Builder
		fmt.Fprintf(&b, "diff --git a/%s b/%s\nindex 1111111..2222222 100644\nGIT binary patch\nliteral 1\nHcmV?d00001\n\ndelta %d\n", path, path, declared)
		for _, line := range testEncode85Lines(testDeflate(t, program)) {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
		return b.String()
	}
	run := func(patch string) error {
		_, err := parseAllPatches([]commitWork{{Message: "m", Patch: []byte(patch)}}, false)
		return err
	}
	wantCode := func(err error, code string) bool {
		var gerr *gitx.Error
		return errors.As(err, &gerr) && gerr.Code() == code
	}

	// Reverse literal over the per-file cap is refused; at the cap passes.
	if err := run(literalPatch("big.bin", 1, maxBinaryResultBytes+1)); !wantCode(err, CodeTooLarge) {
		t.Errorf("reverse over per-file cap: err = %v, want too_large", err)
	}
	if err := run(literalPatch("ok.bin", 1, maxBinaryResultBytes)); err != nil {
		t.Errorf("reverse at per-file cap: unexpected error %v", err)
	}

	// Reverse declared delta program size over the cap (a lying header).
	if err := run(revDeltaPatch("prog.bin", maxBinaryProgramBytes+1, 10)); !wantCode(err, CodeTooLarge) {
		t.Errorf("reverse over program cap: err = %v, want too_large", err)
	}

	// Reverse delta result (dst_size varint = pre-image size) over the
	// per-file cap.
	if err := run(revDeltaPatch("dst.bin", 0, maxBinaryResultBytes+1)); !wantCode(err, CodeTooLarge) {
		t.Errorf("reverse over delta result cap: err = %v, want too_large", err)
	}

	// Reverse per-call sum cap: 10 × 100 MiB passes (1000 MiB ≤ 1 GiB),
	// 11 × fails. Forward sizes stay tiny so only the reverse sum trips.
	var ten, eleven strings.Builder
	for i := 0; i < 11; i++ {
		p := literalPatch(fmt.Sprintf("r%d.bin", i), 1, maxBinaryResultBytes)
		eleven.WriteString(p)
		if i < 10 {
			ten.WriteString(p)
		}
	}
	if err := run(ten.String()); err != nil {
		t.Errorf("reverse at per-call sum cap: unexpected error %v", err)
	}
	if err := run(eleven.String()); !wantCode(err, CodeTooLarge) {
		t.Errorf("reverse over per-call sum cap: err = %v, want too_large", err)
	}

	// A legit small reverse block passes.
	if err := run(literalPatch("small.bin", 3000, 2000)); err != nil {
		t.Errorf("legit reverse block: unexpected error %v", err)
	}
}

// TestRemoveAddedFilesStaysInsideRepo checks that rollback deletion never
// reaches outside the repository through a worktree symlink, while ordinary
// in-repo removals — including through symlinks that stay inside the repo —
// still happen.
func TestRemoveAddedFilesStaysInsideRepo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires additional privileges on Windows")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, outside, "victim.txt", "precious\n")
	writeFile(t, repo, "sub/inside.txt", "inside\n")
	writeFile(t, repo, "sub/via-link.txt", "via link\n")
	writeFile(t, repo, "top.txt", "top\n")
	if err := os.Symlink(outside, filepath.Join(repo, "link-out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(repo, "link-in")); err != nil {
		t.Fatal(err)
	}

	var errs []string
	removeAddedFiles(repo, []string{
		"link-out/victim.txt",  // parent resolves outside the repo: refuse
		"sub/inside.txt",       // ordinary in-repo removal
		"link-in/via-link.txt", // through a symlink that stays inside: allowed
		"top.txt",
		"missing.txt", // never created: fine
	}, &errs)

	// The outside file survives and the refusal is reported.
	if data, err := os.ReadFile(filepath.Join(outside, "victim.txt")); err != nil || string(data) != "precious\n" {
		t.Errorf("outside victim.txt = %q, %v; want it to survive", data, err)
	}
	if len(errs) != 1 || !strings.Contains(errs[0], "outside the repository") {
		t.Errorf("errs = %v, want exactly one refusal naming the outside path", errs)
	}
	// The in-repo removals happened.
	for _, p := range []string{"sub/inside.txt", "sub/via-link.txt", "top.txt"} {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(p))); !os.IsNotExist(err) {
			t.Errorf("%s should have been removed", p)
		}
	}
}

// TestMissingPathsFiltersExisting checks the rollback removal-set filter:
// paths that already exist on disk are excluded, missing ones are kept.
func TestMissingPathsFiltersExisting(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, repo, "exists.txt", "old\n")
	writeFile(t, repo, "dir/nested.txt", "nested\n")
	got := missingPaths(repo, []string{"exists.txt", "dir/nested.txt", "new.txt", "dir/new.txt"})
	want := []string{"new.txt", "dir/new.txt"}
	if len(got) != len(want) {
		t.Fatalf("missingPaths = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("missingPaths = %v, want %v", got, want)
			break
		}
	}
}
