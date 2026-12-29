package tools

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Bootstrap archive mode (ADR 0010): initial imports too large for
// apply_commits patches (4 MiB/patch, 16 MiB/call) travel as ONE tar.gz
// archive over the data plane, are hardened on extraction under the
// configured archive.* caps, and land as a single squashed commit through
// the same bootstrap guards apply_commits uses.

// BootstrapImportInput is the input for the bootstrap_import tool. The
// first call carries archive *metadata* only; the broker answers
// upload_required with a single-use upload URL and an opaque request
// state; the harness streams the archive bytes to that URL and retries
// with request_state set. The retry's other fields are ignored — the
// server-side pending request is authoritative.
type BootstrapImportInput struct {
	repoInput
	Branch        string              `json:"branch,omitempty" jsonschema:"Branch to commit onto. Required on the first (metadata) call; created if missing. Ignored on retry."`
	Message       string              `json:"message,omitempty" jsonschema:"Commit message for the single squashed import commit. Required on the first call; ignored on retry."`
	AllowNonempty bool                `json:"allow_nonempty,omitempty" jsonschema:"Allow importing into a non-empty repository (existing refs are snapshotted to backup refs first, the worktree is restarted from empty, and the override is audited). Ignored on retry."`
	RequestState  string              `json:"request_state,omitempty" jsonschema:"Opaque state from a previous upload_required response. Set it on the retry after streaming the archive to its upload URL."`
	Archive       dataplane.PatchMeta `json:"archive,omitempty" jsonschema:"Declared archive metadata: file name, compressed size, sha256. Required on the first call; ignored on retry."`
}

// BootstrapImportOutput is the result of the bootstrap_import tool.
type BootstrapImportOutput struct {
	Status       string             `json:"status" jsonschema:"'upload_required' when the broker awaits the archive upload; 'applied' when the import commit was created."`
	RequestState string             `json:"request_state,omitempty" jsonschema:"Opaque state to echo back on the retry after the archive is uploaded."`
	Upload       *UploadInstruction `json:"upload,omitempty" jsonschema:"Single-use upload URL for the archive (upload_required only)."`
	Branch       string             `json:"branch,omitempty" jsonschema:"Branch that was committed onto (applied only)."`
	HeadSHA      string             `json:"head_sha,omitempty" jsonschema:"New host HEAD commit sha (applied only; differs from any client sha by design)."`
	TreeSHA      string             `json:"tree_sha,omitempty" jsonschema:"New host HEAD tree sha (applied only) — verify the client tree against this with a single tree-hash comparison."`
	Files        int                `json:"files,omitempty" jsonschema:"Number of files imported from the archive (applied only)."`
	BackupRef    string             `json:"backup_ref,omitempty" jsonschema:"Backup ref prefix created before a non-empty import (allow_nonempty)."`
}

