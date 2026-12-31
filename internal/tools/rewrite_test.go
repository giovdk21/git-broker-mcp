package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Recovery-tool tests: rewrite_unpushed_identity. Fully offline, real git.
//
// Invariant under test throughout: only UNPUBLISHED commits (not on any
// remote-tracking ref) are rewritten, on the current branch only, and the
// tool never pushes — published history is never touched.

func mustSetIdentity(t *testing.T, d *Deps, repo, name, email string) {
	t.Helper()
	_, err := callTool(t, setRepoIdentityTool(d, "writer"), SetRepoIdentityInput{
		repoInput: repoInput{Repo: repo},
		Name:      name,
		Email:     email,
		Confirm:   true,
	})
	if err != nil {
		t.Fatalf("set_repo_identity: %v", err)
	}
}

// TestRewriteUnpushedIdentityPlanAndConfirm locks the plan/confirm flow and
// the rewrite semantics: unpushed-only scope, shas change, authors change,
// trees/dates/messages preserved, backup ref keeps the old tip, audit event.
func TestRewriteUnpushedIdentityPlanAndConfirm(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t) // initial commit pushed; origin/main tracking ref exists
	d, auditBuf, _ := newWriteDeps(t, f.root, writerTokensLocal())

	// Two local commits on the host, authored with the fixture's local
	// identity (Test User) — these are the unpushed commits.
	writeFile(t, f.host, "a.txt", "a\n")
	commitAll(t, f.host, "local one")
	writeFile(t, f.host, "b.txt", "b\n")
	commitAll(t, f.host, "local two")
	oldTip := gitOut(t, f.host, "rev-parse", "HEAD")
	oldTree := gitOut(t, f.host, "rev-parse", "HEAD^{tree}")
	oldShas := commitShas(t, f.host, "origin/main..HEAD")
	if len(oldShas) != 2 {
		t.Fatalf("unpushed shas = %v, want 2", oldShas)
	}
	oldDate := gitOut(t, f.host, "show", "-s", "--format=%at", oldShas[0])

	// Target identity via set_repo_identity (the single source of truth).
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")

	h := rewriteUnpushedIdentityTool(d, "writer")
	in := RewriteUnpushedIdentityInput{repoInput: repoInput{Repo: "no-remote/org/app"}}

	// Plan mode: lists exactly the unpushed commits, mutates nothing.
	plan, err := callTool(t, h, RewriteUnpushedIdentityInput{repoInput: in.repoInput, Confirm: false})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.Rewritten != 0 {
		t.Errorf("plan Rewritten = %d, want 0", plan.Rewritten)
	}
	if plan.AffectedCommits != 2 {
		t.Errorf("plan AffectedCommits = %d, want 2", plan.AffectedCommits)
	}
	if len(plan.Commits) != 2 {
		t.Fatalf("plan commits = %d, want 2", len(plan.Commits))
	}
	if plan.TargetEmail != "alice@example.com" || plan.Branch != "main" {
		t.Errorf("plan target/branch = %q/%q", plan.TargetEmail, plan.Branch)
	}
	for _, c := range plan.Commits {
		if !strings.Contains(c.Author, "Test User") {
			t.Errorf("plan author = %q, want Test User", c.Author)
		}
		if c.NewSHA != "" {
			t.Errorf("plan NewSHA = %q, want empty", c.NewSHA)
		}
	}
	if got := gitOut(t, f.host, "rev-parse", "HEAD"); got != oldTip {
		t.Errorf("plan mutated HEAD: %q, want %q", got, oldTip)
	}

	// Confirm mode: the rewrite happens.
	out, err := callTool(t, h, RewriteUnpushedIdentityInput{repoInput: in.repoInput, Confirm: true})
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if out.Rewritten != 2 {
		t.Errorf("Rewritten = %d, want 2", out.Rewritten)
	}
	if out.AffectedCommits != 2 {
		t.Errorf("AffectedCommits = %d, want 2", out.AffectedCommits)
	}
	if out.NewTip == "" || out.NewTip == oldTip {
		t.Errorf("NewTip = %q, want a changed tip", out.NewTip)
	}
	if out.BackupRef == "" {
		t.Fatalf("BackupRef empty")
	}
	if got := gitOut(t, f.host, "rev-parse", "HEAD"); got != out.NewTip {
		t.Errorf("HEAD = %q, want new tip %q", got, out.NewTip)
	}
	if got := gitOut(t, f.host, "rev-parse", out.BackupRef); got != oldTip {
		t.Errorf("backup ref = %q, want old tip %q", got, oldTip)
	}
	// Authors rewritten on the unpushed commits...
	log := gitOut(t, f.host, "log", "--format=%an <%ae>", "-2")
	for _, line := range strings.Split(log, "\n") {
		if line != "Alice <alice@example.com>" {
			t.Errorf("author = %q, want Alice <alice@example.com>", line)
		}
	}
	// ...while tree, dates and messages are preserved.
	if got := gitOut(t, f.host, "rev-parse", "HEAD^{tree}"); got != oldTree {
		t.Errorf("tree = %q, want unchanged %q", got, oldTree)
	}
	if got := gitOut(t, f.host, "show", "-s", "--format=%at", out.Commits[0].NewSHA); got != oldDate {
		t.Errorf("date = %q, want preserved %q", got, oldDate)
	}
	if got := gitOut(t, f.host, "show", "-s", "--format=%s", out.Commits[0].NewSHA); got != "local one" {
		t.Errorf("subject = %q, want 'local one'", got)
	}
	for _, c := range out.Commits {
		if c.NewSHA == "" || c.NewSHA == c.OldSHA {
			t.Errorf("mapping = %+v, want old!=new shas", c)
		}
	}
	// The pushed initial commit is untouched (still authored Test User).
	if got := gitOut(t, f.host, "show", "-s", "--format=%an", "origin/main"); got != "Test User" {
		t.Errorf("published commit author = %q, want untouched Test User", got)
	}
	// Audit detail event records the rewrite.
	alog := auditBuf.String()
	if !strings.Contains(alog, "rewrite_unpushed_identity") || !strings.Contains(alog, out.NewTip) {
		t.Errorf("audit log missing rewrite detail event: %s", alog)
	}
}

