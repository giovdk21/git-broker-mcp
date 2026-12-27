# git-broker-mcp

MCP server that acts as an intermediary between AI agents and Git repositories.

> **Threat model: trusted LAN only.** The broker is designed for a trusted
> local network (e.g. a home lab, a corporate LAN segment) with one client at
> a time. It is **not** intended for exposure to untrusted networks or the
> public internet. Capability URLs on the data plane are bearer credentials —
> on plain HTTP they are sniffable on the wire. For anything beyond a trusted
> LAN, terminate TLS at a reverse proxy (see
> [docs/reverse-proxy.md](docs/reverse-proxy.md)) and never log full
> capability URLs.

The broker runs on a hardened host and holds the credentials (`~/.ssh`,
`gh`/`glab` auth). Agent clients get zero credentials: they talk MCP over
Streamable HTTP with a per-token bearer credential, and the broker exposes
only the operator-placed clones on disk, filtered per token + ACL.

All git operations run through hardened subprocess executors. Repos may
use sha1 or sha256 object formats (`git init --object-format=sha256`,
git ≥ 2.29) — shas are treated as opaque strings everywhere. Bulk data —
patches, file contents, full diffs, tree archives — never flows through tool
calls in either direction: tools carry metadata only and hand out single-use,
short-lived capability URLs on a companion data plane, so the model's context
stays small. The capability URL is the sole credential for those transfers
(no bearer header needed), so connector-managed clients that never expose
the token to the agent can still stream them (see
[docs/client-harness.md](docs/client-harness.md) for the
client contract; the agent skill in
[`skills/git-broker-client`](skills/git-broker-client/SKILL.md) ships the
`put`/`get` transfer tool, and
[`docs/reference-harness.py`](docs/reference-harness.py) is an operator
validation loop). See
[docs/known-limitations.md](docs/known-limitations.md) for the deliberate
limits.

## Build

