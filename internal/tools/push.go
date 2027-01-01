package tools

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/repos"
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
	// UpstreamSet reports whether this push established the branch's upstream
	// tracking config on the host (both branch.<name> keys were entirely
	// absent before). Omitted (false) when tracking was already configured or
	// the auto-track was skipped — see ADR 0024.
	UpstreamSet bool   `json:"upstream_set,omitempty" jsonschema:"Absent unless this push established the branch's upstream tracking config on the host (both branch.<name> keys were entirely absent before); omitted when tracking was already configured or auto-track was skipped."`
	Message     string `json:"message" jsonschema:"Human-readable summary."`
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
			return nil, out, toolErr(CodeNoRemote, "repo has no origin remote on the host; push is unavailable (add an origin remote to enable sync)")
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
			return nil, out, toolErr(CodePushDenied, err.Error())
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
		// Auto-track (ADR 0024): on the first successful broker push of a
		// branch, establish its upstream tracking config on the host when
		// both branch.<name> keys are entirely absent. Never clobbers
		// existing config; a failure here never fails the push.
		out.UpstreamSet = d.autoTrackUpstream(ctx, repo, tokenID, in.Branch)
		out.Message = fmt.Sprintf("pushed %s to origin at %s", in.Branch, sha)
		return nil, out, nil
	}
}

// autoTrackUpstream establishes the branch's upstream tracking config on the
// host after a successful push, but only when both branch.<name>.remote and
// branch.<name>.merge are entirely absent (ADR 0024). Git resolves
// <branch>@{upstream} only when both keys are present and honors custom
// values when they are, so any key present means skip — the broker never
// clobbers operator config. The mapping is fixed server-side (remote origin,
// same branch name, built from the validated branch name). Returns true only
// when this call performed the auto-track; skips and failures are audit-logged
// except the plain both-keys-present steady state, which is silent — and none
// of them fails the already-successful push.
func (d *Deps) autoTrackUpstream(ctx context.Context, repo repos.Repo, tokenID, branch string) bool {
	remotePresent, mergePresent, ok := d.branchUpstreamConfigPresence(ctx, repo, branch)
	switch {
	case !ok:
		d.auditEvent(tokenID, repo.ID, "push", "error", map[string]any{"branch": branch, "auto_track": "skipped-config-unreadable"})
		return false
	case remotePresent && mergePresent:
		// Both keys present: the branch is tracked (standard or custom
		// values) — silent skip; the push itself is already audited by the
		// guard, and the broker never clobbers existing config.
		return false
	case remotePresent || mergePresent:
		// Partial config (exactly one key): git reports "no upstream
		// configured" yet a key exists — notable, so audit-log the skip.
		// Never clobber the present key; the operator decides.
		d.auditEvent(tokenID, repo.ID, "push", "ok", map[string]any{"branch": branch, "auto_track": "skipped-config-partial", "remote_present": remotePresent, "merge_present": mergePresent})
		return false
	}
	// Both keys absent. The tracking ref must exist before we point upstream
	// at it — after a successful push it does (push updates
	// refs/remotes/origin/<branch>), but verify rather than assume.
	if _, err := d.git(ctx, repo, "rev-parse", "--verify", "refs/remotes/origin/"+branch+"^{commit}"); err != nil {
		d.auditEvent(tokenID, repo.ID, "push", "error", map[string]any{"branch": branch, "auto_track": "skipped-tracking-ref-missing"})
		return false
	}
	if _, err := d.git(ctx, repo, d.disarmArgs("branch", "--set-upstream-to=origin/"+branch, branch)...); err != nil {
		d.auditEvent(tokenID, repo.ID, "push", "error", map[string]any{"branch": branch, "auto_track": "set-failed", "error": err.Error()})
		return false
	}
	d.auditEvent(tokenID, repo.ID, "push", "ok", map[string]any{"branch": branch, "auto_track": "set", "upstream_set": true})
	return true
}
