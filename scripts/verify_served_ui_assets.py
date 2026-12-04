#!/usr/bin/env python3
"""Check the expected UI responses of the extracted developer daemon on loopback."""

import argparse
import hashlib
import http.client
from pathlib import Path, PurePosixPath
import re
import socket
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import quote

if __name__ == "__main__" and (sys.flags.isolated or getattr(sys.flags, "safe_path", False)):
    sys.path.insert(0, str(Path(__file__).resolve().parent))

from smoke_development_bind import environment, stop
from ui_asset_inventory import read_manifest, require


JS_TYPES = {"application/javascript", "text/javascript"}
MEDIA_TYPES = {
    ".html": {"text/html"}, ".css": {"text/css"}, ".js": JS_TYPES, ".mjs": JS_TYPES,
    ".txt": {"text/plain"}, ".json": {"application/json"}, ".svg": {"image/svg+xml"},
    ".png": {"image/png"}, ".jpg": {"image/jpeg"}, ".jpeg": {"image/jpeg"},
    ".ico": {"image/vnd.microsoft.icon", "image/x-icon"}, ".webp": {"image/webp"},
    ".woff": {"font/woff"}, ".woff2": {"font/woff2"},
}


def asset_route(name):
    if name == "ui/index.html":
        return "/"
    route = "/" + quote(name, safe="/")
    if name.endswith("/index.html"):
        return route.removesuffix("index.html")
    return route


def verify_response(response, row):
    name, expected_size = row["path"], row["bytes"]
    require(response.status == 200, f"{name}: unexpected HTTP status {response.status}")
    types = response.headers.get_all("Content-Type", [])
    allowed = MEDIA_TYPES.get(PurePosixPath(name).suffix.lower(), {"application/octet-stream"})
    require(len(types) == 1 and types[0].split(";", 1)[0].strip(" \t").lower() in allowed,
            f"{name}: unexpected content type")
    for value in response.headers.get_all("Content-Encoding", []):
        require(all(token.strip(" \t").lower() in ("", "identity") for token in value.split(",")),
                f"{name}: unexpected content encoding")
    lengths = response.headers.get_all("Content-Length", [])
    transfer = response.headers.get_all("Transfer-Encoding", [])
    # Match http.client's actual decoder decision. It lowercases the parsed
    # value but does not trim trailing whitespace before enabling chunk reads.
    framing_ok = (not transfer and not response.chunked) or (
        not lengths and len(transfer) == 1 and transfer[0].lower() == "chunked"
        and response.chunked)
    require(framing_ok, f"{name}: unexpected transfer framing")
    if lengths:
        length = lengths[0].strip(" \t")
        require(len(lengths) == 1 and re.fullmatch(r"[0-9]+", length)
                and (length.lstrip("0") or "0") == str(expected_size),
                f"{name}: unexpected Content-Length")

    size = 0
    digest = hashlib.sha256()
    while chunk := response.read1(min(64 * 1024, expected_size - size + 1)):
        size += len(chunk)
        require(size <= expected_size, f"{name}: response exceeds expected length")
        digest.update(chunk)
    require(size == expected_size, f"{name}: incomplete response")
    require(digest.hexdigest() == row["sha256"], f"{name}: response SHA-256 mismatch")


def verify_asset(port, row, timeout=5):
    deadline = time.monotonic() + timeout
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    try:
        connection.connect()
        # A socket's read timeout restarts on incoming data. Interrupt even a
        # trickling header or body at the deadline, including close-framed responses.
        with connection.sock.dup() as interrupt:
            def expire():
                try:
                    interrupt.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass

            timer = threading.Timer(max(0, deadline - time.monotonic()), expire)
            timer.daemon = True
            timer.start()
            try:
                connection.request("GET", asset_route(row["path"]),
                                   headers={"Accept-Encoding": "identity", "Connection": "close"})
                with connection.getresponse() as response:
                    verify_response(response, row)
            finally:
                timer.cancel()
                timer.join()
                if time.monotonic() >= deadline:
                    raise TimeoutError(f"{row['path']}: HTTP deadline exceeded")
    finally:
        connection.close()


def drain_readiness(stream, address, ready):
    # Bound memory even for stderr without newlines, and keep draining after
    # readiness so a full pipe cannot stall the child during HTTP verification.
    expected = re.compile(rb"tongd: [0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} "
                          rb"experimental local API listening on " + re.escape(address.encode("ascii")))
    pending = b""
    oversized = False
    while chunk := stream.read(4096):
        parts = chunk.split(b"\n")
        for index, part in enumerate(parts):
            if not oversized:
                if len(pending) + len(part) <= 512:
                    pending += part
                else:
                    pending = b""
                    oversized = True
            if index < len(parts) - 1:
                if not oversized and expected.fullmatch(pending):
                    ready.set()
                pending = b""
                oversized = False


def wait_for_readiness(process, ready, timeout=10):
    deadline = time.monotonic() + timeout
    while True:
        require(process.poll() is None, "extracted daemon exited before readiness")
        remaining = deadline - time.monotonic()
        require(remaining > 0, "extracted daemon readiness timed out")
        if ready.wait(min(0.05, remaining)):
            require(process.poll() is None, "extracted daemon exited before readiness")
            return


def verify_daemon(binary, manifest):
    rows = read_manifest(manifest)["assets"]
    require(binary.is_file() and not binary.is_symlink(), "expected a regular daemon binary")
    binary = binary.resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="tong-ui-assets-") as temporary:
        root = Path(temporary)
        with socket.socket() as reservation:
            reservation.bind(("127.0.0.1", 0))
            port = reservation.getsockname()[1]
            require(port != 8090, "refusing the default daemon port")
            address = f"127.0.0.1:{port}"
            env = environment(root, address)
        process = subprocess.Popen([str(binary)], cwd=root, env=env, stdout=subprocess.DEVNULL,
                                   stderr=subprocess.PIPE, bufsize=0)
        reader = None
        try:
            ready = threading.Event()
            reader = threading.Thread(target=drain_readiness, args=(process.stderr, address, ready),
                                      daemon=True)
            reader.start()
            # Only this child's post-bind log authorizes requests. A listener
            # that wins the launch race receives no probes or asset requests.
            wait_for_readiness(process, ready)
            deadline = time.monotonic() + 60
            for row in rows:
                require(process.poll() is None, "extracted daemon exited during verification")
                remaining = deadline - time.monotonic()
                require(remaining > 0, "UI verification deadline exceeded")
                verify_asset(port, row, min(5, remaining))
            require(process.poll() is None, "extracted daemon exited during verification")
        finally:
            try:
                stop(process)
            finally:
                try:
                    if reader is not None and reader.ident is not None:
                        reader.join(timeout=2)
                        require(not reader.is_alive(), "extracted daemon stderr did not close")
                finally:
                    process.stderr.close()
    return len(rows)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("daemon", type=Path)
    parser.add_argument("manifest", type=Path)
    args = parser.parse_args()
    try:
        count = verify_daemon(args.daemon, args.manifest)
        print(f"Verified {count} expected UI asset responses from the extracted daemon")
    except (OSError, ValueError, RuntimeError, http.client.HTTPException, subprocess.SubprocessError) as error:
        sys.exit(f"UI response verification failed: {error}")
