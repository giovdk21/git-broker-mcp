# 0004 — Context minimisation: metadata-only tool calls, bulk data out of band

- Status: accepted
- Date: 2026-12-26

## Context

The agent's context window is the scarcest resource in an agent-driven
workflow. Bulk data — diffs, file contents, patches — flowing through MCP tool
calls would consume it and degrade the model's reasoning exactly when content
is needed most. The MCP base spec has no client→server file upload;
`resource_link` tool results are server→client only, with varying client
support.

## Decision

- **Goal:** the agent's context carries only compact sync metadata (shas, tree
  hashes, counts, statuses, file lists). Bulk data never flows through MCP tool
  calls in either direction.
- **Read side — compact by default:** `diff` → per-file numstat + name-status +
  totals; `show_file` → size, blob sha, line count; `log` → oneline, capped.
  When content is genuinely needed, the tool returns a short-lived (~60 s),
  single-use download URL + sha256; the harness streams it to disk and the
  model never sees the content. `pull` returns shas + a download URL instead of
  an inline patch.
- **Write side — metadata first:** `apply_commits` takes patch metadata only
  (name, size, sha256); the broker answers `upload_required` with pre-signed
  single-use upload URLs (~5 min TTL) + an opaque `requestState`; the harness
  streams the patch files from disk; the retry carries `requestState` and the
  broker verifies sha256/size before running the existing patch hardening
  (ADR 0009) unchanged.
- **Harness contract:** the harness, not the model, performs all uploads and
  downloads; the model sees only metadata, shas, and match/mismatch.
- **Shape:** follows the draft `io.modelcontextprotocol/files` extension
  pattern (metadata-only call → `upload_required` with single-use URL +
  `requestState` → out-of-band stream → retry), implemented as companion HTTP
  endpoints on the broker and kept aligned with the draft for later adoption.
  Data-plane security: ADR 0002.

## Alternatives considered

- **Full content inline behind an opt-in flag** — rejected: the context cost is
  paid exactly when content is needed most; an opt-in that dumps bulk data into
  the model's context defeats the purpose.
- **Native MCP mechanisms (`resource_link`, spec uploads)** — unavailable: the
  base spec has no client→server upload and `resource_link` is server→client
  only with varying client support; the Go SDK has no published implementation
  of the files draft, so the same shape is implemented as companion endpoints.

## Consequences

- Every tool's I/O shape is constrained by this decision; new tools must return
  compact metadata + capability URLs, never inline bulk content.
- Caps that keep responses compact: `log` hard cap 100 entries; `diff` file list
  capped at 500 (totals exact); download content cap 8 MiB (`too_large` beyond,
  never truncated).
- Client contract: `docs/client-harness.md`; reference implementation
  `docs/reference-harness.py`; agent skill `skills/git-broker-client`
  (`put`/`get`).
- Locked by the full-loop HTTP e2e tests and the drift guards
  `TestReferenceHarnessEndToEnd` / `TestSkillHarnessPutGet` (ADR 0012).
