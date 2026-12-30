# Known limitations

Deliberate limits of git-broker-mcp. None of these are bugs; each is a
scoped decision with a documented reason. Possible future explorations are
noted where they exist.

## Clients and sessions

- **One agent per repo at a time.** Several clients and tokens can share a
  broker concurrently — the per-repo mutex serializes individual operations,
  so concurrent requests cannot corrupt a repo — but workflows on the SAME
  repo are not coordinated across clients: plan for different agents to work
  on different repos. A token determines permissions only; repo-local state
  (for example the git author identity set via `set_repo_identity`) is shared
  by every token that can access the repo.
- **MCP sessions idle-expire after 4 hours.** A session with no request in
  flight for 4 hours is closed server-side, and requests carrying its ID
  then get HTTP 404 "session not found". Per the MCP specification the
  client must send a fresh `initialize` and retry; most clients do this
  automatically, but some SDK versions surface the 404 as an error instead
  — a client that suddenly fails with "session not found" needs a
  reconnect. Long-running tool calls are unaffected: the idle timer pauses
  while a request is in flight, and closing a session releases any stream
  held open on it. The same 404 + re-initialize path applies when a request
  carries a session ID together with a different token than the one that
  created the session: a session ID is valid only with its creating token.
- **Rate limits.** The MCP endpoint allows 120 authenticated requests per
  token per sliding minute and 30 failed bearer attempts per client IP per
  minute; the data plane allows 120 requests per IP+token per minute for
  requests carrying a live capability and 60 per client IP per minute for
  invalid requests. Once a budget is spent the endpoint answers 429 — wait
  for the window to slide and retry. Behind a reverse proxy all requests
  arrive from the proxy's IP, so same-token clients and the failed-auth
  budget are shared (see docs/reverse-proxy.md).

## Tool surface (by design)

- **No `stash`, `reset --hard`, `rebase`, or arbitrary ref manipulation.**
  The tool surface is one narrow tool per operation; anything not listed in
  the README does not exist. History rewriting on the host would break the
  dual-history sync model. The one narrow, guarded ref operation that does
  exist is `delete_local_branch` (below) — it deletes a local ref only,
  never rewrites history, and is reflog-recoverable.
- **`delete_local_branch` only cleans branches merged into the default
  branch** (ADR 0022). Branches merged into non-default targets (release
  branches) cannot be cleaned via the tool in v1 — delete those on the host
  with plain git. The tool's guards (content check anchored to
  `origin/<default>`, no target input) are documented in its description
  and ADR 0022.
- **No force-push, ever.** The broker never rewrites published history: the
  `push` tool has no force flag, so git's fast-forward-only default applies.
  A non-fast-forward push means the host branch moved on — recover via
  `fetch`/`pull`/`verify`, or the operator runs `git push --force` on the
  host directly, out of band and deliberate.
- **`rewrite_unpushed_identity`'s "unpublished" set depends on fetch
  recency** (ADR 0021). "Unpublished" means not reachable from any
  remote-tracking ref *as of the last fetch* — after a squash/rebase merge
  plus branch deletion on origin, a pruned fetch makes the abandoned
  commits rewrite-eligible (they are reachable from no origin branch; the
  plan-first confirm flow shows exactly what would be rewritten). The
  prune default itself and its opt-outs are documented in the `fetch` tool
  description and `configuration.md`.
- **Forge-side merges leave the broker-local target branch stale** (ADR
  0022). `fetch` updates tracking refs only, and `pull` diffs the LOCAL
  branch tip — after any merge on the forge (via `merge_pr` or a human on
  the web UI, any merge method), run `fetch` → `sync_branch <target>` →
  `pull`. `pull` reports `upstream`/`ahead`/`behind`; `behind > 0` means
  the local branch still lags origin. `sync_branch` is fast-forward only
  and refuses diverged branches (ahead and behind) — resolve those on the
  host with plain git.
- **Commit signing is not supported.** The broker pins `commit.gpgsign=false`
  on every commit it creates (`apply_commits`, `bootstrap_import`) and holds
  no signing key, so repos that *require* signed commits (GitHub "Require
  signed commits" branch protection, GitLab "Reject unsigned commits" push
  rule) reject broker pushes — outside the workflow this tool targets.
  Related edge: `rewrite_unpushed_identity` preserves all commit headers
  byte-for-byte, including `gpgsig`, so a rewritten commit that was signed
  keeps a signature that no longer verifies — don't run the rewrite where
  signature validity matters. Possible future exploration: a broker-held
  signing key signing host-side commits (would need a superseding ADR).
- **Repos without an origin remote are local-only.** A host clone with no
  `origin` is still discovered (the repo ID becomes
  `no-remote/<relative path under the scan root>`, or
  `no-remote/<root folder name>` for a repo sitting directly at a scan root)
  and fully usable for local
  operations — the read
  tools, `apply_commits`, the branch tools, `verify`, and `pull` (which
  diffs two local host commits and never touches the network, so operator
  commits made directly on the host reach the client). `fetch` and `push`
  fail with a clear `no_remote` error, and forge tools are unsupported
  (forge `none`). Add an origin remote on the host to enable sync;
  `list_repos` advertises `has_origin` so clients see this upfront. Until
  then `rewrite_unpushed_identity` remains usable: with no remote-tracking
  refs the entire current-branch history counts as unpushed (plan-first,
  backup ref, per-call cap) — the pre-first-push wrong-email fix.
- **Repo ID slugs keep their case; only the host is lowercased.** On
  case-insensitive forges (GitHub and GitLab, where `Org/Repo` and
  `org/repo` are the same repo and cannot coexist), two origin URLs that
  differ only in slug case yield two distinct IDs: the dedup will not merge
  them and each casing needs its own grant. Use the origin URL exactly as
  the forge provides it.
