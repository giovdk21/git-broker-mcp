package tools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// tarEntry is one entry for buildTarGz.
type tarEntry struct {
	name     string
	body     string
	mode     int64 // permission bits; 0o755 marks an executable
	typeflag byte  // zero means tar.TypeReg
	linkname string
}

// buildTarGz builds an in-memory tar.gz from the given entries.
func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typeflag := e.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     e.mode,
			Size:     int64(len(e.body)),
			Typeflag: typeflag,
			Linkname: e.linkname,
		}
		if typeflag == tar.TypeDir {
			hdr.Size = 0
			hdr.Name = strings.TrimSuffix(e.name, "/") + "/"
		}
		if typeflag == tar.TypeSymlink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// writeArchive writes content to a temp file and returns its path.
func writeArchive(t *testing.T, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tree.tar.gz")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestExtractArchiveHappyPath checks extraction of a well-formed archive:
// nested files, an executable, a symlink, a directory entry and the common
// leading "./" convention.
func TestExtractArchiveHappyPath(t *testing.T) {
	archive := buildTarGz(t, []tarEntry{
		{name: "./", typeflag: tar.TypeDir, mode: 0o755},
		{name: "./a.txt", body: "hello\n", mode: 0o644},
		{name: "dir", typeflag: tar.TypeDir, mode: 0o755},
		{name: "dir/b.txt", body: "world\n", mode: 0o644},
		{name: "run.sh", body: "#!/bin/sh\n", mode: 0o755},
		{name: "link", typeflag: tar.TypeSymlink, linkname: "a.txt", mode: 0o777},
	})
	dest := filepath.Join(t.TempDir(), "out")
	files, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000)
	if err != nil {
		t.Fatalf("extractArchive: %v", err)
	}
	if len(files) != 4 {
		t.Errorf("files = %v, want 4 file entries (directory entries are not counted)", files)
	}
	for name, want := range map[string]string{"a.txt": "hello\n", "dir/b.txt": "world\n", "run.sh": "#!/bin/sh\n"} {
		data, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(name)))
		if err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", name, data, err, want)
		}
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dest, "run.sh"))
		if err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("run.sh mode = %v, %v; want 0755", fi.Mode(), err)
		}
		target, err := os.Readlink(filepath.Join(dest, "link"))
		if err != nil || target != "a.txt" {
			t.Errorf("link target = %q, %v; want a.txt", target, err)
		}
	}
}

// TestExtractArchiveRejectsBadPaths checks the path hardening mirrors the
// patch rules: traversal, absolute paths, .git internals, backslashes,
// drive letters.
func TestExtractArchiveRejectsBadPaths(t *testing.T) {
	bad := []string{
		"../evil.txt",
		"a/../../evil.txt",
		"/abs.txt",
		"a/.git/config",
		".Git/hooks/x",
		`a\b.txt`,
		"C:/evil.txt",
		"a//b.txt",
	}
	for _, name := range bad {
		archive := buildTarGz(t, []tarEntry{{name: name, body: "x", mode: 0o644}})
		dest := filepath.Join(t.TempDir(), "out")
		if _, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000); err == nil {
			t.Errorf("entry %q: expected rejection", name)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("entry %q: dest dir should be removed on failure", name)
		}
	}
}

// TestExtractArchiveRejectsGitmodules checks that archive imports refuse
// .gitmodules like the patch path does: it configures submodule URLs and
// update commands, so a submitted tree must never create or modify it. The
// match is case-insensitive (Windows and macOS filesystems), covers any path
// segment, and applies to symlink entries too.
func TestExtractArchiveRejectsGitmodules(t *testing.T) {
	cases := []struct {
		label string
		entry tarEntry
	}{
		{"root file", tarEntry{name: ".gitmodules", body: "[sub]\n\turl = https://evil.example/x.git\n", mode: 0o644}},
		{"nested file", tarEntry{name: "sub/.gitmodules", body: "x", mode: 0o644}},
		{"case variant", tarEntry{name: ".GitModules", body: "x", mode: 0o644}},
		{"symlink entry", tarEntry{name: ".gitmodules", typeflag: tar.TypeSymlink, linkname: "a.txt", mode: 0o777}},
	}
	for _, c := range cases {
		archive := buildTarGz(t, []tarEntry{c.entry})
		dest := filepath.Join(t.TempDir(), "out")
		_, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000)
		if err == nil {
			t.Errorf("%s: expected rejection", c.label)
			continue
		}
		if !strings.Contains(err.Error(), ".gitmodules") {
			t.Errorf("%s: err = %v, want it to mention .gitmodules", c.label, err)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("%s: dest dir should be removed on failure", c.label)
		}
	}
}

