package tools

import (
	"testing"
)

// Fixture tests for the git-output parsers. These run everywhere — including
// -short mode on every push — with no git binary required. The fixtures are
// recorded `git status --porcelain=v2 -z --branch`, `git log
// --format=%H%x00%s%x00` (oneline), `git diff --numstat -z`, and
// `git diff --name-status -z` outputs; if git ever changes these
// machine-readable formats, the real-git integration tests (pre-release
// CI) catch it and the fixtures are updated here.

func TestParseStatusV2Fixtures(t *testing.T) {
	const (
		sha1 = "1111111111111111111111111111111111111111"
		sha2 = "2222222222222222222222222222222222222222"
	)

	t.Run("clean branch with upstream", func(t *testing.T) {
		data := "# branch.oid " + sha1 + "\x00" +
			"# branch.head main\x00" +
			"# branch.upstream origin/main\x00" +
			"# branch.ab +3 -1\x00"
		out, err := parseStatusV2(data)
		if err != nil {
			t.Fatal(err)
		}
		if !out.Clean || out.Branch != "main" || out.HeadSHA != sha1 ||
			out.Upstream != "origin/main" || out.Ahead != 3 || out.Behind != 1 || out.Detached {
			t.Errorf("unexpected parse: %+v", out)
		}
		if len(out.Entries) != 0 {
			t.Errorf("entries = %+v, want none", out.Entries)
		}
	})

	t.Run("unborn branch", func(t *testing.T) {
		data := "# branch.oid (initial)\x00# branch.head main\x00"
		out, err := parseStatusV2(data)
		if err != nil {
			t.Fatal(err)
		}
		if out.HeadSHA != "" || out.Branch != "main" || !out.Clean {
			t.Errorf("unexpected parse: %+v", out)
		}
	})

	t.Run("detached head", func(t *testing.T) {
		data := "# branch.oid " + sha1 + "\x00# branch.head (detached)\x00"
		out, err := parseStatusV2(data)
		if err != nil {
			t.Fatal(err)
		}
		if !out.Detached || out.Branch != "" {
			t.Errorf("unexpected parse: %+v", out)
		}
	})

	t.Run("dirty entries", func(t *testing.T) {
		// .M = modified in worktree only (porcelain v2 uses '.' for
		// unmodified, not a space); ?? = untracked; ! = ignored (omitted).
		data := "# branch.oid " + sha1 + "\x00# branch.head main\x00" +
			"1 .M N... 100644 100644 100644 " + sha1 + " " + sha2 + " file.txt\x00" +
			"1 M. N... 100644 100644 100644 " + sha1 + " " + sha2 + " staged.txt\x00" +
			"? untracked.txt\x00" +
			"! ignored.txt\x00"
		out, err := parseStatusV2(data)
		if err != nil {
			t.Fatal(err)
		}
		if out.Clean {
			t.Error("dirty fixture parsed as clean")
		}
		if len(out.Entries) != 3 {
			t.Fatalf("entries = %+v, want 3 (ignored omitted)", out.Entries)
		}
		if out.Entries[0].Status != ".M" || out.Entries[0].Path != "file.txt" {
			t.Errorf("entry 0 = %+v", out.Entries[0])
		}
		if out.Entries[1].Status != "M." || out.Entries[1].Path != "staged.txt" {
			t.Errorf("entry 1 = %+v", out.Entries[1])
		}
		if out.Entries[2].Status != "??" || out.Entries[2].Path != "untracked.txt" {
			t.Errorf("entry 2 = %+v", out.Entries[2])
		}
	})

	t.Run("rename carries orig path", func(t *testing.T) {
		// Type 2: ... <X><score> <path> NUL <origPath>
		data := "# branch.oid " + sha1 + "\x00# branch.head main\x00" +
			"2 .R N... 100644 100644 100644 " + sha1 + " " + sha2 + " R100 new name.txt\x00" +
			"old name.txt\x00"
		out, err := parseStatusV2(data)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Entries) != 1 {
			t.Fatalf("entries = %+v, want 1", out.Entries)
		}
		e := out.Entries[0]
		if e.Status != ".R" || e.Path != "new name.txt" || e.OrigPath != "old name.txt" {
			t.Errorf("rename entry = %+v", e)
		}
	})

	t.Run("unmerged entry", func(t *testing.T) {
		// Type u: u <XY> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
		data := "# branch.oid " + sha1 + "\x00# branch.head main\x00" +
			"u UU N... 100644 100644 100644 100644 " + sha1 + " " + sha2 + " " + sha1 + " conflict.txt\x00"
		out, err := parseStatusV2(data)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Entries) != 1 || out.Entries[0].Status != "UU" || out.Entries[0].Path != "conflict.txt" {
			t.Errorf("unmerged parse = %+v", out.Entries)
		}
		if out.Clean {
			t.Error("unmerged fixture parsed as clean")
		}
	})

	t.Run("path with spaces", func(t *testing.T) {
		data := "# branch.oid " + sha1 + "\x00# branch.head main\x00" +
			"1 .M N... 100644 100644 100644 " + sha1 + " " + sha2 + " my file.txt\x00"
		out, err := parseStatusV2(data)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Entries) != 1 || out.Entries[0].Path != "my file.txt" {
			t.Errorf("spaced path parse = %+v", out.Entries)
		}
	})
}

