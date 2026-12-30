# 0022 — Branch-lifecycle tools: sync_branch and delete_local_branch at commit tier

- Status: accepted
- Date: 2026-12-30

## Context

Any forge-side merge — via `merge_pr` or a human on the web UI, with any
merge method — moves `origin/<target>` but not the broker-local branch.
`fetch` updates tracking refs only, and `pull`/`verify` resolve
`refs/heads/<branch>` (local only), so merged content was unreachable via
MCP until an operator fast-forwarded the local branch by hand. Separately,
the tool surface had `create_branch`/`switch_branch` but no guarded local
delete, so post-merge cleanup required manual git on the host. This ADR
records the two new tools and their safety semantics. It extends the
tool-to-tier assignments of [0005](0005-four-tier-acl.md) without changing
any existing assignment; no existing ADR is superseded or edited (the
[0016](0016-push-rules-scope-and-merge-tier.md) pattern).

## Decision

- **`sync_branch`** (read+commit tier): explicit fast-forward-only sync of a
  host-local branch from its upstream tracking ref. Preconditions: local
  branch exists, tracking ref exists (else "call fetch first"), clean
  worktree when checked out. Behind-only → fast-forward; diverged → refuse
  with divergence info, never force ([0003](0003-no-force-push.md));
  ahead-only → no-op report. Sync stays explicit per
  [0001](0001-dual-history-sync.md): the client calls `fetch` then
  `sync_branch`; there is no automatic post-merge fast-forward.
- **`delete_local_branch`** (read+commit tier): deletes only the host-local
  ref; no code path touches origin. Remote deletion remains exclusively
  `merge_pr`'s `delete_branch` option or manual forge action
  ([0016](0016-push-rules-scope-and-merge-tier.md) unchanged).
- **The merged-check is content-based and anchored, not ancestry-based and
  not free-form.** The tool has no target input: it trial-merges the branch
  into the repo's **default branch** (`git merge-tree --write-tree`) and
  deletes only if the merge is clean and the result tree equals the
  target's tree (fail closed otherwise). The target resolves to
  `origin/<default>` (the `origin/HEAD` symref target) when an origin
  exists, else the local default branch for no-origin repos.
- **Why anchored:** `create_branch` sits in the same commit tier, so a
  free-form target is forgeable by the very agents the guard constrains
  (`create_branch(fake, base=feature)` makes any check pass). Deny-listed
  local branches are push-protected but not commit-protected
  (`switch_branch` + `apply_commits` can move them); only the tracking ref
  `origin/<default>` is unforgeable by a commit-tier agent.
- **Why content-based:** after squash/rebase merges the original commits
  are not ancestors of the target, so an ancestry check
  (`merge-base --is-ancestor`) refuses cleanup in exactly the post-merge
  scenario the tool exists for. Tree equality after a trial merge means
  deletion loses no content, for all three merge methods.
- Refuses the checked-out branch and the `refs/heads/backup/*` namespace.
  Deletion is reflog-recoverable — categorically different from rewriting
  published history ([0003](0003-no-force-push.md)).
- Requires git ≥ 2.38 (`merge-tree --write-tree`); the broker's git floor
  is raised accordingly with a fail-loud startup check (pre-release
  precedent: [0003](0003-no-force-push.md), [0005](0005-four-tier-acl.md)).

## Alternatives considered

- **Merge tier for `delete_local_branch`** — declined: it mutates only the
  host clone, which [0005](0005-four-tier-acl.md) assigns to commit tier;
  merge tier governs PR lifecycle on origin per
  [0016](0016-push-rules-scope-and-merge-tier.md). The merged-check is a
  safety guard, not an authorization boundary.
- **Free-form target input (local-first resolution)** — declined: forgeable
  by commit-tier agents (above); local-first would also let an agent move
  local `main` via `apply_commits` and then pass the check.
- **Ancestry-based merged-check** — declined: fails after squash/rebase
  merges (above).
- **Remote-first guard** (refuse while the tracking ref exists) — declined:
  strands shared-repo operators who lack remote-delete permission, and a
  tracking ref is throttle-dependent cache state, not ground truth. A soft
  informational note in the output is kept instead.
- **Automatic post-merge fast-forward** — declined: departs from
  [0001](0001-dual-history-sync.md)'s "sync is explicit"; the explicit
  `sync_branch` covers broker-initiated and human merges uniformly.
- **Hard-blocking `pull` on divergence** — declined: read-tier behavior
  change that can strand legitimate workflows; `pull`/`verify` report
  `behind` instead.

## Consequences

- The post-merge flow becomes fully brokered for all merge methods and for
  human web-UI merges: `fetch` → `sync_branch <target>` → `pull` →
  `delete_local_branch <source>`.
- v1 limitation: branches merged into non-default targets (release branches)
  cannot be cleaned via `delete_local_branch`; extensible later via operator
  config if a real need appears (a superseding ADR if the anchor changes).
- `delete_local_branch` requires git ≥ 2.38; older hosts fail at startup
  with an operator-actionable message.
- Tier boundary matrix tests extend to both tools; the what is locked by
  tests and docs, this ADR records the why.
- Reopened only by a superseding ADR — e.g. moving either tool's tier,
  changing the check's anchor, or adopting automatic post-merge sync.
