package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Size limits for apply_commits payloads. The config schema is frozen, so
// these live here rather than in the config. Compressed sizes are enforced
// at metadata time (declared sizes) and again at the HTTP layer (actual
// bytes); binary RESULT sizes are enforced after upload, when the patches
// are parsed (parseAllPatches → checkBinaryResultCaps), before any mutation.
const (
	maxApplyCommits       = 100
	maxPatchBytes         = 128 << 20 // per commit patch (compressed bytes)
	maxTotalPatchBytes    = 256 << 20 // per call (compressed bytes)
	maxCommitMessageBytes = 64 << 10  // per commit message
	maxTotalMessageBytes  = 1 << 20   // all commit messages in one call
	maxPatchNameBytes     = 255       // declared patch file name
	maxMimeTypeBytes      = 127       // declared patch MIME type

	// Binary result caps. A small compressed binary patch can inflate on
	// apply (git binary payloads are zlib-deflated and delta-encoded), so
	// the compressed caps above do not bound what lands on disk. Each
	// binary section's result size (literal header / delta dst_size) is
	// capped per file and summed per call. 100 MiB matches GitHub's hard
	// block on pushes; Git LFS is not supported.
	maxBinaryResultBytes      = 100 << 20 // per binary section (file)
	maxTotalBinaryResultBytes = 1 << 30   // per call, summed over sections
	maxBinaryProgramBytes     = 100 << 20 // declared delta program size (memory defense)
)

// maxConcurrentApplies caps how many apply_commits retry sections may hold
// buffered patches at once. CompleteUpload reads every patch of a call into
// memory (up to maxTotalPatchBytes) before the per-repo lock is taken, so
// without a global bound, parallel calls on different repos multiply peak
// memory — the per-repo lock alone cannot help here.
const maxConcurrentApplies = 2

// applySem is the global semaphore bounding in-flight apply sections.
var applySem = make(chan struct{}, maxConcurrentApplies)

