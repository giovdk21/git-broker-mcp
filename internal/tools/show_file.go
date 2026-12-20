package tools

import (
	"context"
	"encoding/base64"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// maxFileBytes caps the file content returned to a client.
const maxFileBytes = 1 << 20 // 1 MiB

// ShowFileInput is the input for the show_file tool.
type ShowFileInput struct {
	repoInput
	Ref  string `json:"ref,omitempty" jsonschema:"Branch, tag, HEAD, or sha to read from (default HEAD)"`
	Path string `json:"path" jsonschema:"Repo-relative file path (no '..', no .git internals)"`
}

// ShowFileOutput is the result of the show_file tool.
type ShowFileOutput struct {
	Path      string `json:"path" jsonschema:"Echo of the requested path"`
	Ref       string `json:"ref" jsonschema:"Echo of the ref read from"`
	Size      int64  `json:"size" jsonschema:"Full blob size in bytes (content may be truncated)"`
	Encoding  string `json:"encoding" jsonschema:"'utf-8' for text, 'base64' for binary content"`
	Content   string `json:"content" jsonschema:"File content (text or base64), truncated to the size cap"`
	Truncated bool   `json:"truncated" jsonschema:"True when content exceeded the size cap and was cut"`
}

// showFile reads one file at a ref via git cat-file. The path is validated
// (no traversal, no .git internals) and the ref against the allowlist; the
// combined <ref>:<path> arg therefore cannot inject options or syntax.
func showFile(d *Deps, tokenID string) mcp.ToolHandlerFor[ShowFileInput, ShowFileOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ShowFileInput) (*mcp.CallToolResult, ShowFileOutput, error) {
		out := ShowFileOutput{Path: in.Path, Ref: in.Ref}
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		ref := in.Ref
		if ref == "" {
			ref = "HEAD"
			out.Ref = ref
		}
		if err := validateRef(ref); err != nil {
			return nil, out, err
		}
		if err := validateRepoPath(in.Path); err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		spec := ref + ":" + in.Path
		// Type check doubles as the existence check: a missing path makes
		// cat-file exit non-zero.
		tres, err := d.git(ctx, repo, "cat-file", "-t", spec)
		if err != nil {
			return nil, out, &gitx.Error{
				Code:    CodeNotFound,
				Message: "no file at " + spec,
				Stderr:  tres.Stderr,
			}
		}
		if typ := trimLine(tres.Stdout); typ != "blob" {
			return nil, out, &gitx.Error{
				Code:    CodeInvalidArg,
				Message: spec + " is a " + typ + ", not a file",
			}
		}
		sres, err := d.git(ctx, repo, "cat-file", "-s", spec)
		if err != nil {
			return nil, out, err
		}
		out.Size = parseInt64(trimLine(sres.Stdout))

		cres, err := d.git(ctx, repo, "cat-file", "blob", spec)
		if err != nil {
			return nil, out, err
		}
		content := cres.Stdout
		// Decide text vs binary on the FULL content, before clipping: a
		// binary file whose first MiB happens to be valid UTF-8 must still
		// be returned as base64, not mislabeled as text.
		isText := utf8.ValidString(content)
		if len(content) > maxFileBytes {
			content = clipUTF8(content, maxFileBytes)
			out.Truncated = true
		}
		if isText {
			out.Encoding = "utf-8"
			out.Content = content
		} else {
			out.Encoding = "base64"
			out.Content = base64.StdEncoding.EncodeToString([]byte(content))
		}
		return nil, out, nil
	}
}

// trimLine trims trailing newline/whitespace from a single-line git output.
func trimLine(s string) string {
	return strings.TrimRight(s, "\r\n \t")
}

// parseInt64 parses a git numeric output; unparseable input yields 0.
func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}
