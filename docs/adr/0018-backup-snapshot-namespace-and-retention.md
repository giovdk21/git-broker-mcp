# 0018 — Backup snapshot namespace is broker-internal, with bounded retention

- Status: accepted
- Date: 2026-12-29

## Context

Before destructive operations the broker snapshots existing refs into real
named refs under `refs/heads/backup/` ([0010](0010-archive-transfer-format.md)
pre-bootstrap snapshots, [0015](0015-repo-local-identity-and-unpushed-rewrite.md)
pre-rewrite tip). Because those refs live under `refs/heads/`, every
client-supplied branch or ref name was accepted there: tools could list,
read, switch to, rewrite, delete, or push snapshot refs, and clients could
create their own branches inside the namespace the broker writes to. The
snapshots also accumulated without bound — they are real refs, so they pin
their commits against garbage collection indefinitely.

## Decision

- **The `backup` namespace is reserved for broker-internal snapshots.**
  Client-supplied branch and ref names that fall inside it (short form
  `backup/...`, full form `refs/heads/backup/...`, matched
  case-insensitively because Windows and macOS filesystems are
  case-insensitive) are refused by the branch/ref validators;
  `list_branches` hides snapshot refs; `rewrite_unpushed_identity` refuses
  to run while HEAD is on a snapshot branch. The snapshot location itself
  is unchanged — 0010 and 0015 remain accurate.
- **Retention is bounded by a floor plus an age gate.** Snapshot events
  (one timestamped prefix per snapshot operation) are pruned
  opportunistically after each new snapshot is created, under the repo
  lock: the newest 10 events are kept forever; beyond those, every ref of
  an event older than 15 days is deleted, all eligible events at once.
  Refs that do not parse as broker-created events are never pruned, and a
  truncated ref listing prunes nothing (fail closed). Prune failures are
  audit-logged and never fail the triggering operation. A dormant repo is
  never pruned — cleanup only runs when a new snapshot is created.

## Alternatives considered

- **No namespace reservation, snapshots stay client-writable** — declined:
  clients could delete or push the operator's recovery points and pollute
  the namespace the broker writes to.
- **Move snapshots to `refs/backup/` (outside `refs/heads/`)** — declined:
  0010 and 0015 are published and name `refs/heads/backup/...`; moving the
  namespace would contradict them and require superseding ADRs for no gain
  in protection.
- **Strict time-based expiry (delete everything older than T, no floor)** —
  declined: a dormant repo could lose all recovery points at once; the
  floor guarantees the newest 10 snapshots always survive.
- **Count-only or one-event-per-run pruning** — declined: count-only lets
  ancient overflow accumulate; one-per-run caps the count at the historical
  peak instead of reducing it.
- **Operator-only manual cleanup** — declined as the sole mechanism:
  snapshots would accumulate unboundedly; manual deletion remains available
  and is documented in `docs/known-limitations.md`.

## Consequences

- Clients can no longer name, list, or mutate snapshot refs through any
  tool; the namespace is exclusively broker-written. Operators retain full
  access with plain git on the host.
- At most ~10 snapshot events plus young overflow are retained per repo;
  the newest 10 are a permanent recovery floor. Changing the constants
  (`maxBackupEvents`, `maxBackupEventAge` in `internal/tools/apply.go`) is
  a deliberate edit; this ADR records the reasoning so it is not undone
  casually. Reopening requires a superseding ADR.