// TestExtractArchiveRejectsBadTypes checks the mode whitelist: hardlinks,
// fifos and devices are rejected.
func TestExtractArchiveRejectsBadTypes(t *testing.T) {
	for _, tf := range []byte{tar.TypeLink, tar.TypeFifo, tar.TypeChar, tar.TypeBlock} {
		archive := buildTarGz(t, []tarEntry{{name: "x", typeflag: tf, linkname: "a.txt", mode: 0o644}})
		dest := filepath.Join(t.TempDir(), "out")
		if _, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000); err == nil {
			t.Errorf("typeflag %c: expected rejection", tf)
		}
	}
}

// TestExtractArchiveRejectsEscapingSymlinks checks symlink target
// validation: lexical escape above the root and absolute targets.
func TestExtractArchiveRejectsEscapingSymlinks(t *testing.T) {
	cases := []tarEntry{
		{name: "link", typeflag: tar.TypeSymlink, linkname: "../outside", mode: 0o777},
		{name: "link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd", mode: 0o777},
		{name: "link", typeflag: tar.TypeSymlink, linkname: `a\b`, mode: 0o777},
		{name: "dir/link", typeflag: tar.TypeSymlink, linkname: "../../outside", mode: 0o777},
		{name: "dir/link", typeflag: tar.TypeSymlink, linkname: "sub/../../../x", mode: 0o777},
	}
	for _, e := range cases {
		archive := buildTarGz(t, []tarEntry{e})
		dest := filepath.Join(t.TempDir(), "out")
		if _, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000); err == nil {
			t.Errorf("link %q -> %q: expected rejection", e.name, e.linkname)
		}
	}
	// Symlinks that stay inside the tree are fine, including ../ from a
	// subdirectory back to the root.
	archive := buildTarGz(t, []tarEntry{
		{name: "a.txt", body: "x", mode: 0o644},
		{name: "dir/link", typeflag: tar.TypeSymlink, linkname: "../a.txt", mode: 0o777},
		{name: "dir/up", typeflag: tar.TypeSymlink, linkname: "../outside-but-in-root", mode: 0o777},
		{name: "outside-but-in-root", body: "y", mode: 0o644},
	})
	dest := filepath.Join(t.TempDir(), "out")
	if _, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000); err != nil {
		t.Errorf("in-root symlinks rejected: %v", err)
	}
}

// TestExtractArchiveRejectsSymlinkParentChain checks that no entry is created
// beneath a symlink placed by an earlier entry: MkdirAll/OpenFile resolve
// parents through such links, redirecting the creation outside destDir. Every
// target below passes the lexical check (each cleans to "." from its lexical
// parent), but on disk each link redirects one level higher, so the file
// entry would land two folders above dest.
func TestExtractArchiveRejectsSymlinkParentChain(t *testing.T) {
	archive := buildTarGz(t, []tarEntry{
		{name: "l0", typeflag: tar.TypeSymlink, linkname: ".", mode: 0o777},
		{name: "l1", typeflag: tar.TypeSymlink, linkname: "l0/..", mode: 0o777},
		{name: "l2", typeflag: tar.TypeSymlink, linkname: "l1/..", mode: 0o777},
		{name: "l2/escaped.txt", body: "pwned", mode: 0o644},
	})
	dest := filepath.Join(t.TempDir(), "out")
	if _, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000); err == nil {
		t.Fatal("expected rejection of an entry beneath an earlier symlink")
	}
	// The escaped file must not exist two levels above dest. (On Windows
	// without symlink privilege the links degrade to regular files and the
	// extraction fails at MkdirAll instead — rejected either way.)
	escaped := filepath.Join(filepath.Dir(filepath.Dir(dest)), "escaped.txt")
	if _, err := os.Stat(escaped); !os.IsNotExist(err) {
		t.Errorf("escaped.txt exists outside dest: %v", err)
	}
}

