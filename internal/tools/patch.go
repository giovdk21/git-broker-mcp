package tools

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Patch parsing and hardening for apply_commits.
//
// Every patch a client submits is parsed here before git ever sees it. The
// parser extracts every path and file mode mentioned anywhere in the patch
// and enforces:
//   - repo-relative paths only: no absolute paths, no ".." traversal, no
//     .git internals (case-insensitive), no backslashes or colons;
//   - a mode whitelist (100644, 100755, 120000): gitlinks (160000,
//     submodules) and anything else are rejected;
//   - symlink targets must stay inside the worktree (lexically) and must not
//     touch .git;
//   - header consistency: paths from the "diff --git" line must agree with
//     the unambiguous "---"/"+++" and "rename from/to" headers; ambiguous
//     headers (file names containing " b/" that git itself resolves via
//     index matching, which we cannot mirror) are rejected fail-closed;
//   - worktree symlink chains: a patch path may not cross a pre-existing
//     symlink that points outside the worktree, may not write through a
//     symlink sitting at the target path itself, and may not write through
//     a symlink an earlier section of the same submission creates;
//   - .gitmodules is never touched (it configures submodule URLs and
//     update commands);
//   - modes are validated even when the patch headers omit them (pure
//     renames/copies): the real mode is looked up in the host index and
//     checked against the same whitelist (validateSectionModes);
//   - binary sections: the forward payload block's RESULT size (literal
//     header / delta dst_size varint, see binary.go) is extracted so
//     apply.go can cap what a small compressed patch inflates to on disk.
//     Payload lines are structure-validated fail-closed and never fully
//     inflated here.
//
// Structural validity (hunk counts, context matching, binary data) is
// verified separately with a `git apply --check` dry-run per commit before
// anything is applied. Nothing here is regex-only validation of paths: the
// patch is fully parsed, and anything unparseable is rejected.

// Git file modes a patch may introduce. Anything else — gitlinks (160000,
// submodule commits), trees, or garbage — is rejected.
const (
	modeFile    = "100644"
	modeExec    = "100755"
	modeSymlink = "120000"
)

// patchSection is one file's worth of changes inside a patch.
type patchSection struct {
	oldPath  string // repo-relative, slash-separated; "" when absent on the old side
	newPath  string // repo-relative, slash-separated; "" when deleted
	oldMode  string // "" when unchanged or absent
	newMode  string // "" when unchanged or absent
	isNew    bool
	isDelete bool
	isRename bool
	isCopy   bool
	binary   bool
	changed  bool // section alters the tree

	// binaryResultSize is the forward payload block's result (file) size
	// in bytes — what lands on disk when the section is applied. Set when
	// binary; extracted from the literal header or the delta dst_size
	// varint (binary.go). binaryProgramSize is the declared delta program
	// size (0 for literal blocks).
	binaryResultSize  int64
	binaryProgramSize int64

	// binaryReverseResultSize and binaryReverseProgramSize are the REVERSE
	// payload block's declared sizes (the pre-image; that block is only
	// used by git apply -R, which the broker never runs). -1 when the
	// section has no reverse block. They are capped like the forward sizes
	// in checkBinaryResultCaps so a lying reverse header cannot drive
	// unbounded inflation inside git apply.
	binaryReverseResultSize  int64
	binaryReverseProgramSize int64

	// newContent reconstructs the new-side file content from hunk lines
	// (context + added). Used to validate symlink targets.
	newContent []string
	noNewline  bool // "\ No newline at end of file" followed the last content line
}

// symlinkTarget returns the link target when the section creates or changes
// a symlink (new mode 120000), else "".
func (s *patchSection) symlinkTarget() string {
	if s.newMode != modeSymlink || len(s.newContent) == 0 {
		return ""
	}
	return s.linkTargetFromContent()
}

// linkTargetFromContent reconstructs the new-side link target from the
// section's hunk lines (context + added). Symlink targets are single-line,
// so any change rewrites the whole line and the hunk covers the file.
func (s *patchSection) linkTargetFromContent() string {
	t := strings.Join(s.newContent, "\n")
	if !s.noNewline {
		t += "\n"
	}
	return t
}

