"""Rootless mocked regressions for the disposable guest's package assertions."""

from contextlib import redirect_stdout
import io
from pathlib import Path
import shutil
import subprocess
import unittest
from unittest.mock import patch


SCRIPT = Path(__file__).with_name("p2_package_install_vm.sh").read_text(encoding="utf-8")
PROCESS_CHECK = SCRIPT.split("check_service_process() {\n", 1)[1].split(
    "<<'PY'\n", 1
)[1].split('\nPY\n', 1)[0]
FRESH_CHECK = SCRIPT.split("assert_no_package_record() {\n", 1)[1].split("\n}\n", 1)[0]
PACKAGE_CHECK = SCRIPT.split("assert_package_not_installed() {\n", 1)[1].split("\n}\n", 1)[0]
INSTALLED_CHECK = SCRIPT.split("assert_package_installed() {\n", 1)[1].split("\n}\n", 1)[0]


class PackageStateTests(unittest.TestCase):
    def query(self, status, output, fresh=False):
        bash = shutil.which("bash")
        if bash is None:
            self.skipTest("bash is unavailable")
        command = (
            "dpkg-query() { printf '%s' \"$QUERY_OUTPUT\"; return \"$QUERY_STATUS\"; }\n"
            "assert_package_not_installed() {\n" + (FRESH_CHECK if fresh else PACKAGE_CHECK) + "\n}\n"
            "assert_package_not_installed\n"
        )
        import os
        return subprocess.run(
            [bash, "-c", command], capture_output=True, text=True,
            env={**os.environ, "QUERY_OUTPUT": output, "QUERY_STATUS": str(status)},
            timeout=10,
        ).returncode

    def test_fresh_preflight_requires_no_package_record(self):
        self.assertEqual(self.query(1, "", fresh=True), 0)
        for status, output in ((0, "not-installed"), (0, "config-files"), (0, "installed"), (0, ""), (2, ""), (1, "config-files")):
            with self.subTest(status=status, output=output):
                self.assertNotEqual(self.query(status, output, fresh=True), 0)
        absent = SCRIPT.split("assert_package_absent() {\n", 1)[1].split("\n}\n", 1)[0]
        self.assertIn("assert_no_package_record", absent)
        self.assertNotIn("assert_package_not_installed", absent)

    def test_known_absent_states(self):
        for status, output in ((1, ""), (0, "not-installed"), (0, "config-files")):
            with self.subTest(status=status, output=output):
                self.assertEqual(self.query(status, output), 0)

    def test_database_errors_fail_closed(self):
        for status, output in ((2, ""), (2, "not-installed"), (127, ""), (1, "installed")):
            with self.subTest(status=status, output=output):
                self.assertNotEqual(self.query(status, output), 0)

    def test_installed_partial_and_unknown_states_fail_closed(self):
        for output in ("installed", "half-installed", "unpacked", "", "unexpected"):
            with self.subTest(output=output):
                self.assertNotEqual(self.query(0, output), 0)

    def installed_query(self, status, output, expected_version):
        bash = shutil.which("bash")
        if bash is None:
            self.skipTest("bash is unavailable")
        command = (
            "dpkg-query() { "
            "[[ \"$#\" -eq 3 && \"$1\" == -W && "
            "\"$2\" == '-f=${db:Status-Status}|${Version}' && "
            "\"$3\" == tong-panel-dev ]] || return 93; "
            "printf '%s' \"$QUERY_OUTPUT\"; return \"$QUERY_STATUS\"; }\n"
            "assert_package_installed() {\n" + INSTALLED_CHECK + "\n}\n"
            "assert_package_installed \"$EXPECTED_VERSION\"\n"
        )
        import os
        return subprocess.run(
            [bash, "-c", command], capture_output=True, text=True,
            env={**os.environ, "QUERY_OUTPUT": output, "QUERY_STATUS": str(status),
                 "EXPECTED_VERSION": expected_version},
            timeout=10,
        ).returncode

    def test_configured_package_requires_installed_status(self):
        self.assertEqual(self.installed_query(0, "installed|0.0.0~dev.1", "0.0.0~dev.1"), 0)
        for status in ("not-installed", "config-files", "half-installed", "unpacked", "half-configured"):
            with self.subTest(status=status):
                self.assertNotEqual(
                    self.installed_query(0, f"{status}|0.0.0~dev.1", "0.0.0~dev.1"), 0,
                )

    def test_configured_package_requires_expected_version_and_successful_query(self):
        self.assertNotEqual(
            self.installed_query(0, "installed|0.0.0~dev.2", "0.0.0~dev.1"), 0,
        )
        self.assertNotEqual(
            self.installed_query(2, "installed|0.0.0~dev.1", "0.0.0~dev.1"), 0,
        )


