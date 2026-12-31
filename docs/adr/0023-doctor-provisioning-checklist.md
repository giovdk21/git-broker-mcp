# 0023 — Doctor tool: read-tier provisioning verification checklist

- Status: accepted
- Date: 2026-12-30

## Context

Provisioning the broker HOME (forge credentials, ssh keys, known_hosts,
gh/glab auth) is manual and error-prone, and mistakes surface only later,
mid-task, as confusing tool errors. The operator needs a single "did I
provision correctly?" check, run through the agent before handing the broker
over. The check spans both sides of the connection — host state the broker
can see, client state (skill active, project linked) only the agent can
see — so it is an MCP tool the agent calls and reports on, not a host CLI
command.

## Decision

- **`doctor`** is a read-tier tool. It extends the tool-to-tier assignments
  of [0005](0005-four-tier-acl.md) without changing any existing assignment;
  no existing ADR is superseded or edited (the
  [0022](0022-branch-lifecycle-tools.md) pattern). Like `list_repos` it
  declares no single target repo; the handler filters per repo inside.
- **Fixed-count, aggregated output.** The checklist is a fixed set of lines
  — one per check *type* (broker HOME, ssh known_hosts, origin connectivity
  per mechanism, forge auth per forge, linked repo, two agent-reported
  client lines) — and the count never varies with the operator's repos or
  config. Connectivity lines aggregate over the calling token's granted
  repos: `pass` if all in-scope repos pass, `skip` if none are in scope,
  `fail` if even one fails — without naming which repo failed.
- **Nothing raw is ever returned.** Details are hardcoded per failure class;
  subprocess output is read server-side only to classify the failure (e.g.
  authentication rejected vs network unreachable) and is never emitted. No
  origin URLs, no repo paths, no git error text reach the client. Per-repo
  detail goes to the audit log instead — an operator-only asset — so the
  operator can find which repo failed without the tool output pointing at
  it.
- **Active tests are kept.** Origin checks run `git ls-remote origin`
  through the hardened executor
  ([0008](0008-hardened-subprocess-execution.md)) — the same path fetch/push
  use — and forge checks run `gh`/`glab auth status --hostname <origin
  host>` via an uncached `forge.Executor.AuthStatus` (the merge-tier
  preflight cache must not hide a freshly broken or fixed credential from a
  diagnostic). Read-only; network targets are only configured origins,
  never client-supplied hosts. The git version floor is not re-checked:
  `serve` enforces it at startup, so a running broker has already passed it.
- **Scope: the calling token's repos only**, plus broker-wide booleans.
  Checking all configured repos would let any token read every repo's
  identity and auth state — confidentiality between tokens. The operator
  verifies everything with a token granted on all their repos.
- **Agent-reported lines are self-attested hints to the human, never inputs
  to broker authorization** — the posture of the self-attested confirm flag
  of [0015](0015-repo-local-identity-and-unpushed-rewrite.md). The skill
  line is binary from the agent's viewpoint (active / not active — the agent
  cannot see whether a skill is installed-but-disabled), while the link line
  distinguishes linked+enabled / opted out / absent because the agent can
  read the link file itself. An optional repo argument lets the agent
  request a specific check of its linked repo; the line is `skip` when no
  repo is passed, keeping the count fixed.
- **Runs are serialized per token and cached for 60s**: each run spends
  network timeouts against configured origins, so uncached repeats could pin
  host subprocesses (bounded-resource posture,
  [0017](0017-multi-token-posture-and-rate-limiting.md)).

## Alternatives considered

- **Host CLI command (`git-broker-mcp doctor`)** — declined: the host cannot
  see the client, so the client-side lines would be manual, and the operator
  flow is agent-mediated. A host CLI variant for deep diagnostics remains
  possible later.
- **All configured repos, or per-forge-host aggregated scope** — declined:
  both leak information outside the caller's grants.
- **One output line per repo** — declined: the result count would vary with
  the operator's setup, and naming repos in failures points the agent at
  them; aggregated lines plus audit-log detail chosen instead.
- **Echoing raw subprocess output (even redacted)** — declined: redaction
  still exposes origin host/path and depends on every call site remembering
  to scrub; hardcoded classified messages remove the channel entirely.
- **Exit codes only, no classification** — declined: git's exit codes are
  too coarse (128 covers auth, network, and local errors alike); server-side
  classification into hardcoded buckets keeps the output actionable.
- **No cache / no serialization** — declined: repeated calls would pin
  subprocesses for up to the network timeout each.
- **Agent edits a placeholder inside the tool result** — impossible: tool
  results are read-only to the agent; the agent reports the filled lines in
  its own summary instead.

## Consequences

- Locked by `internal/tools/doctor_test.go` (fully offline: local-path
  remotes, 127.0.0.1, the fakecli test binary). Not added to
  `tier_split_test.go`: that fixture's origin is a real `git@github.com` ssh
  URL and the suite is fully offline
  ([0012](0012-test-ci-strategy.md)); the read-tier assignment follows the
  `list_repos` precedent.
- A token with zero repo grants still receives the broker-wide lines — the
  same exposure the MCP handshake (server version) already gives any
  authenticated token.
- Credential-leak hardening for *other* tools' error paths (redacting
  `gitx.Error.Message` as well as `Stderr`, at construction) landed with
  this change (threat model G8): `gitx` redacts both fields when building
  errors, so no call site can leak origin credentials; doctor itself emits
  no raw subprocess output and does not depend on it.
- Reopened only by a superseding ADR — e.g. changing the aggregation
  semantics, the check set, or the tool's tier.
