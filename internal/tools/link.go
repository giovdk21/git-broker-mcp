package tools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// LinkFileName is the marker file an agent writes into the CLIENT project
// root to opt that project into the broker. The broker runs on the host and
// cannot write client files, so link_repo hands the agent the exact content
// plus instructions instead of writing anything itself.
const LinkFileName = ".git-broker-mcp.local.json"

// LinkFileVersion is the current schema version of the link file.
const LinkFileVersion = 1

// LinkRepoInput is the input for the link_repo tool.
type LinkRepoInput struct {
	repoInput
}

// LinkFileContent is the exact JSON content the agent writes to LinkFileName
// at the client project root.
type LinkFileContent struct {
	Version int    `json:"version" jsonschema:"Link file schema version (currently 1)"`
	Enabled bool   `json:"enabled" jsonschema:"True when this project is opted into the broker"`
	Repo    string `json:"repo" jsonschema:"Broker repo ID this project is linked to, e.g. github.com/org/app"`
}

// LinkRepoOutput is the result of the link_repo tool.
type LinkRepoOutput struct {
	File         string          `json:"file" jsonschema:"Marker file name to write at the client project root"`
	Content      LinkFileContent `json:"content" jsonschema:"Exact JSON content to write to that file"`
	Instructions string          `json:"instructions" jsonschema:"What the agent must do: confirm with the user, write the file client-side, suggest gitignore, never store secrets"`
	Repo         RepoInfo        `json:"repo" jsonschema:"The linked repo as list_repos reports it (id, forge, tier, forge CLI)"`
}

// linkRepo resolves the requested repo (the guard enforces the token's read
// tier on it) and returns the link-file content plus instructions for the
// agent to write it client-side. Opting out needs no tool call: the agent
// writes {"version": 1, "enabled": false} to the same file itself.
func linkRepo(d *Deps, tokenID string) mcp.ToolHandlerFor[LinkRepoInput, LinkRepoOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in LinkRepoInput) (*mcp.CallToolResult, LinkRepoOutput, error) {
		var out LinkRepoOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		out = LinkRepoOutput{
			File: LinkFileName,
			Content: LinkFileContent{
				Version: LinkFileVersion,
				Enabled: true,
				Repo:    repo.ID,
			},
			Repo:         d.repoInfo(ctx, tokenID, repo),
			Instructions: "Write `content` as JSON to `" + LinkFileName + "` at the root of the CLIENT project (the agent's working directory) — this broker runs on the host and cannot write client files. First confirm with the user that this project should be linked to repo " + repo.ID + ". After writing, ask the user whether to keep the file out of version control and suggest adding it to .gitignore or .git/info/exclude (it is per-user link state, not project settings). Never write the bearer secret or any other credential into this file. To opt out instead, do not call this tool again: write {\"version\": 1, \"enabled\": false} to the same file. Once the file exists with enabled=true, route this project's git operations through the broker tools with repo=" + repo.ID + ".",
		}
		return nil, out, nil
	}
}
