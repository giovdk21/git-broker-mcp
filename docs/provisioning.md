# Provisioning the broker HOME

Runbook for setting up a fresh PC/VM (or an air-gapped host, or a custom
`git.home_dir`) so the broker can authenticate to your forges.
`git-broker-mcp init` automates the structure — this document is the reference
behind it and the manual path when you prefer to do it by hand. It is linked
from README *Getting started* step 1; use it alongside `init` either way.

**Prerequisite:** git ≥ 2.38 on the broker host — the broker refuses to
start on older git (startup version check; see
[known-limitations.md](known-limitations.md)).

## Overview

The recommended setup is to run git-broker-mcp on a **dedicated PC or VM**
where you already keep (or intend to keep) the Git repositories you want to
expose to AI agents.

The broker runs as an MCP server on this machine. The config editor
discovers your existing local clones under the scan roots you pick; the
broker then performs Git operations on the repos you grant, on behalf of
connected MCP clients.

## Why the broker has its own HOME

The broker uses a dedicated `HOME` directory, separate from the HOME of the
operating-system user running it. Git credentials are normally stored in the
user's environment (`~/.gitconfig`, `~/.git-credentials`, `~/.ssh`); without
isolation the broker could inadvertently inherit your personal Git
configuration and credentials.

With its own HOME the broker has independent Git credentials: you can use
your personal GitHub account in your normal terminal while the broker uses a
dedicated, restricted token or SSH key.

Inside that HOME, git is fully non-interactive: `GIT_TERMINAL_PROMPT=0`,
askpass helpers point at a no-op, ssh runs with `BatchMode=yes`, hooks are
disabled, and the environment is a whitelist (no inherited secrets).
Consequences:

- git reads its config, credentials and SSH material **only** from the broker
  HOME — so that is where provisioning happens.
- Anything not provisioned there fails closed: no prompting, no fallback to
  your personal `~/.ssh` or `~/.gitconfig`.

Default locations (override with `init --home-dir` or `git.home_dir`):

| OS | Default broker HOME |
|---|---|
| Windows | `%APPDATA%\git-broker-mcp\home` |
| macOS | `~/Library/Application Support/git-broker-mcp/home` |
| Linux | `~/.config/git-broker-mcp/home` (or `$XDG_CONFIG_HOME/git-broker-mcp/home`) |

Below, `<broker-home>` means that directory. On POSIX keep it mode `0700` and
the files inside mode `0600`.

Shell note: the examples below use POSIX syntax (`HOME=<broker-home> <cmd>`).
On Windows they work as-is in **Git Bash**; in PowerShell set
`$env:HOME = "<broker-home>"` first, and in cmd use `set "HOME=<broker-home>"`.

## Typical setup

A typical setup consists of the following steps, all on the broker machine:

