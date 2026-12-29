package tools

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Tests for the reserved backup snapshot namespace (refs/heads/backup/) and
// its retention policy: client-supplied names may not enter the namespace,
// list_branches hides it, rewrite refuses to run on it, and old snapshot
// events are pruned opportunistically after each new snapshot.

// shrinkBackupRetention temporarily lowers the retention limits for a test.
func shrinkBackupRetention(t *testing.T, events int, age time.Duration) {
	t.Helper()
	oldEvents, oldAge := maxBackupEvents, maxBackupEventAge
	maxBackupEvents, maxBackupEventAge = events, age
	t.Cleanup(func() { maxBackupEvents, maxBackupEventAge = oldEvents, oldAge })
}

// backupRefName builds a snapshot refname the way the broker creates them:
// the timestamp is RFC3339Nano with colons replaced by dashes.
func backupRefName(prefix string, ts time.Time, short string) string {
	tsStr := strings.ReplaceAll(ts.UTC().Format(time.RFC3339Nano), ":", "-")
	if short == "" {
		return "refs/heads/backup/" + prefix + tsStr
	}
	return "refs/heads/backup/" + prefix + tsStr + "/" + short
}

func TestIsBackupRefName(t *testing.T) {
	inside := []string{
		"backup",
		"backup/x",
		"backup/pre-bootstrap-2026-12-29T00-00-00Z",
		"Backup/x",
		"BACKUP/x",
		"refs/heads/backup/x",
		"refs/heads/Backup/pre-bootstrap-2026-12-29T00-00-00Z",
		"REFS/HEADS/BACKUP/X",
		"backup/x~1",
	}
	for _, name := range inside {
		if !isBackupRefName(name) {
			t.Errorf("isBackupRefName(%q) = false, want true", name)
		}
	}
	outside := []string{
		"main",
		"feature/x",
		"backupx",
		"mybackup/x",
		"my-backup/x",
		"refs/heads/main",
		"refs/remotes/origin/backup/x",
		"refs/tags/backup/x",
		"HEAD",
	}
	for _, name := range outside {
		if isBackupRefName(name) {
			t.Errorf("isBackupRefName(%q) = true, want false", name)
		}
	}
}

func TestValidateRefBackupNamespace(t *testing.T) {
	for _, ref := range []string{"backup", "backup/x", "Backup/x", "refs/heads/backup/x", "backup/x~1"} {
		if err := validateRef(ref); err == nil {
			t.Errorf("validateRef(%q) = nil, want error", ref)
		}
	}
	for _, ref := range []string{"main", "feature/x", "backupx", "my-backup/x", "HEAD", "HEAD~1"} {
		if err := validateRef(ref); err != nil {
			t.Errorf("validateRef(%q) = %v, want nil", ref, err)
		}
	}
}

func TestCheckBranchNameRejectsBackupNamespace(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)
	repo, err := d.findRepo("github.com/org/app")
	if err != nil {
		t.Fatalf("findRepo: %v", err)
	}
	ctx := context.Background()
	for _, name := range []string{"backup", "backup/x", "Backup/pre-bootstrap-2026-12-29T00-00-00Z"} {
		if err := d.checkBranchName(ctx, repo, name); err == nil {
			t.Errorf("checkBranchName(%q) = nil, want error", name)
		}
	}
	// Near-misses must stay valid branch names (no over-rejection).
	for _, name := range []string{"main", "feature/x", "backupx", "my-backup/x"} {
		if err := d.checkBranchName(ctx, repo, name); err != nil {
			t.Errorf("checkBranchName(%q) = %v, want nil", name, err)
		}
	}
}

func TestListBranchesHidesBackupRefs(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	gitOut(t, dir, "branch", "feature/x")
	gitOut(t, dir, "update-ref", "refs/heads/backup/pre-bootstrap-2026-12-29T00-00-00Z/heads/main", "HEAD")
	gitOut(t, dir, "update-ref", "refs/heads/backup/pre-identity-rewrite-2026-12-29T01-00-00Z", "HEAD")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)

	out, err := callTool(t, listBranches(d, "reader"), ListBranchesInput{repoInput: repoInput{Repo: "github.com/org/app"}})
	if err != nil {
		t.Fatalf("list_branches: %v", err)
	}
	local := map[string]bool{}
	for _, b := range out.Local {
		local[b.Name] = true
		if strings.HasPrefix(strings.ToLower(b.Name), "backup/") || strings.EqualFold(b.Name, "backup") {
			t.Errorf("backup snapshot ref %q leaked into list_branches output", b.Name)
		}
	}
	if !local["main"] || !local["feature/x"] {
		t.Errorf("local branches = %v, want main and feature/x", local)
	}
}

