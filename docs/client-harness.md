# Client harness contract

The broker keeps bulk data — diffs, file contents, patches — out of the
agent's context in **both** directions. The **harness**, not the model,
performs all uploads and downloads; the model only ever sees metadata,
shas, counts, statuses, and match/mismatch results.

## What the model sees

- Tool calls carry metadata only: shas, tree hashes, sizes, digests, file
  lists, branch names.
- Tool results are compact by default: `diff` returns numstat + totals,
  `show_file` returns size/blob-sha/lines/binary, `log` returns oneline
  (sha + subject), `pull` returns shas + a download URL.
- When content is genuinely needed, the result carries a **single-use,
  short-lived capability URL** plus the expected sha256 and byte size. The
  model decides *that* content is needed; the harness fetches it.

## Upload flow (`apply_commits`, `bootstrap_import`)

`apply_commits` and `bootstrap_import` share the same metadata-first shape;
`bootstrap_import` carries a single archive instead of a patch list:

1. Model calls `apply_commits` with commit **metadata** only:
   `{repo, branch, base_sha, commits: [{message, patch: {name, size, sha256}}]}`.
2. Broker validates the metadata (ACL, size limits, digest format) and
   answers `status: "upload_required"` with a `request_state` and one
   single-use upload URL per patch (TTL ≈ 5 min).
3. **Harness** streams each patch file from disk to its URL:
   `PUT <url>`, raw bytes as the body. **No `Authorization` header is
   needed** — the capability URL is the sole credential (see Security
   notes).
4. Model retries `apply_commits` with `{repo, request_state}` (branch,
   base_sha, commits are ignored on retry — the server-side pending
   request is authoritative).
5. Broker verifies every upload's sha256 and size against the declared
   metadata, then runs the patch hardening and apply loop
   unchanged. The `base_sha` concurrency guard is checked **at retry
   time**.
6. Any failure (digest mismatch, diverged base, patch rejected) consumes
   the request state: the client re-submits metadata for fresh URLs.

`bootstrap_import` is the same flow with one artifact: the model calls it
with `{repo, branch, message, allow_nonempty?, archive: {name, size,
sha256}}`, the broker answers `upload_required` with one upload URL and a
`request_state`, the harness PUTs the tar.gz, and the model retries with
`{repo, request_state}`. The broker hardens the archive on extraction
(repo-relative paths only, no `.git` internals, mode whitelist
100644/100755/120000, symlink targets inside the tree, per-file and total
expanded caps from `archive.*`) and commits it as a single squashed commit
under the host identity. Non-empty repos are refused unless
`allow_nonempty` (refs snapshotted to backup refs first, audited; failures
roll back). The result carries `head_sha` + `tree_sha` — verify the client
tree against `tree_sha` with a single tree-hash comparison. Use it for
initial imports too large for `apply_commits` patches (128 MiB/patch,
256 MiB/call compressed; binary results capped at 100 MiB per file).

## Clone flow (`clone_repo`) — host→client full-tree import

`clone_repo` initializes a fresh client folder from a host repo without any
credentials on the client. It is **not** a git clone: the dual-history model
means host and client commit shas never match, so the tool exports the branch
tip's **tree** as a tar.gz download plus `head_sha`/`head_tree_sha` for
bookkeeping and verification. Native git-object transfer remains a v2
exploration.

1. **Folder gate (harness-side — the broker cannot see client folders):**
   only clone into an EMPTY folder (nothing but `.git` and
   `.git-broker-mcp.local.json`). If the folder has content, stop and ask
   the user to back it up (e.g. archive it) and explicitly confirm before
   proceeding.
2. Model calls `link_repo` (writes the marker file) and initializes the
   local repo with the host's branch name: `git init -b <default_branch>`
   from `list_repos`.
3. Model calls `clone_repo` with `{repo}` — the repo ID exactly as
   `list_repos` advertises it (`host/slug`, e.g. `github.com/org/app`, or
   `no-remote/<path>` for repos without a parseable origin; branch optional —
   defaults to the host default branch). The result carries `head_sha`,
   `head_tree_sha`, and
   a single-use `download` URL for the tar.gz (capped by
   `archive.upload_max_mb`).