1. **Initialize the broker HOME.** Run `git-broker-mcp init` on the broker
   machine. This creates the required directory structure and prepares the
   Git configuration for the forge hosts you specify (structure only — tokens
   are never typed into `init`). See
   [Forge hosts](#forge-hosts-the-init-prompt).
2. **Configure Git authentication.** Add the credentials the broker should
   use for HTTPS or SSH remotes. These credentials belong to the broker HOME,
   not your normal user HOME. See [SSH remotes](#ssh-remotes) and
   [HTTPS remotes](#https-remotes).
3. **Clone your repositories.** Clone the repositories you want to expose
   onto the broker machine, preferably under a common directory such as
   `~/repos`. The config editor discovers existing clones under the scan roots
   you pick — it never clones anything itself. See
   [Cloning repos into a scan root](#cloning-repos-into-a-scan-root).
4. **Configure Forge CLI authentication (optional).** If you want to use the
   merge tier for pull requests or merge requests, configure `gh` and/or
   `glab`. These CLIs have separate authentication from Git, so configure
   their credentials independently. You can skip this step if you only need
   Git operations. See
   [Forge CLI tier](#forge-cli-tier-merge-tier-only).

The rest of this document is the reference behind those steps — read it when
a step needs detail, or when you provision by hand. When provisioning is
done, continue with [Next steps](#next-steps).

## The three credential stores (they are separate)

| Store | Used by | Lives in |
|---|---|---|
| git HTTPS credentials | git fetch/push over `https://` | `<broker-home>/.git-credentials`, via a `credential.helper` in `<broker-home>/.gitconfig` |
| SSH keys + host keys | git fetch/push over `ssh://` / `git@…` | `<broker-home>/.ssh/` (`config`, `known_hosts`, keys) |
| Forge CLI auth | the merge tier (`gh` / `glab` PR/MR tools) | the CLI's own config dir — by default the **host user's** (`~/.config/gh`, `~/.config/glab-cli` on Linux), overridable with `forge.gh_config_dir` / `forge.glab_config_dir` |

`gh`/`glab` never read `.git-credentials`, and git never reads the CLIs'
`hosts.yml`/`config.yml` — unless you explicitly configure a CLI as git's
credential helper (see [HTTPS remotes](#https-remotes)). Your own interactive
shell is unaffected by all of this: it keeps using your real home directory
and your own credentials.

## Forge hosts (the `init` prompt)

`init` asks *"Forge hosts your repos use (hostnames from your remote URLs, comma-separated — e.g. github.com,gitlab.com; empty to skip)"*. Enter the **hostnames that appear in your repos' remote URLs** —
`github.com`, `gitlab.com`, or `git.example.com` for a self-hosted forge.
Leave it empty to skip. `init` is idempotent and never clobbers, so you can
re-run it later to add hosts. For each host it then offers SSH and HTTPS setup
(structure only — tokens are never typed into `init`).

## SSH remotes

1. Generate a per-host key (empty passphrase: broker subprocesses are
   non-interactive, so a passphrase key would be unusable — protection comes
   from the `0700` home + `0600` key + host trust boundary):

   ```sh
   ssh-keygen -t ed25519 -f <broker-home>/.ssh/id_ed25519_github.com -N "" -C "git-broker-mcp github.com"
   ```

2. Add the **public** key (`.pub`) to the forge — as an account key
   (GitHub: *Settings → SSH and GPG keys*; GitLab: *Preferences → SSH keys*)
   or, for least privilege, as a **deploy key** on each repo/project
   (read-only or read-write depending on the tiers you will grant).
3. Add a Host block to `<broker-home>/.ssh/config` (mode `0600`):

   ```
   Host github.com
     HostName github.com
     User git
     IdentityFile <broker-home>/.ssh/id_ed25519_github.com
     IdentitiesOnly yes
   ```

4. Populate `<broker-home>/.ssh/known_hosts` **with out-of-band fingerprint
   verification** — without it every SSH remote fails closed under
   `BatchMode=yes`. `ssh-keyscan` alone is trust-on-first-use: a man-in-the-
   middle on first contact becomes trusted permanently. Full procedure:
   [configuration.md](configuration.md#manually-provisioning-ssh-known_hosts).
5. Test:

   ```sh
   HOME=<broker-home> ssh -T git@github.com   # GitHub: "Hi <user>!" (exit 1 is normal)
   HOME=<broker-home> ssh -T git@gitlab.com   # GitLab: "Welcome to GitLab, @<user>!"
   ```

## HTTPS remotes

1. Create a token on the forge (tables below), then either:

   - **git credential store** (what `init` scaffolds): set
     `credential.helper = store` in `<broker-home>/.gitconfig` (only when no
     helper is already set) and add one line per host to
     `<broker-home>/.git-credentials` (mode `0600`):

     ```
     https://<user>:<token>@github.com
     https://<user>:<token>@gitlab.com
     ```

     One file holds lines for all hosts; git matches credentials by host.
     Per-host overrides are native git: a `[credential "https://github.com"]`
     section in `.gitconfig` can set a different `username` or `helper` per
     host.

   - **forge CLI as git's credential helper** (no `.git-credentials` editing):
     `gh auth setup-git` / `glab auth login --setup-git-credential-helper`
     configure git to ask the CLI for credentials. Caveat for the broker:
     broker git subprocesses run with `HOME`/`XDG_CONFIG_HOME` = broker HOME
     and **no** `GH_CONFIG_DIR`/`GLAB_CONFIG_DIR` in their environment, so the
     CLI's config must live inside the broker HOME, e.g.
     `GH_CONFIG_DIR=<broker-home>/gh gh auth login` plus
     `helper = !gh auth git-credential` in `<broker-home>/.gitconfig`, and
     `forge.gh_config_dir` pointing at the same directory so the merge tier
     shares it. Verify on your setup before relying on it.

2. Test:

   ```sh
   HOME=<broker-home> git ls-remote https://github.com/<org>/<repo>.git
   ```

   It must list refs without prompting. Note: a placeholder line left in
   `.git-credentials` is **not** harmless — git parses
   `https://<user>:<token>@host` and presents it *literally* as
   username/password to the remote. Replace or delete placeholders before
   testing.

### Which token to create

**GitHub — fine-grained personal access token**
(*Settings → Developer settings → Personal access tokens → Fine-grained
tokens*). Example permission set — adjust at your discretion and make sure
you understand what each grant allows before saving. The broker only needs
the rows your tiers call for (see the tier table below); the optional rows
are for your own tooling:

| Setting | Value |
|---|---|
| Resource owner | you (or your org) |
| Repository access | *Selected repositories* (recommended) or *All repositories* |
| Permissions → Contents | **Read** — or **Read and write** if the broker should push (commits, branches, tags, releases) |
| Permissions → Workflows | Read and write **only if** commits may add or update `.github/workflows/*` files — otherwise leave off |
| Permissions → Pull requests | **Read and write** — needed for the merge tier (`gh` PR tools); drop to Read-only or remove if you never grant it |
| Permissions → Issues | not needed by the broker — grant only if you triage issues/labels with your own tools |
| Permissions → Actions | Read-only, optional — viewing runs/artifacts |
| Permissions → Commit statuses | Read-only, optional — viewing CI state |
| Permissions → Deployments | Read-only, optional — viewing deployment status |
| Permissions → Dependabot alerts | Read-only, optional — security visibility |
| Permissions → Metadata | Read (granted automatically — GitHub forces this on fine-grained PATs) |
| Expiration | set one; rotate on schedule |

Use it as the password in the `.git-credentials` line with **your GitHub
username** as the user, and/or for the CLI tier:
`gh auth login --hostname github.com --with-token < token.txt`.

**GitLab — personal access token** (*Preferences → Access tokens*), or better
a **group/project access token** (bot-style, not tied to your personal
account):

| Scope | Needed for |
|---|---|
| `read_repository` | clone/fetch over HTTPS (read-only tier) |
| `write_repository` | clone/fetch **and** push over HTTPS — it includes read, so it alone covers the push tier |
| `api` | the merge tier (`glab` MR tools) — broad; grant only if you use it |

Quick create with legacy scopes prefilled:
[GitLab → personal access tokens (`api,write_repository`)](https://gitlab.com/-/user_settings/personal_access_tokens?scopes=api,write_repository)
— drop `api` from the URL if you never grant the merge tier. Fine-grained
PATs exist on newer GitLab versions, but the required permission set varies
by version — verify on your instance instead of trusting a generic list.

Over HTTPS GitLab accepts **any non-blank username** with the token as
password (convention: your username or the bot's). CLI tier:
`glab auth login --hostname gitlab.com`.

**Which tier needs which permission.** Plain commit/push never involves
`gh`/`glab` — those CLIs only serve the merge tier:

| Broker tier | What it adds | GitHub fine-grained PAT | GitLab scope |
|---|---|---|---|
| read | clone/fetch | Contents: Read | `read_repository` |
| read+commit | local commits (no origin) | — same as read | — same as read |
| read+commit+push | push to origin | Contents: Read and write | `write_repository` (includes read) |
| read+commit+push+merge | PR/MR tools via `gh`/`glab` | + Pull requests: Read and write | + `api` |

General: least privilege, short expiry, one dedicated token per forge for the
broker — do not reuse your daily-drive personal token. A missing scope
surfaces as `forge_denied` with an operator-actionable message. These forge
tokens are separate from the broker's own MCP tokens (the `tokens.*` entries
in `config.json` that agents use to call the broker).

## Forge CLI tier (merge tier only)

The PR/MR tools shell out to `gh` (GitHub repos) / `glab` (GitLab repos),
auto-discovered from `PATH` at startup. Their auth is **inherited from the
host user's CLI config** by default — run `gh auth login --hostname
github.com` / `glab auth login --hostname gitlab.com` as the user running the
broker — or point `forge.gh_config_dir` / `forge.glab_config_dir` (in
`config.json`) at a provisioned config directory. Not needed at all if you
never grant the merge tier.

## Cloning repos into a scan root

The config editor (`git-broker-mcp config`) **scans existing clones** under
the roots you pick — it never clones anything. So between provisioning and
config, put your repos on disk:

**As yourself** (your interactive credentials, unchanged by all of the above):

```sh
git clone <remote-url>               # your own git/ssh setup
gh repo clone <org>/<repo>           # uses your host user's gh auth (~/.config/gh)
glab repo clone <group>/<project>    # uses your host user's glab auth (~/.config/glab-cli)
```

**As the broker** (one-off; no `HOME` override needed — point the tools
directly at the broker HOME's material):

```sh
# SSH:
GIT_SSH_COMMAND="ssh -F <broker-home>/.ssh/config" git clone git@github.com:<org>/<repo>.git
# HTTPS:
git -c credential.helper='store --file=<broker-home>/.git-credentials' clone https://github.com/<org>/<repo>.git
# or the simple one-liner (git then also reads the broker .gitconfig identity):
HOME=<broker-home> git clone <remote-url>
```

**Creating the host repo with `git init` + `git remote add` instead of cloning**
(e.g. when seeding a new project from a client via `bootstrap_import`): no
upstream tracking config exists — `git clone` sets it automatically,
`init` + `remote add` does not. After the first push, run on the host clone:

```sh
git fetch origin && git branch --set-upstream-to=origin/<default> <default>
```

(e.g. `git branch --set-upstream-to=origin/main main`). Without it,
`sync_branch` refuses with "no upstream tracking config" and post-merge
catch-up dead-ends. Broker pushes auto-track on the first successful push
(ADR 0024), but branches that already exist still need this one-time command.

Organize the clones under one or more **scan roots** — a single folder (e.g.
`~/repos`) or per forge (e.g. `~/repos/github`, `~/repos/gitlab`); the editor
accepts multiple roots. Then verify the broker can actually reach each origin
(this is what fetch/push will use at runtime):

```sh
HOME=<broker-home> git -C ~/repos/github/<repo> ls-remote origin
```

It must list refs without prompting. Note: the broker always runs git with
`HOME=<broker-home>` regardless of how a clone was created — what matters is
that the **broker's** credentials can read (and, per tier, push to) the
origin.

## Next steps

1. `git-broker-mcp config` — pick the scan root folder(s); the scanner lists
   the repos it finds; create broker tokens and grant per-repo tiers; save.
2. `git-broker-mcp serve` — see README *Getting started* steps 2–3.
3. Ask your agent to call the broker's `doctor` tool — it re-checks this
   provisioning end to end (origin auth over https/ssh, `gh`/`glab` auth,
   broker HOME permissions, SSH `known_hosts`) and returns a PASS/FAIL
   checklist; see README *Getting started* step 5 for a paste-ready prompt.

## Manual file reference

If you provision by hand (custom `git.home_dir`, air-gapped host), create the
broker HOME yourself (the broker auto-creates it mode `0700` on first start if
missing, but empty) and put what your setup needs inside:

- **`.gitconfig`** (mode `0600`) — `[user] name` / `email` (the config editor
  prefills `host_identity` from these) and, for HTTPS remotes, a `credential`
  helper (e.g. `credential.helper store` plus the `.git-credentials` file
  above).
- **`.ssh/`** (mode `0700`) — keys, `config` Host blocks (`IdentityFile` +
  `IdentitiesOnly yes` per host), and `known_hosts` (see
  [SSH remotes](#ssh-remotes)).
- **`.git-credentials`** (mode `0600`) — one `https://<user>:<token>@<host>`
  line per host.

Skip the credential parts if your remotes need no authentication (local paths,
public HTTPS reads) — the identity prefill then falls back to a placeholder
you can edit in the editor. Optional: set `git.home_dir` in the config to
point at a directory you control instead (must be an absolute path); a custom
`git.home_dir` is provisioned manually per this document (`init` targets the
default home).
