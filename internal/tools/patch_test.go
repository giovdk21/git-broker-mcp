package tools

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Git-free parser + hardening tests. These run everywhere, including
// -short mode: parsePatch and validateSymlinkTarget are pure functions.

func mustParse(t *testing.T, patch string) *parsedPatch {
	t.Helper()
	pp, err := parsePatch(patch)
	if err != nil {
		t.Fatalf("parsePatch failed: %v\npatch:\n%s", err, patch)
	}
	return pp
}

func mustReject(t *testing.T, patch string, wantSubstr string) {
	t.Helper()
	_, err := parsePatch(patch)
	if err == nil {
		t.Fatalf("parsePatch succeeded, want rejection containing %q\npatch:\n%s", wantSubstr, patch)
	}
	var gerr *gitx.Error
	if !errors.As(err, &gerr) {
		t.Fatalf("error is not a *gitx.Error: %T %v", err, err)
	}
	if gerr.Code() != CodeInvalidArg {
		t.Errorf("code = %q, want %q", gerr.Code(), CodeInvalidArg)
	}
	if !strings.Contains(gerr.Message(), wantSubstr) {
		t.Errorf("message %q does not contain %q", gerr.Message(), wantSubstr)
	}
}

const modPatch = `diff --git a/file.txt b/file.txt
index 3b18e51..5ea2ed4 100644
--- a/file.txt
+++ b/file.txt
@@ -1 +1 @@
-hello
+world
`

func TestParsePatchModify(t *testing.T) {
	pp := mustParse(t, modPatch)
	if len(pp.sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(pp.sections))
	}
	s := pp.sections[0]
	if s.oldPath != "file.txt" || s.newPath != "file.txt" {
		t.Errorf("paths = %q -> %q", s.oldPath, s.newPath)
	}
	if !s.changed || s.isNew || s.isDelete || s.isRename {
		t.Errorf("section flags wrong: %+v", s)
	}
	if s.newMode != "100644" {
		t.Errorf("newMode = %q, want 100644 (from index line)", s.newMode)
	}
}

// TestParsePatchSha256IndexLines verifies the patch parser stays
// format-agnostic on sha256 repos: `index` lines carry 64-hex blob shas
// (full or abbreviated), and only the trailing mode field is consumed.
func TestParsePatchSha256IndexLines(t *testing.T) {
	const (
		oldSHA = "3b18e51d3b18e51d3b18e51d3b18e51d3b18e51d3b18e51d3b18e51d3b18e51d3b18e51d"
		newSHA = "5ea2ed45ea2ed45ea2ed45ea2ed45ea2ed45ea2ed45ea2ed45ea2ed45ea2ed45ea2ed45"
	)
	for name, indexLine := range map[string]string{
		"full":        "index " + oldSHA + ".." + newSHA + " 100644",
		"abbreviated": "index 3b18e51d..5ea2ed45 100644",
		"no mode":     "index " + oldSHA + ".." + newSHA,
	} {
		t.Run(name, func(t *testing.T) {
			patch := "diff --git a/file.txt b/file.txt\n" + indexLine + "\n" +
				"--- a/file.txt\n+++ b/file.txt\n@@ -1 +1 @@\n-hello\n+world\n"
			pp := mustParse(t, patch)
			s := pp.sections[0]
			if s.oldPath != "file.txt" || s.newPath != "file.txt" || !s.changed {
				t.Errorf("section = %+v", s)
			}
			if indexLine[len(indexLine)-6:] == "100644" && s.newMode != "100644" {
				t.Errorf("newMode = %q, want 100644", s.newMode)
			}
		})
	}
}

func TestParsePatchNewFile(t *testing.T) {
	pp := mustParse(t, `diff --git a/new.txt b/new.txt
new file mode 100644
index 0000000..3b18e51
--- /dev/null
+++ b/new.txt
@@ -0,0 +1 @@
+content
`)
	s := pp.sections[0]
	if !s.isNew || s.oldPath != "" || s.newPath != "new.txt" {
		t.Errorf("section = %+v", s)
	}
}

func TestParsePatchDelete(t *testing.T) {
	pp := mustParse(t, `diff --git a/gone.txt b/gone.txt
deleted file mode 100644
index 3b18e51..0000000
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-content
`)
	s := pp.sections[0]
	if !s.isDelete || s.oldPath != "gone.txt" || s.newPath != "" {
		t.Errorf("section = %+v", s)
	}
}

