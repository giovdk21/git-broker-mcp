# 0009 — Untrusted-input hardening invariants

- Status: accepted
- Date: 2026-12-26

## Context

Clients are untrusted input sources: patches, archives, refs, paths, and branch
names arrive from the agent side and are applied to host clones. Git resolves
some patch-header ambiguities via index matching that the broker cannot mirror,
and compressed payloads (zlib-deflated binary patches, tar.gz archives) can
inflate far beyond their uploaded size on apply or extraction.

## Decision

- **Patch parsing — own parser, fail closed** (`internal/tools/patch.go`):
  paths are taken from the unambiguous `---`/`+++` and `rename from/to` headers
  and cross-checked against `diff --git`; ambiguous headers with no cross-check
  are rejected. (Git's own `--numstat -z` misses rename old paths.)
- **Modes and symlinks:** mode whitelist `100644`/`100755`/`120000` (gitlinks
  `160000` rejected); symlink targets validated lexically (relative, in-root,
  no `.git` segment, no control chars/backslash/colon); patch paths may not
  cross pre-existing symlinks escaping the root and may not write through an
  on-disk symlink.
- **Path and ref rules:** reject absolute paths, `..` traversal, anything
  touching `.git/` (case-insensitive), backslash/colon. Client-supplied refs:
  branch/tag/HEAD/hex-sha with optional `~N`/`^N` suffix; no leading dash
  (option injection), no `..` (ranges), no `:` (rev:path), no `@{...}`
  (reflog). Branch names via `git check-ref-format --branch`, no leading dash,
  not sha-like (40 or 64 hex). Client shas are validated as 40 **or** 64 hex
  and otherwise treated as opaque strings (sha1 and sha256 repos alike).
- **Size caps, enforced before any mutation:** 100 commits/call; 128 MiB/patch
  and 256 MiB/call compressed; 64 KiB/message. Binary *result* sizes are
  extracted at parse time (literal header / delta `dst_size` varint) and capped
  at 100 MiB per file, 1 GiB per call. Archive caps (`archive.upload_max_mb`
  128, `archive.file_max_mb` 64, `archive.total_max_mb` 512) are enforced from
  tar header sizes pre-extraction, with `io.LimitReader` per entry plus total.
- **Binary payload blocks** are structure-validated fail-closed; `Binary files
  ... differ` sections without payloads are rejected (unapplicable and
  un-size-checkable).

## Alternatives considered

- **Relying on git's own parsers for patch paths** — rejected: git resolves
  ambiguous `diff --git` headers via index matching, which the broker cannot
  mirror; the own parser fails closed instead.
- **Capping only compressed patch bytes** — rejected: zlib-deflated binary
  payloads inflate on apply, so the cap must be on the extracted result size.
- **Rejecting binary sections over a small fixed threshold** — rejected: crude
  and breaks legitimate repos with large binary assets.

## Consequences

- Locked by `internal/tools` parser/cap tests and real-git integration tests
  (a 101 MiB bomb is rejected with `too_large` leaving the host untouched;
  binary round-trips apply with matching tree hashes), plus `archive_test.go`.
- Caps are documented in `docs/known-limitations.md` and
  `docs/configuration.md`; 100 MiB matches GitHub's hard block on pushes, and
  Git LFS is not supported.
- New input types (future tools) must be hardened to the same standard before
  implementation; relaxing any invariant requires a superseding ADR.