Requires [Go](https://go.dev/dl/) 1.27+.

```sh
go build ./cmd/git-broker-mcp
# or: go build -o git-broker-mcp.exe ./cmd/git-broker-mcp   (Windows)
```

## Getting started

### 1. Provision the broker HOME: `git-broker-mcp init`

```sh
git-broker-mcp init            # guided terminal wizard
git-broker-mcp init --no-input # scripting: structure only + printed instructions
```

Git subprocesses run with an **isolated, broker-owned `HOME`** — they
deliberately cannot see your real home directory (see
[Configuration](#configuration) for why a separate folder). `init` creates
the config directory and the broker HOME with verified permissions
(`0700`/`0600` on POSIX) and walks you through:

- the **git identity** (`[user] name`/`email` in the broker HOME's
  `.gitconfig` — the config editor prefills `host_identity` from it in
  step 2),
- **per-host SSH keys** (`ssh-keygen -t ed25519`, per-host filenames,
  `.ssh/config` Host blocks) and **known_hosts** (manual-first: verify
  host-key fingerprints out of band; `ssh-keyscan` automation is an
  explicit opt-in — default No interactively, `--keyscan <host>` in
  `--no-input` mode — with a TOFU warning and fingerprint display; see
  [docs/configuration.md](docs/configuration.md#manually-provisioning-ssh-known_hosts)),
- the **HTTPS credential structure** (`credential.helper store` plus an
  empty `0600 .git-credentials`; tokens themselves are entered manually —
  init never asks for secrets).

It is **idempotent and never clobbers**: re-runs detect existing files and
keys and only add what is missing. Default locations (override with
`--home-dir`, mirroring `git.home_dir`; `--config-file` derives the config
directory):

| OS | Default broker HOME |
|---|---|
| Windows | `%APPDATA%\git-broker-mcp\home` |
| macOS | `~/Library/Application Support/git-broker-mcp/home` |
| Linux | `~/.config/git-broker-mcp/home` (or `$XDG_CONFIG_HOME/git-broker-mcp/home`) |

`init` never writes `config.json` (the config editor owns that) and prints a
pointer to [docs/reverse-proxy.md](docs/reverse-proxy.md) for operators
exposing the broker beyond localhost. Prefer to provision by hand, use a
custom `git.home_dir`, or run on an air-gapped host? See
[Appendix: manual broker HOME provisioning](#appendix-manual-broker-home-provisioning).

Without provisioned credentials, fetches of authentication-requiring remotes
fail closed (askpass exits 1, ssh `BatchMode`) rather than prompting or
leaking the server's environment.

Note: this provisioning applies to **git** only. The `gh`/`glab` CLIs used by
the PR/MR tools inherit the host user's own CLI auth by default (override
with `forge.gh_config_dir` / `forge.glab_config_dir`).

### 2. Create the config: `git-broker-mcp config`

```sh
git-broker-mcp config            # one-shot browser editor; creates the file on save
git-broker-mcp config --config-file /path/to/config.json --no-browser
```

`serve` refuses to start without a config file. The editor binds `127.0.0.1`
on an ephemeral port, auto-opens your browser, and exits after you save. For
a **new** config it prefills `host_identity` from the broker HOME's
`.gitconfig` (step 1); existing configs are loaded as-is. The config file
defaults to a platform-native location in your user profile:

| OS | Default config path |
|---|---|
| Windows | `%APPDATA%\git-broker-mcp\config.json` |
| macOS | `~/Library/Application Support/git-broker-mcp/config.json` |
| Linux | `~/.config/git-broker-mcp/config.json` |

See [Configuration](#configuration) below for the file format and
[docs/configuration.md](docs/configuration.md) for the full field reference.

**On a headless host?** (no display for a local browser — e.g. a VM) reach
the editor through an SSH local port-forward instead:

1. In your SSH session on the host, run `git-broker-mcp config --no-browser`
   and note the printed URL (`http://127.0.0.1:<port>/<token>/`).
2. From your workstation, run `ssh -L <port>:127.0.0.1:<port> <user>@<host>`
   (the same port locally, so the printed URL works unchanged) and open that
   URL in your local browser.

The editor only ever listens on loopback — the SSH tunnel extends reach and
inherits SSH's authentication. It exits after save, ~5 minutes idle, or
Ctrl-C, so keep the session open while editing. The native folder picker
needs a display on the host; on a headless host, type or paste the path into
the editor's path input instead. Hand-editing `config.json` over SSH also
works: `serve` validates the file at startup and lists every problem.

### 3. Run the broker: `git-broker-mcp serve`

```sh
git-broker-mcp serve             # or just: git-broker-mcp   (serve is the default)
git-broker-mcp serve --config-file /path/to/config.json
```

On POSIX the config file must be mode `0600` (the broker refuses to start
otherwise: `chmod 600 config.json`). On Windows the user-profile location
above keeps it out of other users' reach. If you skipped step 1, the first
start creates an empty broker-owned `HOME` (mode `0700`) — run
`git-broker-mcp init` (or provision manually per the appendix below) and
restart.

### 4. Connect a client/agent

Point your MCP client at the broker's Streamable HTTP endpoint
(`http://<host>:8765/mcp` by default) with the token's bearer secret. Example
project-level client config (`.mcp.json` / `mcpServers` format):

```json
{
  "mcpServers": {
    "git-broker-mcp": {
      "type": "http",
      "url": "http://127.0.0.1:8765/mcp",
      "headers": {
        "Authorization": "Bearer ${GIT_BROKER_SECRET}"
      }
    }
  }
}
```

The `git-broker-mcp` key is an arbitrary alias — rename it to whatever your
client displays (e.g. a shorter `git-broker`). Clients that prefix tool names
with the server key (e.g. `mcp__git-broker-mcp__list_repos`) carry that prefix
in every tool definition, so a shorter alias keeps the agent's context
smaller; the full name matches the binary, repo, and Go module name, which
helps discovery.

Set `GIT_BROKER_SECRET` in the client's environment to the token's `secret`
from the config (many clients expand `${VAR}` in headers; otherwise paste the
secret directly). The agent then calls `list_repos` to see its authorized
repos. Every request is appended to the JSONL audit log.

When clients reach the broker at a different address than `server.listen`
(NAT, reverse proxy, wildcard listen), set `server.public_url` (e.g.
`"http://192.168.56.1:8765"`): the single-use upload/download capability URLs
handed to clients are built from it.

**Note:** the example above uses plain HTTP — fine on a trusted LAN. For
anything beyond that, see [docs/reverse-proxy.md](docs/reverse-proxy.md) to
terminate TLS at a reverse proxy.

### 5. Install the agent skill

```sh
npx skills add giovdk21/git-broker-mcp
```

This installs the [`git-broker-client`](skills/git-broker-client/SKILL.md)
skill (agentskills.io format) into your agent's skills directory. The skill
teaches the agent the client contract: on the first git operation in a
project it asks once whether to enable the broker for that project; on yes it
calls `link_repo` and writes `.git-broker-mcp.local.json` (per-user link
state — suggest gitignoring it), on no it records the opt-out. Bulk transfers
(patches, file contents) go through the skill's bundled
`scripts/harness.py` `put`/`get` tool (stdlib-only Python, Windows/macOS/Linux).

### 6. Optional: validate your setup

[`docs/reference-harness.py`](docs/reference-harness.py) is a stdlib-only
Python smoke test that runs the full client loop against your running broker
(verify → format-patch → `apply_commits` metadata call → streamed upload →
retry → verify → pull), so you can confirm auth, the broker HOME
provisioning, and the data plane all work before handing the broker to an
agent. It is also the fastest way to debug broker errors later: if the loop
passes, your setup is fine and the problem is in how a client drives the
tools.

**Run it against a disposable repo or a throwaway branch, never a real
project branch** — the loop applies commits to the host branch and creates a
local demo commit. It needs a commit-tier token (`read+commit` or higher) and a client clone whose
content matches the host branch tip:

```sh
# create a throwaway branch on the host first (e.g. via the broker's
# create_branch tool or git directly in the host clone), then:
python docs/reference-harness.py --url http://127.0.0.1:8765 \
    --secret <writer-token-secret> --repo org/app \
    --workdir /path/to/client-clone --branch harness-smoke
# afterwards, delete the harness-smoke branch on the host
```

Pass `--base <sha-or-ref>` to replay an existing commit range `<base>..HEAD`
instead of creating a demo commit. Most users can skip this step — it is
meant for initial-setup confidence and troubleshooting.

### Appendix: manual broker HOME provisioning

The alternative to `git-broker-mcp init` — for custom `git.home_dir` setups,
air-gapped hosts, or operators who prefer the explicit path. Create the
broker HOME yourself (default locations in step 1's table; the broker
auto-creates it mode `0700` on first start if missing, but empty) and put
what your setup needs inside:

- **`.gitconfig`** (mode `0600`) — with `[user] name` / `email` (the config
  editor prefills `host_identity` from these in step 2) and, for HTTPS
  remotes, a `credential` helper (e.g. `credential.helper store` plus a
  `.git-credentials` file, mode `0600`, with
  `https://<user>:<token>@<host>` lines).
- **`.ssh/`** (mode `0700`) — for SSH remotes: your key(s), `config` Host
  blocks (`IdentityFile` + `IdentitiesOnly yes` per host), and `known_hosts`.
  Provision `known_hosts` **manually with out-of-band fingerprint
  verification** — get the forge's published host-key fingerprint over a
  channel you already trust, add the key
  (`ssh-keyscan <host> >> <broker-home>/.ssh/known_hosts` or copy a verified
  entry), then compare `ssh-keygen -lf` output against that fingerprint
  before first use. `ssh-keyscan` alone is trust-on-first-use: a
  man-in-the-middle on first contact becomes trusted permanently. Without
  `known_hosts` every SSH remote fails closed under `BatchMode=yes`. Full
  procedure: [docs/configuration.md](docs/configuration.md#manually-provisioning-ssh-known_hosts).

Skip the credential parts if your remotes need no authentication (local
paths, public HTTPS reads) — the identity prefill then falls back to a
placeholder you can edit in the editor. Optional: set `git.home_dir` in the
config to point at a directory you control instead (must be an absolute
path). `init` targets the default home, so a custom `git.home_dir` is
provisioned manually per this appendix.

## Configuration

The config file is JSON. Minimal example:

```json
{
  "server": { "listen": "127.0.0.1:8765", "endpoint": "/mcp" },
  "scan": { "roots": ["C:/code"], "max_depth": 3 },
  "host_identity": { "name": "Host Broker", "email": "broker@host.local" },
  "tokens": {
    "my-agent": {
      "secret": "<random, at least 16 chars>",
      "repos": { "org/app": "read" }
    }
  },
  "audit": { "path": "C:/Users/me/broker-audit.jsonl" }
}
```

Repo identity (`org/app`) and forge (github/gitlab/none) are derived from each
clone's `origin` URL. The full field reference — every field with its default,
including the optional `git.*` and `forge.*` tuning sections — lives in
[docs/configuration.md](docs/configuration.md). The config editor manages
every field except `forge_overrides` and `forge.*_config_dir`, which it
preserves untouched.

### Config editor (`git-broker-mcp config`)

A one-shot local web editor — no resident admin server, no auth system:

- Binds `127.0.0.1` on an ephemeral port with a random unguessable URL path
  token, auto-opens your browser (`--no-browser` prints the URL instead), and
  exits after you save, after ~5 minutes idle, or on Ctrl-C (without saving).
- **Scan roots:** "Add folder…" opens the *native* folder dialog from the
  broker process itself (browsers cannot reveal absolute paths to a page) —
  or type/paste a path. Roots are scanned server-side with the same rules as
  `serve`, so discovered repos, IDs, and forge badges match exactly.
- **Tokens:** add/rename/remove client tokens; secrets are generated
  automatically, displayed masked, and revealing one is recorded in the audit
  log. Per-token push rules (allow/deny globs) live in each
  token's collapsible section.
- **Repositories & access:** per-repo read/write/merge checkboxes per token
  (write implies read, merge implies write+read), a bulk setter, and
  expand/collapse-all. New repos start with **no access** (fail closed).
- **Advanced** (collapsed): `server.*`, `host_identity`, `audit.path`,
  `scan.max_depth`/`exclude`, and the `git.*`/`forge.*` tuning fields.
- **Save** validates, writes atomically (temp file → mode `0600` → rename),
  appends a `config_save` event to the audit log, prints
  "saved, restart the broker to apply", and exits. Hot-reload is deliberately
  not a thing: restart `serve` to apply.

All git commands run with direct argv (never a shell), an isolated whitelist
environment (broker-owned `HOME`, `GIT_TERMINAL_PROMPT=0`, askpass disabled,
ssh `BatchMode`), per-command timeouts that kill the whole process tree, and a
per-repo mutex. `fetch` is rate-limited per repo; throttled calls return
cached state.

The merge-tier forge CLIs (`gh` for GitHub repos, `glab` for GitLab repos —
routed host-side from each clone's origin) are **auto-discovered** from
`PATH` at startup and advertised per repo in `list_repos` (`forge_cli` +
`forge_cli_available`). They run with the same hardening as git, plus prompt
suppression and the origin host (`GH_HOST` / `GITLAB_HOST`); auth is inherited
from the host CLIs' standard config dirs (override with
`forge.gh_config_dir` / `forge.glab_config_dir`). See
[docs/configuration.md](docs/configuration.md) for the tuning fields.

**The broker-owned HOME — why a separate folder.** Git subprocesses run with
an isolated, broker-owned `HOME` (default: a `home/` sibling of `config.json`,
provisioned by `git-broker-mcp init` in *Getting started* step 1 — or
manually per the appendix; override with `git.home_dir`).
Keeping it separate from your real home directory buys:

- **No credential leakage** — subprocesses cannot see your real `~/.ssh`,
  `~/.gitconfig`, or any other home-directory secrets, only what you
  deliberately provision into the broker HOME.
- **Fail-closed auth** — a no-op askpass (exits 1), `ssh -oBatchMode=yes`,
  and `GIT_TERMINAL_PROMPT=0` mean git never prompts and never blocks;
  missing credentials fail with an error instead of hanging or leaking the
  server's environment.
- **No hooks ever run** — mutating commands point `core.hooksPath` at an
  empty `no-hooks/` directory, so hooks from your gitconfig or a clone never
  execute inside broker-driven operations.
- **Whitelist environment only** — children get `PATH`, the broker `HOME`,
  `LC_ALL=C`, and non-interactive git settings, never the server's full
  environment.
- **One deliberate place for identity + credentials** — the broker HOME's
  `.gitconfig` supplies both the `host_identity` prefill (new configs) and
  HTTPS credentials; `.ssh/` supplies SSH keys. Host-side commits are
  authored under `host_identity`.

Without provisioned credentials, fetches of authentication-requiring remotes
fail closed rather than prompting.

## Audit log

Append-only JSONL, one event per line, mode `0600`. Every tool call records:
`ts` (UTC), `token` (the token ID), `repo`, `tool`, `status`
(`ok`/`error`/`denied`), `author` (host identity), `params` (operation-
specific, e.g. branch, base_sha), and `error` on failure. Data-plane events
(`dp_upload`/`dp_download`) record digests and sizes only — never content,
never full capability URLs (prefix only). Config-editor events:
`config_save` (change summary: tokens added/removed, grant counts, roots —
never secrets) and `config_secret_reveal` (which token's secret was shown).
stderr from subprocesses is URL-redacted before it reaches clients or the
log. Backup refs created before a bootstrap live at
`refs/heads/backup/pre-bootstrap-<RFC3339 timestamp with dashes>` — real
named refs, never a detached HEAD.

## Known limitations

See [docs/known-limitations.md](docs/known-limitations.md). Short version:
one client per broker (no cross-client lockfile yet); no `stash`/`reset
--hard`/`rebase` tools by design; downstream sync is patch-based; no
force-push (the broker never rewrites published history); a stateful MCP
session stays bound to the token that created it; forge CLI availability is
a startup snapshot; binary files are capped at 100 MiB per file (Git LFS is
not supported).

## Develop

```sh
go test ./...           # full suite: unit + parser fixtures + offline real-git integration/e2e
go test -short ./...    # quick local run: skips real-git integration tests
go vet ./...            # CI gates on gofmt, vet, tests, build (see .github/workflows)
```

The real-git tests are fully offline — remotes are local bare repos in temp
dirs, so no test ever contacts a network or live forge. CI runs the full suite
on every push across all three OSes.

CI also runs a dependency age gate (`cmd/dep-age-gate`): any module released
less than 14 days ago fails the build — the Go equivalent of pnpm's
`minimumReleaseAge`, guarding against freshly published compromised releases.
Run it locally with `go run ./cmd/dep-age-gate`.

Releases are cut with GoReleaser (`.goreleaser.yaml`): tag `v0.1.0-rc.1` for a
pre-release, `v0.1.0` for stable.
