# git-broker-mcp

MCP server that acts as an intermediary between AI agents and Git repositories.

The broker runs on a hardened host and holds the credentials (`~/.ssh`,
`gh`/`glab` auth). Agent clients get zero credentials: they talk MCP over
Streamable HTTP with a per-token bearer credential, and the broker exposes
only the operator-placed clones on disk, filtered per token + ACL.

**Status:** token auth, repo discovery, `list_repos`, the full read tier
(`status`, `log`, `diff`, `show_file`, `list_branches`, `fetch`, `verify`),
the write tier (`apply_commits`, `push`, `pull`, `switch_branch`,
`create_branch`), the merge tier (`create_pr`/`create_mr`, `update_pr`,
`pr_status`, `approve_pr`, `merge_pr`), the forge extras (`ci_status`,
`list_prs`, `pr_comments`, `add_pr_comment`), and the one-shot config editor
(`git-broker-mcp config`) are implemented, all running through hardened
subprocess executors. Repos may use sha1 or sha256 object formats
(`git init --object-format=sha256`, git ≥ 2.29) — shas are treated as opaque
strings everywhere. Bulk data — patches, file contents, full diffs — never
flows through tool calls in either direction: tools carry metadata only and
hand out single-use, short-lived capability URLs on a companion data plane,
so the model's context stays small (see
[docs/client-harness.md](docs/client-harness.md) for the client contract and
a reference harness). See [docs/known-limitations.md](docs/known-limitations.md)
for the deliberate limits.

## Build

