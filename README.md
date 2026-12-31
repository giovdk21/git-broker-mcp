# git-broker-mcp

Give AI agents controlled access to Git repositories without sharing your Git credentials.

AI coding agents need to read, commit, and push code — but handing one your
SSH keys or GitHub/GitLab token means trusting it with everything those
credentials can reach, on every repository, indefinitely. git-broker-mcp puts a
broker between the agent and your Git host: it runs on a machine you control,
holds the credentials there, and lets each agent reach only the repositories
and operations you explicitly grant.

It is built for operators who run agents on a trusted network such as a
home lab, and want agents to do real Git work while the credentials, the
enforcement, and the audit trail stay on the host.

> **Threat model: trusted LAN only.** The broker is designed for a trusted
> local network. Several clients and tokens can share one broker — plan for
> one agent per repo at a time, with each token determining permissions only.
> It is **not** intended for exposure to untrusted networks or the public
> internet.
> Capability URLs on the data plane are bearer credentials — on plain HTTP
> they are sniffable on the wire. For anything beyond a trusted LAN, terminate
> TLS at a reverse proxy (see
> [docs/reverse-proxy.md](docs/reverse-proxy.md)) and never log full
> capability URLs.

## What you can do with it

- Let an AI coding agent work on an approved repository without ever holding
  SSH keys or GitHub/GitLab credentials — the broker spends them on the
  agent's behalf, on the host.
- Set up access once at the broker level (operator-placed clones + credentials
  on the host), then fine-tune per agent: each agent gets its own token with
  only the access it needs — a trusted one may push, a less-trusted one only
  commits on the host clone.
- Restrict pushes to approved branches — `main`/`master` are protected by
  default, refined by per-token allow/deny globs. Pushes are fast-forward
  only; the broker never rewrites published history.
- Keep patches, diffs, and file contents out of the model's context: bulk data
  moves over single-use, short-lived capability URLs that the client harness
  fetches, so tool calls carry metadata only.
- Record every agent Git operation in an append-only audit log on the host
  (`serve` refuses to start without a writable log; a mid-run write failure
  goes to stderr without interrupting the operation).

> **Token secrets are scoped to one token each.** The broker authenticates
> each secret as exactly one token, so a leaked secret grants only that token's
> repositories and tier — never another token's. When configured as
> recommended, it only works inside your own LAN, and you can replace it in
> one click from the config editor.

**The access model** — per-token tiers on `test-repo` and `test-repo-2`: agent-readonly gets read, agent-trusted gets read+commit (click for the full matrix):

<a href="docs/media/config_repos.jpg"><img src="docs/media/config_repos_cropped.png" alt="Config editor: per-token tiers on test-repo and test-repo-2 — agent-readonly has read, agent-trusted has read+commit" width="640"/></a>

**The model enforced** — a push denied on `test-repo-2`: read+commit tier, no origin remote (click for full size):

<a href="docs/media/follow_up_commit_and_push_attempt.jpg"><img src="docs/media/follow_up_commit_and_push_attempt.jpg" alt="Agent session: push denied on test-repo-2 — read+commit tier and no origin remote" width="640"/></a>

<details>
<summary><strong>More screenshots</strong> — the tokens view, the full access matrix, the linking prompt, and a verified commit (click to expand)</summary>

**Config editor — tokens and the full access matrix:**

![Config editor: tokens with masked secrets and push rules](docs/media/config_tokens.jpg)

![Config editor: full repositories and access matrix with forge badges](docs/media/config_repos.jpg)

**Agent session — linking and a verified commit:**

![Agent skill: one-time consent prompt to link a project to a broker repo](docs/media/repo_linking.jpg)

![Agent session: commit replayed to the broker host with tree-hash verification](docs/media/first_commit.jpg)

</details>

## Getting started

Requires [Go](https://go.dev/dl/) 1.27+ and **git ≥ 2.38** (the broker
refuses to start on older git — startup version check; see
[provisioning](docs/provisioning.md)).

```sh
go build ./cmd/git-broker-mcp
# or: go build -o git-broker-mcp.exe ./cmd/git-broker-mcp   (Windows)
```

### Before you begin: install the agent skill (client side)

On the machine where your AI agent runs, install the
[`git-broker-client`](skills/git-broker-client/SKILL.md) skill **before**
connecting the agent to the broker:

```sh
npx skills add giovdk21/git-broker-mcp
```

Without this skill the agent can see the broker's MCP tools but won't know
the client contract — the one-time linking consent, the
`.git-broker-mcp.local.json` link file, or how to fetch bulk data (patches,
file contents) through the skill's bundled `scripts/harness.py` instead of
inlining them into its context. The skill needs to be installed on the
client side; the broker host steps below are independent.

