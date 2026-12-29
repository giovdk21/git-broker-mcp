package tools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestExtractArchiveEntryCap checks the entry-count cap: the size caps do
// not see empty entries (they add zero content bytes), so the count is
// bounded separately. At the cap extraction succeeds; one entry over it is
// refused before that entry is created.
func TestExtractArchiveEntryCap(t *testing.T) {
	build := func(n int) []byte {
		entries := make([]tarEntry, n)
		for i := range entries {
			entries[i] = tarEntry{name: fmt.Sprintf("f%06d.txt", i), mode: 0o644}
		}
		return buildTarGz(t, entries)
	}
	t.Run("at cap passes", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "out")
		files, err := extractArchive(writeArchive(t, build(5)), dest, 1<<20, 1<<20, 5)
		if err != nil {
			t.Fatalf("extractArchive: %v", err)
		}
		if len(files) != 5 {
			t.Errorf("files = %d, want 5", len(files))
		}
	})
	t.Run("over cap refused", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "out")
		_, err := extractArchive(writeArchive(t, build(6)), dest, 1<<20, 1<<20, 5)
		if err == nil {
			t.Fatal("expected refusal for 6 entries with cap 5")
		}
		if !strings.Contains(err.Error(), "max_entries") {
			t.Errorf("err = %v, want it to mention max_entries", err)
		}
		if _, serr := os.Stat(dest); !os.IsNotExist(serr) {
			t.Errorf("dest dir should be removed on failure")
		}
	})
}

// buildPaxFloodTarGz builds an archive whose entries carry large PAX
// metadata records. The tar reader consumes those metadata headers
// internally, so their bytes never reach the entry count or the declared
// size totals — only the decompressed-stream cap sees them.
func buildPaxFloodTarGz(t *testing.T, entries int, recordBytes int) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for i := 0; i < entries; i++ {
		hdr := &tar.Header{
			Name:       fmt.Sprintf("f%d.txt", i),
			Mode:       0o644,
			Size:       1,
			Typeflag:   tar.TypeReg,
			Format:     tar.FormatPAX,
			PAXRecords: map[string]string{"comment": strings.Repeat("a", recordBytes)},
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		if _, err := tw.Write([]byte("x")); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// TestExtractArchiveStreamCap checks the decompressed-stream cap: PAX
// metadata headers are consumed inside the tar reader, so an archive can
// force large decompression work while staying under the entry count and
// the declared size totals. The stream cap — derived from the content caps
// plus a per-entry allowance — is the bound that sees those bytes.
func TestExtractArchiveStreamCap(t *testing.T) {
	// streamCap = totalCap + maxEntries*8192 = 1 MiB + 64 KiB. Four
	// entries with ~400 KiB PAX records each decompress to ~1.6 MiB: over
	// the stream cap, but only 4 entries and 4 declared content bytes, so
	// neither the entry cap nor the size caps can be what refuses it.
	archive := buildPaxFloodTarGz(t, 4, 400000)
	dest := filepath.Join(t.TempDir(), "out")
	_, err := extractArchive(writeArchive(t, archive), dest, 1<<20, 1<<20, 8)
	if err == nil {
		t.Fatal("expected refusal: decompressed stream over the derived cap")
	}
	if !strings.Contains(err.Error(), "stream cap") {
		t.Errorf("err = %v, want it to mention the stream cap", err)
	}
	if _, serr := os.Stat(dest); !os.IsNotExist(serr) {
		t.Errorf("dest dir should be removed on failure")
	}
}

// TestBootstrapImportRefusesEntryFlood checks the full import flow with a
// low entry cap: an archive over archive.max_entries is refused during
// extraction, before any host mutation, so the host repo stays untouched.
func TestBootstrapImportRefusesEntryFlood(t *testing.T) {
	d, dp, dir, _ := newArchiveDeps(t)
	d.Archive.MaxEntries = 3
	writeFile(t, dir, "old.txt", "old\n")
	gitOut(t, dir, "add", "old.txt")
	gitOut(t, dir, "commit", "-m", "old commit")
	before := gitOut(t, dir, "rev-parse", "HEAD")

	archive := buildTarGz(t, []tarEntry{
		{name: "a.txt", body: "a\n", mode: 0o644},
		{name: "b.txt", body: "b\n", mode: 0o644},
		{name: "c.txt", body: "c\n", mode: 0o644},
		{name: "d.txt", body: "d\n", mode: 0o644},
	})
	err := importArchiveExpectFailure(t, d, dp, archive, "main", "import", true)
	if !strings.Contains(err.Error(), "max_entries") {
		t.Errorf("err = %v, want it to mention max_entries", err)
	}
	if got := gitOut(t, dir, "rev-parse", "HEAD"); got != before {
		t.Errorf("host HEAD moved on refusal: %s -> %s", before, got)
	}
	if data, rerr := os.ReadFile(filepath.Join(dir, "old.txt")); rerr != nil || string(data) != "old\n" {
		t.Errorf("old.txt = %q, %v; host worktree must be untouched", data, rerr)
	}
	if _, rerr := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(rerr) {
		t.Errorf("partially extracted files must not reach the host worktree")
	}
}