func TestParsePatchPureRename(t *testing.T) {
	pp := mustParse(t, `diff --git a/old.txt b/new.txt
similarity index 100%
rename from old.txt
rename to new.txt
`)
	s := pp.sections[0]
	if !s.isRename || s.oldPath != "old.txt" || s.newPath != "new.txt" || !s.changed {
		t.Errorf("section = %+v", s)
	}
}

func TestParsePatchRenameWithChanges(t *testing.T) {
	pp := mustParse(t, `diff --git a/sub.txt b/renamed.txt
similarity index 54%
rename from sub.txt
rename to renamed.txt
index 1111111..2222222 100644
--- a/sub.txt
+++ b/renamed.txt
@@ -1 +1 @@
-world
+world more
`)
	s := pp.sections[0]
	if !s.isRename || s.oldPath != "sub.txt" || s.newPath != "renamed.txt" {
		t.Errorf("section = %+v", s)
	}
}

func TestParsePatchModeChange(t *testing.T) {
	pp := mustParse(t, `diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
index 3b18e51..3b18e51
`)
	s := pp.sections[0]
	if s.oldMode != "100644" || s.newMode != "100755" || !s.changed {
		t.Errorf("section = %+v", s)
	}
}

func TestParsePatchSymlinkOK(t *testing.T) {
	pp := mustParse(t, `diff --git a/link b/link
new file mode 120000
index 0000000..3b18e51
--- /dev/null
+++ b/link
@@ -0,0 +1 @@
+target/file.txt
\ No newline at end of file
`)
	s := pp.sections[0]
	if s.newMode != modeSymlink {
		t.Fatalf("newMode = %q, want 120000", s.newMode)
	}
	if got := s.symlinkTarget(); got != "target/file.txt" {
		t.Errorf("symlinkTarget = %q", got)
	}
}

func TestParsePatchSymlinkModified(t *testing.T) {
	// Content-modified symlink with unchanged mode: the mode comes only
	// from the index line, and the new target is reconstructed from the
	// added lines.
	pp := mustParse(t, `diff --git a/link b/link
index 1111111..2222222 120000
--- a/link
+++ b/link
@@ -1 +1 @@
-old/target
+new/target
\ No newline at end of file
`)
	s := pp.sections[0]
	if s.newMode != modeSymlink {
		t.Fatalf("newMode = %q, want 120000", s.newMode)
	}
	if got := s.symlinkTarget(); got != "new/target" {
		t.Errorf("symlinkTarget = %q", got)
	}
}

func TestParsePatchQuotedUnicodePath(t *testing.T) {
	pp := mustParse(t, "diff --git \"a/unicode-\\303\\244.txt\" \"b/unicode-\\303\\244.txt\"\n"+
		"index 54f9d6d..5ea2ed4 100644\n"+
		"--- \"a/unicode-\\303\\244.txt\"\n"+
		"+++ \"b/unicode-\\303\\244.txt\"\n"+
		"@@ -1 +1 @@\n-five\n+changed\n")
	s := pp.sections[0]
	if s.oldPath != "unicode-ä.txt" || s.newPath != "unicode-ä.txt" {
		t.Errorf("paths = %q -> %q, want unicode-ä.txt", s.oldPath, s.newPath)
	}
}

func TestParsePatchPathWithSpaces(t *testing.T) {
	// git does not quote spaces in diff --git lines; ---/+++ lines carry a
	// trailing tab separator.
	pp := mustParse(t, "diff --git a/with space.txt b/with space.txt\n"+
		"index 5626abf..5ea2ed4 100644\n"+
		"--- a/with space.txt\t\n"+
		"+++ b/with space.txt\t\n"+
		"@@ -1 +1 @@\n-one\n+changed\n")
	s := pp.sections[0]
	if s.oldPath != "with space.txt" || s.newPath != "with space.txt" {
		t.Errorf("paths = %q -> %q", s.oldPath, s.newPath)
	}
}

func TestParsePatchAmbiguousDiffGitCrossChecked(t *testing.T) {
	// A file name containing " b/" makes the diff --git line ambiguous;
	// exactly one candidate split agrees with the ---/+++ headers.
	pp := mustParse(t, "diff --git a/and b/marker.txt b/and b/marker.txt\n"+
		"index ffe2fce..5ea2ed4 100644\n"+
		"--- a/and b/marker.txt\t\n"+
		"+++ b/and b/marker.txt\t\n"+
		"@@ -1 +1 @@\n-six\n+changed\n")
	s := pp.sections[0]
	if s.oldPath != "and b/marker.txt" || s.newPath != "and b/marker.txt" {
		t.Errorf("paths = %q -> %q", s.oldPath, s.newPath)
	}
}

