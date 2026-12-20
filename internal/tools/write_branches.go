package tools

import (
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// SwitchBranchInput is the input for the switch_branch tool.
type SwitchBranchInput struct {
	repoInput
	Branch string `json:"branch" jsonschema:"Existing local branch to check out on the host."`
}

// SwitchBranchOutput is the result of the switch_branch tool.
type SwitchBranchOutput struct {
	Branch         string `json:"branch" jsonschema:"Branch now checked out."`
	PreviousBranch string `json:"previous_branch,omitempty" jsonschema:"Branch that was checked out before (empty when detached)."`
	HeadSHA        string `json:"head_sha" jsonschema:"Commit sha of the branch tip."`
	TreeSHA        string `json:"tree_sha" jsonschema:"Tree sha of the branch tip."`
}

// switchBranchTool checks out an existing branch on the host clone. It
// mutates the host working tree, so it refuses when the tree is dirty.
func switchBranchTool(d *Deps, tokenID string) mcp.ToolHandlerFor[SwitchBranchInput, SwitchBranchOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in SwitchBranchInput) (*mcp.CallToolResult, SwitchBranchOutput, error) {
		var out SwitchBranchOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}
		if err := d.requireClean(ctx, repo); err != nil {
			return nil, out, err
		}
		if _, err := d.resolveBranch(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}

		prev := d.currentBranch(ctx, repo)
		if prev != in.Branch {
			if err := d.checkIgnoredOverwrite(ctx, repo, "refs/heads/"+in.Branch); err != nil {
				return nil, out, err
			}
			if _, err := d.git(ctx, repo, d.disarmArgs("checkout", "-q", in.Branch)...); err != nil {
				return nil, out, err
			}
		}
		head, err := d.resolveBranch(ctx, repo, in.Branch)
		if err != nil {
			return nil, out, err
		}
		tree, err := d.treeSHAOf(ctx, repo, head)
		if err != nil {
			return nil, out, err
		}
		out.Branch = in.Branch
		out.PreviousBranch = prev
		out.HeadSHA = head
		out.TreeSHA = tree
		return nil, out, nil
	}
}

// CreateBranchInput is the input for the create_branch tool.
type CreateBranchInput struct {
	repoInput
	Branch  string `json:"branch" jsonschema:"New branch name."`
	BaseRef string `json:"base_ref,omitempty" jsonschema:"Base ref (branch, tag, HEAD, or sha); defaults to HEAD. On an empty repo, omit it to create the first branch."`
}

// CreateBranchOutput is the result of the create_branch tool.
type CreateBranchOutput struct {
	Branch  string `json:"branch" jsonschema:"Branch created and checked out."`
	BaseRef string `json:"base_ref" jsonschema:"Echo of the base ref (HEAD when omitted)."`
	HeadSHA string `json:"head_sha" jsonschema:"Commit sha of the new branch tip; empty on an unborn branch (empty repo)."`
	TreeSHA string `json:"tree_sha" jsonschema:"Tree sha of the new branch tip; empty on an unborn branch."`
}

// createBranchTool creates and checks out a new branch from a base ref. Like
// switch_branch it mutates the host working tree and refuses on a dirty tree.
func createBranchTool(d *Deps, tokenID string) mcp.ToolHandlerFor[CreateBranchInput, CreateBranchOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in CreateBranchInput) (*mcp.CallToolResult, CreateBranchOutput, error) {
		var cout CreateBranchOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, cout, err
		}
		defer d.lock(repo.ID)()

		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, cout, err
		}
		if err := d.requireClean(ctx, repo); err != nil {
			return nil, cout, err
		}
		// The branch must not exist yet — but only a genuine not_found
		// means "absent"; timeouts and I/O failures must not be collapsed
		// into "proceed to create".
		if _, err := d.resolveBranch(ctx, repo, in.Branch); err == nil {
			return nil, cout, &gitx.Error{Code: CodeInvalidArg, Message: fmt.Sprintf("branch %q already exists on the host", in.Branch)}
		} else {
			var gerr *gitx.Error
			if !errors.As(err, &gerr) || gerr.Code != CodeNotFound {
				return nil, cout, err
			}
		}
		baseRef := in.BaseRef
		if baseRef == "" {
			baseRef = "HEAD"
		} else if err := validateRef(baseRef); err != nil {
			return nil, cout, err
		}

		if err := d.checkIgnoredOverwrite(ctx, repo, baseRef); err != nil {
			return nil, cout, err
		}
		args := []string{"checkout", "-q", "-b", in.Branch}
		if in.BaseRef != "" {
			args = append(args, in.BaseRef)
		}
		if _, err := d.git(ctx, repo, d.disarmArgs(args...)...); err != nil {
			return nil, cout, err
		}

		cout.Branch = in.Branch
		cout.BaseRef = baseRef
		// On an unborn branch (empty repo) there is no tip yet; leave the
		// shas empty instead of failing. Any other error is real and
		// propagates.
		head, err := d.resolveBranch(ctx, repo, in.Branch)
		if err != nil {
			var gerr *gitx.Error
			if errors.As(err, &gerr) && gerr.Code == CodeNotFound {
				return nil, cout, nil
			}
			return nil, cout, err
		}
		cout.HeadSHA = head
		tree, err := d.treeSHAOf(ctx, repo, head)
		if err != nil {
			return nil, cout, err
		}
		cout.TreeSHA = tree
		return nil, cout, nil
	}
}
