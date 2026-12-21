package tools_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
)

// Python harness end-to-end tests: run the shipped Python scripts against a
// real broker fixture (real MCP over HTTP, real data plane, real git). They
// guard the scripts against contract drift — if the broker's tool schemas or
// capability-URL semantics change, these fail in CI instead of the scripts
// rotting silently. Skipped in -short mode and when python is unavailable.
//
// Cost: a few seconds per run (python startup plus tiny local git ops), as
// part of the existing `go test ./...` CI step on every push; no separate
// workflow needed (python is preinstalled on GitHub-hosted runners).

func requirePython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python3", "python", "py"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		// The Windows Store alias stub resolves on PATH but exits 9009 when
		// run; verify the candidate actually executes before using it.
		if _, err := exec.Command(p, "--version").CombinedOutput(); err == nil {
			return p
		}
	}
	t.Skip("python not available on PATH")
	return ""
}

// repoRoot returns the repository root (this package lives in internal/tools).
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func runPython(t *testing.T, python, script string, args ...string) string {
	t.Helper()
	cmd := exec.Command(python, append([]string{script}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python %s %v: %v\n%s", filepath.Base(script), args, err, out)
	}
	return string(out)
}

// TestReferenceHarnessEndToEnd runs docs/reference-harness.py (the operator
// validation loop) against a real broker fixture: verify -> format-patch ->
// apply_commits metadata call -> streamed upload -> retry with request_state
// -> verify -> pull via download URL.
func TestReferenceHarnessEndToEnd(t *testing.T) {
	python := requirePython(t)
	f := newWriteFixture(t) // skips in -short mode and without git

	script := filepath.Join(repoRoot(t), "docs", "reference-harness.py")
	out := runPython(t, python, script,
		"--url", f.url,
		"--secret", e2eWriterSecret,
		"--repo", "org/app",
		"--workdir", f.client,
		"--branch", "main",
	)
	if !strings.Contains(out, "harness loop complete") {
		t.Fatalf("harness did not complete:\n%s", out)
	}
	// The loop applied its demo commit to the host branch.
	if head := gitOutW(t, f.host, "rev-parse", "main"); head == f.baseSHA {
		t.Errorf("host main did not advance: still %s", head)
	}
	if _, err := os.Stat(filepath.Join(f.host, "harness-demo.txt")); err != nil {
		t.Errorf("host worktree missing harness-demo.txt: %v", err)
	}
}

// TestSkillHarnessPutGet runs the agent skill's scripts/harness.py put/get
// subcommands against real single-use capability URLs minted by the
// fixture's data plane.
func TestSkillHarnessPutGet(t *testing.T) {
	python := requirePython(t)
	f := newWriteFixture(t)

	script := filepath.Join(repoRoot(t), "skills", "git-broker-client", "scripts", "harness.py")

	// Upload: mint a capability URL for one declared patch, then stream a
	// local file to it with the skill's put subcommand.
	payload := []byte("fake patch bytes\n")
	sum := sha256.Sum256(payload)
	meta := dataplane.CommitMeta{
		Message: "test commit",
		Patch: dataplane.PatchMeta{
			Name:   "test.diff",
			Size:   int64(len(payload)),
			SHA256: hex.EncodeToString(sum[:]),
		},
	}
	_, uploads, err := f.store.BeginUpload("writer", "org/app", "main", f.baseSHA, false, []dataplane.CommitMeta{meta})
	if err != nil {
		t.Fatalf("BeginUpload: %v", err)
	}
	if len(uploads) != 1 {
		t.Fatalf("uploads = %d, want 1", len(uploads))
	}
	patchFile := filepath.Join(t.TempDir(), "test.diff")
	if err := os.WriteFile(patchFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	out := runPython(t, python, script, "put",
		"--url", uploads[0].URL, "--secret", e2eWriterSecret, "--file", patchFile)
	if !strings.Contains(out, "HTTP 200") {
		t.Fatalf("put did not report HTTP 200:\n%s", out)
	}

	// Download: mint a download capability, then fetch it with the skill's
	// get subcommand, verifying sha256 and size before writing.
	content := []byte("download payload\n")
	dl, err := f.store.BeginDownload("writer", "org/app", "pull", content)
	if err != nil {
		t.Fatalf("BeginDownload: %v", err)
	}
	outFile := filepath.Join(t.TempDir(), "out.bin")
	runPython(t, python, script, "get",
		"--url", dl.URL, "--secret", e2eWriterSecret,
		"--out", outFile, "--sha256", dl.SHA256, "--size", strconv.Itoa(int(dl.Size)))
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read get output: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("downloaded content mismatch: got %q, want %q", got, content)
	}
}