// TestRewriteUnpushedIdentityRequiresLocalIdentity locks the target-identity
// precondition: without a repo-local identity the tool refuses and points at
// set_repo_identity.
func TestRewriteUnpushedIdentityRequiresLocalIdentity(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	gitOut(t, f.host, "config", "--local", "--unset", "user.name")
	gitOut(t, f.host, "config", "--local", "--unset", "user.email")

	_, err := callTool(t, rewriteUnpushedIdentityTool(d, "writer"), RewriteUnpushedIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Confirm:   true,
	})
	wantCode(t, err, CodeInvalidArg)
	if !strings.Contains(err.Error(), "set_repo_identity") {
		t.Errorf("error should point at set_repo_identity: %v", err)
	}
}

// TestRewriteUnpushedIdentityNothingUnpushed locks the no-op case: everything
// already pushed means success with zero rewrites and no ref movement.
func TestRewriteUnpushedIdentityNothingUnpushed(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t) // everything pushed
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")
	oldTip := gitOut(t, f.host, "rev-parse", "HEAD")

	out, err := callTool(t, rewriteUnpushedIdentityTool(d, "writer"), RewriteUnpushedIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Confirm:   true,
	})
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if out.Rewritten != 0 || out.AffectedCommits != 0 || !strings.Contains(out.Note, "no unpushed") {
		t.Errorf("out = %+v, want rewritten=0/affected=0 with no-unpushed note", out)
	}
	if got := gitOut(t, f.host, "rev-parse", "HEAD"); got != oldTip {
		t.Errorf("HEAD moved: %q, want %q", got, oldTip)
	}
}

// TestRewriteUnpushedIdentityDetachedHead locks the detached-HEAD refusal.
func TestRewriteUnpushedIdentityDetachedHead(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")
	gitOut(t, f.host, "checkout", "-q", "--detach", "HEAD")

	_, err := callTool(t, rewriteUnpushedIdentityTool(d, "writer"), RewriteUnpushedIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Confirm:   true,
	})
	wantCode(t, err, CodeInvalidArg)
	if !strings.Contains(err.Error(), "detached") {
		t.Errorf("error should mention detached HEAD: %v", err)
	}
}

// TestRewriteCommitObject locks the pure object-rewrite function: parents
// mapped, idents rewritten with dates preserved, other headers and the
// message byte-for-byte, malformed input returned verbatim.
func TestRewriteCommitObject(t *testing.T) {
	raw := "tree aaa\n" +
		"parent bbb\n" +
		"parent ccc\n" +
		"author Old Name <old@x.com> 1700000000 +0200\n" +
		"committer Old Name <old@x.com> 1700000001 +0200\n" +
		"encoding ISO-8859-1\n" +
		"\n" +
		"message line 1\n" +
		"\n" +
		"line 3\n"
	mapping := map[string]string{"bbb": "BBB"}
	want := "tree aaa\n" +
		"parent BBB\n" +
		"parent ccc\n" +
		"author New Name <new@x.com> 1700000000 +0200\n" +
		"committer New Name <new@x.com> 1700000001 +0200\n" +
		"encoding ISO-8859-1\n" +
		"\n" +
		"message line 1\n" +
		"\n" +
		"line 3\n"
	if got := rewriteCommitObject(raw, "New Name", "new@x.com", mapping); got != want {
		t.Errorf("rewriteCommitObject:\n got: %q\nwant: %q", got, want)
	}
	if got := rewriteCommitObject("garbage", "N", "e@x.com", nil); got != "garbage" {
		t.Errorf("malformed input = %q, want verbatim", got)
	}
}

