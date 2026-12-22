#!/usr/bin/env python3
"""Client harness for git-broker-mcp, bundled with the git-broker-client skill.

The model only ever sees metadata, shas, and match/mismatch results; this
script (the harness) performs all bulk uploads and downloads over the
broker's data plane. Stdlib only — runs on Windows, macOS, and Linux with
any Python 3.8+.

Subcommands:
  put   --url <capability-url> [--secret <token-secret>] --file <patch-file>
        Stream a local file to a single-use upload capability URL (PUT).
        The file is streamed from disk in 8 KiB blocks with Content-Length
        set from the file size — it is never loaded into memory whole.
  get   --url <capability-url> [--secret <token-secret>] --out <file>
        [--sha256 <hex>] [--size <bytes>]
        Download from a single-use download capability URL, verify the
        sha256/size when given, and write the bytes to --out.

The capability URL is the sole credential for these transfers — no
Authorization header is needed. --secret is accepted for backward
compatibility with older brokers that required a bearer header on data-plane
endpoints; current brokers ignore it.

Capability URLs are credentials: single-use, short-lived, bound to token +
repo + operation. Treat them like the bearer secret; never log them in full.

For an end-to-end validation loop against a running broker (operator smoke
test), see docs/reference-harness.py in the git-broker-mcp repository.
"""

import argparse
import hashlib
import os
import sys
import urllib.request
import urllib.error


def http_put(url, secret, fileobj):
    """Stream a file object to a capability URL (data-plane upload).

    http.client sends file objects in 8 KiB blocks and derives
    Content-Length from the file size, so the broker's up-front oversize
    rejection still applies and the file is never held in memory whole.
    The capability URL is the credential; the bearer header is only sent
    when a secret is given (older brokers required it).
    """
    headers = {}
    if secret:
        headers["Authorization"] = "Bearer " + secret
    req = urllib.request.Request(
        url, data=fileobj, method="PUT", headers=headers,
    )
    with urllib.request.urlopen(req) as res:
        return res.status


def http_get(url, secret):
    """Download raw bytes from a capability URL (data-plane download)."""
    headers = {}
    if secret:
        headers["Authorization"] = "Bearer " + secret
    req = urllib.request.Request(url, headers=headers)
    with urllib.request.urlopen(req) as res:
        return res.read(), res.headers


def cmd_put(args):
    size = os.path.getsize(args.file)
    with open(args.file, "rb") as f:
        status = http_put(args.url, args.secret, f)
    print(f"uploaded {size} bytes from {args.file}: HTTP {status}")


def cmd_get(args):
    data, _ = http_get(args.url, args.secret)
    digest = hashlib.sha256(data).hexdigest()
    if args.sha256 and digest != args.sha256.lower():
        sys.exit(f"sha256 mismatch: got {digest}, expected {args.sha256}")
    if args.size is not None and len(data) != args.size:
        sys.exit(f"size mismatch: got {len(data)} bytes, expected {args.size}")
    with open(args.out, "wb") as f:
        f.write(data)
    verified = "sha256 verified" if args.sha256 else "no digest given"
    print(f"saved to {args.out}, {len(data)} bytes, {verified}: {digest[:12]}...")


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = ap.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("put", help="stream a local file to an upload capability URL")
    p.add_argument("--url", required=True, help="single-use upload capability URL")
    p.add_argument("--secret", default="", help="optional bearer secret (only needed by older brokers; ignored by current ones)")
    p.add_argument("--file", required=True, help="local file to upload")
    p.set_defaults(func=cmd_put)

    p = sub.add_parser("get", help="download from a download capability URL")
    p.add_argument("--url", required=True, help="single-use download capability URL")
    p.add_argument("--secret", default="", help="optional bearer secret (only needed by older brokers; ignored by current ones)")
    p.add_argument("--out", required=True, help="local path to write the bytes to")
    p.add_argument("--sha256", help="expected sha256 hex digest (verified before writing)")
    p.add_argument("--size", type=int, help="expected byte size (verified before writing)")
    p.set_defaults(func=cmd_get)

    args = ap.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