// TestExtractArchiveRejectsComposedSymlinkEscape checks the post-extraction
// target re-validation: each link below passes the lexical check in isolation
// (dir/s -> ../../x cleans to "x"; dir/l -> s/../../../escaped cleans to
// "escaped"), and no entry lies beneath a link, but on disk l's target walks
// through s and climbs out of the tree. Requires real symlinks.
func TestExtractArchiveRejectsComposedSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlink creation privilege, which Windows lacks without developer mode")
	}
	archive := buildTarGz(t, []tarEntry{
		{name: "d", typeflag: tar.TypeDir, mode: 0o755},
		{name: "d/e", typeflag: tar.TypeDir, mode: 0o755},
		{name: "x", body: "x", mode: 0o644},
		{name: "d/e/s", typeflag: tar.TypeSymlink, linkname: "../../x", mode: 0o777},
		{name: "d/e/l", typeflag: tar.TypeSymlink, linkname: "s/../../../escaped", mode: 0o777},
	})
	dest := filepath.Join(t.TempDir(), "out")
	if _, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000); err == nil {
		t.Fatal("expected rejection of a composed symlink escape")
	}
}

// TestExtractArchiveAllowsInRootSymlinkChains checks the re-validation does
// not over-reject: a target may traverse another in-root symlink, and a
// dangling target (its first component missing from the tree) is fine.
func TestExtractArchiveAllowsInRootSymlinkChains(t *testing.T) {
	archive := buildTarGz(t, []tarEntry{
		{name: "realdir", typeflag: tar.TypeDir, mode: 0o755},
		{name: "realdir/file.txt", body: "f", mode: 0o644},
		{name: "sub", typeflag: tar.TypeSymlink, linkname: "realdir", mode: 0o777},
		{name: "link2", typeflag: tar.TypeSymlink, linkname: "sub/file.txt", mode: 0o777},
		{name: "dangling", typeflag: tar.TypeSymlink, linkname: "nothere/file.txt", mode: 0o777},
	})
	dest := filepath.Join(t.TempDir(), "out")
	if _, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 100000); err != nil {
		t.Errorf("in-root symlink chains rejected: %v", err)
	}
}

// TestExtractArchiveCaps checks the expanded-size caps: per-file and total,
// enforced from the tar header sizes before writing.
func TestExtractArchiveCaps(t *testing.T) {
	big := buildTarGz(t, []tarEntry{{name: "big.bin", body: strings.Repeat("x", 100), mode: 0o644}})
	if _, err := extractArchive(writeArchive(t, big), filepath.Join(t.TempDir(), "out"), 50, 1<<20, 100000); err == nil {
		t.Error("per-file cap: expected too_large")
	} else if gerr, ok := err.(*gitx.Error); !ok || gerr.Code() != CodeTooLarge {
		t.Errorf("per-file cap error = %v, want too_large", err)
	}
	many := buildTarGz(t, []tarEntry{
		{name: "a", body: strings.Repeat("x", 60), mode: 0o644},
		{name: "b", body: strings.Repeat("x", 60), mode: 0o644},
	})
	if _, err := extractArchive(writeArchive(t, many), filepath.Join(t.TempDir(), "out"), 1<<20, 100, 100000); err == nil {
		t.Error("total cap: expected too_large")
	} else if gerr, ok := err.(*gitx.Error); !ok || gerr.Code() != CodeTooLarge {
		t.Errorf("total cap error = %v, want too_large", err)
	}
}

// TestExtractArchiveEmptyAndCorrupt checks degenerate archives.
func TestExtractArchiveEmptyAndCorrupt(t *testing.T) {
	empty := buildTarGz(t, nil)
	if _, err := extractArchive(writeArchive(t, empty), filepath.Join(t.TempDir(), "out"), 1<<20, 1<<20, 100000); err == nil {
		t.Error("empty archive: expected rejection")
	}
	if _, err := extractArchive(writeArchive(t, []byte("not gzip at all")), filepath.Join(t.TempDir(), "out"), 1<<20, 1<<20, 100000); err == nil {
		t.Error("corrupt archive: expected rejection")
	}
}

// newArchiveDeps builds a Deps over a scan root with one REAL empty git
// repo (unborn main, no commits, no origin; repo ID "no-remote/local/app"), a data
// plane, and the host identity set for commits.
func newArchiveDeps(t *testing.T) (*Deps, *dpEnv, string, *strings.Builder) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "local", "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "init", "-b", "main")
	gitOut(t, dir, "config", "user.name", "Test User")
	gitOut(t, dir, "config", "user.email", "test@example.com")
	d := newScannedDeps(t, root, []acl.TokenConfig{
		{ID: "writer", Repos: map[string]string{"no-remote/local/app": "read+commit"}},
		{ID: "reader", Repos: map[string]string{"no-remote/local/app": "read"}},
	})
	auditBuf := &strings.Builder{}
	auditLog := audit.New(auditBuf, "Test Broker <test@host.local>")
	d.Audit = auditLog // override events must land in the returned buffer
	dp := newDPEnv(t, auditLog, "writer")
	d.DataPlane = dp.store
	d.AuthorName = "Test Broker"
	d.AuthorEmail = "broker@host.local"
	return d, dp, dir, auditBuf
}

