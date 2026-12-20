package tools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
)

// ListReposInput takes no arguments.
type ListReposInput struct{}

// RepoInfo is one repo visible to the calling token.
type RepoInfo struct {
	ID    string `json:"id" jsonschema:"Repository identity, e.g. org/app"`
	Forge string `json:"forge" jsonschema:"Forge routing: github, gitlab, or none (git-only)"`
	Tier  string `json:"tier" jsonschema:"Access tier granted to this token: read, read+write, or read+write+merge"`
}

// ListReposOutput is the result of list_repos.
type ListReposOutput struct {
	Repos []RepoInfo `json:"repos" jsonschema:"Repositories visible to this token"`
}

// listRepos returns the repos the token can read, filtered by its ACL.
func listRepos(d *Deps, tokenID string) mcp.ToolHandlerFor[ListReposInput, ListReposOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ListReposInput) (*mcp.CallToolResult, ListReposOutput, error) {
		var out ListReposOutput
		for _, r := range d.Scanner.Repos() {
			tier := d.ACL.Tier(tokenID, r.ID)
			if !tier.Allows(acl.TierRead) {
				continue
			}
			out.Repos = append(out.Repos, RepoInfo{
				ID:    r.ID,
				Forge: string(r.Forge),
				Tier:  tier.String(),
			})
		}
		return nil, out, nil
	}
}