// parsedPatch is the fully parsed and validated form of one commit's patch.
type parsedPatch struct {
	sections []patchSection
}

func (p *parsedPatch) hasChanges() bool {
	for _, s := range p.sections {
		if s.changed {
			return true
		}
	}
	return false
}

// invalidPatch builds the structured error for a rejected patch.
func invalidPatch(msg string) *gitx.Error {
	return toolErr(CodeInvalidArg, "invalid patch: "+msg)
}

// parsePatch parses and hardens one commit's patch. It is pure (no git, no
// filesystem) except for validateRepoPath reuse; worktree symlink chain
// checks happen separately in checkWorktreeChains.
func parsePatch(patch string) (*parsedPatch, error) {
	if strings.TrimSpace(patch) == "" {
		return nil, invalidPatch("empty patch")
	}
	lines := strings.Split(patch, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}

	// Split into preamble + sections on "diff --git " lines. Binary payload
	// lines never contain spaces (git's base85 alphabet has none), so they
	// can never forge a section boundary.
	var preamble []string
	var sectionLines [][]string
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			sectionLines = append(sectionLines, []string{line})
		} else if len(sectionLines) == 0 {
			preamble = append(preamble, line)
		} else {
			sectionLines[len(sectionLines)-1] = append(sectionLines[len(sectionLines)-1], line)
		}
	}
	if len(sectionLines) == 0 {
		return nil, invalidPatch("no 'diff --git' sections found (traditional diffs without git headers are not supported)")
	}
	for i, line := range preamble {
		if isPatchContentLine(line) {
			return nil, invalidPatch(fmt.Sprintf("line %d: patch content outside a 'diff --git' section", i+1))
		}
	}

	pp := &parsedPatch{}
	for i, sl := range sectionLines {
		sec, err := parseSection(sl)
		if err != nil {
			var gerr *gitx.Error
			if errors.As(err, &gerr) {
				// Re-wrap through the constructor — the only construction
				// path — preserving code/stderr/retryable (G8).
				return nil, gitx.NewError(gerr.Code(), fmt.Sprintf("section %d: %s", i+1, gerr.Message()), gerr.Stderr(), gerr.Retryable())
			}
			return nil, invalidPatch(fmt.Sprintf("section %d: %v", i+1, err))
		}
		pp.sections = append(pp.sections, sec)
	}
	if !pp.hasChanges() {
		return nil, invalidPatch("patch produces no changes")
	}
	return pp, nil
}