// acquireApplySlot takes one global apply slot, waiting until one frees or
// the context is cancelled. The returned func releases the slot.
func acquireApplySlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case applySem <- struct{}{}:
		return func() { <-applySem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ApplyCommitsInput is the input for the apply_commits tool. The first call
// carries commit *metadata* only; the broker answers
// upload_required with single-use upload URLs and an opaque request state;
// the harness streams the patch bytes to those URLs and retries with
// request_state set. The retry's branch/base_sha/commits are ignored — the
// server-side pending request is authoritative.
type ApplyCommitsInput struct {
	repoInput
	Branch        string                 `json:"branch,omitempty" jsonschema:"Branch to commit onto. Required on the first (metadata) call; must already exist (create_branch) unless bootstrapping (empty base_sha). Ignored on retry."`
	BaseSHA       string                 `json:"base_sha,omitempty" jsonschema:"Host HEAD commit sha the client based its work on. Empty string means bootstrap. Required on the first call; ignored on retry."`
	AllowNonempty bool                   `json:"allow_nonempty,omitempty" jsonschema:"Bootstrap only: allow replaying into a non-empty repository (existing refs are snapshotted to backup refs first). Audited."`
	RequestState  string                 `json:"request_state,omitempty" jsonschema:"Opaque state from a previous upload_required response. Set it on the retry after streaming every patch to its upload URL."`
	Commits       []dataplane.CommitMeta `json:"commits,omitempty" jsonschema:"Declared commit metadata: message plus patch name/size/sha256. Required on the first call; ignored on retry."`
}

// UploadInstruction tells the harness where to stream one patch file.
type UploadInstruction struct {
	PatchIndex int    `json:"patch_index" jsonschema:"Index into the commits list this URL is for."`
	Name       string `json:"name" jsonschema:"Declared patch file name."`
	URL        string `json:"url" jsonschema:"Single-use upload URL; PUT the raw patch bytes here (bearer auth required)."`
	ExpiresAt  string `json:"expires_at" jsonschema:"RFC 3339 expiry of the upload URL."`
}

// ApplyCommitResult is the host-side result of one replayed commit.
type ApplyCommitResult struct {
	Index     int    `json:"index" jsonschema:"Position in the submitted commits list."`
	CommitSHA string `json:"commit_sha" jsonschema:"Host commit sha (differs from the client's sha by design — the host re-authors)."`
	TreeSHA   string `json:"tree_sha" jsonschema:"Host tree sha after this commit; compare with the client's per-commit tree shas to verify the chain."`
}

// ApplyCommitsOutput is the result of the apply_commits tool.
type ApplyCommitsOutput struct {
	Status       string              `json:"status" jsonschema:"'upload_required' when the broker awaits patch uploads; 'applied' when the commits were replayed."`
	RequestState string              `json:"request_state,omitempty" jsonschema:"Opaque state to echo back on the retry after all patches are uploaded."`
	Uploads      []UploadInstruction `json:"uploads,omitempty" jsonschema:"Single-use upload URLs, one per patch."`
	Branch       string              `json:"branch,omitempty" jsonschema:"Branch that was committed onto (applied only)."`
	BaseSHA      string              `json:"base_sha,omitempty" jsonschema:"Echo of the effective base_sha (applied only; empty for bootstrap)."`
	HeadSHA      string              `json:"head_sha,omitempty" jsonschema:"New host HEAD commit sha (applied only)."`
	TreeSHA      string              `json:"tree_sha,omitempty" jsonschema:"New host HEAD tree sha (applied only)."`
	Applied      int                 `json:"applied,omitempty" jsonschema:"Number of commits applied."`
	Commits      []ApplyCommitResult `json:"commits,omitempty" jsonschema:"Per-commit host shas, in order (applied only)."`
	Bootstrap    bool                `json:"bootstrap,omitempty" jsonschema:"True when this call bootstrapped an empty repo/branch."`
	BackupRef    string              `json:"backup_ref,omitempty" jsonschema:"Backup ref prefix created before a non-empty bootstrap."`
}

// commitWork is one commit to replay with its patch bytes in hand (after a
// successful upload step).
type commitWork struct {
	Message string
	Patch   []byte
}

// sha256HexPattern matches a lowercase/uppercase hex sha256 digest.
var sha256HexPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// applyCommits replays client commits onto the host clone under the host
// identity, via the upload data plane. All-or-nothing per call: any
// failure rolls the branch back to base_sha (the per-repo mutex guarantees
// no interleaving, and the tree was required clean, so reset --hard + clean
// restores the exact prior state). The base_sha concurrency guard is
// checked at retry time, after the uploads complete.
func applyCommits(d *Deps, tokenID string) mcp.ToolHandlerFor[ApplyCommitsInput, ApplyCommitsOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ApplyCommitsInput) (*mcp.CallToolResult, ApplyCommitsOutput, error) {
		var out ApplyCommitsOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		if d.DataPlane == nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "data plane is not configured on this broker"}
		}

		if in.RequestState != "" {
			// Bound concurrent retry sections globally: CompleteUpload
			// buffers every patch before the per-repo lock is taken (see
			// applySem), so parallel calls on different repos would
			// otherwise multiply peak memory.
			release, err := acquireApplySlot(ctx)
			if err != nil {
				return nil, out, err
			}
			defer release()
			// Retry step: verify the uploads, then apply. The stored
			// pending request is authoritative for branch/base_sha/commits.
			pend, patches, err := d.DataPlane.CompleteUpload(tokenID, repo.ID, in.RequestState)
			if err != nil {
				return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: err.Error()}
			}
			commits := make([]commitWork, len(pend.Commits))
			for i := range pend.Commits {
				commits[i] = commitWork{Message: pend.Commits[i].Message, Patch: patches[i]}
			}
			return d.finishApply(ctx, repo, tokenID, pend.Branch, pend.BaseSHA, pend.AllowNonempty, commits, out)
		}

		// Metadata step: validate the declared metadata, then hand out
		// single-use upload URLs. No patch bytes have arrived yet.
		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}
		bootstrap := in.BaseSHA == ""
		if !bootstrap {
			if err := validateHexSHA(in.BaseSHA, "base_sha"); err != nil {
				return nil, out, err
			}
		}
		if err := validateCommitMetadata(in.Commits); err != nil {
			return nil, out, err
		}
		state, instructions, err := d.DataPlane.BeginUpload(tokenID, repo.ID, in.Branch, in.BaseSHA, in.AllowNonempty, in.Commits)
		if err != nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "begin upload: " + err.Error()}
		}
		out.Status = "upload_required"
		out.RequestState = state
		for _, ins := range instructions {
			out.Uploads = append(out.Uploads, UploadInstruction{
				PatchIndex: ins.PatchIndex,
				Name:       in.Commits[ins.PatchIndex].Patch.Name,
				URL:        ins.URL,
				ExpiresAt:  ins.ExpiresAt.UTC().Format(time.RFC3339),
			})
		}
		return nil, out, nil
	}
}

// validateCommitMetadata checks the declared commit metadata at metadata
// time: counts, messages, declared sizes, and digest formats.
func validateCommitMetadata(commits []dataplane.CommitMeta) error {
	if len(commits) == 0 {
		return &gitx.Error{Code: CodeInvalidArg, Message: "commits must list at least one commit"}
	}
	if len(commits) > maxApplyCommits {
		return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("too many commits in one call (%d > %d); split the submission", len(commits), maxApplyCommits)}
	}
	total := int64(0)
	totalMsg := 0
	for i, c := range commits {
		if strings.TrimSpace(c.Message) == "" {
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("commit %d: message must not be empty", i)}
		}
		if len(c.Message) > maxCommitMessageBytes {
			return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d: message exceeds the %d byte limit", i, maxCommitMessageBytes)}
		}
		totalMsg += len(c.Message)
		if len(c.Patch.Name) > maxPatchNameBytes {
			return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d: patch name exceeds the %d byte limit", i, maxPatchNameBytes)}
		}
		if len(c.Patch.MimeType) > maxMimeTypeBytes {
			return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d: patch MIME type exceeds the %d byte limit", i, maxMimeTypeBytes)}
		}
		if c.Patch.Size <= 0 {
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("commit %d: patch size must be positive", i)}
		}
		if c.Patch.Size > maxPatchBytes {
			return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d: declared patch size %d exceeds the %d byte per-patch limit", i, c.Patch.Size, maxPatchBytes)}
		}
		if !sha256HexPattern.MatchString(c.Patch.SHA256) {
			return &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("commit %d: patch sha256 must be 64 hex characters", i)}
		}
		total += c.Patch.Size
	}
	if total > maxTotalPatchBytes {
		return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("total declared patch size %d bytes exceeds the %d byte per-call limit", total, maxTotalPatchBytes)}
	}
	if totalMsg > maxTotalMessageBytes {
		return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("total commit message size %d bytes exceeds the %d byte per-call limit", totalMsg, maxTotalMessageBytes)}
	}
	return nil
}

