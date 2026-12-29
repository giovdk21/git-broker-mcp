package tools

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ListBranchesInput is the input for the list_branches tool.
type ListBranchesInput struct {
	repoInput
}

// BranchInfo is one local or remote-tracking branch.
type BranchInfo struct {
	Name     string `json:"name" jsonschema:"Short branch name, e.g. main or origin/main"`
	SHA      string `json:"sha" jsonschema:"Commit sha the branch points at"`
	Upstream string `json:"upstream,omitempty" jsonschema:"Upstream tracking branch (local branches only)"`
}

// ListBranchesOutput is the result of the list_branches tool.
type ListBranchesOutput struct {
	HeadBranch string       `json:"head_branch" jsonschema:"Currently checked-out branch; empty when detached"`
	Local      []BranchInfo `json:"local" jsonschema:"Local branches"`
	Remote     []BranchInfo `json:"remote" jsonschema:"Remote-tracking branches"`
}

// listBranches enumerates local and remote-tracking refs via for-each-ref.
// Fields are NUL-separated and records newline-separated; refnames cannot
// contain either byte, so parsing is unambiguous. The full refname
// distinguishes local (refs/heads/) from remote-tracking (refs/remotes/).
func listBranches(d *Deps, tokenID string) mcp.ToolHandlerFor[ListBranchesInput, ListBranchesOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ListBranchesInput) (*mcp.CallToolResult, ListBranchesOutput, error) {
		var out ListBranchesOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		res, err := d.git(ctx, repo, "for-each-ref",
			"--format=%(refname)%00%(refname:short)%00%(objectname)%00%(upstream:short)%00",
			"refs/heads", "refs/remotes")
		if err != nil {
			return nil, out, err
		}
		for _, record := range strings.Split(res.Stdout, "\n") {
			if record == "" {
				continue
			}
			fields := strings.Split(record, "\x00")
			if len(fields) < 4 || fields[0] == "" {
				continue
			}
			if isBackupRefName(fields[0]) {
				continue // broker-internal snapshots are not client branches
			}
			bi := BranchInfo{Name: fields[1], SHA: fields[2], Upstream: fields[3]}
			if strings.HasPrefix(fields[0], "refs/remotes/") {
				out.Remote = append(out.Remote, bi)
			} else {
				out.Local = append(out.Local, bi)
			}
		}

		hres, err := d.git(ctx, repo, "rev-parse", "--abbrev-ref", "HEAD")
		if err == nil {
			if b := trimLine(hres.Stdout); b != "HEAD" {
				out.HeadBranch = b
			}
		}
		return nil, out, nil
	}
}