// bootstrapImport imports one tar.gz archive as a single squashed commit,
// via the upload data plane. All-or-nothing: extraction is fully validated
// before any host mutation, and any failure during the apply rolls back
// through the same bootstrap rollback apply_commits uses.
func bootstrapImport(d *Deps, tokenID string) mcp.ToolHandlerFor[BootstrapImportInput, BootstrapImportOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in BootstrapImportInput) (*mcp.CallToolResult, BootstrapImportOutput, error) {
		var out BootstrapImportOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		if d.DataPlane == nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "data plane is not configured on this broker"}
		}

		if in.RequestState != "" {
			// Retry step: verify the upload, extract under the caps,
			// then apply. The stored pending request is authoritative.
			pend, artifactPath, err := d.DataPlane.CompleteUploadArtifact(tokenID, repo.ID, in.RequestState)
			if err != nil {
				return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: err.Error()}
			}
			defer os.Remove(artifactPath)
			if len(pend.Commits) != 1 {
				return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "pending request is not a single-archive import"}
			}
			message := pend.Commits[0].Message

			// Extract into a broker-owned temp dir (0700, outside the
			// scan roots, named dl-* so the startup orphan sweep reaps it
			// after a crash). Fully validated before any host mutation.
			destDir, err := os.MkdirTemp(d.DataPlane.Dir(), "dl-extract-")
			if err != nil {
				return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "create extract dir: " + err.Error()}
			}
			defer os.RemoveAll(destDir)
			files, err := extractArchive(artifactPath, destDir, d.Archive.FileMaxBytes(), d.Archive.TotalMaxBytes(), d.Archive.EntryCap())
			if err != nil {
				return nil, out, err
			}
			return d.finishArchiveImport(ctx, repo, tokenID, pend.Branch, message, pend.AllowNonempty, destDir, files, out)
		}

		// Metadata step: validate the declared metadata, then hand out
		// the single-use upload URL. No archive bytes have arrived yet.
		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}
		if strings.TrimSpace(in.Message) == "" {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "message must not be empty"}
		}
		if len(in.Message) > maxCommitMessageBytes {
			return nil, out, &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("message exceeds the %d byte limit", maxCommitMessageBytes)}
		}
		if len(in.Archive.Name) > maxPatchNameBytes {
			return nil, out, &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("archive name exceeds the %d byte limit", maxPatchNameBytes)}
		}
		if in.Archive.Size <= 0 {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "archive size must be positive"}
		}
		if cap := d.Archive.UploadMaxBytes(); in.Archive.Size > cap {
			return nil, out, &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("declared archive size %d exceeds the %d byte compressed cap (archive.upload_max_mb)", in.Archive.Size, cap)}
		}
		if !sha256HexPattern.MatchString(in.Archive.SHA256) {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "archive sha256 must be 64 hex characters"}
		}
		state, instr, err := d.DataPlane.BeginArchiveUpload(tokenID, repo.ID, "bootstrap_import", in.Branch, in.Message, in.AllowNonempty, in.Archive)
		if err != nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "begin upload: " + err.Error()}
		}
		out.Status = "upload_required"
		out.RequestState = state
		out.Upload = &UploadInstruction{
			PatchIndex: 0,
			Name:       in.Archive.Name,
			URL:        instr.URL,
			ExpiresAt:  instr.ExpiresAt.UTC().Format(time.RFC3339),
		}
		return nil, out, nil
	}
}

// finishArchiveImport runs the locked apply step: branch validation,
// clean-tree requirement, then the archive bootstrap itself.
func (d *Deps) finishArchiveImport(ctx context.Context, repo repos.Repo, tokenID, branch, message string, allowNonempty bool, extractDir string, files []string, out BootstrapImportOutput) (*mcp.CallToolResult, BootstrapImportOutput, error) {
	defer d.lock(repo.ID)()
	if err := d.checkBranchName(ctx, repo, branch); err != nil {
		return nil, out, err
	}
	// Write operations require a clean host tree: checkouts must be safe
	// and rollbacks must restore the exact prior state.
	if err := d.requireClean(ctx, repo); err != nil {
		return nil, out, err
	}
	out, err := d.runArchiveBootstrap(ctx, repo, tokenID, branch, message, allowNonempty, extractDir, files, out)
	if err != nil {
		return nil, out, err
	}
	out.Status = "applied"
	return nil, out, nil
}

