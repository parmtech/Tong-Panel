"""Synthetic-only tests for the draft P4 compatibility matrix auditor."""

from __future__ import annotations

import contextlib
import io
import json
import os
import tempfile
import unittest
from unittest import mock
from pathlib import Path

from p4_compatibility_matrix_audit import (
    DuplicateJSONKey,
    MAX_MATRIX_BYTES,
    _local_file,
    _read_matrix,
    audit_matrix,
    main,
    profile_fingerprint,
)


SYNTHETIC_COMMIT = "a" * 40


class P4CompatibilityMatrixAuditTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.write_file("docs/phases/P0-PLANNING.md", "synthetic gate reference\n")
        self.write_file("docs/phases/P4-DESIGN-ACCEPTANCE.md", "synthetic case reference\n")
        self.write_file("artifacts/case-1.txt", "synthetic evidence one\n")
        self.write_file("artifacts/case-10.txt", "synthetic evidence ten\n")
        self.matrix = self.valid_matrix()

    def write_file(self, relative_path: str, contents: str):
        path = self.root / relative_path
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")
        return path

    def make_outside_file(self):
        outside = tempfile.TemporaryDirectory(dir=self.root.parent)
        self.addCleanup(outside.cleanup)
        path = Path(outside.name) / "outside.txt"
        path.write_text("synthetic outside-root target\n", encoding="utf-8")
        self.assertFalse(path.resolve().is_relative_to(self.root.resolve()))
        return path

    def create_symlink(self, link: Path, target: Path):
        link.parent.mkdir(parents=True, exist_ok=True)
        try:
            link.symlink_to(target)
        except OSError as exc:
            if os.name == "nt" and getattr(exc, "winerror", None) == 1314:
                self.skipTest(f"Windows symlink privilege is unavailable: {exc}")
            self.fail(f"could not create required symlink fixture: {exc}")
        self.assertTrue(link.is_symlink())

    def create_outside_symlink(self, link: Path, target: Path):
        self.create_symlink(link, target)
        self.assertFalse(link.resolve().is_relative_to(self.root.resolve()))

    def valid_matrix(self):
        profile = {
            "id": "synthetic-web-ubuntu-fixture",
            "os": "Synthetic Ubuntu 24.04",
            "architecture": "synthetic-amd64",
            "components": {"fixture-web": "fixture-version-1"},
        }
        fingerprint = profile_fingerprint(profile)
        return {
            "schema_version": 2,
            "candidate_commit": SYNTHETIC_COMMIT,
            "profiles": [profile],
            "rows": [
                {
                    "capability": "synthetic-web-capability",
                    "profile_id": profile["id"],
                    "status": "supported",
                    "available": True,
                    "prerequisite_gates": [
                        {"id": "synthetic-p0", "reference": "docs/phases/P0-PLANNING.md"}
                    ],
                    "acceptance_case_ids": ["1", "10"],
                    "blueprint_slice_ordinals": [1, 2, 3, 4, 5, 6, 7, 8],
                    "tested_commit": SYNTHETIC_COMMIT,
                    "evidence": [
                        {
                            "case_id": "1",
                            "tested_commit": SYNTHETIC_COMMIT,
                            "profile_id": profile["id"],
                            "profile_fingerprint": fingerprint,
                            "result": "passed",
                            "artifact": "artifacts/case-1.txt",
                        },
                        {
                            "case_id": "10",
                            "tested_commit": SYNTHETIC_COMMIT,
                            "profile_id": profile["id"],
                            "profile_fingerprint": fingerprint,
                            "result": "passed",
                            "artifact": "artifacts/case-10.txt",
                        },
                    ],
                    "known_limits": ["synthetic fixture only"],
                    "exclusions": ["synthetic fixture only"],
                    "reviewer_decision": {
                        "disposition": "accepted",
                        "reviewer": "synthetic-fixture-reviewer",
                    },
                }
            ],
        }

    def assert_error(self, expected: str, matrix=None, expected_commit=SYNTHETIC_COMMIT):
        errors = audit_matrix(self.matrix if matrix is None else matrix, self.root, expected_commit)
        self.assertIn(expected, errors, errors)

    def test_valid_synthetic_supported_fixture_is_only_structurally_valid(self):
        self.assertEqual([], audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT))

    def test_schema_v1_matrix_is_rejected_after_v2_bump(self):
        self.matrix["schema_version"] = 1
        self.assert_error("schema_version_unsupported:root")

    def test_blueprint_slice_ordinals_are_required_nonempty_lists(self):
        self.matrix = self.valid_matrix()
        del self.matrix["rows"][0]["blueprint_slice_ordinals"]
        self.assert_error("blueprint_slices_missing:rows[0]")

        for invalid in (None, "1", 1, {}):
            with self.subTest(value=invalid):
                self.matrix = self.valid_matrix()
                self.matrix["rows"][0]["blueprint_slice_ordinals"] = invalid
                self.assert_error("blueprint_slices_missing:rows[0]")

        self.matrix = self.valid_matrix()
        self.matrix["rows"][0]["blueprint_slice_ordinals"] = []
        self.assert_error("blueprint_slices_missing:rows[0]")

    def test_blueprint_slice_ordinals_require_unique_exact_in_range_integers(self):
        for invalid in (True, False, 1.0, "1", 0, 9):
            with self.subTest(value=invalid):
                self.matrix = self.valid_matrix()
                self.matrix["rows"][0]["blueprint_slice_ordinals"] = [invalid]
                self.assert_error(
                    "blueprint_slice_ordinal_unresolved:rows[0].blueprint_slice_ordinals[0]"
                )

        self.matrix = self.valid_matrix()
        self.matrix["rows"][0]["blueprint_slice_ordinals"] = [1, 1]
        self.assert_error(
            "blueprint_slice_ordinal_ambiguous:rows[0].blueprint_slice_ordinals[1]"
        )

    def test_blueprint_slice_coverage_is_matrix_wide_across_profiles_and_statuses(self):
        supported_row = self.matrix["rows"][0]
        supported_row["blueprint_slice_ordinals"] = [1, 2, 3, 4, 5, 6, 7]

        other_profile = dict(self.matrix["profiles"][0])
        other_profile.update(id="synthetic-web-arm64-fixture", architecture="synthetic-arm64")
        self.matrix["profiles"].append(other_profile)

        unverified_row = dict(supported_row)
        unverified_row.update(
            capability="synthetic-unverified-capability",
            profile_id=other_profile["id"],
            status="unverified",
            available=False,
            blueprint_slice_ordinals=[8],
            tested_commit=None,
            evidence=[],
            reviewer_decision={"disposition": "pending", "reviewer": ""},
        )
        self.matrix["rows"].append(unverified_row)

        # Neither row nor profile lists every slice. The unverified, unavailable
        # row with no evidence contributes the sole occurrence of slice 8.
        self.assertEqual([], audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT))

        unverified_row["blueprint_slice_ordinals"] = [7]
        self.assert_error("blueprint_slice_coverage_incomplete:root")

    def test_unverified_profile_can_be_explicitly_unavailable_without_evidence(self):
        row = self.matrix["rows"][0]
        row.update(
            status="unverified",
            available=False,
            tested_commit=None,
            evidence=[],
            reviewer_decision={"disposition": "pending", "reviewer": ""},
        )
        self.assertEqual([], audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT))

    def test_missing_or_unpinned_profiles_fail_closed(self):
        self.matrix["profiles"] = []
        self.assert_error("profiles_missing:root")

        self.matrix = self.valid_matrix()
        self.matrix["profiles"][0]["components"]["fixture-web"] = "TBD"
        self.assert_error("profile_component_unpinned:synthetic-web-ubuntu-fixture")

        for unpinned in ("10.*", ">=10.5", "10.5 - 10.9", "10.5 || 10.9", "MariaDB latest"):
            with self.subTest(version=unpinned):
                self.matrix = self.valid_matrix()
                self.matrix["profiles"][0]["components"]["fixture-web"] = unpinned
                self.assert_error("profile_component_unpinned:synthetic-web-ubuntu-fixture")

    def test_alternative_os_and_component_versions_fail_closed(self):
        for os_value in (
            "Ubuntu 24.04 or Debian 12",
            "Ubuntu 24.04 and Debian 12",
            "Ubuntu 24.04, Debian 12",
            "Ubuntu 24.04 | Debian 12",
            "Ubuntu 24.04 / Debian 12",
        ):
            with self.subTest(os=os_value):
                self.matrix = self.valid_matrix()
                self.matrix["profiles"][0]["os"] = os_value
                self.assert_error("profile_os_unpinned:synthetic-web-ubuntu-fixture")

        for version in (
            "nginx 1.26 or 1.27",
            "nginx 1.26 and 1.27",
            "nginx 1.26, 1.27",
            "1.26 || 1.27",
            "1.26 / 1.27",
        ):
            with self.subTest(version=version):
                self.matrix = self.valid_matrix()
                self.matrix["profiles"][0]["components"]["fixture-web"] = version
                self.assert_error("profile_component_unpinned:synthetic-web-ubuntu-fixture")

    def test_legitimate_single_version_formats_remain_pinned(self):
        for version in ("1:1.26.3-1ubuntu1.2", "1.2~rc1", "v1.2.3+build.7"):
            with self.subTest(version=version):
                self.matrix = self.valid_matrix()
                profile = self.matrix["profiles"][0]
                profile["components"]["fixture-web"] = version
                fingerprint = profile_fingerprint(profile)
                for evidence in self.matrix["rows"][0]["evidence"]:
                    evidence["profile_fingerprint"] = fingerprint
                self.assertEqual([], audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT))

    def test_all_profile_pins_reject_common_ranges_and_wildcards(self):
        for field, error in (
            ("os", "profile_os_unpinned"),
            ("architecture", "profile_architecture_unpinned"),
            ("components", "profile_component_unpinned"),
        ):
            for value in (
                "1.x", "1.2.x", "1.X", "v1.2.X", "x", "X",
                "Ubuntu 24.x", "Ubuntu >= 24.04", "Ubuntu>=24.04",
                "!=24.04", "!= 1.2.3", "<=24.04", ">24.04", "<24.04",
                "^24.04", "~24.04", "~=24.04", "Ubuntu 22.04 - 24.04", "24.*", "24.?",
            ):
                with self.subTest(field=field, value=value):
                    self.matrix = self.valid_matrix()
                    profile = self.matrix["profiles"][0]
                    if field == "components":
                        profile[field]["fixture-web"] = value
                    else:
                        profile[field] = value
                    # Isolate pin validation from the existing stale-evidence check.
                    for evidence in self.matrix["rows"][0]["evidence"]:
                        evidence["profile_fingerprint"] = profile_fingerprint(profile)
                    self.assertEqual(
                        [f"{error}:synthetic-web-ubuntu-fixture"],
                        audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT),
                    )

    def test_architecture_alternatives_fail_closed(self):
        for value in (
            "amd64 or arm64", "amd64 and arm64", "amd64 and/or arm64",
            "amd64, arm64", "amd64 | arm64", "amd64 / arm64",
        ):
            with self.subTest(architecture=value):
                self.matrix = self.valid_matrix()
                self.matrix["profiles"][0]["architecture"] = value
                self.assert_error("profile_architecture_unpinned:synthetic-web-ubuntu-fixture")

    def test_single_os_and_architecture_pins_remain_valid(self):
        for architecture in ("amd64", "arm64", "x86_64", "x86", "aarch64"):
            with self.subTest(architecture=architecture):
                self.matrix = self.valid_matrix()
                profile = self.matrix["profiles"][0]
                profile.update(os="Ubuntu 24.04.1 LTS", architecture=architecture)
                for evidence in self.matrix["rows"][0]["evidence"]:
                    evidence["profile_fingerprint"] = profile_fingerprint(profile)
                self.assertEqual([], audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT))

    def test_duplicate_profile_id_and_duplicate_profile_identity_are_ambiguous(self):
        self.matrix["profiles"].append(dict(self.matrix["profiles"][0]))
        self.assert_error("profile_id_ambiguous:synthetic-web-ubuntu-fixture")

        self.matrix = self.valid_matrix()
        duplicate = dict(self.matrix["profiles"][0])
        duplicate["id"] = "other-synthetic-profile-id"
        self.matrix["profiles"].append(duplicate)
        self.assert_error(
            "profile_identity_ambiguous:synthetic-web-ubuntu-fixture,other-synthetic-profile-id"
        )

    def test_duplicate_capability_profile_row_is_ambiguous(self):
        self.matrix["rows"].append(dict(self.matrix["rows"][0]))
        self.assert_error("capability_profile_ambiguous:rows[1]")

    def test_unresolved_profile_and_gate_references_fail(self):
        self.matrix["rows"][0]["profile_id"] = "missing-profile"
        self.assert_error("profile_reference_unresolved:rows[0]")

        self.matrix = self.valid_matrix()
        self.matrix["rows"][0]["prerequisite_gates"][0]["reference"] = "docs/missing.md"
        self.assert_error("reference_unresolved:rows[0].prerequisite_gates[0].reference")

    def test_stale_source_and_case_evidence_fail(self):
        self.assert_error("candidate_commit_stale:root", expected_commit="b" * 40)

        evidence = self.matrix["rows"][0]["evidence"][0]
        evidence["tested_commit"] = "b" * 40
        self.assert_error("evidence_stale:rows[0].evidence[0]")

    def test_profile_change_invalidates_bound_evidence(self):
        self.matrix["profiles"][0]["components"]["fixture-web"] = "fixture-version-2"
        self.assert_error("evidence_profile_stale:rows[0].evidence[0]")

    def test_wrong_profile_reference_in_evidence_is_rejected(self):
        self.matrix["rows"][0]["evidence"][0]["profile_id"] = "other-profile"
        self.assert_error("evidence_profile_mismatch:rows[0].evidence[0]")

    def test_unresolved_artifact_and_path_escape_fail(self):
        self.matrix["rows"][0]["evidence"][0]["artifact"] = "artifacts/missing.txt"
        self.assert_error("reference_unresolved:rows[0].evidence[0].artifact")

        self.matrix = self.valid_matrix()
        self.matrix["rows"][0]["evidence"][0]["artifact"] = "../outside.txt"
        self.assert_error("reference_outside_root:rows[0].evidence[0].artifact")

    def test_symlinked_evidence_artifact_cannot_escape_root(self):
        outside = self.make_outside_file()
        link = self.root / "artifacts" / "outside.txt"
        self.create_outside_symlink(link, outside)
        self.matrix["rows"][0]["evidence"][0]["artifact"] = "artifacts/outside.txt"

        self.assert_error("reference_unresolved:rows[0].evidence[0].artifact")

    def test_symlinked_prerequisite_gate_reference_cannot_escape_root(self):
        outside = self.make_outside_file()
        link = self.root / "docs" / "phases" / "outside.md"
        self.create_outside_symlink(link, outside)
        self.matrix["rows"][0]["prerequisite_gates"][0]["reference"] = (
            "docs/phases/outside.md"
        )

        self.assert_error("reference_unresolved:rows[0].prerequisite_gates[0].reference")

    def test_unknown_duplicate_and_uncovered_acceptance_cases_fail(self):
        self.matrix["rows"][0]["acceptance_case_ids"].append("11")
        self.assert_error("acceptance_case_unresolved:rows[0].acceptance_case_ids[2]")

        self.matrix = self.valid_matrix()
        self.matrix["rows"][0]["acceptance_case_ids"].append("1")
        self.assert_error("acceptance_case_ambiguous:rows[0].acceptance_case_ids[2]")

        self.matrix = self.valid_matrix()
        self.matrix["rows"][0]["evidence"].pop()
        self.assert_error("supported_evidence_incomplete:rows[0]")

    def test_duplicate_passing_case_evidence_is_ambiguous_with_a_distinct_artifact(self):
        evidence = self.matrix["rows"][0]["evidence"]
        case_one = next(item for item in evidence if item["case_id"] == "1")
        second_artifact = "artifacts/case-1-repeat.txt"
        self.write_file(second_artifact, "second synthetic case 1 result\n")
        evidence.append({**case_one, "artifact": second_artifact})

        self.assertEqual(
            ["evidence_case_ambiguous:rows[0].evidence[2]"],
            audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT),
        )
        evidence.pop()
        self.assertEqual([], audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT))

    def test_supported_row_rejects_failed_or_stale_row_commit(self):
        self.matrix["rows"][0]["evidence"][0]["result"] = "blocked"
        self.assert_error("supported_evidence_not_passed:rows[0].evidence[0]")

        self.matrix = self.valid_matrix()
        self.matrix["rows"][0]["tested_commit"] = "b" * 40
        self.assert_error("supported_tested_commit_stale:rows[0]")

    def test_non_supported_statuses_cannot_be_available(self):
        for status in ("unsupported", "experimental", "unverified"):
            with self.subTest(status=status):
                self.matrix = self.valid_matrix()
                self.matrix["rows"][0]["status"] = status
                self.matrix["rows"][0]["available"] = True
                self.assert_error("non_supported_marked_available:rows[0]")

    def test_duplicate_json_keys_are_rejected(self):
        path = self.write_file(
            "duplicate-keys.json",
            '{"schema_version":2,"schema_version":2}',
        )
        with self.assertRaises(DuplicateJSONKey):
            _read_matrix(path)

    def test_nonstandard_json_constants_are_rejected_by_reader(self):
        for constant in ("NaN", "Infinity", "-Infinity"):
            with self.subTest(constant=constant):
                path = self.write_file("nonstandard-constant.json", f'{{"value":{constant}}}')
                with self.assertRaisesRegex(ValueError, "non-standard JSON constant"):
                    _read_matrix(path)

    def test_cli_rejects_nonstandard_json_constants_without_approval(self):
        for constant in ("NaN", "Infinity", "-Infinity"):
            with self.subTest(constant=constant):
                matrix_path = self.write_file(
                    "nonstandard-matrix.json",
                    '{"schema_version":2,"candidate_commit":"'
                    + SYNTHETIC_COMMIT
                    + '","profiles":[],"rows":[],"extra":'
                    + constant
                    + "}",
                )
                output = io.StringIO()
                with contextlib.redirect_stdout(output):
                    exit_code = main(
                        [
                            matrix_path.name,
                            "--root",
                            str(self.root),
                            "--expected-source-commit",
                            SYNTHETIC_COMMIT,
                        ]
                    )
                self.assertEqual(1, exit_code)
                result = json.loads(output.getvalue())
                self.assertFalse(result["structurally_valid"])
                self.assertFalse(result["product_support_approval"])
                self.assertEqual(["matrix_unreadable:ValueError"], result["errors"])

    def test_cli_reads_checked_target_after_original_matrix_symlink_is_retargeted(self):
        # The validated target and its parent stay stable; only the caller's
        # original symlink changes. This does not test hostile parent replacement.
        matrix_path = self.write_file("synthetic-matrix.json", json.dumps(self.matrix))
        link = self.root / "matrix-link.json"
        self.create_symlink(link, matrix_path)
        outside = self.make_outside_file()
        checked = False

        def retarget_after_check(root, reference, location, errors):
            nonlocal checked
            resolved = _local_file(root, reference, location, errors)
            if location == "matrix":
                checked = True
                self.assertEqual(matrix_path.resolve(), resolved)
                link.unlink()
                self.create_outside_symlink(link, outside)
            return resolved

        output = io.StringIO()
        with mock.patch("p4_compatibility_matrix_audit._local_file", side_effect=retarget_after_check):
            with contextlib.redirect_stdout(output):
                exit_code = main([
                    link.name, "--root", str(self.root),
                    "--expected-source-commit", SYNTHETIC_COMMIT,
                ])
        self.assertTrue(checked)
        self.assertEqual(0, exit_code)
        result = json.loads(output.getvalue())
        self.assertTrue(result["structurally_valid"])
        self.assertFalse(result["product_support_approval"])
        self.assertEqual([], result["errors"])

    def test_cli_reports_root_resolution_failures_without_approval(self):
        for failure in (OSError("unavailable root"), RuntimeError("symlink loop"), ValueError("invalid root")):
            with self.subTest(failure=type(failure).__name__):
                output = io.StringIO()
                with mock.patch.object(Path, "resolve", side_effect=failure):
                    with contextlib.redirect_stdout(output):
                        exit_code = main([
                            "matrix.json", "--root", str(self.root),
                            "--expected-source-commit", SYNTHETIC_COMMIT,
                        ])
                self.assertEqual(1, exit_code)
                result = json.loads(output.getvalue())
                self.assertFalse(result["structurally_valid"])
                self.assertFalse(result["product_support_approval"])
                self.assertEqual([f"matrix_unreadable:{type(failure).__name__}"], result["errors"])

    def test_cli_rejects_invalid_utf8_without_approval(self):
        matrix_path = self.root / "invalid-utf8-matrix.json"
        matrix_path.write_bytes(b'{"schema_version":2,"invalid":"\xff"}')
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            exit_code = main(
                [
                    matrix_path.name,
                    "--root",
                    str(self.root),
                    "--expected-source-commit",
                    SYNTHETIC_COMMIT,
                ]
            )
        self.assertEqual(1, exit_code)
        result = json.loads(output.getvalue())
        self.assertFalse(result["structurally_valid"])
        self.assertFalse(result["product_support_approval"])
        self.assertEqual(["matrix_unreadable:UnicodeDecodeError"], result["errors"])

    def test_oversized_matrix_is_bounded(self):
        oversized = self.root / "oversized.json"
        oversized.write_bytes(b" " * (MAX_MATRIX_BYTES + 1))
        with self.assertRaisesRegex(ValueError, "size limit"):
            _read_matrix(oversized)

    def test_matrix_at_size_limit_is_accepted(self):
        at_limit = self.root / "at-limit.json"
        raw = b"{}" + b" " * (MAX_MATRIX_BYTES - 2)
        self.assertEqual(MAX_MATRIX_BYTES, len(raw))
        at_limit.write_bytes(raw)
        self.assertEqual({}, _read_matrix(at_limit))

    def test_cli_rejects_oversized_matrix_without_approval(self):
        matrix_path = self.root / "oversized.json"
        matrix_path.write_bytes(b" " * (MAX_MATRIX_BYTES + 1))
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            exit_code = main(
                [
                    matrix_path.name,
                    "--root",
                    str(self.root),
                    "--expected-source-commit",
                    SYNTHETIC_COMMIT,
                ]
            )
        self.assertEqual(1, exit_code)
        result = json.loads(output.getvalue())
        self.assertFalse(result["structurally_valid"])
        self.assertFalse(result["product_support_approval"])
        self.assertEqual(["matrix_unreadable:ValueError"], result["errors"])

    def test_schema_version_rejects_boolean(self):
        self.matrix["schema_version"] = True
        self.assert_error("schema_version_unsupported:root")

    def test_malformed_types_and_unknown_fields_fail_closed(self):
        self.matrix["schema_version"] = 2.0
        self.matrix["rows"][0]["status"] = []
        self.matrix["rows"][0]["unexpected"] = "ignored-by-no-one"
        self.matrix["rows"][0]["reviewer_decision"]["disposition"] = []
        self.matrix["rows"][0]["evidence"][0]["result"] = []
        errors = audit_matrix(self.matrix, self.root, SYNTHETIC_COMMIT)
        self.assertIn("status_invalid:rows[0]", errors)
        self.assertIn("schema_version_unsupported:root", errors)
        self.assertIn("field_unknown:rows[0].unexpected", errors)
        self.assertIn("reviewer_decision_missing:rows[0]", errors)
        self.assertIn("evidence_result_invalid:rows[0].evidence[0]", errors)

    def test_cli_always_states_that_product_support_is_not_approved(self):
        matrix_path = self.write_file("synthetic-matrix.json", json.dumps(self.matrix))
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            exit_code = main(
                [
                    matrix_path.name,
                    "--root",
                    str(self.root),
                    "--expected-source-commit",
                    SYNTHETIC_COMMIT,
                ]
            )
        self.assertEqual(0, exit_code)
        result = json.loads(output.getvalue())
        self.assertTrue(result["structurally_valid"])
        self.assertFalse(result["product_support_approval"])
        self.assertEqual("draft structural consistency only", result["tool_scope"])

    def test_cli_rejects_wildcard_without_product_support_approval(self):
        profile = self.matrix["profiles"][0]
        profile["components"]["fixture-web"] = "1.2.x"
        for evidence in self.matrix["rows"][0]["evidence"]:
            evidence["profile_fingerprint"] = profile_fingerprint(profile)
        matrix_path = self.write_file("synthetic-matrix.json", json.dumps(self.matrix))
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            exit_code = main([
                matrix_path.name, "--root", str(self.root),
                "--expected-source-commit", SYNTHETIC_COMMIT,
            ])
        self.assertEqual(1, exit_code)
        result = json.loads(output.getvalue())
        self.assertFalse(result["structurally_valid"])
        self.assertFalse(result["product_support_approval"])
        self.assertEqual(
            ["profile_component_unpinned:synthetic-web-ubuntu-fixture"], result["errors"]
        )


if __name__ == "__main__":
    unittest.main()
