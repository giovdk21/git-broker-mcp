# 0002 — Data-plane capability URLs as the sole credential

- Status: accepted
- Date: 2026-12-26

## Context

Bulk data — patches, file contents, archives — never flows through MCP tool
calls; tools carry metadata only and hand out single-use capability URLs on
companion HTTP endpoints, `PUT /dp/upload/<token>` and `GET /dp/download/<token>`,
on the same listener as `/mcp` (client contract: `docs/client-harness.md`).

The original design put these endpoints behind the same bearer auth + Origin
validation as `/mcp`, checked the capability's bound token ID against the
authenticated identity, and rate-limited per token ID. Review found this broke
**connector-managed MCP clients**, which hold the bearer secret internally and
never expose it to the agent — such clients cannot attach an `Authorization`
header to data-plane transfers. The model below amends the original design.

## Decision

- **`/dp/upload/*` and `/dp/download/*` sit behind Origin validation only.** The
  single-use capability URL in the path is the sole credential. `/mcp` itself
  still requires the bearer secret.
- **Capabilities:** 256-bit random hex tokens, single-use, TTL-bound (upload
  5 min, download 60 s), bound server-side to token ID + repo + operation.
- **No cross-token binding check** (there is no authenticated identity on the
  data plane). Substitute guarantee on uploads: the bytes must match the
  sha256/size declared in the authenticated MCP call that minted the capability,
  so a stolen upload URL cannot inject arbitrary content. Audit events record
  the capability's bound token ID, not an authenticated caller.
- **Rate limit is per client IP:** sliding 60 s window, 120 requests across both
  endpoints.
- **TTL bounds only the window before the transfer starts.** A download
  capability is consumed before the first byte is streamed; an upload claim
  extends the capability's (and its pending request's) expiry to
  `maxUploadDuration` (10 min) so an in-progress stream never fails on TTL
  expiry; on upload failure the extension is rolled back.
- **Audit and logging:** data-plane events record digests, sizes, and the
  capability token **prefix only** — never content, never full URLs.

## Alternatives considered

- **Bearer auth on `/dp/*` (the original model)** — rejected: it broke
  connector-managed clients that never expose the token to the agent (above).
- **UUID-shaped capability URLs** — rejected: UUIDv4 carries only 122 random
  bits, weaker than 256-bit random hex. The real leakage vectors are logs,
  proxies, and LAN sniffing; the mitigations are the never-log-full-URLs rule
  and TLS termination at a reverse proxy for anything beyond a trusted LAN.

## Consequences

- Security of data-plane transfers rests entirely on capability-token entropy,
  single-use, TTL, and digest pinning; the never-log-full-URLs rule is
  load-bearing, including for reverse-proxy access logs.
- Origin validation only stops browser cross-origin requests — non-browser
  clients send no `Origin` header and pass — so the token properties above are
  the actual security boundary.
- Behind a reverse proxy all clients share the proxy's IP and one rate-limit
  bucket; to be addressed in the planned reverse-proxy operator guide.
- Behavior is locked by the dataplane test suite (`internal/dataplane` —
  fake-clock TTL, single-use, digest mismatch, chunked byte-cap, sweeper, rate
  limit, artifact permissions) and the full-loop HTTP e2e tests.
