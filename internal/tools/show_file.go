package tools

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// maxFileScanBytes caps how much of a blob is read to compute the line count
// and binary flag for the compact show_file response. Larger blobs report
// lines as -1 (unknown); content downloads are capped separately by
// maxDownloadBytes.
const maxFileScanBytes = 1 << 20 // 1 MiB

// binarySniffBytes is how much of a blob is checked for NUL bytes to decide
// the binary flag (git's own heuristic uses the first 8000 bytes).
const binarySniffBytes = 8000

// ShowFileInput is the input for the show_file tool.
type ShowFileInput struct {
	repoInput
	Ref         string `json:"ref,omitempty" jsonschema:"Branch, tag, HEAD, or sha to read from (default HEAD)"`
	Path        string `json:"path" jsonschema:"Repo-relative file path (no '..', no .git internals)"`
	WantContent bool   `json:"want_content,omitempty" jsonschema:"Also return a single-use download URL for the file content. Metadata is always returned."`
}

// ShowFileOutput is the result of the show_file tool: metadata by
// default; content only via a download URL.
type ShowFileOutput struct {
	Path     string        `json:"path" jsonschema:"Echo of the requested path"`
	Ref      string        `json:"ref" jsonschema:"Echo of the ref read from"`
	Size     int64         `json:"size" jsonschema:"Full blob size in bytes"`
	BlobSHA  string        `json:"blob_sha" jsonschema:"Blob sha of the file at the ref"`
	Lines    int           `json:"lines" jsonschema:"Line count; -1 when unknown (binary or over the scan cap)"`
	Binary   bool          `json:"binary" jsonschema:"True when the blob looks binary (NUL byte in the first 8000 bytes)"`
	Download *DownloadInfo `json:"download,omitempty" jsonschema:"Single-use download URL for the content (when want_content was set)"`
}

// showFile describes one file at a ref: metadata only by default —
// size, blob sha, line count, binary flag. Content is offered over the
// download data plane when want_content is set. The path is validated (no
// traversal, no .git internals) and the ref against the allowlist; the
// combined <ref>:<path> arg therefore cannot inject options or syntax.
// Blob reads are capture-capped so a huge file never buffers fully in
// memory for metadata alone.
func showFile(d *Deps, tokenID string) mcp.ToolHandlerFor[ShowFileInput, ShowFileOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in ShowFileInput) (*mcp.CallToolResult, ShowFileOutput, error) {
		out := ShowFileOutput{Path: in.Path, Ref: in.Ref, Lines: -1}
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
		bres, err := d.git(ctx, repo, "rev-parse", "--verify", spec)
		if err != nil {
			return nil, out, err
		}
		out.BlobSHA = trimLine(bres.Stdout)

		// Metadata read: capture at most maxFileScanBytes+1 so a huge blob
		// never buffers fully in memory just to compute the binary flag
		// and line count.
		cres, err := d.gitCaptureLimit(ctx, repo, maxFileScanBytes+1, "cat-file", "blob", spec)
		if err != nil {
			return nil, out, err
		}
		content := cres.Stdout
		sniff := content
		if len(sniff) > binarySniffBytes {
			sniff = sniff[:binarySniffBytes]
		}
		out.Binary = strings.IndexByte(sniff, 0) >= 0
		if !out.Binary && !cres.Truncated && int64(len(content)) == out.Size && out.Size <= maxFileScanBytes {
			out.Lines = countLines(content)
		}

		if in.WantContent {
			if out.Size > maxDownloadBytes {
				return nil, out, &gitx.Error{
					Code:    CodeTooLarge,
					Message: spec + " is " + strconv.FormatInt(out.Size, 10) + " bytes, over the " + strconv.Itoa(maxDownloadBytes) + " byte download limit",
				}
			}
			// Full read for the download, capture-capped at the download
			// limit; the metadata read is reused when it was complete.
			if cres.Truncated || int64(len(content)) != out.Size {
				cres, err = d.gitCaptureLimit(ctx, repo, maxDownloadBytes+1, "cat-file", "blob", spec)
				if err != nil {
					return nil, out, err
				}
				content = cres.Stdout
			}
			if cres.Truncated || int64(len(content)) != out.Size {
				return nil, out, &gitx.Error{Code: CodeTooLarge, Message: spec + " could not be read completely for download"}
			}
			dl, err := downloadInfo(d, tokenID, repo.ID, "show_file", []byte(content))
			if err != nil {
				return nil, out, err
			}
			out.Download = dl
		}
		return nil, out, nil
	}
}

// countLines counts lines in content: newline-terminated lines plus a
// final unterminated line if present.
func countLines(content string) int {
	if content == "" {
		return 0
	}
	n := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		n++
	}
	return n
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
