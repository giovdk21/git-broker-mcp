# 0003 — No force-push: the broker never rewrites published history

- Status: accepted
- Date: 2026-12-26

## Context

The broker's purpose is to prevent the agent from performing irreversible
actions. Force-push rewrites published history — server reflogs expire, other
clones keep stale refs — which punches a hole in the audit story the broker
exists to provide. Earlier designs included a `force` flag on the `push` tool
and a per-token `force_push` config field; both were removed.

## Decision

- The `push` tool has **no force flag**, there is **no `force_push` config
  field**, and the broker never rewrites published history — git's
  fast-forward-only default applies.
- In the dual-history model (ADR 0001) a non-fast-forward means the host branch
  moved on; the designed recovery is `fetch`/`pull`/`verify`.
- The operator keeps the out-of-band escape hatch: `git push --force` on the
  host directly — deliberate and auditable.
- An unknown `force_push` key in the config fails loud. No migration tooling:
  the project is pre-release with no existing configs or users (the same
  precedent as rejecting the old three-tier ACL strings).

## Alternatives considered

- **Keeping force-push available behind an operator config gate** — declined for
  the rationale above: any broker-mediated force path weakens the guarantee that
  distinguishes the broker from plain git. The accepted escape hatch is the
  operator pushing directly on the host, out of band and auditable.

## Consequences

- A non-fast-forward push is rejected by git itself; clients recover via
  `fetch`/`pull`/`verify` (ADR 0001).
- Locked in by `TestPushNonFastForwardRejected`; documented in
  `docs/known-limitations.md` ("No force-push, ever").
- Any future request to reintroduce force-push is a superseding ADR, not an edit
  to this one.