func TestParseStatusV2Sha256Fixtures(t *testing.T) {
	// sha256 repos (git init --object-format=sha256) emit 64-hex object
	// IDs in the same porcelain v2 fields. The parser is field-position
	// based, so the wider shas must parse identically.
	const (
		sha1 = "1111111111111111111111111111111111111111111111111111111111111111"
		sha2 = "2222222222222222222222222222222222222222222222222222222222222222"
	)
	data := "# branch.oid " + sha1 + "\x00# branch.head main\x00" +
		"1 .M N... 100644 100644 100644 " + sha1 + " " + sha2 + " file.txt\x00" +
		"2 .R N... 100644 100644 100644 " + sha1 + " " + sha2 + " R100 new.txt\x00" +
		"old.txt\x00" +
		"u UU N... 100644 100644 100644 100644 " + sha1 + " " + sha2 + " " + sha1 + " conflict.txt\x00"
	out, err := parseStatusV2(data)
	if err != nil {
		t.Fatal(err)
	}
	if out.HeadSHA != sha1 || out.Branch != "main" || out.Clean {
		t.Errorf("unexpected parse: %+v", out)
	}
	if len(out.Entries) != 3 {
		t.Fatalf("entries = %+v, want 3", out.Entries)
	}
	if out.Entries[0].Path != "file.txt" || out.Entries[1].Path != "new.txt" ||
		out.Entries[1].OrigPath != "old.txt" || out.Entries[2].Path != "conflict.txt" {
		t.Errorf("entries = %+v", out.Entries)
	}
}