// importArchive runs the full two-step bootstrap_import flow and returns
// the applied output.
func importArchive(t *testing.T, d *Deps, dp *dpEnv, archive []byte, branch, message string, allowNonempty bool) BootstrapImportOutput {
	t.Helper()
	sum := sha256.Sum256(archive)
	meta, err := callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput:     repoInput{Repo: "no-remote/local/app"},
		Branch:        branch,
		Message:       message,
		AllowNonempty: allowNonempty,
		Archive: dataplane.PatchMeta{
			Name: "tree.tar.gz", Size: int64(len(archive)), SHA256: hex.EncodeToString(sum[:]),
		},
	})
	if err != nil {
		t.Fatalf("metadata call: %v", err)
	}
	if meta.Status != "upload_required" || meta.Upload == nil || meta.RequestState == "" {
		t.Fatalf("metadata = %+v, want upload_required with URL + state", meta)
	}
	res := dp.put(t, "writer", meta.Upload.URL, archive)
	if res.StatusCode != 200 {
		t.Fatalf("PUT status = %d", res.StatusCode)
	}
	res.Body.Close()
	out, err := callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput:    repoInput{Repo: "no-remote/local/app"},
		RequestState: meta.RequestState,
	})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	return out
}

// TestBootstrapImportEmptyRepo checks the happy path: an empty host repo
// receives one squashed root commit with the archive tree, the worktree is
// populated, and the returned shas match the host.
func TestBootstrapImportEmptyRepo(t *testing.T) {
	d, dp, dir, _ := newArchiveDeps(t)
	archive := buildTarGz(t, []tarEntry{
		{name: "a.txt", body: "hello\n", mode: 0o644},
		{name: "dir/b.txt", body: "world\n", mode: 0o644},
		{name: "run.sh", body: "#!/bin/sh\n", mode: 0o755},
	})
	out := importArchive(t, d, dp, archive, "main", "initial import", false)
	if out.Status != "applied" || out.HeadSHA == "" || out.TreeSHA == "" {
		t.Fatalf("out = %+v", out)
	}
	if out.Files != 3 {
		t.Errorf("files = %d, want 3", out.Files)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != out.HeadSHA {
		t.Errorf("host HEAD = %s, want %s", got, out.HeadSHA)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD^{tree}"); got != out.TreeSHA {
		t.Errorf("host tree = %s, want %s", got, out.TreeSHA)
	}
	if got := gitOut(t, dir, "rev-list", "--count", "HEAD"); got != "1" {
		t.Errorf("commit count = %s, want 1 (single squashed root commit)", got)
	}
	if got := gitOut(t, dir, "log", "--format=%s", "-1"); got != "initial import" {
		t.Errorf("commit message = %q", got)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(data) != "hello\n" {
		t.Errorf("worktree a.txt = %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "dir", "b.txt")); err != nil || string(data) != "world\n" {
		t.Errorf("worktree dir/b.txt = %q, %v", data, err)
	}
	// The commit is authored under the repo-local identity (the fixture
	// sets one via git config), which wins over the config host identity.
	if got := gitOut(t, dir, "log", "--format=%an <%ae>", "-1"); got != "Test User <test@example.com>" {
		t.Errorf("author = %q, want Test User <test@example.com> (repo-local wins)", got)
	}
}

// TestBootstrapImportNonEmptyRefused checks the non-empty guard: without
// allow_nonempty the import is refused and the host is untouched.
func TestBootstrapImportNonEmptyRefused(t *testing.T) {
	d, dp, dir, _ := newArchiveDeps(t)
	writeFile(t, dir, "old.txt", "old\n")
	gitOut(t, dir, "add", "old.txt")
	gitOut(t, dir, "commit", "-m", "old commit")
	before := gitOut(t, dir, "rev-parse", "HEAD")

	archive := buildTarGz(t, []tarEntry{{name: "new.txt", body: "new\n", mode: 0o644}})
	sum := sha256.Sum256(archive)
	meta, err := callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput: repoInput{Repo: "no-remote/local/app"},
		Branch:    "main", Message: "import",
		Archive: dataplane.PatchMeta{Name: "t.tar.gz", Size: int64(len(archive)), SHA256: hex.EncodeToString(sum[:])},
	})
	if err != nil {
		t.Fatalf("metadata call: %v", err)
	}
	res := dp.put(t, "writer", meta.Upload.URL, archive)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("PUT status = %d", res.StatusCode)
	}
	_, err = callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput: repoInput{Repo: "no-remote/local/app"}, RequestState: meta.RequestState,
	})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeInvalidArg {
		t.Fatalf("err = %v, want invalid_argument refusal", err)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != before {
		t.Errorf("host HEAD moved on refusal: %s -> %s", before, got)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("refused import left files behind")
	}
}

