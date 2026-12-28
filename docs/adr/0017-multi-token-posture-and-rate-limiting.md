# 0017 — Multi-token posture and per-token rate limiting

- Status: accepted
- Date: 2026-12-28

## Context

The broker was documented as one-client-per-broker (README threat model,
`docs/known-limitations.md`, asides in
[0002](0002-data-plane-capability-auth.md) and
[0013](0013-tls-termination-at-reverse-proxy.md)). In practice several agents
may hold different tokens and work concurrently — typically on different
repos — and under that setup the old posture left real gaps: a session ID
presented together with any valid token inherited the session creator's
permissions; rate limits keyed only on client IP let one token's traffic
starve other tokens behind the same IP or NAT; and the global capability pool
had no per-token bound, so one token could hoard most of it.

## Decision

- **Posture:** several clients and tokens may share one broker concurrently.
  The per-repo mutex serializes individual operations, so concurrent requests
  cannot corrupt a repo, but workflows on the same repo are not coordinated
  across clients: plan for **one agent per repo at a time**, different agents
  on different repos. A token determines permissions only; repo-local state
  (for example the git author identity) is shared by every token with access
  to the repo.
- **Sessions are bound to their creating token.** One Streamable HTTP handler
  per token, each keeping its own session table: a session ID is valid only
  together with the token that created it. A request presenting a different
  token is dispatched to that token's handler, which answers 404 "session not
  found"; the client re-initializes per the MCP specification. This replaces
  the previous documented limitation that a session kept its creator's
  identity when presented with a different valid token.
- **Rate limits are keyed per token where identity is known.** `/mcp`:
  authenticated requests per token (120 per sliding minute) and failed bearer
  authentication per client IP (30 per minute, 429 once spent). Data plane:
  requests carrying a live capability per client IP+token (120 per minute);
  invalid requests per client IP (60 per minute). Behind a reverse proxy all
  requests arrive from the proxy's IP, so different tokens keep separate
  budgets while same-token clients and the failed-auth bucket remain shared;
  `X-Forwarded-For` trust stays an open question
  ([0013](0013-tls-termination-at-reverse-proxy.md)).
- **Per-token capability quota:** a token may hold at most `maxTotalCaps/4`
  (1024) live capabilities, enforced when minting upload and download caps;
  the global pool (4096) remains the backstop.
- **Limiter key space is hard-capped** (1024 tracked keys; idle keys dropped
  first, then the keys idle longest evicted) so memory and lock hold time stay
  bounded regardless of how many source IPs appear.

## Alternatives considered

- Keep the documented one-client-per-broker posture and treat cross-token
  issues as hardening only: declined — two agents with different tokens
  working concurrently is a realistic setup, and the fixes are small.
- Key all rate limits per client IP only: declined — agents behind the same
  IP or NAT would share one budget and could starve each other.
- Stateless MCP mode to remove session binding: declined — it discards
  sessions and with them the idle-expiry and held-stream release behavior.
- Edit [0002](0002-data-plane-capability-auth.md) or
  [0013](0013-tls-termination-at-reverse-proxy.md) in place to refresh their
  rate-limit asides: declined — both are pushed and accepted ADRs are
  immutable (`docs/adr/README.md`); this ADR records the updated decision
  without rewriting history, and neither ADR is superseded (their core
  decisions stand).

## Consequences

- Locks in: multi-token concurrency with one-agent-per-repo planning;
  session IDs valid only with their creating token; per-token rate-limit
  budgets and capability quota; bounded limiter key space.
- Rules out: treating a session ID as a credential independent of its token;
  per-IP-only rate limiting.
- The what is locked in by tests and docs (`README.md`,
  `docs/known-limitations.md`, `docs/reverse-proxy.md`,
  `docs/client-harness.md`, `docs/adr/README.md` index).
- Reopened only by a superseding ADR — e.g. coordinating same-repo
  multi-client workflows, or trusting `X-Forwarded-For` for rate-limit keying
  behind a trusted proxy.
