#!/usr/bin/env python3
"""Reference validation harness for git-broker-mcp.

Companion to docs/client-harness.md: an operator smoke test that proves a
running broker's data plane works end to end. The agent-facing transfer
tools (put/get) ship with the git-broker-client skill; this script is the
validation loop, not part of the skill.

Demonstrates the harness contract: the model only ever sees metadata,
shas, and match/mismatch results; this script performs all uploads and
downloads. Stdlib only — runs on Windows, macOS, and Linux with any
Python 3.8+.

Full loop against a running broker:
  verify base -> format-patch the commit range -> apply_commits metadata
  call -> streamed upload (PUT per patch) -> retry with request_state ->
  verify -> pull via download URL -> tree-hash verification.

Usage:
  python reference-harness.py --url http://127.0.0.1:8765 \
      --secret <writer-token-secret> --repo github.com/org/app --workdir /path/to/clone \
      [--branch main] [--base <sha-or-ref>]

With --base, replays the existing commits <base>..HEAD; without it, creates
one demo commit on top of the current HEAD first. The workdir must be a git
clone whose base content matches the host branch tip (the tree hash is the
content identity linking the two histories — host and client commit shas
differ by design because the host re-authors).

Capability URLs are credentials: single-use, short-lived, bound to token +
repo + operation. Treat them like the bearer secret; never log them in full.
The capability URL is the sole credential for data-plane transfers — the
--secret below is only used for the MCP tool calls, never for the PUT/GET
streams.
"""

import argparse
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import urllib.request
import urllib.error


# Seconds per blocking socket operation (connect/read/write). Generous on
# purpose: slow links must not be cut off mid-transfer, but a peer that
# stalls completely cannot hang the harness forever.
HTTP_TIMEOUT = 300

# Fallback read ceiling when no Content-Length bounds the response
# (1 GiB — above every default broker artifact cap).
DEFAULT_MAX_BYTES = 1 << 30

READ_CHUNK = 64 * 1024


def http_put(url, fileobj):
    """Stream a file object to a capability URL (data-plane upload).

    http.client sends file objects in 8 KiB blocks and derives
    Content-Length from the file size, so the broker's up-front oversize
    rejection still applies and the file is never held in memory whole.
    No Authorization header: the capability URL is the sole credential.
    """
    req = urllib.request.Request(url, data=fileobj, method="PUT")
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as res:
        return res.status


def http_get(url):
    """Download raw bytes from a capability URL (data-plane download).

    The read is bounded by the broker's Content-Length header (else a
    generous built-in ceiling), so a malicious or broken peer cannot
    exhaust this machine's memory; a response that ends early relative to
    its Content-Length is rejected as truncated.
    """
    req = urllib.request.Request(url)
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as res:
        advertised = res.headers.get("Content-Length")
        bound = DEFAULT_MAX_BYTES
        if advertised is not None:
            try:
                bound = int(advertised)
            except ValueError:
                pass
        chunks = []
        remaining = bound + 1  # one extra byte detects overflow
        while remaining > 0:
            chunk = res.read(min(READ_CHUNK, remaining))
            if not chunk:
                break
            chunks.append(chunk)
            remaining -= len(chunk)
        data = b"".join(chunks)
        if len(data) > bound:
            raise ValueError(f"response exceeds the expected size ({bound} bytes)")
        if advertised is not None and len(data) != int(advertised):
            raise ValueError(f"truncated response: got {len(data)} of {advertised} bytes")
        return data, res.headers


class Broker:
    """Minimal Streamable HTTP MCP client for the broker (metadata only)."""

    def __init__(self, url, secret):
        self.url = url.rstrip("/")
        self.secret = secret
        self.session = None
        self.next_id = 1

    def _post(self, path, payload, session=True, _retried=False):
        req = urllib.request.Request(
            self.url + path,
            data=json.dumps(payload).encode(),
            method="POST",
            headers={
                "Authorization": "Bearer " + self.secret,
                "Content-Type": "application/json",
                "Accept": "application/json, text/event-stream",
                **({"Mcp-Session-Id": self.session} if session and self.session else {}),
            },
        )
        try:
            with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as res:
                session_id = res.headers.get("Mcp-Session-Id")
                if session_id:
                    self.session = session_id
                body = res.read().decode()
        except urllib.error.HTTPError as e:
            if e.code == 404 and session and self.session and not _retried:
                # The broker closed the session (idle expiry): per the MCP
                # specification, re-initialize and retry the request once.
                self.session = None
                self.connect()
                return self._post(path, payload, session, _retried=True)
            raise
        if not body.strip():
            # e.g. 202 Accepted with no content for notifications.
            return {}
        # Streamable HTTP answers may be SSE; extract the data: payloads.
        if body.lstrip().startswith("data:") or "\ndata:" in body:
            for line in body.splitlines():
                if line.startswith("data:"):
                    return json.loads(line[len("data:"):].strip())
            raise RuntimeError("no data: line in SSE response")
        return json.loads(body)

    def connect(self):
        res = self._post("/mcp", {
            "jsonrpc": "2.0", "id": self.next_id, "method": "initialize",
            "params": {
                "protocolVersion": "2025-06-18",
                "capabilities": {},
                "clientInfo": {"name": "git-broker-harness", "version": "1"},
            },
        }, session=False)
        self.next_id += 1
        self._post("/mcp", {"jsonrpc": "2.0", "method": "notifications/initialized"})
        return res

    def call(self, tool, arguments):
        res = self._post("/mcp", {
            "jsonrpc": "2.0", "id": self.next_id, "method": "tools/call",
            "params": {"name": tool, "arguments": arguments},
        })
        self.next_id += 1
        result = res.get("result", {})
        if result.get("isError"):
            text = "".join(c.get("text", "") for c in result.get("content", []))
            raise RuntimeError(f"{tool} failed: {text}")
        return result.get("structuredContent", {})

    def put(self, url, path):
        """Stream the file at `path` to an upload capability URL."""
        with open(path, "rb") as f:
            return http_put(url, f)

    def get(self, url):
        return http_get(url)