// isPatchContentLine reports whether a preamble line looks like patch
// content rather than a format-patch header or diffstat.
func isPatchContentLine(line string) bool {
	for _, p := range []string{"--- ", "+++ ", "@@", "Binary files ", "GIT binary patch", "diff ", "index "} {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

// parseSection parses one section (starting at its "diff --git " line).
func parseSection(lines []string) (patchSection, error) {
	var sec patchSection
	dgOld, dgNew, dgCandidates, err := parseDiffGitLine(lines[0])
	if err != nil {
		return sec, err
	}

	var dashOld, dashNew, renOld, renNew *string
	var indexMode string
	inHunk := false
	oldRemaining, newRemaining := 0, 0

header:
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if inHunk {
			switch {
			case strings.HasPrefix(line, "@@"):
				oldRemaining, newRemaining, err = parseHunkHeader(line)
				if err != nil {
					return sec, err
				}
				continue
			case strings.HasPrefix(line, `\ No newline`):
				sec.noNewline = true
				continue
			}
			if line == "" {
				// git apply tolerates a bare empty line as an empty context
				// line; count it on both sides.
				sec.newContent = append(sec.newContent, "")
				oldRemaining--
				newRemaining--
			} else {
				switch line[0] {
				case ' ':
					sec.newContent = append(sec.newContent, line[1:])
					oldRemaining--
					newRemaining--
				case '+':
					sec.newContent = append(sec.newContent, line[1:])
					sec.changed = true
					newRemaining--
				case '-':
					sec.changed = true
					oldRemaining--
				case '\\':
					// unknown backslash line; ignore
				default:
					inHunk = false
					i-- // reprocess this line as a header line
					continue
				}
			}
			if oldRemaining <= 0 && newRemaining <= 0 {
				inHunk = false
			}
			continue
		}

		switch {
		case line == "":
			continue
		case line == "-- ":
			// format-patch signature; the rest of the section is epilogue.
			break header
		case strings.HasPrefix(line, `\ No newline`):
			// The marker follows the hunk's last content line, which may
			// already have exhausted the hunk's line counts.
			sec.noNewline = true
			continue
		case strings.HasPrefix(line, "@@"):
			oldRemaining, newRemaining, err = parseHunkHeader(line)
			if err != nil {
				return sec, err
			}
			inHunk = true
		case strings.HasPrefix(line, "GIT binary patch"):
			// A section with a binary payload always alters the tree
			// (new, modified, or deleted file), including plain
			// modifications that carry no mode headers or hunks.
			sec.binary = true
			sec.changed = true
			rs, ps, rrs, rps, consumed, perr := parseBinaryPayload(lines[i+1:])
			if perr != nil {
				return sec, perr
			}
			sec.binaryResultSize = rs
			sec.binaryProgramSize = ps
			sec.binaryReverseResultSize = rrs
			sec.binaryReverseProgramSize = rps
			i += consumed
		case strings.HasPrefix(line, "Binary files "):
			// Without --binary, git emits no payload: the section cannot
			// be applied (git apply needs full-index binary data) and its
			// result size cannot be determined, so it cannot be
			// size-checked. Fail closed.
			return sec, fmt.Errorf("binary section without full-index payload cannot be size-checked; regenerate the patch with 'git format-patch --binary'")
		case strings.HasPrefix(line, "old mode "):
			sec.oldMode = strings.TrimSpace(line[len("old mode "):])
		case strings.HasPrefix(line, "new mode "):
			sec.newMode = strings.TrimSpace(line[len("new mode "):])
		case strings.HasPrefix(line, "new file mode "):
			sec.isNew = true
			sec.newMode = strings.TrimSpace(line[len("new file mode "):])
		case strings.HasPrefix(line, "deleted file mode "):
			sec.isDelete = true
			sec.oldMode = strings.TrimSpace(line[len("deleted file mode "):])
		case strings.HasPrefix(line, "rename from "):
			sec.isRename = true
			p := line[len("rename from "):]
			renOld = &p
		case strings.HasPrefix(line, "rename to "):
			p := line[len("rename to "):]
			renNew = &p
		case strings.HasPrefix(line, "copy from "):
			sec.isCopy = true
			p := line[len("copy from "):]
			renOld = &p
		case strings.HasPrefix(line, "copy to "):
			p := line[len("copy to "):]
			renNew = &p
		case strings.HasPrefix(line, "index "):
			// "index <old>..<new> [<mode>]" — the mode is the post-image
			// mode and the only mode source for binary sections.
			fields := strings.Fields(line)
			if len(fields) == 3 {
				indexMode = fields[2]
			}
		case strings.HasPrefix(line, "similarity index "),
			strings.HasPrefix(line, "dissimilarity index "):
			// informational
		case strings.HasPrefix(line, "--- "):
			p, err := parseDashPath(line[len("--- "):])
			if err != nil {
				return sec, err
			}
			dashOld = &p
		case strings.HasPrefix(line, "+++ "):
			p, err := parseDashPath(line[len("+++ "):])
			if err != nil {
				return sec, err
			}
			dashNew = &p
		case strings.HasPrefix(line, "From "):
			return sec, fmt.Errorf("multiple patches concatenated; send one patch per commit")
		default:
			return sec, fmt.Errorf("unrecognized header line %q", line)
		}
	}

	if sec.newMode == "" {
		sec.newMode = indexMode
	}

	// Validate every path from every header source before cross-checking,
	// so a malicious path gets the precise rejection regardless of which
	// header carried it (a patch whose diff --git line looks innocent but
	// whose +++ line traverses is still rejected for the traversal).
	validatePath := func(p string) error {
		if p == "" {
			return nil
		}
		return validateWritePath(p)
	}
	for _, p := range []string{dgOld, dgNew} {
		if err := validatePath(p); err != nil {
			return sec, err
		}
	}
	for _, c := range dgCandidates {
		for _, p := range c {
			if err := validatePath(p); err != nil {
				return sec, err
			}
		}
	}
	for _, p := range []*string{dashOld, dashNew, renOld, renNew} {
		if p != nil {
			if err := validatePath(*p); err != nil {
				return sec, err
			}
		}
	}

	// Resolve authoritative paths: ---/+++ win, then rename/copy headers,
	// then the diff --git line.
	if dashOld != nil && renOld != nil && *dashOld != *renOld {
		return sec, fmt.Errorf("conflicting old paths: --- says %q, rename/copy says %q", *dashOld, *renOld)
	}
	if dashNew != nil && renNew != nil && *dashNew != *renNew {
		return sec, fmt.Errorf("conflicting new paths: +++ says %q, rename/copy says %q", *dashNew, *renNew)
	}
	oldPath, newPath := dgOld, dgNew
	if dashOld != nil {
		oldPath = *dashOld
	} else if renOld != nil {
		oldPath = *renOld
	}
	if dashNew != nil {
		newPath = *dashNew
	} else if renNew != nil {
		newPath = *renNew
	}

	// Cross-check the diff --git line against the authoritative headers.
	// A /dev/null side carries no path, so the diff --git name for that
	// side is not checked.
	matchSide := func(dgPath string, auth *string) bool {
		return auth == nil || *auth == "" || dgPath == *auth
	}
	if len(dgCandidates) > 0 {
		// Ambiguous diff --git line (file name containing " b/"). git
		// itself resolves these via index matching, which we cannot
		// mirror; accept only when exactly one candidate agrees with the
		// authoritative headers.
		if dashOld == nil && renOld == nil && dashNew == nil && renNew == nil {
			return sec, fmt.Errorf("ambiguous 'diff --git' header with no ---/+++ or rename headers to cross-check (binary patch with an ambiguous file name?)")
		}
		matched := false
		for _, c := range dgCandidates {
			if matchSide(c[0], dashOld) && matchSide(c[0], renOld) &&
				matchSide(c[1], dashNew) && matchSide(c[1], renNew) {
				if matched {
					return sec, fmt.Errorf("ambiguous 'diff --git' header: multiple candidates match")
				}
				matched = true
				oldPath, newPath = c[0], c[1]
			}
		}
		if !matched {
			return sec, fmt.Errorf("ambiguous 'diff --git' header: no candidate matches the ---/+++ or rename paths")
		}
	} else {
		if !matchSide(dgOld, dashOld) || !matchSide(dgOld, renOld) ||
			!matchSide(dgNew, dashNew) || !matchSide(dgNew, renNew) {
			return sec, fmt.Errorf("inconsistent paths: 'diff --git' says %q -> %q but headers say %q -> %q", dgOld, dgNew, oldPath, newPath)
		}
	}

	// Mode whitelist.
	for _, m := range []string{sec.oldMode, sec.newMode} {
		if m != "" && m != modeFile && m != modeExec && m != modeSymlink {
			return sec, fmt.Errorf("unsupported file mode %q (only 100644, 100755, 120000 are accepted; gitlinks and submodules are not supported)", m)
		}
	}

	// Structural consistency. A new-file/deleted-file mode header is
	// authoritative for the absent side: binary sections carry no ---/+++
	// headers at all, so the /dev/null information comes from the mode
	// header alone.
	if sec.isNew {
		if dashOld != nil && *dashOld != "" {
			return sec, fmt.Errorf("new file mode but the --- header names an old path %q", *dashOld)
		}
		oldPath = ""
	}
	if sec.isDelete {
		if dashNew != nil && *dashNew != "" {
			return sec, fmt.Errorf("deleted file mode but the +++ header names a new path %q", *dashNew)
		}
		newPath = ""
	}
	if (sec.isRename || sec.isCopy) && (oldPath == "" || newPath == "") {
		return sec, fmt.Errorf("rename/copy with a missing path")
	}
	if sec.isNew || sec.isDelete || sec.isRename || sec.isCopy {
		sec.changed = true
	}
	if sec.oldMode != "" && sec.newMode != "" && sec.oldMode != sec.newMode {
		sec.changed = true
	}

	// Symlink targets must stay inside the worktree.
	if sec.newMode == modeSymlink {
		if err := validateSymlinkTarget(newPath, sec.symlinkTarget()); err != nil {
			return sec, err
		}
	}

	sec.oldPath, sec.newPath = oldPath, newPath
	return sec, nil
}

// parseDiffGitLine parses the "diff --git a/X b/Y" line. It returns the
// unambiguous old/new paths, or — when the line is ambiguous (unquoted names
// containing " b/") — the list of candidate splits for cross-checking
// against the ---/+++ and rename headers.
func parseDiffGitLine(line string) (old, new string, candidates [][2]string, err error) {
	rest := strings.TrimPrefix(line, "diff --git ")
	if strings.HasPrefix(rest, `"`) {
		first, r1, err := scanQuoted(rest)
		if err != nil {
			return "", "", nil, err
		}
		if !strings.HasPrefix(r1, " ") {
			return "", "", nil, fmt.Errorf("malformed 'diff --git' line: expected a space between quoted paths")
		}
		second, r2, err := scanQuoted(r1[1:])
		if err != nil {
			return "", "", nil, err
		}
		if strings.TrimSpace(r2) != "" {
			return "", "", nil, fmt.Errorf("malformed 'diff --git' line: trailing data after quoted paths")
		}
		old, err = stripDiffPrefix(first, "a/")
		if err != nil {
			return "", "", nil, err
		}
		new, err = stripDiffPrefix(second, "b/")
		if err != nil {
			return "", "", nil, err
		}
		return old, new, nil, nil
	}

	var idxs []int
	for i := 0; i < len(rest); {
		j := strings.Index(rest[i:], " b/")
		if j < 0 {
			break
		}
		idxs = append(idxs, i+j)
		i += j + 1
	}
	for _, idx := range idxs {
		o := rest[:idx]
		n := rest[idx+3:]
		if !strings.HasPrefix(o, "a/") || n == "" {
			continue
		}
		candidates = append(candidates, [2]string{o[len("a/"):], n})
	}
	if len(candidates) == 0 {
		return "", "", nil, fmt.Errorf("malformed 'diff --git' line %q", line)
	}
	if len(candidates) == 1 {
		return candidates[0][0], candidates[0][1], nil, nil
	}
	return "", "", candidates, nil
}

// stripDiffPrefix removes the expected a/ or b/ prefix from a diff --git
// path.
func stripDiffPrefix(p, prefix string) (string, error) {
	if !strings.HasPrefix(p, prefix) {
		return "", fmt.Errorf("path %q in 'diff --git' line lacks the %q prefix", p, prefix)
	}
	return p[len(prefix):], nil
}

// scanQuoted scans a C-quoted string at the start of s, returning the
// unquoted content and the remainder after the closing quote.
func scanQuoted(s string) (content, rest string, err error) {
	if len(s) == 0 || s[0] != '"' {
		return "", s, fmt.Errorf("expected a quoted string")
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++ // skip the escaped byte
		case '"':
			content, err = unquoteC(s[:i+1])
			if err != nil {
				return "", "", err
			}
			return content, s[i+1:], nil
		}
	}
	return "", "", fmt.Errorf("unterminated quoted string in %q", s)
}