// runArchiveBootstrap commits the extracted tree as a single squashed
// commit, under the same guards runBootstrap applies to patch replays: a
// non-empty repo is refused unless allowNonempty is set, in which case all
// existing refs are snapshotted to backup refs first (audited loudly) and
// the branch is restarted from empty. Imports whose paths collide with
// pre-existing ignored files are refused before any mutation
// (checkImportCollisions): the import stages with add -f and resets the
// worktree from the import commit, so a collision would overwrite the
// operator's file on success and delete it on rollback. Any failure after
// the first mutation rolls back through rollbackBootstrap.
func (d *Deps) runArchiveBootstrap(ctx context.Context, repo repos.Repo, tokenID, branch, message string, allowNonempty bool, extractDir string, files []string, out BootstrapImportOutput) (BootstrapImportOutput, error) {
	out.Branch = branch

	countRes, err := d.git(ctx, repo, "rev-list", "--all", "--count")
	if err != nil {
		return out, err
	}
	hadCommits := strings.TrimSpace(countRes.Stdout) != "0"
	if hadCommits && !allowNonempty {
		return out, &gitx.Error{
			Code:    CodeInvalidArg,
			Message: "refusing to bootstrap into a non-empty repository; pass allow_nonempty=true to override (existing refs are snapshotted to backup refs first and the override is audited)",
		}
	}

	// Refuse imports whose paths collide with pre-existing ignored files,
	// before any mutation (see checkImportCollisions).
	if err := d.checkImportCollisions(ctx, repo, files); err != nil {
		return out, err
	}

	// Snapshot the pre-import state for rollback.
	origSymref := d.currentSymref(ctx, repo) // full ref; "" when detached
	origSHA, origErr := d.resolveBranch(ctx, repo, branch)
	origExisted := origErr == nil
	origDetachedSHA := ""
	if origSymref == "" {
		if res, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD"); err == nil {
			origDetachedSHA = trimLine(res.Stdout)
		}
	}

	// Files the archive adds that do not exist on the host yet: exactly
	// the set a rollback may delete. Pre-existing files — e.g. an ignored
	// operator file the clean-tree check cannot see — must survive a
	// rollback. Computed before any mutation, while the original worktree
	// is still intact (the override restart below empties it).
	addedPaths := missingPaths(repo.Path, files)

	// Rollback runs on a fresh context (the original may be canceled — the
	// reason rollback is needed) and is armed only once mutation starts.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 2*d.Git.Timeout)
	defer cancelCleanup()
	mutated := false
	ok := false
	defer func() {
		if mutated && !ok {
			d.rollbackBootstrap(cleanupCtx, repo, branch, origSymref, origDetachedSHA, origExisted, origSHA, hadCommits, addedPaths)
		}
	}()

	if hadCommits {
		backupRef, n, err := d.backupRefs(ctx, repo, tokenID)
		if err != nil {
			return out, err
		}
		out.BackupRef = backupRef
		// Audited loudly: an override import moved every ref.
		d.Audit.Log(audit.Event{
			Token:  tokenID,
			Repo:   repo.ID,
			Tool:   "bootstrap_import",
			Status: "ok",
			Params: map[string]any{"bootstrap_override": true, "backup_ref": backupRef, "refs_backed_up": n},
		})

		// Restart the target branch from empty: checkout (or create) it,
		// empty the index and worktree, and delete the branch ref so the
		// import commit becomes a fresh root. Everything previous is safe
		// in the backup namespace.
		if origExisted {
			if err := d.checkIgnoredOverwrite(ctx, repo, "refs/heads/"+branch); err != nil {
				return out, err
			}
			if _, err := d.git(ctx, repo, d.disarmArgs("checkout", "-q", branch)...); err != nil {
				return out, err
			}
		} else {
			if _, err := d.git(ctx, repo, d.disarmArgs("checkout", "-q", "-b", branch)...); err != nil {
				return out, err
			}
		}
		mutated = true
		if _, err := d.git(ctx, repo, d.disarmArgs("read-tree", "--empty")...); err != nil {
			return out, err
		}
		if _, err := d.git(ctx, repo, d.disarmArgs("clean", "-fdq")...); err != nil {
			return out, err
		}
		if _, err := d.git(ctx, repo, d.disarmArgs("update-ref", "-d", "refs/heads/"+branch)...); err != nil {
			return out, err
		}
	} else if origSymref != "refs/heads/"+branch {
		// Empty repo: move HEAD onto the target branch (unborn); the
		// import commit creates it.
		if _, err := d.git(ctx, repo, d.disarmArgs("checkout", "-q", "-b", branch)...); err != nil {
			return out, err
		}
		mutated = true
	}

	// Stage the extracted tree exactly as it is — -f so ignore rules
	// cannot silently drop imported files (the client verifies the tree
	// hash afterwards, so a silently dropped file would mismatch). Modes
	// and symlinks follow the platform git semantics (core.filemode /
	// core.symlinks), the same degradation any git operation shows there.
	mutated = true
	if _, err := d.git(ctx, repo, d.disarmArgs("--work-tree="+extractDir, "add", "-f", "-A")...); err != nil {
		return out, err
	}
	// The executor environment carries no GIT_AUTHOR_DATE /
	// GIT_COMMITTER_DATE, so git stamps fresh timestamps. Identity: repo-
	// local fields win, unset fields are pinned to the configured host
	// identity (identityArgs). Signing is disabled and hooks are disarmed.
	idArgs := d.identityArgs(ctx, repo)
	commitArgs := append(append([]string{}, idArgs...), "-c", "commit.gpgsign=false")
	commitArgs = append(commitArgs, d.disarmArgs("commit", "-q", "-m", message)...)
	if _, err := d.git(ctx, repo, commitArgs...); err != nil {
		return out, err
	}
	headRes, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return out, err
	}
	treeRes, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		return out, err
	}
	// Populate the host worktree from the new commit (it was emptied by
	// the restart above).
	if _, err := d.git(ctx, repo, d.disarmArgs("reset", "--hard", "-q")...); err != nil {
		return out, err
	}
	ok = true

	out.HeadSHA = trimLine(headRes.Stdout)
	out.TreeSHA = trimLine(treeRes.Stdout)
	out.Files = len(files)
	return out, nil
}