// finishApply runs the locked apply step shared by the retry path: branch
// validation, clean-tree requirement, then the normal or bootstrap apply.
func (d *Deps) finishApply(ctx context.Context, repo repos.Repo, tokenID, branch, baseSHA string, allowNonempty bool, commits []commitWork, out ApplyCommitsOutput) (*mcp.CallToolResult, ApplyCommitsOutput, error) {
	defer d.lock(repo.ID)()
	if err := d.checkBranchName(ctx, repo, branch); err != nil {
		return nil, out, err
	}
	// Write operations require a clean host tree: checkouts must be safe
	// and rollbacks must restore the exact prior state.
	if err := d.requireClean(ctx, repo); err != nil {
		return nil, out, err
	}
	var err error
	if baseSHA == "" {
		out, err = d.runBootstrap(ctx, repo, tokenID, branch, allowNonempty, commits)
	} else {
		out, err = d.runApply(ctx, repo, branch, baseSHA, commits)
	}
	if err != nil {
		return nil, out, err
	}
	out.Status = "applied"
	return nil, out, nil
}

// runApply is the normal (non-bootstrap) path: the branch must exist, the
// host HEAD must equal base_sha exactly (optimistic concurrency guard), and
// every patch is hardened before any is applied.
func (d *Deps) runApply(ctx context.Context, repo repos.Repo, branch, baseSHA string, commits []commitWork) (ApplyCommitsOutput, error) {
	out := ApplyCommitsOutput{Branch: branch, BaseSHA: baseSHA}

	if _, err := d.resolveBranch(ctx, repo, branch); err != nil {
		return out, err
	}

	// Checkout the target branch if needed; restore the original state
	// (branch or detached HEAD) on any failure after the switch. Cleanup
	// runs on a fresh context: the original ctx may already be canceled or
	// timed out — the very reason rollback is needed.
	origBranch := d.currentBranch(ctx, repo)
	origDetachedSHA := ""
	if origBranch == "" {
		if res, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD"); err == nil {
			origDetachedSHA = trimLine(res.Stdout)
		}
	}
	switched := false
	if origBranch != branch {
		if err := d.checkIgnoredOverwrite(ctx, repo, "refs/heads/"+branch); err != nil {
			return out, err
		}
		if _, err := d.git(ctx, repo, d.disarmArgs("checkout", "-q", branch)...); err != nil {
			return out, err
		}
		switched = true
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 2*d.Git.Timeout)
	defer cancelCleanup()
	ok := false
	defer func() {
		if ok || !switched {
			return
		}
		var err error
		switch {
		case origBranch != "":
			_, err = d.git(cleanupCtx, repo, d.disarmArgs("checkout", "-q", origBranch)...)
		case origDetachedSHA != "":
			_, err = d.git(cleanupCtx, repo, d.disarmArgs("checkout", "-q", origDetachedSHA)...)
		default:
			err = fmt.Errorf("original HEAD was neither a branch nor a resolvable detached sha")
		}
		if err != nil {
			slog.Warn("apply_commits: failed to restore pre-apply HEAD", "repo", repo.ID, "error", err)
		}
	}()

	// The supplied base must name a commit the host knows.
	if _, err := d.git(ctx, repo, "rev-parse", "--verify", baseSHA+"^{commit}"); err != nil {
		return out, &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("base_sha %s is not known on this host", baseSHA)}
	}

	// Optimistic concurrency guard: host HEAD must equal base_sha exactly.
	headRes, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return out, err
	}
	head := trimLine(headRes.Stdout)
	if !strings.EqualFold(head, baseSHA) {
		return out, d.divergedError(ctx, repo, baseSHA, head)
	}

	// Parse and harden every patch before applying any of them.
	parsed, err := parseAllPatches(commits, fsCaseInsensitive(repo.Path))
	if err != nil {
		return out, err
	}
	sections := allSections(parsed)
	if err := d.validateSectionModes(ctx, repo, sections); err != nil {
		return out, err
	}
	if err := checkWorktreeChains(repo.Path, sections); err != nil {
		return out, err
	}
	// Files the submission adds that do not exist yet: exactly the set a
	// rollback may delete (anything pre-existing — e.g. an ignored operator
	// file that made git apply fail — must survive).
	addedPaths := newFilePaths(repo.Path, sections)

	results, err := d.applyCommitList(ctx, repo, commits, parsed)
	if err != nil {
		// Roll back to base_sha on the fresh cleanup context. The mutex
		// guarantees no interleaving and the tree was clean, so this
		// restores the exact prior state.
		d.rollbackApply(cleanupCtx, repo, baseSHA, addedPaths)
		return out, err
	}
	ok = true

	last := results[len(results)-1]
	out.HeadSHA = last.CommitSHA
	out.TreeSHA = last.TreeSHA
	out.Applied = len(results)
	out.Commits = results
	return out, nil
}

