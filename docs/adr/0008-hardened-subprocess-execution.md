# 0008 — Hardened subprocess execution model

- Status: accepted
- Date: 2026-12-26

## Context

Every git and forge operation runs as a subprocess on the host, within reach of
host credentials. The subprocess layer is the broker's main injection and
credential-leak surface: shell interpolation, inherited environment,
interactive prompts, clone/operator hooks, and runaway processes.

## Decision

- **Direct argv, never shell interpolation.**
- **Isolated whitelist environment, never inherit.** `PATH` inherited
  (ssh/remote helpers must resolve); `HOME` + `XDG_CONFIG_HOME` pointed at a
  broker-owned dir; `GIT_CONFIG_NOSYSTEM=1`; `GIT_TERMINAL_PROMPT=0`;
  `GIT_ASKPASS`/`SSH_ASKPASS` → a no-op script that exits 1 (fail closed);
  `GIT_SSH_COMMAND=ssh -oBatchMode=yes`; `GIT_LITERAL_PATHSPECS=1`; `LC_ALL=C`;
  `SYSTEMROOT` on Windows. The whitelist is extended deliberately per need
  (e.g. `GH_CONFIG_DIR` for forge auth) — never by inheriting the full
  environment. Command environments are never logged.
- **Broker-owned `HOME`** (default: a `home/` sibling of the default
  `config.json`; override `git.home_dir`), provisioned by the operator with
  `.gitconfig`/`.ssh` — subprocesses cannot see the real home directory.
  Rationale documented in the README.
- **Non-interactive:** null stdin for every command unless explicitly fed
  (`GitStdin`); subprocess timeouts kill the whole process tree (Windows:
  `taskkill /T /F` with `CREATE_NEW_PROCESS_GROUP`; Unix: process-group
  SIGKILL).
- **Explicit binary resolution:** configured absolute paths (`git.binary`,
  `forge.gh_binary`/`glab_binary`) with `LookPath` fallback, `.exe`-aware on
  Windows.
- **Hooks never run:** mutating commands pass
  `-c core.hooksPath=<broker-owned empty dir>` and `-c core.fsmonitor=false`.
- **Per-repo mutex** around all repo-mutating operations (Streamable HTTP can
  deliver concurrent requests).
- **stderr credential redaction:** all stderr passes through `gitx.RedactURLs`
  (strips URL userinfo) before reaching clients or the audit log; fetch
  progress output is never returned.

## Alternatives considered

- **Inheriting the full environment** — rejected: it leaks the server's
  environment to every subprocess; the whitelist is extended deliberately
  instead.
- **Shell-based command construction** — rejected: injection surface; direct
  argv only.

## Consequences

- Every new command or tool must flow through `internal/gitx` (and
  `internal/forge` for `gh`/`glab`); bypassing the executor re-opens
  prompt-leak and injection holes.
- Locked by `internal/gitx` tests (`TestEnvWhitelist`,
  `TestEnvIsolationIntegration`, `TestStdinNullUnlessFed`, `TestTimeoutKill`,
  `TestTimeoutKillsProcessTree`, `TestNewResolvesExeSuffixOnWindows`) and the
  locker tests.
- Missing credentials fail closed (askpass exits 1, ssh `BatchMode`) rather
  than prompting or leaking the environment.