// checkImportCollisions refuses an archive import whose entries collide with
// pre-existing ignored files in the host worktree, before any mutation. The
// import stages the whole archive with `add -f` (ignore rules bypassed) and
// later resets the worktree from the import commit, so a colliding path would
// overwrite the operator's ignored file on success — and a failed import's
// rollback would delete it: reset --hard removes worktree files that are
// staged but absent from the original commit. Ignored files are invisible to
// the clean-tree check, so they need their own guard, mirroring the
// checkIgnoredOverwrite protection of checkouts. Matching folds case on
// case-insensitive filesystems (fsCaseInsensitive), where names differing
// only in case collide on disk, and checks both directions: an archive entry
// at or beneath an ignored path, and an ignored path beneath an archive entry
// (the import would replace the directory holding it with a file or symlink).
func (d *Deps) checkImportCollisions(ctx context.Context, repo repos.Repo, files []string) error {
	sres, err := d.git(ctx, repo, "status", "--porcelain", "-z", "--ignored")
	if err != nil {
		return err
	}
	fold := fsCaseInsensitive(repo.Path)
	norm := func(p string) string {
		p = strings.TrimSuffix(p, "/")
		if fold {
			p = strings.ToLower(p)
		}
		return p
	}
	imported := make(map[string]struct{}, len(files))
	for _, f := range files {
		imported[norm(f)] = struct{}{}
	}
	ignored := make(map[string]string) // normalized path → as reported by git
	for _, rec := range strings.Split(sres.Stdout, "\x00") {
		if !strings.HasPrefix(rec, "!! ") {
			continue
		}
		p := rec[len("!! "):]
		ignored[norm(p)] = p
	}
	hits := make(map[string]string) // normalized ignored path → as reported
	for f := range imported {
		if _, ok := ignored[f]; ok {
			hits[f] = ignored[f]
		}
		for _, a := range pathAncestors(f) {
			if rep, ok := ignored[a]; ok {
				hits[a] = rep
				break
			}
		}
	}
	for p, rep := range ignored {
		for _, a := range pathAncestors(p) {
			if _, ok := imported[a]; ok {
				hits[p] = rep
				break
			}
		}
	}
	if len(hits) == 0 {
		return nil
	}
	list := make([]string, 0, len(hits))
	for _, rep := range hits {
		list = append(list, rep)
	}
	sort.Strings(list)
	return &gitx.Error{
		Code:    CodeHostDirty,
		Message: fmt.Sprintf("import would overwrite %d ignored file(s) (e.g. %q); move or remove them first", len(list), list[0]),
	}
}

