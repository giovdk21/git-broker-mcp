# 0013 — TLS termination at a reverse proxy, not broker-native TLS

- Status: accepted
- Date: 2026-12-26

## Context

The data-plane security model makes the capability URL the sole credential on
`/dp/*` (ADR 0002), and `/mcp` authenticates with a bearer secret. On plain
HTTP both are sniffable by anything on the wire, which matters the moment the
broker is reached over a network segment that is not fully trusted. The
broker needs an HTTPS story without growing its own certificate-management
surface.

## Decision

- **TLS terminates at a reverse proxy** (Caddy primary, nginx documented) in
  front of the broker's plain-HTTP listener. The operator guide lives in
  `docs/reverse-proxy.md`; its Caddyfile is the canonical template any future
  generation must render.
- The guide's load-bearing settings: `server.public_url` must point at the
  proxy (capability URLs are minted from it), proxy access logs must skip or
  redact `/dp/` (capability URLs are sole credentials), response buffering
  must be disabled (Streamable HTTP streaming), and proxy timeouts must
  accommodate 10-minute upload streams (`maxUploadDuration`) and large
  archive downloads.
- Documented, deliberately unresolved: the per-client-IP data-plane rate
  limit degenerates to one shared bucket behind a proxy (acceptable for
  single-client LAN use); trusting `X-Forwarded-For` is an open question, not
  broker code.

## Alternatives considered

- **Broker-native TLS listener** — rejected: certificate issuance, renewal,
  and storage are standard proxy tooling problems; a broker-native listener
  would grow the config surface and duplicate mature implementations.
- **mTLS / client certificates** — rejected for v1: operational complexity
  for the intended single-client LAN audience; the bearer secret plus
  capability URLs already authenticate clients.
- **Plain HTTP on a trusted LAN only, no guide** — rejected: the threat model
  already says "trusted LAN only", but operators inevitably reach beyond it;
  a documented, supported path is safer than ad-hoc ones.

## Consequences

- Locked by `docs/reverse-proxy.md` (canonical Caddyfile marked for reuse)
  and the README threat-model box linking to it.
- The broker never terminates TLS itself; `server.public_url` is the seam
  between the broker and the proxy.
- Reopened only by a superseding ADR — e.g. if multi-client deployments make
  the shared rate-limit bucket a real problem, or if broker-native TLS is
  ever reconsidered.
