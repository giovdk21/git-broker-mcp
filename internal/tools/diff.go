package tools

import (
	"context"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// maxDiffFiles caps the per-file list in a compact diff response; totals
// always cover the full change.
const maxDiffFiles = 500

// DiffInput is the input for the diff tool.
type DiffInput struct {
	repoInput
	BaseRef   string `json:"base_ref,omitempty" jsonschema:"Base ref (branch, tag, HEAD, sha). With only base_ref: diff between it and the working tree. Omit both for working tree vs index"`
	TargetRef string `json:"target_ref,omitempty" jsonschema:"Target ref; with base_ref, diff between the two refs"`
	Path      string `json:"path,omitempty" jsonschema:"Optional repo-relative path to limit the diff to (literal, not a glob)"`
	WantPatch bool   `json:"want_patch,omitempty" jsonschema:"Also return a single-use download URL for the full patch (git diff --binary). Compact numstat is always returned."`
}

// DiffFileStat is one file's compact change summary.
type DiffFileStat struct {
	Status  string `json:"status" jsonschema:"Change status: A (added), M (modified), D (deleted), R (renamed), C (copied), T (type changed)"`
	Path    string `json:"path" jsonschema:"Repo-relative path (new side for renames/copies)"`
	OldPath string `json:"old_path,omitempty" jsonschema:"Old path for renames/copies"`
	Added   int    `json:"added" jsonschema:"Inserted lines (0 for binary files)"`
	Deleted int    `json:"deleted" jsonschema:"Deleted lines (0 for binary files)"`
	Binary  bool   `json:"binary,omitempty" jsonschema:"True for binary files (line counts are not meaningful)"`
}

// DiffTotals summarizes the whole change.
type DiffTotals struct {
	Files      int `json:"files" jsonschema:"Files changed"`
	Insertions int `json:"insertions" jsonschema:"Total inserted lines"`
	Deletions  int `json:"deletions" jsonschema:"Total deleted lines"`
	Binary     int `json:"binary" jsonschema:"Binary files changed"`
}

// DiffOutput is the result of the diff tool: compact numstat
// by default; the full patch only via a download URL.
type DiffOutput struct {
	Files     []DiffFileStat `json:"files" jsonschema:"Per-file change summary (capped; see truncated)"`
	Totals    DiffTotals     `json:"totals" jsonschema:"Totals over the full change"`
	Truncated bool           `json:"truncated,omitempty" jsonschema:"True when the file list was capped (totals are still exact)"`
	BaseRef   string         `json:"base_ref,omitempty" jsonschema:"Echo of the base ref"`
	TargetRef string         `json:"target_ref,omitempty" jsonschema:"Echo of the target ref"`
	Path      string         `json:"path,omitempty" jsonschema:"Echo of the path filter"`
	Download  *DownloadInfo  `json:"download,omitempty" jsonschema:"Single-use download URL for the full patch (when want_patch was set)"`
}

// diffTool summarizes changes between refs and/or the working tree as
// numstat + name-status: no diff text inline — the full patch is
// offered over the download data plane when want_patch is set. Untracked
// files never appear in git diff output. All diff invocations pass
// --no-ext-diff --no-textconv so repository-configured external drivers
// cannot alter machine-consumed output (or run with broker privileges).
func diffTool(d *Deps, tokenID string) mcp.ToolHandlerFor[DiffInput, DiffOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in DiffInput) (*mcp.CallToolResult, DiffOutput, error) {
		out := DiffOutput{BaseRef: in.BaseRef, TargetRef: in.TargetRef, Path: in.Path}
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		args := []string{"diff"}
		switch {
		case in.BaseRef != "" && in.TargetRef != "":
			if err := validateRef(in.BaseRef); err != nil {
				return nil, out, err
			}
			if err := validateRef(in.TargetRef); err != nil {
				return nil, out, err
			}
			args = append(args, in.BaseRef, in.TargetRef)
		case in.BaseRef != "":
			if err := validateRef(in.BaseRef); err != nil {
				return nil, out, err
			}
			args = append(args, in.BaseRef)
		case in.TargetRef != "":
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "target_ref requires base_ref"}
		}
		if in.Path != "" {
			if err := validateRepoPath(in.Path); err != nil {
				return nil, out, err
			}
			args = append(args, "--", in.Path)
		}
		defer d.lock(repo.ID)()

		// Numstat (-z): "added\tdeleted\tpath\0" per file; renames/copies
		// carry an empty path field followed by old and new paths.
		numArgs := append([]string{"diff", "--numstat", "-z", "--no-ext-diff", "--no-textconv"}, args[1:]...)
		nres, err := d.git(ctx, repo, numArgs...)
		if err != nil {
			return nil, out, err
		}
		// Name-status (-z): "STATUS\0path\0" per file; renames/copies
		// carry old and new paths.
		stArgs := append([]string{"diff", "--name-status", "-z", "--no-ext-diff", "--no-textconv"}, args[1:]...)
		sres, err := d.git(ctx, repo, stArgs...)
		if err != nil {
			return nil, out, err
		}

		stats := parseNumstatZ(nres.Stdout)
		statuses := parseNameStatusZ(sres.Stdout)
		files := make([]DiffFileStat, 0, len(stats))
		for i, st := range stats {
			f := DiffFileStat{
				Status:  "M",
				Path:    st.path,
				OldPath: st.oldPath,
				Added:   st.added,
				Deleted: st.deleted,
				Binary:  st.binary,
			}
			if i < len(statuses) {
				f.Status = statuses[i].status
				if statuses[i].path != "" && statuses[i].path != st.path {
					// Defensive: the two outputs disagree; prefer numstat
					// paths but keep the status letter.
					f.Path = st.path
				}
				if statuses[i].oldPath != "" {
					f.OldPath = statuses[i].oldPath
				}
			}
			if f.OldPath != "" && f.Status == "M" {
				f.Status = "R"
			}
			files = append(files, f)
			out.Totals.Files++
			if st.binary {
				out.Totals.Binary++
			} else {
				out.Totals.Insertions += st.added
				out.Totals.Deletions += st.deleted
			}
		}
		if len(files) > maxDiffFiles {
			files = files[:maxDiffFiles]
			out.Truncated = true
		}
		out.Files = files

		if in.WantPatch {
			fullArgs := append([]string{"diff", "--binary", "--no-ext-diff", "--no-textconv"}, args[1:]...)
			fres, err := d.git(ctx, repo, fullArgs...)
			if err != nil {
				return nil, out, err
			}
			if fres.Truncated || len(fres.Stdout) > maxDownloadBytes {
				return nil, out, &gitx.Error{
					Code:    CodeTooLarge,
					Message: "full patch exceeds the " + strconv.Itoa(maxDownloadBytes) + " byte download limit; narrow the diff with base_ref/target_ref/path",
				}
			}
			dl, err := downloadInfo(d, tokenID, repo.ID, "diff", []byte(fres.Stdout))
			if err != nil {
				return nil, out, err
			}
			out.Download = dl
		}
		return nil, out, nil
	}
}

