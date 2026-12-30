package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/forge"
	"github.com/giovdk21/git-broker-mcp/internal/forge/fakecli"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Merge-tier and forge-extras tests. Fully offline:
// gh/glab are faked by this test binary (internal/forge/fakecli), scripted
// via response files in the repo directory. Fixtures that need real git
// (branch validation, ref resolution) are gated by integrationTest; the rest
// use scanner-discovered fake repos (.git/config with an origin URL) and run
// in both -short and full mode.

func TestMain(m *testing.M) {
	fakecli.Dispatch(os.Args)
	os.Exit(m.Run())
}

// fakeRepo creates root/rel with a .git/config naming the origin URL —
// discovered by the scanner (ID/forge/host derived from the origin) without
// needing a git binary or a real repository.
func fakeRepo(t *testing.T, root, rel, origin string) string {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(rel))
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[core]\n\trepositoryformatversion = 0\n"
	if origin != "" {
		cfg += "[remote \"origin\"]\n\turl = " + origin + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func ghFakeRepo(t *testing.T, root string) string {
	return fakeRepo(t, root, "org/app", "git@github.com:org/app.git")
}

func glabFakeRepo(t *testing.T, root string) string {
	return fakeRepo(t, root, "group/sub/repo", "git@gitlab.com:group/sub/repo.git")
}

func forgeTokens() []acl.TokenConfig {
	grants := func(tier string) map[string]string {
		return map[string]string{"github.com/org/app": tier, "gitlab.com/group/sub/repo": tier, "no-remote/local/app": tier}
	}
	return []acl.TokenConfig{
		{ID: "reader", Repos: grants("read")},
		{ID: "writer", Repos: grants("read+commit+push")},
		{ID: "merger", Repos: grants("read+commit+push+merge")},
	}
}

// newForgeDeps builds a Deps whose gh/glab resolve to this test binary (fake
// CLI). Skips when git is unavailable (gitx.New resolves it).
func newForgeDeps(t *testing.T, root string) (*Deps, *strings.Builder) {
	t.Helper()
	scanner, err := repos.NewScanner([]string{root}, 4, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := scanner.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	aclDB, err := acl.New(forgeTokens())
	if err != nil {
		t.Fatalf("acl.New: %v", err)
	}
	gx, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	fe, err := forge.New(forge.Options{
		Gitx:          gx,
		GHPath:        bin,
		GLABPath:      bin,
		GHConfigDir:   filepath.Join(t.TempDir(), "gh-config"),
		GLABConfigDir: filepath.Join(t.TempDir(), "glab-config"),
	})
	if err != nil {
		t.Fatalf("forge.New: %v", err)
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
		Forge:   fe,
	}, auditBuf
}

// callArgv returns the joined argv of recorded call i (0 = auth preflight).
func callArgv(t *testing.T, dir string, i int) string {
	t.Helper()
	calls := fakecli.ReadCalls(t, dir)
	if i >= len(calls) {
		t.Fatalf("call %d missing; have %d calls", i, len(calls))
	}
	return strings.Join(calls[i].Argv, " ")
}

func TestForgeToolValidation(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)
	repo := repoInput{Repo: "github.com/org/app"}

	cases := []struct {
		name string
		run  func() error
	}{
		{"create empty title", func() error {
			_, err := callTool(t, createForge(d, repos.ForgeGitHub, "create_pr", "create_mr"), CreatePRInput{repoInput: repo, SourceBranch: "a", TargetBranch: "b"})
			return err
		}},
		{"update number zero", func() error {
			_, err := callTool(t, updatePRTool(d, "merger"), UpdatePRInput{repoInput: repo, Title: "x"})
			return err
		}},
		{"update nothing set", func() error {
			_, err := callTool(t, updatePRTool(d, "merger"), UpdatePRInput{repoInput: repo, Number: 5})
			return err
		}},
		{"update bad state", func() error {
			_, err := callTool(t, updatePRTool(d, "merger"), UpdatePRInput{repoInput: repo, Number: 5, State: "banana"})
			return err
		}},
		{"merge bad method", func() error {
			_, err := callTool(t, mergePRTool(d, "merger"), MergePRInput{repoInput: repo, Number: 5, Method: "banana"})
			return err
		}},
		{"merge number zero", func() error {
			_, err := callTool(t, mergePRTool(d, "merger"), MergePRInput{repoInput: repo})
			return err
		}},
		{"comment empty body", func() error {
			_, err := callTool(t, addPRCommentTool(d, "writer"), AddPRCommentInput{repoInput: repo, Number: 5})
			return err
		}},
		{"ci neither ref nor number", func() error {
			_, err := callTool(t, ciStatusTool(d, "reader"), CIStatusInput{repoInput: repo})
			return err
		}},
		{"ci both ref and number", func() error {
			_, err := callTool(t, ciStatusTool(d, "reader"), CIStatusInput{repoInput: repo, Ref: "main", Number: 5})
			return err
		}},
		{"list bad state", func() error {
			_, err := callTool(t, listPRsTool(d, "reader"), ListPRsInput{repoInput: repo, State: "banana"})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			wantCode(t, err, CodeInvalidArg)
		})
	}
	if calls := fakecli.ReadCalls(t, dir); len(calls) != 0 {
		t.Errorf("validation failures ran %d CLI calls, want 0", len(calls))
	}
}

func TestForgeRoutingErrors(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root)
	glabFakeRepo(t, root)
	fakeRepo(t, root, "local/app", "")
	d, _ := newForgeDeps(t, root)

	// create_pr on a GitLab repo points at create_mr (and vice versa).
	_, err := callTool(t, createForge(d, repos.ForgeGitHub, "create_pr", "create_mr"),
		CreatePRInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Title: "t", SourceBranch: "a", TargetBranch: "b"})
	wantCode(t, err, CodeInvalidArg)
	if !strings.Contains(err.Error(), "create_mr") {
		t.Errorf("error %q should point at create_mr", err)
	}
	_, err = callTool(t, createForge(d, repos.ForgeGitLab, "create_mr", "create_pr"),
		CreatePRInput{repoInput: repoInput{Repo: "github.com/org/app"}, Title: "t", SourceBranch: "a", TargetBranch: "b"})
	wantCode(t, err, CodeInvalidArg)
	if !strings.Contains(err.Error(), "create_pr") {
		t.Errorf("error %q should point at create_pr", err)
	}

	// Git-only repos are refused with forge_not_supported.
	_, err = callTool(t, prStatusTool(d, "merger"), PRStatusInput{repoInput: repoInput{Repo: "no-remote/local/app"}, Number: 5})
	wantCode(t, err, forge.CodeUnsupported)
	_, err = callTool(t, ciStatusTool(d, "reader"), CIStatusInput{repoInput: repoInput{Repo: "no-remote/local/app"}, Number: 5})
	wantCode(t, err, forge.CodeUnsupported)
}

