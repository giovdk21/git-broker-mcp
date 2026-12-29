# 0019 — Repo IDs are host-qualified (`host/slug`), with a reserved `no-remote` qualifier for local repos

- Status: accepted
- Date: 2026-12-29

## Context

A discovered repo's ID was derived from the origin URL **path only** — the
hostname was parsed but discarded from the identity. The ID is the exact key
for token grants (the ACL) and flowed into forge command construction, so
identity confusion had three concrete consequences:

- **Silent squatting.** Two clones under the scan roots with the same origin
  path on different hosts (e.g. `git@github.com:org/app.git` and
  `git@evil.com:org/app.git`) produced the same ID; the first-wins dedup
  silently dropped one (log warning only), and grants intended for one repo
  authorized whichever clone won.
- **Legitimate multi-forge setups broke.** `github.com:org/app` and
  `gitlab.com:org/app` clones collided the same way — one repo silently
  disappeared from `list_repos`.
- **Forge routing followed the host.** A hostname containing "github"
  classified as GitHub, so a lookalike host would receive `gh` invocations
  (mitigated by per-host CLI auth preflights, but wrong-server routing
  nonetheless).

The precondition for abuse is an attacker-influenced origin under an
operator-configured scan root — remote clients cannot set origin URLs and
the broker never clones — so this was hardening under the trusted-operator
posture, except the multi-forge collision, which was a plain correctness
bug.

## Decision

- **Repo IDs are composed as `host + "/" + slug`.** `ParseOrigin` returns
  the slug (the cleaned origin URL path) and the lowercased host separately;
  the scanner composes the ID (`github.com/org/app`,
  `gitlab.com/group/sub/repo`). `repos.Repo` carries both: `ID` for
  identity (ACL keys, dedup, audit events, data-plane keys) and `Slug` for
  forge rendering. Same path on different hosts are distinct repos; the
  first-wins dedup now only fires for genuinely identical host+slug.
- **Repos without a parseable origin get `no-remote/<path under the scan
  root>`.** The qualifier `no-remote` is reserved: an origin whose hostname
  equals it (case-insensitive, trailing dot ignored) is refused at scan time
  with an error log naming the path, so a real host can never collide with
  a local repo's ID. The qualifier contains non-hex letters, so it can
  never be an IPv4 or IPv6 literal either.
- **Forge commands render from the slug, not the ID.** `-R <slug>` and API
  endpoint paths (`repos/<owner>/<name>/...`, `projects/<escaped-path>/...`)
  use `Repo.Slug`; the host keeps traveling via `GH_HOST` / `GITLAB_HOST` /
  `--hostname` exactly as before, so the wire behavior of forge calls is
  unchanged.
- **Clients use the ID exactly as `list_repos` advertises it.** Grant keys
  in config are the composed IDs; old path-only grants simply match nothing
  and fail closed (no access) rather than mis-targeting. No migration code:
  the project has no released users yet.

## Alternatives considered

- **Keep path-only IDs and fail closed on cross-host collisions** —
  declined: fixes the squatting and the multi-forge bug but not the
  no-collision squat (an attacker clone that is the only repo with that
  path), and leaves identity ambiguous in configs, logs, and audit events.
- **Pin ACL grants to host+ID as separate config fields** — declined:
  redundant once the host is part of the ID itself; a schema change for no
  gain.
- **A `local:`-style marker with a second separator for local repos** —
  declined: a uniform `qualifier/path` format with a single separator is
  simpler to parse, document, and grep.
- **Deriving IDs client-side from origin URLs** — declined: clients must
  use the `list_repos` ID verbatim; constructing IDs client-side
  reintroduces exactly the ambiguity this ADR removes.

## Consequences

- Every repo ID changes format (`org/app` → `github.com/org/app`;
  path-fallback IDs → `no-remote/<path>`). Token configs, link files, and
  client bookkeeping keyed by the old format stop matching — fail closed,
  fixed by re-pointing grants at the advertised IDs.
- Moving a repo between hosts (e.g. GitHub → GitLab) changes its ID:
  grants must be deliberately re-pointed. Identity changes are explicit
  operator actions instead of silent re-routing.
- Multi-forge and multi-instance setups with identical paths now coexist.
- Documentation updated: `README.md`, `docs/configuration.md`,
  `docs/known-limitations.md`, `docs/client-harness.md`,
  `docs/reference-harness.py`, `skills/git-broker-client/SKILL.md`, and the
  client-facing tool schema descriptions. [0007](0007-operator-placed-clones.md)
  predates this change and is not edited (published ADRs are immutable); its
  operator-placed-clones model is unchanged.

## Amendment (2026-12-29, pre-push)

Refined after an independent read-only review of the implementing commit;
the decisions above are unchanged, these points tighten them:

- **Host trailing dots are normalized.** `ParseOrigin` trims a trailing dot
  (FQDN form) from the hostname in both URL and scp-like forms, so
  `github.com.` and `github.com` compose the same identity instead of
  fragmenting into two IDs (which also broke the forge auth preflight for
  the dotted spelling).
- **Non-canonical percent-encoding is rejected fail-closed.** URL-form
  origins whose raw encoding differs from the canonical re-encoding of the
  decoded path (`u.RawPath != ""`, e.g. `org%2Fapp`) are not parsed as remote
  identities, and scp-like paths containing a literal `%` are rejected too;
  such repos fall back to the `no-remote/<path>` identity instead of
  colliding with a decoded slug. The "genuinely identical host+slug" dedup
  guarantee above now holds for all accepted origins.
- **`Slug` stays empty for repos without a parseable origin.** The forge
  guard in `Executor.Run` (refusing a repo with no origin slug, now before
  the auth preflight) is therefore live for exactly the repos it describes
  instead of unreachable.
- **Slug case is preserved deliberately.** Only the host is lowercased;
  slugs keep their origin casing. On case-insensitive forges (GitHub,
  GitLab) two origins differing only in slug case are the same repo and
  cannot coexist, so case variants fragment into distinct IDs — each
  casing needs its own grant, which is safe. Lowercasing slugs was
  declined: on case-sensitive hosts, repos differing only by case are
  genuinely distinct, and merging them into one ID would authorize the
  wrong repo.
- **Remaining origin-parsing edge case, stated here so this ADR stands
  alone:** scp-like SSH forms with bracketed IPv6 literals
  (`git@[::1]:org/app.git`) misparse — the scp-like host pattern cannot
  match brackets, so the origin yields a malformed ID instead of a clean
  fallback; the URL form (`ssh://git@[::1]/org/app.git`) parses correctly.
  Non-canonical percent-encoding is covered by the rejection bullet above.
  `docs/known-limitations.md` carries the operator-facing summary of these
  behaviors as a convenience pointer; this ADR is the record.
- Docs clarify that a repo sitting directly at a scan root gets
  `no-remote/<root folder name>`; the case-preservation consequence (each
  casing needs its own grant) is stated in the slug-case bullet above.

*(Amendment note, 2026-12-29, pre-push: per docs/adr/README.md, unpushed
ADRs may still be amended; this ADR has not been pushed.)*
