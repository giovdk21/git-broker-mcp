# Running the broker behind a reverse proxy (HTTPS on a LAN)

The broker itself serves plain HTTP only. That is fine on a trusted LAN, but
every credential it hands out — the bearer secret on `/mcp` and the
single-use capability URLs on `/dp/*` — travels in cleartext and is sniffable
by anything on the wire. The chosen mitigation is **TLS termination at a
reverse proxy** (Caddy primary, nginx notes below); broker-native TLS was
considered and rejected to keep the broker simple and leave certificate
handling to standard tooling (see [ADR 0013](adr/0013-tls-termination-at-reverse-proxy.md)).

This guide assumes the broker listens on `127.0.0.1:8765` (the config-editor
default for `server.listen`) and the proxy runs on the same host. Adjust
names, addresses, and the endpoint path (`server.endpoint`, default `/mcp`)
to your setup.

## Choosing a public origin: IP + port vs hostname

The proxy exposes one public origin that clients connect to. Two styles are
supported; the canonical example below uses **IP + port**, and the hostname
style is a one-line variation of it:

| | **IP + port** (`https://192.168.1.10:8443`) — used in this guide | **Hostname** (`https://broker.example.lan`) |
|---|---|---|
| **DNS required** | No — clients use the IP directly | Yes — a LAN DNS record, or an `/etc/hosts` entry on **every** client |
| **Port** | Non-standard (e.g. `8443`); must be opened in the firewall | Standard `443` (no port in the URL) |
| **Certificate** | `tls internal` issues an IP-SAN cert from Caddy's local CA | `tls internal` issues a hostname cert from Caddy's local CA |
| **Survives IP changes** | No — if the host's IP changes (DHCP), the Caddyfile, `public_url`, and every client must be updated | Yes (the DNS record is updated once) |
| **Best for** | Pure-IP LANs with no DNS infrastructure; quickest to set up | LANs with existing DNS (or a handful of clients where a hosts entry is acceptable) |

