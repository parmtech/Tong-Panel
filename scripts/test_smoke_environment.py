import ast
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import threading
import unittest
from unittest.mock import patch

import smoke_bootstrap_owner
import smoke_development_bind
import smoke_noop_worker
import smoke_p1
import smoke_support_bundle
from smoke_environment import child_environment


class LaunchCaptured(Exception):
    pass


class SmokeEnvironmentTests(unittest.TestCase):
    def test_require_failure_is_not_removed_by_optimization(self):
        scripts = Path(__file__).resolve().parent
        code = (f"import sys; sys.path.insert(0, {str(scripts)!r}); "
                "from smoke_environment import require; "
                "require(False, 'optimized smoke assertion sentinel')")
        result = subprocess.run([sys.executable, "-B", "-O", "-c", code],
                                env=child_environment(), capture_output=True,
                                text=True, timeout=5)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("AssertionError: optimized smoke assertion sentinel", result.stderr)

    def test_smoke_entry_points_reject_bad_fixtures_under_optimization(self):
        scripts = Path(__file__).resolve().parent
        code = textwrap.dedent("""\
            import sys
            sys.path.insert(0, __SCRIPTS_PATH__)
            from types import SimpleNamespace

            import smoke_bootstrap_owner
            def fake_bootstrap_command(binary, path, enable):
                return SimpleNamespace(returncode=0, stdout=b'', stderr=b'')
            smoke_bootstrap_owner.command = fake_bootstrap_command
            try:
                smoke_bootstrap_owner.main('fake-tongctl')
            except AssertionError as exc:
                if str(exc) != 'bootstrap did not require explicit opt-in':
                    raise
                print('bootstrap rejected opt-in-ignoring command')
            else:
                raise SystemExit('bootstrap smoke accepted an opt-in-ignoring command')

            import smoke_p1
            class PortProbe:
                def __enter__(self): return self
                def __exit__(self, *args): return False
                def connect_ex(self, address): return 1
            smoke_p1.socket = SimpleNamespace(socket=PortProbe)
            responses = iter((
                (200, {'status': 'degraded'}, {'X-Content-Type-Options': 'nosniff'}),
                (200, {'stage': 'experimental-core'}, {}),
                (200, {}, {'Content-Security-Policy': "frame-ancestors 'none'"}),
                (200, 'export function loadPanelStatus() {}',
                 {'Content-Type': 'application/javascript'}),
                (503, {'error': {'code': 'auth_unconfigured'}}, {}),
            ))
            smoke_p1.request = lambda *args, **kwargs: next(responses)
            smoke_p1.run_daemon = lambda executable, env, check: check()
            try:
                smoke_p1.main(sys.executable)
            except AssertionError as exc:
                if str(exc) != 'health response did not report ok':
                    raise
                print('P1 smoke rejected malformed health response')
            else:
                raise SystemExit('P1 smoke accepted a malformed health response')
            """).replace("__SCRIPTS_PATH__", repr(str(scripts)))
        result = subprocess.run([sys.executable, "-B", "-O", "-c", code],
                                env=child_environment(), capture_output=True,
                                text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("bootstrap rejected opt-in-ignoring command", result.stdout)
        self.assertIn("P1 smoke rejected malformed health response", result.stdout)

    def test_executable_smoke_scripts_have_no_bare_assert_statements(self):
        scripts = Path(__file__).resolve().parent
        for name in ("smoke_p1.py", "smoke_bootstrap_owner.py"):
            with self.subTest(script=name):
                path = scripts / name
                tree = ast.parse(path.read_text(encoding="utf-8"), filename=name)
                locations = [node.lineno for node in ast.walk(tree)
                             if isinstance(node, ast.Assert)]
                self.assertEqual(locations, [],
                                 f"{name} contains bare assert statements at lines {locations}")

    def test_linux_has_only_explicit_fixture_values(self):
        with patch("smoke_environment.sys.platform", "linux"), patch.dict(
                os.environ, {"CI_SENTINEL": "ambient", "SystemRoot": "ambient-root",
                             "TONG_DEV_TOKEN": "ambient-token"}, clear=True):
            self.assertEqual(child_environment(TONG_DEV_TOKEN="fixture-token"),
                             {"TONG_DEV_TOKEN": "fixture-token"})

    def test_windows_preserves_only_systemroot_case_insensitively(self):
        with patch("smoke_environment.sys.platform", "win32"), patch.dict(
                os.environ, {"sYsTeMrOoT": "fixture-root", "CI_SENTINEL": "ambient",
                             "PATH": "ambient-path", "TONG_DEV_TOKEN": "ambient-token"}, clear=True):
            self.assertEqual(child_environment(TONG_DEV_TOKEN="fixture-token"),
                             {"SystemRoot": "fixture-root", "TONG_DEV_TOKEN": "fixture-token"})

    def test_real_child_receives_fixture_canaries_without_ambient_sentinels(self):
        code = ('import os; '
                'assert "CI_SENTINEL" not in os.environ; '
                'assert os.environ["TONG_SUPPORT_SECRET"] == "fixture-canary"; '
                'assert os.environ["DATABASE_URL"] == "fixture-database-canary"')
        with patch.dict(os.environ, CI_SENTINEL="ambient-canary"):
            subprocess.run([sys.executable, "-I", "-c", code], check=True, timeout=5,
                           env=child_environment(TONG_SUPPORT_SECRET="fixture-canary",
                                                 DATABASE_URL="fixture-database-canary"))

    def test_cli_wrapper_does_not_forward_ambient_sentinel(self):
        helper = Path(__file__).with_name("smoke_environment.py")
        code = 'import os; assert "CI_SENTINEL" not in os.environ'
        with patch.dict(os.environ, CI_SENTINEL="ambient-canary"):
            subprocess.run([sys.executable, str(helper), sys.executable, "-I", "-c", code],
                           check=True, timeout=5)

    def test_smoke_entry_points_import_siblings_with_restricted_search_paths(self):
        scripts = Path(__file__).resolve().parent
        flags = ["-I"]
        if hasattr(sys.flags, "safe_path"):
            flags.append("-P")
        entry_points = ("smoke_bootstrap_owner.py", "smoke_development_bind.py", "smoke_noop_worker.py",
                        "smoke_p1.py", "smoke_support_bundle.py", "verify_served_ui_assets.py")
        with tempfile.TemporaryDirectory() as other_directory:
            for flag in flags:
                for name in entry_points:
                    with self.subTest(flag=flag, entry_point=name):
                        result = subprocess.run([sys.executable, flag, "-B", str(scripts / name)],
                                                cwd=other_directory, env=child_environment(),
                                                capture_output=True, text=True, timeout=10)
                        self.assertNotEqual(result.returncode, 0)
                        self.assertIn("usage:", result.stderr)
                        self.assertIn(name, result.stderr)
                        self.assertNotIn("Traceback", result.stderr)

    def test_p1_loopback_requests_ignore_ambient_proxy(self):
        with patch.dict(os.environ, {"http_proxy": "http://127.0.0.1:1"}, clear=True), \
             patch("urllib.request.proxy_bypass", return_value=False), \
             patch("urllib.request._opener", None), \
             patch("urllib.request.AbstractHTTPHandler.do_open", autospec=True, side_effect=LaunchCaptured) as send:
            with self.assertRaises(LaunchCaptured):
                smoke_p1.request("GET", "/healthz")
        self.assertEqual(send.call_args.args[2].selector, "/healthz")

    def test_p1_smoke_rejects_redirect_to_another_origin(self):
        target_requests = []

        class TargetHandler(BaseHTTPRequestHandler):
            def do_GET(self):
                target_requests.append(self.path)
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"status":"ok"}')

            def log_message(self, *args):
                pass

        source_requests = []
        target = None
        target_thread = None
        source = None
        source_thread = None

        class RedirectHandler(BaseHTTPRequestHandler):
            def do_GET(self):
                source_requests.append(self.path)
                self.send_response(302)
                self.send_header("Location", f"http://127.0.0.1:{target.server_port}/healthz")
                self.end_headers()

            def log_message(self, *args):
                pass

        def close_server(server, worker):
            if server is None:
                return
            try:
                if worker is not None and worker.is_alive():
                    server.shutdown()
                    worker.join(timeout=2)
            finally:
                server.server_close()

        try:
            target = ThreadingHTTPServer(("127.0.0.1", 0), TargetHandler)
            target_thread = threading.Thread(target=target.serve_forever, daemon=True)
            target_thread.start()
            source = ThreadingHTTPServer(("127.0.0.1", 0), RedirectHandler)
            source_thread = threading.Thread(target=source.serve_forever, daemon=True)
            source_thread.start()
            with patch("smoke_p1.BASE", f"http://127.0.0.1:{source.server_port}"):
                status, _, _ = smoke_p1.request("GET", "/healthz")
            self.assertEqual(status, 302)
            self.assertEqual(source_requests, ["/healthz"])
            self.assertEqual(target_requests, [])
        finally:
            try:
                close_server(source, source_thread)
            finally:
                close_server(target, target_thread)

    def test_all_smoke_launches_use_minimal_environments_and_keep_fixtures(self):
        captured = []

        def capture(*args, **kwargs):
            captured.append(kwargs["env"])
            raise LaunchCaptured()

        with patch.dict(os.environ, CI_SENTINEL="ambient-canary",
                        TONG_DEV_TOKEN="ambient-token", DATABASE_URL="ambient-database"):
            development = smoke_development_bind.environment(Path("fixture"), "127.0.0.1:12345", True)
            self.assertEqual(development["TONG_DEV_TOKEN"], smoke_development_bind.TOKEN)
            self.assertEqual(development["TONG_DEV_LISTEN_ADDR"], "127.0.0.1:12345")
            captured.append(development)
            with patch("smoke_bootstrap_owner.subprocess.run", side_effect=capture):
                with self.assertRaises(LaunchCaptured):
                    smoke_bootstrap_owner.command(sys.executable, Path("fixture.db"), True)
            self.assertEqual(captured[-1]["TONG_ALLOW_LOCAL_OWNER_BOOTSTRAP"], "yes")
            with patch("smoke_support_bundle.subprocess.run", side_effect=capture):
                with self.assertRaises(LaunchCaptured):
                    smoke_support_bundle.main(sys.executable)
            self.assertEqual(captured[-1]["TONG_SUPPORT_SECRET"], captured[-1]["DATABASE_URL"])
            self.assertEqual(captured[-1]["TONG_DEV_TOKEN"], captured[-1]["DATABASE_URL"])
            with patch("smoke_noop_worker.check_port_available"), patch(
                    "smoke_noop_worker.subprocess.run", side_effect=capture):
                with self.assertRaises(LaunchCaptured):
                    smoke_noop_worker.main(sys.executable)
            self.assertEqual(captured[-1]["TONG_DEV_TOKEN"], smoke_noop_worker.TOKEN)
            self.assertEqual(captured[-1]["TONG_DEV_RUN_NOOP_WORKER"],
                             "invalid-worker-opt-in-must-not-be-echoed")
            with patch("smoke_p1.socket.socket") as sock, patch(
                    "smoke_p1.run_daemon", side_effect=lambda binary, env, check: capture(env=env)):
                sock.return_value.__enter__.return_value.connect_ex.return_value = 1
                with self.assertRaises(LaunchCaptured):
                    smoke_p1.main(sys.executable)
            self.assertIn("TONG_DATA_DIR", captured[-1])
        self.assertEqual(len(captured), 5)
        for environment in captured:
            self.assertNotIn("CI_SENTINEL", environment)
            self.assertNotIn("ambient-token", environment.values())
            self.assertNotIn("ambient-database", environment.values())
            self.assertTrue(all(key == "SystemRoot" or key.startswith("TONG_")
                                or key == "DATABASE_URL" for key in environment))


if __name__ == "__main__":
    unittest.main()