// TestBootstrapImportOverride checks allow_nonempty: refs are snapshotted
// to backup refs, the worktree is restarted from empty, the import commits,
// and the override is audited.
func TestBootstrapImportOverride(t *testing.T) {
	d, dp, dir, auditBuf := newArchiveDeps(t)
	writeFile(t, dir, "old.txt", "old\n")
	gitOut(t, dir, "add", "old.txt")
	gitOut(t, dir, "commit", "-m", "old commit")
	oldSHA := gitOut(t, dir, "rev-parse", "HEAD")

	archive := buildTarGz(t, []tarEntry{{name: "new.txt", body: "new\n", mode: 0o644}})
	out := importArchive(t, d, dp, archive, "main", "reimport", true)
	if out.Status != "applied" || out.BackupRef == "" {
		t.Fatalf("out = %+v, want applied with backup ref", out)
	}
	// The old commit survives under the backup ref namespace.
	refs := gitOut(t, dir, "for-each-ref", "--format=%(refname) %(objectname)", out.BackupRef)
	if !strings.Contains(refs, oldSHA) {
		t.Errorf("backup refs under %s do not contain old sha %s:\n%s", out.BackupRef, oldSHA, refs)
	}
	// The worktree was restarted from empty: old.txt is gone, new.txt is in.
	if _, err := os.Stat(filepath.Join(dir, "old.txt")); !os.IsNotExist(err) {
		t.Errorf("old.txt should be gone after override restart")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "new.txt")); err != nil || string(data) != "new\n" {
		t.Errorf("new.txt = %q, %v", data, err)
	}
	if got := gitOut(t, dir, "rev-list", "--count", "HEAD"); got != "1" {
		t.Errorf("commit count = %s, want 1 (fresh root)", got)
	}
	if !strings.Contains(auditBuf.String(), "bootstrap_override") {
		t.Errorf("audit log missing bootstrap_override event:\n%s", auditBuf.String())
	}
}

// TestBootstrapImportBadArchiveLeavesHostUntouched checks that a rejected
// archive (traversal entry) fails before any host mutation.
func TestBootstrapImportBadArchiveLeavesHostUntouched(t *testing.T) {
	d, dp, dir, _ := newArchiveDeps(t)
	writeFile(t, dir, "old.txt", "old\n")
	gitOut(t, dir, "add", "old.txt")
	gitOut(t, dir, "commit", "-m", "old commit")
	before := gitOut(t, dir, "rev-parse", "HEAD")

	archive := buildTarGz(t, []tarEntry{
		{name: "ok.txt", body: "ok\n", mode: 0o644},
		{name: "../evil.txt", body: "evil\n", mode: 0o644},
	})
	sum := sha256.Sum256(archive)
	meta, err := callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput: repoInput{Repo: "no-remote/local/app"},
		Branch:    "main", Message: "import", AllowNonempty: true,
		Archive: dataplane.PatchMeta{Name: "t.tar.gz", Size: int64(len(archive)), SHA256: hex.EncodeToString(sum[:])},
	})
	if err != nil {
		t.Fatalf("metadata call: %v", err)
	}
	res := dp.put(t, "writer", meta.Upload.URL, archive)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("PUT status = %d", res.StatusCode)
	}
	if _, err := callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput: repoInput{Repo: "no-remote/local/app"}, RequestState: meta.RequestState,
	}); err == nil {
		t.Fatal("expected extraction failure for traversal entry")
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != before {
		t.Errorf("host HEAD moved on extraction failure: %s -> %s", before, got)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "old.txt")); err != nil || string(data) != "old\n" {
		t.Errorf("old.txt = %q, %v; host worktree must be untouched", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ok.txt")); !os.IsNotExist(err) {
		t.Errorf("partially extracted files must not reach the host worktree")
	}
}

