import copy
from contextlib import contextmanager
import hashlib
import http.client
import io
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

from ui_asset_inventory import (InventoryError, TARGET, check_manifest, read_manifest,
                                source_inventory, validate_manifest, write_manifest)
from verify_served_ui_assets import (asset_route, drain_readiness, verify_asset, verify_daemon,
                                    wait_for_readiness)


def row(path, content):
    return {"path": path, "bytes": len(content), "sha256": hashlib.sha256(content).hexdigest()}


def fixture_file(root, name, content):
    path = root / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(content)
    return path


class ManifestTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.path = self.root / "manifest.json"
        self.document = {"schema_version": 1, "assets": [row("ui/a.bin", b"\xff"),
                                                         row("ui/index.html", b"")]}

    def test_deterministic_bytes_and_index_route(self):
        write_manifest(self.path, self.document, self.root)
        first = self.path.read_bytes()
        self.assertTrue(first.endswith(b"\n"))
        self.assertNotIn(b"\r", first)
        write_manifest(self.path, self.document, self.root)
        self.assertEqual(self.path.read_bytes(), first)
        self.assertEqual(read_manifest(self.path), self.document)
        self.assertEqual(asset_route("ui/index.html"), "/")
        self.assertEqual(asset_route("ui/nested/index.html"), "/ui/nested/")
        self.assertEqual(asset_route("ui/a #é.bin"), "/ui/a%20%23%C3%A9.bin")

    def test_rejects_output_inside_embed_tree(self):
        ui = self.root / "cmd/tongd/ui"
        ui.mkdir(parents=True)
        with self.assertRaises(InventoryError):
            write_manifest(ui / "manifest.json", self.document, self.root)
        self.assertEqual(list(ui.iterdir()), [])

    def test_schema_duplicate_keys_order_and_types(self):
        for version in (True, 1.0, 2):
            with self.subTest(version=repr(version)), self.assertRaises(InventoryError):
                validate_manifest({**self.document, "schema_version": version})
        for field, value in (("bytes", True), ("bytes", -1), ("sha256", "F" * 64),
                             ("sha256", "0" * 63), ("other", "value")):
            doc = copy.deepcopy(self.document)
            doc["assets"][0][field] = value
            with self.subTest(field=field, value=value), self.assertRaises(InventoryError):
                validate_manifest(doc)
        for assets in (self.document["assets"] * 2, self.document["assets"][::-1], []):
            with self.assertRaises(InventoryError):
                validate_manifest({"schema_version": 1, "assets": assets})
        self.path.write_bytes(b'{"schema_version":1,"schema_version":1,"assets":[]}')
        with self.assertRaisesRegex(InventoryError, "duplicate"):
            read_manifest(self.path)

    def test_rejects_ambiguous_or_external_paths(self):
        for name in ("", "index.html", "/ui/a", "ui/../a", "ui/./a", "ui//a", "ui/a/",
                     "ui/a\\b", "ui/C:/a", "ui/a\nb", "ui/\x00", "ui/\ud800"):
            doc = copy.deepcopy(self.document)
            doc["assets"][0]["path"] = name
            with self.subTest(path=repr(name)), self.assertRaises(ValueError):
                validate_manifest(doc)

    def test_comparison_rejects_missing_extra_and_changed_rows(self):
        a, index = self.document["assets"]
        for assets in ([index], [a, index, row("ui/z.bin", b"z")],
                       [row("ui/a.bin", b"\x00"), index], [{**a, "bytes": 2}, index]):
            write_manifest(self.path, {"schema_version": 1, "assets": assets}, self.root)
            with self.assertRaisesRegex(InventoryError, "differs"):
                check_manifest(self.path, self.document)

    @unittest.skipUnless(shutil.which("go"), "requires Go to resolve embed patterns")
    def test_go_selects_production_target_and_embed_patterns(self):
        pkg = self.root / "cmd/tongd"
        fixture_file(self.root, "go.mod", b"module example.test/fixture\n\ngo 1.23.0\n")
        fixture_file(pkg, "main.go", b'package main\n\nimport "embed"\n\n'
                     b'//go:embed ui/*\nvar files embed.FS\n\nfunc main() {}\n')
        for src, build_tag, name in (
            ("extra.go", "linux && amd64 && !cgo", "_target"),
            ("wrong.go", "windows || cgo", "_wrong_target"),
            ("main_test.go", "", "_test_only"),
        ):
            tag = f"//go:build {build_tag}\n\n" if build_tag else ""
            fixture_file(pkg, src, (tag + 'package main\n\nimport _ "embed"\n\n'
                                    + f'//go:embed ui/nested/{name}\nvar {name} string\n').encode())
        content = {"ui/index.html": b"root\r\n", "ui/.direct": b".", "ui/_direct": b"_",
                   "ui/nested/data.bin": b"\x00\xff", "ui/nested/_target": b"linux"}
        for name, data in content.items():
            fixture_file(pkg, name, data)
        for name in ("ui/nested/.hidden", "ui/nested/_excluded", "ui/nested/_wrong_target",
                     "ui/nested/_test_only", "unembedded.txt"):
            fixture_file(pkg, name, b"excluded")
        expected = {"schema_version": 1, "assets": [row(name, content[name]) for name in sorted(content)]}
        with patch.dict("os.environ", {**TARGET, "GOOS": "windows", "CGO_ENABLED": "1"}):
            self.assertEqual(source_inventory(self.root), expected)
        write_manifest(self.path, expected, self.root)
        fixture_file(pkg, "ui/nested/data.bin", b"\x00\xfe")
        with self.assertRaisesRegex(InventoryError, "differs"):
            check_manifest(self.path, source_inventory(self.root))


