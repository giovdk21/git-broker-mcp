package tools

import (
	"context"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// VerifyInput is the input for the verify tool. The client computes
// head_tree_sha and dirty locally (both instant) and asks the broker to
// compare against host state.
type VerifyInput struct {
	repoInput
	Branch      string `json:"branch" jsonschema:"Branch to verify on the host"`
	HeadTreeSHA string `json:"head_tree_sha" jsonschema:"Tree sha of the client's local HEAD commit (git rev-parse HEAD^{tree})"`
	Dirty       bool   `json:"dirty" jsonschema:"Whether the client's working tree has uncommitted or untracked changes"`
}

// VerifyClientState echoes the client-supplied state.
type VerifyClientState struct {
	TreeSHA string `json:"tree_sha" jsonschema:"Client's head tree sha"`
	Dirty   bool   `json:"dirty" jsonschema:"Client's dirty flag"`
}

// VerifyHostState is the host state the broker computed for the branch.
type VerifyHostState struct {
	Branch           string `json:"branch" jsonschema:"Branch that was verified"`
	HeadSHA          string `json:"head_sha" jsonschema:"Host commit sha the branch points at (differs from client shas by design — host re-authors commits)"`
	TreeSHA          string `json:"tree_sha" jsonschema:"Host tree sha of the branch tip — the content identity"`
	Dirty            bool   `json:"dirty" jsonschema:"Whether the host working tree has uncommitted or untracked changes"`
	CheckedOutBranch string `json:"checked_out_branch,omitempty" jsonschema:"Branch currently checked out on the host (host dirty refers to this worktree)"`
	Upstream         string `json:"upstream,omitempty" jsonschema:"Upstream tracking branch of the verified branch, if any"`
	Ahead            int    `json:"ahead" jsonschema:"Host commits ahead of upstream"`
	Behind           int    `json:"behind" jsonschema:"Host commits behind upstream"`
}

// VerifyOutput is the result of the verify tool.
type VerifyOutput struct {
	Match      bool              `json:"match" jsonschema:"True when tree shas are equal and both sides are clean — content guaranteed identical"`
	Mismatches []string          `json:"mismatches,omitempty" jsonschema:"Why match is false: tree_mismatch, client_dirty, host_dirty"`
	Client     VerifyClientState `json:"client" jsonschema:"Echo of the client-supplied state"`
	Host       VerifyHostState   `json:"host" jsonschema:"Host state computed by the broker"`
}

// verify compares client-claimed state against host state. Equality is
// verified at the tree level (content-addressed, ignores author/dates)
// because host commit shas always differ from client shas in the dual-history
// model. Match requires equal tree shas AND both sides clean.
func verifyTool(d *Deps, tokenID string) mcp.ToolHandlerFor[VerifyInput, VerifyOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in VerifyInput) (*mcp.CallToolResult, VerifyOutput, error) {
		out := VerifyOutput{
			Client: VerifyClientState{TreeSHA: in.HeadTreeSHA, Dirty: in.Dirty},
		}
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		if err := validateRef(in.Branch); err != nil {
			return nil, out, err
		}
		if in.HeadTreeSHA == "" {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "head_tree_sha must not be empty"}
		}
		defer d.lock(repo.ID)()

		host := VerifyHostState{Branch: in.Branch}

		// Branch tip commit + tree. --verify takes exactly one arg, so two
		// commands; a missing branch fails the first with a clean error.
		cres, err := d.git(ctx, repo, "rev-parse", "--verify", in.Branch+"^{commit}")
		if err != nil {
			return nil, out, &gitx.Error{
				Code:    CodeNotFound,
				Message: "branch " + in.Branch + " does not exist on the host",
				Stderr:  cres.Stderr,
			}
		}
		host.HeadSHA = trimLine(cres.Stdout)
		tres, err := d.git(ctx, repo, "rev-parse", "--verify", in.Branch+"^{tree}")
		if err != nil {
			return nil, out, err
		}
		host.TreeSHA = trimLine(tres.Stdout)

		// Host worktree dirtiness (includes untracked files, matching what
		// clients compute with git status --porcelain).
		sres, err := d.git(ctx, repo, "status", "--porcelain")
		if err != nil {
			return nil, out, err
		}
		host.Dirty = strings.TrimSpace(sres.Stdout) != ""

		if bres, err := d.git(ctx, repo, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
			if b := trimLine(bres.Stdout); b != "HEAD" {
				host.CheckedOutBranch = b
			}
		}

		// Ahead/behind of the host branch vs its upstream, when it has one.
		if ures, err := d.git(ctx, repo, "rev-parse", "--abbrev-ref", in.Branch+"@{upstream}"); err == nil {
			upstream := trimLine(ures.Stdout)
			host.Upstream = upstream
			if cres, err := d.git(ctx, repo, "rev-list", "--count", "--left-right", in.Branch+"..."+upstream); err == nil {
				fields := strings.Fields(cres.Stdout)
				if len(fields) == 2 {
					host.Ahead, _ = strconv.Atoi(fields[0])
					host.Behind, _ = strconv.Atoi(fields[1])
				}
			}
		}
		out.Host = host

		if in.HeadTreeSHA != host.TreeSHA {
			out.Mismatches = append(out.Mismatches, "tree_mismatch")
		}
		if in.Dirty {
			out.Mismatches = append(out.Mismatches, "client_dirty")
		}
		if host.Dirty {
			out.Mismatches = append(out.Mismatches, "host_dirty")
		}
		out.Match = len(out.Mismatches) == 0
		return nil, out, nil
	}
}
