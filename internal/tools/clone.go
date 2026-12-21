package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Step 5 of the large-import batch — the host→client full-tree transfer
// ("clone"). The dual-history model means host and client commit shas never
// match, so this is emphatically NOT a git clone: it exports the branch
// tip's TREE as a tar.gz over the data plane, plus the head/tree shas for
// bookkeeping and tree-hash verification. The client makes its own root
// commit locally; ongoing sync then flows through the patch tools.
// Native git-object transfer / broker-as-origin remains a v2 exploration.

// CloneRepoInput is the input for the clone_repo tool.
type CloneRepoInput struct {
	repoInput
	Branch string `json:"branch,omitempty" jsonschema:"Branch to export. Omitted means the host's default branch (the HEAD symref target, as advertised by list_repos)."`
}

// CloneRepoOutput is the result of the clone_repo tool.
type CloneRepoOutput struct {
	Branch      string        `json:"branch" jsonschema:"Branch that was exported."`
	HeadSHA     string        `json:"head_sha" jsonschema:"Host commit sha of the exported tip — record it as your base_sha bookkeeping for later pull/apply_commits calls."`
	HeadTreeSHA string        `json:"head_tree_sha" jsonschema:"Tree sha of the exported tip — after extracting and committing locally, verify your tree hash equals this."`
	Download    *DownloadInfo `json:"download" jsonschema:"Single-use download URL for the tar.gz tree archive. Stream it, verify sha256+size, extract, commit locally, and verify the tree hash."`
	Message     string        `json:"message" jsonschema:"Human-readable summary with harness instructions."`
}

// cloneRepo exports a branch tip's full tree as a tar.gz download. Read-only
// on the host: git archive reads objects only. The archive is spooled to
// disk under the configured compressed cap (archive.upload_max_mb, shared
// with the bootstrap upload) and streamed through a single-use download
// capability — bulk data never flows through the tool call.
//
// Client-side contract (the broker cannot see client folders, so these
// gates live in the harness/skill, documented in docs/client-harness.md):
// only clone into an EMPTY folder (except .git and
// .git-broker-mcp.local.json); if the folder has content, stop and ask the
// user to back it up and confirm first.
func cloneRepo(d *Deps, tokenID string) mcp.ToolHandlerFor[CloneRepoInput, CloneRepoOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in CloneRepoInput) (*mcp.CallToolResult, CloneRepoOutput, error) {
		var out CloneRepoOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		if d.DataPlane == nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "data plane is not configured on this broker"}
		}
		if d.Git == nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "git executor is not configured"}
		}
		defer d.lock(repo.ID)()

		branch := in.Branch
		if branch == "" {
			branch = d.currentBranch(ctx, repo)
			if branch == "" {
				branch = "HEAD"
			}
		} else if err := d.checkBranchName(ctx, repo, branch); err != nil {
			return nil, out, err
		}

		// Resolve the tip by sha so the archived tree matches head_sha
		// exactly even if an operator moves the ref concurrently (the
		// per-repo lock already prevents broker-side moves).
		head, err := d.resolveBranch(ctx, repo, branch)
		if err != nil {
			if branch == "HEAD" {
				return nil, out, &gitx.Error{Code: CodeNotFound, Message: "repo has no commits yet — nothing to clone (bootstrap it first with apply_commits or bootstrap_import)"}
			}
			return nil, out, err
		}
		treeRes, err := d.git(ctx, repo, "rev-parse", "--verify", head+"^{tree}")
		if err != nil {
			return nil, out, err
		}

		// Spool the archive to disk under the shared compressed cap;
		// dl-* naming lets the startup orphan sweep reap it after a crash.
		randBytes := make([]byte, 8)
		if _, err := rand.Read(randBytes); err != nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "random: " + err.Error()}
		}
		spoolPath := filepath.Join(d.DataPlane.Dir(), "dl-clone-"+hex.EncodeToString(randBytes))
		defer os.Remove(spoolPath) // no-op once BeginDownloadFile has renamed it
		cap := d.Archive.UploadMaxBytes()
		n, sum, truncated, err := d.Git.GitToFile(ctx, repo.Path, d.Git.FetchTimeout, cap, spoolPath, "archive", "--format=tar.gz", head)
		if err != nil {
			return nil, out, err
		}
		if truncated {
			return nil, out, &gitx.Error{Code: CodeTooLarge, Message: fmt.Sprintf("archive of %s exceeds the %d byte compressed cap (archive.upload_max_mb); ask the operator to raise it", branch, cap)}
		}

		instr, err := d.DataPlane.BeginDownloadFile(tokenID, repo.ID, "clone_repo", spoolPath, n, sum)
		if err != nil {
			return nil, out, &gitx.Error{Code: gitx.CodeGitError, Message: "begin download: " + err.Error()}
		}
		out.Branch = branch
		out.HeadSHA = head
		out.HeadTreeSHA = trimLine(treeRes.Stdout)
		out.Download = &DownloadInfo{
			URL:       instr.URL,
			ExpiresAt: instr.ExpiresAt.UTC().Format(time.RFC3339),
			SHA256:    instr.SHA256,
			Size:      instr.Size,
		}
		out.Message = fmt.Sprintf("exported %s at %s as a tar.gz tree archive (%d bytes); extract it into an EMPTY client folder, commit locally, and verify your tree hash equals head_tree_sha %s", branch, head, n, out.HeadTreeSHA)
		return nil, out, nil
	}
}