// parseDashPath parses the path part of a "--- " or "+++ " header line:
// cut the tab-separated timestamp, C-unquote, map /dev/null to "", and
// strip the a/ or b/ prefix.
func parseDashPath(rest string) (string, error) {
	if i := strings.IndexByte(rest, '\t'); i >= 0 {
		rest = rest[:i]
	}
	p, err := unquoteC(rest)
	if err != nil {
		return "", err
	}
	if p == "/dev/null" {
		return "", nil
	}
	for _, prefix := range []string{"a/", "b/"} {
		if strings.HasPrefix(p, prefix) {
			return p[len(prefix):], nil
		}
	}
	return "", fmt.Errorf("path %q in ---/+++ header lacks the a/ or b/ prefix", p)
}

// unquoteC decodes git's C-style path quoting (used for paths with
// non-ASCII bytes, tabs, quotes, etc.). Unquoted input passes through.
func unquoteC(s string) (string, error) {
	if len(s) < 2 || s[0] != '"' {
		return s, nil
	}
	if s[len(s)-1] != '"' {
		return "", fmt.Errorf("unterminated quoted path %q", s)
	}
	body := s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(body) {
			return "", fmt.Errorf("bad escape at end of quoted path %q", s)
		}
		switch body[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case 'a':
			b.WriteByte('\a')
		case '\\':
			b.WriteByte('\\')
		case '"':
			b.WriteByte('"')
		default:
			if body[i] < '0' || body[i] > '7' {
				return "", fmt.Errorf("bad escape \\%c in quoted path %q", body[i], s)
			}
			v, n := 0, 0
			for n < 3 && i < len(body) && body[i] >= '0' && body[i] <= '7' {
				v = v*8 + int(body[i]-'0')
				i++
				n++
			}
			i-- // undo the loop post-increment
			if v > 255 {
				return "", fmt.Errorf("octal escape out of range in quoted path %q", s)
			}
			b.WriteByte(byte(v))
		}
	}
	return b.String(), nil
}