func TestForgeToolACL(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)
	repo := repoInput{Repo: "github.com/org/app"}

	// read token cannot run merge-tier tools.
	_, err := callTool(t, withGuard(d, "reader", "create_pr", acl.TierMerge,
		func(in CreatePRInput) string { return in.Repo }, nil,
		createForge(d, repos.ForgeGitHub, "create_pr", "create_mr")),
		CreatePRInput{repoInput: repo, Title: "t", SourceBranch: "a", TargetBranch: "b"})
	wantCode(t, err, CodeAuthzDenied)

	// push-tier token cannot merge.
	_, err = callTool(t, withGuard(d, "writer", "merge_pr", acl.TierMerge,
		func(in MergePRInput) string { return in.Repo }, nil,
		mergePRTool(d, "writer")),
		MergePRInput{repoInput: repo, Number: 5})
	wantCode(t, err, CodeAuthzDenied)

	// read token cannot post comments (push-tier mutation).
	_, err = callTool(t, withGuard(d, "reader", "add_pr_comment", acl.TierPush,
		func(in AddPRCommentInput) string { return in.Repo }, nil,
		addPRCommentTool(d, "reader")),
		AddPRCommentInput{repoInput: repo, Number: 5, Body: "hi"})
	wantCode(t, err, CodeAuthzDenied)

	// push-tier token can post comments.
	fakecli.WriteResp(t, dir, 1, "", "", 0)
	_, err = callTool(t, withGuard(d, "writer", "add_pr_comment", acl.TierPush,
		func(in AddPRCommentInput) string { return in.Repo }, nil,
		addPRCommentTool(d, "writer")),
		AddPRCommentInput{repoInput: repo, Number: 5, Body: "hi"})
	if err != nil {
		t.Fatalf("writer add_pr_comment: %v", err)
	}

	// read token can read comments (read-tier forge view).
	fakecli.WriteResp(t, dir, 2, `{"comments":[],"reviews":[]}`, "", 0)
	fakecli.WriteResp(t, dir, 3, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[]}}}}}`, "", 0)
	_, err = callTool(t, withGuard(d, "reader", "pr_comments", acl.TierRead,
		func(in PRCommentsInput) string { return in.Repo }, nil,
		prCommentsTool(d, "reader")),
		PRCommentsInput{repoInput: repo, Number: 5})
	if err != nil {
		t.Fatalf("reader pr_comments: %v", err)
	}
}

func TestCreatePRGitHub(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	gitOut(t, dir, "checkout", "-q", "-b", "feature/x")
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, "https://github.com/org/app/pull/42\n", "", 0)
	out, err := callTool(t, createForge(d, repos.ForgeGitHub, "create_pr", "create_mr"),
		CreatePRInput{repoInput: repoInput{Repo: "github.com/org/app"}, Title: "Add x", Body: "body text", SourceBranch: "feature/x", TargetBranch: "main"})
	if err != nil {
		t.Fatalf("create_pr: %v", err)
	}
	if out.Number != 42 || out.Kind != "pr" || out.Forge != "github" || out.URL != "https://github.com/org/app/pull/42" {
		t.Errorf("out = %+v", out)
	}
	want := "pr create --title Add x --head feature/x --base main --body body text -R org/app"
	if got := callArgv(t, dir, 1); got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

func TestCreateMRGitLab(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "group", "sub", "repo")
	initRepo(t, dir, "git@gitlab.com:group/sub/repo.git")
	gitOut(t, dir, "checkout", "-q", "-b", "feature/y")
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, "https://gitlab.com/group/sub/repo/-/merge_requests/7\n", "", 0)
	out, err := callTool(t, createForge(d, repos.ForgeGitLab, "create_mr", "create_pr"),
		CreatePRInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Title: "Add y", Body: "body text", SourceBranch: "feature/y", TargetBranch: "main"})
	if err != nil {
		t.Fatalf("create_mr: %v", err)
	}
	if out.Number != 7 || out.Kind != "mr" || out.Forge != "gitlab" || out.URL != "https://gitlab.com/group/sub/repo/-/merge_requests/7" {
		t.Errorf("out = %+v", out)
	}
	// glab mr create has no --output flag: it prints the MR web URL, which
	// the broker scans out of stdout.
	want := "mr create --title Add y --source-branch feature/y --target-branch main --yes --description body text -R group/sub/repo"
	if got := callArgv(t, dir, 1); got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

func TestCreateMRGitLabMultilineOutput(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "group", "sub", "repo")
	initRepo(t, dir, "git@gitlab.com:group/sub/repo.git")
	gitOut(t, dir, "checkout", "-q", "-b", "feature/y")
	d, _ := newForgeDeps(t, root)

	// glab may print the URL among other lines; the broker scans for it.
	fakecli.WriteResp(t, dir, 1, "Creating merge request for feature/y into main\nhttps://gitlab.com/group/sub/repo/-/merge_requests/8\n", "", 0)
	out, err := callTool(t, createForge(d, repos.ForgeGitLab, "create_mr", "create_pr"),
		CreatePRInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Title: "Add y", SourceBranch: "feature/y", TargetBranch: "main"})
	if err != nil {
		t.Fatalf("create_mr: %v", err)
	}
	if out.Number != 8 || out.URL != "https://gitlab.com/group/sub/repo/-/merge_requests/8" {
		t.Errorf("out = %+v", out)
	}
}

func TestCreatePRNoBody(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	gitOut(t, dir, "checkout", "-q", "-b", "feature/x")
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, "https://github.com/org/app/pull/43\n", "", 0)
	out, err := callTool(t, createForge(d, repos.ForgeGitHub, "create_pr", "create_mr"),
		CreatePRInput{repoInput: repoInput{Repo: "github.com/org/app"}, Title: "Add x", SourceBranch: "feature/x", TargetBranch: "main"})
	if err != nil {
		t.Fatalf("create_pr: %v", err)
	}
	if out.Number != 43 {
		t.Errorf("out = %+v", out)
	}
	// gh refuses to run non-interactively without --body; the broker always
	// passes it (empty here) so a body-less create cannot fail on a prompt.
	calls := fakecli.ReadCalls(t, dir)
	want := []string{"pr", "create", "--title", "Add x", "--head", "feature/x", "--base", "main", "--body", "", "-R", "org/app"}
	if got := calls[1].Argv; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

func TestUpdatePRGitHub(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, "", "", 0)
	fakecli.WriteResp(t, dir, 2, "", "", 0)
	out, err := callTool(t, updatePRTool(d, "merger"),
		UpdatePRInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5, Title: "New title", State: "closed"})
	if err != nil {
		t.Fatalf("update_pr: %v", err)
	}
	if strings.Join(out.Updated, ",") != "title,state" {
		t.Errorf("updated = %v", out.Updated)
	}
	if got := callArgv(t, dir, 1); got != "pr edit 5 --title New title -R org/app" {
		t.Errorf("edit argv = %q", got)
	}
	if got := callArgv(t, dir, 2); got != "pr close 5 -R org/app" {
		t.Errorf("close argv = %q", got)
	}
}

func TestPRStatusGitHub(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `{
		"number": 5, "title": "Add x", "state": "OPEN",
		"url": "https://github.com/org/app/pull/5", "isDraft": false,
		"headRefName": "feature/x", "baseRefName": "main",
		"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN",
		"reviewDecision": "APPROVED",
		"statusCheckRollup": [
			{"name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
			{"name": "lint", "status": "COMPLETED", "conclusion": "SUCCESS"},
			{"name": "test", "status": "COMPLETED", "conclusion": "FAILURE"},
			{"name": "deploy", "status": "IN_PROGRESS", "conclusion": ""}
		]
	}`, "", 0)
	out, err := callTool(t, prStatusTool(d, "merger"), PRStatusInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5})
	if err != nil {
		t.Fatalf("pr_status: %v", err)
	}
	if out.State != "open" || out.Mergeable != "MERGEABLE" || out.MergeState != "CLEAN" || out.ReviewDecision != "APPROVED" {
		t.Errorf("out = %+v", out)
	}
	if out.Checks.Total != 4 || out.Checks.Passing != 2 || out.Checks.Failing != 1 || out.Checks.Pending != 1 {
		t.Errorf("checks = %+v", out.Checks)
	}
	if len(out.Checks.FailingNames) != 1 || out.Checks.FailingNames[0] != "test" {
		t.Errorf("failing names = %v", out.Checks.FailingNames)
	}
	if got := callArgv(t, dir, 1); !strings.HasPrefix(got, "pr view 5 --json number,title,state,url") {
		t.Errorf("argv = %q", got)
	}
}

func TestPRStatusGitLab(t *testing.T) {
	root := t.TempDir()
	dir := glabFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `{
		"iid": 7, "title": "Add y", "state": "opened",
		"web_url": "https://gitlab.com/group/sub/repo/-/merge_requests/7",
		"draft": true, "source_branch": "feature/y", "target_branch": "main",
		"detailed_merge_status": "mergeable",
		"head_pipeline": {"status": "failed"}
	}`, "", 0)
	out, err := callTool(t, prStatusTool(d, "merger"), PRStatusInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7})
	if err != nil {
		t.Fatalf("pr_status: %v", err)
	}
	if out.State != "open" || !out.Draft || out.Mergeable != "mergeable" || out.Kind != "mr" {
		t.Errorf("out = %+v", out)
	}
	if out.Checks.Total != 1 || out.Checks.Failing != 1 {
		t.Errorf("checks = %+v", out.Checks)
	}
	if got := callArgv(t, dir, 1); got != "mr view 7 --output json -R group/sub/repo" {
		t.Errorf("argv = %q", got)
	}
}

func TestApprovePRArgv(t *testing.T) {
	root := t.TempDir()
	ghDir := ghFakeRepo(t, root)
	glabDir := glabFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, ghDir, 1, "", "", 0)
	if _, err := callTool(t, approvePRTool(d, "merger"), ApprovePRInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5}); err != nil {
		t.Fatalf("approve gh: %v", err)
	}
	if got := callArgv(t, ghDir, 1); got != "pr review 5 --approve -R org/app" {
		t.Errorf("gh argv = %q", got)
	}

	fakecli.WriteResp(t, glabDir, 1, "", "", 0)
	if _, err := callTool(t, approvePRTool(d, "merger"), ApprovePRInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7}); err != nil {
		t.Fatalf("approve glab: %v", err)
	}
	if got := callArgv(t, glabDir, 1); got != "mr approve 7 -R group/sub/repo" {
		t.Errorf("glab argv = %q", got)
	}
}

func TestMergePRArgvAndDefaults(t *testing.T) {
	root := t.TempDir()
	ghDir := ghFakeRepo(t, root)
	glabDir := glabFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	// Config defaults apply when the input omits method/delete_branch.
	d.DefaultMergeMethod = "squash"
	d.DefaultMergeDeleteBranch = true
	fakecli.WriteResp(t, ghDir, 1, "", "", 0)
	out, err := callTool(t, mergePRTool(d, "merger"), MergePRInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5})
	if err != nil {
		t.Fatalf("merge gh: %v", err)
	}
	if out.Method != "squash" || !out.DeleteBranch {
		t.Errorf("out = %+v", out)
	}
	if got := callArgv(t, ghDir, 1); got != "pr merge 5 --squash --delete-branch=true -R org/app" {
		t.Errorf("gh argv = %q", got)
	}

	// Input overrides the config defaults (explicit false wins over true).
	no := false
	fakecli.WriteResp(t, ghDir, 2, "", "", 0)
	out, err = callTool(t, mergePRTool(d, "merger"), MergePRInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5, Method: "rebase", DeleteBranch: &no})
	if err != nil {
		t.Fatalf("merge gh override: %v", err)
	}
	if out.Method != "rebase" || out.DeleteBranch {
		t.Errorf("out = %+v", out)
	}
	if got := callArgv(t, ghDir, 2); got != "pr merge 5 --rebase --delete-branch=false -R org/app" {
		t.Errorf("gh override argv = %q", got)
	}

	// glab: immediate merge (--auto-merge=false), method and branch flags.
	d.DefaultMergeMethod = "merge"
	d.DefaultMergeDeleteBranch = false
	fakecli.WriteResp(t, glabDir, 1, "", "", 0)
	if _, err := callTool(t, mergePRTool(d, "merger"), MergePRInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7}); err != nil {
		t.Fatalf("merge glab: %v", err)
	}
	if got := callArgv(t, glabDir, 1); got != "mr merge 7 --yes --auto-merge=false --remove-source-branch=false -R group/sub/repo" {
		t.Errorf("glab argv = %q", got)
	}

	yes := true
	fakecli.WriteResp(t, glabDir, 2, "", "", 0)
	if _, err := callTool(t, mergePRTool(d, "merger"), MergePRInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7, Method: "squash", DeleteBranch: &yes}); err != nil {
		t.Fatalf("merge glab override: %v", err)
	}
	if got := callArgv(t, glabDir, 2); got != "mr merge 7 --yes --auto-merge=false --squash --remove-source-branch=true -R group/sub/repo" {
		t.Errorf("glab override argv = %q", got)
	}

	// glab rebase method maps to --rebase (locks the argv; merge behavior
	// itself is the forge's). This case was previously untested.
	fakecli.WriteResp(t, glabDir, 3, "", "", 0)
	if _, err := callTool(t, mergePRTool(d, "merger"), MergePRInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7, Method: "rebase"}); err != nil {
		t.Fatalf("merge glab rebase: %v", err)
	}
	if got := callArgv(t, glabDir, 3); got != "mr merge 7 --yes --auto-merge=false --rebase --remove-source-branch=false -R group/sub/repo" {
		t.Errorf("glab rebase argv = %q", got)
	}
}

func TestAddPRCommentArgv(t *testing.T) {
	root := t.TempDir()
	ghDir := ghFakeRepo(t, root)
	glabDir := glabFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, ghDir, 1, "", "", 0)
	if _, err := callTool(t, addPRCommentTool(d, "writer"), AddPRCommentInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5, Body: "hello"}); err != nil {
		t.Fatalf("comment gh: %v", err)
	}
	if got := callArgv(t, ghDir, 1); got != "pr comment 5 --body hello -R org/app" {
		t.Errorf("gh argv = %q", got)
	}

	fakecli.WriteResp(t, glabDir, 1, "", "", 0)
	if _, err := callTool(t, addPRCommentTool(d, "writer"), AddPRCommentInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7, Body: "hello"}); err != nil {
		t.Fatalf("comment glab: %v", err)
	}
	if got := callArgv(t, glabDir, 1); got != "mr note 7 -m hello -R group/sub/repo" {
		t.Errorf("glab argv = %q", got)
	}
}

func TestListPRsGitHub(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `[
		{"number": 5, "title": "Add x", "state": "OPEN", "url": "https://github.com/org/app/pull/5",
		 "isDraft": false, "headRefName": "feature/x", "baseRefName": "main", "updatedAt": "2025-01-01T00:00:00Z"},
		{"number": 6, "title": "Add y", "state": "OPEN", "url": "https://github.com/org/app/pull/6",
		 "isDraft": true, "headRefName": "feature/y", "baseRefName": "main", "updatedAt": "2025-01-02T00:00:00Z"}
	]`, "", 0)
	out, err := callTool(t, listPRsTool(d, "reader"), ListPRsInput{repoInput: repoInput{Repo: "github.com/org/app"}})
	if err != nil {
		t.Fatalf("list_prs: %v", err)
	}
	if len(out.PRs) != 2 || out.PRs[0].Number != 5 || out.PRs[0].State != "open" || !out.PRs[1].Draft {
		t.Errorf("out = %+v", out)
	}
	argv := callArgv(t, dir, 1)
	if !strings.Contains(argv, "pr list --state open --limit 51") || !strings.Contains(argv, "--json number,title,state,url") {
		t.Errorf("argv = %q", argv)
	}
}

func TestListPRsGitHubBranchFilter(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `[]`, "", 0)
	if _, err := callTool(t, listPRsTool(d, "reader"), ListPRsInput{repoInput: repoInput{Repo: "github.com/org/app"}, Branch: "feature/x"}); err != nil {
		t.Fatalf("list_prs: %v", err)
	}
	if got := callArgv(t, dir, 1); !strings.Contains(got, "--head feature/x") {
		t.Errorf("argv = %q, want --head feature/x", got)
	}
}

func TestListPRsGitLab(t *testing.T) {
	root := t.TempDir()
	dir := glabFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `[
		{"iid": 7, "title": "Add y", "state": "opened", "web_url": "https://gitlab.com/group/sub/repo/-/merge_requests/7",
		 "draft": false, "source_branch": "feature/y", "target_branch": "main", "updated_at": "2025-01-01T00:00:00Z"}
	]`, "", 0)
	out, err := callTool(t, listPRsTool(d, "reader"), ListPRsInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}})
	if err != nil {
		t.Fatalf("list_prs: %v", err)
	}
	if len(out.PRs) != 1 || out.PRs[0].Number != 7 || out.PRs[0].State != "open" {
		t.Errorf("out = %+v", out)
	}
	argv := callArgv(t, dir, 1)
	if !strings.Contains(argv, "api projects/group%2Fsub%2Frepo/merge_requests?state=opened&per_page=51") {
		t.Errorf("argv = %q", argv)
	}
}

func TestCIStatusGitHub(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)
	sha := strings.Repeat("a", 40)

	fakecli.WriteResp(t, dir, 1, `{"headRefOid":"`+sha+`"}`, "", 0)
	fakecli.WriteResp(t, dir, 2, `{"total_count":2,"check_runs":[
		{"name":"build","status":"completed","conclusion":"success","html_url":"https://github.com/org/app/actions/runs/1"},
		{"name":"test","status":"completed","conclusion":"failure","html_url":"https://github.com/org/app/actions/runs/2"}
	]}`, "", 0)
	fakecli.WriteResp(t, dir, 3, `{"state":"failure","statuses":[
		{"context":"ci/circle","state":"success","target_url":"https://circleci.com/x","description":""}
	]}`, "", 0)

	out, err := callTool(t, ciStatusTool(d, "reader"), CIStatusInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5})
	if err != nil {
		t.Fatalf("ci_status: %v", err)
	}
	if out.SHA != sha || out.State != "failure" || out.Kind != "pr" {
		t.Errorf("out = %+v", out)
	}
	if len(out.Checks) != 3 {
		t.Fatalf("checks = %+v", out.Checks)
	}
	if out.Checks[0].Source != "check_run" || out.Checks[0].Status != "success" ||
		out.Checks[1].Status != "failure" || out.Checks[2].Source != "commit_status" {
		t.Errorf("checks = %+v", out.Checks)
	}
	if got := callArgv(t, dir, 2); got != "api --hostname github.com repos/org/app/commits/"+sha+"/check-runs" {
		t.Errorf("check-runs argv = %q", got)
	}
	if got := callArgv(t, dir, 3); got != "api --hostname github.com repos/org/app/commits/"+sha+"/status" {
		t.Errorf("status argv = %q", got)
	}
}

func TestCIStatusGitLab(t *testing.T) {
	root := t.TempDir()
	dir := glabFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)
	sha := strings.Repeat("b", 40)

	fakecli.WriteResp(t, dir, 1, `{"sha":"`+sha+`"}`, "", 0)
	fakecli.WriteResp(t, dir, 2, `[]`, "", 0)
	fakecli.WriteResp(t, dir, 3, `[{"id":9}]`, "", 0)
	fakecli.WriteResp(t, dir, 4, `[
		{"name":"build","status":"success","web_url":"https://gitlab.com/group/sub/repo/-/jobs/1"},
		{"name":"test","status":"failed","web_url":"https://gitlab.com/group/sub/repo/-/jobs/2"}
	]`, "", 0)

	out, err := callTool(t, ciStatusTool(d, "reader"), CIStatusInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7})
	if err != nil {
		t.Fatalf("ci_status: %v", err)
	}
	if out.SHA != sha || out.State != "failure" || out.Kind != "mr" {
		t.Errorf("out = %+v", out)
	}
	if len(out.Checks) != 2 || out.Checks[0].Source != "pipeline_job" || out.Checks[1].Status != "failure" {
		t.Errorf("checks = %+v", out.Checks)
	}
	if got := callArgv(t, dir, 4); !strings.Contains(got, "projects/group%2Fsub%2Frepo/pipelines/9/jobs?per_page=50") {
		t.Errorf("jobs argv = %q", got)
	}
}

func TestCIStatusRef(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	dir := filepath.Join(root, "org", "app")
	initRepo(t, dir, "git@github.com:org/app.git")
	d, _ := newForgeDeps(t, root)
	wantSHA := gitOut(t, dir, "rev-parse", "main")

	fakecli.WriteResp(t, dir, 1, `{"total_count":0,"check_runs":[]}`, "", 0)
	fakecli.WriteResp(t, dir, 2, `{"state":"pending","statuses":[
		{"context":"ci/circle","state":"pending","target_url":"https://circleci.com/x","description":""}
	]}`, "", 0)

	out, err := callTool(t, ciStatusTool(d, "reader"), CIStatusInput{repoInput: repoInput{Repo: "github.com/org/app"}, Ref: "main"})
	if err != nil {
		t.Fatalf("ci_status: %v", err)
	}
	if out.SHA != wantSHA {
		t.Errorf("sha = %q, want %q", out.SHA, wantSHA)
	}
	if out.State != "pending" || len(out.Checks) != 1 || out.Checks[0].Status != "pending" {
		t.Errorf("out = %+v", out)
	}
}

func TestPRCommentsGitHub(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `{
		"comments": [{"author": {"login": "alice"}, "body": "looks good", "createdAt": "2025-01-01T00:00:00Z", "url": "https://github.com/org/app/pull/5#issuecomment-1"}],
		"reviews": [{"author": {"login": "bob"}, "body": "please fix", "state": "CHANGES_REQUESTED", "submittedAt": "2025-01-02T00:00:00Z"}]
	}`, "", 0)
	fakecli.WriteResp(t, dir, 2, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
		{"id": "T1", "isResolved": false, "isOutdated": false, "path": "a.go", "line": 3,
		 "comments": {"nodes": [{"body": "nit here", "createdAt": "2025-01-03T00:00:00Z", "url": "https://x", "author": {"login": "bob"}}]}}
	]}}}}}`, "", 0)

	out, err := callTool(t, prCommentsTool(d, "reader"), PRCommentsInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5})
	if err != nil {
		t.Fatalf("pr_comments: %v", err)
	}
	if len(out.Comments) != 3 {
		t.Fatalf("comments = %+v", out.Comments)
	}
	if out.Comments[0].Kind != "comment" || out.Comments[0].Author != "alice" {
		t.Errorf("comment[0] = %+v", out.Comments[0])
	}
	if out.Comments[1].Kind != "review" || out.Comments[1].ReviewState != "CHANGES_REQUESTED" {
		t.Errorf("comment[1] = %+v", out.Comments[1])
	}
	th := out.Comments[2]
	if th.Kind != "thread" || th.ThreadID != "T1" || th.Path != "a.go" || th.Line != 3 || th.Resolved == nil || *th.Resolved {
		t.Errorf("thread = %+v", th)
	}
	// The GraphQL call carries the query and typed number variable.
	argv := callArgv(t, dir, 2)
	if !strings.Contains(argv, "api --hostname github.com -X POST graphql") || !strings.Contains(argv, "-F number=5") {
		t.Errorf("graphql argv = %q", argv)
	}
}