> Security scanners may flag agent skills that handle credentials or run
> local scripts — review the skill source before installing.

### 1. Provision the broker HOME: `git-broker-mcp init`

```sh
git-broker-mcp init            # guided terminal wizard
git-broker-mcp init --no-input # scripting: structure only + printed instructions
```

**New PC or VM?** The full provisioning runbook — what the forge-hosts prompt
means, which tokens to create on GitHub/GitLab (with scopes), SSH + HTTPS setup,
and how to clone your repos into a scan root — lives in
[docs/provisioning.md](docs/provisioning.md). Use it as a reference alongside
`init`, whether you run the wizard or provision by hand.

Git subprocesses run with an **isolated, broker-owned `HOME`** — they
deliberately cannot see your real home directory (see
[How it works](#how-it-works)). `init` creates the config directory and the
broker HOME with verified permissions (`0700`/`0600` on POSIX) and walks you
through the git identity, per-host SSH keys, `known_hosts` (manual-first:
verify host-key fingerprints out of band; `ssh-keyscan` automation is an
explicit opt-in — see
[docs/configuration.md](docs/configuration.md#manually-provisioning-ssh-known_hosts)),
and the HTTPS credential structure. It is **idempotent and never clobbers**,
and it never asks for secrets — tokens are entered manually. Default locations
(override with `--home-dir`):

| OS | Default broker HOME |
|---|---|
| Windows | `%APPDATA%\git-broker-mcp\home` |
| macOS | `~/Library/Application Support/git-broker-mcp/home` |
| Linux | `~/.config/git-broker-mcp/home` (or `$XDG_CONFIG_HOME/git-broker-mcp/home`) |

`init` never writes `config.json` (the config editor owns that). Without
provisioned credentials, fetches of authentication-requiring remotes fail
closed rather than prompting or leaking the server's environment.

Note: this provisioning applies to **git** only. The `gh`/`glab` CLIs used by
the PR/MR tools inherit the host user's own CLI auth by default (override with
`forge.gh_config_dir` / `forge.glab_config_dir`).

Prefer to provision by hand, use a custom `git.home_dir`, or run on an
air-gapped host? See the
[appendix](#appendix-manual-broker-home-provisioning).

**Before step 2:** test the broker credentials and clone your repos into a
folder you designate as a scan root — one folder (e.g. `~/repos`) or per forge
(e.g. `~/repos/github`, `~/repos/gitlab`). The config editor scans existing
clones under the roots you pick; it does not clone anything itself. Quick check
that the broker can read a remote (must list refs without prompting):
`HOME=<broker-home> git ls-remote <remote-url>`. Clone methods — as yourself
via `gh repo clone` / `glab repo clone`, or as the broker — are in
[docs/provisioning.md](docs/provisioning.md#cloning-repos-into-a-scan-root).

### 2. Create the config: `git-broker-mcp config`

```sh
git-broker-mcp config            # one-shot browser editor; creates the file on save
git-broker-mcp config --config-file /path/to/config.json --no-browser
git-broker-mcp config --no-browser --port 8877  # fixed loopback port for SSH forwarding
```

`serve` refuses to start without a config file. The editor binds `127.0.0.1`
on an ephemeral port by default (`--port <n>` selects a fixed loopback port),
auto-opens your browser, and exits after you save. For a
**new** config it prefills `host_identity` from the broker HOME's `.gitconfig`
(step 1). The config file defaults to a platform-native location in your user
profile:

| OS | Default config path |
|---|---|
| Windows | `%APPDATA%\git-broker-mcp\config.json` |
| macOS | `~/Library/Application Support/git-broker-mcp/config.json` |
| Linux | `~/.config/git-broker-mcp/config.json` |

**On a headless host?** (no display for a local browser — e.g. a VM) choose a
fixed port such as `8877`. From your workstation, start
`ssh -N -L 8877:127.0.0.1:8877 <user>@<host>` (no remote shell — tunnel
only), then on the host run
`git-broker-mcp config --no-browser --port 8877` and open the printed URL in
your local browser. The tunnel command can be reused across editor runs;
the random URL path token still changes every run, so copy the full printed
URL each time. Without `--port`, the editor chooses an ephemeral port and you
use that printed port in `ssh -N -L <port>:127.0.0.1:<port> <user>@<host>`.
The editor only ever listens on loopback — the SSH tunnel extends reach and
inherits SSH's authentication. The native folder picker needs a display on
the host; on a headless host, type or paste the path into the editor's path
input instead. Hand-editing `config.json` over SSH also works: `serve`
validates the file at startup and lists every problem.

See [Configuration](#configuration) below for the file format and
[docs/configuration.md](docs/configuration.md) for the full field reference.

### 3. Run the broker: `git-broker-mcp serve`

```sh
git-broker-mcp serve             # or just: git-broker-mcp   (serve is the default)
git-broker-mcp serve --config-file /path/to/config.json
```

On POSIX the config file must be mode `0600` (the broker refuses to start
otherwise: `chmod 600 config.json`). On Windows the user-profile location
above keeps it out of other users' reach. If you skipped step 1, the first
start creates an empty broker-owned `HOME` (mode `0700`) — run
`git-broker-mcp init` (or provision manually per the appendix) and restart.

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

The `git-broker-mcp` key is an arbitrary alias — clients that prefix tool names
with the server key carry that prefix in every tool definition, so a shorter
alias (e.g. `git-broker`) keeps the agent's context smaller. Set
`GIT_BROKER_SECRET` in the client's environment to the token's `secret` from
the config (many clients expand `${VAR}` in headers; otherwise paste the
secret directly). The agent then calls `list_repos` to see its authorized
repos.

When clients reach the broker at a different address than `server.listen`
(NAT, reverse proxy, wildcard listen), set `server.public_url` (e.g.
`"http://192.168.56.1:8765"`): the single-use upload/download capability URLs
handed to clients are built from it.

**Note:** the example above uses plain HTTP — fine on a trusted LAN. For
anything beyond that, see [docs/reverse-proxy.md](docs/reverse-proxy.md) to
terminate TLS at a reverse proxy.

### 5. Verify provisioning: ask your agent to run `doctor`

The broker exposes a `doctor` MCP tool that returns a fixed set of
aggregated pass/fail/skip lines about your provisioning: broker HOME
permissions, SSH `known_hosts`, origin connectivity per mechanism
(https/ssh/local), `gh`/`glab` auth, and an optional check of your linked
repo. The line count never changes with your repos; connectivity lines
aggregate over the repos the token can read — `fail` means at least one
failed, without naming which (the per-repo detail is recorded in the
broker's audit log on the host if you need to find it). Lines marked
`needed: false` are fine to fail when you don't use that capability; two
lines are filled in by the agent itself (skill active, project linked).
Paste this to your agent:

> Run the broker's `doctor` tool, fill in the two agent-reported lines (is
> the git-broker-client skill active in this client — not installed or
> disabled counts as no? is this project linked and enabled via
> .git-broker-mcp.local.json?), and show me the completed checklist —
> anything that failed and what to fix. If a connectivity line failed and
> you need to know which repo caused it, check the broker's audit log on
> the host.

### 6. Optional: deeper end-to-end smoke test

[`docs/reference-harness.py`](docs/reference-harness.py) is a stdlib-only
Python smoke test that runs the full client loop against your running broker
(verify → format-patch → `apply_commits` metadata call → streamed upload →
retry → verify → pull), so you can confirm auth, the broker HOME provisioning,
and the data plane all work before handing the broker to an agent. It is also
the fastest way to debug broker errors later: if the loop passes, your setup
is fine and the problem is in how a client drives the tools.

**Run it against a disposable repo or a throwaway branch, never a real
project branch** — the loop applies commits to the host branch and creates a
local demo commit. It needs a commit-tier token (`read+commit` or higher) and
a client clone whose content matches the host branch tip:

```sh
# create a throwaway branch on the host first, then:
python docs/reference-harness.py --url http://127.0.0.1:8765 \
    --secret <writer-token-secret> --repo github.com/org/app \
    --workdir /path/to/client-clone --branch harness-smoke
# afterwards, delete the harness-smoke branch on the host
```

Pass `--base <sha-or-ref>` to replay an existing commit range `<base>..HEAD`
instead of creating a demo commit. Most users can skip this step — it is meant
for initial-setup confidence and troubleshooting. The full client contract
lives in [docs/client-harness.md](docs/client-harness.md). The script is
example code — a starting point you can adapt for your own checks, not the
supported client; the supported client path is the git-broker-client skill
and its `harness.py` script.

## How it works

```mermaid
flowchart LR
    subgraph Client["Agent / MCP client"]
        A["agent<br/>holds only a per-token bearer secret<br/>no git credentials"]
    end

    subgraph Host["host machine"]
        subgraph Broker["git-broker-mcp serve"]
            MCP["MCP endpoint<br/>127.0.0.1:8765/mcp<br/>Streamable HTTP"]
            ACL["authn + ACL<br/>per token, per repo<br/>tiers: read / commit / push / merge<br/>deny-by-default"]
            EX["hardened git executor<br/>direct argv, whitelist env<br/>no prompts, no hooks"]
            FC["forge CLIs (merge tier)<br/>gh / glab, host CLI auth"]
        end

        subgraph Home["broker HOME (0700, isolated)"]
            GC[".gitconfig<br/>identity + credential helper"]
            CR[".git-credentials (0600)<br/>HTTPS tokens, per host"]
            SH[".ssh/ (0700)<br/>keys, config, known_hosts"]
        end

        RP["local clones<br/>under scan roots"]
        AU["audit.jsonl (0600)"]
    end

    FO["origin forge<br/>GitHub / GitLab"]

    A ==>|"tool call + bearer token"| MCP
    MCP --> ACL
    ACL ==>|"tier allows"| EX
    EX ==>|"runs with HOME = broker HOME"| Home
    EX --> RP
    RP ==>|"fetch / push, creds from broker HOME"| FO
    ACL -->|"merge tier"| FC
    FC ==>|"PR / MR lifecycle"| FO
    EX -.->|"every tool call"| AU
    MCP -.->|"bulk data: single-use capability URL<br/>data plane, sha256-verified"| A
```

*The agent never holds git credentials — all of them live in the broker HOME
on the host. The bullets below detail each arrow.*

- **Credentials stay on the host.** Git subprocesses run with direct argv
  (never a shell) and per-command timeouts, under the isolated, broker-owned
  `HOME` from step 1: they cannot see your real `~/.ssh` or
  `~/.gitconfig`, never prompt (askpass disabled, ssh `BatchMode`,
  `GIT_TERMINAL_PROMPT=0`), and never run hooks (mutating commands point
  `core.hooksPath` at an empty directory). Children get a whitelist
  environment only — never the server's full environment. Agents hold no Git
  credentials, just a per-token bearer secret for the MCP endpoint.
- **Access is per token, per repository, in four tiers:** `read` <
  `read+commit` < `read+commit+push` < `read+commit+push+merge` — read-only →
  mutate the host clone (commits, branches, checkout) → spend host credentials
  against origin (`push`) → PR/MR lifecycle on origin. Access is
  deny-by-default: a token can only reach the repositories listed in its
  config entry.
- **Bulk data bypasses the model's context.** Tool calls carry metadata only
  (shas, tree hashes, sizes, digests, file lists). When content is genuinely
  needed, the result carries a single-use, short-lived **capability URL** on a
  companion data plane; the client harness streams the bytes and verifies
  sha256 and size. The capability URL is the sole credential for those
  transfers — treat it like a password. See
  [docs/client-harness.md](docs/client-harness.md) for the client contract.
- **Host and client histories differ by design.** Host-side commits are
  re-authored under the repo's author identity — repo-local
  `user.name`/`user.email` when set (e.g. via `set_repo_identity`), otherwise
  the config `host_identity` fallback — with fresh timestamps, so client and host
  shas never match; equality is verified at the tree level. The broker never
  rewrites published history — there is no force-push (unpushed local commits
  can be re-identified plan-first via `rewrite_unpushed_identity`). The reasoning behind
  these and the other design decisions is recorded in
  [docs/adr/](docs/adr/).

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
      "repos": { "github.com/org/app": "read" }
    }
  },
  "audit": { "path": "C:/Users/me/broker-audit.jsonl" }
}
```

Repo identity (`host/slug`, e.g. `github.com/org/app`; `no-remote/<path>` —
the root folder's name for a repo sitting directly at a scan root — for repos
without a parseable origin) and forge (github/gitlab/none) are derived
from each clone's `origin` URL. The full field reference — every field with
its default,
including the optional `git.*` and `forge.*` tuning sections — lives in
[docs/configuration.md](docs/configuration.md). The config editor manages
every field except `forge_overrides` and `forge.*_config_dir`, which it
preserves untouched.

### Config editor (`git-broker-mcp config`)

A one-shot local web editor — no resident admin server, no auth system. It
binds `127.0.0.1` on an ephemeral port by default (`--port <n>` selects a
fixed loopback port) with a random unguessable URL path token, auto-opens your
browser (`--no-browser` prints the URL instead), and exits after you save,
after ~10 minutes idle (the page shows a live countdown with an Extend button),
or on Ctrl-C (without saving). It
manages scan roots, tokens (secrets are generated automatically, displayed
masked, and revealing one is recorded in the audit log), per-repo access tiers
per token, per-token push rules, and the advanced `server.*` / `git.*` /
`forge.*` fields. **Save** validates, writes atomically (temp file → mode
`0600` → rename), appends a `config_save` event to the audit log, prints
"saved, restart the broker to apply", and exits. Hot-reload is deliberately
not a thing: restart `serve` to apply.

Existing tokens have a **rotate** button. It asks for confirmation and stages
a new secret locally; reveal and copy that secret **before** saving, then save
and restart the broker. On a headless host, rotate directly from the terminal:

```sh
git-broker-mcp rotate-token --config-file /path/to/config.json <token-id>
```

The command requires an existing config and an exact token ID, asks for
confirmation, and prints the new secret only after the atomic save succeeds.
In both flows the old secret remains valid until the broker restarts; update
clients afterward. See [Rotating a token secret](docs/configuration.md#rotating-a-token-secret).

The merge-tier forge CLIs (`gh` for GitHub repos, `glab` for GitLab repos —
routed host-side from each clone's origin) are **auto-discovered** from `PATH`
at startup and advertised per repo in `list_repos` (`forge_cli` +
`forge_cli_available`). They run with the same hardening as git, plus prompt
suppression and the origin host (`GH_HOST` / `GITLAB_HOST`); auth is inherited
from the host CLIs' standard config dirs (override with `forge.gh_config_dir`
/ `forge.glab_config_dir`). Availability is a startup snapshot — installing a
CLI while the broker runs requires a restart before `list_repos` advertises
it. See [docs/configuration.md](docs/configuration.md) for the tuning fields.

## Audit log

Append-only JSONL, one event per line, mode `0600`. `serve` refuses to start
if the log cannot be opened; a write failure mid-run is reported on stderr
and does not interrupt the operation. Every tool call records:
`ts` (UTC), `token` (the token ID), `repo`, `tool`, `status`
(`ok`/`error`/`denied`), `author` (host identity), `params` (operation-
specific, e.g. branch, base_sha), and `error` on failure. Data-plane events
(`dp_upload`/`dp_download`) record digests and sizes only — never content,
never full capability URLs (prefix only). Config events: `config_save`
(change summary: tokens added/removed, grant counts, roots — never secrets),
`config_secret_reveal` (which token's secret was shown), and
`config_token_rotate` (which token ID was rotated — never the old or new
secret). stderr from subprocesses is URL-redacted before it reaches clients or
the log.

## Known limitations

See [docs/known-limitations.md](docs/known-limitations.md) for the full list
with rationale. Short version:

- **One agent per repo at a time** — several clients and tokens can share a
  broker concurrently; the per-repo mutex serializes individual operations, so
  concurrent requests cannot corrupt a repo, but workflows on the same repo are
  not coordinated across clients. Plan for different agents to work on
  different repos; a token determines permissions only.
- No `stash`/`reset --hard`/`rebase` tools by design; **no force-push, ever** —
  the broker never rewrites published history (`rewrite_unpushed_identity`
  re-identifies unpushed local commits only, plan-first, with a backup ref).
- **Commit signing is not supported** — the broker pins `commit.gpgsign=false`
  and holds no signing key, so repos that require signed commits reject broker
  pushes. See [docs/known-limitations.md](docs/known-limitations.md).
- Downstream sync (host → client) is patch-based.
- **`fetch` prunes stale remote-tracking refs by default** (opt out per call
  with `prune: false` or via `git.fetch_prune`); after a forge-side merge,
  sync with `fetch` → `sync_branch` → `pull` — `pull` diffs the local branch
  tip and reports `behind` when it lags its upstream tracking ref — then
  `delete_local_branch` cleans up the merged local branch (guarded,
  reflog-recoverable).
- No hot-reload: config changes require restarting `serve`.
- MCP sessions idle-expire after 4 hours, and a session ID is valid only with
  its creating token — both answer 404 and the client must re-initialize (some
  SDKs surface that as an error). See [docs/known-limitations.md](docs/known-limitations.md).
- Forge CLI availability is a startup snapshot.
- Binary files are capped at 100 MiB per file (result size); **Git LFS is not
  supported**.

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

## Appendix: manual broker HOME provisioning

This appendix has moved to [docs/provisioning.md](docs/provisioning.md) — the
full manual provisioning reference: broker HOME layout, the three credential
stores, per-forge SSH/HTTPS setup with token scopes for GitHub and GitLab,
`known_hosts` fingerprint verification, and cloning repos into a scan root.
`init` automates the structure; that document is the reference for doing it by
hand, for custom `git.home_dir` setups, or on air-gapped hosts.
