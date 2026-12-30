package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// DeleteLocalBranchInput is the input for the delete_local_branch tool.
type DeleteLocalBranchInput struct {
	repoInput
	Branch string `json:"branch" jsonschema:"Local branch on the host to delete — never touches origin"`
}

// DeleteLocalBranchOutput is the result of the delete_local_branch tool.
type DeleteLocalBranchOutput struct {
	Branch  string `json:"branch" jsonschema:"Branch that was deleted"`
	Target  string `json:"target" jsonschema:"Default-branch ref the content check was anchored to"`
	HeadSHA string `json:"head_sha" jsonschema:"Commit sha the deleted branch pointed at (recoverable via reflog until gc)"`
	Note    string `json:"note,omitempty" jsonschema:"Advisory note, e.g. when the branch still exists on origin"`
	Message string `json:"message" jsonschema:"Human-readable summary"`
}

// deleteLocalBranchTool deletes a host-local branch, guarded by a
// content-containment check anchored to the repo's default branch (ADR
// 0022). It deletes only the local ref — no code path touches origin;
// remote deletion remains merge_pr's delete_branch option or a manual
// forge action. The anchor is the default branch's TRACKING ref
// (origin/<default>) when an origin exists, because a commit-tier agent
// cannot forge it, unlike local branches (create_branch / apply_commits
// sit in the same tier). The check is a trial merge, not an ancestry
// test, so it works for merge, squash, and rebase landings alike. There
// is deliberately no target input: a free-form target would be forgeable
// by the same agents the guard constrains.
func deleteLocalBranchTool(d *Deps, tokenID string) mcp.ToolHandlerFor[DeleteLocalBranchInput, DeleteLocalBranchOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in DeleteLocalBranchInput) (*mcp.CallToolResult, DeleteLocalBranchOutput, error) {
		var out DeleteLocalBranchOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}
		if d.currentBranch(ctx, repo) == in.Branch {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("refusing to delete branch %q: it is currently checked out on the host", in.Branch)}
		}
		tip, err := d.resolveBranch(ctx, repo, in.Branch)
		if err != nil {
			return nil, out, err
		}

		target, targetSHA, err := d.defaultBranchAnchor(ctx, repo)
		if err != nil {
			return nil, out, err
		}
		out.Target = target
		if in.Branch == defaultBranchShortName(target) {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("refusing to delete the default branch %q", in.Branch)}
		}

		// Content check: trial-merge the branch into the anchor. Deletion is
		// allowed only when the merge is clean AND changes nothing (result
		// tree equals the anchor's tree) — the branch's content is fully
		// contained in the default branch. Any conflict or tree difference
		// refuses, fail-closed.
		mres, err := d.git(ctx, repo, "merge-tree", "--write-tree", targetSHA, tip)
		if err != nil {
			return nil, out, &gitx.Error{
				Code:    CodeInvalidArg,
				Message: fmt.Sprintf("refusing to delete branch %q: it does not merge cleanly into %s (content not contained or conflicting)", in.Branch, target),
				Stderr:  mres.Stderr,
			}
		}
		mergedTree := trimLine(strings.SplitN(mres.Stdout, "\n", 2)[0])
		tres, err := d.git(ctx, repo, "rev-parse", "--verify", targetSHA+"^{tree}")
		if err != nil {
			return nil, out, err
		}
		if mergedTree != trimLine(tres.Stdout) {
			return nil, out, &gitx.Error{
				Code:    CodeInvalidArg,
				Message: fmt.Sprintf("refusing to delete branch %q: its content is not contained in %s (a merge would change the tree)", in.Branch, target),
			}
		}

		// Delete the local ref only, guarded by the expected old value.
		// disarmArgs: mutating commands never run clone/operator hooks.
		if _, err := d.git(ctx, repo, d.disarmArgs("update-ref", "-d", "refs/heads/"+in.Branch, tip)...); err != nil {
			return nil, out, err
		}

		out.Branch = in.Branch
		out.HeadSHA = tip
		out.Message = fmt.Sprintf("deleted local branch %q (content contained in %s; recoverable via reflog until gc)", in.Branch, target)

		// Advisory only: the remote branch may still exist on origin.
		if repo.Origin != "" {
			if _, err := d.git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+in.Branch+"^{commit}"); err == nil {
				out.Note = fmt.Sprintf("origin/%s still exists on the remote; delete it on the forge if desired (merge_pr's delete_branch option or the forge UI)", in.Branch)
			}
		}
		return nil, out, nil
	}
}

// defaultBranchAnchor resolves the repo's default branch as the anchor for
// delete_local_branch's content check: origin/<default> (the origin/HEAD
// symref target, then origin/main, then origin/master) when the repo has an
// origin, else the local main/master. Returns the display name (e.g.
// "origin/main" or "main") and the anchor's commit sha.
func (d *Deps) defaultBranchAnchor(ctx context.Context, repo repos.Repo) (name, sha string, err error) {
	var cands []string
	if repo.Origin != "" {
		if res, err := d.git(ctx, repo, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
			if h := trimLine(res.Stdout); h != "" {
				cands = append(cands, "refs/remotes/"+h)
			}
		}
		cands = append(cands, "refs/remotes/origin/main", "refs/remotes/origin/master")
	} else {
		cands = append(cands, "refs/heads/main", "refs/heads/master")
	}
	for _, ref := range cands {
		if res, err := d.git(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			name = strings.TrimPrefix(ref, "refs/remotes/")
			name = strings.TrimPrefix(name, "refs/heads/")
			return name, trimLine(res.Stdout), nil
		}
	}
	return "", "", &gitx.Error{
		Code:    CodeInvalidArg,
		Message: "cannot determine the repo's default branch (no origin/HEAD and no main/master ref); set it on the host (git remote set-head origin -a) or delete the branch manually with plain git",
	}
}

// defaultBranchShortName maps an anchor display name ("origin/main" or
// "main") to the plain branch name ("main").
func defaultBranchShortName(target string) string {
	return strings.TrimPrefix(target, "origin/")
}
