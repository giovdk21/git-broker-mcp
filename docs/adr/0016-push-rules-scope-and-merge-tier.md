# 0016 — Push rules scope direct pushes; the merge tier governs PR lifecycle

- Status: accepted
- Date: 2026-12-28

## Context

[0005](0005-four-tier-acl.md) assigned per-token push allow/deny rules to the
push tier and PR/MR lifecycle to the merge tier, but never stated explicitly
how the two interact for a branch on a token's deny list. The default deny
list is `main`/`master`, so the interaction decides whether a merge-tier
token can merge a PR into a protected branch at all — the normal PR
workflow. The merge tools check only the merge tier, never the push rules,
and `merge_pr` does not carry the PR's target branch, so the semantics were
implicit in the code and undocumented everywhere.

## Decision

- Push `allow`/`deny` rules govern **direct pushes via the `push` tool**
  only, checked deny → allow before any push as
  [0005](0005-four-tier-acl.md) records.
- Merge-tier PR lifecycle operations — `create_pr`/`create_mr`, `update_pr`,
  `approve_pr`, `merge_pr` — are governed by the **merge tier alone**. That
  includes merging a PR into a deny-listed branch and `merge_pr`'s
  `delete_branch` option deleting the source branch on origin: both are
  branch writes on origin performed as PR lifecycle, not as pushes.
  `approve_pr` and `update_pr` write no branches.
- The semantics mirror forge branch protection (e.g. GitHub "require a pull
  request before merging"): protected branches refuse direct pushes, and the
  PR merge is the sanctioned write path. An operator who wants a token to
  never write a branch by *any* path must not grant that token the merge
  tier, or must rely on forge-side branch protection, which the broker does
  not bypass.
- This ADR records semantics [0005](0005-four-tier-acl.md) left implicit; it
  changes no decision, so 0005 is not superseded and is not edited in place
  (pushed accepted ADRs are immutable, `docs/adr/README.md`).

## Alternatives considered

- Enforce push rules on merge targets (check the PR's target branch in
  `create_pr` and resolve + check it in `merge_pr`): declined — with the
  default deny list (`main`/`master`) a merge-tier token could never merge
  into `main`, neutering the merge tier's purpose;
  [0005](0005-four-tier-acl.md) split the tiers precisely because pushing
  and merging are different trust levels.
- Edit [0005](0005-four-tier-acl.md) in place to add the clarification:
  declined — 0005 is pushed and accepted ADRs are immutable
  (`docs/adr/README.md`); a new ADR records the semantics without rewriting
  history.
- Record the semantics only in `docs/known-limitations.md`: declined — this
  is intended behavior, not an accepted limitation; listing it there would
  misframe it.

## Consequences

- Locks in: push rules scope direct pushes; merge-tier PR lifecycle —
  including merges into deny-listed branches and source-branch deletion —
  is authorized by the merge tier alone.
- Operators granting the merge tier accept that the token can write
  deny-listed branches via PR merge; forge-side branch protection remains
  the backstop the broker does not bypass.
- No code change: the merge tools already behave this way — this ADR records
  it. The what is locked in by docs (`docs/configuration.md` push-rules rows
  and note, `docs/adr/README.md` index).
- Reopened only by a superseding ADR — e.g. enforcing push rules on merge
  targets, or per-branch merge authorization.