**Which to pick:** no DNS infrastructure? Use IP + port — clients need no
hosts entries. Already run LAN DNS (or can add one record)? Prefer the
hostname style — it survives host IP changes and keeps URLs clean; swap the
site address as noted under the Caddyfile. Both styles require **each client
to trust Caddy's internal CA** (or your own certificates); see
[Certificate trust](#certificate-trust).

## The two settings that matter most

**1. `server.public_url` must point at the proxy.** Data-plane capability
URLs (uploads/downloads) are minted from `server.public_url`. If it is left
at the derived default (`http://127.0.0.1:8765` from `server.listen`), the
client harness bypasses the proxy — and TLS — entirely, and the capability
URL (the *sole* credential on `/dp/*`) travels in plain HTTP. Set
`server.public_url` in the broker's `config.json` to the public https origin
(editable in the config editor's **Advanced** section):

![Config editor — Advanced section: `server.public_url` set to the public https origin](media/settings_public_url.jpg)

It must match **exactly** the origin the proxy exposes — scheme, host, and
port:

IP + port style (matches the canonical Caddyfile below):
```json
"server": {
  "listen": "127.0.0.1:8765",
  "endpoint": "/mcp",
  "public_url": "https://192.168.1.10:8443",
  "allowed_origins": ["https://192.168.1.10:8443"]
}
```

Hostname style (LAN DNS — swap the Caddyfile site address too):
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
that. The example configs below skip `/dp/` in the access log. If your proxy
cannot skip paths, suppress its access log for the broker site entirely (the
broker audit log is the authoritative record) and keep any access log file
mode `0600`.

Two further interactions to know about:

- **`server.allowed_origins` is matched against the request's `Origin`,
  not against `server.public_url`.** Browser clients connecting through
  the proxy present `Origin: https://192.168.1.10:8443` (or
  `Origin: https://broker.example.lan` in the hostname style), so that is
  the origin to allowlist (above). The code never consults
  `server.public_url` for this check; in this guide's single-origin setup
  the two happen to be the same origin, which is why the examples above
  list it in both places. A browser client served from a different origin
  (e.g. a separate console) needs that origin in the list as well.
  Non-browser clients send no `Origin` header and pass validation
  regardless. The proxy templates below rewrite `Host` to the upstream,
  which is what makes this allowlist the operative check for browser
  clients (see the Caddy notes).
- **Rate limits key on the connection's remote address.** Behind a proxy
  every request arrives from the proxy's IP. Data-plane requests carrying a
  live capability are limited per IP+token (120 per sliding 60 s window), so
  different tokens keep separate budgets while clients sharing one token
  still share a bucket; invalid data-plane requests share a coarser per-IP
  budget (60 per 60 s). The MCP endpoint limits authenticated requests per
  token (120 per 60 s) and failed bearer authentication per IP (30 per
  60 s) — the failed-auth bucket is shared by everyone behind the proxy.
  Whether to trust `X-Forwarded-For` (spoofable unless the proxy is trusted
  and strips client-supplied values) remains an open question, deliberately
  not resolved in broker code.

## Certificate trust

With `tls internal`, Caddy acts as its own certificate authority. Every
client that connects must **trust Caddy's root CA certificate**, or TLS
validation will fail. This applies equally to the IP + port and hostname
styles — the only difference is whether the cert carries an IP SAN or a DNS
SAN.

- Caddy's root cert lives in its data directory (typically
  `~/.local/share/caddy/pki/authorities/local/root.crt` on Linux,
  `%APPDATA%\Caddy\pki\authorities\local\root.crt` on Windows). Export it
  and install it into each client's trust store.
- **Alternative:** use your own certificates with
  `tls /path/to/cert.pem /path/to/key.pem` — then clients trust your CA (or
  the cert is publicly rooted if you use a real domain with ACME).
- **Alternative:** a real domain with public ACME (drop the `tls internal`
  line entirely) — Caddy obtains and renews a publicly-trusted cert
  automatically. This requires the host to be reachable from the internet
  for the ACME challenge, which most LAN setups are not.

## Caddy (canonical template)

<!-- canonical-caddyfile: any future Caddyfile generation (e.g. from
     `git-broker-mcp init`) must render the template below — single source
     of truth, do not duplicate it elsewhere. -->
```caddyfile
# Canonical git-broker-mcp reverse-proxy template — docs/reverse-proxy.md.
# Requires Caddy >= 2.8 for `log_skip` (named `skip_log` before 2.8).
#
# Site address: replace 192.168.1.10 with your host's LAN IP (and 8443 with
# your chosen port). Have LAN DNS? Use your hostname instead, e.g.
# `broker.example.lan` (standard port 443 — drop the port), and set
# server.public_url / server.allowed_origins to match.
#
# Optional global options block — uncomment to stop Caddy from also binding
# port 80 for HTTP->HTTPS redirects (not needed when clients always use
# https:// directly):
#
# {
#	auto_https disable_redirects
# }

https://192.168.1.10:8443 {
	# Local-CA certificate with an IP SAN for the address above; clients
	# must trust Caddy's root cert (see "Certificate trust"). Alternatives:
	# a real domain with public ACME (drop this line), or
	# `tls /path/to/cert.pem /path/to/key.pem` with your own certs.
	tls internal

	# Load-bearing: capability URLs under /dp/ are sole credentials and
	# must never appear in access logs in full.
	log_skip /dp/*

	# MCP endpoint (Streamable HTTP): long-lived requests, streaming
	# responses. flush_interval -1 disables response buffering.
	reverse_proxy /mcp* http://127.0.0.1:8765 {
		# Load-bearing (see Notes): rewrite Host to the upstream. The MCP
		# SDK rejects non-loopback Host headers on loopback connections
		# (DNS-rebinding protection) with 403 "invalid Host header", and
		# Caddy otherwise passes the client's Host through unchanged.
		header_up Host {upstream_hostport}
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
		# Same Host rewrite as /mcp* (see Notes): browser Origin checks
		# fall through to server.allowed_origins only when the Host the
		# broker sees differs from the Origin host.
		header_up Host {upstream_hostport}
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

- **Hostname variant:** replace the site address with `broker.example.lan`
  (standard port 443, no port in the URL) or `broker.example.lan:8443`
  (non-standard port — the port must then also appear in `server.public_url`
  and `server.allowed_origins`). Everything else in the template is
  unchanged; `tls internal` then issues a hostname cert instead of an
  IP-SAN cert.
- **The site address binds Caddy to that specific IP.** To listen on all
  interfaces instead, use `:8443` as the site address — but then Caddy
  cannot know which IP to put in the certificate, so the explicit-IP form
  is recommended.
- **IP changes are manual in the IP + port style.** If the host's LAN IP
  changes (DHCP renewal, network change), update the site address,
  `server.public_url`, `server.allowed_origins`, and every client — or use
  the hostname variant, which absorbs IP changes with a single DNS update.
- Only `/mcp*` and `/dp/*` are proxied; everything else gets Caddy's 404.
  The broker dispatches those two prefixes internally.
- **The `header_up Host {upstream_hostport}` rewrite is load-bearing.** The
  MCP Go SDK serving `/mcp` enforces DNS-rebinding protection: a request
  arriving on a loopback address — every proxied connection, since the
  broker listens on `127.0.0.1:8765` — with a non-loopback `Host` header is
  rejected with `403 Forbidden: invalid Host header "..."`. Caddy passes the
  client's `Host` through unchanged by default, which is exactly that
  pattern; the rewrite makes the broker see `Host: 127.0.0.1:8765` and the
  check passes. Direct (unproxied) clients are unaffected. The rewrite also
  matters for browser clients on both prefixes: Origin validation consults
  `server.allowed_origins` only when the `Host` the broker sees differs from
  the `Origin` host, and a same-host `https` origin is rejected outright
  behind a TLS-terminating proxy (the upstream leg is plain HTTP, so the
  broker cannot see the client's TLS state). nginx rewrites `Host` to the
  upstream by default — which is why the nginx example needs no such line;
  Caddy does not. Symptoms of a missing rewrite: `403 invalid Host header`
  on `/mcp` (any client) or `403 origin not allowed` from a browser client.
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
    listen 8443 ssl;
    server_name 192.168.1.10;   # your host's LAN IP
    # Hostname variant: `listen 443 ssl;` + `server_name broker.example.lan;`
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

Shown in the IP + port style to match the Caddy template; for a hostname use
`listen 443 ssl;` and `server_name broker.example.lan;` (`server_name _;`
catches all if you prefer). The nginx-specific gotchas are
`client_max_body_size` (default 1 MB rejects legitimate uploads),
`proxy_read_timeout` (default 60 s kills long streams), and
`proxy_request_buffering` (default on: request bodies are spooled to disk
before being forwarded).

One default nginx gets right: it rewrites `Host` to the upstream
(`proxy_set_header Host $proxy_host`), which satisfies both the MCP SDK's
loopback-`Host` check and the broker's Origin fall-through described in the
Caddy notes — no extra line needed. Overriding it (e.g.
`proxy_set_header Host $host;`) reintroduces those 403s; keep the default or
set `proxy_set_header Host $proxy_host;` explicitly.

## The config editor does not go through the proxy

The one-shot config editor (`git-broker-mcp config`) binds `127.0.0.1` on an
**ephemeral port by default** (`--port <n>` selects a fixed loopback port)
with a random unguessable URL path token, auto-opens a browser on the same
host, and exits after save. It is a localhost-only operator tool — it is
**not** reachable through the reverse proxy and never needs firewall or Caddy
changes. This is a deliberate security boundary (ADR 0011): the editor handles
token secrets, and the loopback bind plus random path token minimizes its
exposure. `--port` changes only port selection, not that boundary.

A considered and rejected alternative was having the config editor bind the
**same port** as the broker (`server.listen`) so that "firewall and Caddy
rules wouldn't need changing when switching modes." Rejected because:

1. **The config editor never traverses the proxy.** It serves
   `http://127.0.0.1:<port>/<token>/` to a browser on the same machine.
   Firewall rules and Caddy configuration govern external client access to
   the MCP endpoint; they have zero interaction with the config editor.
   There is nothing to save by sharing a port.
2. **Port conflict.** If `serve` is already running on `127.0.0.1:8765`, the
   editor cannot bind the same address — the OS refuses. Detecting a running
   broker to "refuse to start" would require fragile PID-file or port-probing
   logic.
3. **Security regression.** If `server.listen` is a LAN-reachable address
   (e.g. `0.0.0.0:8765`), binding the admin editor to the same address would
   expose the secret-handling admin UI on the LAN. The loopback binding is a
   deliberate boundary, not an accident.

Need to reach the editor from another PC (headless host, no local browser)?
Use an SSH local port-forward — see the README's *On a headless host?* note
in *Getting started* step 2. `config --port <n>` keeps the tunnel command
stable across editor runs; the random URL path token still changes each run.
The editor stays loopback-only; nothing else in this guide changes.

## Verification checklist

Run through the proxy, end to end, before handing the broker to an agent.
Substitute your chosen origin (`https://192.168.1.10:8443` or, for the
hostname style, `https://broker.example.lan`) throughout:

1. **`list_repos` over https.** Point an MCP client at
   `https://<your-origin>/mcp` with a token's bearer secret and call
   `list_repos`. Confirms TLS, bearer auth, and Origin validation (for
   browser-based clients) through the proxy.
2. **An `apply_commits` upload loop.** Call `apply_commits` with patch
   metadata, confirm the returned upload URLs are
   `https://<your-origin>/dp/upload/…` (i.e. minted from `server.public_url`,
   not the listen address), stream the patch bytes with the reference
   harness (`docs/reference-harness.py` `put`), and retry with the
   `requestState`. Confirms uploads stream through the proxy without
   buffering or timeout failures.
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
- Trusting `X-Forwarded-For` for rate-limit keying (spoofable unless the
  proxy is trusted and strips client-supplied values) — still an open
  question; limits key on the connection's remote address.
- Changing the capability token format (256-bit random hex stays).
- Sharing a port between the broker and the config editor (rejected; see
  [The config editor does not go through the proxy](#the-config-editor-does-not-go-through-the-proxy)).