func TestPRCommentsGitLab(t *testing.T) {
	root := t.TempDir()
	dir := glabFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `[
		{"id": "D1", "individual_note": true, "notes": [
			{"id": 1, "body": "system noise", "system": true, "author": {"username": "bot"}, "created_at": "2025-01-01T00:00:00Z"},
			{"id": 2, "body": "human comment", "system": false, "author": {"username": "alice"}, "created_at": "2025-01-01T01:00:00Z"}
		]},
		{"id": "D2", "individual_note": false, "notes": [
			{"id": 3, "body": "inline nit", "system": false, "author": {"username": "bob"}, "created_at": "2025-01-02T00:00:00Z",
			 "resolvable": true, "resolved": false, "position": {"new_path": "a.go", "new_line": 7}}
		]}
	]`, "", 0)

	out, err := callTool(t, prCommentsTool(d, "reader"), PRCommentsInput{repoInput: repoInput{Repo: "gitlab.com/group/sub/repo"}, Number: 7})
	if err != nil {
		t.Fatalf("pr_comments: %v", err)
	}
	if len(out.Comments) != 2 {
		t.Fatalf("comments = %+v (system notes must be skipped)", out.Comments)
	}
	if out.Comments[0].Kind != "comment" || out.Comments[0].Body != "human comment" {
		t.Errorf("comment[0] = %+v", out.Comments[0])
	}
	th := out.Comments[1]
	if th.Kind != "thread" || th.ThreadID != "D2" || th.Path != "a.go" || th.Line != 7 || th.Resolved == nil || *th.Resolved {
		t.Errorf("thread = %+v", th)
	}
}