def git(workdir, *args):
    return subprocess.run(
        ["git", *args], cwd=workdir,
        capture_output=True, check=True).stdout.decode()


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--url", required=True, help="broker base URL, e.g. http://127.0.0.1:8765")
    ap.add_argument("--secret", required=True, help="broker token secret (bearer)")
    ap.add_argument("--repo", required=True, help="broker repo ID, e.g. github.com/org/app (use the ID from list_repos verbatim)")
    ap.add_argument("--workdir", required=True, help="path to the client clone")
    ap.add_argument("--branch", default="main")
    ap.add_argument("--base", help="replay the existing commits <base>..HEAD instead of creating a demo commit")
    args = ap.parse_args()

    broker = Broker(args.url, args.secret)
    broker.connect()
    print("connected; session:", broker.session)

    # 1. Decide the local base: the user's --base, or a fresh demo commit
    # on top of the current HEAD.
    if args.base:
        base_local = git(args.workdir, "rev-parse", args.base).strip()
    else:
        demo_file = os.path.join(args.workdir, "harness-demo.txt")
        with open(demo_file, "w") as f:
            f.write("written by the reference harness\n")
        git(args.workdir, "add", "harness-demo.txt")
        git(args.workdir, "commit", "-q", "-m", "harness demo commit")
        base_local = git(args.workdir, "rev-parse", "HEAD~1").strip()

    # 2. Verify the base content against the host branch. On match, the
    # host head sha is the apply_commits base_sha.
    base_tree = git(args.workdir, "rev-parse", base_local + "^{tree}").strip()
    v = broker.call("verify", {
        "repo": args.repo, "branch": args.branch,
        "head_tree_sha": base_tree, "dirty": False,
    })
    print("verify base: match =", v.get("match"), "host head =", v["host"]["head_sha"])
    if not v.get("match"):
        sys.exit("base content does not match the host branch tip; nothing to apply")
    base_sha = v["host"]["head_sha"]

    # 3. format-patch the range base..HEAD, one file per commit. Patch
    # bytes stay on disk; only metadata (name/size/sha256/message) crosses
    # the tool call.
    with tempfile.TemporaryDirectory() as tmpdir:
        git(args.workdir, "format-patch", "--binary", "-o", tmpdir,
            base_local + "..HEAD")
        patch_files = sorted(
            os.path.join(tmpdir, n) for n in os.listdir(tmpdir)
            if n.endswith(".patch"))
        raw = git(args.workdir, "log", "--format=%B%x00", base_local + "..HEAD")
        messages = [m.strip("\n") for m in raw.split("\x00") if m.strip()]
        messages.reverse()  # git log is newest-first; patch files oldest-first
        if len(patch_files) != len(messages):
            sys.exit(f"patch/message count mismatch: {len(patch_files)} vs {len(messages)}")
        if not patch_files:
            sys.exit("no commits in range; nothing to apply")
        commits = []
        for path, msg in zip(patch_files, messages):
            with open(path, "rb") as f:
                data = f.read()
            commits.append({
                "message": msg,
                "patch": {
                    "name": os.path.basename(path),
                    "size": len(data),
                    "sha256": hashlib.sha256(data).hexdigest(),
                },
            })

        # 4. apply_commits metadata call -> upload_required.
        req = broker.call("apply_commits", {
            "repo": args.repo, "branch": args.branch, "base_sha": base_sha,
            "commits": commits,
        })
        if req.get("status") != "upload_required":
            raise RuntimeError(f"expected upload_required, got {req}")
        print(f"upload_required for {len(commits)} commit(s); request_state:",
              req["request_state"][:8] + "...")

        # 5. Stream each patch from disk to its own capability URL.
        for u in req["uploads"]:
            status = broker.put(u["url"], patch_files[u["patch_index"]])
            print(f"uploaded patch {u['patch_index']} ({u['name']}): HTTP {status}")

        # 6. Retry with request_state -> applied.
        applied = broker.call("apply_commits", {
            "repo": args.repo, "request_state": req["request_state"],
        })
        print("applied:", applied.get("applied"), "commits; host head:",
              applied.get("head_sha"))

    # 7. Verify again: tree hashes must match.
    new_tree = git(args.workdir, "rev-parse", "HEAD^{tree}").strip()
    v2 = broker.call("verify", {
        "repo": args.repo, "branch": args.branch,
        "head_tree_sha": new_tree, "dirty": False,
    })
    print("verify after apply: match =", v2.get("match"))
    if not v2.get("match"):
        sys.exit("verification failed")

    # 8. Pull via download URL (no changes expected right after apply).
    pull = broker.call("pull", {
        "repo": args.repo, "branch": args.branch, "base_sha": applied["head_sha"],
    })
    print("pull changed:", pull.get("changed"))
    if pull.get("changed") and pull.get("download"):
        data, headers = broker.get(pull["download"]["url"])
        got = hashlib.sha256(data).hexdigest()
        assert got == pull["download"]["sha256"], "download digest mismatch"
        print(f"downloaded {len(data)} bytes, sha256 verified:", got[:12] + "...")

    print("harness loop complete; the model only ever saw metadata and shas.")


if __name__ == "__main__":
    main()
