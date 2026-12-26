# Running the broker behind a reverse proxy (HTTPS on a LAN)

The broker itself serves plain HTTP only. That is fine on a trusted LAN, but
every credential it hands out — the bearer secret on `/mcp` and the
single-use capability URLs on `/dp/*` — travels in cleartext and is sniffable
by anything on the wire. The chosen mitigation is **TLS termination at a
reverse proxy** (Caddy primary, nginx notes below); broker-native TLS was
considered and rejected to keep the broker simple and leave certificate
handling to standard tooling (see [ADR 0013](adr/0013-tls-termination-at-reverse-proxy.md)).

This guide assumes the broker listens on `127.0.0.1:8765` (the config-editor
default for `server.listen`) and the proxy runs on the same host, exposing
`https://broker.example.lan`. Adjust names, addresses, and the endpoint path
(`server.endpoint`, default `/mcp`) to your setup.

## The two settings that matter most

**1. `server.public_url` must point at the proxy.** Data-plane capability
URLs (uploads/downloads) are minted from `server.public_url`. If it is left
at the derived default (`http://127.0.0.1:8765` from `server.listen`), the
client harness bypasses the proxy — and TLS — entirely, and the capability
URL (the *sole* credential on `/dp/*`) travels in plain HTTP. Set it to the
public https origin in `config.json` (editable in the config editor's
Advanced section):

```json
"server": {
  "listen": "127.0.0.1:8765",
  "endpoint": "/mcp",
  "public_url": "https://broker.example.lan",
  "allowed_origins": ["https://broker.example.lan"]
}
```

**2. Access-log redaction for `/dp/` is load-bearing.** A capability URL is
a bearer credential: anyone who reads it from a log can use it (within its
TTL, once). Default proxy access logs — Caddy included — record the full
request URI, which would leak live capability tokens. The broker's own audit
log already records capability **prefixes only**; the proxy must not undo
that. Both example configs below skip `/dp/` in the access log. If your proxy
cannot skip paths, suppress its access log for the broker site entirely (the
broker audit log is the authoritative record) and keep any access log file
mode `0600`.

Two further interactions to know about:

- **`server.allowed_origins` sees the public origin.** Browser clients
  connecting through the proxy present `Origin: https://broker.example.lan`,
  so that is the origin to allowlist (above). Non-browser clients send no
  `Origin` header and pass validation regardless.
- **The data-plane rate limit is per client IP.** The limiter keys on the
  connection's remote address: 120 requests per sliding 60 s window across
  both `/dp/` endpoints. Behind a proxy every request arrives from the
  proxy's IP, so **all clients share one bucket**. That is acceptable for the
  intended single-client-at-a-time LAN use. Whether to trust
  `X-Forwarded-For` (spoofable unless the proxy is trusted and strips
  client-supplied values) is an open question, deliberately not resolved in
  broker code.

## Caddy (primary example)

<!-- canonical-caddyfile: any future Caddyfile generation (e.g. from
     `git-broker-mcp init`) must render the template below — single source
     of truth, do not duplicate it elsewhere. -->
```caddyfile
# Canonical git-broker-mcp reverse-proxy template — docs/reverse-proxy.md.
# Requires Caddy >= 2.8 for `log_skip` (named `skip_log` before 2.8).

broker.example.lan {
	# Local-CA certificate for a LAN hostname; clients must trust Caddy's
	# root cert. Alternatives: a real domain with public ACME (drop this
	# line), or `tls /path/to/cert.pem /path/to/key.pem` with your own certs.
	tls internal

	# Load-bearing: capability URLs under /dp/ are sole credentials and
	# must never appear in access logs in full.
	log_skip /dp/*

	# MCP endpoint (Streamable HTTP): long-lived requests, streaming
	# responses. flush_interval -1 disables response buffering.
	reverse_proxy /mcp* http://127.0.0.1:8765 {
		flush_interval -1
		transport http {
			# Tool calls (fetch, apply_commits, …) can take minutes
			# before the first response byte.
			response_header_timeout 0
		}
	}

	# Data plane: uploads stream for up to 10 minutes (the broker's
	# maxUploadDuration); downloads stream large archives.
	reverse_proxy /dp/* http://127.0.0.1:8765 {
		flush_interval -1
		transport http {
			response_header_timeout 0
			read_timeout 15m
			write_timeout 15m
		}
	}
}
```