// hunkHeaderPattern matches "@@ -oldStart[,oldCount] +newStart[,newCount] @@".
var hunkHeaderPattern = regexp.MustCompile(`^@@ -(\d+)(,(\d+))? \+(\d+)(,(\d+))? @@`)

// parseHunkHeader returns the old-side and new-side line counts of a hunk.
func parseHunkHeader(line string) (oldCount, newCount int, err error) {
	m := hunkHeaderPattern.FindStringSubmatch(line)
	if m == nil {
		return 0, 0, fmt.Errorf("malformed hunk header %q", line)
	}
	oldCount, newCount = 1, 1
	if m[3] != "" {
		oldCount, err = strconv.Atoi(m[3])
		if err != nil {
			return 0, 0, fmt.Errorf("malformed hunk header %q", line)
		}
	}
	if m[6] != "" {
		newCount, err = strconv.Atoi(m[6])
		if err != nil {
			return 0, 0, fmt.Errorf("malformed hunk header %q", line)
		}
	}
	return oldCount, newCount, nil
}

// drivePrefix matches a Windows drive-letter path prefix.
var drivePrefix = regexp.MustCompile(`^[A-Za-z]:`)

// validateSymlinkTarget checks that a symlink created or changed by a patch
// stays inside the worktree: relative target, no control characters, no
// backslashes or colons, no .git segments, and no lexical escape above the
// worktree root.
func validateSymlinkTarget(linkPath, target string) error {
	if target == "" {
		return fmt.Errorf("symlink %q has an empty target", linkPath)
	}
	for _, r := range target {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("symlink %q target contains a control character", linkPath)
		}
	}
	if strings.ContainsAny(target, `\:`) {
		return fmt.Errorf("symlink %q target %q must not contain backslashes or colons", linkPath, target)
	}
	if strings.HasPrefix(target, "/") || drivePrefix.MatchString(target) {
		return fmt.Errorf("symlink %q target %q must be relative", linkPath, target)
	}
	for _, seg := range strings.Split(target, "/") {
		if strings.EqualFold(seg, ".git") {
			return fmt.Errorf("symlink %q target %q touches .git internals", linkPath, target)
		}
	}
	resolved := path.Clean(path.Join(path.Dir(linkPath), target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("symlink %q target %q escapes the worktree", linkPath, target)
	}
	return nil
}

