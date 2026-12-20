package tools

import (
	"context"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StatusInput is the input for the status tool.
type StatusInput struct {
	repoInput
}

// StatusEntry is one changed path from git status --porcelain=v2.
type StatusEntry struct {
	Status   string `json:"status" jsonschema:"Two-letter XY status (index, worktree), e.g. 'M ', 'MM', '??', 'UU'; 'R' entries carry orig_path"`
	Path     string `json:"path" jsonschema:"Repo-relative path of the change"`
	OrigPath string `json:"orig_path,omitempty" jsonschema:"Original path for renames/copies"`
}

// StatusOutput is the structured result of the status tool.
type StatusOutput struct {
	Branch   string        `json:"branch" jsonschema:"Current branch name; empty when detached or unborn"`
	Detached bool          `json:"detached" jsonschema:"True when HEAD is detached"`
	HeadSHA  string        `json:"head_sha" jsonschema:"HEAD commit sha; empty on an unborn branch"`
	Upstream string        `json:"upstream,omitempty" jsonschema:"Upstream tracking branch, if any"`
	Ahead    int           `json:"ahead" jsonschema:"Commits ahead of upstream"`
	Behind   int           `json:"behind" jsonschema:"Commits behind upstream"`
	Clean    bool          `json:"clean" jsonschema:"True when there are no modified, staged, unmerged, or untracked paths"`
	Entries  []StatusEntry `json:"entries,omitempty" jsonschema:"Changed paths (ignored files are omitted)"`
}

// status runs git status --porcelain=v2 -z --branch and parses it.
// The -z form is NUL-delimited, so paths with spaces parse unambiguously.
func status(d *Deps, tokenID string) mcp.ToolHandlerFor[StatusInput, StatusOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in StatusInput) (*mcp.CallToolResult, StatusOutput, error) {
		var out StatusOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		res, err := d.git(ctx, repo, "status", "--porcelain=v2", "-z", "--branch")
		if err != nil {
			return nil, out, err
		}
		out, err = parseStatusV2(res.Stdout)
		if err != nil {
			return nil, out, err
		}
		return nil, out, nil
	}
}

// parseStatusV2 parses `git status --porcelain=v2 -z --branch` output.
func parseStatusV2(data string) (StatusOutput, error) {
	var out StatusOutput
	out.Clean = true
	tokens := strings.Split(data, "\x00")
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "# ") {
			header := strings.TrimPrefix(tok, "# ")
			key, val, _ := strings.Cut(header, " ")
			switch key {
			case "branch.oid":
				if val != "(initial)" {
					out.HeadSHA = val
				}
			case "branch.head":
				if val == "(detached)" {
					out.Detached = true
				} else {
					out.Branch = val
				}
			case "branch.upstream":
				out.Upstream = val
			case "branch.ab":
				// "+A -B"
				fields := strings.Fields(val)
				if len(fields) == 2 {
					out.Ahead, _ = strconv.Atoi(strings.TrimPrefix(fields[0], "+"))
					out.Behind, _ = strconv.Atoi(strings.TrimPrefix(fields[1], "-"))
				}
			}
			continue
		}
		switch tok[0] {
		case '1': // ordinary changed entry: 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>
			fields := strings.SplitN(tok, " ", 9)
			if len(fields) < 9 {
				continue
			}
			out.Entries = append(out.Entries, StatusEntry{Status: fields[1], Path: fields[8]})
			out.Clean = false
		case '2': // rename/copy: 2 <XY> ... <X><score> <path> NUL <origPath>
			fields := strings.SplitN(tok, " ", 10)
			if len(fields) < 10 {
				continue
			}
			entry := StatusEntry{Status: fields[1], Path: fields[9]}
			if i+1 < len(tokens) {
				i++
				entry.OrigPath = tokens[i]
			}
			out.Entries = append(out.Entries, entry)
			out.Clean = false
		case 'u': // unmerged: u <XY> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
			fields := strings.SplitN(tok, " ", 11)
			if len(fields) < 11 {
				continue
			}
			out.Entries = append(out.Entries, StatusEntry{Status: fields[1], Path: fields[10]})
			out.Clean = false
		case '?': // untracked: ? <path>
			fields := strings.SplitN(tok, " ", 2)
			if len(fields) < 2 {
				continue
			}
			out.Entries = append(out.Entries, StatusEntry{Status: "??", Path: fields[1]})
			out.Clean = false
		case '!': // ignored: ! <path> — omitted from entries, never dirty
		}
	}
	return out, nil
}