func TestParsePatchFormatPatchPreambleAndSignature(t *testing.T) {
	pp := mustParse(t, `From 1234567890abcdef Mon Sep 17 00:00:00 2001
From: Client <client@example.com>
Date: Sun, 20 Dec 2026 18:25:57 +0000
Subject: [PATCH] two

---
 file.txt | 2 +-
 1 file changed, 1 insertion(+), 1 deletion(-)

`+modPatch+`-- 
2.56.1.windows.2
`)
	if len(pp.sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(pp.sections))
	}
}

func TestParsePatchBinarySection(t *testing.T) {
	pp := mustParse(t, `diff --git a/logo.png b/logo.png
new file mode 100644
index 0000000..1111111
GIT binary patch
literal 0
HcmV?d00001

literal 0
HcmV?d00001
`)
	s := pp.sections[0]
	if !s.binary || !s.isNew || s.newPath != "logo.png" {
		t.Errorf("section = %+v", s)
	}
	if s.binaryResultSize != 0 {
		t.Errorf("binaryResultSize = %d, want 0 (literal 0)", s.binaryResultSize)
	}
}

// TestParsePatchBinaryLiteralResultSize checks that the literal header's
// declared size is extracted as the section's result size.
func TestParsePatchBinaryLiteralResultSize(t *testing.T) {
	pp := mustParse(t, `diff --git a/logo.png b/logo.png
new file mode 100644
index 0000000..1111111
GIT binary patch
literal 12345
HcmV?d00001

literal 0
HcmV?d00001
`)
	s := pp.sections[0]
	if s.binaryResultSize != 12345 {
		t.Errorf("binaryResultSize = %d, want 12345", s.binaryResultSize)
	}
	if s.binaryProgramSize != 0 {
		t.Errorf("binaryProgramSize = %d, want 0 for a literal block", s.binaryProgramSize)
	}
}

// TestParsePatchBinaryDeltaResultSize checks that a delta section's result
// size comes from the program's dst_size varint (not the declared program
// size), and that a plain binary modification — which carries no mode
// headers or hunks — is accepted as a change.
func TestParsePatchBinaryDeltaResultSize(t *testing.T) {
	program := testDeltaProgram(500, 54321)
	var b strings.Builder
	b.WriteString("diff --git a/blob.bin b/blob.bin\nindex 1111111..2222222 100644\nGIT binary patch\n")
	b.WriteString("delta " + strconv.Itoa(len(program)) + "\n")
	for _, line := range testEncode85Lines(testDeflate(t, program)) {
		b.WriteString(line + "\n")
	}
	b.WriteString("\n") // reverse block omitted — allowed
	pp := mustParse(t, b.String())
	s := pp.sections[0]
	if !s.binary || !s.changed {
		t.Errorf("section = %+v, want binary and changed", s)
	}
	if s.binaryResultSize != 54321 {
		t.Errorf("binaryResultSize = %d, want 54321 (dst_size)", s.binaryResultSize)
	}
	if s.binaryProgramSize != int64(len(program)) {
		t.Errorf("binaryProgramSize = %d, want %d", s.binaryProgramSize, len(program))
	}
}

// TestParsePatchBinaryWithoutPayloadRejected checks that "Binary files
// ... differ" sections (format-patch without --binary) are rejected: they
// cannot be applied and their result size cannot be determined.
func TestParsePatchBinaryWithoutPayloadRejected(t *testing.T) {
	mustReject(t, "diff --git a/logo.png b/logo.png\nindex 1111111..2222222 100644\nBinary files a/logo.png and b/logo.png differ\n", "cannot be size-checked")
}

