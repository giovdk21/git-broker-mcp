package tools

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// SyncBranchInput is the input for the sync_branch tool.
type SyncBranchInput struct {
	repoInput
	Branch string `json:"branch" jsonschema:"Local branch on the host to fast-forward from its upstream tracking ref"`
}

// SyncBranchOutput is the result of the sync_branch tool.
type SyncBranchOutput struct {
	Branch   string `json:"branch" jsonschema:"Branch that was synced"`
	Upstream string `json:"upstream" jsonschema:"Upstream tracking ref the branch was synced from"`
	HeadSHA  string `json:"head_sha" jsonschema:"Commit sha of the branch tip after the sync"`
	TreeSHA  string `json:"tree_sha" jsonschema:"Tree sha of the branch tip after the sync"`
	Changed  bool   `json:"changed" jsonschema:"True when the branch tip moved"`
	Ahead    int    `json:"ahead" jsonschema:"Commits the local branch was ahead of upstream before the sync"`
	Behind   int    `json:"behind" jsonschema:"Commits the local branch was behind upstream before the sync"`
	Message  string `json:"message" jsonschema:"Human-readable summary"`
}

// syncBranchTool fast-forwards a host-local branch to its upstream tracking
// ref — the repair for a local branch left stale by a forge-side merge (via
// merge_pr or a human on the web UI). Fast-forward only, per ADR 0003: a
// diverged branch (ahead AND behind) is refused, never forced. Sync stays
// explicit per ADR 0001: the client calls fetch first so the tracking ref is
// current, then sync_branch. Read+commit tier: it mutates the host clone,
// never origin.
func syncBranchTool(d *Deps, tokenID string) mcp.ToolHandlerFor[SyncBranchInput, SyncBranchOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in SyncBranchInput) (*mcp.CallToolResult, SyncBranchOutput, error) {
		var out SyncBranchOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}
		local, err := d.resolveBranch(ctx, repo, in.Branch)
		if err != nil {
			return nil, out, err
		}

		// The upstream tracking ref must exist — rev-parse fails when the
		// branch has no upstream configured or it has not been fetched yet.
		// Classify server-side via config, not stderr text (ADR 0024): git
		// resolves @{upstream} only when both branch.<name> keys are present.
		ures, err := d.git(ctx, repo, "rev-parse", "--abbrev-ref", in.Branch+"@{upstream}")
		if err != nil {
			remotePresent, mergePresent, ok := d.branchUpstreamConfigPresence(ctx, repo, in.Branch)
			if ok && !(remotePresent && mergePresent) {
				// Git reports "no upstream configured" unless both keys are
				// present — absent AND partial config alike (ADR 0024): the
				// config gap, not a fetch problem. Hardcoded generic message;
				// the only placeholder is the client-supplied, validated
				// branch name.
				class := "config-absent"
				if remotePresent || mergePresent {
					class = "config-partial"
				}
				d.auditEvent(tokenID, repo.ID, "sync_branch", "error", map[string]any{"branch": in.Branch, "upstream_class": class})
				return nil, out, gitx.NewError(CodeInvalidArg, fmt.Sprintf("branch %q has no upstream tracking config on the host; an operator must set it on the host clone", in.Branch), ures.Stderr, false)
			}
			class := "config-present-ref-missing"
			if !ok {
				class = "config-unreadable"
			}
			d.auditEvent(tokenID, repo.ID, "sync_branch", "error", map[string]any{"branch": in.Branch, "upstream_class": class})
			return nil, out, gitx.NewError(CodeInvalidArg, fmt.Sprintf("branch %q has no upstream tracking ref on the host; call fetch first (and ensure the branch tracks its origin branch)", in.Branch), ures.Stderr, false)
		}
		upstream := trimLine(ures.Stdout)
		upSHA, err := d.git(ctx, repo, "rev-parse", "--verify", upstream+"^{commit}")
		if err != nil {
			return nil, out, err
		}
		upstreamSHA := trimLine(upSHA.Stdout)

		out.Branch = in.Branch
		out.Upstream = upstream

		// Ahead/behind of the local branch vs upstream, computed on resolved
		// shas so ref ambiguity cannot skew the counts.
		cres, err := d.git(ctx, repo, "rev-list", "--count", "--left-right", local+"..."+upstreamSHA)
		if err != nil {
			return nil, out, err
		}
		fields := strings.Fields(cres.Stdout)
		if len(fields) != 2 {
			return nil, out, toolErr(gitx.CodeGitError, "could not parse rev-list output")
		}
		out.Ahead, _ = strconv.Atoi(fields[0])
		out.Behind, _ = strconv.Atoi(fields[1])

		if out.Behind == 0 {
			out.HeadSHA = local
			if tree, err := d.treeSHAOf(ctx, repo, local); err == nil {
				out.TreeSHA = tree
			}
			if out.Ahead > 0 {
				out.Message = fmt.Sprintf("branch %q is %d ahead of %s; nothing to sync (push when ready)", in.Branch, out.Ahead, upstream)
			} else {
				out.Message = fmt.Sprintf("branch %q already matches %s", in.Branch, upstream)
			}
			return nil, out, nil
		}
		if out.Ahead > 0 {
			return nil, out, toolErr(CodeDiverged, fmt.Sprintf("branch %q has diverged from %s (%d ahead, %d behind); refusing to fast-forward — resolve the divergence on the host", in.Branch, upstream, out.Ahead, out.Behind))
		}

		// Behind-only: the local tip is a strict ancestor of upstream, so a
		// fast-forward loses nothing. Re-verify the ancestor relation on the
		// resolved shas before moving the ref (guards against a concurrent
		// ref move between the count and the update).
		if _, err := d.git(ctx, repo, "merge-base", "--is-ancestor", local, upstreamSHA); err != nil {
			return nil, out, toolErr(CodeDiverged, fmt.Sprintf("branch %q is not an ancestor of %s; refusing to fast-forward", in.Branch, upstream))
		}

		if d.currentBranch(ctx, repo) == in.Branch {
			// Checked out: the worktree must move with the ref.
			if err := d.requireClean(ctx, repo); err != nil {
				return nil, out, err
			}
			if _, err := d.git(ctx, repo, d.disarmArgs("merge", "--ff-only", upstreamSHA)...); err != nil {
				return nil, out, err
			}
		} else {
			// Not checked out: move the ref only, guarded by the old value.
			// disarmArgs: mutating commands never run clone/operator hooks.
			if _, err := d.git(ctx, repo, d.disarmArgs("update-ref", "refs/heads/"+in.Branch, upstreamSHA, local)...); err != nil {
				return nil, out, err
			}
		}

		head, err := d.resolveBranch(ctx, repo, in.Branch)
		if err != nil {
			return nil, out, err
		}
		out.HeadSHA = head
		out.Changed = true
		if tree, err := d.treeSHAOf(ctx, repo, head); err == nil {
			out.TreeSHA = tree
		}
		out.Message = fmt.Sprintf("fast-forwarded %q to %s (%d commits)", in.Branch, upstream, out.Behind)
		return nil, out, nil
	}
}