// runBootstrap replays history onto an empty repo/branch (base_sha empty).
// A non-empty repo is refused unless allow_nonempty is set, in which case
// all existing refs are snapshotted to backup refs first (audited loudly).
func (d *Deps) runBootstrap(ctx context.Context, repo repos.Repo, tokenID, branch string, allowNonempty bool, commits []commitWork) (ApplyCommitsOutput, error) {
	out := ApplyCommitsOutput{Branch: branch, Bootstrap: true}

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

	// Snapshot the pre-bootstrap state for rollback.
	origSymref := d.currentSymref(ctx, repo) // full ref; "" when detached
	origSHA, origErr := d.resolveBranch(ctx, repo, branch)
	origExisted := origErr == nil
	origDetachedSHA := ""
	if origSymref == "" {
		if res, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD"); err == nil {
			origDetachedSHA = trimLine(res.Stdout)
		}
	}

	// Parse and harden every patch before mutating anything. Mode
	// validation reads the host index and worktree, so it must run while
	// they are still intact (before any restart below).
	parsed, err := parseAllPatches(commits, fsCaseInsensitive(repo.Path))
	if err != nil {
		return out, err
	}
	sections := allSections(parsed)
	if err := d.validateSectionModes(ctx, repo, sections); err != nil {
		return out, err
	}
	// Files the submission adds that do not exist yet: exactly the set a
	// rollback may delete (pre-existing files must survive).
	addedPaths := newFilePaths(repo.Path, sections)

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
		// Audited loudly: an override bootstrap moved every ref.
		d.Audit.Log(audit.Event{
			Token:  tokenID,
			Repo:   repo.ID,
			Tool:   "apply_commits",
			Status: "ok",
			Params: map[string]any{"bootstrap_override": true, "backup_ref": backupRef, "refs_backed_up": n},
		})

		// Restart the target branch from empty: checkout (or create) it,
		// empty the index and worktree, and delete the branch ref so the
		// first replayed commit becomes a fresh root. Everything previous
		// is safe in the backup namespace. The rollback defer is armed
		// only once the first mutation (the checkout) has succeeded.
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
		// Empty repo: move HEAD onto the target branch (unborn); the first
		// commit creates it.
		if _, err := d.git(ctx, repo, d.disarmArgs("checkout", "-q", "-b", branch)...); err != nil {
			return out, err
		}
		mutated = true
	}

	// Chain checks run against the post-restart worktree (empty after an
	// override restart; the original tree otherwise).
	if err := checkWorktreeChains(repo.Path, sections); err != nil {
		return out, err
	}

	// The apply itself mutates (commits land even when no checkout
	// happened above), so arm the rollback from here on.
	mutated = true
	results, err := d.applyCommitList(ctx, repo, commits, parsed)
	if err != nil {
		return out, err
	}
	ok = true

	last := results[len(results)-1]
	out.HeadSHA = last.CommitSHA
	out.TreeSHA = last.TreeSHA
	out.Applied = len(results)
	out.Commits = results
	return out, nil
}

// parseAllPatches parses and hardens every commit's patch up front,
// including the cross-section symlink-chain check over the whole
// submission (sections apply in order, across commits). foldCase selects
// case-insensitive link-path matching for case-insensitive worktree
// filesystems (fsCaseInsensitive).
func parseAllPatches(commits []commitWork, foldCase bool) ([]*parsedPatch, error) {
	parsed := make([]*parsedPatch, 0, len(commits))
	for i, c := range commits {
		pp, err := parsePatch(string(c.Patch))
		if err != nil {
			var gerr *gitx.Error
			if errors.As(err, &gerr) {
				cpy := *gerr
				cpy.Message = fmt.Sprintf("commit %d: %s", i, gerr.Message)
				return nil, &cpy
			}
			return nil, err
		}
		parsed = append(parsed, pp)
	}
	if err := checkBinaryResultCaps(parsed); err != nil {
		return nil, err
	}
	if err := checkPatchSymlinkChains(allSections(parsed), foldCase); err != nil {
		return nil, err
	}
	return parsed, nil
}

// checkBinaryResultCaps enforces the inflated-size caps on binary
// sections: each section's result (file) size is capped per file and the
// sizes are summed per call. The reverse (pre-image) block's declared
// sizes are capped the same way, accounted in a separate per-call sum, so
// a lying reverse header cannot drive unbounded inflation inside git
// apply even though the broker never runs git apply -R. Runs on the
// parsed patches before any mutation, so an over-cap submission is
// rejected before git apply writes anything to the worktree.
func checkBinaryResultCaps(parsed []*parsedPatch) error {
	var total, revTotal int64
	for i, pp := range parsed {
		for j, sec := range pp.sections {
			if !sec.binary {
				continue
			}
			path := sec.newPath
			if path == "" {
				path = sec.oldPath
			}
			if sec.binaryResultSize > maxBinaryResultBytes {
				return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d section %d (%q): binary result size %d bytes exceeds the %d byte per-file limit (%d MiB); larger files are not supported and Git LFS is not supported",
					i+1, j+1, path, sec.binaryResultSize, maxBinaryResultBytes, maxBinaryResultBytes>>20)}
			}
			if sec.binaryProgramSize > maxBinaryProgramBytes {
				return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d section %d (%q): declared delta program size %d bytes exceeds the %d byte limit",
					i+1, j+1, path, sec.binaryProgramSize, maxBinaryProgramBytes)}
			}
			if sec.binaryReverseResultSize > maxBinaryResultBytes {
				return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d section %d (%q): reverse (pre-image) binary size %d bytes exceeds the %d byte per-file limit (%d MiB)",
					i+1, j+1, path, sec.binaryReverseResultSize, maxBinaryResultBytes, maxBinaryResultBytes>>20)}
			}
			if sec.binaryReverseProgramSize > maxBinaryProgramBytes {
				return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %d section %d (%q): reverse declared delta program size %d bytes exceeds the %d byte limit",
					i+1, j+1, path, sec.binaryReverseProgramSize, maxBinaryProgramBytes)}
			}
			total += sec.binaryResultSize
			if sec.binaryReverseResultSize >= 0 {
				revTotal += sec.binaryReverseResultSize
			}
		}
	}
	if total > maxTotalBinaryResultBytes {
		return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("total binary result size %d bytes exceeds the %d byte per-call limit", total, maxTotalBinaryResultBytes)}
	}
	if revTotal > maxTotalBinaryResultBytes {
		return &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("total reverse (pre-image) binary size %d bytes exceeds the %d byte per-call limit", revTotal, maxTotalBinaryResultBytes)}
	}
	return nil
}

