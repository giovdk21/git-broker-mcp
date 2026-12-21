package tools

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// PushInput is the input for the push tool.
type PushInput struct {
	repoInput
	Branch string `json:"branch" jsonschema:"Local branch to push to origin (same name on the remote)."`
}

// PushOutput is the result of the push tool.
type PushOutput struct {
	Branch            string `json:"branch" jsonschema:"Branch that was pushed."`
	PushedSHA         string `json:"pushed_sha" jsonschema:"Commit sha pushed (the local branch tip)."`
	RemoteTrackingSHA string `json:"remote_tracking_sha,omitempty" jsonschema:"Remote-tracking ref sha after the push, when the clone updates it."`
	Message           string `json:"message" jsonschema:"Human-readable summary."`
}

// pushTool pushes a local branch to origin under the token's branch rules.
// This is the moment host credentials are used: the executor's isolated
// environment (broker HOME with the operator's ssh keys / credential
// helper) authenticates to the remote.
func pushTool(d *Deps, tokenID string) mcp.ToolHandlerFor[PushInput, PushOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in PushInput) (*mcp.CallToolResult, PushOutput, error) {
		var out PushOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		// A repo without an origin remote has nowhere to push: fail with
		// a clear error instead of git's cryptic failure.
		if repo.Origin == "" {
			return nil, out, &gitx.Error{Code: CodeNoRemote, Message: "repo has no origin remote on the host; push is unavailable (add an origin remote to enable sync)"}
		}

		if err := d.checkBranchName(ctx, repo, in.Branch); err != nil {
			return nil, out, err
		}
		sha, err := d.resolveBranch(ctx, repo, in.Branch)
		if err != nil {
			return nil, out, err
		}
		// Per-token branch rules: deny list first, then allow list
		// (internal/acl). Force-push does not exist — the broker never
		// rewrites published history.
		if err := d.ACL.CheckPush(tokenID, in.Branch); err != nil {
			return nil, out, &gitx.Error{Code: CodePushDenied, Message: err.Error()}
		}

		args := []string{"push"}
		// Push the resolved sha, not the mutable branch ref, so the push
		// publishes exactly the commit reported as pushed_sha even if an
		// operator moves the ref between resolve and push.
		args = append(args, "origin", sha+":refs/heads/"+in.Branch)
		// Push is a network operation: use the fetch timeout. Hooks are
		// disarmed (a pre-push hook from the clone must not run).
		if _, err := d.gitTimeout(ctx, repo, d.Git.FetchTimeout, d.disarmArgs(args...)...); err != nil {
			return nil, out, err
		}

		out.Branch = in.Branch
		out.PushedSHA = sha
		if res, err := d.git(ctx, repo, "rev-parse", "--verify", "refs/remotes/origin/"+in.Branch); err == nil {
			out.RemoteTrackingSHA = trimLine(res.Stdout)
		}
		out.Message = fmt.Sprintf("pushed %s to origin at %s", in.Branch, sha)
		return nil, out, nil
	}
}