func TestParsePatchRejections(t *testing.T) {
	tests := []struct {
		name  string
		patch string
		want  string
	}{
		{"empty", "", "empty patch"},
		{"whitespace only", "  \n \n", "empty patch"},
		{"traditional diff", "--- a/file.txt\n+++ b/file.txt\n@@ -1 +1 @@\n-x\n+y\n", "no 'diff --git' sections"},
		{"content in preamble", "--- a/x\n" + modPatch, "outside a 'diff --git' section"},
		{"traversal new path", strings.Replace(modPatch, "+++ b/file.txt", "+++ b/../evil.txt", 1), "traversal"},
		{"traversal old path", strings.Replace(modPatch, "--- a/file.txt", "--- a/../evil.txt", 1), "traversal"},
		{"absolute path", strings.Replace(modPatch, "+++ b/file.txt", "+++ b//etc/evil.txt", 1), "repo-relative"},
		{"dotgit config", strings.Replace(modPatch, "+++ b/file.txt", "+++ b/.git/config", 1), ".git internals"},
		{"dotgit uppercase", strings.Replace(modPatch, "+++ b/file.txt", "+++ b/.GIT/hooks/x", 1), ".git internals"},
		{"dotgit nested", strings.Replace(modPatch, "+++ b/file.txt", "+++ b/sub/.git/x", 1), ".git internals"},
		{"dotgit in diff-git line only", "diff --git a/.git/evil b/.git/evil\nnew file mode 100644\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/.git/evil\n@@ -0,0 +1 @@\n+x\n", ".git internals"},
		{"backslash path", strings.Replace(modPatch, "+++ b/file.txt", `+++ b/foo\bar.txt`, 1), "backslashes"},
		{"colon path", strings.Replace(modPatch, "+++ b/file.txt", "+++ b/foo:bar.txt", 1), "backslashes or colons"},
		{"drive letter path", strings.Replace(modPatch, "+++ b/file.txt", "+++ b/C:/evil.txt", 1), "repo-relative"},
		{"gitlink mode", "diff --git a/sub b/sub\nnew file mode 160000\nindex 0000000..abc1234\n", "unsupported file mode"},
		{"weird mode", "diff --git a/f b/f\nold mode 100664\nnew mode 100644\nindex 1111111..2222222\n", "unsupported file mode"},
		{"symlink escape relative", "diff --git a/link b/link\nnew file mode 120000\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+../../etc\n\\ No newline at end of file\n", "escapes the worktree"},
		{"symlink escape absolute", "diff --git a/link b/link\nnew file mode 120000\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+/etc\n\\ No newline at end of file\n", "must be relative"},
		{"symlink to dotgit", "diff --git a/link b/link\nnew file mode 120000\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+.git\n\\ No newline at end of file\n", ".git internals"},
		{"symlink nested escape", "diff --git a/sub/link b/sub/link\nnew file mode 120000\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/sub/link\n@@ -0,0 +1 @@\n+../../../etc\n\\ No newline at end of file\n", "escapes the worktree"},
		{"symlink empty target", "diff --git a/link b/link\nnew file mode 120000\nindex 0000000..3b18e51\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+\n\\ No newline at end of file\n", "empty target"},
		{"ambiguous binary no headers", "diff --git a/and b/marker.bin b/and b/marker.bin\nindex ffe2fce..5ea2ed4 100644\nGIT binary patch\nliteral 0\nHcmV?d00001\n", "ambiguous 'diff --git' header"},
		{"inconsistent headers", "diff --git a/foo.txt b/foo.txt\nindex 1111111..2222222 100644\n--- a/other.txt\n+++ b/foo.txt\n@@ -1 +1 @@\n-x\n+y\n", "inconsistent paths"},
		{"no changes", "diff --git a/file.txt b/file.txt\nindex 3b18e51..3b18e51 100644\n--- a/file.txt\n+++ b/file.txt\n", "produces no changes"},
		{"new file with old path", "diff --git a/f.txt b/f.txt\nnew file mode 100644\nindex 0000000..3b18e51\n--- a/f.txt\n+++ b/f.txt\n@@ -0,0 +1 @@\n+x\n", "new file mode but the --- header names an old path"},
		{"malformed hunk header", "diff --git a/f.txt b/f.txt\nindex 1111111..2222222 100644\n--- a/f.txt\n+++ b/f.txt\n@@ garbage @@\n-x\n+y\n", "malformed hunk header"},
		{"unrecognized header line", "diff --git a/f.txt b/f.txt\nbogus line here\nindex 1111111..2222222 100644\n--- a/f.txt\n+++ b/f.txt\n@@ -1 +1 @@\n-x\n+y\n", "unrecognized header line"},
		{"unterminated quote", "diff --git \"a/foo b/foo\nindex 1111111..2222222 100644\n--- a/foo\n+++ b/foo\n@@ -1 +1 @@\n-x\n+y\n", "unterminated"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mustReject(t, tc.patch, tc.want)
		})
	}
}

