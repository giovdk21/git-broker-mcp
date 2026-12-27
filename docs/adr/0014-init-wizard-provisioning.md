# 0014 — `init` wizard: terminal provisioning of the broker HOME, standard tool files, no secret capture

- Status: accepted
- Date: 2026-12-26

## Context

Provisioning the broker HOME was manual README steps plus incidental side
effects (`gitx.New` creating the directory on first start). The failure modes
were cryptic: an empty broker HOME makes authenticated fetches fail closed
with confusing git errors, a missing `known_hosts` breaks every SSH remote
under `BatchMode=yes`, and a missing `.gitconfig` leaves the config editor's
identity prefill at its placeholder. The broker needs a guided first-run
path that is permission-correct and self-explanatory, without growing the
config schema or capturing secrets.

## Decision

- **`git-broker-mcp init` is a terminal wizard** (line-based stdin/stdout
  prompts, stdlib only, scriptable via injected readers and a `--no-input`
  structure-only mode). It runs before `git-broker-mcp config` and creates
  the config directory + broker HOME with post-create POSIX permission
  verification (`gitx.PrepareHome` is the single source of truth for the
  HOME shape).
- **It provisions standard tool files; per-host routing is delegated to the
  tools — no new broker config schema.** SSH identities live in
  `<broker-home>/.ssh/config` Host blocks with per-host `IdentityFile`
  (ssh reads them because the executor sets `HOME` to the broker HOME);
  HTTPS credentials are host-scoped natively (`.git-credentials` lines,
  `[credential "https://<host>"]` sections); forge CLIs already support
  multiple hosts via `GH_HOST`/`GITLAB_HOST`.
- **HTTPS tokens are never captured in the wizard.** init writes the
  `[credential] helper = store` stanza (only when no helper is set) and an
  empty `0600 .git-credentials`, then prints exact manual instructions.
- **SSH key generation uses settled safety defaults:** `gitx.ResolveBinary`
  resolution, direct argv (never a shell), timeout, `-t ed25519`, per-host
  filenames `id_ed25519_<host>` (refuse if exists), `-N ""` with documented
  rationale (broker subprocesses are non-interactive — `GIT_TERMINAL_PROMPT=0`,
  askpass exits 1, `BatchMode=yes`, no `SSH_AUTH_SOCK` in the env whitelist —
  so a passphrase key would be unusable; protection comes from the 0700 HOME
  + 0600 key + host trust boundary), `-C` comment, post-generation permission
  verification, public-key printout with forge next steps. **SSH host keys
  (known_hosts) are manual-first** *(amended 2026-12-26, pre-push)*: the
  interactive wizard defaults to **No** on `ssh-keyscan` automation (explicit
  Yes required, risk stated in the prompt), `--no-input` mode skips scanning
  unless explicitly enabled via `--keyscan <host>` (repeatable), and
  declining prints the manual procedure emphasizing **out-of-band fingerprint
  verification** and the TOFU/MITM risk, linked from
  `docs/configuration.md#manually-provisioning-ssh-known_hosts`. When
  automation is explicitly accepted, a trust-on-first-use warning and a
  `ssh-keygen -lf` fingerprint display are shown before anything is trusted.
- **Idempotent, never clobbering:** existing config file, `.gitconfig`,
  `.ssh/`, keys, Host blocks, and known_hosts entries are detected and left
  untouched; only missing pieces are added.
- **`config`/`serve` hint at init, never block on it:** `config` prints a
  soft notice when the config file is missing and the broker HOME is
  unprovisioned; `serve`'s missing-config message mentions init. Manual
  provisioning remains a documented, valid path (README appendix).
- **Out of scope:** writing `config.json` or scan roots (the config editor
  owns those), listen-port/Caddyfile generation (init prints a pointer to
  `docs/reverse-proxy.md`; any future Caddyfile generation must render that
  doc's canonical template), ssh-agent passthrough into the executor env, a
  web-based init UI, and the deferred `update` subcommand.

## Alternatives considered

- **Web-based init UI (configui pattern)** — declined: the broker typically
  runs on a headless host reached over SSH; a terminal wizard needs no
  browser and no port.
- **New `identities` config section for per-host credentials** — declined:
  standard tool files already express per-host routing; a parallel broker
  schema would duplicate ssh/git/gh semantics and drift from them.
- **Secret capture in the wizard (HTTPS tokens, key passphrases)** —
  declined for v1: no-echo input needs `golang.org/x/term` (new dependency,
  blocked by the stdlib-only policy for new packages), and echo-on secret
  entry conflicts with the project's security posture.
- **Passphrase-protected keys + ssh-agent passthrough** — deferred: would
  require a deliberate env-whitelist addition (`SSH_AUTH_SOCK`) with its own
  design discussion; the isolated executor deliberately excludes it today.
- **Hard block on unprovisioned setups** — declined: manual provisioning is
  a legitimate path (custom `git.home_dir`, air-gapped hosts); hints, not
  blocks.

## Consequences

- Locked by `internal/provision` tests (scripted-stdin wizard runs,
  idempotency, no-clobber, fake ssh-keygen/ssh-keyscan argv assertions via
  `internal/provision/fakessh`, permission checks POSIX-gated, known_hosts
  default-No / explicit-Yes / no-input opt-in behavior) and the
  `cmd/git-broker-mcp` hint tests.
- README *Getting started* step 1 is one command; manual provisioning moves
  to an appendix.
- Reopened by a superseding ADR — e.g. if operators ask for secret capture
  (x/term no-echo input) or ssh-agent passthrough.
- *(Amendment note, 2026-12-26, pre-push: the known_hosts manual-first
  defaults above were amended in place per the maintainer's ruling that
  unpushed ADRs may still be amended; see docs/adr/README.md.)*