@contextmanager
def fixture_server(respond):
    requests = []

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            requests.append((self.path, self.headers.get("Accept-Encoding")))
            respond(self)

        def log_message(self, *args):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        worker = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01})
        worker.start()
        try:
            yield server.server_port, requests
        finally:
            server.shutdown()
            worker.join(timeout=2)


def reply(handler, status, headers, data):
    handler.send_response(status)
    for key, value in headers:
        handler.send_header(key, value)
    handler.end_headers()
    if data:
        handler.wfile.write(data)


class ServedAssetTests(unittest.TestCase):
    def test_raw_binary_over_64_kib_empty_file_and_root(self):
        files = {"/ui/data.bin": ("application/octet-stream", bytes(range(256)) * 513),
                 "/ui/empty.txt": ("text/plain; charset=UTF-8", b""),
                 "/": ("text/html; charset=utf-8", b"\xef\xbb\xbfroot\r\n")}

        def serve(handler):
            mime, data = files[handler.path]
            reply(handler, 200, [("Content-Type", mime), ("Content-Length", str(len(data)))], data)

        with fixture_server(serve) as (port, requests):
            for path, (_, data) in files.items():
                name = "ui/index.html" if path == "/" else path[1:]
                verify_asset(port, row(name, data))
            self.assertEqual(requests, [(path, "identity") for path in files])

    def test_redirects_status_mime_and_encoding(self):
        mime = ("Content-Type", "text/javascript")
        for status, headers in (
            (302, [("Location", "/elsewhere"), mime]), (206, [mime]), (404, [mime]),
            (200, []), (200, [("Content-Type", "text/html")]),
            (200, [mime, ("Content-Type", "text/html")]),
            (200, [mime, ("Content-Encoding", "identity, gzip")]),
        ):
            with self.subTest(status=status, headers=headers), fixture_server(
                    lambda h: reply(h, status, headers, b"a")) as (port, requests):
                with self.assertRaises(InventoryError):
                    verify_asset(port, row("ui/app.mjs", b"a"))
                self.assertEqual(requests, [("/ui/app.mjs", "identity")])

    def test_declared_and_actual_lengths_and_same_size_digest_change(self):
        for data, framing in (
            (b"a", []), (b"abc", []), (b"ac", []),
            (b"a", [("Content-Length", "2")]), (b"ab", [("Content-Length", "3")]),
            (b"ab", [("Content-Length", "bad")]), (b"ab", [("Content-Length", "2")] * 2),
            (b"ab", [("Content-Length", "2"), ("Transfer-Encoding", "chunked")]),
        ):
            headers = [("Content-Type", "application/octet-stream"), *framing]
            with self.subTest(data=data, framing=framing), fixture_server(
                    lambda h: reply(h, 200, headers, data)) as (port, _):
                with self.assertRaises(InventoryError):
                    verify_asset(port, row("ui/data.bin", b"ab"))

    def test_valid_chunked_body_and_identity_encoding(self):
        for transfer in ("chunked", "CHUNKED"):
            headers = [("Content-Type", "application/javascript"),
                       ("Content-Encoding", "IDENTITY"), ("Transfer-Encoding", transfer)]
            with self.subTest(transfer=transfer), fixture_server(
                    lambda h: reply(h, 200, headers, b"2\r\nab\r\n0\r\n\r\n")) as (port, _):
                verify_asset(port, row("ui/app.js", b"ab"))

    def test_transfer_encoding_must_match_http_client_decoder(self):
        proper_chunked = b"2\r\nab\r\n0\r\n\r\n"
        for transfer in ("chunked ", "chunked\t"):
            for body in (proper_chunked, b"ab"):
                headers = [("Content-Type", "application/octet-stream"),
                           ("Transfer-Encoding", transfer)]
                with self.subTest(transfer=repr(transfer), body=body), fixture_server(
                        lambda h: reply(h, 200, headers, body)) as (port, _):
                    with self.assertRaisesRegex(InventoryError, "unexpected transfer framing"):
                        verify_asset(port, row("ui/data.bin", b"ab"))

        headers = [("Content-Type", "application/octet-stream"),
                   ("Transfer-Encoding", "chunked")]
        with fixture_server(lambda h: reply(h, 200, headers, b"ab")) as (port, _):
            with self.assertRaises(http.client.HTTPException):
                verify_asset(port, row("ui/data.bin", b"ab"))

    def test_deadline_includes_headers_and_body_even_with_progress(self):
        for phase in ("headers", "body"):
            released = threading.Event()

            def stall(handler):
                if phase == "body":
                    reply(handler, 200, [("Content-Type", "text/plain")], b"")
                try:
                    while not released.wait(0.015):
                        handler.wfile.write(b"x")
                except OSError:
                    pass

            with self.subTest(phase=phase), fixture_server(stall) as (port, _):
                started = time.monotonic()
                try:
                    with self.assertRaises(TimeoutError):
                        verify_asset(port, row("ui/note.txt", b"x" * 256), timeout=0.15)
                finally:
                    released.set()
                self.assertLess(time.monotonic() - started, 2)


