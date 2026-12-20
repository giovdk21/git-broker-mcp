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
`pr_status`, `approve_pr`, `merge_pr`), and the forge extras (`ci_status`,
`list_prs`, `pr_comments`, `add_pr_comment`) are implemented, all running
through hardened subprocess executors. Bulk data — patches, file contents,
full diffs — never flows
through tool calls in either direction: tools carry metadata only and hand
out single-use, short-lived capability URLs on a companion data plane, so
the model's context stays small (see
[docs/client-harness.md](docs/client-harness.md) for the client contract and
a reference harness). Not yet implemented: the one-shot config UI
(`git-broker-mcp config`).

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
exist yet**, create it by hand from the example below, or run
`git-broker-mcp config` (the one-shot browser editor, not yet
implemented): it edits this same default path and, on save, creates the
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
all fields optional, defaults shown):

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
