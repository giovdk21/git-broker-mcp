package tools

import (
	"context"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// maxDiffBytes caps the diff text returned to a client.
const maxDiffBytes = 1 << 20 // 1 MiB

// DiffInput is the input for the diff tool.
type DiffInput struct {
	repoInput
	BaseRef   string `json:"base_ref,omitempty" jsonschema:"Base ref (branch, tag, HEAD, sha). With only base_ref: diff between it and the working tree. Omit both for working tree vs index"`
	TargetRef string `json:"target_ref,omitempty" jsonschema:"Target ref; with base_ref, diff between the two refs"`
	Path      string `json:"path,omitempty" jsonschema:"Optional repo-relative path to limit the diff to (literal, not a glob)"`
}

// DiffOutput is the result of the diff tool.
type DiffOutput struct {
	Diff      string `json:"diff" jsonschema:"Unified diff text"`
	Truncated bool   `json:"truncated" jsonschema:"True when the diff exceeded the size cap and was cut"`
	BaseRef   string `json:"base_ref,omitempty" jsonschema:"Echo of the base ref"`
	TargetRef string `json:"target_ref,omitempty" jsonschema:"Echo of the target ref"`
	Path      string `json:"path,omitempty" jsonschema:"Echo of the path filter"`
}

// diff runs git diff between refs and/or the working tree, size-capped.
// Untracked files never appear in git diff output.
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

		res, err := d.git(ctx, repo, args...)
		if err != nil {
			return nil, out, err
		}
		out.Diff = res.Stdout
		if len(out.Diff) > maxDiffBytes {
			out.Diff = clipUTF8(out.Diff, maxDiffBytes)
			out.Truncated = true
		}
		return nil, out, nil
	}
}

// clipUTF8 truncates s to at most n bytes on a UTF-8 boundary.
func clipUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
