# 0020 — Identity tools are opt-in (`identity_tools.enabled`)

- Status: accepted
- Date: 2026-12-29

## Context

[0015](0015-repo-local-identity-and-unpushed-rewrite.md) introduced
`set_repo_identity` and `rewrite_unpushed_identity` as convenience tools: they
save the operator from fixing a clone's git identity manually on the host when
the repo lacks the required one (email-privacy push rejections, wrong
attribution). They mutate repo-local git config and rewrite local history, so
they should exist only when the operator deliberately wants them — typically
sporadically (first provisioning of a host, an occasional forgotten repo
identity), not as a standing capability of every commit-tier token.

## Decision

- A new global config `identity_tools.enabled` (bool, default **false**)
  gates both tools. When disabled, each refuses before any lookup or mutation
  with an operator-facing error that says how to enable it (config editor,
  General section) and that a broker restart is required. The refusal is
  audit-logged like any tool error.
- The commit-tier requirement is unchanged — the gate is an additional
  precondition, not a tier change.
- Surfaces: the config editor's **General** card (broker-wide switches,
  placed before Advanced); the `init` wizard prints a pointer (init does not
  write config.json); the client skill carries enable/disable reminders.
- Toggling takes effect only after a broker restart (no hot-reload).

## Alternatives considered

- CLI flag (`--allow-set-identity`): declined — trust-equivalent (operator-only)
  but invisible in config.json and easy to lose track of inside startup
  scripts; the config file is the single place operators look.
- Per-token setting: declined — overkill; identity fixes are sporadic and
  repo-specific, and same-repo multi-token is outside the documented posture
  ([0017](0017-multi-token-posture-and-rate-limiting.md)).
- No gate (status quo): declined — the tools would remain a standing
  capability of every commit-tier token without explicit operator consent.
- Narrowing the rewrite to commits matching a "from" identity: deferred — the
  plan already lists each commit's author, so such a filter could be added
  later without provenance tracking; not needed now.

## Consequences

- Existing configs keep loading, but the tools are **disabled until the
  operator enables them** — a behavior change for anyone who relied on them;
  the refusal message states exactly how to re-enable.
- A forgotten-enabled gate is an operator-owned posture risk; the client skill
  and the tool responses carry disable-when-done reminders.
- [0015](0015-repo-local-identity-and-unpushed-rewrite.md) remains valid and is
  not superseded: the tools, their confirm flow, and repo-local identity
  resolution are unchanged — this ADR adds an enablement precondition.
- Reopened only by a superseding ADR.