// TestRewriteUnpushedIdentityHugeCommitRefused locks the capture-cap guard:
// a commit object larger than gitx.MaxCaptureBytes would be silently
// truncated by cat-file and rebuilt corrupt, so the rewrite must refuse
// and leave the branch untouched.
func TestRewriteUnpushedIdentityHugeCommitRefused(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")

	// One unpushed commit whose object exceeds the capture cap: small
	// subject (so the plan log stays small), huge message body.
	msgPath := filepath.Join(t.TempDir(), "msg.txt")
	var b strings.Builder
	b.WriteString("huge commit\n\n")
	chunk := strings.Repeat("a", 1<<20-1) + "\n"
	for i := 0; i < 70; i++ { // ~70 MiB > 64 MiB cap
		b.WriteString(chunk)
	}
	if err := os.WriteFile(msgPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, f.host, "commit", "-q", "--allow-empty", "-F", msgPath)
	oldTip := gitOut(t, f.host, "rev-parse", "HEAD")

	_, err := callTool(t, rewriteUnpushedIdentityTool(d, "writer"), RewriteUnpushedIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Confirm:   true,
	})
	wantCode(t, err, CodeTooLarge)
	if got := gitOut(t, f.host, "rev-parse", "HEAD"); got != oldTip {
		t.Errorf("HEAD moved on refused rewrite: %q, want %q", got, oldTip)
	}
}

// TestRewriteUnpushedIdentityNoRemote locks the no-remote semantics: with no
// remote-tracking refs the whole current-branch history is unpushed by
// definition, so the rewrite covers every commit (the pre-first-push
// wrong-email fix) and affected_commits reports the total in scope.
func TestRewriteUnpushedIdentityNoRemote(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := filepath.Join(root, "org", "app")
	initRepo(t, host, "") // no origin at all: repo ID falls back to the path
	writeFile(t, host, "a.txt", "a\n")
	commitAll(t, host, "local one")
	writeFile(t, host, "b.txt", "b\n")
	commitAll(t, host, "local two")
	d, _, _ := newWriteDeps(t, root, writerTokensLocal())
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")
	oldTip := gitOut(t, host, "rev-parse", "HEAD")
	oldTree := gitOut(t, host, "rev-parse", "HEAD^{tree}")

	h := rewriteUnpushedIdentityTool(d, "writer")
	in := RewriteUnpushedIdentityInput{repoInput: repoInput{Repo: "no-remote/org/app"}}

	// Plan mode: the whole 3-commit history is in scope, nothing mutated.
	plan, err := callTool(t, h, RewriteUnpushedIdentityInput{repoInput: in.repoInput, Confirm: false})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.AffectedCommits != 3 || len(plan.Commits) != 3 {
		t.Errorf("plan = affected %d, listed %d; want 3/3 (whole history)", plan.AffectedCommits, len(plan.Commits))
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != oldTip {
		t.Errorf("plan mutated HEAD: %q, want %q", got, oldTip)
	}

	// Confirm mode: every commit re-authored, tree preserved, old tip kept.
	out, err := callTool(t, h, RewriteUnpushedIdentityInput{repoInput: in.repoInput, Confirm: true})
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if out.Rewritten != 3 || out.AffectedCommits != 3 {
		t.Errorf("out = rewritten %d, affected %d; want 3/3", out.Rewritten, out.AffectedCommits)
	}
	if out.NewTip == "" || out.NewTip == oldTip || out.BackupRef == "" {
		t.Errorf("out = newtip %q backup %q, want changed tip + backup ref", out.NewTip, out.BackupRef)
	}
	log := gitOut(t, host, "log", "--format=%an <%ae>", "main")
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		if line != "Alice <alice@example.com>" {
			t.Errorf("author = %q, want Alice <alice@example.com>", line)
		}
	}
	if got := gitOut(t, host, "rev-parse", "HEAD^{tree}"); got != oldTree {
		t.Errorf("tree = %q, want unchanged %q", got, oldTree)
	}
	if got := gitOut(t, host, "rev-parse", out.BackupRef); got != oldTip {
		t.Errorf("backup ref = %q, want old tip %q", got, oldTip)
	}
}

// TestRewriteUnpushedIdentityDisabledByOperator checks the identity-tools
// gate on the rewrite path: with identity_tools.enabled false, the tool
// refuses before any lookup or mutation — HEAD and the repo-local identity
// stay untouched.
func TestRewriteUnpushedIdentityDisabledByOperator(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")
	// Re-disable after mustSetIdentity (which needs the gate open).
	d.IdentityTools.Enabled = false

	writeFile(t, f.host, "a.txt", "a\n")
	commitAll(t, f.host, "local one")
	oldTip := gitOut(t, f.host, "rev-parse", "HEAD")

	_, err := callTool(t, rewriteUnpushedIdentityTool(d, "writer"), RewriteUnpushedIdentityInput{
		repoInput: repoInput{Repo: "no-remote/org/app"},
		Confirm:   true,
	})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeAuthzDenied {
		t.Fatalf("err = %v, want authz_denied", err)
	}
	if !strings.Contains(gerr.Message(), "identity_tools.enabled") {
		t.Errorf("message missing enable instructions: %s", gerr.Message())
	}
	if got := gitOut(t, f.host, "rev-parse", "HEAD"); got != oldTip {
		t.Errorf("HEAD = %s, want %s (untouched)", got, oldTip)
	}
}