class DaemonReadinessTests(unittest.TestCase):
    def test_exact_complete_bounded_child_log_line(self):
        address = "127.0.0.1:12345"
        line = b"tongd: 2026/11/19 10:20:30 experimental local API listening on "
        expected = line + address.encode()
        for data, accepted in (
            (expected + b"\n", True),
            (expected, False),
            (expected + b"6\n", False),
            (line + b"127.0.0.1:54321\n", False),
            (b"prefix " + expected + b"\n", False),
            (expected + b" suffix\n", False),
            (b"x" * 200000 + expected + b"\n", False),
            (b"x" * 200000 + b"\n" + expected + b"\n", True),
        ):
            with self.subTest(size=len(data), accepted=accepted):
                ready = threading.Event()
                drain_readiness(io.BytesIO(data), address, ready)
                self.assertEqual(ready.is_set(), accepted)

    def run_child(self, source, *, collision=False, expected_error=None,
                  expected_exception=InventoryError, fail_reader_start=False,
                  fail_reader_construction=False, fail_reader_join=False):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            fixture = fixture_file(root, "daemon.py", source.encode())
            manifest = root / "manifest.json"
            write_manifest(manifest, {"schema_version": 1,
                                     "assets": [row("ui/index.html", b"root")]}, root)
            children = []
            occupied = []
            launch = subprocess.Popen

            def start(arguments, **kwargs):
                if collision:
                    address = kwargs["env"]["TONG_DEV_LISTEN_ADDR"]
                    listener = socket.socket()
                    occupied.append(listener)
                    listener.bind(("127.0.0.1", int(address.rsplit(":", 1)[1])))
                    listener.listen(1)
                process = launch([sys.executable, "-I", str(fixture)], **kwargs)
                children.append(process)
                return process

            def bounded_wait(process, ready):
                wait_for_readiness(process, ready, timeout=0.5 if expected_error else 5)

            try:
                with patch("verify_served_ui_assets.subprocess.Popen", side_effect=start), \
                        patch("verify_served_ui_assets.wait_for_readiness", side_effect=bounded_wait):
                    if fail_reader_construction:
                        with patch("verify_served_ui_assets.threading.Thread",
                                   side_effect=RuntimeError("injected reader construction failure")):
                            with self.assertRaisesRegex(expected_exception, expected_error):
                                verify_daemon(Path(sys.executable).resolve(), manifest)
                    elif fail_reader_start:
                        with patch("verify_served_ui_assets.threading.Thread.start",
                                   side_effect=RuntimeError("injected reader startup failure")):
                            with self.assertRaisesRegex(expected_exception, expected_error):
                                verify_daemon(Path(sys.executable).resolve(), manifest)
                    elif fail_reader_join:
                        with patch("verify_served_ui_assets.threading.Thread.is_alive",
                                   return_value=True):
                            with self.assertRaisesRegex(expected_exception, expected_error):
                                verify_daemon(Path(sys.executable).resolve(), manifest)
                    elif expected_error:
                        with patch("verify_served_ui_assets.verify_asset") as request:
                            with self.assertRaisesRegex(expected_exception, expected_error):
                                verify_daemon(Path(sys.executable).resolve(), manifest)
                            request.assert_not_called()
                    else:
                        self.assertEqual(verify_daemon(Path(sys.executable).resolve(), manifest), 1)
                for child in children:
                    self.assertIsNotNone(child.poll())
                    self.assertTrue(child.stderr.closed)
                for listener in occupied:
                    listener.settimeout(0.05)
                    with self.assertRaises(socket.timeout):
                        listener.accept()
            finally:
                for child in children:
                    if child.poll() is None:
                        child.kill()
                        child.wait(timeout=2)
                for listener in occupied:
                    listener.close()

    def test_real_child_log_draining_http_and_cleanup(self):
        self.run_child("""
import os
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
sys.stderr.reconfigure(newline="\\n")
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Type", "text/html")
        self.send_header("Content-Length", "4")
        self.end_headers()
        self.wfile.write(b"root")
    def log_message(self, *args):
        pass
address = os.environ["TONG_DEV_LISTEN_ADDR"]
server = HTTPServer(("127.0.0.1", int(address.rsplit(":", 1)[1])), Handler)
sys.stderr.write("x" * 200000 + "\\n")
sys.stderr.write("tongd: 2026/11/19 10:20:30 experimental local API listening on " + address + "\\n")
sys.stderr.flush()
sys.stderr.write("x" * 200000 + "\\n")
sys.stderr.flush()
server.serve_forever()
""")

    def test_competing_listener_gets_no_connections(self):
        self.run_child("""
import os
import socket
address = os.environ["TONG_DEV_LISTEN_ADDR"]
with socket.socket() as listener:
    listener.bind(("127.0.0.1", int(address.rsplit(":", 1)[1])))
""", collision=True, expected_error="exited before readiness")

    def test_timeout_and_wrong_address_get_no_http_and_cleanup(self):
        self.run_child("""
import sys
import time
sys.stderr.write("tongd: 2026/11/19 10:20:30 experimental local API listening on 127.0.0.1:8090\\n")
sys.stderr.flush()
time.sleep(30)
""", expected_error="readiness timed out")

    def test_reader_start_failure_stops_child_and_closes_stderr(self):
        self.run_child("import time\ntime.sleep(30)",
                       expected_error="injected reader startup failure",
                       expected_exception=RuntimeError, fail_reader_start=True)

    def test_reader_construction_failure_stops_child_and_closes_stderr(self):
        self.run_child("import time\ntime.sleep(30)",
                       expected_error="injected reader construction failure",
                       expected_exception=RuntimeError, fail_reader_construction=True)

    def test_reader_join_failure_still_closes_stderr(self):
        self.run_child("import time\ntime.sleep(30)",
                       expected_error="extracted daemon stderr did not close",
                       fail_reader_join=True)
