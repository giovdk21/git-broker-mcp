package tools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/forge"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// ListReposInput takes no arguments.
type ListReposInput struct{}

// RepoInfo is one repo visible to the calling token.
type RepoInfo struct {
	ID    string `json:"id" jsonschema:"Repository identity, e.g. github.com/org/app"`
	Forge string `json:"forge" jsonschema:"Forge routing: github, gitlab, or none (git-only)"`
	Tier  string `json:"tier" jsonschema:"Access tier granted to this token: read, read+commit, read+commit+push, or read+commit+push+merge"`
	// ForgeCLI is the host CLI serving this repo's forge tools, auto-
	// discovered on the host PATH (or set via forge.gh_binary /
	// forge.glab_binary). Omitted for git-only repos.
	ForgeCLI string `json:"forge_cli,omitempty" jsonschema:"Host CLI for this repo's forge tools (gh or glab); omitted for git-only repos"`
	// ForgeCLIAvailable is true when that CLI binary is discovered on the
	// host. Merge-tier tools (create_pr, merge_pr, …) need it; credential
	// auth is verified separately at call time.
	ForgeCLIAvailable bool `json:"forge_cli_available" jsonschema:"True when the forge CLI binary is discovered on the host; merge-tier tools need it"`
	// HasOrigin is false when the host clone has no origin remote: the
	// repo is fully usable locally (read/commit/verify/pull), but fetch
	// and push fail with no_remote until an origin is added.
	HasOrigin bool `json:"has_origin" jsonschema:"True when the host clone has an origin remote; false means fetch/push are unavailable (no_remote) but local tools work"`
	// DefaultBranch is the host clone's default branch (the HEAD symref
	// target). On an empty repo this is the unborn branch name the host
	// will use for its first commit. Clients should initialize local
	// repos with this name (git init -b <default_branch>) so client and
	// host branch names match. Empty when HEAD is detached or unreadable.
	DefaultBranch string `json:"default_branch,omitempty" jsonschema:"Host default branch (HEAD symref target; on an empty repo, the unborn first-branch name). Initialize local repos with git init -b <default_branch> so branch names match the host"`
}

// ListReposOutput is the result of list_repos.
type ListReposOutput struct {
	Repos []RepoInfo `json:"repos" jsonschema:"Repositories visible to this token"`
}

// repoInfo builds the list_repos view of one discovered repo for a token:
// identity, forge, granted tier, forge CLI availability (auto-discovered on
// the host), origin presence, and the default branch. Shared by list_repos
// and link_repo. It takes the per-repo lock itself (the default-branch read
// must not race a concurrent switch_branch), so callers must NOT hold it.
// The default branch is best-effort: a read failure leaves it empty rather
// than failing the whole listing.
func (d *Deps) repoInfo(ctx context.Context, tokenID string, r repos.Repo) RepoInfo {
	defer d.lock(r.ID)()
	info := RepoInfo{
		ID:        r.ID,
		Forge:     string(r.Forge),
		Tier:      d.ACL.Tier(tokenID, r.ID).String(),
		HasOrigin: r.Origin != "",
	}
	if d.Git != nil {
		// Best-effort: old fixtures without an executor (and detached
		// HEADs) simply leave default_branch empty.
		info.DefaultBranch = d.currentBranch(ctx, r)
	}
	if cli, ok := forge.CLIFor(r.Forge); ok {
		info.ForgeCLI = string(cli)
		if d.Forge != nil {
			info.ForgeCLIAvailable = d.Forge.Available(cli)
		}
	}
	return info
}

// listRepos returns the repos the token can read, filtered by its ACL, and
// advertises per-repo forge CLI availability (auto-discovered on the host).
func listRepos(d *Deps, tokenID string) mcp.ToolHandlerFor[ListReposInput, ListReposOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ListReposInput) (*mcp.CallToolResult, ListReposOutput, error) {
		var out ListReposOutput
		for _, r := range d.Scanner.Repos() {
			if !d.ACL.Tier(tokenID, r.ID).Allows(acl.TierRead) {
				continue
			}
			out.Repos = append(out.Repos, d.repoInfo(ctx, tokenID, r))
		}
		return nil, out, nil
	}
}
