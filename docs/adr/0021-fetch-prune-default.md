# 0021 — Fetch prunes remote-tracking refs by default

- Status: accepted
- Date: 2026-12-30

## Context

`fetch` ran plain `git fetch origin`, so branches deleted on origin lingered
in `refs/remotes/origin/*` indefinitely and `list_branches` reported them as
existing. The stale refs also feed
[0015](0015-repo-local-identity-and-unpushed-rewrite.md)'s published-set
(`rewrite_unpushed_identity` treats commits reachable from any
remote-tracking ref as published), keeping it over-broad. Sync remains
explicit per [0001](0001-dual-history-sync.md) — this decision changes what a
fetch does, not when fetches happen.

## Decision

- `fetch` runs `git fetch origin --prune` by default, with an explicit flag
  always passed (`--prune` / `--no-prune`).
- The input carries a tri-state `prune` (`*bool`): omitted → config
  `git.fetch_prune` → built-in default `true`. This mirrors the
  `merge_pr` `delete_branch` pattern (input overrides config overrides
  built-in).
- Throttled fetches answer from cached state as before; the argument is
  irrelevant when throttled.
- **Accepted consequence for [0015](0015-repo-local-identity-and-unpushed-rewrite.md):**
  "unpublished" means *not reachable from any remote-tracking ref as of the
  last fetch*. After a squash/rebase merge plus branch deletion on origin, a
  pruned fetch flips the abandoned commits from published to unpushed —
  they are reachable from no origin branch, so rewriting the host's local
  copies violates no published history ([0003](0003-no-force-push.md)). The
  rewrite tool's plan-first confirm flow (operator sees the affected
  commits before anything changes) is the designed guard; `prune: false`
  is the per-call escape hatch.

## Alternatives considered

- **Status quo (never prune)** — declined: stale refs misreport deleted
  branches as existing and keep the published-set over-broad forever.
- **Live branch listing via `git ls-remote` / forge API** — declined: doubles
  forge traffic (the fetch throttle exists to protect the forge), breaks the
  fully-offline test strategy ([0012](0012-test-ci-strategy.md)) for the API
  variant, and adds a second source of truth.
- **Tombstone namespace** (move pruned refs to a broker-internal ref that
  still counts as published) — declined for now: extra machinery and a
  retention policy for an edge case the plan-first confirm already covers;
  revisitable if a concrete harm appears.
- **Prune only after branch-deleting merges** — declined: `merge_pr` does not
  carry the PR's source branch, so it would need an extra forge query; a
  pruned fetch cleans up on the next explicit fetch regardless of who
  deleted the remote branch.

## Consequences

- `list_branches` remote entries reflect origin's branches as of the last
  fetch; clients that need older state can fetch with `prune: false`.
- `verify`'s ahead/behind (computed against upstream tracking refs) becomes
  more accurate.
- Squash/rebase-merged abandoned commits become eligible for
  `rewrite_unpushed_identity` after a pruned fetch — accepted, guarded by
  plan-first confirm, documented in the tool description.
- Reopened only by a superseding ADR — e.g. restoring non-pruning default,
  or adopting live listing.