Notes:

- Only `/mcp*` and `/dp/*` are proxied; everything else gets Caddy's 404.
  The broker dispatches those two prefixes internally.
- `flush_interval -1` flushes every write immediately — required for the
  MCP Streamable HTTP event streams and for progress-visible transfers.
- The timeouts are deliberately generous: an upload capability, once
  claimed, may stream for up to **10 minutes** (`maxUploadDuration`), and a
  download may stream an archive of up to `archive.upload_max_mb` (default
  128 MB compressed). Timeouts shorter than that kill legitimate transfers.
  If you set server-wide timeouts in Caddy's global `servers` options, make
  sure they accommodate the same durations on the client-facing leg.
- `log_skip` was named `skip_log` before Caddy 2.8. On older versions, or if
  you prefer no access log at all for this site, raise the access logger's
  level above INFO instead: `log { level WARN }` (access logs are emitted at
  INFO; the broker's audit log remains the record of record).
- Proxying adds no authentication of its own — do not put the broker behind
  a proxy that terminates *and re-originates* requests in a way that breaks
  the `Origin` validation or mints different host names than
  `server.public_url`.

## nginx (secondary notes)

```nginx
# Skip /dp/ in the access log: capability URLs are sole credentials.
map $uri $broker_loggable {
    ~^/dp/  0;
    default 1;
}

server {
    listen 443 ssl;
    server_name broker.example.lan;
    # ssl_certificate     /path/to/cert.pem;
    # ssl_certificate_key /path/to/key.pem;

    access_log /var/log/nginx/broker.access.log combined if=$broker_loggable;

    # Critical: nginx's default client_max_body_size is 1 MB — large
    # patch/archive uploads would be rejected with 413. Size it above
    # archive.upload_max_mb (default 128 MB) plus overhead.
    client_max_body_size 256m;

    location /mcp {
        proxy_pass http://127.0.0.1:8765;
        proxy_buffering off;          # streaming responses (SSE)
        proxy_request_buffering off;  # stream upload bodies, no disk buffering
        proxy_read_timeout 900s;      # default 60s kills long tool calls
        proxy_send_timeout 900s;
    }

    location /dp/ {
        proxy_pass http://127.0.0.1:8765;
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 900s;      # uploads stream up to 10 min
        proxy_send_timeout 900s;
    }
}
```

The nginx-specific gotchas are `client_max_body_size` (default 1 MB rejects
legitimate uploads), `proxy_read_timeout` (default 60 s kills long streams),
and `proxy_request_buffering` (default on: request bodies are spooled to disk
before being forwarded).

## Verification checklist

Run through the proxy, end to end, before handing the broker to an agent:

1. **`list_repos` over https.** Point an MCP client at
   `https://broker.example.lan/mcp` with a token's bearer secret and call
   `list_repos`. Confirms TLS, bearer auth, and Origin validation (for
   browser-based clients) through the proxy.
2. **An `apply_commits` upload loop.** Call `apply_commits` with patch
   metadata, confirm the returned upload URLs are `https://broker.example.lan/dp/upload/…`
   (i.e. minted from `server.public_url`, not the listen address), stream the
   patch bytes with the reference harness (`docs/reference-harness.py` `put`),
   and retry with the `requestState`. Confirms uploads stream through the
   proxy without buffering or timeout failures.
3. **A `pull` download.** Call `pull` and download the returned URL
   (`…/dp/download/…`) — confirms download streaming.
4. **A `clone_repo` archive download.** Download and extract the tree
   archive — confirms large-download streaming within the proxy timeouts.
5. **Check the proxy access log.** No full `/dp/…` URLs anywhere; `/mcp`
   entries are fine (they carry no credentials in the path).
6. **Check the broker audit log.** Data-plane events record capability
   prefixes only — never full URLs.

`docs/reference-harness.py` covers steps 2–3 in one loop; run it against a
disposable branch as its README section describes.

## Non-goals

- mTLS / client certificates.
- Broker-native TLS (rejected: standard proxy tooling handles certs and
  renewal; keeps the broker's config surface small).
- Multi-client rate-limit redesign (the shared-bucket behavior above is
  documented; `X-Forwarded-For` trust is an open question).
- Changing the capability token format (256-bit random hex stays).
