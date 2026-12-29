# Architecture Decision Records

Lightweight ADRs for git-broker-mcp. They record the **why** behind decisions:
context, alternatives considered and declined, and consequences. The **what** is
locked in by tests and the docs (`README.md`, `docs/`); ADRs stay short and
standalone — no references to internal planning files.

Conventions:

- One file per decision: `NNNN-short-slug.md`, zero-padded sequential numbers,
  never reused.
- The status line has exactly two values: `accepted` (written once, at
  creation) and `superseded by NNNN`.
- Accepted ADRs are **immutable**: a changed decision is a new ADR that
  supersedes the old one. The only edit ever made to an accepted ADR is
  flipping its status line to `superseded by NNNN` — that line is the
  supersession banner. *(Clarified 2026-12-26: an accepted ADR that has not
  been pushed yet may still be amended in place; once pushed, it is
  immutable.)*
- Template: [`template.md`](template.md).

## Index

| Number | Title | Status |
|---|---|---|
| [0001](0001-dual-history-sync.md) | Dual-history sync model with tree-hash equality | accepted |
| [0002](0002-data-plane-capability-auth.md) | Data-plane capability URLs as the sole credential | accepted |
| [0003](0003-no-force-push.md) | No force-push: the broker never rewrites published history | accepted |
| [0004](0004-context-minimisation.md) | Context minimisation: metadata-only tool calls, bulk data out of band | accepted |
| [0005](0005-four-tier-acl.md) | Four-tier ACL model and tool-to-tier assignments | accepted |
| [0006](0006-token-centric-config.md) | Token-centric config file format | accepted |
| [0007](0007-operator-placed-clones.md) | No broker-side cloning: operator-placed clones via scan roots | accepted |
| [0008](0008-hardened-subprocess-execution.md) | Hardened subprocess execution model | accepted |
| [0009](0009-untrusted-input-hardening.md) | Untrusted-input hardening invariants | accepted |
| [0010](0010-archive-transfer-format.md) | Archive transfer format: tree-only tar.gz, not a git bundle | accepted |
| [0011](0011-one-shot-config-ui.md) | One-shot config UI: no resident admin server | accepted |
| [0012](0012-test-ci-strategy.md) | Test & CI strategy: fully offline, full suite on every push | accepted |
| [0013](0013-tls-termination-at-reverse-proxy.md) | TLS termination at a reverse proxy, not broker-native TLS | accepted |
| [0014](0014-init-wizard-provisioning.md) | `init` wizard: terminal provisioning of the broker HOME, standard tool files, no secret capture | accepted |
| [0015](0015-repo-local-identity-and-unpushed-rewrite.md) | Repo-local commit identity with config fallback, and unpushed-only identity rewrite | accepted |
| [0016](0016-push-rules-scope-and-merge-tier.md) | Push rules scope direct pushes; the merge tier governs PR lifecycle | accepted |
| [0017](0017-multi-token-posture-and-rate-limiting.md) | Multi-token posture and per-token rate limiting | accepted |
| [0018](0018-backup-snapshot-namespace-and-retention.md) | Backup snapshot namespace is broker-internal, with bounded retention | accepted |
| [0019](0019-host-qualified-repo-ids.md) | Repo IDs are host-qualified (`host/slug`), with a reserved `no-remote` qualifier for local repos | accepted |