HEADER = "sl local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n"
INACTIVE = "LoadState=loaded\nActiveState=inactive\nSubState=dead\nMainPID=0\n"


def row(ipv6=False, state="0A"):
    address = "0" * (32 if ipv6 else 8)
    return f"0: {address}:1F9A {address}:0000 {state} 00000000:00000000 00:00000000 00000000 1000 0 1\n"


class ProcessExitTests(unittest.TestCase):
    @staticmethod
    def stat(started):
        return "123 (daemon name ) with parentheses) " + " ".join(["S"] + ["0"] * 18 + [started])

    def run_check(self, mode="stopped", identity="123:456", process=None,
                  tcp=HEADER, tcp6=HEADER, ticks=(0, 11), phase="upgrade", service=INACTIVE, query_status=0,
                  optimize=-1):
        reads = []

        def read(path, **kwargs):
            name = str(path).replace("\\", "/")
            reads.append(name)
            value = {"/proc/123/stat": process, "/proc/net/tcp": tcp, "/proc/net/tcp6": tcp6}[name]
            if isinstance(value, list):
                value = value.pop(0)
            if value is None:
                raise FileNotFoundError(name)
            if isinstance(value, Exception):
                raise value
            return value

        def query(*args, **kwargs):
            value = service.pop(0) if isinstance(service, list) else service
            if isinstance(value, Exception):
                raise value
            return subprocess.CompletedProcess(args[0], query_status, stdout=value, stderr="")

        output = io.StringIO()
        with patch("sys.argv", ["-", mode, identity, phase]), patch.object(Path, "read_text", read), \
                patch("subprocess.run", side_effect=query), patch("time.monotonic", side_effect=ticks), patch("time.sleep"), redirect_stdout(output):
            exec(compile(PROCESS_CHECK, "guest-process-check", "exec", optimize=optimize), {})
        return output.getvalue(), reads

    def test_new_install_checks_inactive_unit_before_first_start(self):
        before_start = SCRIPT[:SCRIPT.index("\nsudo systemctl start tong-panel-dev.service\n")]
        after_install = before_start.split('\nsudo dpkg --install "$v1"\n', 1)[1]
        self.assertIn("\ncheck_service_process installed\n", after_install)
        _, reads = self.run_check("installed", "", phase="")
        self.assertEqual(reads, [])

    def test_installed_wrapper_forwards_empty_identity_and_phase(self):
        bash = shutil.which("bash")
        if bash is None:
            self.skipTest("bash is unavailable")
        start = SCRIPT.index("check_service_process() {\n")
        end = SCRIPT.index("\nPY\n}\n", start) + len("\nPY\n}\n")
        command = (
            "set -eu\n"
            "PATH=/dev/null\n"
            "python3() { printf '%s\\n' \"$@\"; }\n"
            + SCRIPT[start:end]
            + "check_service_process installed\n"
        )
        result = subprocess.run([bash, "-c", command], capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.splitlines(), ["-", "installed", "", ""])

    def test_new_install_rejects_failed_service_query(self):
        for status in (1, 4):
            with self.subTest(status=status), self.assertRaisesRegex(AssertionError, "service state query failed"):
                self.run_check("installed", "", phase="", query_status=status)

    def test_new_install_rejects_missing_unit(self):
        with self.assertRaisesRegex(AssertionError, "unexpected service load state"):
            self.run_check("installed", "", phase="", service=INACTIVE.replace("loaded", "not-found"))

    def test_new_install_rejects_activating_unit(self):
        activating = INACTIVE.replace("inactive", "activating").replace("dead", "start")
        with self.assertRaisesRegex(AssertionError, "newly installed service"):
            self.run_check("installed", "", phase="", service=[activating, INACTIVE])

    def test_capture_includes_start_time_despite_comm_spaces_and_parentheses(self):
        output, _ = self.run_check("capture", "123", process=self.stat("456"))
        self.assertEqual(output, "123:456\n")

    def test_capture_missing_process_fails(self):
        with self.assertRaises(AssertionError):
            self.run_check("capture", "123")

    def test_missing_process_and_no_listeners_pass(self):
        _, reads = self.run_check()
        self.assertIn("/proc/net/tcp6", reads)

    def test_reused_pid_with_new_start_time_passes(self):
        self.run_check(process=self.stat("789"))

    def test_same_process_without_listener_fails(self):
        with self.assertRaises(AssertionError):
            self.run_check(process=self.stat("456"))

    def test_optimized_check_reaches_deadline_while_old_process_lives(self):
        alive = self.stat("456")
        past_deadline = AssertionError("polled the process past the deadline")
        observations = [alive, alive, past_deadline]
        with self.assertRaisesRegex(AssertionError, "package operation did not reach a stopped service"):
            self.run_check(process=observations, ticks=(20, 29.9, 30), optimize=1)
        self.assertEqual(observations, [past_deadline])

    def test_delayed_process_exit_is_polled(self):
        _, reads = self.run_check(process=[self.stat("456"), None], ticks=(0, 1))
        self.assertEqual(reads.count("/proc/123/stat"), 2)

    def test_ipv4_or_ipv6_listener_without_old_process_fails(self):
        for table in ("tcp", "tcp6"):
            with self.subTest(table=table), self.assertRaises(AssertionError):
                self.run_check(**{table: HEADER + row(ipv6=table == "tcp6")})

    def test_lowercase_listener_state_cannot_prove_absence(self):
        with self.assertRaises(AssertionError):
            self.run_check(tcp=HEADER + row(state="0a"))

    def test_accepted_connection_does_not_count_as_listener(self):
        self.run_check(tcp=HEADER + row(state="01"))

    def test_optimized_check_rejects_out_of_range_tcp_state(self):
        for table in ("tcp", "tcp6"):
            with self.subTest(table=table), self.assertRaisesRegex(AssertionError, "invalid TCP state"):
                self.run_check(optimize=1, **{table: HEADER + row(ipv6=table == "tcp6", state="0E")})

    def test_unreadable_process_or_either_socket_table_fails(self):
        for field in ("process", "tcp", "tcp6"):
            with self.subTest(field=field), self.assertRaises(PermissionError):
                self.run_check(**{field: PermissionError("synthetic unreadable state")})

    def test_malformed_state_fails(self):
        for state in ({"process": "invalid"}, {"tcp": "header\ninvalid\n"}):
            with self.subTest(state=state), self.assertRaises((AssertionError, IndexError, ValueError)):
                self.run_check(**state)

    def test_restart_gap_does_not_prove_stopped(self):
        restarting = INACTIVE.replace("inactive", "activating").replace("dead", "auto-restart")
        with self.assertRaises(AssertionError):
            self.run_check(service=restarting)
        with self.assertRaises(AssertionError):
            self.run_check(service=[restarting, INACTIVE.replace("inactive", "active").replace("dead", "running").replace("MainPID=0", "MainPID=789")], ticks=(0, 1, 11))

    def test_transient_can_resolve_only_to_confirmed_dead_state(self):
        self.run_check(service=[INACTIVE.replace("inactive", "deactivating").replace("dead", "stop"), INACTIVE], ticks=(0, 1))

    def test_missing_unit_allowed_only_after_removal(self):
        missing = INACTIVE.replace("loaded", "not-found")
        for status in (0, 1):
            self.run_check(phase="remove", service=missing, query_status=status)
            for phase in ("upgrade", "downgrade"):
                with self.subTest(status=status, phase=phase), self.assertRaises(AssertionError):
                    self.run_check(phase=phase, service=missing, query_status=status)

    def test_service_query_errors_and_partial_or_duplicate_output_fail(self):
        for status in (1, 2, 127):
            with self.subTest(status=status), self.assertRaises(AssertionError):
                self.run_check(query_status=status)
        for service in ("", "LoadState=loaded\n", INACTIVE + "MainPID=0\n", INACTIVE.replace("loaded", "error")):
            with self.subTest(service=service), self.assertRaises(AssertionError):
                self.run_check(service=service)
        with self.assertRaises(subprocess.TimeoutExpired):
            self.run_check(service=subprocess.TimeoutExpired("systemctl", 3))

    def test_nonzero_main_pid_or_wrong_substate_fails(self):
        for service in (INACTIVE.replace("MainPID=0", "MainPID=789"), INACTIVE.replace("dead", "auto-restart")):
            with self.subTest(service=service), self.assertRaises(AssertionError):
                self.run_check(service=service)

    def test_empty_headerless_and_malformed_tcp_tables_fail(self):
        for table in ("tcp", "tcp6"):
            valid_row = row(ipv6=table == "tcp6")
            for value in ("", valid_row, "header\n", HEADER + "\n", HEADER + valid_row.replace("0A", "XX"), HEADER + valid_row.replace("00000000:00000000", "bad"), HEADER + valid_row.replace("1000 0 1", "bad 0 1")):
                with self.subTest(table=table, value=value), self.assertRaises(AssertionError):
                    self.run_check(**{table: value})

    def test_ipv6_kernel_remote_address_header_is_supported(self):
        self.run_check(tcp6=HEADER.replace("rem_address", "remote_address"))


