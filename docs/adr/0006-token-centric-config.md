# 0006 — Token-centric config file format

- Status: accepted
- Date: 2026-12-26

## Context

The config file maps bearer tokens to per-repo grants. Revoking a compromised
token is a security-sensitive operation that must be a one-spot, hard-to-get-
wrong edit. The config editor presents a repo-centric view ("who gets access to
this repo, at which tier"), but the file itself is token-centric (ADR 0011).

## Decision

- **Tokens are keyed by token ID** (the audit-log identity) with a separate
  `secret` field (the bearer credential, ≥ 16 chars); each token carries a
  `repos` map of repo ID → tier string (ADR 0005) and optional per-token push
  rules (`allow`/`deny` globs).
- **Rationale:** revocation = deleting one token entry; secrets and push rules
  live naturally under the token; the runtime lookup (bearer token → grants)
  matches the file shape.
- **The editor translates on save:** repo-centric checkboxes in the UI become
  the token-centric file; fields the UI does not manage (`forge_overrides`,
  `git.home_dir`, forge config dirs) are preserved untouched from the loaded
  file.
- **Validation:** unknown fields rejected; push-rule defaults apply per field
  (an omitted `deny` falls back to `["main", "master"]`; an explicit
  `"deny": []` protects nothing and must survive save round-trips — a custom
  `MarshalJSON` keeps a non-nil empty `Deny` from being dropped by `omitempty`).
- **Writes:** validate → temp file → chmod 0600 → atomic rename.

## Alternatives considered

- **Uniform per-token permission sets** (one permission set per token, repos
  listing member token IDs) — declined: a strict restriction of the current
  model (cannot express one agent having different tiers on different repos)
  and forces cross-referencing two sections to answer "what can this token do?".
- **Repo-centric file layouts** (`repos → {tokens: [ids]}` or
  `{id: tier}`) — declined: revoking a compromised token would mean editing
  every repo entry instead of deleting one; secrets and push rules still need a
  token section, so tokens would appear in two places.
- **Boolean permission objects instead of tier strings** — declined with
  ADR 0005: hierarchical strings make invalid combinations unrepresentable.

## Consequences

- Full field reference: `docs/configuration.md`; schema locked by
  `internal/config` tests (unknown-field rejection, old tier-string rejection,
  push-rule default and round-trip cases).
- Any schema change must preserve the one-spot revocation property.
- New repos fail closed in the editor (no access by default).
