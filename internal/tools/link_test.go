package tools

import (
	"strings"
	"testing"
)

// TestLinkRepoContent checks the link_repo handler output: the marker file
// name, the exact JSON content, the repo echo (as list_repos reports it),
// and instructions that tell the agent to write client-side, confirm with
// the user, suggest gitignore, and never store secrets.
func TestLinkRepoContent(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root)

	d, _ := newForgeDeps(t, root)
	out, err := callTool(t, linkRepo(d, "reader"), LinkRepoInput{repoInput: ri("github.com/org/app")})
	if err != nil {
		t.Fatalf("link_repo: %v", err)
	}
	if out.File != LinkFileName {
		t.Errorf("file = %q, want %q", out.File, LinkFileName)
	}
	if out.Content.Version != LinkFileVersion || !out.Content.Enabled || out.Content.Repo != "github.com/org/app" {
		t.Errorf("content = %+v, want {version:%d enabled:true repo:github.com/org/app}", out.Content, LinkFileVersion)
	}
	if out.Repo.ID != "github.com/org/app" || out.Repo.Forge != "github" || out.Repo.Tier != "read" {
		t.Errorf("repo = %+v, want id github.com/org/app forge github tier read", out.Repo)
	}
	for _, want := range []string{"cannot write client files", ".gitignore", "bearer secret", "repo=github.com/org/app"} {
		if !strings.Contains(out.Instructions, want) {
			t.Errorf("instructions missing %q: %s", want, out.Instructions)
		}
	}
}

// TestLinkRepoUnknownRepo checks the repo_not_found error for an
// undiscovered repo ID. (ACL denial is enforced by the guard and covered by
// the e2e test.)
func TestLinkRepoUnknownRepo(t *testing.T) {
	root := t.TempDir()
	ghFakeRepo(t, root)

	d, _ := newForgeDeps(t, root)
	_, err := callTool(t, linkRepo(d, "reader"), LinkRepoInput{repoInput: ri("org/missing")})
	wantCode(t, err, CodeRepoNotFound)
}
