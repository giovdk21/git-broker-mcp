# 0007 — No broker-side cloning: operator-placed clones via scan roots

- Status: accepted
- Date: 2026-12-26

## Context

The broker runs on a hardened host and holds all credentials; agent clients get
zero credentials. Which repositories exist, what they are named, and which
forge they belong to are therefore host-side decisions — if clients could
direct the broker to fetch arbitrary remotes, the operator-curated boundary
would collapse.

## Decision

- **No broker-side cloning.** The operator places clones on disk; the broker
  discovers them via configured scan roots (`scan.roots`, depth-limited, with
  exclude globs) and exposes them per token + ACL (ADR 0005). `list_repos` is
  ACL-filtered.
- **Repo identity (`org/app`) and forge (github/gitlab/none) are derived by
  parsing each clone's `origin` URL** — never client-supplied. Forge routing
  (git vs `gh` vs `glab`) is likewise host-side. `forge_overrides` maps
  self-hosted hostnames to a forge; unparseable or local-path origins fall back
  to a path-derived ID under the scan root with forge `none`.
- **No-origin clones are still discovered** (local-only use; `fetch`/`push`
  fail with a clear `no_remote`) and `list_repos` advertises `has_origin` — see
  `docs/known-limitations.md`.
- One shared segment-based glob engine (`internal/glob`) serves scan excludes
  and branch push rules.

## Alternatives considered

- **On-demand cloning from client-supplied URLs** — declined: it would point
  host credentials at arbitrary remotes and make repo identity/forge routing
  client-controlled; discovery and the credential boundary are deliberately
  operator-curated.

## Consequences

- Adding a repo is an operator action (place the clone under a scan root);
  clients cannot expand their own reach.
- Duplicate repo IDs across scan roots are deduplicated (first root wins); the
  ACL is keyed by repo ID, so an ID is unique per broker.
- Discovery and origin parsing are locked by `internal/repos` tests; scan
  configuration is documented in `docs/configuration.md`.
