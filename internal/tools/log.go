package tools

import (
	"context"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// LogInput is the input for the log tool.
type LogInput struct {
	repoInput
	Ref    string `json:"ref,omitempty" jsonschema:"Branch, tag, HEAD, or sha to start from (default HEAD); optional ~N/^N suffix"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Max commits to return (default 20, max 100)"`
	Offset int    `json:"offset,omitempty" jsonschema:"Commits to skip for pagination (default 0)"`
}

// CommitInfo is one commit in a log result.
type CommitInfo struct {
	SHA         string `json:"sha" jsonschema:"Full commit sha"`
	AuthorName  string `json:"author_name" jsonschema:"Author name"`
	AuthorEmail string `json:"author_email" jsonschema:"Author email"`
	Date        string `json:"date" jsonschema:"Author date, strict ISO 8601"`
	Subject     string `json:"subject" jsonschema:"Commit subject line"`
}

// LogOutput is the result of the log tool.
type LogOutput struct {
	Commits    []CommitInfo `json:"commits" jsonschema:"Commits, newest first"`
	HasMore    bool         `json:"has_more" jsonschema:"True when more commits exist beyond this page"`
	NextOffset int          `json:"next_offset,omitempty" jsonschema:"Offset to pass for the next page when has_more is true"`
}

const (
	defaultLogLimit = 20
	maxLogLimit     = 100
)

// log runs git log with a NUL-safe custom format and limit/offset pagination.
// It fetches limit+1 commits to compute has_more.
func logTool(d *Deps, tokenID string) mcp.ToolHandlerFor[LogInput, LogOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in LogInput) (*mcp.CallToolResult, LogOutput, error) {
		var out LogOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		ref := in.Ref
		if ref == "" {
			ref = "HEAD"
		}
		if err := validateRef(ref); err != nil {
			return nil, out, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = defaultLogLimit
		}
		if limit > maxLogLimit {
			limit = maxLogLimit
		}
		if in.Offset < 0 {
			return nil, out, &gitx.Error{Code: CodeInvalidArg, Message: "offset must be >= 0"}
		}
		defer d.lock(repo.ID)()

		// Fields are NUL-separated and every field is NUL-terminated, so
		// records parse by counting NULs. Commit content is attacker-
		// controlled (anyone who can push), and neither NUL nor newline can
		// appear in these fields: git rejects NUL bytes in commit messages
		// and ident lines, and %s joins subject lines with spaces. Control
		// bytes like \x1e/\x1f CAN appear in subjects, so they must never
		// be used as separators (they would allow forged commit records).
		format := "%H%x00%an%x00%ae%x00%aI%x00%s%x00"
		res, err := d.git(ctx, repo,
			"log",
			"--max-count="+strconv.Itoa(limit+1),
			"--skip="+strconv.Itoa(in.Offset),
			"--format="+format,
			ref, "--")
		if err != nil {
			return nil, out, err
		}
		commits, hasMore := parseLogPage(res.Stdout, limit)
		out.Commits = commits
		out.HasMore = hasMore
		if hasMore {
			out.NextOffset = in.Offset + limit
		}
		return nil, out, nil
	}
}

// parseLogPage parses the NUL-separated log format into commits and reports
// whether more commits exist beyond limit. Records are separated by git's
// inter-commit newline, which lands as a prefix on the next record's first
// field; it is trimmed there. Pure function: unit-tested against recorded
// fixtures without git.
func parseLogPage(data string, limit int) ([]CommitInfo, bool) {
	const fieldsPerRecord = 5
	var commits []CommitInfo
	tokens := strings.Split(data, "\x00")
	for i := 0; i+fieldsPerRecord <= len(tokens); i += fieldsPerRecord {
		rec := tokens[i : i+fieldsPerRecord]
		// The inter-record "\n" (possibly "\r\n") prefixes the next SHA.
		rec[0] = strings.TrimLeft(rec[0], "\r\n")
		if rec[0] == "" && rec[1] == "" && rec[2] == "" && rec[3] == "" && rec[4] == "" {
			continue
		}
		commits = append(commits, CommitInfo{
			SHA:         rec[0],
			AuthorName:  rec[1],
			AuthorEmail: rec[2],
			Date:        rec[3],
			Subject:     rec[4],
		})
	}
	if len(commits) > limit {
		return commits[:limit], true
	}
	return commits, false
}
