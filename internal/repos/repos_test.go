package repos

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseOrigin(t *testing.T) {
	tests := []struct {
		raw       string
		overrides map[string]Forge
		wantID    string
		wantForge Forge
		wantOK    bool
	}{
		// GitHub
		{"git@github.com:org/app.git", nil, "org/app", ForgeGitHub, true},
		{"https://github.com/org/app.git", nil, "org/app", ForgeGitHub, true},
		{"https://github.com/org/app", nil, "org/app", ForgeGitHub, true},
		{"http://github.com/org/app.git", nil, "org/app", ForgeGitHub, true},
		{"ssh://git@github.com/org/app.git", nil, "org/app", ForgeGitHub, true},
		{"ssh://git@github.com:2222/org/app.git", nil, "org/app", ForgeGitHub, true},
		{"git://github.com/org/app.git", nil, "org/app", ForgeGitHub, true},
		{"https://github.com/org/sub/repo.git", nil, "org/sub/repo", ForgeGitHub, true},
		{"git@github.com:org/app.git ", nil, "org/app", ForgeGitHub, true},
		// GitLab
		{"git@gitlab.com:org/app.git", nil, "org/app", ForgeGitLab, true},
		{"https://gitlab.com/group/sub/repo.git", nil, "group/sub/repo", ForgeGitLab, true},
		{"https://gitlab.example.com/org/app.git", nil, "org/app", ForgeGitLab, true}, // heuristic
		// Unknown host -> none
		{"https://git.example.com/org/app.git", nil, "org/app", ForgeNone, true},
		{"git@bitbucket.org:org/app.git", nil, "org/app", ForgeNone, true},
		// Overrides win over heuristics
		{"https://git.example.com/org/app.git", map[string]Forge{"git.example.com": ForgeGitLab}, "org/app", ForgeGitLab, true},
		{"https://gitlab.example.com/org/app.git", map[string]Forge{"gitlab.example.com": ForgeNone}, "org/app", ForgeNone, true},
		{"https://github.com/org/app.git", map[string]Forge{"github.com": ForgeNone}, "org/app", ForgeNone, true},
		// Local paths and unparseable -> not ok
		{"/srv/repos/app", nil, "", "", false},
		{"./app", nil, "", "", false},
		{"../app", nil, "", "", false},
		{"~/app", nil, "", "", false},
		{`D:\code\app`, nil, "", "", false},
		{"D:/code/app", nil, "", "", false},
		{`\\server\share\app`, nil, "", "", false},
		{"file:///srv/repos/app", nil, "", "", false},
		{"", nil, "", "", false},
		{"   ", nil, "", "", false},
		{"no-colon-or-scheme", nil, "", "", false},
		// Traversal rejected
		{"https://evil.com/../app.git", nil, "", "", false},
		{"git@github.com:../app.git", nil, "", "", false},
		{"https://github.com//app.git", nil, "", "", false},
		{"https://github.com/org/.git", nil, "", "", false},
	}
	for _, tt := range tests {
		id, host, forge, ok := ParseOrigin(tt.raw, tt.overrides)
		if ok != tt.wantOK {
			t.Errorf("ParseOrigin(%q) ok = %v, want %v (id=%q forge=%q)",
				tt.raw, ok, tt.wantOK, id, forge)
			continue
		}
		if !tt.wantOK {
			continue
		}
		if id != tt.wantID || forge != tt.wantForge {
			t.Errorf("ParseOrigin(%q) = (%q, %q), want (%q, %q)",
				tt.raw, id, forge, tt.wantID, tt.wantForge)
		}
		if host == "" {
			t.Errorf("ParseOrigin(%q) returned empty host for a parseable origin", tt.raw)
		}
	}
}

