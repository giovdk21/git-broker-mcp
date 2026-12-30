package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// rewritePlanCap caps the number of commits listed in the plan/output.
const rewritePlanCap = 50

// rewriteRangeCap caps how many unpushed commits one call may rewrite.
const rewriteRangeCap = 1000

// RewriteUnpushedIdentityInput is the input for the rewrite_unpushed_identity tool.
type RewriteUnpushedIdentityInput struct {
	repoInput
	Confirm bool `json:"confirm" jsonschema:"False returns the plan only (no mutation) — show it to the user. True performs the rewrite after the user confirmed the plan."`
}

// RewriteCommit describes one commit in the plan or the rewrite result.
type RewriteCommit struct {
	OldSHA  string `json:"old_sha" jsonschema:"Commit sha before the rewrite."`
	NewSHA  string `json:"new_sha,omitempty" jsonschema:"Commit sha after the rewrite (empty in plan mode)."`
	Subject string `json:"subject" jsonschema:"Commit subject line."`
	Author  string `json:"author" jsonschema:"Current author, formatted Name <email>."`
}

// RewriteUnpushedIdentityOutput is the result of the rewrite_unpushed_identity tool.
type RewriteUnpushedIdentityOutput struct {
	TargetName      string          `json:"target_name" jsonschema:"Repo-local author name the commits are rewritten to."`
	TargetEmail     string          `json:"target_email" jsonschema:"Repo-local author email the commits are rewritten to."`
	Branch          string          `json:"branch" jsonschema:"Current branch the rewrite applies to."`
	OldTip          string          `json:"old_tip" jsonschema:"Branch tip before the rewrite."`
	NewTip          string          `json:"new_tip,omitempty" jsonschema:"Branch tip after the rewrite (confirm mode only)."`
	BackupRef       string          `json:"backup_ref,omitempty" jsonschema:"Backup ref preserving the pre-rewrite tip (confirm mode only)."`
	Rewritten       int             `json:"rewritten" jsonschema:"Number of commits rewritten (0 in plan mode)."`
	AffectedCommits int             `json:"affected_commits" jsonschema:"Total commits in the rewrite scope (unpushed, current branch) — what confirm=true rewrites; equals Rewritten in confirm mode."`
	Commits         []RewriteCommit `json:"commits,omitempty" jsonschema:"Plan or old→new mapping, capped; Truncated reports overflow."`
	Truncated       bool            `json:"truncated,omitempty" jsonschema:"The commits list was capped."`
	Note            string          `json:"note,omitempty" jsonschema:"Extra context, e.g. plan-only mode or nothing to rewrite."`
}

