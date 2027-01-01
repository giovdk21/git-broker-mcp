# Architecture Decision Records

ADRs for git-broker-mcp are managed via the `adr` skill:
[`.agents/skills/adr/SKILL.md`](../../.agents/skills/adr/SKILL.md) — read it
before creating, amending, or superseding any ADR. It carries the conventions
(numbering, status values, immutability, self-containedness) and the template
(`references/template.md` within the skill directory). This file holds only
the index.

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
| [0020](0020-identity-tools-opt-in.md) | Identity tools are opt-in (`identity_tools.enabled`, default false) | accepted |
| [0021](0021-fetch-prune-default.md) | Fetch prunes remote-tracking refs by default | accepted |
| [0022](0022-branch-lifecycle-tools.md) | Branch-lifecycle tools: `sync_branch` and `delete_local_branch` at commit tier | accepted |
| [0023](0023-doctor-provisioning-checklist.md) | Doctor tool: read-tier provisioning verification checklist | accepted |
| [0024](0024-auto-track-upstream-on-push.md) | Auto-track upstream on broker push; precise sync_branch upstream errors | accepted |
