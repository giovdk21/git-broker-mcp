// Package tools wires the MCP server: one mcp.Server per token (so tool
// handlers close over the caller's identity), tool registration with an
// ACL + audit guard around every handler, and the full HTTP handler chain
// (auth middleware around the Streamable HTTP transport).
package tools

import (
	"context"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// Deps carries everything the tool handlers need.
type Deps struct {
	ACL     *acl.ACL
	Scanner *repos.Scanner
	Audit   *audit.Logger
	Auth    *auth.Authenticator
	Author  string // host identity, e.g. "Host Broker <broker@host.local>"
	Version string

	Git   *gitx.Executor // hardened subprocess executor (phase 2)
	Locks *gitx.Locker   // per-repo mutex (phase 2)
	Fetch *FetchThrottle // per-repo fetch rate limit (phase 2)
}

// NewHandler builds the full HTTP handler chain: auth middleware around the
// MCP Streamable HTTP handler.
//
// One mcp.Server is constructed per configured token; the session factory
// maps each new session to its token's server, so handlers can close over
// the token identity instead of trusting client-supplied parameters.
//
// Known limitation (stateful sessions): a session is bound to the token that
// created it. Presenting a different valid token with an existing session ID
// keeps the original token's identity. With one client per broker this is
// acceptable; stateless mode (StreamableHTTPOptions.Stateless) would remove
// the binding if ever needed.
func NewHandler(d *Deps) http.Handler {
	servers := make(map[string]*mcp.Server)
	for _, tokenID := range d.ACL.TokenIDs() {
		srv := mcp.NewServer(&mcp.Implementation{
			Name:    "git-broker-mcp",
			Version: d.Version,
		}, nil)
		registerTools(srv, d, tokenID)
		servers[tokenID] = srv
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		id, ok := auth.IdentityFrom(r.Context())
		if !ok {
			return nil // auth middleware already rejected the request
		}
		return servers[id.TokenID]
	}, &mcp.StreamableHTTPOptions{})
	return d.Auth.Middleware(mcpHandler)
}

// registerTools registers every tool on one token's server. Each tool
// declares its required tier; the guard enforces ACL + audit before the
// handler runs. New tools are added here as later phases land them.
func registerTools(s *mcp.Server, d *Deps, tokenID string) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_repos",
		Description: "List the repositories this token can access, with the forge and access tier for each. Requires the read tier.",
	}, withGuard(d, tokenID, "list_repos", acl.TierRead,
		func(ListReposInput) string { return "" }, // no single target repo; handler filters per repo
		nil,
		listRepos(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "status",
		Description: "Show the working tree status of a repo: current branch, ahead/behind vs upstream, and changed paths. Requires the read tier.",
	}, withGuard(d, tokenID, "status", acl.TierRead,
		func(in StatusInput) string { return in.Repo },
		nil,
		status(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "log",
		Description: "List commits of a repo, newest first, with limit/offset pagination. Requires the read tier.",
	}, withGuard(d, tokenID, "log", acl.TierRead,
		func(in LogInput) string { return in.Repo },
		func(in LogInput) map[string]any {
			ref := in.Ref
			if ref == "" {
				ref = "HEAD"
			}
			return map[string]any{"ref": ref}
		},
		logTool(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "diff",
		Description: "Show a unified diff between refs and/or the working tree, size-capped. Requires the read tier.",
	}, withGuard(d, tokenID, "diff", acl.TierRead,
		func(in DiffInput) string { return in.Repo },
		nil,
		diffTool(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "show_file",
		Description: "Read one file's content at a ref (text or base64 for binary). Paths are validated: no traversal, no .git internals. Requires the read tier.",
	}, withGuard(d, tokenID, "show_file", acl.TierRead,
		func(in ShowFileInput) string { return in.Repo },
		func(in ShowFileInput) map[string]any {
			ref := in.Ref
			if ref == "" {
				ref = "HEAD"
			}
			return map[string]any{"ref": ref, "path": in.Path}
		},
		showFile(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_branches",
		Description: "List local and remote-tracking branches of a repo with their commit shas. Requires the read tier.",
	}, withGuard(d, tokenID, "list_branches", acl.TierRead,
		func(in ListBranchesInput) string { return in.Repo },
		nil,
		listBranches(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "fetch",
		Description: "Fetch origin, updating remote-tracking refs only (safe at read tier). Rate-limited per repo; throttled calls return cached state. Requires the read tier.",
	}, withGuard(d, tokenID, "fetch", acl.TierRead,
		func(in FetchInput) string { return in.Repo },
		nil,
		fetchTool(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "verify",
		Description: "Verify sync state: compare the client's head tree sha and dirty flag against host state for a branch. Match means content is guaranteed identical. Requires the read tier.",
	}, withGuard(d, tokenID, "verify", acl.TierRead,
		func(in VerifyInput) string { return in.Repo },
		func(in VerifyInput) map[string]any { return map[string]any{"branch": in.Branch} },
		verifyTool(d, tokenID)))
}

// withGuard enforces the ACL check and audit logging around a tool handler.
// repoFunc extracts the target repo ID from the input; an empty result skips
// the per-repo check (list_repos filters per repo inside its handler).
// paramsFunc extracts selected audit parameters (branch, ref, path) — never
// full payloads. Handler errors are returned as tool errors (IsError), not
// protocol errors, so the client LLM can see and self-correct: the go-sdk's
// AddTool wrapper converts any regular handler error into an IsError
// CallToolResult (only a *jsonrpc.Error would stay a protocol-level error).
func withGuard[In, Out any](d *Deps, tokenID, tool string, required acl.Tier, repoFunc func(In) string, paramsFunc func(In) map[string]any, next mcp.ToolHandlerFor[In, Out]) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		repoID := repoFunc(in)
		if repoID != "" && !d.ACL.Authorize(tokenID, repoID, required) {
			d.Audit.Log(audit.Event{
				Token:  tokenID,
				Repo:   repoID,
				Tool:   tool,
				Status: "denied",
				Params: map[string]any{"required_tier": required.String()},
				Error:  "acl denied",
			})
			return nil, zero, &gitx.Error{
				Code:    CodeAuthzDenied,
				Message: fmt.Sprintf("token %q does not have %s access to repo %q", tokenID, required, repoID),
			}
		}
		result, out, err := next(ctx, req, in)
		ev := audit.Event{Token: tokenID, Repo: repoID, Tool: tool, Status: "ok"}
		if paramsFunc != nil {
			ev.Params = paramsFunc(in)
		}
		if err != nil {
			ev.Status = "error"
			ev.Error = err.Error()
		}
		d.Audit.Log(ev)
		return result, out, err
	}
}
