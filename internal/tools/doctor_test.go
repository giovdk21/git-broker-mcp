package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Doctor tool tests. Fully offline: origin checks use local-path remotes or
// 127.0.0.1 (instant connection refused); gh/glab are the fakecli test
// binary (internal/forge/fakecli), scripted via files in the repo directory.
//
// The output is a FIXED set of 10 aggregated lines whose count never varies
// with the operator's repos or config (threat model I27).

var doctorLineNames = []string{
	"broker_home", "ssh_known_hosts",
	"origin_https", "origin_ssh", "origin_local",
	"forge_auth_github", "forge_auth_gitlab",
	"linked_repo", "client_skill", "client_link",
}

func findCheck(t *testing.T, out DoctorOutput, name string) DoctorCheck {
	t.Helper()
	for _, c := range out.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q not found in %+v", name, out.Checks)
	return DoctorCheck{}
}

// assertFixedLines fails unless the output is exactly the fixed line set, in
// order — the count must not vary with repos or config.
func assertFixedLines(t *testing.T, out DoctorOutput) {
	t.Helper()
	if len(out.Checks) != len(doctorLineNames) {
		t.Fatalf("got %d checks, want fixed %d: %+v", len(out.Checks), len(doctorLineNames), out.Checks)
	}
	for i, want := range doctorLineNames {
		if out.Checks[i].Name != want {
			t.Errorf("check %d = %q, want %q (fixed order)", i, out.Checks[i].Name, want)
		}
	}
}

// assertNoLeaks fails if any check name or detail leaks credential material,
// origin URLs, or host paths.
func assertNoLeaks(t *testing.T, out DoctorOutput, secrets ...string) {
	t.Helper()
	for _, c := range out.Checks {
		for _, s := range secrets {
			if s == "" {
				continue
			}
			if strings.Contains(c.Name, s) || strings.Contains(c.Detail, s) {
				t.Errorf("check %q leaks %q (name=%q detail=%q)", c.Name, s, c.Name, c.Detail)
			}
		}
	}
}

func TestDoctorFixedLineCount(t *testing.T) {
	// One repo vs many repos vs none: the line count and order never change.
	for _, n := range []int{0, 1, 3} {
		root := t.TempDir()
		grants := map[string]string{}
		for i := 0; i < n; i++ {
			rel := "app" + string(rune('a'+i))
			fakeRepo(t, root, rel, "")
			grants["no-remote/"+rel] = "read"
		}
		d := newReadDeps(t, root, grants, time.Minute)
		out, err := callTool(t, doctor(d, "reader"), DoctorInput{})
		if err != nil {
			t.Fatalf("doctor (n=%d): %v", n, err)
		}
		assertFixedLines(t, out)
		if c := findCheck(t, out, "client_skill"); c.Status != DoctorAgent || !c.Needed {
			t.Errorf("client_skill (n=%d) = %+v, want agent+needed", n, c)
		}
	}
}

