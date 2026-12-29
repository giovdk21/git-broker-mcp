# 0015 — Repo-local commit identity with config fallback, and unpushed-only identity rewrite

- Status: accepted
- Date: 2026-12-27

## Context

Host-side commits were always pinned via `-c user.name/user.email` to the
config `host_identity`, which overrides every git config source — so a
clone's own identity was ignored, per-forge attribution (e.g. a GitHub
noreply address vs a GitLab private commit email) was impossible, and a push
rejected by a forge email-privacy setting (GitHub's "block command line
pushes") had no in-broker recovery for commits already created. The config
`host_identity` is prefilled from the broker HOME `.gitconfig` at config
creation, so that file already carried the operator's intended default.

## Decision

- New commit-tier tool `set_repo_identity` sets the repo-local
  `user.name`/`user.email` on the host clone. It requires `confirm: true`
  (the agent attests it asked the user), validates against config injection
  (CR/LF, leading dash, angle brackets, email format), returns the previous
  values, and is audit-logged.
- Commit identity resolution is per field and git-native
  (`identityArgs` in `internal/tools/repo.go`, used by `apply_commits` and
  `bootstrap_import`): a field the repo sets locally **wins**; a field the
  repo does not set is pinned via `-c` to the config `host_identity`, which
  is now **fallback-only**. The broker HOME `.gitconfig` is not read live at
  commit time — it reaches commits through the config-editor prefill into
  `host_identity`.
- New commit-tier tool `rewrite_unpushed_identity` re-identifies
  **unpublished** commits only (reachable from HEAD but not on any
  remote-tracking ref: `HEAD --not --remotes`), on the current branch only,
  detached HEAD refused. `confirm: false` returns the plan only;
  `confirm: true` rewrites to the repo's current repo-local identity. Commit
  objects are rebuilt in Go (`cat-file` + `hash-object`, never a shell),
  preserving trees, parents (mapped), dates, messages and all other headers
  byte-for-byte — including `gpgsig`, whose preservation is reasoned in
  Alternatives considered below. A backup ref
  (`refs/heads/backup/pre-identity-rewrite-<ts>`) preserves the old tip; the
  branch ref is updated with an old-value guard;
  a detail audit event records old/new tip and count. The tool never pushes.
- The config `host_identity` field stays required in the schema; removing it
  is deferred (breaking change for existing `config.json` files).

## Alternatives considered

- Always pin the config `host_identity` (status quo ante): declined —
  repo-local identity and per-forge attribution stay impossible, and
  email-privacy push rejections have no in-broker recovery.
- Live broker-HOME-global middle tier (repo-local → broker HOME
  `.gitconfig` → config): deferred — the prefill chain already delivers the
  operator's default; a live middle tier would reopen resolution semantics.
- Fold the rewrite into `set_repo_identity` as a flag: declined — history
  rewriting is the most destructive local operation; a separate tool keeps it
  deliberately invoked, separately audited, and carrying its own warnings.
- Prevention only (no MCP rewrite): declined — leaves the old-repo recovery
  gap (stale emails, wrong attribution) with no in-broker fix.
- Remove `host_identity` from the config schema: deferred — breaking change
  for every existing `config.json`.
- Strip the `gpgsig` header (and its continuation lines) when rewriting:
  declined — the broker never creates signed commits (`apply_commits`,
  `bootstrap_import`, and the rewrite all pin `commit.gpgsign=false`, and it
  holds no signing key), so repos that require signed commits are already
  outside the workflow this tool targets; a push to such a repo fails cleanly
  and atomically at the forge (GitHub "Require signed commits", GitLab
  "Reject unsigned commits") and no force-push exists to overwrite anything.
  Strip/refuse logic would solve for a workflow that does not exist; the
  preserved-but-no-longer-verifying signature is accepted and documented as
  a known limitation instead.

## Consequences

- Locks in: repo-local identity wins per field; config `host_identity` is
  fallback-only; identity changes require explicit user confirmation
  (`confirm: true`); the rewrite tool's scope is strictly unpushed commits
  on the current branch, plan-first, with a backup ref.
- [0001](0001-dual-history-sync.md) and [0003](0003-no-force-push.md) remain
  valid and are not superseded: tree-hash equality ignores author, fresh
  timestamps still guarantee host/client sha divergence, and no force-push
  exists anywhere — if a "unpushed" commit turns out published (stale
  remote-tracking refs), the next ordinary push fails non-fast-forward
  rather than overwriting the remote. Clients must re-verify with
  `verify`/`pull` after a rewrite (shas change; tree hashes are the source
  of truth).
- Known edge: stale remote-tracking refs can misclassify a published commit
  as unpushed; mitigated by the plan listing the exact commits, by fetching
  first, and by the non-fast-forward failure above.
- With no remote-tracking refs the range is the whole current-branch
  history (intended: the pre-first-push wrong-email fix).
- Commit signing is out of scope: the broker pins `commit.gpgsign=false` on
  every commit it creates and holds no signing key, so repos that require
  signed commits reject broker pushes in general — outside the workflow this
  tool targets (operational detail: docs/known-limitations.md). Because the
  rewrite preserves all headers byte-for-byte, a rewritten commit that was
  signed keeps a `gpgsig` that no longer verifies (the signature covers the
  author/committer lines the rewrite changes); this edge is accepted for the
  reasons given in Alternatives considered. Broker-side signing with a
  host-held key is deferred to a superseding ADR (see reopen list below).
- The what is locked in by tests (`internal/tools/identity_test.go`,
  `rewrite_test.go`, `tier_split_test.go`) and docs (README,
  `docs/configuration.md`, client skill).
- Reopened only by a superseding ADR — e.g. a live broker-HOME-global
  resolution tier, removal of the `host_identity` config field,
  per-commit resolved-author audit logging on apply/archive, or broker-side
  commit signing with a host-held key (all deferred).
