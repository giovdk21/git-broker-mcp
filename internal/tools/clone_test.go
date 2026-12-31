package tools

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/config"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// newCloneDeps builds a Deps over a scan root with one REAL repo that has
// commits (branch main, no origin — clone must work without one), a data
// plane, and the host identity set.
func newCloneDeps(t *testing.T) (*Deps, *dpEnv, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "local", "app")
	initRepo(t, dir, "") // real repo, branch main, one commit, no origin
	d := newScannedDeps(t, root, []acl.TokenConfig{
		{ID: "writer", Repos: map[string]string{"no-remote/local/app": "read+commit"}},
		{ID: "reader", Repos: map[string]string{"no-remote/local/app": "read"}},
	})
	dp := newDPEnv(t, d.Audit, "writer", "reader")
	d.DataPlane = dp.store
	d.AuthorName = "Test Broker"
	d.AuthorEmail = "broker@host.local"
	return d, dp, dir
}

// TestCloneRepoHappyPath runs the full clone loop: export, download,
// extract, initialize a client repo, and verify the client tree hash equals
// the host's head_tree_sha — the exact verification the harness contract
// prescribes.
func TestCloneRepoHappyPath(t *testing.T) {
	d, dp, dir := newCloneDeps(t)
	// Add an executable file so mode preservation is exercised end-to-end
	// (on Windows both sides degrade identically per git's platform
	// semantics, so the tree hashes still match).
	execPath := filepath.Join(dir, "run.sh")
	writeFile(t, dir, "run.sh", "#!/bin/sh\n")
	if err := os.Chmod(execPath, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "add", "run.sh")
	gitOut(t, dir, "commit", "-m", "add run.sh")
	hostHead := gitOut(t, dir, "rev-parse", "HEAD")
	hostTree := gitOut(t, dir, "rev-parse", "HEAD^{tree}")

	// Branch omitted → the host default branch (main) is exported.
	out, err := callTool(t, cloneRepo(d, "reader"), CloneRepoInput{repoInput: repoInput{Repo: "no-remote/local/app"}})
	if err != nil {
		t.Fatalf("clone_repo: %v", err)
	}
	if out.Branch != "main" || out.HeadSHA != hostHead || out.HeadTreeSHA != hostTree {
		t.Errorf("out = %+v, want branch main, head %s, tree %s", out, hostHead, hostTree)
	}
	if out.Download == nil {
		t.Fatal("no download instruction")
	}

	// Download and verify the declared digest.
	status, body, _ := dp.get(t, "reader", out.Download.URL)
	if status != 200 {
		t.Fatalf("download status = %d", status)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != out.Download.SHA256 {
		t.Errorf("downloaded sha256 mismatch")
	}
	if int64(len(body)) != out.Download.Size {
		t.Errorf("downloaded size = %d, declared %d", len(body), out.Download.Size)
	}

	// Extract with the same hardened extractor bootstrap_import uses.
	archivePath := filepath.Join(t.TempDir(), "clone.tar.gz")
	if err := os.WriteFile(archivePath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	extractDir := filepath.Join(t.TempDir(), "extract")
	if _, err := extractArchive(archivePath, extractDir, 1<<20, 1<<20, 100000); err != nil {
		t.Fatalf("extract downloaded archive: %v", err)
	}

	// Initialize the client repo the way the harness contract prescribes
	// and verify the tree hash matches the host's.
	client := filepath.Join(t.TempDir(), "client")
	if err := os.MkdirAll(client, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, client, "init", "-b", "main")
	gitOut(t, client, "--work-tree="+extractDir, "add", "-f", "-A")
	clientTree := gitOut(t, client, "write-tree")
	if clientTree != out.HeadTreeSHA {
		t.Errorf("client tree = %s, host head_tree_sha = %s — clone content mismatch", clientTree, out.HeadTreeSHA)
	}
}

// TestCloneRepoEmptyRepo checks a repo without commits gets a clear error.
func TestCloneRepoEmptyRepo(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "local", "empty")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "init", "-b", "main") // unborn, no commits
	d := newScannedDeps(t, root, []acl.TokenConfig{
		{ID: "reader", Repos: map[string]string{"no-remote/local/empty": "read"}},
	})
	dp := newDPEnv(t, d.Audit, "reader")
	d.DataPlane = dp.store

	_, err := callTool(t, cloneRepo(d, "reader"), CloneRepoInput{repoInput: repoInput{Repo: "no-remote/local/empty"}})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeNotFound {
		t.Fatalf("err = %v, want not_found for empty repo", err)
	}
}

// TestCloneRepoBranch checks exporting a specific non-default branch.
func TestCloneRepoBranch(t *testing.T) {
	d, dp, dir := newCloneDeps(t)
	gitOut(t, dir, "checkout", "-q", "-b", "feature")
	writeFile(t, dir, "feature.txt", "feature work\n")
	gitOut(t, dir, "add", "feature.txt")
	gitOut(t, dir, "commit", "-m", "feature work")
	featureTree := gitOut(t, dir, "rev-parse", "HEAD^{tree}")
	gitOut(t, dir, "checkout", "-q", "main")

	out, err := callTool(t, cloneRepo(d, "reader"), CloneRepoInput{
		repoInput: repoInput{Repo: "no-remote/local/app"},
		Branch:    "feature",
	})
	if err != nil {
		t.Fatalf("clone_repo: %v", err)
	}
	if out.Branch != "feature" || out.HeadTreeSHA != featureTree {
		t.Errorf("out = %+v, want feature branch tree %s", out, featureTree)
	}
	status, body, _ := dp.get(t, "reader", out.Download.URL)
	if status != 200 {
		t.Fatalf("feature download status = %d", status)
	}
	// The body is gzip-compressed: extract it and check the content.
	archivePath := filepath.Join(t.TempDir(), "feature.tar.gz")
	if err := os.WriteFile(archivePath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	extractDir := filepath.Join(t.TempDir(), "extract")
	if _, err := extractArchive(archivePath, extractDir, 1<<20, 1<<20, 100000); err != nil {
		t.Fatalf("extract feature archive: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(extractDir, "feature.txt")); err != nil || string(data) != "feature work\n" {
		t.Errorf("feature.txt = %q, %v", data, err)
	}
}

// TestCloneRepoCap checks the shared compressed cap: an incompressible
// archive over archive.upload_max_mb is refused with too_large.
func TestCloneRepoCap(t *testing.T) {
	d, _, dir := newCloneDeps(t)
	d.Archive = config.ArchiveConfig{UploadMaxMB: 1}

	// 2 MiB of random data compresses poorly, so the tar.gz exceeds 1 MiB.
	big := make([]byte, 2<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "add", "big.bin")
	gitOut(t, dir, "commit", "-m", "big file")

	_, err := callTool(t, cloneRepo(d, "reader"), CloneRepoInput{repoInput: repoInput{Repo: "no-remote/local/app"}})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeTooLarge {
		t.Fatalf("err = %v, want too_large over the compressed cap", err)
	}
}
