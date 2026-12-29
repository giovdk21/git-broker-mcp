package tools

import (
	"path/filepath"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/forge"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// TestListReposForgeCLIAvailability checks that list_repos advertises the
// auto-discovered forge CLI per repo: gh/glab named for repos of the
// matching forge, availability reflecting host discovery, and nothing for
// git-only repos. gh/glab resolve to this test binary (fake CLI), so both
// are "available".
func TestListReposForgeCLIAvailability(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root)
	glabFakeRepo(t, root)
	fakeRepo(t, root, "local/app", "") // no origin → forge none

	d, _ := newForgeDeps(t, root)
	out, err := callTool(t, listRepos(d, "reader"), ListReposInput{})
	if err != nil {
		t.Fatalf("list_repos: %v", err)
	}
	byID := map[string]RepoInfo{}
	for _, r := range out.Repos {
		byID[r.ID] = r
	}
	if len(byID) != 3 {
		t.Fatalf("repos = %+v, want 3", out.Repos)
	}

	gh := byID["github.com/org/app"]
	if gh.Forge != "github" || gh.ForgeCLI != "gh" || !gh.ForgeCLIAvailable {
		t.Errorf("github repo = %+v, want forge_cli gh available", gh)
	}
	gl := byID["gitlab.com/group/sub/repo"]
	if gl.Forge != "gitlab" || gl.ForgeCLI != "glab" || !gl.ForgeCLIAvailable {
		t.Errorf("gitlab repo = %+v, want forge_cli glab available", gl)
	}
	local := byID["no-remote/local/app"]
	if local.Forge != "none" || local.ForgeCLI != "" || local.ForgeCLIAvailable {
		t.Errorf("git-only repo = %+v, want no forge_cli, unavailable", local)
	}
	if !gh.HasOrigin || !gl.HasOrigin {
		t.Errorf("repos with an origin should advertise has_origin=true: gh=%v gl=%v", gh.HasOrigin, gl.HasOrigin)
	}
	if local.HasOrigin {
		t.Errorf("no-origin repo should advertise has_origin=false: %+v", local)
	}
}

// TestListReposForgeCLIUnavailable checks the advertised availability when
// the forge CLI binary cannot be resolved (configured path missing).
func TestListReposForgeCLIUnavailable(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root)

	d, _ := newForgeDeps(t, root)
	// Rebuild the executor with a bogus configured gh path: resolution
	// fails, so availability must be advertised as false.
	gx, err := gitx.New(gitx.Options{HomeDir: t.TempDir()})
	if err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	fe, err := forge.New(forge.Options{
		Gitx:   gx,
		GHPath: filepath.Join(t.TempDir(), "no-such-gh"),
	})
	if err != nil {
		t.Fatalf("forge.New: %v", err)
	}
	d.Forge = fe

	out, err := callTool(t, listRepos(d, "reader"), ListReposInput{})
	if err != nil {
		t.Fatalf("list_repos: %v", err)
	}
	if len(out.Repos) != 1 {
		t.Fatalf("repos = %+v, want 1", out.Repos)
	}
	r := out.Repos[0]
	if r.ForgeCLI != "gh" || r.ForgeCLIAvailable {
		t.Errorf("repo = %+v, want forge_cli gh unavailable", r)
	}
}

// TestListReposNoForgeExecutor checks the nil-Forge degradation: the CLI is
// still named (from the repo's forge classification) but availability is
// false.
func TestListReposNoForgeExecutor(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root)

	d, _ := newForgeDeps(t, root)
	d.Forge = nil

	out, err := callTool(t, listRepos(d, "reader"), ListReposInput{})
	if err != nil {
		t.Fatalf("list_repos: %v", err)
	}
	if len(out.Repos) != 1 {
		t.Fatalf("repos = %+v, want 1", out.Repos)
	}
	r := out.Repos[0]
	if r.ForgeCLI != "gh" || r.ForgeCLIAvailable {
		t.Errorf("repo = %+v, want forge_cli gh unavailable (no executor)", r)
	}
}