4. **Harness** streams the download (`GET` — no auth header; the
   capability URL is the credential), verifies sha256 and size, and
   extracts the archive locally.
5. Model commits the extracted tree as its own root commit and verifies its
   tree hash equals `head_tree_sha` (e.g. `git write-tree` after staging).
   Record `head_sha` as the `base_sha` bookkeeping for later
   `pull`/`apply_commits` calls — ongoing sync then flows through the
   patch tools as usual.

## Download flow (`pull`, `diff` with `want_patch`, `show_file` with `want_content`)

1. Model calls the tool; the result carries `download: {url, expires_at,
   sha256, size}` (TTL ≈ 60 s, single-use).
2. **Harness** streams `GET <url>` (no auth header — the capability URL
   is the credential) to a local file.
3. Harness verifies the sha256 and size against the declared values,
   then hands the model only "saved to `<path>`, N bytes, sha256 verified".
4. For `pull`: the harness applies the patch locally (`git apply`), commits,
   and re-verifies via tree hash against `head_tree_sha`.

## Post-merge sync flow

After any merge on the forge — via `merge_pr` or a human on the web UI, with
any merge method — the broker-local target branch is stale until synced:
`fetch` updates tracking refs only, and `pull` diffs the LOCAL branch tip.

1. `fetch` — updates remote-tracking refs (prunes refs for branches deleted
   on origin by default; `prune: false` opts out).
2. `sync_branch {repo, branch}` — fast-forwards the local branch to its
   upstream tracking ref. Fast-forward only: refuses diverged branches
   (ahead and behind) and dirty worktrees (branch checked out).
3. `pull {repo, branch, base_sha}` — now diffs the updated local tip. The
   response carries `upstream`/`ahead`/`behind`: `behind > 0` means the
   local branch still lags origin (repeat fetch + sync_branch). The patch
   format is unchanged: stream, `git apply`, commit, verify tree hash.
4. `delete_local_branch {repo, branch}` — optional cleanup of the merged
   source branch on the host. Guarded: refuses unless the branch's content
   is contained in the default branch (trial merge against
   `origin/<default>`, or the local default for no-origin repos); refuses
   the checked-out branch, the default branch, and backup refs. Carries an
   advisory `note` when the branch still exists on origin.

## Security notes for harness authors

- Capability URLs are credentials: 256-bit random tokens, single-use,
  TTL-bound, bound to token ID + repo + operation (server-side). Treat
  them like the bearer secret; never log them in full.
- **The capability URL is the sole credential for data-plane transfers** —
  no `Authorization` header is required or checked on `/dp/upload/*` and
  `/dp/download/*`. This lets connector-managed MCP clients (which hold
  the bearer secret internally and never expose it to the agent) stream
  transfers. `/mcp` itself still requires the bearer secret.
- The TTL bounds only the window before the transfer **starts**: a
  download capability is consumed before the first byte is streamed, and
  an upload claim extends the capability's (and its pending request's)
  expiry, so a transfer already in progress never fails on TTL expiry.
- Data-plane endpoints keep Origin validation (browser cross-origin
  requests are rejected) and are rate-limited per client IP+token for
  requests carrying a live capability; invalid requests share a coarser
  per-IP budget.
- Uploaded bytes must match the sha256 declared in the authenticated MCP
  call, so a stolen upload URL cannot inject arbitrary content; audit
  events record the capability's bound token ID, digest, and size — never
  content, never full URLs.
- Uploads are byte-capped at the HTTP layer; send exactly the declared
  size.

## Reference implementation

Two stdlib-only Python artifacts implement this contract (Windows/macOS/Linux,
Python 3.8+):

- The agent skill [`skills/git-broker-client`](../skills/git-broker-client/SKILL.md)
  ships [`scripts/harness.py`](../skills/git-broker-client/scripts/harness.py)
  with `put`/`get` subcommands for capability-URL transfers (streamed
  uploads, sha256/size-verified downloads) — this is what an agent runs.
- [`reference-harness.py`](reference-harness.py) (this directory) is an
  operator smoke test that runs the full loop above against a running broker
  to validate a setup. See the README's *Getting started* for when and how to
  run it — note it applies commits to the host branch, so use a disposable
  repo or a throwaway branch.