// numstatEntry is one parsed --numstat -z record.
type numstatEntry struct {
	added   int
	deleted int
	path    string
	oldPath string
	binary  bool
}

// parseNumstatZ parses `git diff --numstat -z` output. Records are
// NUL-separated: "added\tdeleted\tpath\0", or for renames/copies
// "added\tdeleted\t\0oldPath\0newPath\0". Binary files show "-" counts.
func parseNumstatZ(data string) []numstatEntry {
	var out []numstatEntry
	fields := strings.Split(data, "\x00")
	for i := 0; i < len(fields); {
		rec := fields[i]
		i++
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		e := numstatEntry{binary: parts[0] == "-"}
		if !e.binary {
			e.added, _ = strconv.Atoi(parts[0])
			e.deleted, _ = strconv.Atoi(parts[1])
		}
		if parts[2] == "" {
			// Rename/copy: old and new paths follow as separate fields.
			if i+1 < len(fields) {
				e.oldPath = fields[i]
				e.path = fields[i+1]
				i += 2
			}
		} else {
			e.path = parts[2]
		}
		if e.path != "" {
			out = append(out, e)
		}
	}
	return out
}

// statusEntry is one parsed --name-status -z record.
type statusEntry struct {
	status  string
	path    string
	oldPath string
}

// parseNameStatusZ parses `git diff --name-status -z` output: "STATUS\0path\0"
// per file, or "R100\0oldPath\0newPath\0" for renames/copies.
func parseNameStatusZ(data string) []statusEntry {
	var out []statusEntry
	fields := strings.Split(data, "\x00")
	for i := 0; i < len(fields); {
		status := fields[i]
		i++
		if status == "" {
			continue
		}
		e := statusEntry{status: status[:1]}
		if len(status) > 1 && (status[0] == 'R' || status[0] == 'C') {
			if i+1 < len(fields) {
				e.oldPath = fields[i]
				e.path = fields[i+1]
				i += 2
			}
		} else if i < len(fields) {
			e.path = fields[i]
			i++
		}
		if e.path != "" {
			out = append(out, e)
		}
	}
	return out
}
