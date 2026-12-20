#!/usr/bin/env python3
"""Reference client harness for git-broker-mcp.

Demonstrates the harness contract: the model only ever sees metadata,
shas, and match/mismatch results; this script (the harness) performs all
uploads and downloads. Stdlib only.

Full loop demonstrated against a running broker:
  verify -> local work -> git format-patch -> apply_commits metadata call
  -> streamed upload (PUT per patch) -> retry with request_state -> verify
  -> pull via download URL -> local git apply -> tree-hash verification.

Usage:
  python reference-harness.py --url http://127.0.0.1:8765 \
      --secret <writer-token-secret> --repo org/app --workdir /path/to/clone

The workdir must be a git clone whose history matches the host branch
(the demo commits one file change on top of the current HEAD).
"""

import argparse
import hashlib
import json
import subprocess
import sys
import urllib.request
import urllib.error


class Broker:
    def __init__(self, url, secret):
        self.url = url.rstrip("/")
        self.secret = secret
        self.session = None
        self.next_id = 1

    def _post(self, path, payload, session=True):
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
        with urllib.request.urlopen(req) as res:
            session_id = res.headers.get("Mcp-Session-Id")
            if session_id:
                self.session = session_id
            body = res.read().decode()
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
                "clientInfo": {"name": "reference-harness", "version": "0"},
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

    def put(self, url, data):
        req = urllib.request.Request(
            url, data=data, method="PUT",
            headers={"Authorization": "Bearer " + self.secret},
        )
        with urllib.request.urlopen(req) as res:
            return res.status

    def get(self, url):
        req = urllib.request.Request(
            url, headers={"Authorization": "Bearer " + self.secret})
        with urllib.request.urlopen(req) as res:
            return res.read(), res.headers


def git(workdir, *args, input=None):
    return subprocess.run(
        ["git", *args], cwd=workdir, input=input,
        capture_output=True, check=True).stdout.decode()


def git_bytes(workdir, *args):
    """git with raw byte output (patches can contain binary payloads)."""
    return subprocess.run(
        ["git", *args], cwd=workdir,
        capture_output=True, check=True).stdout


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", required=True)
    ap.add_argument("--secret", required=True)
    ap.add_argument("--repo", required=True)
    ap.add_argument("--workdir", required=True)
    ap.add_argument("--branch", default="main")
    args = ap.parse_args()

    broker = Broker(args.url, args.secret)
    broker.connect()
    print("connected; session:", broker.session)

    # 1. verify current state (model sees shas only).
    tree = git(args.workdir, "rev-parse", "HEAD^{tree}").strip()
    v = broker.call("verify", {
        "repo": args.repo, "branch": args.branch,
        "head_tree_sha": tree, "dirty": False,
    })
    print("verify before work: match =", v.get("match"), "host head =", v["host"]["head_sha"])
    base_sha = v["host"]["head_sha"]

    # 2. local work (the model's agent would do this; the demo does one
    # commit touching one file).
    with open(f"{args.workdir}/harness-demo.txt", "w") as f:
        f.write("written by the reference harness\n")
    git(args.workdir, "add", "harness-demo.txt")
    git(args.workdir, "commit", "-q", "-m", "harness demo commit")
    new_sha = git(args.workdir, "rev-parse", "HEAD").strip()

    # 3. format-patch -> metadata only. Patch bytes stay on disk.
    # --binary so binary files survive; keep raw bytes (no decode/encode
    # roundtrip, which would corrupt non-UTF-8 payloads).
    patch_bytes = git_bytes(args.workdir, "format-patch", "-1", "--stdout", "--binary", new_sha)
    patches = [patch_bytes]  # one entry per commit, indexed like the metadata
    digest = hashlib.sha256(patch_bytes).hexdigest()

    # 4. apply_commits metadata call -> upload_required.
    req = broker.call("apply_commits", {
        "repo": args.repo, "branch": args.branch, "base_sha": base_sha,
        "commits": [{
            "message": "harness demo commit",
            "patch": {"name": "harness-demo.diff", "size": len(patch_bytes), "sha256": digest},
        }],
    })
    if req.get("status") != "upload_required":
        raise RuntimeError(f"expected upload_required, got {req}")
    print("upload_required; request_state:", req["request_state"][:8] + "...")

    # 5. harness streams each patch's bytes to its own capability URL.
    for u in req["uploads"]:
        data = patches[u["patch_index"]]
        status = broker.put(u["url"], data)
        print(f"uploaded patch {u['patch_index']} ({u['name']}): HTTP {status}")

    # 6. retry with request_state -> applied.
    applied = broker.call("apply_commits", {
        "repo": args.repo, "request_state": req["request_state"],
    })
    print("applied:", applied.get("applied"), "commits; host head:", applied.get("head_sha"))

    # 7. verify again: tree hashes must match.
    new_tree = git(args.workdir, "rev-parse", "HEAD^{tree}").strip()
    v2 = broker.call("verify", {
        "repo": args.repo, "branch": args.branch,
        "head_tree_sha": new_tree, "dirty": False,
    })
    print("verify after apply: match =", v2.get("match"))
    if not v2.get("match"):
        sys.exit("verification failed")

    # 8. pull via download URL (no changes expected right after apply).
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
