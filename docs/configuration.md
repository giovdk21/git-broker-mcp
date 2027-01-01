# Configuration reference

Every field of the broker's JSON config file, with its default when omitted.
Unknown fields are rejected. The file lives at a platform-native default path
in the user profile (see the README's *Getting started*) or wherever
`--config-file` points; on POSIX it must be mode `0600`.

Most fields can be edited with the one-shot editor (`git-broker-mcp config`).
The editor manages every field **except** `forge_overrides` and
`forge.gh_config_dir` / `forge.glab_config_dir`, which it preserves untouched
from the existing file.

On a headless host (no local browser), reach the editor through an SSH local
port-forward. Use `git-broker-mcp config --no-browser --port 8877` and forward
the same port with `ssh -N -L 8877:127.0.0.1:8877 <user>@<host>` so the tunnel
command can be reused. The random URL path token still changes on every run;
copy the full printed URL each time. The default (`--port 0`) chooses an
ephemeral port instead. The editor always binds `127.0.0.1`; SSH provides
remote reach and authentication. See the README's *On a headless host?* note
in *Getting started* step 2, or hand-edit the file: `serve` validates it at
startup and lists every problem.

Minimal example:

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

| Field | Default | Notes |
|---|---|---|
| `server.listen` | required | `host:port`, e.g. `"127.0.0.1:8765"` |
| `server.endpoint` | required | MCP path, e.g. `"/mcp"` |
| `server.allowed_origins` | none | Origin allowlist for browser clients; empty = cross-origin browser requests denied (fail-closed), requests without an `Origin` header pass |
| `server.public_url` | derived from `listen` | Base URL for data-plane capability URLs; wildcards fall back to `127.0.0.1` with a warning |
| `scan.roots` | required | Directories scanned for clones (must exist) |
| `scan.max_depth` | `0` | Directory depth below each root; the editor defaults new configs to `3` |
| `scan.exclude` | none | Glob list, e.g. `"**/node_modules/**"` |
| `forge_overrides` | none | Map of lowercased origin hostname → `"github"`/`"gitlab"`/`"none"`; wins over heuristics (self-hosted forges). Not managed by the config editor |
| `host_identity.name` / `.email` | required | Fallback git author identity for host-side commits: pinned only for fields the repo does not set locally — repo-local `user.name`/`user.email` wins (e.g. set via the `set_repo_identity` tool). The config editor prefills both from the broker HOME's `git config --global user.name` / `user.email` when creating a new config (fallback: `Host Broker <broker@host.local>`) |
| `tokens.<id>.secret` | required | Bearer credential, ≥ 16 chars; `<id>` is the audit-log identity |
| `tokens.<id>.repos` | required | Map of repo ID → `"read"` / `"read+commit"` / `"read+commit+push"` / `"read+commit+push+merge"`; must be non-empty. Repo IDs are `host/slug` (e.g. `github.com/org/app`), or `no-remote/<path>` for repos without a parseable origin — use the ID exactly as `list_repos` advertises it |
| `tokens.<id>.push.allow` | all branches | Glob list of branches a push-tier token may push **directly** (via the `push` tool; merge-tier PR lifecycle is separate — see the note below the table) |
| `tokens.<id>.push.deny` | `["main", "master"]` | Protected branches for direct pushes; explicit `[]` protects nothing (merging a PR into a deny-listed branch is merge-tier, not a push — see the note below the table) |
| `audit.path` | required | JSONL audit log path (parent dirs created, mode `0600`) |
| `git.binary` | PATH lookup | Absolute path override; `.exe` suffix auto-tried on Windows |
| `git.home_dir` | `%APPDATA%\git-broker-mcp\home` (Windows), `~/Library/Application Support/git-broker-mcp/home` (macOS), `~/.config/git-broker-mcp/home` (Linux; `$XDG_CONFIG_HOME` respected) — a `home/` sibling of the default `config.json`, created automatically on first start | Broker-owned `HOME` for git subprocesses — provision credentials + identity here. `git-broker-mcp init` provisions the default home (permissions, git identity, per-host SSH keys, known_hosts, HTTPS credential structure); a custom `git.home_dir` is provisioned manually ([provisioning.md](provisioning.md)). See README *Getting started* step 1 and *Configuration* for the rationale |
| `git.timeout_seconds` | `30` | Per-command timeout |
| `git.fetch_timeout_seconds` | `120` | Fetch timeout |
| `git.fetch_throttle_seconds` | `30` | Min interval between fetches of one repo |
| `git.fetch_prune` | `true` | Default for the `fetch` tool's `prune` input: prune remote-tracking refs for branches deleted on origin (`git fetch --prune`). Set `false` to keep stale refs; the tool input overrides per call |
| `forge.gh_binary` / `forge.glab_binary` | PATH lookup (auto-discovered) | Absolute path overrides |
| `forge.gh_config_dir` / `forge.glab_config_dir` | broker user's standard per-CLI dir | Credential config passed to the CLIs (host auth inherited). Not managed by the config editor |
| `forge.merge_method` | `"merge"` | Default for `merge_pr`: `merge`/`squash`/`rebase` |
| `forge.delete_branch` | `false` | Default for `merge_pr`'s delete_branch. The tool always passes an explicit value to the forge CLI (`--delete-branch=true\|false` for gh, `--remove-source-branch=true\|false` for glab). Caveat: GitHub's repo setting "Automatically delete head branches" is server-side and can still delete the branch even when false (cli/cli#11508); for GitLab's project-default interaction see the official glab/GitLab documentation |
| `forge.timeout_seconds` | `60` | Per-command forge CLI timeout |
| `archive.upload_max_mb` | `128` | Compressed archive size cap (MB), shared by `bootstrap_import` uploads and clone downloads |
| `archive.file_max_mb` | `64` | Per-file expanded size cap (MB) on archive extraction |
| `archive.total_max_mb` | `512` | Total expanded size cap (MB) on archive extraction |
| `archive.max_entries` | `100000` | Maximum tar entries accepted on archive extraction (files, directories, symlinks and metadata headers alike) |
| `identity_tools.enabled` | `false` | Gates `set_repo_identity` / `rewrite_unpushed_identity` (config editor, General section); takes effect after a broker restart |

**Host-clone config mutation:** the `push` tool auto-tracks upstream on the
first successful push of a branch when both `branch.<name>.remote` and
`branch.<name>.merge` are entirely absent (ADR 0024) — it never clobbers
existing config, and every outcome is audit-logged. Operators who script host
provisioning should know a clone's `.git/config` can change at runtime;
pre-existing untracked branches need the one-time command in
[provisioning.md](provisioning.md).

**Config editor platform note:** the native folder dialog needs PowerShell
(Windows, always present), `osascript` (macOS, always present), or
`zenity`/`kdialog` (Linux — install one, or type the path in the editor).

## Rotating a token secret

On the broker host, rotate an existing token from the terminal:

```sh
git-broker-mcp rotate-token --config-file /path/to/config.json <token-id>
```

The config file must already exist; the command never creates it. The token ID
must match exactly. After a default-No confirmation, the command generates 16
random bytes (32 lowercase hex characters, matching new tokens in the config
editor), validates and saves the config atomically through the normal `0600`
temp-file-and-rename path, and prints the new secret only after the save
succeeds. A `config_token_rotate` audit event records the token ID, never the
old or new secret.

The config editor offers the same operation through the **rotate** button on
an existing token. Confirmation stages a replacement in the page's client-side
state without adding a server endpoint. The secret remains masked; reveal and
copy it **before** saving. Saving validates and atomically writes the replacement
and records the same token-ID-only rotation audit event.

Rotation does not hot-reload the broker. The old secret remains valid until
you restart `serve`; restart afterward and update every client using that
token. Treat the printed or revealed replacement as a credential.

The identity tools (`set_repo_identity`, `rewrite_unpushed_identity`) are
disabled unless `identity_tools.enabled` is set: they mutate repo-local git
config and rewrite local history, so the operator enables them deliberately,
only when needed (see [ADR 0020](adr/0020-identity-tools-opt-in.md)). When
disabled, both refuse with an error explaining how to enable them; toggling
takes effect after restarting the broker.

Push `allow`/`deny` rules scope **direct pushes** (the `push` tool) only.
Merge-tier PR lifecycle — `create_pr`/`create_mr`, `update_pr`, `approve_pr`,
`merge_pr` — is governed by the merge tier alone. That includes merging a PR
into a deny-listed branch and `merge_pr`'s `delete_branch` option deleting
the source branch on origin: both are branch writes performed as PR
lifecycle, not as pushes. The semantics mirror forge branch protection
(e.g. GitHub "require a pull request before merging"): protected branches
refuse direct pushes and the PR merge is the sanctioned write path. An
operator who wants a token to never write a branch by *any* path must not
grant it the merge tier (or rely on forge-side branch protection, which the
broker does not bypass). See
[ADR 0016](adr/0016-push-rules-scope-and-merge-tier.md).

The `archive.*` caps bound disk usage, not memory — extraction and transfer
stream — but a small compressed archive can expand to many GB (decompression
bomb) from an untrusted client, so the caps are enforced from the tar header
sizes before anything is written. Extraction additionally refuses archives
with more than `archive.max_entries` entries and caps the total decompressed
bytes read (derived from the size caps plus a per-entry allowance), so entry
floods and metadata-header floods cannot amplify a small upload into
unbounded work. One set is shared by the bootstrap archive upload and the
clone archive download.

Repo identity, host, and forge are derived from each discovered clone's
`origin` URL (`internal/repos/parse.go`): URL and scp-like SSH forms are
parsed, local paths are not. The repo ID is composed as `host/slug` — the
lowercased origin hostname (trailing-dot FQDN forms normalized) plus the URL
path (e.g. `github.com/org/app`, `gitlab.com/group/sub/repo`) — so the same
path on different hosts yields distinct identities. Repos without a
parseable origin fall back to `no-remote/<path under the scan root>` (a repo
sitting directly at a root uses the root folder's name) with forge `none`;
the qualifier `no-remote` is reserved and an origin hosted at that hostname
is refused at scan time. Origins with non-canonical percent-encoding are not
parsed as remote identities either — they fall back the same way rather than
risking a collision with a decoded slug. Duplicate repo IDs across scan roots
are deduplicated (first root wins, warning logged), and the ACL is keyed by
repo ID — so an ID is unique per broker. Clients should always use the ID
exactly as `list_repos` advertises it.

## Manually provisioning SSH known_hosts

The broker HOME's `.ssh/known_hosts` is what lets SSH remotes authenticate
the forge host. Without an entry, every SSH remote **fails closed** under
`BatchMode=yes` (the executor's `GIT_SSH_COMMAND`). `git-broker-mcp init`
treats host-key provisioning as **manual-first**:

- Interactive mode asks per host and **defaults to No** on `ssh-keyscan`
  automation — an explicit Yes is required.
- `--no-input` mode skips scanning entirely unless explicitly enabled with
  `--keyscan <host>` (repeatable).
- Declining prints the procedure below.

The manual procedure (also printed by the wizard when automation is
declined):

1. **Get the host-key fingerprint out of band** — from the forge's
   published fingerprints page or documentation (GitHub publishes its
   SSH key fingerprints in its docs; GitLab likewise), over a channel you
   already trust. Never trust a fingerprint fetched over the same network
   path you are about to trust.
2. **Add the host key** to `<broker-home>/.ssh/known_hosts` (created mode
   `0600`):
   ```sh
   ssh-keyscan <host> >> <broker-home>/.ssh/known_hosts
   ```
   or copy a verified entry from another machine you trust.
3. **Verify before first use**:
   ```sh
   ssh-keygen -lf <broker-home>/.ssh/known_hosts
   ```
   and compare the SHA256 fingerprint with the out-of-band value from
   step 1. Only then let the broker use the remote.

**Why manual-first:** `ssh-keyscan` alone is trust-on-first-use (TOFU) —
the scanned key is accepted without verification, so a man-in-the-middle
on first contact becomes trusted permanently. The fingerprint comparison
against an out-of-band value is what defeats that. When automation is
explicitly accepted, the wizard still prints the TOFU warning and the
`ssh-keygen -lf` fingerprint for you to compare.