// validateSectionModes closes the mode-validation gap for sections whose
// patch headers carry no mode (pure renames/copies and mode-unchanged
// modifications): git apply takes the real mode from the host index, so the
// broker looks it up and applies the same whitelist and symlink-target
// rules the header-based checks enforce. Must run while the pre-apply
// index and worktree are still intact (before any bootstrap restart).
func (d *Deps) validateSectionModes(ctx context.Context, repo repos.Repo, sections []patchSection) error {
	for i, sec := range sections {
		if sec.newMode != "" || sec.oldPath == "" {
			continue // header modes were already validated in parseSection
		}
		// Mode is unchanged and taken from the index at apply time.
		res, err := d.git(ctx, repo, "ls-files", "-s", "-z", "--", sec.oldPath)
		if err != nil {
			return err
		}
		mode, blobSHA := parseLSFilesEntry(res.Stdout)
		if mode == "" {
			// Not in the index: git apply --check rejects the section
			// anyway, but fail closed for rename/copy sources, which must
			// exist for the section to be meaningful at all.
			if sec.isRename || sec.isCopy {
				return invalidPatch(fmt.Sprintf("section %d: rename/copy source %q is not tracked on the host", i+1, sec.oldPath))
			}
			continue
		}
		if mode != modeFile && mode != modeExec && mode != modeSymlink {
			return invalidPatch(fmt.Sprintf("section %d: path %q has unsupported index mode %s (only 100644, 100755, 120000 are accepted; gitlinks and submodules are not supported)", i+1, sec.oldPath, mode))
		}
		if mode == modeSymlink {
			// The link keeps or changes its target; validate the target at
			// the NEW location — a rename can move a link into a directory
			// where its relative target escapes the worktree.
			var target string
			if len(sec.newContent) > 0 {
				target = sec.linkTargetFromContent()
			} else {
				// Read the target from the index blob — the same state git
				// apply uses — rather than the worktree: no check/apply
				// TOCTOU, and no dependence on how the OS represents
				// symlinks in the worktree.
				cres, err := d.gitCaptureLimit(ctx, repo, 64<<10, "cat-file", "blob", blobSHA)
				if err != nil {
					return invalidPatch(fmt.Sprintf("section %d: cannot read symlink %q target from the index: %v", i+1, sec.oldPath, err))
				}
				if cres.Truncated {
					return invalidPatch(fmt.Sprintf("section %d: symlink %q target is unreasonably large", i+1, sec.oldPath))
				}
				target = cres.Stdout
			}
			newLoc := sec.newPath
			if newLoc == "" {
				newLoc = sec.oldPath
			}
			if err := validateSymlinkTarget(newLoc, target); err != nil {
				return invalidPatch(fmt.Sprintf("section %d: %v", i+1, err))
			}
		}
	}
	return nil
}

// parseLSFilesEntry extracts the mode and blob sha from `git ls-files -s -z`
// output for a single path ("<mode> <sha> <stage>\t<path>\0"); both empty
// when the path is not tracked. Unmerged paths list one entry per stage
// with the same mode, so the first entry wins.
func parseLSFilesEntry(out string) (mode, sha string) {
	rec, _, _ := strings.Cut(out, "\x00")
	fields := strings.Fields(rec)
	if len(fields) < 3 {
		return "", ""
	}
	return fields[0], fields[1]
}

// allSections flattens the sections of every parsed patch.
func allSections(parsed []*parsedPatch) []patchSection {
	var out []patchSection
	for _, pp := range parsed {
		out = append(out, pp.sections...)
	}
	return out
}