// checkPatchSymlinkChains rejects submissions where one section creates a
// symlink and a later section writes through it — at the link path itself
// (turning it into a regular file, which git would write through the link)
// or beneath it (redirecting the write outside the worktree). git apply
// processes sections in order, so a symlink created by an earlier section
// redirects later writes; the pre-patch worktree check (checkWorktreeChains)
// cannot see symlinks the patch itself creates. Sections are examined in
// application order across all commits of the submission. Replacing the
// link with a new symlink or deleting it is safe and allowed.
//
// Matching folds case when foldCase is set: on filesystems that treat names
// case-insensitively, a section creating "D" and a later section writing
// "d/f" collide on disk even though the strings differ, and the write would
// resolve through the redirected parent. foldCase comes from probing the
// worktree filesystem (fsCaseInsensitive), so case-sensitive filesystems
// keep exact matching and legitimate case-distinct names stay accepted.
func checkPatchSymlinkChains(sections []patchSection, foldCase bool) error {
	norm := func(p string) string {
		if foldCase {
			return strings.ToLower(p)
		}
		return p
	}
	created := map[string]string{} // normalized link path -> as-written path
	for i, sec := range sections {
		for _, p := range []string{sec.oldPath, sec.newPath} {
			if p == "" {
				continue
			}
			np := norm(p)
			for link, orig := range created {
				if strings.HasPrefix(np, link+"/") {
					return invalidPatch(fmt.Sprintf("section %d: path %q lies beneath symlink %q created earlier in the same submission", i+1, p, orig))
				}
				if np == link {
					replaces := sec.newMode == modeSymlink && p == sec.newPath
					deletes := sec.isDelete && p == sec.oldPath
					if !replaces && !deletes {
						return invalidPatch(fmt.Sprintf("section %d: path %q is a symlink created earlier in the same submission; refusing to write through it", i+1, p))
					}
				}
			}
		}
		if sec.newMode == modeSymlink && sec.newPath != "" {
			created[norm(sec.newPath)] = sec.newPath
		}
	}
	return nil
}