func TestParseLogPageFixtures(t *testing.T) {
	// Mirrors `git log --format=%H%x00%s%x00` (oneline): every
	// field NUL-terminated, records separated by git's inter-commit "\n".
	record := func(sha, subject string) string {
		return sha + "\x00" + subject + "\x00\n"
	}
	data := record("aaa", "first") +
		record("bbb", "second") +
		record("ccc", "third")

	// Limit above the record count: everything, no more.
	commits, hasMore := parseLogPage(data, 10)
	if hasMore || len(commits) != 3 {
		t.Fatalf("commits = %d hasMore = %v, want 3/false", len(commits), hasMore)
	}
	if commits[0].SHA != "aaa" || commits[0].Subject != "first" {
		t.Errorf("commit 0 = %+v", commits[0])
	}
	if commits[2].SHA != "ccc" || commits[2].Subject != "third" {
		t.Errorf("commit 2 = %+v", commits[2])
	}

	// Limit below the count: truncated with hasMore.
	commits, hasMore = parseLogPage(data, 2)
	if !hasMore || len(commits) != 2 || commits[1].SHA != "bbb" {
		t.Errorf("page = %+v hasMore = %v, want 2 commits/true", commits, hasMore)
	}

	// Empty output.
	commits, hasMore = parseLogPage("", 10)
	if hasMore || len(commits) != 0 {
		t.Errorf("empty parse = %+v/%v", commits, hasMore)
	}

	// Subject containing a space survives (fields are NUL-separated).
	commits, _ = parseLogPage(record("eee", "a subject with spaces"), 10)
	if len(commits) != 1 || commits[0].Subject != "a subject with spaces" {
		t.Errorf("spaced subject = %+v", commits)
	}

	// Injection immunity: commit content is attacker-controlled and may
	// embed \x1e/\x1f control bytes. They must stay inside the subject
	// field — no forged records, no truncation of the real commit.
	evil := "evil \x1eFAKESHA\x1fForged Name\x1fforged@x\x1f2026-01-02T00:00:00Z\x1fForged subject\x1e trailing"
	commits, hasMore = parseLogPage(record("rrr", evil), 10)
	if hasMore || len(commits) != 1 {
		t.Fatalf("injection parse = %+v/%v, want exactly 1 commit", commits, hasMore)
	}
	if commits[0].SHA != "rrr" || commits[0].Subject != evil {
		t.Errorf("injection mangled the real commit: %+v", commits[0])
	}
	for _, c := range commits {
		if c.SHA == "FAKESHA" {
			t.Errorf("forged record injected: %+v", c)
		}
	}

	// sha256 repos emit 64-hex full shas in %H; the NUL-separated parse
	// is length-agnostic.
	sha256rec := record("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sha256 commit")
	commits, hasMore = parseLogPage(sha256rec, 10)
	if hasMore || len(commits) != 1 || len(commits[0].SHA) != 64 || commits[0].Subject != "sha256 commit" {
		t.Errorf("sha256 parse = %+v/%v", commits, hasMore)
	}
}

func TestParseNumstatZFixtures(t *testing.T) {
	// Mirrors `git diff --numstat -z`: "added\tdeleted\tpath\0" per file,
	// renames/carries as "added\tdeleted\t\0old\0new\0", binary as "-".
	data := "1\t2\ta.txt\x00" +
		"-\t-\tlogo.png\x00" +
		"3\t0\t\x00old.txt\x00new.txt\x00" +
		"0\t0\t\x00" // trailing empty record
	entries := parseNumstatZ(data)
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3: %+v", len(entries), entries)
	}
	if entries[0].path != "a.txt" || entries[0].added != 1 || entries[0].deleted != 2 || entries[0].binary {
		t.Errorf("entry 0 = %+v", entries[0])
	}
	if entries[1].path != "logo.png" || !entries[1].binary {
		t.Errorf("entry 1 = %+v", entries[1])
	}
	if entries[2].path != "new.txt" || entries[2].oldPath != "old.txt" || entries[2].added != 3 {
		t.Errorf("entry 2 = %+v", entries[2])
	}
	if got := parseNumstatZ(""); len(got) != 0 {
		t.Errorf("empty parse = %+v", got)
	}
}

func TestParseNameStatusZFixtures(t *testing.T) {
	// Mirrors `git diff --name-status -z`: "STATUS\0path\0" per file,
	// renames/copies as "R100\0old\0new\0".
	data := "M\x00a.txt\x00" +
		"A\x00new.txt\x00" +
		"D\x00gone.txt\x00" +
		"R100\x00old.txt\x00renamed.txt\x00" +
		"C075\x00src.txt\x00copy.txt\x00"
	entries := parseNameStatusZ(data)
	if len(entries) != 5 {
		t.Fatalf("entries = %d, want 5: %+v", len(entries), entries)
	}
	if entries[0].status != "M" || entries[0].path != "a.txt" {
		t.Errorf("entry 0 = %+v", entries[0])
	}
	if entries[3].status != "R" || entries[3].oldPath != "old.txt" || entries[3].path != "renamed.txt" {
		t.Errorf("entry 3 = %+v", entries[3])
	}
	if entries[4].status != "C" || entries[4].oldPath != "src.txt" || entries[4].path != "copy.txt" {
		t.Errorf("entry 4 = %+v", entries[4])
	}
	if got := parseNameStatusZ(""); len(got) != 0 {
		t.Errorf("empty parse = %+v", got)
	}
}
