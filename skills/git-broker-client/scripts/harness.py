#!/usr/bin/env python3
"""Client harness for git-broker-mcp, bundled with the git-broker-client skill.

The model only ever sees metadata, shas, and match/mismatch results; this
script (the harness) performs all bulk uploads and downloads over the
broker's data plane. Stdlib only — runs on Windows, macOS, and Linux with
any Python 3.8+.

Subcommands:
  put   --url <capability-url> --file <patch-file>
        Stream a local file to a single-use upload capability URL (PUT).
        The file is streamed from disk in 8 KiB blocks with Content-Length
        set from the file size — it is never loaded into memory whole.
  get   --url <capability-url> --out <file>
        [--sha256 <hex>] [--size <bytes>]
        Download from a single-use download capability URL, verify the
        sha256/size when given, and write the bytes to --out.
        Streams to disk in chunks (memory stays bounded whatever the
        peer claims); aborts early if the byte count exceeds --size or
        the broker's Content-Length header.

The capability URL is the sole credential for these transfers — no
Authorization header or any other secret is needed or accepted.

Capability URLs are credentials: single-use, short-lived, bound to token +
repo + operation. Never log them in full, never echo them in responses.

For an end-to-end validation loop against a running broker (operator smoke
test), see docs/reference-harness.py in the git-broker-mcp repository.
"""

import argparse
import hashlib
import os
import sys
import urllib.request
import urllib.error

# Seconds per blocking socket operation (connect/read/write). Generous on
# purpose: slow links (e.g. weak wifi) must not be cut off mid-transfer,
# but a peer that stalls completely cannot hang the harness forever.
HTTP_TIMEOUT = 300

# Fallback read ceiling when neither --size nor a Content-Length header
# bounds the response (1 GiB — above every default broker artifact cap).
DEFAULT_MAX_BYTES = 1 << 30

READ_CHUNK = 64 * 1024


def http_put(url, fileobj):
    """Stream a file object to a capability URL (data-plane upload).

    http.client sends file objects in 8 KiB blocks and derives
    Content-Length from the file size, so the broker's up-front oversize
    rejection still applies and the file is never held in memory whole.
    The capability URL is the sole credential; no Authorization header.
    """
    req = urllib.request.Request(url, data=fileobj, method="PUT")
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as res:
        return res.status


def http_get(url, out_path, max_bytes=None, expected_sha=None):
    """Download from a capability URL straight to disk.

    The response is streamed to `out_path + ".part"` in 64 KiB chunks —
    never buffered whole — while sha256 and the byte count are computed
    incrementally, so a malicious or broken peer cannot exhaust this
    machine's memory no matter what size it claims. Reading stops with an
    error as soon as the byte count exceeds `max_bytes` (the --size flag),
    else the broker's Content-Length header, else a generous built-in
    ceiling; a response that ends early relative to its Content-Length is
    rejected as truncated. The digest and size are verified against
    `expected_sha` / `max_bytes` before the .part file is renamed to
    `out_path`; on any failure the .part file is removed, so `out_path`
    never holds partial or unverified data. Returns (sha256_hex, size,
    headers); raises ValueError on any violation.
    """
    req = urllib.request.Request(url)
    part_path = out_path + ".part"
    digest = hashlib.sha256()
    size = 0
    try:
        with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as res:
            advertised = res.headers.get("Content-Length")
            bound = max_bytes
            if bound is None and advertised is not None:
                try:
                    bound = int(advertised)
                except ValueError:
                    bound = None
            if bound is None:
                bound = DEFAULT_MAX_BYTES
            with open(part_path, "wb") as out:
                while True:
                    chunk = res.read(READ_CHUNK)
                    if not chunk:
                        break
                    size += len(chunk)
                    if size > bound:
                        raise ValueError(f"response exceeds the expected size ({bound} bytes)")
                    digest.update(chunk)
                    out.write(chunk)
            if max_bytes is None and advertised is not None and size != int(advertised):
                raise ValueError(f"truncated response: got {size} of {advertised} bytes")
            if max_bytes is not None and size != max_bytes:
                raise ValueError(f"size mismatch: got {size} bytes, expected {max_bytes}")
            hexdigest = digest.hexdigest()
            if expected_sha and hexdigest != expected_sha.lower():
                raise ValueError(f"sha256 mismatch: got {hexdigest}, expected {expected_sha}")
            headers = res.headers
        os.replace(part_path, out_path)
        return hexdigest, size, headers
    except BaseException:
        if os.path.exists(part_path):
            os.remove(part_path)
        raise


def cmd_put(args):
    size = os.path.getsize(args.file)
    with open(args.file, "rb") as f:
        status = http_put(args.url, f)
    print(f"uploaded {size} bytes from {args.file}: HTTP {status}")


def cmd_get(args):
    try:
        digest, size, _ = http_get(args.url, args.out, args.size, args.sha256)
    except ValueError as e:
        sys.exit(f"download refused: {e}")
    verified = "sha256 verified" if args.sha256 else "no digest given"
    print(f"saved to {args.out}, {size} bytes, {verified}: {digest[:12]}...")


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = ap.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("put", help="stream a local file to an upload capability URL")
    p.add_argument("--url", required=True, help="single-use upload capability URL")
    p.add_argument("--file", required=True, help="local file to upload")
    p.set_defaults(func=cmd_put)

    p = sub.add_parser("get", help="download from a download capability URL")
    p.add_argument("--url", required=True, help="single-use download capability URL")
    p.add_argument("--out", required=True, help="local path to write the bytes to")
    p.add_argument("--sha256", help="expected sha256 hex digest (verified before writing)")
    p.add_argument("--size", type=int, help="expected byte size (verified before writing)")
    p.set_defaults(func=cmd_get)

    args = ap.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