// pathAncestors returns the proper ancestor directories of a slash-separated
// repo-relative path, nearest first ("a/b/c" → "a/b", "a").
func pathAncestors(p string) []string {
	var out []string
	for i := strings.LastIndex(p, "/"); i > 0; i = strings.LastIndex(p[:i], "/") {
		out = append(out, p[:i])
	}
	return out
}

// errArchiveStreamCap is returned by streamCapReader once the decompressed
// byte budget is exhausted; extractArchive maps it to a too-large refusal.
var errArchiveStreamCap = errors.New("archive decompressed stream cap exceeded")

// archiveEntryStreamAllowance is the per-entry decompressed-byte allowance
// the stream cap grants beyond the content caps: one 512-byte tar header,
// up to 512 bytes of padding, and the PAX/GNU metadata headers (long path
// or link names) attached to the entry.
const archiveEntryStreamAllowance = 8192

// streamCapReader bounds the total number of decompressed bytes read from
// the gzip stream. Every byte the tar reader consumes — entry headers,
// file content, padding, and the PAX/GNU metadata headers it processes
// internally — flows through this reader, so the cap bounds the
// decompression work an archive can force no matter how the bytes are
// labelled. Once the budget is exhausted, a one-byte probe distinguishes a
// stream that ended exactly at the cap (clean EOF) from one that continues
// (refusal).
type streamCapReader struct {
	r         io.Reader
	remaining int64
}

func (s *streamCapReader) Read(p []byte) (int, error) {
	if s.remaining <= 0 {
		var probe [1]byte
		n, err := s.r.Read(probe[:])
		if n == 0 && err == io.EOF {
			return 0, io.EOF
		}
		return 0, errArchiveStreamCap
	}
	if int64(len(p)) > s.remaining {
		p = p[:s.remaining]
	}
	n, err := s.r.Read(p)
	s.remaining -= int64(n)
	return n, err
}