// fsCaseInsensitive reports whether dir's filesystem matches file names
// case-insensitively, probed with a temporary file that is removed again.
// When the probe itself fails (permissions, a leftover name collision) it
// fails closed and reports true, keeping chain matching strict.
func fsCaseInsensitive(dir string) bool {
	name := fmt.Sprintf(".broker-case-probe-%d", os.Getpid())
	probe := filepath.Join(dir, name+"-Aa")
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return true
	}
	f.Close()
	defer os.Remove(probe)
	_, err = os.Stat(filepath.Join(dir, name+"-aA"))
	return err == nil
}

// checkWorktreeChains verifies, against the current host worktree, that no
// patch path crosses a pre-existing symlink pointing outside the worktree,
// and that no path being written sits on top of an on-disk symlink (unless
// the patch replaces it with a new symlink, which git applies by removing
// the old link first). Called after any branch checkout and before any
// patch is applied.
func checkWorktreeChains(repoPath string, sections []patchSection) error {
	root, err := filepath.EvalSymlinks(repoPath)
	if err != nil {
		return toolErr(CodeInvalidArg, fmt.Sprintf("resolve repo path: %v", err))
	}
	for _, sec := range sections {
		for _, p := range []string{sec.oldPath, sec.newPath} {
			if p == "" {
				continue
			}
			written := p == sec.newPath && sec.newMode != modeSymlink
			if err := checkOneChain(root, repoPath, p, written); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkOneChain checks one repo-relative path against the worktree's
// symlink layout.
func checkOneChain(root, repoPath, rel string, written bool) error {
	for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
		full := filepath.Join(repoPath, filepath.FromSlash(dir))
		if fi, err := os.Lstat(full); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			resolved, rerr := filepath.EvalSymlinks(full)
			if rerr != nil || !withinRoot(root, resolved) {
				return toolErr(CodeInvalidArg, fmt.Sprintf("path %q crosses symlink %q which points outside the worktree", rel, dir))
			}
		}
	}
	if written {
		full := filepath.Join(repoPath, filepath.FromSlash(rel))
		if fi, err := os.Lstat(full); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return toolErr(CodeInvalidArg, fmt.Sprintf("path %q exists on disk as a symlink; refusing to write through it", rel))
		}
	}
	return nil
}

