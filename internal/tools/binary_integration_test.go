package tools

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Real-git integration tests for binary patch handling. Gated by
// integrationTest: skipped in -short mode and without git.

// TestParsePatchBinaryResultSizeRealGit validates result-size extraction
// against real `git format-patch --binary` output: a new binary file
// (literal block) and a modified one (delta block).
func TestParsePatchBinaryResultSizeRealGit(t *testing.T) {
	integrationTest(t)
	dir := t.TempDir()
	gitOut(t, dir, "init", "-q", "-b", "main")
	gitOut(t, dir, "config", "user.name", "T")
	gitOut(t, dir, "config", "user.email", "t@t")
	writeFile(t, dir, "f.txt", "base\n")
	commitAll(t, dir, "base")

	// New binary file → literal block; result size = file size.
	content := make([]byte, 1000)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	// Force a NUL byte: git only treats a file as binary when one appears in
	// the first 8000 bytes, and 1000 random bytes have a ~2% chance of none,
	// which made git emit a text patch and flaked this test.
	content[0] = 0
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, dir, "add blob")
	sha := gitOut(t, dir, "rev-parse", "HEAD")
	patch := gitOut(t, dir, "format-patch", "-1", "--binary", "--stdout", sha)
	pp, err := parsePatch(patch)
	if err != nil {
		t.Fatalf("parse new-file patch: %v", err)
	}
	s := pp.sections[0]
	if !s.binary || s.binaryResultSize != int64(len(content)) {
		t.Errorf("new file: binary=%v resultSize=%d, want true, %d", s.binary, s.binaryResultSize, len(content))
	}

	// Modify one byte → delta block; result size = new file size, program
	// size = the declared delta program size.
	content[10] ^= 0xff
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, dir, "mod blob")
	sha2 := gitOut(t, dir, "rev-parse", "HEAD")
	patch2 := gitOut(t, dir, "format-patch", "-1", "--binary", "--stdout", sha2)
	pp2, err := parsePatch(patch2)
	if err != nil {
		t.Fatalf("parse mod patch: %v", err)
	}
	s2 := pp2.sections[0]
	if !s2.binary || !s2.changed {
		t.Errorf("mod section: binary=%v changed=%v, want true, true", s2.binary, s2.changed)
	}
	if s2.binaryResultSize != int64(len(content)) {
		t.Errorf("mod resultSize = %d, want %d", s2.binaryResultSize, len(content))
	}
	if s2.binaryProgramSize <= 0 {
		t.Errorf("mod programSize = %d, want > 0", s2.binaryProgramSize)
	}
}

// TestBinaryBombRejectedIntegration runs a real inflation bomb through the
// full apply flow: a 101 MiB file of zeros compresses to a small patch but
// inflates past the 100 MiB per-file result cap. The submission must be
// rejected with too_large before anything is written to the host.
func TestBinaryBombRejectedIntegration(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)
	base := gitOut(t, host, "rev-parse", "HEAD")

	f, err := os.Create(filepath.Join(client, "bomb.bin"))
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	for i := 0; i < 101; i++ { // 101 MiB > 100 MiB cap
		if _, err := f.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	commitAll(t, client, "bomb")
	sha := gitOut(t, client, "rev-parse", "HEAD")
	patch := []byte(gitOut(t, client, "format-patch", "-1", "--binary", "--stdout", sha))
	if len(patch) > 4<<20 {
		t.Fatalf("patch unexpectedly large: %d bytes (zeros should compress well)", len(patch))
	}

	_, err = applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"bomb"}, [][]byte{patch})
	var gerr *gitx.Error
	if !errors.As(err, &gerr) || gerr.Code() != CodeTooLarge {
		t.Fatalf("err = %v, want too_large", err)
	}
	if got := gitOut(t, host, "rev-parse", "HEAD"); got != base {
		t.Errorf("host HEAD moved: %s -> %s", base, got)
	}
	if _, serr := os.Stat(filepath.Join(host, "bomb.bin")); !os.IsNotExist(serr) {
		t.Errorf("bomb.bin exists on host despite rejection")
	}
}

// TestBinaryRoundTripIntegration applies a real binary patch (new file,
// then a delta modification) through the full upload flow and verifies
// host content and tree hashes. The modification case also locks in the
// fix for binary modifications being rejected as "no changes".
func TestBinaryRoundTripIntegration(t *testing.T) {
	integrationTest(t)
	root := t.TempDir()
	host := hostRepo(t, root)
	d, _, env := newWriteDeps(t, root, writerTokens())
	client := clientClone(t, host)
	base := gitOut(t, host, "rev-parse", "HEAD")

	content := make([]byte, 1000)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	// Force a NUL byte so git always detects the file as binary; see
	// TestParsePatchBinaryResultSizeRealGit for why random data alone flakes.
	content[0] = 0
	if err := os.WriteFile(filepath.Join(client, "blob.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, client, "add blob")
	sha := gitOut(t, client, "rev-parse", "HEAD")
	patch := []byte(gitOut(t, client, "format-patch", "-1", "--binary", "--stdout", sha))

	out, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", base),
		[]string{"add blob"}, [][]byte{patch})
	if err != nil {
		t.Fatalf("apply new binary: %v", err)
	}
	if out.Status != "applied" {
		t.Errorf("status = %q, want applied", out.Status)
	}
	got, err := os.ReadFile(filepath.Join(host, "blob.bin"))
	if err != nil {
		t.Fatalf("read host blob: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("host blob content mismatch (%d bytes)", len(got))
	}
	if clientTree := gitOut(t, client, "rev-parse", "HEAD^{tree}"); out.TreeSHA != clientTree {
		t.Errorf("host tree = %s, want client tree %s", out.TreeSHA, clientTree)
	}

	// Binary modification (delta section) on top of the applied state.
	// base_sha is the HOST head the client last heard about (re-authored
	// host shas differ from client shas by design; blob shas match).
	content[10] ^= 0xff
	if err := os.WriteFile(filepath.Join(client, "blob.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, client, "mod blob")
	sha2 := gitOut(t, client, "rev-parse", "HEAD")
	patch2 := []byte(gitOut(t, client, "format-patch", "-1", "--binary", "--stdout", sha2))

	out2, err := applyViaUpload(t, d, env, "writer", applyInput("github.com/org/app", "main", out.HeadSHA),
		[]string{"mod blob"}, [][]byte{patch2})
	if err != nil {
		t.Fatalf("apply binary modification: %v", err)
	}
	got2, err := os.ReadFile(filepath.Join(host, "blob.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got2, content) {
		t.Errorf("host blob after modification mismatch (%d bytes)", len(got2))
	}
	if clientTree := gitOut(t, client, "rev-parse", "HEAD^{tree}"); out2.TreeSHA != clientTree {
		t.Errorf("host tree after mod = %s, want %s", out2.TreeSHA, clientTree)
	}
}