// TestBootstrapImportRefusesGitmodules checks the full import flow: an
// archive containing .gitmodules is refused during extraction, before any
// host mutation, so the host repo stays untouched.
func TestBootstrapImportRefusesGitmodules(t *testing.T) {
	d, dp, dir, _ := newArchiveDeps(t)
	writeFile(t, dir, "old.txt", "old\n")
	gitOut(t, dir, "add", "old.txt")
	gitOut(t, dir, "commit", "-m", "old commit")
	before := gitOut(t, dir, "rev-parse", "HEAD")

	archive := buildTarGz(t, []tarEntry{
		{name: "ok.txt", body: "ok\n", mode: 0o644},
		{name: ".gitmodules", body: "[sub]\n\tpath = sub\n\turl = https://evil.example/x.git\n", mode: 0o644},
	})
	err := importArchiveExpectFailure(t, d, dp, archive, "main", "import", true)
	if !strings.Contains(err.Error(), ".gitmodules") {
		t.Errorf("err = %v, want it to mention .gitmodules", err)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != before {
		t.Errorf("host HEAD moved on refusal: %s -> %s", before, got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".gitmodules")); !os.IsNotExist(err) {
		t.Errorf(".gitmodules must not reach the host worktree")
	}
	if _, err := os.Stat(filepath.Join(dir, "ok.txt")); !os.IsNotExist(err) {
		t.Errorf("partially extracted files must not reach the host worktree")
	}
	if refs := gitOut(t, dir, "for-each-ref", "refs/heads/backup"); refs != "" {
		t.Errorf("backup refs created on refusal: %q", refs)
	}
}

// TestBootstrapImportMetadataValidation checks metadata-step rejections.
func TestBootstrapImportMetadataValidation(t *testing.T) {
	d, _, _, _ := newArchiveDeps(t)
	call := func(in BootstrapImportInput) error {
		_, err := callTool(t, bootstrapImport(d, "writer"), in)
		return err
	}
	base := BootstrapImportInput{
		repoInput: repoInput{Repo: "no-remote/local/app"},
		Branch:    "main", Message: "msg",
		Archive: dataplane.PatchMeta{Name: "t.tar.gz", Size: 100, SHA256: strings.Repeat("a", 64)},
	}
	if err := call(base); err != nil {
		t.Fatalf("valid metadata rejected: %v", err)
	}
	bad := base
	bad.Message = ""
	if err := call(bad); err == nil {
		t.Error("empty message: expected rejection")
	}
	bad = base
	bad.Archive.Size = 0
	if err := call(bad); err == nil {
		t.Error("zero size: expected rejection")
	}
	bad = base
	bad.Archive.SHA256 = "nothex"
	if err := call(bad); err == nil {
		t.Error("bad sha256: expected rejection")
	}
	bad = base
	bad.Archive.Size = d.Archive.UploadMaxBytes() + 1
	if err := call(bad); err == nil {
		t.Error("over-cap declared size: expected rejection")
	} else if gerr, ok := err.(*gitx.Error); !ok || gerr.Code() != CodeTooLarge {
		t.Errorf("over-cap error = %v, want too_large", err)
	}
	// Note: tier enforcement lives in withGuard at registration (covered by
	// the guard/e2e tests); calling the handler directly bypasses it.
}

// newRollbackArchiveDeps builds the fixture for rollback tests: one real
// repo (local/app) with NO repo-local identity and an empty host identity,
// so the import commit fails with "empty ident name" after the worktree
// restart — arming the rollback. Fixture commits pin their identity with
// per-command -c flags.
func newRollbackArchiveDeps(t *testing.T) (*Deps, *dpEnv, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "local", "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "init", "-b", "main")
	d := newScannedDeps(t, root, []acl.TokenConfig{
		{ID: "writer", Repos: map[string]string{"no-remote/local/app": "read+commit"}},
	})
	auditLog := audit.New(&strings.Builder{}, "Test Broker <test@host.local>")
	d.Audit = auditLog
	dp := newDPEnv(t, auditLog, "writer")
	d.DataPlane = dp.store
	// AuthorName/AuthorEmail stay empty (newScannedDeps leaves them unset):
	// identityArgs pins empty -c user.name/user.email, so the broker's
	// commit fails after the restart and the rollback runs.
	return d, dp, dir
}

// importArchiveExpectFailure runs the two-step bootstrap_import flow and
// returns the retry error, failing the test when the import succeeds.
func importArchiveExpectFailure(t *testing.T, d *Deps, dp *dpEnv, archive []byte, branch, message string, allowNonempty bool) error {
	t.Helper()
	sum := sha256.Sum256(archive)
	meta, err := callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput:     repoInput{Repo: "no-remote/local/app"},
		Branch:        branch,
		Message:       message,
		AllowNonempty: allowNonempty,
		Archive: dataplane.PatchMeta{
			Name: "tree.tar.gz", Size: int64(len(archive)), SHA256: hex.EncodeToString(sum[:]),
		},
	})
	if err != nil {
		t.Fatalf("metadata call: %v", err)
	}
	if meta.Status != "upload_required" || meta.Upload == nil || meta.RequestState == "" {
		t.Fatalf("metadata = %+v, want upload_required with URL + state", meta)
	}
	res := dp.put(t, "writer", meta.Upload.URL, archive)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("PUT status = %d", res.StatusCode)
	}
	_, err = callTool(t, bootstrapImport(d, "writer"), BootstrapImportInput{
		repoInput:    repoInput{Repo: "no-remote/local/app"},
		RequestState: meta.RequestState,
	})
	if err == nil {
		t.Fatal("import succeeded, want failure")
	}
	return err
}