- **Some origin spellings do not yield a remote identity.** Origins with
  non-canonical percent-encoding (e.g. `https://github.com/org%2Fapp.git`,
  which decodes to the same path as `org/app`) are rejected by the parser and
  the repo falls back to a `no-remote/<path>` ID with forge `none`, rather
  than colliding with the plain origin's identity. scp-like SSH forms with
  bracketed IPv6 literals (`git@[::1]:org/app.git`) are a pre-existing parser
  limitation: the scp-like host pattern cannot match brackets, so the origin
  misparses into a malformed ID — use the URL form instead
  (`ssh://git@[::1]/org/app.git`), which parses correctly.
- **Downstream sync (host → client) is patch-based.** The broker computes the
  diff between host-old and host-new trees and hands out a download URL; the
  client applies it locally and re-verifies via tree hash. Native git-object
  transfer / broker-as-origin is a possible future exploration (blocked for now by
  unrelated-histories on pull).
- **No hot-reload.** Config changes require restarting `serve` — deliberate,
  keeps the running server's security posture immutable.
- **Bootstrap into a non-empty repo is refused** without an explicit
  override; the override snapshots existing refs to
  `refs/heads/backup/pre-bootstrap-<timestamp>` first.
- **`.gitmodules` is read-only through the broker.** Write paths (patches
  and archive imports) refuse any path with a `.gitmodules` segment,
  case-insensitive — the file configures submodule URLs and update commands,
  which a submitted change must never create or modify (submodule gitlinks
  are refused too, so submodules are unsupported by design). Operators
  manage submodules directly on the host with plain git; `show_file`,
  `diff` and `clone_repo` still read and export an existing `.gitmodules`.
  Consequence: bootstrapping a repo whose tree contains a `.gitmodules`
  (for example re-importing a `clone_repo` export of a submodule-using
  repo) is refused.
- **Very large trees need a raised `archive.max_entries`.** Archive imports
  refuse trees with more than `archive.max_entries` tar entries (default
  100,000 — files, directories, symlinks and metadata headers alike), and
  cap the total decompressed bytes read at a value derived from
  `archive.total_max_mb` plus a per-entry allowance. Both bounds exist
  because empty entries and metadata headers cost work without adding
  content bytes. Repos beyond the defaults import fine once the operator
  raises the knobs in the config file.
- **Backup snapshots are broker-internal and retained boundedly** (ADR
  0018). Client tools refuse branch/ref names inside `refs/heads/backup/`
  and `list_branches` hides it; operators keep full access with plain git
  on the host. Retention: the newest 10 snapshot events are kept forever;
  events beyond those are pruned once older than 15 days, when a new
  snapshot is created (a dormant repo is never pruned). To clean up
  manually on the host: list with
  `git for-each-ref --format='%(refname)' refs/heads/backup`, then
  `git update-ref -d <refname>` per ref.
- **Binary files are size-capped, and Git LFS is not supported.**
  `apply_commits` caps each binary section's *result* size at 100 MiB per
  file and 1 GiB per call (100 MiB matches GitHub's hard block on pushes).
  Because git binary payloads are zlib-deflated, a small compressed patch
  can inflate on apply — the cap is enforced on the extracted result size
  (literal header / delta `dst_size`), not on the compressed bytes, which
  are separately capped at 128 MiB/patch and 256 MiB/call. The reverse
  (pre-image) payload block's declared sizes are capped the same way —
  100 MiB per file, in a separate 1 GiB per-call sum — so a patch whose
  pre-image file exceeds 100 MiB is refused even when the result is
  smaller. New binary files
  are therefore limited to roughly 99 MiB by the compressed cap. Patches
  must be generated with `git format-patch --binary` (full-index payloads);
  `Binary files ... differ` sections without payloads are rejected. Large
  media belongs in Git LFS or outside the repo — neither is supported here.

## Forge tier

- **`merge_pr`'s `delete_branch: false` cannot guarantee a branch survives
  on GitHub.** The repo setting "Automatically delete head branches" is
  enforced server-side and wins even over an explicit `false`
  (cli/cli#11508; GitHub docs) — disable the repo setting if you need that
  guarantee. Flag semantics on both forges follow the official gh/glab
  documentation; the exact flags passed are listed in the tool description
  and `configuration.md`.
- **Forge CLI availability is a startup snapshot.** `gh`/`glab` are
  auto-discovered at serve startup (PATH or `forge.*_binary`); resolution
  caches failures, so installing a CLI while the broker runs requires a
  restart before `list_repos` advertises it and merge-tier tools can use it.
- **Binary presence ≠ auth.** `forge_cli_available` means the binary was
  found; credential auth is verified per call (`gh/glab auth status`
  preflight, cached on success only). A repo can advertise an available CLI
  whose credential lacks the scope for a given operation — that surfaces as
  `forge_denied` with an operator-actionable message.
- **Deferred forge features:** reply-to-review-thread, CI log retrieval via
  the data plane, thread resolve/unresolve.
- **`create_pr` is GitHub-only and `create_mr` GitLab-only** (each points at
  the other on the wrong forge); the rest of the merge tier is
  forge-agnostic.

## Platform notes

- **Config mode `0600` is enforced on POSIX only.** Windows ACLs do not map
  to mode bits — keep the config inside the user profile (the default
  location does).
- **SIGTERM exists only on POSIX.** On Windows, Ctrl-C is handled; a Git
  Bash `kill` is `TerminateProcess` and cannot be caught.
