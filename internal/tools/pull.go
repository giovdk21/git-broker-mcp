package tools

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// maxDownloadBytes caps any content offered through a download URL (pull
// patches, full diffs, file contents). Larger content is refused with a
// too_large error rather than truncated (a truncated patch would corrupt the
// client's tree).
const maxDownloadBytes = 8 << 20

// DownloadInfo describes a single-use download URL for generated content.
type DownloadInfo struct {
	URL       string `json:"url" jsonschema:"Single-use download URL; GET it with bearer auth to stream the content."`
	ExpiresAt string `json:"expires_at" jsonschema:"RFC 3339 expiry of the download URL."`
	SHA256    string `json:"sha256" jsonschema:"Expected sha256 of the content; verify after streaming."`
	Size      int64  `json:"size" jsonschema:"Expected byte size of the content."`
}

// downloadInfo builds the tool-facing form of a data-plane download
// instruction.
func downloadInfo(d *Deps, tokenID, repoID, op string, content []byte) (*DownloadInfo, error) {
	if d.DataPlane == nil {
		return nil, &gitx.Error{Code: gitx.CodeGitError, Message: "data plane is not configured on this broker"}
	}
	ins, err := d.DataPlane.BeginDownload(tokenID, repoID, op, content)
	if err != nil {
		return nil, &gitx.Error{Code: gitx.CodeGitError, Message: "begin download: " + err.Error()}
	}
	return &DownloadInfo{
		URL:       ins.URL,
		ExpiresAt: ins.ExpiresAt.UTC().Format(time.RFC3339),
		SHA256:    ins.SHA256,
		Size:      ins.Size,
	}, nil
}

// PullInput is the input for the pull tool.
type PullInput struct {
	repoInput
	Branch  string `json:"branch" jsonschema:"Branch to sync from."`
	BaseSHA string `json:"base_sha" jsonschema:"Host commit sha the client last synced to (from a previous broker response); the broker diffs from here to the current branch tip."`
}

// PullOutput is the result of the pull tool. The patch
// travels over a single-use download URL, never inline.
type PullOutput struct {
	Branch        string        `json:"branch" jsonschema:"Branch that was synced."`
	BaseSHA       string        `json:"base_sha" jsonschema:"Echo of the submitted base sha."`
	HeadSHA       string        `json:"head_sha" jsonschema:"Current host branch tip commit sha."`
	HeadTreeSHA   string        `json:"head_tree_sha" jsonschema:"Current host branch tip tree sha — the content identity to verify against after applying the patch."`
	Changed       bool          `json:"changed" jsonschema:"True when the branch tip moved since base_sha."`
	CommitsBehind int           `json:"commits_behind" jsonschema:"Host commits between base_sha and the branch tip."`
	Upstream      string        `json:"upstream,omitempty" jsonschema:"Upstream tracking ref of the branch, when it has one."`
	Ahead         int           `json:"ahead" jsonschema:"Commits the host branch is ahead of its upstream tracking ref."`
	Behind        int           `json:"behind" jsonschema:"Commits the host branch is behind its upstream tracking ref — >0 means the local branch lags origin (e.g. after a forge-side merge): call fetch then sync_branch to update it."`
	Download      *DownloadInfo `json:"download,omitempty" jsonschema:"Single-use download URL for the patch (present when changed). Stream it to disk, apply with git apply, commit, and verify the tree sha matches head_tree_sha."`
}

// pullTool computes the downstream sync as a patch offered over the download
// data plane: the diff between the client's last-known host state (base_sha)
// and the current host branch tip. The broker never sends commit objects —
// one-way submission is preserved. Pull is read-only on the host (a diff
// between two commits) and diffs against the LOCAL branch tip: after a
// forge-side merge the local branch lags its upstream tracking ref (reported
// as behind > 0) until the client runs fetch then sync_branch.
func pullTool(d *Deps, tokenID string) mcp.ToolHandlerFor[PullInput, PullOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in PullInput) (*mcp.CallToolResult, PullOutput, error) {
		var out PullOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}
		if err := validateHexSHA(in.BaseSHA, "base_sha"); err != nil {
			return nil, out, err
		}
		head, err := d.resolveBranch(ctx, repo, in.Branch)
		if err != nil {
			return nil, out, err
		}
		if _, err := d.git(ctx, repo, "rev-parse", "--verify", in.BaseSHA+"^{commit}"); err != nil {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("base_sha %s is not known on this host", in.BaseSHA)}
		}

		out.Branch = in.Branch
		out.BaseSHA = in.BaseSHA
		out.HeadSHA = head

		// Report divergence vs the upstream tracking ref when the branch has
		// one, so a local branch left stale by a forge-side merge is visible
		// instead of silently serving old content. Skipped when the branch
		// has no upstream (e.g. local-only repos).
		if ures, err := d.git(ctx, repo, "rev-parse", "--abbrev-ref", in.Branch+"@{upstream}"); err == nil {
			upstream := trimLine(ures.Stdout)
			out.Upstream = upstream
			// Resolve the upstream to a sha before comparing (same pattern as
			// sync_branch): the short name re-resolves via dwim rules on use
			// and could in principle hit a different ref than the one
			// @{upstream} pointed at. head is already resolved above.
			if us, err := d.git(ctx, repo, "rev-parse", "--verify", upstream+"^{commit}"); err == nil {
				if cres, err := d.git(ctx, repo, "rev-list", "--count", "--left-right", head+"..."+trimLine(us.Stdout)); err == nil {
					fields := strings.Fields(cres.Stdout)
					if len(fields) == 2 {
						out.Ahead, _ = strconv.Atoi(fields[0])
						out.Behind, _ = strconv.Atoi(fields[1])
					}
				}
			}
		}
		// Derive the tree from the resolved head sha, not the mutable
		// branch ref, so head_sha and head_tree_sha always describe the
		// same commit even if an operator moves the ref concurrently.
		tree, err := d.treeSHAOf(ctx, repo, head)
		if err != nil {
			return nil, out, err
		}
		out.HeadTreeSHA = tree

		if strings.EqualFold(head, in.BaseSHA) {
			out.Changed = false
			return nil, out, nil
		}
		out.Changed = true
		if res, err := d.git(ctx, repo, "rev-list", "--count", in.BaseSHA+".."+head); err == nil {
			out.CommitsBehind, _ = strconv.Atoi(strings.TrimSpace(res.Stdout))
		}
		// --no-ext-diff/--no-textconv: the patch is machine-consumed (git
		// apply on the client), so repository-configured external diff and
		// textconv drivers must not alter it (or run with broker
		// privileges).
		res, err := d.git(ctx, repo, "diff", "--binary", "--no-ext-diff", "--no-textconv", in.BaseSHA, head)
		if err != nil {
			return nil, out, err
		}
		if res.Truncated || len(res.Stdout) > maxDownloadBytes {
			return nil, out, &gitx.Error{
				Code:    CodeTooLarge,
				Message: fmt.Sprintf("diff from %s to %s exceeds the %d byte download limit; sync in smaller steps or ask the operator", in.BaseSHA, head, maxDownloadBytes),
			}
		}
		dl, err := downloadInfo(d, tokenID, repo.ID, "pull", []byte(res.Stdout))
		if err != nil {
			return nil, out, err
		}
		out.Download = dl
		return nil, out, nil
	}
}