func TestParseOriginHost(t *testing.T) {
	tests := []struct {
		raw      string
		wantHost string
	}{
		{"git@github.com:org/app.git", "github.com"},
		{"https://github.com/org/app.git", "github.com"},
		{"ssh://git@github.com:2222/org/app.git", "github.com"},
		{"git@gitlab.com:group/sub/repo.git", "gitlab.com"},
		{"https://Git.Example.COM/org/app.git", "git.example.com"},
		{"https://user:pass@gitlab.example.com/org/app.git", "gitlab.example.com"},
	}
	for _, tt := range tests {
		_, host, _, ok := ParseOrigin(tt.raw, nil)
		if !ok {
			t.Errorf("ParseOrigin(%q) not ok", tt.raw)
			continue
		}
		if host != tt.wantHost {
			t.Errorf("ParseOrigin(%q) host = %q, want %q", tt.raw, host, tt.wantHost)
		}
	}
}

// writeRepoConfig creates dir/.git/config with the given origin URL
// (empty string means no origin remote).
func writeRepoConfig(t *testing.T, dir, origin string) {
	t.Helper()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	config := "[core]\n\trepositoryformatversion = 0\n"
	if origin != "" {
		config += "[remote \"origin\"]\n\turl = " + origin + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestScanDiscoversRepos(t *testing.T) {
	root := t.TempDir()

	// Normal repo with GitHub origin.
	writeRepoConfig(t, filepath.Join(root, "org1", "app1"), "git@github.com:org1/app1.git")
	// Repo with no origin -> ID from relative path, forge none.
	writeRepoConfig(t, filepath.Join(root, "org1", "app2"), "")
	// Repo with unparseable (local path) origin -> path ID, forge none.
	writeRepoConfig(t, filepath.Join(root, "local", "app3"), "/srv/repos/app3")
	// Too deep (depth 4 > maxDepth 3).
	writeRepoConfig(t, filepath.Join(root, "deep", "a", "b", "c", "repo"), "git@github.com:deep/repo.git")
	// Excluded via glob.
	writeRepoConfig(t, filepath.Join(root, "node_modules", "pkg"), "git@github.com:nm/pkg.git")
	writeRepoConfig(t, filepath.Join(root, "skipped", "app"), "git@github.com:skipped/app.git")
	// Not a repo at all.
	if err := os.MkdirAll(filepath.Join(root, "plain", "folder"), 0o755); err != nil {
		t.Fatal(err)
	}

	s, err := NewScanner([]string{root}, 3,
		[]string{"**/node_modules/**", "skipped/**"}, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := s.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}

	got := map[string]Repo{}
	for _, r := range s.Repos() {
		got[r.ID] = r
	}

	want := map[string]struct {
		forge  Forge
		origin string
	}{
		"org1/app1":  {ForgeGitHub, "git@github.com:org1/app1.git"},
		"org1/app2":  {ForgeNone, ""},
		"local/app3": {ForgeNone, "/srv/repos/app3"},
	}
	if len(got) != len(want) {
		t.Errorf("discovered %d repos, want %d: %v", len(got), len(want), keys(got))
	}
	for id, w := range want {
		r, ok := got[id]
		if !ok {
			t.Errorf("repo %q not discovered", id)
			continue
		}
		if r.Forge != w.forge {
			t.Errorf("repo %q forge = %q, want %q", id, r.Forge, w.forge)
		}
		if r.Origin != w.origin {
			t.Errorf("repo %q origin = %q, want %q", id, r.Origin, w.origin)
		}
		if r.Path == "" || !filepath.IsAbs(r.Path) {
			t.Errorf("repo %q path not absolute: %q", id, r.Path)
		}
	}
	for _, absent := range []string{"deep/a/b/c/repo", "node_modules/pkg", "skipped/app", "plain/folder"} {
		if _, ok := got[absent]; ok {
			t.Errorf("repo %q should not have been discovered", absent)
		}
	}
}

func TestScanDepthBoundary(t *testing.T) {
	root := t.TempDir()
	writeRepoConfig(t, filepath.Join(root, "a", "b", "c"), "git@github.com:a/b/c.git") // depth 3

	s, err := NewScanner([]string{root}, 3, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := s.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if _, ok := s.Find("a/b/c"); !ok {
		t.Error("repo at exactly maxDepth should be discovered")
	}

	s2, err := NewScanner([]string{root}, 2, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := s2.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if _, ok := s2.Find("a/b/c"); ok {
		t.Error("repo deeper than maxDepth should not be discovered")
	}
}

func TestScanDuplicateIDsFirstRootWins(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	writeRepoConfig(t, filepath.Join(root1, "app"), "git@github.com:org/app.git")
	writeRepoConfig(t, filepath.Join(root2, "app"), "git@github.com:org/app.git")

	s, err := NewScanner([]string{root1, root2}, 3, nil, nil)
	if err != nil {
		t.Fatalf("NewScanner: %v", err)
	}
	if err := s.Rescan(); err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	repos := s.Repos()
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo after dedup, got %d", len(repos))
	}
	wantPath := filepath.Join(root1, "app")
	if repos[0].Path != wantPath {
		t.Errorf("first root should win: got path %q, want %q", repos[0].Path, wantPath)
	}
}

func TestScanWorktreeGitdirFile(t *testing.T) {
	root := t.TempDir()
	// Main repo with origin in its config.
	main := filepath.Join(root, "main")
	writeRepoConfig(t, main, "git@github.com:org/main.git")
	// Linked worktree: .git file -> gitdir, gitdir/commondir -> main .git.
	wt := filepath.Join(root, "wt")
	gitdir := filepath.Join(main, ".git", "worktrees", "wt")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("../.."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origin, err := readOrigin(wt)
	if err != nil {
		t.Fatalf("readOrigin(worktree): %v", err)
	}
	if origin != "git@github.com:org/main.git" {
		t.Errorf("worktree origin = %q, want git@github.com:org/main.git", origin)
	}
}

func TestScanSubmoduleGitdirFile(t *testing.T) {
	root := t.TempDir()
	// Submodule: .git file -> gitdir that holds its own config (no commondir).
	sub := filepath.Join(root, "sub")
	gitdir := filepath.Join(root, "main", ".git", "modules", "sub")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[remote \"origin\"]\n\turl = https://gitlab.com/group/sub.git\n"
	if err := os.WriteFile(filepath.Join(gitdir, "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origin, err := readOrigin(sub)
	if err != nil {
		t.Fatalf("readOrigin(submodule): %v", err)
	}
	if origin != "https://gitlab.com/group/sub.git" {
		t.Errorf("submodule origin = %q", origin)
	}
}

func TestReadOriginRelativeGitdir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	gitdir := filepath.Join(root, "main", ".git", "modules", "sub")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[remote \"origin\"]\n\turl = git@github.com:org/sub.git\n"
	if err := os.WriteFile(filepath.Join(gitdir, "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	// Relative gitdir path, as git writes for submodules.
	rel, err := filepath.Rel(sub, gitdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: "+rel+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origin, err := readOrigin(sub)
	if err != nil {
		t.Fatalf("readOrigin: %v", err)
	}
	if origin != "git@github.com:org/sub.git" {
		t.Errorf("origin = %q", origin)
	}
}

func TestParseINIIgnoresCommentsAndCase(t *testing.T) {
	data := "# comment\n; another\n[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\tURL = git@github.com:org/app.git\n[remote \"upstream\"]\n\turl = x\n"
	cfg := parseINI(data)
	if cfg[`remote "origin"`]["url"] != "git@github.com:org/app.git" {
		t.Errorf("origin url not parsed (keys must be lowercased): %v", cfg)
	}
	if cfg[`remote "upstream"`]["url"] != "x" {
		t.Errorf("upstream not parsed: %v", cfg)
	}
	if _, ok := cfg["core"]; !ok {
		t.Errorf("core section missing: %v", cfg)
	}
}

func keys(m map[string]Repo) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