func TestRewriteRefusesBackupBranchHead(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")
	writeFile(t, f.host, "a.txt", "a\n")
	commitAll(t, f.host, "local one")

	// Put HEAD on a broker-internal snapshot branch (only the operator can
	// do this, with plain git on the host).
	gitOut(t, f.host, "update-ref", "refs/heads/backup/pre-identity-rewrite-2026-12-29T00-00-00Z", "HEAD")
	gitOut(t, f.host, "symbolic-ref", "HEAD", "refs/heads/backup/pre-identity-rewrite-2026-12-29T00-00-00Z")

	h := rewriteUnpushedIdentityTool(d, "writer")
	_, err := callTool(t, h, RewriteUnpushedIdentityInput{repoInput: repoInput{Repo: "no-remote/org/app"}, Confirm: false})
	if err == nil {
		t.Fatal("rewrite on a backup snapshot branch succeeded, want refusal")
	}
	if !strings.Contains(err.Error(), "snapshot branch") {
		t.Errorf("error = %q, want mention of snapshot branch", err.Error())
	}
}

func TestParseBackupEvent(t *testing.T) {
	valid := []struct {
		refname string
		wantKey string
		wantTS  string
	}{
		{
			"refs/heads/backup/pre-bootstrap-2026-12-29T08-49-00.123456789Z/heads/main",
			"pre-bootstrap-2026-12-29T08-49-00.123456789Z",
			"2026-12-29T08:49:00.123456789Z",
		},
		{
			"refs/heads/backup/pre-bootstrap-2026-12-29T08-49-00Z/heads/feature/x",
			"pre-bootstrap-2026-12-29T08-49-00Z",
			"2026-12-29T08:49:00Z",
		},
		{
			"refs/heads/backup/pre-bootstrap-2026-12-29T08-49-00Z/tags/v1",
			"pre-bootstrap-2026-12-29T08-49-00Z",
			"2026-12-29T08:49:00Z",
		},
		{
			"refs/heads/backup/pre-identity-rewrite-2026-12-29T08-49-00Z",
			"pre-identity-rewrite-2026-12-29T08-49-00Z",
			"2026-12-29T08:49:00Z",
		},
	}
	for _, tc := range valid {
		key, gotTS, ok := parseBackupEvent(tc.refname)
		if !ok {
			t.Errorf("parseBackupEvent(%q) ok=false, want true", tc.refname)
			continue
		}
		if key != tc.wantKey {
			t.Errorf("parseBackupEvent(%q) key = %q, want %q", tc.refname, key, tc.wantKey)
		}
		if got := gotTS.UTC().Format(time.RFC3339Nano); got != tc.wantTS {
			t.Errorf("parseBackupEvent(%q) ts = %q, want %q", tc.refname, got, tc.wantTS)
		}
	}
	invalid := []string{
		"refs/heads/main",
		"refs/heads/backup",
		"refs/heads/backup/operator-note",
		"refs/heads/backup/pre-bootstrap-notatime",
		"refs/heads/backup/pre-bootstrap-2026-13-45T25-61-61Z", // invalid date
		"refs/heads/backup/pre-other-2026-12-29T08-49-00Z",
		"refs/heads/backup/pre-identity-rewrite-",
	}
	for _, refname := range invalid {
		if _, _, ok := parseBackupEvent(refname); ok {
			t.Errorf("parseBackupEvent(%q) ok=true, want false", refname)
		}
	}
}

func TestPlanBackupPrune(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	t.Run("old overflow deleted, floor and young kept", func(t *testing.T) {
		shrinkBackupRetention(t, 2, time.Hour)
		old := now.Add(-2 * time.Hour)
		young := now.Add(-30 * time.Minute)
		newest := now.Add(-5 * time.Minute)
		refs := []string{
			backupRefName("pre-bootstrap-", old, "heads/main"),
			backupRefName("pre-bootstrap-", old, "tags/v1"),
			backupRefName("pre-identity-rewrite-", young, ""),
			backupRefName("pre-bootstrap-", newest, "heads/main"),
			"refs/heads/backup/operator-note", // unparseable: never pruned
		}
		want := []string{
			backupRefName("pre-bootstrap-", old, "heads/main"),
			backupRefName("pre-bootstrap-", old, "tags/v1"),
		}
		slices.Sort(want)
		if got := planBackupPrune(refs, false, now); !slices.Equal(got, want) {
			t.Errorf("planBackupPrune = %v, want %v", got, want)
		}
	})

	t.Run("young overflow kept", func(t *testing.T) {
		shrinkBackupRetention(t, 1, time.Hour)
		refs := []string{
			backupRefName("pre-bootstrap-", now.Add(-30*time.Minute), "heads/main"),
			backupRefName("pre-bootstrap-", now.Add(-5*time.Minute), "heads/main"),
		}
		if got := planBackupPrune(refs, false, now); len(got) != 0 {
			t.Errorf("planBackupPrune = %v, want empty (overflow younger than age gate)", got)
		}
	})

	t.Run("floor covers everything", func(t *testing.T) {
		shrinkBackupRetention(t, 10, time.Hour)
		refs := []string{
			backupRefName("pre-bootstrap-", now.Add(-48*time.Hour), "heads/main"),
			backupRefName("pre-bootstrap-", now.Add(-24*time.Hour), "heads/main"),
			backupRefName("pre-identity-rewrite-", now.Add(-2*time.Hour), ""),
		}
		if got := planBackupPrune(refs, false, now); len(got) != 0 {
			t.Errorf("planBackupPrune = %v, want empty (all within newest 10)", got)
		}
	})

	t.Run("truncated listing prunes nothing", func(t *testing.T) {
		shrinkBackupRetention(t, 1, time.Hour)
		refs := []string{
			backupRefName("pre-bootstrap-", now.Add(-48*time.Hour), "heads/main"),
			backupRefName("pre-bootstrap-", now.Add(-5*time.Minute), "heads/main"),
		}
		if got := planBackupPrune(refs, true, now); len(got) != 0 {
			t.Errorf("planBackupPrune(truncated) = %v, want empty (fail closed)", got)
		}
	})

	t.Run("all eligible events removed at once", func(t *testing.T) {
		shrinkBackupRetention(t, 1, time.Hour)
		old1 := now.Add(-3 * time.Hour)
		old2 := now.Add(-2 * time.Hour)
		refs := []string{
			backupRefName("pre-bootstrap-", old1, "heads/main"),
			backupRefName("pre-bootstrap-", old1, "heads/dev"),
			backupRefName("pre-identity-rewrite-", old2, ""),
			backupRefName("pre-bootstrap-", now.Add(-5*time.Minute), "heads/main"),
		}
		want := []string{
			backupRefName("pre-bootstrap-", old1, "heads/dev"),
			backupRefName("pre-bootstrap-", old1, "heads/main"),
			backupRefName("pre-identity-rewrite-", old2, ""),
		}
		slices.Sort(want)
		if got := planBackupPrune(refs, false, now); !slices.Equal(got, want) {
			t.Errorf("planBackupPrune = %v, want %v (all eligible at once)", got, want)
		}
	})
}