func TestDoctorAggregatedOriginLocal(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitOut(t, "", "init", "-q", "--bare", "-b", "main", remote)
	initRepo(t, filepath.Join(root, "app1"), remote)
	initRepo(t, filepath.Join(root, "app2"), remote)
	// app3's origin points at a path that is not a repository → fails.
	missing := filepath.Join(t.TempDir(), "missing.git")
	initRepo(t, filepath.Join(root, "app3"), missing)

	grants := map[string]string{
		"no-remote/app1": "read",
		"no-remote/app2": "read",
	}
	d := newReadDeps(t, root, grants, time.Minute)
	out, err := callTool(t, doctor(d, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	assertFixedLines(t, out)

	// app3 is NOT granted → excluded from aggregation: all granted local
	// origins pass.
	if c := findCheck(t, out, "origin_local"); c.Status != DoctorPass || !c.Needed {
		t.Errorf("origin_local = %+v, want pass+needed (ungranted app3 excluded)", c)
	}

	// Grant app3 too → the aggregated line fails without naming it.
	d2 := newReadDeps(t, root, map[string]string{
		"no-remote/app1": "read",
		"no-remote/app2": "read",
		"no-remote/app3": "read",
	}, time.Minute)
	out2, err := callTool(t, doctor(d2, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	c := findCheck(t, out2, "origin_local")
	if c.Status != DoctorFail || !c.Needed {
		t.Errorf("origin_local = %+v, want fail+needed (one granted repo fails)", c)
	}
	if !strings.Contains(c.Detail, "local-path origin checks failed") {
		t.Errorf("detail = %q, want hardcoded local failure message", c.Detail)
	}
	// The failing repo is not named and no host path leaks.
	assertNoLeaks(t, out2, "app3", missing, root, d2.Git.Home)

	// No local origins in scope → skip.
	root3 := t.TempDir()
	fakeRepo(t, root3, "lonely", "")
	d3 := newReadDeps(t, root3, map[string]string{"no-remote/lonely": "read"}, time.Minute)
	out3, err := callTool(t, doctor(d3, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, out3, "origin_local"); c.Status != DoctorSkip || c.Needed {
		t.Errorf("origin_local = %+v, want skip+not-needed (repo has no origin)", c)
	}
}

func TestDoctorOriginFailureClassesNoLeak(t *testing.T) {
	root := t.TempDir()
	// https origin refusing instantly; userinfo in the URL must never leak.
	initRepo(t, filepath.Join(root, "app-https"), "https://user:topsecret@127.0.0.1:1/org/app.git")
	// ssh origin to localhost → connection refused; triggers known_hosts.
	initRepo(t, filepath.Join(root, "app-ssh"), "ssh://git@127.0.0.1/org/ssh.git")

	d := newReadDeps(t, root, map[string]string{
		"127.0.0.1/org/app": "read",
		"127.0.0.1/org/ssh": "read",
	}, time.Minute)
	d.Git.FetchTimeout = 15 * time.Second // belt and braces: never a slow test
	out, err := callTool(t, doctor(d, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	assertFixedLines(t, out)

	https := findCheck(t, out, "origin_https")
	if https.Status != DoctorFail || !https.Needed {
		t.Errorf("origin_https = %+v, want fail+needed", https)
	}
	if !strings.Contains(https.Detail, "unreachable") {
		t.Errorf("origin_https detail = %q, want hardcoded network class message", https.Detail)
	}
	ssh := findCheck(t, out, "origin_ssh")
	if ssh.Status != DoctorFail || !ssh.Needed {
		t.Errorf("origin_ssh = %+v, want fail+needed", ssh)
	}
	if c := findCheck(t, out, "ssh_known_hosts"); c.Status != DoctorFail || !c.Needed {
		t.Errorf("ssh_known_hosts = %+v, want fail+needed (ssh remotes in scope, none provisioned)", c)
	}
	if c := findCheck(t, out, "origin_local"); c.Status != DoctorSkip {
		t.Errorf("origin_local = %+v, want skip", c)
	}
	// No credential material, origin URLs, hosts, or host paths anywhere.
	assertNoLeaks(t, out, "topsecret", "user:", "127.0.0.1", "https://", "ssh://", root, d.Git.Home)
}

func TestDoctorForgeAggregated(t *testing.T) {
	root := t.TempDir()
	ghDir := ghFakeRepo(t, root)
	glabFakeRepo(t, root)
	d, auditBuf := newForgeDeps(t, root)
	home := d.Git.Home
	d.Git = nil // focus on forge lines; origin lines skip

	out, err := callTool(t, doctor(d, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	assertFixedLines(t, out)
	if c := findCheck(t, out, "forge_auth_github"); c.Status != DoctorPass || c.Needed {
		t.Errorf("reader forge_auth_github = %+v, want pass+not-needed", c)
	}
	if c := findCheck(t, out, "forge_auth_gitlab"); c.Status != DoctorPass || c.Needed {
		t.Errorf("reader forge_auth_gitlab = %+v, want pass+not-needed", c)
	}

	// merger: merge tier granted → the forge lines are needed.
	outM, err := callTool(t, doctor(d, "merger"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, outM, "forge_auth_github"); !c.Needed {
		t.Errorf("merger forge_auth_github = %+v, want needed", c)
	}

	// Script the fake gh to fail auth status in the github repo dir only.
	writeFile(t, ghDir, "fakecli-auth-fail", "1")
	outF, err := callTool(t, doctor(d, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	c := findCheck(t, outF, "forge_auth_github")
	if c.Status != DoctorFail {
		t.Errorf("forge_auth_github after auth-fail = %+v, want fail", c)
	}
	if !strings.Contains(c.Detail, "gh authentication check failed") {
		t.Errorf("detail = %q, want hardcoded gh failure message", c.Detail)
	}
	if c := findCheck(t, outF, "forge_auth_gitlab"); c.Status != DoctorPass {
		t.Errorf("forge_auth_gitlab after gh auth-fail = %+v, want pass (unaffected)", c)
	}
	// Per-host detail went to the audit log, not the client output.
	log := auditBuf.String()
	if !strings.Contains(log, `"tool":"doctor"`) || !strings.Contains(log, `"repo":"github.com/org/app"`) || !strings.Contains(log, `"check":"forge_auth_github"`) {
		t.Errorf("audit log missing per-repo doctor detail:\n%s", log)
	}
	assertNoLeaks(t, outF, root, home)
}

func TestDoctorAuditLogPerRepoOriginDetail(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root) // fake dir with ssh origin → ls-remote fails
	d, auditBuf := newForgeDeps(t, root)

	out, err := callTool(t, doctor(d, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, out, "origin_ssh"); c.Status != DoctorFail {
		t.Errorf("origin_ssh = %+v, want fail (fake dir is not a real repo)", c)
	}
	log := auditBuf.String()
	if !strings.Contains(log, `"repo":"github.com/org/app"`) || !strings.Contains(log, `"check":"origin_ssh"`) || !strings.Contains(log, `"class"`) {
		t.Errorf("audit log missing per-repo origin detail:\n%s", log)
	}
	// Raw subprocess text must not reach the audit log either.
	if strings.Contains(log, "not a git repository") {
		t.Errorf("audit log contains raw git stderr:\n%s", log)
	}
	assertNoLeaks(t, out, root, d.Git.Home)
}

func TestDoctorLinkedRepo(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitOut(t, "", "init", "-q", "--bare", "-b", "main", remote)
	initRepo(t, filepath.Join(root, "app"), remote)
	initRepo(t, filepath.Join(root, "broken"), "https://user:topsecret@127.0.0.1:1/org/broken.git")
	fakeRepo(t, root, "other", "") // exists but not granted

	d := newReadDeps(t, root, map[string]string{
		"no-remote/app":        "read",
		"127.0.0.1/org/broken": "read",
	}, time.Minute)
	d.Git.FetchTimeout = 15 * time.Second
	h := doctor(d, "reader") // one handler: cache is keyed by repo argument

	// No argument → skip.
	out, err := callTool(t, h, DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, out, "linked_repo"); c.Status != DoctorSkip {
		t.Errorf("linked_repo (no arg) = %+v, want skip", c)
	}

	// Granted repo with a working local origin → pass, naming the repo (the
	// user's own project).
	out, err = callTool(t, h, DoctorInput{Repo: "no-remote/app"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	c := findCheck(t, out, "linked_repo")
	if c.Status != DoctorPass {
		t.Errorf("linked_repo (granted, local) = %+v, want pass", c)
	}
	if !strings.Contains(c.Detail, "no-remote/app") {
		t.Errorf("detail = %q, want the linked repo ID named", c.Detail)
	}

	// Granted repo with a failing origin → fail with the hardcoded class.
	out, err = callTool(t, h, DoctorInput{Repo: "127.0.0.1/org/broken"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	c = findCheck(t, out, "linked_repo")
	if c.Status != DoctorFail {
		t.Errorf("linked_repo (failing origin) = %+v, want fail", c)
	}
	if !strings.Contains(c.Detail, "127.0.0.1/org/broken") {
		t.Errorf("detail = %q, want the linked repo ID named", c.Detail)
	}

	// Repo that exists but is not granted → skip, no detail leak.
	out, err = callTool(t, h, DoctorInput{Repo: "no-remote/other"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, out, "linked_repo"); c.Status != DoctorSkip {
		t.Errorf("linked_repo (ungranted) = %+v, want skip", c)
	}
	assertFixedLines(t, out)
	assertNoLeaks(t, out, "topsecret", "user:", "https://", root, d.Git.Home)
}

func TestDoctorNilExecutors(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root)
	d := newReadDeps(t, root, map[string]string{"github.com/org/app": "read"}, time.Minute)
	d.Git = nil // newReadDeps wires no forge executor either

	out, err := callTool(t, doctor(d, "reader"), DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	assertFixedLines(t, out)
	for _, name := range []string{"broker_home", "ssh_known_hosts", "origin_https", "origin_ssh", "origin_local"} {
		if c := findCheck(t, out, name); c.Status != DoctorSkip {
			t.Errorf("%s = %+v, want skip with no git executor", name, c)
		}
	}
	if c := findCheck(t, out, "forge_auth_github"); c.Status != DoctorFail || c.Needed {
		t.Errorf("forge_auth_github = %+v, want fail+not-needed (no forge executor)", c)
	}
	if c := findCheck(t, out, "forge_auth_gitlab"); c.Status != DoctorSkip {
		t.Errorf("forge_auth_gitlab = %+v, want skip (no gitlab repos)", c)
	}
}

func TestDoctorCache(t *testing.T) {
	root := t.TempDir()
	ghDir := ghFakeRepo(t, root)
	d, _ := newForgeDeps(t, root)
	d.Git = nil
	h := doctor(d, "reader") // one handler: the cache lives in the closure

	writeFile(t, ghDir, "fakecli-auth-fail", "1")
	out1, err := callTool(t, h, DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, out1, "forge_auth_github"); c.Status != DoctorFail {
		t.Fatalf("first run = %+v, want fail", c)
	}

	// Operator fixes auth; within the TTL the cached (failing) result returns.
	if err := os.Remove(filepath.Join(ghDir, "fakecli-auth-fail")); err != nil {
		t.Fatal(err)
	}
	out2, err := callTool(t, h, DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, out2, "forge_auth_github"); c.Status != DoctorFail {
		t.Errorf("cached run = %+v, want cached fail", c)
	}

	// Cache disabled → fresh run sees the fix.
	old := doctorCacheTTL
	doctorCacheTTL = 0
	defer func() { doctorCacheTTL = old }()
	out3, err := callTool(t, h, DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if c := findCheck(t, out3, "forge_auth_github"); c.Status != DoctorPass {
		t.Errorf("uncached run = %+v, want pass", c)
	}
}

func TestClassifyOriginError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"timeout code", gitx.NewError(gitx.CodeTimeout, "", "", false), classTimeout},
		{"cancelled code", gitx.NewError(gitx.CodeCancelled, "", "", false), classTimeout},
		{"binary not found", gitx.NewError(gitx.CodeBinaryNotFound, "", "", false), classGeneric},
		{"ssh auth", gitx.NewError(gitx.CodeGitError, "", "Permission denied (publickey).", false), classAuth},
		{"https 403", gitx.NewError(gitx.CodeGitError, "", "fatal: unable to access 'https://x/': The requested URL returned error: 403", false), classAuth},
		{"dns failure", gitx.NewError(gitx.CodeGitError, "", "fatal: unable to access 'https://x/': Could not resolve host: x", false), classNetwork},
		{"connection refused", gitx.NewError(gitx.CodeGitError, "", "ssh: connect to host 127.0.0.1 port 22: Connection refused", false), classNetwork},
		{"not a repo", gitx.NewError(gitx.CodeGitError, "", "fatal: not a git repository", false), classGeneric},
		{"403 embedded in a path", gitx.NewError(gitx.CodeGitError, "", "fatal: repository /srv/403mirror/app.git not found", false), classGeneric},
		{"plain error", errors.New("boom"), classGeneric},
	}
	for _, c := range cases {
		if got := classifyOriginError(c.err); got != c.want {
			t.Errorf("%s: classifyOriginError = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestOriginMechanism(t *testing.T) {
	cases := map[string]string{
		"https://github.com/org/app.git":    "https",
		"http://example.com/org/app.git":    "https",
		"git@github.com:org/app.git":        "ssh",
		"ssh://git@example.com/org/app.git": "ssh",
		"/tmp/local/app.git":                "local",
		`C:\repos\app.git`:                  "local",
		`C:\Users\foo@bar\repo`:             "local", // '@' inside a local path must not read as ssh
		"../rel@path/app.git":               "local",
		"git://example.com/org/app.git":     "local",
		"file:///tmp/app.git":               "local",
	}
	for in, want := range cases {
		if got := repos.OriginMechanism(in); got != want {
			t.Errorf("repos.OriginMechanism(%q) = %q, want %q", in, got, want)
		}
	}
}
