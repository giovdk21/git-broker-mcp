# 0011 — One-shot config UI: no resident admin server

- Status: accepted
- Date: 2026-12-26

## Context

The broker needs an operator-facing config editor, but a resident admin server
would be a permanently running attack surface holding credential material
(token secrets). A web-based folder picker is constrained by a hard browser
limit: pages cannot learn absolute folder paths.

## Decision

- **One-shot `config` subcommand:** binds `127.0.0.1` on an ephemeral port with
  a random unguessable URL path token (128-bit random hex; wrong path → 404 on
  every route), auto-opens the browser (`--no-browser` prints the URL), and
  exits after save, after ~5 minutes idle (checked only when no request is in
  flight — the native folder dialog can stay open arbitrarily long), or on
  Ctrl-C without saving. No admin auth system, no resident admin server; the
  long-running `serve` mode never includes this code path.
- **Save:** validate → temp file → chmod 0600 → atomic rename → audit event →
  exit. Hot-reload is deliberately not a thing; restart `serve` to apply.
- **Architecture — hybrid server-rendered + client state:** the initial page is
  rendered by `html/template` with the editor state embedded as JSON (existing
  secrets NOT embedded); editing runs client-side; Save POSTs the full state
  JSON and the server is authoritative (merges edits onto the loaded config,
  validates, writes). Fields the UI does not manage are preserved untouched
  (ADR 0006). Stdlib only — no new dependencies (ADR 0012).
- **Folder picker:** the Go process opens the native dialog itself via
  `os/exec` (Windows: PowerShell `-STA`
  `System.Windows.Forms.FolderBrowserDialog`; macOS: `osascript choose folder`;
  Linux: `zenity --file-selection --directory` with `kdialog` fallback), with a
  typed/pasted path input as the always-available fallback. Scanning is
  server-side, so repo IDs and forge badges match `serve` exactly (ADR 0007).
- **Secrets:** existing secrets never appear in the page HTML; reveal goes
  through an audit-logged endpoint (`config_secret_reveal`). New-token secrets
  are generated client-side (`crypto.getRandomValues`) and validated
  server-side on save. The `config_save` audit event records a change
  summary — never secrets.
- **UI shape:** repo-centric editing (per-repo read/commit/push/merge
  checkboxes per token, hierarchy enforced, new repos fail closed, bulk
  setter) translating to the token-centric file on save (ADR 0005, ADR 0006);
  infrequently-changed fields live in a collapsed Advanced section.

## Alternatives considered

- **Resident admin server with an auth system** — rejected: permanently running
  attack surface holding secrets; a one-shot process minimizes exposure.
- **SPA with a build toolchain** — rejected: no extra runtime, stdlib only.
- **Pure HTML/JS folder picker** — impossible: browsers cannot reveal absolute
  paths to a page; the native dialog is driven by the Go process instead.

## Consequences

- Locked by `internal/configui` tests (page structure incl. the four-tier
  checkboxes `TestPageFourTierUI`, save round-trips incl. the archive section
  and explicit empty deny lists).
- Config changes are audit events; the editor's flow is documented in the
  README.