// applyCommitList applies and commits each patch in order: a --check dry-run
// first (structural validity + applicability, before any mutation), then the
// real apply --index, then a commit under the host identity with fresh
// timestamps. After every apply — before the commit — every symlink the
// submission has created so far is re-validated against the worktree as git
// just wrote it (checkCreatedSymlinkTargets), so no committed state ever
// contains a link whose target resolves outside the repo; on failure the
// caller rolls back. Returns the per-commit host shas.
func (d *Deps) applyCommitList(ctx context.Context, repo repos.Repo, commits []commitWork, parsed []*parsedPatch) ([]ApplyCommitResult, error) {
	// Resolve the commit identity once per call, under the repo lock:
	// repo-local user.name/user.email win (e.g. set via set_repo_identity),
	// unset fields are pinned to the configured host identity.
	idArgs := d.identityArgs(ctx, repo)
	results := make([]ApplyCommitResult, 0, len(commits))
	if len(parsed) != len(commits) {
		return nil, fmt.Errorf("applyCommitList: %d commits but %d parsed patches", len(commits), len(parsed))
	}
	// Repo-relative paths of the symlinks the submission has created so
	// far. Re-validated after every apply: a link that is harmless alone
	// can resolve outside the repo once combined with links created by
	// earlier or later sections, and a later section can redirect an
	// earlier link's target.
	createdLinks := map[string]struct{}{}
	for i, c := range commits {
		if _, err := d.gitStdin(ctx, repo, c.Patch, d.disarmArgs("apply", "--check", "--index")...); err != nil {
			return nil, commitFailError(i, c.Message, "dry-run", err)
		}
		if _, err := d.gitStdin(ctx, repo, c.Patch, d.disarmArgs("apply", "--index")...); err != nil {
			return nil, commitFailError(i, c.Message, "apply", err)
		}
		for _, sec := range parsed[i].sections {
			if sec.newMode == modeSymlink && sec.newPath != "" {
				createdLinks[sec.newPath] = struct{}{}
			}
		}
		if err := checkCreatedSymlinkTargets(repo.Path, createdLinks); err != nil {
			return nil, commitFailError(i, c.Message, "symlink-target-check", err)
		}
		// The executor environment carries no GIT_AUTHOR_DATE /
		// GIT_COMMITTER_DATE, so git stamps fresh timestamps. Identity
		// args pin only the fields the repo does not set locally (resolved
		// once above); signing is disabled and hooks are disarmed.
		commitArgs := append(append([]string{}, idArgs...), "-c", "commit.gpgsign=false")
		commitArgs = append(commitArgs, d.disarmArgs("commit", "-q", "-m", c.Message)...)
		if _, err := d.git(ctx, repo, commitArgs...); err != nil {
			return nil, commitFailError(i, c.Message, "commit", err)
		}
		headRes, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return nil, err
		}
		treeRes, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD^{tree}")
		if err != nil {
			return nil, err
		}
		results = append(results, ApplyCommitResult{
			Index:     i,
			CommitSHA: trimLine(headRes.Stdout),
			TreeSHA:   trimLine(treeRes.Stdout),
		})
	}
	return results, nil
}

// commitFailError builds the structured error for a mid-list failure,
// naming the commit and the stage that failed.
func commitFailError(i int, message, stage string, err error) *gitx.Error {
	code := gitx.CodeGitError
	detail := err.Error()
	var gerr *gitx.Error
	if errors.As(err, &gerr) {
		code = gerr.Code
		detail = gerr.Message
		if gerr.Stderr != "" {
			detail += ": " + gerr.Stderr
		}
	}
	return &gitx.Error{
		Code:    code,
		Message: fmt.Sprintf("commit %d (%q) failed at %s: %s", i, clipUTF8(message, 80), stage, detail),
	}
}

// divergedError builds the base_sha mismatch error with divergence info.
func (d *Deps) divergedError(ctx context.Context, repo repos.Repo, base, head string) error {
	tree, _ := d.treeSHAOf(ctx, repo, "HEAD")
	ahead, behind := 0, 0
	// Both shas are host commits here, so rev-list between them is
	// meaningful (unlike client-vs-host comparisons).
	if res, err := d.git(ctx, repo, "rev-list", "--count", "--left-right", base+"..."+head); err == nil {
		fields := strings.Fields(res.Stdout)
		if len(fields) == 2 {
			behind, _ = strconv.Atoi(fields[0]) // in base but not head
			ahead, _ = strconv.Atoi(fields[1])  // in head but not base
		}
	}
	return &gitx.Error{
		Code: CodeDiverged,
		Message: fmt.Sprintf("base_sha %s does not match host HEAD %s (tree %s): host is %d ahead / %d behind the supplied base; re-verify, pull, and re-base before resubmitting",
			base, head, tree, ahead, behind),
	}
}

// currentSymref returns the full ref HEAD points at (e.g.
// refs/heads/main), or "" when detached.
func (d *Deps) currentSymref(ctx context.Context, repo repos.Repo) string {
	res, err := d.git(ctx, repo, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return ""
	}
	return trimLine(res.Stdout)
}

// backupRefs snapshots every local branch and tag into
// refs/heads/backup/pre-bootstrap-<timestamp>/... (real named refs, never a
// detached HEAD, which would be garbage-collectable). The timestamp uses
// dashes instead of colons because colons are illegal in ref names.
// Returns the backup prefix and the number of refs snapshotted. After a
// successful snapshot the retention policy prunes old snapshot events (see
// planBackupPrune); prune failures are audit-logged and do not fail the
// snapshot. tokenID attributes the prune audit event.
func (d *Deps) backupRefs(ctx context.Context, repo repos.Repo, tokenID string) (string, int, error) {
	ts := strings.ReplaceAll(time.Now().UTC().Format(time.RFC3339Nano), ":", "-")
	prefix := "refs/heads/backup/pre-bootstrap-" + ts
	res, err := d.git(ctx, repo, "for-each-ref", "--format=%(refname)%00%(objectname)%00", "refs/heads", "refs/tags")
	if err != nil {
		return "", 0, err
	}
	if res.Truncated {
		// A truncated ref list would silently omit refs from the backup
		// while the bootstrap below deletes them — refuse instead.
		return "", 0, fmt.Errorf("ref list too large to snapshot safely (%d byte capture cap); clean up refs and retry", gitx.MaxCaptureBytes)
	}
	var stdin strings.Builder
	n := 0
	for _, record := range strings.Split(res.Stdout, "\n") {
		if record == "" {
			continue
		}
		fields := strings.Split(record, "\x00")
		if len(fields) < 2 || fields[0] == "" {
			continue
		}
		refname, sha := fields[0], fields[1]
		if strings.HasPrefix(refname, "refs/heads/backup/") {
			continue // never nest backups
		}
		short := strings.TrimPrefix(refname, "refs/")
		fmt.Fprintf(&stdin, "update %s/%s %s\n", prefix, short, sha)
		n++
	}
	if n == 0 {
		return prefix, 0, nil
	}
	if _, err := d.gitStdin(ctx, repo, []byte(stdin.String()), d.disarmArgs("update-ref", "--stdin")...); err != nil {
		return "", 0, err
	}
	if err := d.pruneBackupRefs(ctx, repo); err != nil {
		d.Audit.Log(audit.Event{Token: tokenID, Repo: repo.ID, Tool: "backup_prune", Status: "error", Error: err.Error()})
	}
	return prefix, n, nil
}