Requires [Go](https://go.dev/dl/) 1.27+.

```sh
go build ./cmd/git-broker-mcp
# or: go build -o git-broker-mcp.exe ./cmd/git-broker-mcp   (Windows)
```

## Run

```sh
git-broker-mcp serve
```

No flags needed: the config file defaults to a platform-native location in
your user profile —

| OS | Default config path |
|---|---|
| Windows | `%APPDATA%\git-broker-mcp\config.json` |
| macOS | `~/Library/Application Support/git-broker-mcp/config.json` |
| Linux | `~/.config/git-broker-mcp/config.json` |

Override with `--config-file <path>` if you keep it elsewhere — the flag only
picks the path, it never creates the file. **If the config file does not
exist yet**, run `git-broker-mcp config` (the one-shot browser editor) or
create it by hand from the example below. On save the editor creates the
file if it is missing or updates it if present. The config file is JSON. On
POSIX it must be mode `0600` (the broker refuses to start otherwise:
`chmod 600 config.json`). On Windows the user-profile location above keeps
it out of other users' reach. Minimal example:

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
clone's `origin` URL. Clients connect to `http://<host>:8765/mcp` with
`Authorization: Bearer <secret>` and call `list_repos` to see their authorized
repos. Every request is appended to the JSONL audit log.

When clients reach the broker at a different address than `server.listen`
(NAT, reverse proxy, wildcard listen), set `server.public_url` (e.g.
`"http://192.168.56.1:8765"`): the single-use upload/download capability URLs
handed to clients are built from it.

### Config editor (`git-broker-mcp config`)

```sh
git-broker-mcp config            # edits the default path above
git-broker-mcp config --config-file /path/to/config.json --no-browser
```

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
  log. Per-token push rules (allow/deny globs, force-push) live in each
  token's collapsible section.
- **Repositories & access:** per-repo read/write/merge checkboxes per token
  (write implies read, merge implies write+read), a bulk setter, and
  expand/collapse-all. New repos start with **no access** (fail closed).
- **Advanced** (collapsed): `server.*`, `host_identity`, `audit.path`,
  `scan.max_depth`/`exclude`, and the `git.*`/`forge.*` tuning fields.
- **Save** validates, writes atomically (temp file → mode `0600` → rename),
  appends a `config_save` event to the audit log, prints
  "saved, restart the broker to apply", and exits. Fields the editor does not
  manage (e.g. `forge_overrides`) are preserved untouched. Hot-reload is
  deliberately not a thing: restart `serve` to apply.

An optional `git` section tunes the subprocess executor (all fields optional,
defaults shown):

```json
"git": {
  "binary": "C:/tools/git/bin/git.exe",
  "home_dir": "C:/broker/home",
  "timeout_seconds": 30,
  "fetch_timeout_seconds": 120,
  "fetch_throttle_seconds": 30
}
```

All git commands run with direct argv (never a shell), an isolated whitelist
environment (broker-owned `HOME`, `GIT_TERMINAL_PROMPT=0`, askpass disabled,
ssh `BatchMode`), per-command timeouts that kill the whole process tree, and a
per-repo mutex. `fetch` is rate-limited per repo; throttled calls return
cached state.

An optional `forge` section tunes the merge-tier forge CLIs (`gh` for GitHub
repos, `glab` for GitLab repos — routed host-side from each clone's origin;
all fields optional, defaults shown). **The CLIs are auto-discovered**: with
no `gh_binary`/`glab_binary` set, the broker resolves them from `PATH` at
startup (logging what it found) and advertises availability per repo in
`list_repos` (`forge_cli` + `forge_cli_available`), so clients know whether
merge-tier tools can work for a repo of the matching forge before calling.
Discovery is a startup snapshot — installing a CLI mid-run needs a restart.

```json
"forge": {
  "gh_binary": "C:/tools/gh/bin/gh.exe",
  "glab_binary": "C:/tools/glab/bin/glab.exe",
  "gh_config_dir": "C:/Users/me/AppData/Roaming/gh",
  "glab_config_dir": "C:/Users/me/AppData/Roaming/glab-cli",
  "merge_method": "merge",
  "delete_branch": false,
  "timeout_seconds": 60
}
```

The forge CLIs run with the same hardening as git (direct argv, isolated
environment, null stdin, timeouts), plus deliberate additions: their
credential config dir, prompt suppression (`GH_PROMPT_DISABLED` /
`GLAB_NO_PROMPT`), and the origin host (`GH_HOST` / `GITLAB_HOST`) so
self-hosted forges resolve deterministically. **Auth is inherited from the
host CLIs**: by default the broker user's standard per-CLI config directory
is passed through, so an already-authenticated `gh`/`glab` on the host just
works; point `gh_config_dir`/`glab_config_dir` at a provisioned directory to
use a dedicated credential instead. An auth preflight (`gh/glab auth status`)
runs once per CLI+host and fails fast with an operator-actionable error —
tool calls never hang on a prompt. Forge-side permission failures (the host
credential lacks the scope for the operation, e.g. it can read the repo but
not CI status) are reported as `forge_denied`, distinct from broker ACL
denials. ACL mapping: `ci_status`, `list_prs`, `pr_comments` need the read
tier; `add_pr_comment` needs read+write; the PR/MR lifecycle tools need
read+write+merge. Comment bodies and check names are third-party content —
tool descriptions mark them as untrusted data.

**Credentials.** The isolated `HOME` means git subprocesses deliberately
cannot see your real home directory — so `fetch` (and the future write tools)
can only authenticate if you provision the broker's credentials into the
broker-owned `HOME`. By default that is `<user-cache-dir>/git-broker-mcp/home`;
set `git.home_dir` to point at a directory you control instead. Into that
directory place what your remotes need, e.g. `.ssh/` (keys plus
`known_hosts`) for SSH remotes, or a `.gitconfig` with a `credential` helper
for HTTPS remotes. Without provisioned credentials, fetches of
authentication-requiring remotes fail closed (askpass exits 1, ssh
`BatchMode`) rather than prompting or leaking the server's environment.

## Configuration reference

Every field, with its default when omitted. Unknown fields are rejected.

| Field | Default | Notes |
|---|---|---|
| `server.listen` | required | `host:port`, e.g. `"127.0.0.1:8765"` |
| `server.endpoint` | required | MCP path, e.g. `"/mcp"` |
| `server.allowed_origins` | none | Origin allowlist for browser clients; empty = no Origin check |
| `server.public_url` | derived from `listen` | Base URL for data-plane capability URLs; wildcards fall back to `127.0.0.1` with a warning |
| `scan.roots` | required | Directories scanned for clones (must exist) |
| `scan.max_depth` | `0` | Directory depth below each root; the editor defaults new configs to `3` |
| `scan.exclude` | none | Glob list, e.g. `"**/node_modules/**"` |
| `forge_overrides` | none | Map of lowercased origin hostname → `"github"`/`"gitlab"`/`"none"`; wins over heuristics (self-hosted forges) |
| `host_identity.name` / `.email` | required | Git author identity for host-side commits |
| `tokens.<id>.secret` | required | Bearer credential, ≥ 16 chars; `<id>` is the audit-log identity |
| `tokens.<id>.repos` | required | Map of repo ID → `"read"` / `"read+write"` / `"read+write+merge"`; must be non-empty |
| `tokens.<id>.push.allow` | all branches | Glob list of branches a write token may push |
| `tokens.<id>.push.deny` | `["main", "master"]` | Protected branches; explicit `[]` protects nothing |
| `tokens.<id>.push.force_push` | `false` | Allow force-push (still subject to allow/deny) |
| `audit.path` | required | JSONL audit log path (parent dirs created, mode `0600`) |
| `git.binary` | PATH lookup | Absolute path override; `.exe` suffix auto-tried on Windows |
| `git.home_dir` | `<user-cache-dir>/git-broker-mcp/home` | Broker-owned `HOME` for git subprocesses — provision credentials here |
| `git.timeout_seconds` | `30` | Per-command timeout |
| `git.fetch_timeout_seconds` | `120` | Fetch timeout |
| `git.fetch_throttle_seconds` | `30` | Min interval between fetches of one repo |
| `forge.gh_binary` / `forge.glab_binary` | PATH lookup (auto-discovered) | Absolute path overrides |
| `forge.gh_config_dir` / `forge.glab_config_dir` | broker user's standard per-CLI dir | Credential config passed to the CLIs (host auth inherited) |
| `forge.merge_method` | `"merge"` | Default for `merge_pr`: `merge`/`squash`/`rebase` |
| `forge.delete_branch` | `false` | Default for `merge_pr`'s delete_branch |
| `forge.timeout_seconds` | `60` | Per-command forge CLI timeout |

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
one client per broker (no cross-client lockfile in v1); no `stash`/`reset
--hard`/`rebase` tools by design; downstream sync is patch-based; force-push
is denied by default; a stateful MCP session stays bound to the token that
created it; forge CLI availability is a startup snapshot.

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