// TestBackupRefsPrunesOldEvents proves the wiring on the bootstrap/import
// path: backupRefs creates a new snapshot event and the retention policy
// prunes old parseable events while leaving unparseable (operator) refs.
func TestBackupRefsPrunesOldEvents(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)
	repo, err := d.findRepo("github.com/org/app")
	if err != nil {
		t.Fatalf("findRepo: %v", err)
	}
	gitOut(t, dir, "update-ref", "refs/heads/backup/pre-bootstrap-2020-01-01T00-00-00Z/heads/main", "HEAD")
	gitOut(t, dir, "update-ref", "refs/heads/backup/pre-identity-rewrite-2020-01-02T00-00-00Z", "HEAD")
	gitOut(t, dir, "update-ref", "refs/heads/backup/operator-note", "HEAD")
	shrinkBackupRetention(t, 1, time.Hour)

	prefix, n, err := d.backupRefs(context.Background(), repo, "reader")
	if err != nil {
		t.Fatalf("backupRefs: %v", err)
	}
	if n < 1 {
		t.Fatalf("snapshotted %d refs, want >= 1", n)
	}
	out := gitOut(t, dir, "for-each-ref", "--format=%(refname)", "refs/heads/backup")
	if !strings.Contains(out, prefix) {
		t.Errorf("new snapshot event %q missing from:\n%s", prefix, out)
	}
	if strings.Contains(out, "pre-bootstrap-2020-01-01") {
		t.Errorf("old bootstrap event not pruned:\n%s", out)
	}
	if strings.Contains(out, "pre-identity-rewrite-2020-01-02") {
		t.Errorf("old rewrite event not pruned:\n%s", out)
	}
	if !strings.Contains(out, "refs/heads/backup/operator-note") {
		t.Errorf("unparseable operator ref wrongly pruned:\n%s", out)
	}
}

// TestRewritePrunesOldBackupEvents proves the wiring on the identity-rewrite
// path: a confirmed rewrite creates its backup ref and prunes old events.
func TestRewritePrunesOldBackupEvents(t *testing.T) {
	integrationTest(t)
	f := newRemoteFixture(t)
	d, _, _ := newWriteDeps(t, f.root, writerTokensLocal())
	mustSetIdentity(t, d, "no-remote/org/app", "Alice", "alice@example.com")
	writeFile(t, f.host, "a.txt", "a\n")
	commitAll(t, f.host, "local one")
	gitOut(t, f.host, "update-ref", "refs/heads/backup/pre-bootstrap-2020-01-01T00-00-00Z/heads/main", "HEAD")
	shrinkBackupRetention(t, 1, time.Hour)

	h := rewriteUnpushedIdentityTool(d, "writer")
	out, err := callTool(t, h, RewriteUnpushedIdentityInput{repoInput: repoInput{Repo: "no-remote/org/app"}, Confirm: true})
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if out.BackupRef == "" {
		t.Fatal("rewrite created no backup ref")
	}
	refs := gitOut(t, f.host, "for-each-ref", "--format=%(refname)", "refs/heads/backup")
	if !strings.Contains(refs, out.BackupRef) {
		t.Errorf("new backup ref %q missing from:\n%s", out.BackupRef, refs)
	}
	if strings.Contains(refs, "pre-bootstrap-2020-01-01") {
		t.Errorf("old event not pruned after rewrite:\n%s", refs)
	}
}
