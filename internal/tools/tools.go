// Package tools wires the MCP server: one mcp.Server per token (so tool
// handlers close over the caller's identity), tool registration with an
// ACL + audit guard around every handler, and the full HTTP handler chain
// (auth middleware around the Streamable HTTP transport).
package tools

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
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

	// AuthorName / AuthorEmail are the git identity host-side commits are
	// authored under. Author is the same identity formatted for
	// the audit log.
	AuthorName  string
	AuthorEmail string

	Git   *gitx.Executor // hardened subprocess executor
	Locks *gitx.Locker   // per-repo mutex
	Fetch *FetchThrottle // per-repo fetch rate limit

	// DataPlane is the out-of-band upload/download plane. Nil in
	// old fixtures: tools that need it fail with a clear error and the
	// data-plane routes 404.
	DataPlane *dataplane.Store
	// Endpoint is the MCP endpoint path used for request dispatch
	// (default "/mcp").
	Endpoint string
}

// NewHandler builds the full HTTP handler: request dispatch between the MCP
// endpoint and the data-plane endpoints, each behind the same bearer
// auth + Origin validation middleware.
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
	mcpHandler := d.Auth.Middleware(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		id, ok := auth.IdentityFrom(r.Context())
		if !ok {
			return nil // auth middleware already rejected the request
		}
		return servers[id.TokenID]
	}, &mcp.StreamableHTTPOptions{}))

	var dpHandler http.Handler
	if d.DataPlane != nil {
		dpMux := http.NewServeMux()
		dpMux.Handle(dataplane.UploadPath, d.Auth.Middleware(http.HandlerFunc(d.DataPlane.UploadHandler)))
		dpMux.Handle(dataplane.DownloadPath, d.Auth.Middleware(http.HandlerFunc(d.DataPlane.DownloadHandler)))
		dpHandler = dpMux
	}

	endpoint := d.Endpoint
	if endpoint == "" {
		endpoint = "/mcp"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == endpoint:
			mcpHandler.ServeHTTP(w, r)
		case dpHandler != nil && (strings.HasPrefix(r.URL.Path, dataplane.UploadPath) ||
			strings.HasPrefix(r.URL.Path, dataplane.DownloadPath)):
			dpHandler.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// registerTools registers every tool on one token's server. Each tool
// declares its required tier; the guard enforces ACL + audit before the
// handler runs. New tools are registered here.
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
		Description: "List commits of a repo, newest first, oneline format (sha + subject), with limit/offset pagination and a hard cap on entries. Compact by design: no author/date/body. Requires the read tier.",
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
		Description: "Summarize changes between refs and/or the working tree: per-file numstat + status and totals (compact by design — no diff text). Set want_patch to also get a single-use download URL for the full patch. Requires the read tier.",
	}, withGuard(d, tokenID, "diff", acl.TierRead,
		func(in DiffInput) string { return in.Repo },
		func(in DiffInput) map[string]any {
			return map[string]any{"base_ref": in.BaseRef, "target_ref": in.TargetRef, "path": in.Path, "want_patch": in.WantPatch}
		},
		diffTool(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "show_file",
		Description: "Describe one file at a ref: size, blob sha, line count, binary flag (compact by design — no content). Set want_content to also get a single-use download URL for the content. Paths are validated: no traversal, no .git internals. Requires the read tier.",
	}, withGuard(d, tokenID, "show_file", acl.TierRead,
		func(in ShowFileInput) string { return in.Repo },
		func(in ShowFileInput) map[string]any {
			ref := in.Ref
			if ref == "" {
				ref = "HEAD"
			}
			return map[string]any{"ref": ref, "path": in.Path, "want_content": in.WantContent}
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

	// ---- Write tier ----

	mcp.AddTool(s, &mcp.Tool{
		Name:        "apply_commits",
		Description: "Replay client commits onto the host clone. Two steps: (1) call with commit metadata only (message + patch name/size/sha256) — the broker answers upload_required with single-use upload URLs and a request_state; (2) stream each patch file to its URL with PUT, then retry with request_state set. Each patch is then hardened (no traversal, no .git internals, no escaping symlinks, size-capped), applied, and committed under the host identity with fresh timestamps. The host HEAD must equal base_sha exactly at retry time (optimistic concurrency); a mismatch is rejected with divergence info. All-or-nothing: any failure rolls back to base_sha. Empty base_sha bootstraps an empty repo/branch (non-empty repos refused unless allow_nonempty, which snapshots refs to backup refs first). Requires the read+write tier.",
	}, withGuard(d, tokenID, "apply_commits", acl.TierWrite,
		func(in ApplyCommitsInput) string { return in.Repo },
		func(in ApplyCommitsInput) map[string]any {
			patches := make([]map[string]any, 0, len(in.Commits))
			for _, c := range in.Commits {
				patches = append(patches, map[string]any{
					"name": c.Patch.Name, "size": c.Patch.Size, "sha256": c.Patch.SHA256,
				})
			}
			params := map[string]any{
				"branch":         in.Branch,
				"base_sha":       in.BaseSHA,
				"commits":        len(in.Commits),
				"allow_nonempty": in.AllowNonempty,
				"patches":        patches,
			}
			if in.RequestState != "" {
				// Log the state by prefix only, like capability URLs.
				state := in.RequestState
				if len(state) > 8 {
					state = state[:8]
				}
				params["request_state"] = state
			}
			return params
		},
		applyCommits(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "push",
		Description: "Push a local branch to origin (same name on the remote) using the host's credentials. Enforces the token's push rules: the branch must match an allow glob, must not match a deny entry (default: main, master), and force-push requires force_push: true. Requires the read+write tier.",
	}, withGuard(d, tokenID, "push", acl.TierWrite,
		func(in PushInput) string { return in.Repo },
		func(in PushInput) map[string]any {
			return map[string]any{"branch": in.Branch, "force": in.Force}
		},
		pushTool(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "pull",
		Description: "Downstream sync: returns the new host head/tree shas plus a single-use download URL for the patch (git diff --binary) between the client's last-known host sha (base_sha) and the current branch tip. Stream the patch to disk, apply locally with git apply, commit, and verify the tree sha. Read-only on the host; call fetch first for the latest remote state. Requires the read+write tier.",
	}, withGuard(d, tokenID, "pull", acl.TierWrite,
		func(in PullInput) string { return in.Repo },
		func(in PullInput) map[string]any {
			return map[string]any{"branch": in.Branch, "base_sha": in.BaseSHA}
		},
		pullTool(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "switch_branch",
		Description: "Check out an existing branch on the host clone. Refused when the host working tree is dirty. Requires the read+write tier.",
	}, withGuard(d, tokenID, "switch_branch", acl.TierWrite,
		func(in SwitchBranchInput) string { return in.Repo },
		func(in SwitchBranchInput) map[string]any { return map[string]any{"branch": in.Branch} },
		switchBranchTool(d, tokenID)))

	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_branch",
		Description: "Create and check out a new branch on the host clone from a base ref (default HEAD). Refused when the branch exists or the host working tree is dirty. Requires the read+write tier.",
	}, withGuard(d, tokenID, "create_branch", acl.TierWrite,
		func(in CreateBranchInput) string { return in.Repo },
		func(in CreateBranchInput) map[string]any {
			return map[string]any{"branch": in.Branch, "base_ref": in.BaseRef}
		},
		createBranchTool(d, tokenID)))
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
