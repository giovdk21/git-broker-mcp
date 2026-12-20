# git-broker-mcp

MCP server that acts as an intermediary between AI agents and Git repositories.

The broker runs on a hardened host and holds the credentials (`~/.ssh`,
`gh`/`glab` auth). Agent clients get zero credentials: they talk MCP over
Streamable HTTP with a per-token bearer credential, and the broker exposes
only the operator-placed clones on disk, filtered per token + ACL.

**Status:** phase 1 (core) implemented — token auth, repo discovery,
`list_repos`, audit log. Read/write/merge tools land in phases 2–4; the
one-shot config UI in phase 5.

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
| Windows | `%APPDATA%\git-broker-mcp\broker.json` |
| macOS | `~/Library/Application Support/git-broker-mcp/broker.json` |
| Linux | `~/.config/git-broker-mcp/broker.json` |

Override with `--config <path>` if you keep it elsewhere. (The phase 5
`config` subcommand — a one-shot browser editor — will read and write this
same default path.) The config file is JSON. On POSIX it must be mode `0600`
(the broker refuses to start otherwise: `chmod 600 broker.json`). On Windows
the user-profile location above keeps it out of other users' reach. Minimal
example:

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

## Develop

```sh
go test ./...     # unit + end-to-end tests (real MCP client over HTTP)
go vet ./...      # CI gates on gofmt, vet, tests, build (see .github/workflows)
```

CI also runs a dependency age gate (`cmd/dep-age-gate`): any module released
less than 14 days ago fails the build — the Go equivalent of pnpm's
`minimumReleaseAge`, guarding against freshly published compromised releases.
Run it locally with `go run ./cmd/dep-age-gate`.

Releases are cut with GoReleaser (`.goreleaser.yaml`): tag `v0.1.0-rc.1` for a
pre-release, `v0.1.0` for stable.