// extractArchive streams the tar.gz at archivePath into destDir (created by
// the caller), validating every entry against the same hardening rules the
// patch path enforces: repo-relative paths (validateWritePath: no traversal,
// no .git internals, no .gitmodules, no backslashes or colons), the mode
// whitelist
// (100644/100755/120000 — gitlinks, devices, fifos and hardlinks are
// rejected), and symlink targets that stay inside the tree
// (validateSymlinkTarget). Size caps are enforced from the tar header
// sizes — which in the tar format are the true expanded sizes, so a header
// cannot lie — before anything is written, with a LimitReader as
// defense-in-depth. Two further caps bound what the size caps do not see:
// maxEntries bounds the number of tar headers processed (empty entries add
// zero content bytes but each still costs a creation), and a derived
// decompressed-stream cap bounds every byte the gzip/tar layer reads,
// including the PAX/GNU metadata headers the tar reader consumes
// internally. Returns the extracted repo-relative paths in archive order
// (the set a rollback may delete). Any failure removes destDir.
func extractArchive(archivePath, destDir string, fileCap, totalCap int64, maxEntries int) ([]string, error) {
	fail := func(err error) ([]string, error) {
		os.RemoveAll(destDir)
		return nil, err
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return fail(fmt.Errorf("open archive: %w", err))
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fail(&gitx.Error{Code: CodeInvalidArg, Message: "archive is not gzip-compressed (want tar.gz)"})
	}
	defer gz.Close()
	// The stream cap bounds all decompressed bytes — headers, content,
	// padding and metadata alike — derived from the content caps plus a
	// per-entry allowance; maxEntries bounds the header count separately.
	streamCap := totalCap + int64(maxEntries)*archiveEntryStreamAllowance
	tr := tar.NewReader(&streamCapReader{r: gz, remaining: streamCap})

	var files []string
	var symlinks []extractSymlink
	var total int64
	var entries int
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, errArchiveStreamCap) {
				return fail(&gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("archive decompresses past the %d byte stream cap (derived from archive.total_max_mb and archive.max_entries)", streamCap)})
			}
			return fail(&gitx.Error{Code: CodeInvalidArg, Message: "corrupt tar archive: " + err.Error()})
		}
		entries++
		if entries > maxEntries {
			return fail(&gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("archive has more than %d entries (archive.max_entries)", maxEntries)})
		}
		// Archive metadata entries carry no file content: git archive
		// emits a pax_global_header ('g') recording the commit sha, and
		// PAX/GNU longname headers ('x', 'L', 'K') may appear too.
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue
		}
		name := hdr.Name
		// Tolerate the common leading "./" tar convention; anything else
		// unusual is rejected by validateRepoPath below.
		name = strings.TrimPrefix(name, "./")
		// Directory entries conventionally carry a trailing slash.
		if hdr.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if name == "" {
			continue // the "./" directory entry itself
		}
		if err := validateWritePath(name); err != nil {
			return fail(err)
		}
		// No entry may be created beneath a symlink an earlier entry
		// placed: MkdirAll/OpenFile/os.Symlink resolve parents through
		// such links, which would redirect the creation outside destDir
		// even though the entry name itself is clean.
		if err := checkExtractParents(destDir, name); err != nil {
			return fail(err)
		}
		// Caps are checked from the header — in tar, hdr.Size IS the
		// expanded size, so this rejects bombs before writing a byte.
		if hdr.Size < 0 {
			return fail(&gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("entry %q has a negative size", name)})
		}
		if hdr.Size > fileCap {
			return fail(&gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("entry %q expands to %d bytes, over the %d byte per-file cap (archive.file_max_mb)", name, hdr.Size, fileCap)})
		}
		total += hdr.Size
		if total > totalCap {
			return fail(&gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("archive expands past the %d byte total cap (archive.total_max_mb) at entry %q", totalCap, name)})
		}

		full := filepath.Join(destDir, filepath.FromSlash(name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(full, 0o700); err != nil {
				return fail(fmt.Errorf("mkdir %q: %w", name, err))
			}
			continue
		case tar.TypeReg, tar.TypeRegA:
			mode := modeFile
			if hdr.Mode&0o111 != 0 {
				mode = modeExec
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				return fail(fmt.Errorf("mkdir for %q: %w", name, err))
			}
			wf, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return fail(fmt.Errorf("create %q: %w", name, err))
			}
			// Defense-in-depth under the header check: cap the bytes
			// actually read per entry.
			n, copyErr := io.Copy(wf, io.LimitReader(tr, fileCap+1))
			closeErr := wf.Close()
			if copyErr != nil || closeErr != nil {
				return fail(fmt.Errorf("extract %q: %v %v", name, copyErr, closeErr))
			}
			if n > fileCap {
				return fail(&gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("entry %q exceeds the %d byte per-file cap", name, fileCap)})
			}
			if n != hdr.Size {
				return fail(&gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("entry %q is truncated (declared %d bytes, read %d)", name, hdr.Size, n)})
			}
			if mode == modeExec && runtime.GOOS != "windows" {
				if err := os.Chmod(full, 0o755); err != nil {
					return fail(fmt.Errorf("chmod %q: %w", name, err))
				}
			}
		case tar.TypeSymlink:
			if err := validateSymlinkTarget(name, hdr.Linkname); err != nil {
				return fail(&gitx.Error{Code: CodeInvalidArg, Message: err.Error()})
			}
			// Collected for the post-extraction re-validation below: the
			// lexical check validates each target in isolation and cannot
			// see compositions with the other links this archive creates.
			symlinks = append(symlinks, extractSymlink{name: name, target: hdr.Linkname})
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				return fail(fmt.Errorf("mkdir for %q: %w", name, err))
			}
			if err := os.Symlink(hdr.Linkname, full); err != nil {
				// Windows without developer mode cannot create symlinks;
				// degrade the way git itself does there (core.symlinks=false):
				// a regular file containing the target text.
				if runtime.GOOS != "windows" {
					return fail(fmt.Errorf("symlink %q: %w", name, err))
				}
				slog.Warn("bootstrap_import: symlink degraded to regular file on Windows", "entry", name, "error", err)
				if err := os.WriteFile(full, []byte(hdr.Linkname), 0o600); err != nil {
					return fail(fmt.Errorf("write degraded symlink %q: %w", name, err))
				}
			}
		default:
			return fail(&gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("entry %q has unsupported tar type %c (only regular files, directories and symlinks are accepted; hardlinks, devices and fifos are not)", name, hdr.Typeflag)})
		}
		files = append(files, name)
	}
	// Re-validate every extracted symlink against the finished tree: each
	// target must resolve on disk inside destDir, following the symlinks
	// the archive itself created. Runs once extraction is complete, when no
	// further entries can appear.
	if err := checkExtractSymlinkTargets(destDir, symlinks); err != nil {
		return fail(err)
	}
	if len(files) == 0 {
		return fail(&gitx.Error{Code: CodeInvalidArg, Message: "archive contains no files"})
	}
	return files, nil
}