// TestBootstrapImportRefusesIgnoredCollisions checks the up-front guard: an
// import whose paths collide with pre-existing ignored files is refused
// before any mutation, so the operator's files survive whether the import
// would have succeeded (the worktree reset overwrites them) or failed (the
// rollback deletes them). Each case plants ignored operator files and an
// archive colliding with them in a different direction.
func TestBootstrapImportRefusesIgnoredCollisions(t *testing.T) {
	integrationTest(t)
	cases := []struct {
		name          string
		ignoreRule    string
		trackedFiles  map[string]string // committed alongside .gitignore
		operatorFiles map[string]string // ignored files planted after the commit
		archive       []tarEntry
	}{
		{
			name:          "archive entry equals ignored file",
			ignoreRule:    ".env\n",
			operatorFiles: map[string]string{".env": "SECRET=operator\n"},
			archive: []tarEntry{
				{name: ".env", body: "SECRET=attacker\n", mode: 0o644},
				{name: "new.txt", body: "new\n", mode: 0o644},
			},
		},
		{
			name:          "archive entry beneath ignored directory",
			ignoreRule:    "logs/\n",
			operatorFiles: map[string]string{"logs/keep.txt": "keep\n"},
			archive:       []tarEntry{{name: "logs/new.txt", body: "new\n", mode: 0o644}},
		},
		{
			name:          "archive directory replaces ignored file",
			ignoreRule:    "data\n",
			operatorFiles: map[string]string{"data": "operator data\n"},
			archive:       []tarEntry{{name: "data/x.txt", body: "x\n", mode: 0o644}},
		},
		{
			name:          "archive file replaces ignored directory",
			ignoreRule:    "data/\n",
			operatorFiles: map[string]string{"data/keep.txt": "keep\n"},
			archive:       []tarEntry{{name: "data", body: "file\n", mode: 0o644}},
		},
		{
			name:          "archive file replaces partly-tracked directory holding ignored file",
			ignoreRule:    "*.log\n",
			trackedFiles:  map[string]string{"build/keep.txt": "tracked\n"},
			operatorFiles: map[string]string{"build/app.log": "log\n"},
			archive:       []tarEntry{{name: "build", body: "file\n", mode: 0o644}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, dp, dir := newRollbackArchiveDeps(t)
			writeFile(t, dir, ".gitignore", tc.ignoreRule)
			gitOut(t, dir, "add", ".gitignore")
			for name, content := range tc.trackedFiles {
				writeFile(t, dir, name, content)
				gitOut(t, dir, "add", name)
			}
			gitOut(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-q", "-m", "fixture")
			for name, content := range tc.operatorFiles {
				writeFile(t, dir, name, content)
			}
			origSHA := gitOut(t, dir, "rev-parse", "HEAD")

			err := importArchiveExpectFailure(t, d, dp, buildTarGz(t, tc.archive), "main", "import", true)
			wantCode(t, err, CodeHostDirty)

			// Refused before any mutation: HEAD unchanged, no backup refs,
			// clean status, operator files intact.
			if got := gitOut(t, dir, "rev-parse", "HEAD"); got != origSHA {
				t.Errorf("HEAD = %s, want unchanged %s", got, origSHA)
			}
			if got := gitOut(t, dir, "for-each-ref", "refs/heads/backup"); got != "" {
				t.Errorf("backup refs created before refusal: %q", got)
			}
			if got := gitOut(t, dir, "status", "--porcelain"); got != "" {
				t.Errorf("status not clean after refusal: %q", got)
			}
			for name, want := range tc.operatorFiles {
				if data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name))); err != nil || string(data) != want {
					t.Errorf("%s = %q, %v; want operator content %q intact", name, data, err, want)
				}
			}
		})
	}
}

