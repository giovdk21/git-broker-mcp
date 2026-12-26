# 0010 — Archive transfer format: tree-only tar.gz, not a git bundle

- Status: accepted
- Date: 2026-12-26

## Context

`apply_commits` caps compressed patches, so large greenfield bootstraps need a
different submission shape; and host→client full-tree import (`clone_repo`)
needs a transfer format. Under the dual-history model (ADR 0001) host and
client shas never match, which rules out native git-object transfer for v1.
All transfer must stay inside the broker's authenticated data plane
(ADR 0002, ADR 0004) — the client VM is isolated, and opening out-of-band
channels would defy the zero-credential goal.

## Decision

- **Format: tar.gz** — native mode/symlink semantics, stdlib `archive/tar` +
  `compress/gzip`, no new dependencies. Windows symlink creation may need
  privileges; fail gracefully, as the patch path does.
- **`bootstrap_import`** is a separate tool (tier `read+commit`, own audit
  event), not a `format` option on `apply_commits`: bootstrap has distinct
  guards and `apply_commits`' audit shape stays untouched. The manifest is the
  commit message only; the file list is derived from archive entries (single
  source of truth). Guards: a non-empty repo is refused unless
  `allow_nonempty`; the override snapshots refs to
  `refs/heads/backup/pre-bootstrap-<timestamp>`, then `read-tree --empty` +
  `clean -fdq`, audited, with full rollback. Verification is a single tree-hash
  comparison. Path hardening mirrors ADR 0009.
- **`clone_repo`** is a tree-only tar.gz **download** (`git archive` spooled to
  disk → streaming download) plus `head_sha`/`head_tree_sha` metadata —
  emphatically not a git bundle. The client makes its own root commit and
  records host shas as bookkeeping; ongoing sync flows through the existing
  patch tools (ADR 0001). Client-side gates (the broker cannot see client
  folders): only into an empty folder except `.git` +
  `.git-broker-mcp.local.json`; backup + explicit user confirmation before
  touching anything existing — documented in `docs/client-harness.md` and the
  agent skill.
- **Caps:** one set shared by archive upload and download, in MB (operators
  think in MB): `archive.upload_max_mb` (default 128), `archive.file_max_mb`
  (64), `archive.total_max_mb` (512). Rationale: streaming bounds memory, not
  disk — a ~10 MB tar.gz of zeros expands to ~10 GB (decompression bomb) from
  an untrusted client, filling a shared host disk.

## Alternatives considered

- **Git bundle / native git-object transfer for `clone_repo`** — rejected: host
  and client shas never match and equality is verified at tree level
  (ADR 0001); native object transfer remains a possible v2 exploration
  (unrelated histories, object-injection surface).
- **Out-of-band file copy to the client VM** — rejected: opening transfer
  channels defies the zero-credential goal; all transfer goes through the
  broker's data plane.
- **A `format` option on `apply_commits` instead of a separate tool** —
  rejected: distinct guards and audit shape.
- **Git binary patches for large imports** — rejected: archive extraction caps
  are enforceable, unlike git binary patches (ADR 0009).

## Consequences

- Locked by `internal/tools/archive_test.go` and `clone_test.go` (end-to-end:
  downloaded + extracted content reproduces `head_tree_sha` via a local
  `git write-tree`), plus a config-editor round-trip test for the `archive`
  section.
- Implementation notes: `git archive` emits a `pax_global_header` entry (the
  extractor skips typeflags x/g/L/K); on Windows exec bits and symlinks degrade
  per git's own `core.filemode`/`core.symlinks` semantics; tar header sizes are
  the true expanded sizes, so cap enforcement from headers is exact (no
  lying-header vector, unlike HTTP `Content-Length`).
- Scope: bootstrap/initial-import and clone only; incremental sync remains
  patches (ADR 0001, ADR 0004).
