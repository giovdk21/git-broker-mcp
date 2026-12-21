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

## Upload flow (`apply_commits`)

1. Model calls `apply_commits` with commit **metadata** only:
   `{repo, branch, base_sha, commits: [{message, patch: {name, size, sha256}}]}`.
2. Broker validates the metadata (ACL, size limits, digest format) and
   answers `status: "upload_required"` with a `request_state` and one
   single-use upload URL per patch (TTL ≈ 5 min).
3. **Harness** streams each patch file from disk to its URL:
   `PUT <url>` with the same `Authorization: Bearer <secret>` header,
   raw bytes as the body.
4. Model retries `apply_commits` with `{repo, request_state}` (branch,
   base_sha, commits are ignored on retry — the server-side pending
   request is authoritative).
5. Broker verifies every upload's sha256 and size against the declared
   metadata, then runs the patch hardening and apply loop
   unchanged. The `base_sha` concurrency guard is checked **at retry
   time**.
6. Any failure (digest mismatch, diverged base, patch rejected) consumes
   the request state: the client re-submits metadata for fresh URLs.

## Download flow (`pull`, `diff` with `want_patch`, `show_file` with `want_content`)

1. Model calls the tool; the result carries `download: {url, expires_at,
   sha256, size}` (TTL ≈ 60 s, single-use).
2. **Harness** streams `GET <url>` (same bearer header) to a local file.
3. Harness verifies the sha256 and size against the declared values,
   then hands the model only "saved to `<path>`, N bytes, sha256 verified".
4. For `pull`: the harness applies the patch locally (`git apply`), commits,
   and re-verifies via tree hash against `head_tree_sha`.

## Security notes for harness authors

- Capability URLs are credentials: 256-bit random tokens, single-use,
  TTL-bound, bound to token ID + repo + operation. Treat them like the
  bearer secret; never log them in full.
- Uploads are byte-capped at the HTTP layer; send exactly the declared
  size.
- Data-plane endpoints sit behind the same bearer auth and Origin
  validation as `/mcp`.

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