class WorkflowTests(unittest.TestCase):
    def test_lifecycle_ci_invokes_the_file_directly(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/p2-clean-vm-smoke.yml"
        command = workflow.read_text(encoding="utf-8").split("- name: Test package lifecycle assertions fail closed\n", 1)[1].splitlines()[0].strip()
        self.assertEqual(command, "run: python3 scripts/test_p2_package_lifecycle.py -v")

    def test_clean_vm_pr_filter_covers_runtime_dependencies(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/p2-clean-vm-smoke.yml"
        lines = workflow.read_text(encoding="utf-8").splitlines()
        pull_request_keys = [index for index, line in enumerate(lines) if line == "  pull_request:"]
        self.assertEqual(len(pull_request_keys), 1, "expected exactly one top-level pull_request key")

        pull_request_block = []
        for line in lines[pull_request_keys[0] + 1:]:
            if line and not line.startswith(" "):
                break
            pull_request_block.append(line)

        paths_keys = [index for index, line in enumerate(pull_request_block) if line == "    paths:"]
        self.assertEqual(len(paths_keys), 1, "expected exactly one direct pull_request.paths key")

        paths: set[str] = set()
        for line in pull_request_block[paths_keys[0] + 1:]:
            if not line.strip() or line.lstrip().startswith("#"):
                continue
            if line.startswith("      - "):
                value = line[len("      - "):].strip()
                self.assertTrue(value, "P2 clean-VM pull_request.paths contains an empty item")
                if value[0] in "'\"":
                    self.assertGreaterEqual(len(value), 2, "unterminated quoted P2 clean-VM path")
                    self.assertEqual(value[-1], value[0], "unterminated quoted P2 clean-VM path")
                    value = value[1:-1]
                paths.add(value)
            elif len(line) - len(line.lstrip(" ")) == 4:
                if line[4:].startswith("-"):
                    self.fail(f"misindented P2 clean-VM pull_request.paths item: {line!r}")
                break
            else:
                self.fail(f"malformed P2 clean-VM pull_request.paths entry: {line!r}")

        required = {
            "internal/auth/**",
            "internal/database/**",
            "internal/jobs/**",
            "internal/rbac/**",
            "internal/preflight/**",
            "internal/supportbundle/**",
        }
        self.assertFalse(required - paths, f"P2 clean-VM PR paths omit {sorted(required - paths)}")

    def test_clean_vm_matrix_metadata_matches_image_family_and_reaches_guest_check(self):
        repo_root = Path(__file__).resolve().parents[1]
        workflow_path = repo_root / ".github/workflows/p2-clean-vm-smoke.yml"
        workflow_lines = workflow_path.read_text(encoding="utf-8").splitlines()

        matrix_keys = [index for index, line in enumerate(workflow_lines) if line == "      matrix:"]
        self.assertEqual(len(matrix_keys), 1, "expected exactly one P2 clean-VM matrix")
        include_index = matrix_keys[0] + 1
        self.assertLess(include_index, len(workflow_lines), "P2 clean-VM matrix is missing include metadata")
        self.assertEqual(workflow_lines[include_index], "        include:", "unexpected P2 clean-VM matrix encoding")

        matrix_rows = {}
        current_row = None
        for line in workflow_lines[include_index + 1:]:
            if not line.strip():
                continue
            indent = len(line) - len(line.lstrip(" "))
            if indent <= 8:
                break
            if indent == 10:
                prefix = "          - distro: "
                self.assertTrue(line.startswith(prefix), f"malformed P2 clean-VM matrix row: {line!r}")
                distro = line[len(prefix):].strip()
                self.assertTrue(distro, "P2 clean-VM matrix contains an empty distro label")
                self.assertNotIn(distro, matrix_rows, f"duplicate P2 clean-VM matrix distro {distro!r}")
                current_row = {"distro": distro}
                matrix_rows[distro] = current_row
                continue
            self.assertEqual(indent, 12, f"malformed P2 clean-VM matrix field: {line!r}")
            self.assertIsNotNone(current_row, f"P2 clean-VM matrix field precedes its distro row: {line!r}")
            self.assertIn(":", line, f"malformed P2 clean-VM matrix field: {line!r}")
            key, value = line.strip().split(":", 1)
            self.assertTrue(key, f"empty P2 clean-VM matrix field name: {line!r}")
            self.assertNotIn(key, current_row, f"duplicate P2 clean-VM matrix field {key!r}")
            current_row[key] = value.strip()

        expected = {
            "ubuntu-24.04": {
                "image_prefix": "https://cloud-images.ubuntu.com/releases/server/24.04/release-",
                "os_id": "ubuntu",
                "version_id": "'24.04'",
            },
            "debian-12": {
                "image_prefix": "https://cloud.debian.org/images/cloud/bookworm/",
                "os_id": "debian",
                "version_id": "'12'",
            },
        }
        self.assertEqual(
            set(matrix_rows), set(expected),
            "P2 clean-VM matrix distro rows changed; explicitly review the metadata expectations",
        )
        for distro, metadata in expected.items():
            with self.subTest(distro=distro):
                row = matrix_rows[distro]
                image_url = row.get("image_url", "")
                self.assertTrue(
                    image_url.startswith(metadata["image_prefix"]),
                    f"{distro} image_url must use the expected image family {metadata['image_prefix']!r}",
                )
                self.assertEqual(row.get("os_id"), metadata["os_id"], f"{distro} matrix os_id mismatch")
                self.assertEqual(
                    row.get("version_id"), metadata["version_id"],
                    f"{distro} matrix version_id must match the expected /etc/os-release VERSION_ID",
                )

        boot_steps = [
            index for index, line in enumerate(workflow_lines)
            if line == "      - name: Boot clean guest and run the extracted preview smoke"
        ]
        self.assertEqual(len(boot_steps), 1, "expected exactly one P2 clean-VM guest boot step")
        boot_step = []
        for line in workflow_lines[boot_steps[0] + 1:]:
            if line.startswith("      - "):
                break
            boot_step.append(line)
        self.assertEqual(
            boot_step.count("          VM_DISTRO: ${{ matrix.distro }}"), 1,
            "clean-VM boot step must forward matrix.distro as VM_DISTRO",
        )
        self.assertEqual(
            boot_step.count("          VM_IMAGE_URL: ${{ matrix.image_url }}"), 1,
            "clean-VM boot step must forward matrix.image_url as VM_IMAGE_URL",
        )
        self.assertEqual(
            boot_step.count("          VM_EXPECTED_ID: ${{ matrix.os_id }}"), 1,
            "clean-VM boot step must forward matrix.os_id as VM_EXPECTED_ID",
        )
        self.assertEqual(
            boot_step.count("          VM_EXPECTED_VERSION: ${{ matrix.version_id }}"), 1,
            "clean-VM boot step must forward matrix.version_id as VM_EXPECTED_VERSION",
        )
        self.assertEqual(
            boot_step.count("        run: bash scripts/clean_vm_smoke.sh"), 1,
            "clean-VM matrix metadata must be passed to the clean-VM smoke harness",
        )

        smoke_script = (repo_root / "scripts/clean_vm_smoke.sh").read_text(encoding="utf-8")
        self.assertEqual(
            smoke_script.count(': "${VM_DISTRO:?}"'), 1,
            "clean-VM harness must require VM_DISTRO",
        )
        self.assertEqual(
            smoke_script.count(': "${VM_IMAGE_URL:?}"'), 1,
            "clean-VM harness must require VM_IMAGE_URL",
        )
        self.assertEqual(
            smoke_script.count('curl --fail --location --retry 3 --output "$base" "$VM_IMAGE_URL"'), 1,
            "clean-VM harness must download the selected VM_IMAGE_URL",
        )
        self.assertEqual(
            smoke_script.count("instance-id: tong-$VM_DISTRO-$(date +%s)"), 1,
            "clean-VM harness must include VM_DISTRO in cloud-init instance metadata",
        )
        self.assertEqual(
            smoke_script.count("local-hostname: tong-$VM_DISTRO"), 1,
            "clean-VM harness must include VM_DISTRO in the guest hostname",
        )
        self.assertEqual(
            smoke_script.count('ssh "${ssh_opts[@]}" "$guest" bash /home/ci/guest-check.sh "$VM_EXPECTED_ID" "$VM_EXPECTED_VERSION"'),
            1,
            "clean-VM harness must pass VM_EXPECTED_ID and VM_EXPECTED_VERSION to guest-check.sh",
        )
        self.assertEqual(
            smoke_script.count('test "$ID" = "$1"'), 1,
            "guest-check.sh must compare the matrix OS ID with /etc/os-release ID",
        )
        self.assertEqual(
            smoke_script.count('test "$VERSION_ID" = "$2"'), 1,
            "guest-check.sh must compare the matrix version with /etc/os-release VERSION_ID",
        )


if __name__ == "__main__":
    unittest.main()
