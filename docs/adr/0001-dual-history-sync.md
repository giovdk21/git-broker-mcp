# 0001 — Dual-history sync model with tree-hash equality

- Status: accepted
- Date: 2026-12-26

## Context

The broker runs on a hardened host and holds all credentials; agent clients run
elsewhere (e.g. an isolated VM) with zero credentials. The client owns its
worktrees and its local commit history, and the broker must never write to or
rewrite the client's repo — submission is one-way (client → broker).

The broker re-authors every submitted commit under the host identity with fresh
timestamps, so **host commit shas always differ from client shas** (re-authoring
changes the hashed commit object). Any sync design must therefore define what
"equality" between client and host means.

## Decision

- **Writes:** the client sends `apply_commits` with a list of `{message, patch}`
  plus `base_sha` (the last host HEAD sha the broker reported). The broker
  validates `base_sha` against the current host HEAD (optimistic concurrency
  guard), applies each patch in order, commits under the host identity with
  fresh timestamps, and returns the new host HEAD commit sha + tree sha.
- **Equality is verified at the tree level:** `git rev-parse HEAD^{tree}` — O(1),
  content-addressed, ignores author and dates.
- **`verify`:** the client sends `{repo, branch, head_tree_sha, dirty}` (both
  computed locally, instant). Match = tree shas equal + both sides clean →
  content guaranteed identical. Mismatch → the broker reports the host tree sha,
  host HEAD sha, and ahead/behind counts.
- **Downstream sync (host→client)** travels as patches over the data plane; the
  client applies them locally and re-verifies via tree hash.
- **Sync is explicit:** `fetch`/`pull` are MCP tools the client calls (or the
  operator runs on the host). No automatic background fetching.
- **Client bookkeeping** per branch: its own local sha + the last-known host sha
  (echoed back as `base_sha`). Client shas are bookkeeping only — they are never
  expected to exist on the host.
- **Greenfield clients:** client-side `git init` is credential-free, so the agent
  initializes its own folder; the broker never touches the client folder.

## Alternatives considered

- **Native git-object transfer / broker-as-origin** — deferred as a possible v2
  exploration; blocked for now by unrelated-histories on pull and the
  object-injection surface it would open (recorded in
  `docs/known-limitations.md`).
- **Automatic background fetching** — rejected; sync stays explicit so the client
  always knows what state it is syncing from.

## Consequences

- Every sync tool (`apply_commits`, `verify`, `pull`, `fetch`, `clone_repo`,
  `bootstrap_import`) shares this model. `verify` ahead/behind is computed
  host-side between the branch and its upstream, because client shas do not
  exist on the host.
- The client contract is documented in `docs/client-harness.md`; tree-level
  equality is locked in by the e2e fixtures (`TestSHA256RepoLoop`, the write e2e
  suite, and the reference-harness drift guard `TestReferenceHarnessEndToEnd`).
- Changing this model (e.g. adopting broker-as-origin) requires a superseding
  ADR, not an edit to this one.