// extractSymlink is one symlink entry collected during extraction for the
// post-extraction target re-validation.
type extractSymlink struct {
	name   string
	target string
}

// checkExtractParents rejects an entry whose parent path crosses a symlink
// created by an earlier entry of the same archive. destDir is created fresh
// by the caller, so any symlink under it was placed by this archive, and git
// trees never contain entries beneath a symlink path — legitimate archives
// are unaffected. Each component is checked with Lstat (which does not
// follow links), so the check also holds on case-insensitive filesystems,
// where a later entry's name can collide with an earlier link's name.
func checkExtractParents(destDir, name string) error {
	dir := path.Dir(name)
	if dir == "." {
		return nil
	}
	cur := ""
	for _, seg := range strings.Split(dir, "/") {
		cur = path.Join(cur, seg)
		fi, err := os.Lstat(filepath.Join(destDir, filepath.FromSlash(cur)))
		if err != nil {
			if os.IsNotExist(err) {
				// Nothing can exist beneath a missing directory.
				return nil
			}
			return fmt.Errorf("check parent of entry %q: %w", name, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("entry %q lies beneath symlink %q created by an earlier archive entry", name, cur)}
		}
	}
	return nil
}

// checkExtractSymlinkTargets re-validates every extracted symlink against
// the finished tree: its target must resolve on disk inside destDir,
// following the symlinks the archive itself created. The per-entry lexical
// check (validateSymlinkTarget) validates each target in isolation and
// cannot see compositions — a chain of individually in-root links can
// resolve outside the tree (e.g. dir/s -> ../../x stays lexical after
// cleaning, then dir/l -> s/../../../evil cleans to "evil" but on disk
// walks through s and climbs out). Running once extraction is complete,
// a component missing on disk means the rest of the target resolves purely
// textually (no further entries can appear beneath it).
func checkExtractSymlinkTargets(destDir string, symlinks []extractSymlink) error {
	if len(symlinks) == 0 {
		return nil
	}
	root, err := filepath.EvalSymlinks(destDir)
	if err != nil {
		return fmt.Errorf("resolve extract dir: %w", err)
	}
	for _, sl := range symlinks {
		start := filepath.Join(root, filepath.FromSlash(path.Dir(sl.name)))
		pos, err := walkSymlinkTarget(root, start, sl.target, 0)
		if err != nil {
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("symlink %q target %q does not stay inside the tree: %v", sl.name, sl.target, err)}
		}
		if !withinRoot(root, pos) {
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("symlink %q target %q resolves outside the tree", sl.name, sl.target)}
		}
	}
	return nil
}