// withinRoot reports whether p is root or inside it.
func withinRoot(root, p string) bool {
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

// walkSymlinkTarget resolves target (slash-separated, relative to startDir)
// on disk, following symlinks, and returns the final absolute position. The
// walk fails as soon as it leaves root. Components missing on disk are
// appended textually — past a missing component the link is dangling on
// disk anyway, and the lexical pre-check already confines that remainder.
// depth bounds symlink following against cycles. Shared by the archive
// extraction re-validation (archive.go) and the post-apply created-link
// check (checkCreatedSymlinkTargets).
func walkSymlinkTarget(root, startDir, target string, depth int) (string, error) {
	if depth > 40 {
		return "", fmt.Errorf("too many levels of symlinks")
	}
	cur := startDir
	for _, c := range strings.Split(target, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
		default:
			next := filepath.Join(cur, c)
			fi, err := os.Lstat(next)
			if err != nil {
				if os.IsNotExist(err) {
					cur = next
					break
				}
				return "", err
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				t2, err := os.Readlink(next)
				if err != nil {
					return "", err
				}
				res, err := walkJumpTarget(root, next, t2, depth+1)
				if err != nil {
					return "", err
				}
				cur = res
				break
			}
			cur = next
		}
		if !withinRoot(root, cur) {
			return "", fmt.Errorf("resolves outside the root at component %q", c)
		}
	}
	return cur, nil
}

// walkJumpTarget resolves one symlink hop: the link at linkPath (absolute)
// points at target (raw Readlink text). Relative targets resolve from the
// link's directory. Absolute targets must land inside root: one outside root
// is an escape and is rejected outright, while one inside root is re-walked
// from the root so symlinks along it are still followed. depth is already
// incremented by the caller and bounds hop chains against cycles.
func walkJumpTarget(root, linkPath, target string, depth int) (string, error) {
	t := filepath.FromSlash(filepath.ToSlash(target))
	if filepath.IsAbs(t) {
		abs := filepath.Clean(t)
		if !withinRoot(root, abs) {
			return "", fmt.Errorf("absolute target %q leaves the root", target)
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return "", err
		}
		return walkSymlinkTarget(root, root, filepath.ToSlash(rel), depth)
	}
	return walkSymlinkTarget(root, filepath.Dir(linkPath), filepath.ToSlash(target), depth)
}

// checkCreatedSymlinkTargets verifies, against the current worktree, that
// every symlink the submission has created so far (paths in links) resolves
// on disk inside the repo. It runs after each commit's apply, before the
// commit, so no committed state ever contains an escaping link; callers roll
// back on failure. The per-section lexical check (validateSymlinkTarget)
// validates each target in isolation and cannot see compositions — a chain
// of individually in-root links can resolve outside the worktree (e.g.
// dir/s -> ../../x cleans to "x", then dir/l -> s/../../../evil cleans to
// "evil" but on disk walks through s and climbs out) — and the pre-apply
// chain checks cannot see links the submission itself creates. The link's
// parent is resolved on disk (EvalSymlinks), so a link that landed at a
// redirected location — through an earlier link or a case-colliding name on
// a case-insensitive filesystem — is validated where it actually lives.
func checkCreatedSymlinkTargets(repoPath string, links map[string]struct{}) error {
	if len(links) == 0 {
		return nil
	}
	root, err := filepath.EvalSymlinks(repoPath)
	if err != nil {
		return fmt.Errorf("resolve repo path: %w", err)
	}
	for p := range links {
		full := filepath.Join(repoPath, filepath.FromSlash(p))
		fi, err := os.Lstat(full)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue // deleted or replaced by a later section
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(full))
		if err != nil {
			return invalidPatch(fmt.Sprintf("symlink %q: cannot resolve its parent directory: %v", p, err))
		}
		if !withinRoot(root, parent) {
			return invalidPatch(fmt.Sprintf("symlink %q was created outside the worktree through a redirected parent", p))
		}
		target, err := os.Readlink(full)
		if err != nil {
			return invalidPatch(fmt.Sprintf("symlink %q: %v", p, err))
		}
		pos, err := walkSymlinkTarget(root, parent, filepath.ToSlash(target), 0)
		if err != nil {
			return invalidPatch(fmt.Sprintf("symlink %q target %q does not stay inside the worktree: %v", p, target, err))
		}
		if !withinRoot(root, pos) {
			return invalidPatch(fmt.Sprintf("symlink %q target %q resolves outside the worktree", p, target))
		}
	}
	return nil
}