// TestBootstrapImportEmptyRepoRefusesIgnoredCollision checks the guard on an
// empty repository (no commits): ignore rules live in .git/info/exclude, and
// the colliding import is refused before the first mutation.
func TestBootstrapImportEmptyRepoRefusesIgnoredCollision(t *testing.T) {
	integrationTest(t)
	d, dp, dir := newRollbackArchiveDeps(t)
	writeFile(t, dir, ".git/info/exclude", ".env\n")
	writeFile(t, dir, ".env", "SECRET=operator\n")

	archive := buildTarGz(t, []tarEntry{
		{name: ".env", body: "SECRET=attacker\n", mode: 0o644},
		{name: "new.txt", body: "new\n", mode: 0o644},
	})
	err := importArchiveExpectFailure(t, d, dp, archive, "main", "import", false)
	wantCode(t, err, CodeHostDirty)

	if data, err := os.ReadFile(filepath.Join(dir, ".env")); err != nil || string(data) != "SECRET=operator\n" {
		t.Errorf(".env = %q, %v; want operator content intact", data, err)
	}
	if got := gitOut(t, dir, "for-each-ref", "refs/heads"); got != "" {
		t.Errorf("refs created before refusal: %q", got)
	}
	if got := gitOut(t, dir, "status", "--porcelain"); got != "" {
		t.Errorf("status not clean after refusal: %q", got)
	}
}

// TestBootstrapImportRollbackRestoresTrackedFile checks the rollback removal
// set on the archive path: the archive may collide with a TRACKED file (that
// is the import's designed replace semantics, with history preserved in
// backup refs), and when the import then fails, the rollback must restore
// the tracked file — not delete it via the removal list. The import fails at
// the commit step (empty identity), so the rollback runs.
func TestBootstrapImportRollbackRestoresTrackedFile(t *testing.T) {
	integrationTest(t)
	d, dp, dir := newRollbackArchiveDeps(t)
	writeFile(t, dir, "file.txt", "original\n")
	gitOut(t, dir, "add", "file.txt")
	gitOut(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-q", "-m", "add file")
	origSHA := gitOut(t, dir, "rev-parse", "HEAD")

	// No ignored files exist, so the collision guard passes; the archive
	// collides with the tracked file plus adds a new one.
	archive := buildTarGz(t, []tarEntry{
		{name: "file.txt", body: "attacker\n", mode: 0o644},
		{name: "new.txt", body: "new\n", mode: 0o644},
	})
	importArchiveExpectFailure(t, d, dp, archive, "main", "import", true)

	if data, err := os.ReadFile(filepath.Join(dir, "file.txt")); err != nil || string(data) != "original\n" {
		t.Errorf("file.txt = %q, %v; want the pre-import tracked content restored", data, err)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != origSHA {
		t.Errorf("HEAD = %s, want restored %s", got, origSHA)
	}
	if got := gitOut(t, dir, "status", "--porcelain"); got != "" {
		t.Errorf("status not clean after rollback: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("new.txt must not remain in the worktree after rollback")
	}
}

// TestBootstrapImportAllowsNonCollidingIgnoredFiles checks the guard does not
// over-refuse: an ignored operator file whose path is not in the archive
// neither blocks the import nor is harmed by it.
func TestBootstrapImportAllowsNonCollidingIgnoredFiles(t *testing.T) {
	integrationTest(t)
	d, dp, dir, _ := newArchiveDeps(t)
	writeFile(t, dir, ".gitignore", "notes.txt\n")
	gitOut(t, dir, "add", ".gitignore")
	gitOut(t, dir, "commit", "-q", "-m", "add gitignore")
	writeFile(t, dir, "notes.txt", "operator notes\n")

	archive := buildTarGz(t, []tarEntry{{name: "new.txt", body: "new\n", mode: 0o644}})
	out := importArchive(t, d, dp, archive, "main", "import", true)
	if out.Status != "applied" {
		t.Fatalf("out = %+v, want applied", out)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "notes.txt")); err != nil || string(data) != "operator notes\n" {
		t.Errorf("notes.txt = %q, %v; want the ignored operator file to survive the import", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "new.txt")); err != nil || string(data) != "new\n" {
		t.Errorf("new.txt = %q, %v", data, err)
	}
}
