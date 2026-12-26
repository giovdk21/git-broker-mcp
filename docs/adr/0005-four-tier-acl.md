# 0005 — Four-tier ACL model and tool-to-tier assignments

- Status: accepted
- Date: 2026-12-26

## Context

The broker spends host credentials on behalf of agents, so "what can this token
do" must be expressible per (token, repo) and enforceable at every tool. An
earlier three-tier model conflated three different trust levels: mutating the
host clone, spending credentials against origin, and performing PR/MR lifecycle
operations on origin.

## Decision

- **Four hierarchical tiers** per token per repo: `read` < `read+commit` <
  `read+commit+push` < `read+commit+push+merge`.
  - `read` — read-only on the host clone and the forge.
  - `read+commit` — mutate the host clone (commits, branches, checkout), never
    origin.
  - `read+commit+push` — spend host credentials against origin/forge (`push`,
    `add_pr_comment`).
  - `read+commit+push+merge` — PR/MR lifecycle on origin (create, update,
    approve, merge).
- **Hierarchical strings, not boolean flags** — invalid combinations are
  unrepresentable; authorization is an integer comparison (`Allows()`).
- **Tool assignments** (one narrow tool per operation):
  - `read`: `list_repos`, `link_repo`, `status`, `log`, `diff`, `show_file`,
    `list_branches`, `verify`, `fetch`, `ci_status`, `list_prs`, `pr_comments`,
    `pr_status`, `pull`, `clone_repo` — including `pull` and `pr_status`, which
    are read-only on the host/forge and sit at read tier for consistency with
    `diff`/`list_prs`.
  - `read+commit`: `apply_commits`, `bootstrap_import`, `switch_branch`,
    `create_branch`.
  - `read+commit+push`: `push`, `add_pr_comment`.
  - `read+commit+push+merge`: `create_pr`/`create_mr`, `update_pr`,
    `approve_pr`, `merge_pr`.
- **Per-token push rules:** `allow` branch globs and `deny` protected branches
  (default `main`, `master`; an explicit `"deny": []` protects nothing),
  checked deny → allow before any push. Fast-forward only (ADR 0003).
- **Old tier strings fail loud:** `"read+write"` / `"read+write+merge"` are
  rejected — pre-release project, no migration tooling (same precedent as
  ADR 0003).

## Alternatives considered

- **Keeping three tiers** — declined: it conflated host-clone mutation with
  origin impact; pushing spends credentials and merging performs PR lifecycle
  operations, which are different trust levels and were split into distinct
  tiers.
- **Boolean permission objects** (`{read: true, commit: false, ...}`) —
  declined: hierarchical strings make invalid combinations unrepresentable;
  booleans become the better encoding only if permissions ever become
  independent flags.

## Consequences

- The config schema and the config editor's four-checkbox cascade both derive
  from this model (ADR 0006, ADR 0011); tier strings are documented in
  `docs/configuration.md`.
- Locked by `internal/tools/tier_split_test.go` (full four-tier boundary matrix
  at the MCP handler level, real HTTP + real git, fully offline), `internal/acl`
  tests (parse/string/ordering/round-trip plus old-string rejection), and config
  validation tests.
- Changing tier boundaries or tool assignments requires a superseding ADR.