// Backup snapshot retention. Snapshots accumulate under refs/heads/backup/
// as timestamped events: pre-bootstrap-<ts> (one ref per snapshotted
// branch/tag, all sharing the event prefix) and pre-identity-rewrite-<ts>
// (a single ref). The newest maxBackupEvents events are kept forever;
// beyond those, every ref of an event older than maxBackupEventAge is
// pruned. Pruning runs opportunistically after each new snapshot is
// created (callers hold the repo lock) and removes all eligible events at
// once. Refs that do not parse as broker-created events are never pruned,
// and a truncated ref listing prunes nothing (fail closed).
var (
	maxBackupEvents   = 10
	maxBackupEventAge = 15 * 24 * time.Hour
)

// backupEventTimestampRe parses the timestamp embedded in a snapshot event
// name: RFC3339Nano with colons replaced by dashes (colons are illegal in
// ref names), e.g. 2026-12-29T08-49-00.123456789Z.
var backupEventTimestampRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})T(\d{2})-(\d{2})-(\d{2})(\.\d+)?Z$`)

// parseBackupEvent extracts the event key and creation time from a refname
// under refs/heads/backup/. ok is false for anything that is not a
// broker-created snapshot event (operator-made refs, foreign formats) —
// those are never pruned.
func parseBackupEvent(refname string) (key string, ts time.Time, ok bool) {
	rest, found := strings.CutPrefix(refname, "refs/heads/backup/")
	if !found {
		return "", time.Time{}, false
	}
	key = rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		key = rest[:i]
	}
	var tsStr string
	switch {
	case strings.HasPrefix(key, "pre-bootstrap-"):
		tsStr = strings.TrimPrefix(key, "pre-bootstrap-")
	case strings.HasPrefix(key, "pre-identity-rewrite-"):
		tsStr = strings.TrimPrefix(key, "pre-identity-rewrite-")
	default:
		return "", time.Time{}, false
	}
	m := backupEventTimestampRe.FindStringSubmatch(tsStr)
	if m == nil {
		return "", time.Time{}, false
	}
	rfc := m[1] + "T" + m[2] + ":" + m[3] + ":" + m[4] + m[5] + "Z"
	ts, err := time.Parse(time.RFC3339Nano, rfc)
	if err != nil {
		return "", time.Time{}, false
	}
	return key, ts, true
}

// planBackupPrune decides which backup refs to delete, given the refnames
// currently under refs/heads/backup/. The newest maxBackupEvents events
// are always kept; beyond those, every ref of an event older than
// maxBackupEventAge (relative to now) is deleted. Unparseable refs are
// never deleted, and a truncated listing deletes nothing.
func planBackupPrune(refs []string, truncated bool, now time.Time) []string {
	if truncated {
		return nil
	}
	type event struct {
		key  string
		ts   time.Time
		refs []string
	}
	byKey := map[string]*event{}
	var order []string
	for _, r := range refs {
		key, ts, ok := parseBackupEvent(r)
		if !ok {
			continue // never prune what we cannot attribute
		}
		ev, seen := byKey[key]
		if !seen {
			ev = &event{key: key, ts: ts}
			byKey[key] = ev
			order = append(order, key)
		}
		ev.refs = append(ev.refs, r)
	}
	// Newest first; equal timestamps broken by key for determinism.
	sort.Slice(order, func(i, j int) bool {
		a, b := byKey[order[i]], byKey[order[j]]
		if a.ts.Equal(b.ts) {
			return a.key < b.key
		}
		return a.ts.After(b.ts)
	})
	var del []string
	for i, key := range order {
		if i < maxBackupEvents {
			continue // protected floor: the newest events are never pruned
		}
		if ev := byKey[key]; now.Sub(ev.ts) > maxBackupEventAge {
			del = append(del, ev.refs...)
		}
	}
	sort.Strings(del)
	return del
}

// pruneBackupRefs applies the retention policy to the snapshot namespace.
// Callers hold the repo lock. Failures are returned so callers can log them
// loudly without failing the operation that triggered the prune.
func (d *Deps) pruneBackupRefs(ctx context.Context, repo repos.Repo) error {
	res, err := d.git(ctx, repo, "for-each-ref", "--format=%(refname)", "refs/heads/backup")
	if err != nil {
		return err
	}
	var refs []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		if line = trimLine(line); line != "" {
			refs = append(refs, line)
		}
	}
	del := planBackupPrune(refs, res.Truncated, time.Now().UTC())
	if len(del) == 0 {
		return nil
	}
	var stdin strings.Builder
	for _, r := range del {
		fmt.Fprintf(&stdin, "delete %s\n", r)
	}
	_, err = d.gitStdin(ctx, repo, []byte(stdin.String()), d.disarmArgs("update-ref", "--stdin")...)
	return err
}

// rollbackApply restores the pre-apply state after a failed replay on the
// normal path: reset the branch to baseSHA, delete the files the submission
// added, and clean remaining untracked files. Runs on the fresh cleanup
// context provided by the caller; cleanup failures are logged loudly rather
// than swallowed silently (the original error is still what the client
// needs).
func (d *Deps) rollbackApply(ctx context.Context, repo repos.Repo, baseSHA string, addedPaths []string) {
	var errs []string
	run := func(args ...string) {
		if _, err := d.git(ctx, repo, d.disarmArgs(args...)...); err != nil {
			errs = append(errs, err.Error())
		}
	}
	run("reset", "--hard", "-q", baseSHA)
	removeAddedFiles(repo.Path, addedPaths, &errs)
	run("clean", "-fdq")
	if len(errs) > 0 {
		slog.Warn("apply_commits: rollback incomplete", "repo", repo.ID, "errors", errs)
	}
}

// newFilePaths returns the new-file section paths that do not exist on disk
// yet — exactly the set a rollback may delete. Pre-existing files (e.g. an
// ignored operator file that made git apply fail) are excluded so rollback
// never destroys them.
func newFilePaths(repoPath string, sections []patchSection) []string {
	var paths []string
	for _, sec := range sections {
		if !sec.isNew || sec.newPath == "" {
			continue
		}
		paths = append(paths, sec.newPath)
	}
	return missingPaths(repoPath, paths)
}

// missingPaths filters repo-relative paths to those that do not exist on
// disk yet — exactly the set a rollback may delete. The check is a plain
// Lstat, which follows symlinks in the parent chain: a path that resolves
// to an existing file through a worktree symlink counts as pre-existing and
// stays out of the removal set. Any stat error (not only not-exist) keeps
// the path in the set; the removal itself then fails loudly for a path that
// cannot be stated.
func missingPaths(repoPath string, paths []string) []string {
	var out []string
	for _, p := range paths {
		if _, err := os.Lstat(filepath.Join(repoPath, filepath.FromSlash(p))); err != nil {
			out = append(out, p)
		}
	}
	return out
}

// removeAddedFiles deletes files a submission added. reset --hard already
// removes tracked files, but files created by an apply that failed before
// committing — and any file matching .gitignore, which clean without -x
// leaves behind — are removed here explicitly. Missing paths are fine (the
// apply may have failed before creating them). Every removal is confined to
// the repo: the parent directory is resolved on disk first, and a path
// whose parent resolves outside the repo — through a worktree symlink — is
// skipped and reported instead of deleted. The final component is never
// followed: os.Remove unlinks a symlink itself, not its target.
func removeAddedFiles(repoPath string, addedPaths []string, errs *[]string) {
	root, err := filepath.EvalSymlinks(repoPath)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("resolve repo path %s: %v", repoPath, err))
		return
	}
	for _, p := range addedPaths {
		full := filepath.Join(repoPath, filepath.FromSlash(p))
		parent, err := filepath.EvalSymlinks(filepath.Dir(full))
		if err != nil {
			if os.IsNotExist(err) {
				continue // never created; the removal would no-op anyway
			}
			*errs = append(*errs, fmt.Sprintf("resolve parent of %s: %v", p, err))
			continue
		}
		if !withinRoot(root, parent) {
			*errs = append(*errs, fmt.Sprintf("refusing to remove %s: parent directory resolves outside the repository", p))
			continue
		}
		if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
			*errs = append(*errs, fmt.Sprintf("remove %s: %v", p, err))
		}
	}
}

// rollbackBootstrap restores the pre-bootstrap state after a failed replay:
// the replayed branch ref is removed, the original branch ref and HEAD
// symref (or detached HEAD) are restored, the worktree is reset and cleaned,
// and files the submission added are deleted. Runs on the fresh cleanup
// context provided by the caller; cleanup failures are logged loudly rather
// than swallowed silently.
func (d *Deps) rollbackBootstrap(ctx context.Context, repo repos.Repo, branch, origSymref, origDetachedSHA string, origExisted bool, origSHA string, hadCommits bool, addedPaths []string) {
	var errs []string
	run := func(args ...string) {
		if _, err := d.git(ctx, repo, d.disarmArgs(args...)...); err != nil {
			errs = append(errs, err.Error())
		}
	}
	run("update-ref", "-d", "refs/heads/"+branch)
	if hadCommits && origExisted {
		run("update-ref", "refs/heads/"+branch, origSHA)
	}
	switch {
	case origSymref != "" && origSymref != "refs/heads/"+branch:
		run("symbolic-ref", "HEAD", origSymref)
	case origSymref == "" && origDetachedSHA != "":
		run("update-ref", "--no-deref", "HEAD", origDetachedSHA)
	}
	if hadCommits {
		run("reset", "--hard", "-q")
	} else {
		// No prior commits to reset to: empty the index so the replayed
		// files become untracked and clean can remove them.
		run("read-tree", "--empty")
	}
	removeAddedFiles(repo.Path, addedPaths, &errs)
	run("clean", "-fdq")
	if len(errs) > 0 {
		slog.Warn("apply_commits: bootstrap rollback incomplete", "repo", repo.ID, "errors", errs)
	}
}