func TestUnquoteC(t *testing.T) {
	tests := []struct{ in, want string }{
		{`plain`, `plain`},
		{`"a/unicode-\303\244.txt"`, "a/unicode-ä.txt"},
		{`"a/tab\tname"`, "a/tab\tname"},
		{`"a/quote\"name"`, `a/quote"name`},
		{`"a/back\\slash"`, `a/back\slash`},
		{`"a/new\nline"`, "a/new\nline"},
	}
	for _, tc := range tests {
		got, err := unquoteC(tc.in)
		if err != nil {
			t.Errorf("unquoteC(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("unquoteC(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := unquoteC(`"unterminated`); err == nil {
		t.Error("unterminated quote accepted")
	}
	if _, err := unquoteC(`"bad\qescape"`); err == nil {
		t.Error("bad escape accepted")
	}
}

func TestValidateSymlinkTarget(t *testing.T) {
	ok := []struct{ link, target string }{
		{"link", "target/file.txt"},
		{"link", "sub/dir/file"},
		{"sub/link", "../sibling.txt"},
		{"sub/link", "file.txt"},
		{"a/b/link", "../../x.txt"},
	}
	for _, tc := range ok {
		if err := validateSymlinkTarget(tc.link, tc.target); err != nil {
			t.Errorf("validateSymlinkTarget(%q, %q) rejected: %v", tc.link, tc.target, err)
		}
	}
	bad := []struct{ link, target string }{
		{"link", ""},
		{"link", "/etc/passwd"},
		{"link", "C:/evil"},
		{"link", `..\..\evil`},
		{"link", "../../etc"},
		{"sub/link", "../../../etc"},
		{"link", ".git"},
		{"link", "sub/.git/config"},
		{"link", "target\nline"},
		{"link", "ta:rget"},
	}
	for _, tc := range bad {
		if err := validateSymlinkTarget(tc.link, tc.target); err == nil {
			t.Errorf("validateSymlinkTarget(%q, %q) accepted, want rejection", tc.link, tc.target)
		}
	}
}

func TestParsePatchRejectsGitmodules(t *testing.T) {
	// .gitmodules configures submodule URLs and update commands; a
	// submitted patch must never modify it, at any depth.
	for _, p := range []string{
		"diff --git a/.gitmodules b/.gitmodules\nindex 3b18e51..5ea2ed4 100644\n--- a/.gitmodules\n+++ b/.gitmodules\n@@ -1 +1 @@\n-[submod]\n+[submod]\n",
		"diff --git a/sub/.gitmodules b/sub/.gitmodules\nindex 3b18e51..5ea2ed4 100644\n--- a/sub/.gitmodules\n+++ b/sub/.gitmodules\n@@ -1 +1 @@\n-a\n+b\n",
		"diff --git a/.GitModules b/.GitModules\nindex 3b18e51..5ea2ed4 100644\n--- a/.GitModules\n+++ b/.GitModules\n@@ -1 +1 @@\n-a\n+b\n",
	} {
		mustReject(t, p, ".gitmodules")
	}
}

func TestCheckPatchSymlinkChains(t *testing.T) {
	symlinkSec := func(path, target string) patchSection {
		return patchSection{newPath: path, newMode: modeSymlink, newContent: []string{target}, changed: true}
	}
	modSec := func(path string) patchSection {
		return patchSection{oldPath: path, newPath: path, newMode: modeFile, changed: true}
	}

	// Writing beneath a symlink created earlier in the same submission.
	err := checkPatchSymlinkChains([]patchSection{
		symlinkSec("link", "sub"),
		modSec("link/evil.txt"),
	}, false)
	if err == nil || !strings.Contains(err.Error(), "beneath symlink") {
		t.Errorf("write beneath created symlink accepted: %v", err)
	}
	// Turning a created symlink into a regular file (git would write
	// through the link).
	err = checkPatchSymlinkChains([]patchSection{
		symlinkSec("link", "sub"),
		modSec("link"),
	}, false)
	if err == nil || !strings.Contains(err.Error(), "refusing to write through") {
		t.Errorf("overwrite of created symlink accepted: %v", err)
	}
	// Replacing the link with a new symlink and deleting it are safe.
	if err := checkPatchSymlinkChains([]patchSection{
		symlinkSec("link", "sub"),
		symlinkSec("link", "other"),
		{oldPath: "link", isDelete: true, oldMode: modeSymlink, changed: true},
	}, false); err != nil {
		t.Errorf("symlink replace/delete rejected: %v", err)
	}
	// A symlink created by a LATER section does not affect earlier ones.
	if err := checkPatchSymlinkChains([]patchSection{
		modSec("link/evil.txt"),
		symlinkSec("link", "sub"),
	}, false); err != nil {
		t.Errorf("later symlink affected earlier section: %v", err)
	}
	// Unrelated paths are fine.
	if err := checkPatchSymlinkChains([]patchSection{
		symlinkSec("link", "sub"),
		modSec("other/file.txt"),
	}, false); err != nil {
		t.Errorf("unrelated paths rejected: %v", err)
	}
}

// TestCheckPatchSymlinkChainsCaseFold checks case-folded matching for
// case-insensitive filesystems: "D" and "d/f" are distinct strings but the
// same names on disk, so the write beneath the created link must be
// rejected when folding and accepted when not (case-sensitive filesystems
// keep exact matching and legitimate case-distinct names).
func TestCheckPatchSymlinkChainsCaseFold(t *testing.T) {
	symlinkSec := func(path, target string) patchSection {
		return patchSection{newPath: path, newMode: modeSymlink, newContent: []string{target}, changed: true}
	}
	modSec := func(path string) patchSection {
		return patchSection{oldPath: path, newPath: path, newMode: modeFile, changed: true}
	}
	sections := []patchSection{
		symlinkSec("D", "."),
		modSec("d/f"),
	}
	if err := checkPatchSymlinkChains(sections, false); err != nil {
		t.Errorf("exact matching rejected case-distinct names: %v", err)
	}
	if err := checkPatchSymlinkChains(sections, true); err == nil || !strings.Contains(err.Error(), "beneath symlink") {
		t.Errorf("case-folded matching accepted a case-collided write beneath a link: %v", err)
	}
	// Writing at the link path itself, case-collided.
	if err := checkPatchSymlinkChains([]patchSection{
		symlinkSec("D", "."),
		modSec("d"),
	}, true); err == nil || !strings.Contains(err.Error(), "refusing to write through") {
		t.Errorf("case-folded matching accepted a case-collided write-through: %v", err)
	}
}

// TestWalkSymlinkTargetAbsolute checks the disk resolver's handling of
// absolute symlink targets, which pre-existing worktree links can carry:
// an absolute target outside the root is an escape and must be rejected,
// while one inside the root resolves through and stays accepted.
func TestWalkSymlinkTargetAbsolute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "sub/file.txt", "f\n")
	outside := string(filepath.Separator) + "broker-abs-outside"
	if err := os.Symlink(outside, filepath.Join(root, "aliasOut")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "aliasIn")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(root, "aliasRel")); err != nil {
		t.Fatal(err)
	}

	if _, err := walkSymlinkTarget(root, root, "aliasOut/x", 0); err == nil {
		t.Error("absolute target outside the root accepted")
	}
	pos, err := walkSymlinkTarget(root, root, "aliasIn/file.txt", 0)
	if err != nil {
		t.Fatalf("absolute target inside the root rejected: %v", err)
	}
	if want := filepath.Join(root, "sub", "file.txt"); pos != want {
		t.Errorf("pos = %q, want %q", pos, want)
	}
	if _, err := walkSymlinkTarget(root, root, "aliasRel/file.txt", 0); err != nil {
		t.Errorf("relative in-root traversal rejected: %v", err)
	}
}

// TestFsCaseInsensitiveProbe checks the case-sensitivity probe cleans up
// after itself. The returned value is environment-dependent and not
// asserted here.
func TestFsCaseInsensitiveProbe(t *testing.T) {
	dir := t.TempDir()
	_ = fsCaseInsensitive(dir)
	matches, err := filepath.Glob(filepath.Join(dir, ".broker-case-probe-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("probe files left behind: %v", matches)
	}
}

func TestParseLSFilesEntry(t *testing.T) {
	mode, sha := parseLSFilesEntry("100644 abc123 0\tfile.txt\x00")
	if mode != "100644" || sha != "abc123" {
		t.Errorf("entry = %q/%q, want 100644/abc123", mode, sha)
	}
	mode, sha = parseLSFilesEntry("120000 def456 0\tlink\x00")
	if mode != "120000" || sha != "def456" {
		t.Errorf("entry = %q/%q, want 120000/def456", mode, sha)
	}
	// Unmerged path: one entry per stage, same mode; first wins.
	mode, _ = parseLSFilesEntry("100644 aaa 1\tf\x00100644 bbb 2\tf\x00100644 ccc 3\tf\x00")
	if mode != "100644" {
		t.Errorf("unmerged mode = %q, want 100644", mode)
	}
	if mode, sha := parseLSFilesEntry(""); mode != "" || sha != "" {
		t.Errorf("empty = %q/%q, want both empty", mode, sha)
	}
}