func TestPRCommentsBodyCap(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	bigBody := strings.Repeat("x", 9000)
	fakecli.WriteResp(t, dir, 1, `{"comments":[{"author":{"login":"alice"},"body":"`+bigBody+`","createdAt":"2025-01-01T00:00:00Z"}],"reviews":[]}`, "", 0)
	fakecli.WriteResp(t, dir, 2, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[]}}}}}`, "", 0)

	out, err := callTool(t, prCommentsTool(d, "reader"), PRCommentsInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5})
	if err != nil {
		t.Fatalf("pr_comments: %v", err)
	}
	if !out.Truncated {
		t.Error("truncated = false, want true for an over-cap body")
	}
	if len(out.Comments) != 1 || len(out.Comments[0].Body) > maxCommentBody+len("... [truncated]") {
		t.Errorf("body not capped: len=%d", len(out.Comments[0].Body))
	}
}

func TestTruncateUTF8(t *testing.T) {
	// Multi-byte runes must not be split at the cap.
	s := strings.Repeat("é", 5000) // 2 bytes each, 10000 bytes total
	got := truncateUTF8(s, maxCommentBody)
	if !utf8.ValidString(got) {
		t.Error("truncateUTF8 produced invalid UTF-8")
	}
	if len(got) == 0 || len(got) > maxCommentBody {
		t.Errorf("len = %d, want 0 < len <= %d", len(got), maxCommentBody)
	}
	// Short strings pass through unchanged.
	if truncateUTF8("hello", 10) != "hello" {
		t.Error("short string modified")
	}
}

func TestForgeDeniedPropagates(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)

	// The host credential lacks the scope on the forge side (broker ACL
	// passed): the tool must surface forge_denied, not a generic error.
	fakecli.WriteResp(t, dir, 1, "", "HTTP 403: Resource not accessible by integration", 1)
	_, err := callTool(t, prStatusTool(d, "merger"), PRStatusInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5})
	wantCode(t, err, forge.CodeDenied)
}

func TestForgeAuditParams(t *testing.T) {
	root := t.TempDir()
	dir := ghFakeRepo(t, root)
	d, auditBuf := newForgeDeps(t, root)

	fakecli.WriteResp(t, dir, 1, `{"number":5,"title":"t","state":"OPEN","url":"u","isDraft":false,
		"headRefName":"a","baseRefName":"b","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN",
		"reviewDecision":"APPROVED","statusCheckRollup":[]}`, "", 0)
	_, err := callTool(t, withGuard(d, "merger", "pr_status", acl.TierRead,
		func(in PRStatusInput) string { return in.Repo },
		func(in PRStatusInput) map[string]any {
			return d.forgeParams(in.Repo, map[string]any{"number": in.Number})
		},
		prStatusTool(d, "merger")),
		PRStatusInput{repoInput: repoInput{Repo: "github.com/org/app"}, Number: 5})
	if err != nil {
		t.Fatalf("pr_status: %v", err)
	}
	log := auditBuf.String()
	if !strings.Contains(log, `"forge":"github"`) || !strings.Contains(log, `"number":5`) {
		t.Errorf("audit log missing forge params: %s", log)
	}
}