// rewriteUnpushedIdentityTool rewrites the author/committer identity of
// UNPUBLISHED commits — those reachable from HEAD but not from any
// remote-tracking ref — on the current branch, to the repo's current
// repo-local identity (set first with set_repo_identity). It never touches
// published history: there is no force-push anywhere in the broker, and if a
// "unpushed" commit turns out to be published already (stale remote-tracking
// refs), the next push fails non-fast-forward instead of rewriting the
// remote.
//
// confirm=false returns the plan only (no mutation) so the agent can show
// the user exactly which commits would change; confirm=true performs the
// rewrite. Trees, messages, dates and all other headers are preserved
// byte-for-byte — only the author/committer name and email change — so tree-
// hash equality (the sync contract) still holds and clients re-verify with
// verify/pull. Commit shas change; a backup ref preserves the old tip.
//
// The rewrite is done in Go (cat-file + hash-object), never through a
// shell, so client-supplied identity strings cannot inject into anything.
func rewriteUnpushedIdentityTool(d *Deps, tokenID string) mcp.ToolHandlerFor[RewriteUnpushedIdentityInput, RewriteUnpushedIdentityOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in RewriteUnpushedIdentityInput) (*mcp.CallToolResult, RewriteUnpushedIdentityOutput, error) {
		var out RewriteUnpushedIdentityOutput
		if err := identityToolsGate(d, "rewrite_unpushed_identity"); err != nil {
			return nil, out, err
		}
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		// Target identity: the repo-local one, set via set_repo_identity.
		targetName, errName := d.localConfig(ctx, repo, "user.name")
		targetEmail, errEmail := d.localConfig(ctx, repo, "user.email")
		if errName != nil || errEmail != nil || targetName == "" || targetEmail == "" {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "repo has no repo-local identity: call set_repo_identity first (with the user's confirmed name and email)"}
		}
		out.TargetName = targetName
		out.TargetEmail = targetEmail

		// Current branch only; detached HEAD is refused.
		branchRes, err := d.git(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "HEAD is detached: check out a branch before rewriting its unpushed commits"}
		}
		branch := strings.TrimSpace(branchRes.Stdout)
		if isBackupRefName(branch) {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "HEAD is on a broker-internal snapshot branch; check out a regular branch before rewriting unpushed commits"}
		}
		out.Branch = branch

		oldTipRes, err := d.git(ctx, repo, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "no commits to rewrite (empty repo)"}
		}
		oldTip := strings.TrimSpace(oldTipRes.Stdout)
		out.OldTip = oldTip

		// The unpushed range: reachable from HEAD, not from any
		// remote-tracking ref. Oldest first (topo) so parents are rewritten
		// before their children.
		logRes, err := d.gitCaptureLimit(ctx, repo, 1<<20, "log",
			"--format=%H%x00%an%x00%ae%x00%s", "--topo-order", "--reverse", "HEAD", "--not", "--remotes")
		if err != nil {
			return nil, out, err
		}
		if logRes.Truncated {
			return nil, out, &gitx.Error{Code: CodeTooLarge, Message: "unpushed commit list exceeded the capture cap"}
		}
		var plan []RewriteCommit
		for _, line := range strings.Split(strings.TrimRight(logRes.Stdout, "\n"), "\n") {
			if line == "" {
				continue
			}
			f := strings.Split(line, "\x00")
			if len(f) != 4 {
				continue
			}
			plan = append(plan, RewriteCommit{
				OldSHA:  f[0],
				Author:  f[1] + " <" + f[2] + ">",
				Subject: f[3],
			})
		}
		out.AffectedCommits = len(plan)
		if len(plan) == 0 {
			out.Note = "no unpushed commits: every commit on " + branch + " is already on a remote-tracking ref"
			return nil, out, nil
		}
		if len(plan) > rewriteRangeCap {
			return nil, out, &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("%d unpushed commits exceeds the per-call cap of %d", len(plan), rewriteRangeCap)}
		}
		out.Commits = plan
		if len(plan) > rewritePlanCap {
			out.Commits = plan[:rewritePlanCap]
			out.Truncated = true
		}
		if !in.Confirm {
			out.Note = "plan only — no changes made; show this to the user and call again with confirm=true to perform the rewrite"
			return nil, out, nil
		}

		// Perform the rewrite: rebuild each commit object in Go with the
		// target identity, preserving tree, parents (mapped), dates,
		// message and all other headers byte-for-byte.
		mapping := make(map[string]string, len(plan))
		newTip := oldTip
		for i := range plan {
			raw, err := d.git(ctx, repo, "cat-file", "commit", plan[i].OldSHA)
			if err != nil {
				return nil, out, err
			}
			if raw.Truncated {
				// A truncated commit object would be rebuilt corrupt and
				// written with hash-object -w; refuse instead (same pattern
				// as backupRefs in apply.go).
				return nil, out, &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("commit %s exceeds the %d byte capture cap and cannot be rewritten safely", plan[i].OldSHA, gitx.MaxCaptureBytes)}
			}
			obj := rewriteCommitObject(raw.Stdout, targetName, targetEmail, mapping)
			res, err := d.gitStdin(ctx, repo, []byte(obj), "hash-object", "-t", "commit", "-w", "--stdin")
			if err != nil {
				return nil, out, err
			}
			newSHA := strings.TrimSpace(res.Stdout)
			mapping[plan[i].OldSHA] = newSHA
			newTip = newSHA
			if i < len(out.Commits) {
				out.Commits[i].NewSHA = newSHA
			}
		}
		out.Rewritten = len(plan)
		out.NewTip = newTip

		// Backup ref for the old tip, then move the branch with an
		// old-value guard (optimistic concurrency: HEAD must not have moved).
		ts := strings.ReplaceAll(time.Now().UTC().Format(time.RFC3339Nano), ":", "-")
		backupRef := "refs/heads/backup/pre-identity-rewrite-" + ts
		if _, err := d.git(ctx, repo, d.disarmArgs("update-ref", backupRef, oldTip)...); err != nil {
			return nil, out, err
		}
		out.BackupRef = backupRef
		if err := d.pruneBackupRefs(ctx, repo); err != nil {
			d.Audit.Log(audit.Event{Token: tokenID, Repo: repo.ID, Tool: "backup_prune", Status: "error", Error: err.Error()})
		}
		if _, err := d.git(ctx, repo, d.disarmArgs("update-ref", "refs/heads/"+branch, newTip, oldTip)...); err != nil {
			return nil, out, err
		}
		out.Note = "rewritten; commit shas changed (trees, dates and messages preserved) — clients should re-verify with verify/pull"

		// Detail event: the guard's own event carries only the input, so
		// record what actually changed for auditability.
		d.Audit.Log(audit.Event{
			Token:  tokenID,
			Repo:   repo.ID,
			Tool:   "rewrite_unpushed_identity",
			Status: "ok",
			Params: map[string]any{
				"old_tip":      oldTip,
				"new_tip":      newTip,
				"rewritten":    len(plan),
				"backup_ref":   backupRef,
				"target_email": targetEmail,
			},
		})
		return nil, out, nil
	}
}

// rewriteCommitObject rebuilds one raw commit object with a new author and
// committer identity. Tree, parents (mapped through rewritten ancestors),
// dates, message and every other header are preserved byte-for-byte; only
// the name/email part of the author and committer ident lines changes.
func rewriteCommitObject(raw, name, email string, mapping map[string]string) string {
	header, body, found := strings.Cut(raw, "\n\n")
	if !found {
		return raw // malformed object; leave verbatim rather than corrupt
	}
	lines := strings.Split(header, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "parent "):
			p := strings.TrimPrefix(line, "parent ")
			if mapped, ok := mapping[p]; ok {
				out = append(out, "parent "+mapped)
			} else {
				out = append(out, line)
			}
		case strings.HasPrefix(line, "author "):
			out = append(out, rewriteIdentLine(line, "author ", name, email))
		case strings.HasPrefix(line, "committer "):
			out = append(out, rewriteIdentLine(line, "committer ", name, email))
		default:
			// tree, encoding, gpgsig and continuation lines: verbatim.
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n") + "\n\n" + body
}

// rewriteIdentLine replaces the name/email part of an ident header line
// ("author Name <email> 1700000000 +0000"), keeping the date verbatim.
func rewriteIdentLine(line, prefix, name, email string) string {
	rest := strings.TrimPrefix(line, prefix)
	idx := strings.LastIndex(rest, "> ")
	if idx < 0 {
		return line // unparseable ident; leave verbatim
	}
	return prefix + name + " <" + email + "> " + rest[idx+2:]
}
