import base64
import copy
from contextlib import redirect_stderr, redirect_stdout
import hashlib
from io import StringIO
import json
from pathlib import Path
import stat
import subprocess
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from verify_binary_sbom import InvalidSBOM, main, unique_pairs, verify_document, verify_files


class BinarySBOMTests(unittest.TestCase):
    def setUp(self):
        self.main = "example.test/panel/cmd/server"
        self.digest = "a" * 64
        self.build = {
            "Path": self.main, "GoVersion": "go1.27.3",
            "Main": {"Path": "example.test/panel", "Version": "(devel)"},
            "Deps": [{"Path": "example.test/library", "Version": "v1.2.3",
                      "Sum": "h1:" + base64.b64encode(bytes(32)).decode()}],
            "Settings": [{"Key": key, "Value": value} for key, value in
                         {"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0"}.items()],
        }
        self.document = {
            "bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
            "metadata": {
                "component": {"bom-ref": "app", "type": "application", "name": "example.test/panel",
                              "purl": "pkg:golang/example.test/panel?goarch=amd64&goos=linux&type=module#cmd/server"},
                "properties": [{"name": key, "value": value} for key, value in {
                    "cdx:gomod:binary:hash:SHA-256": self.digest,
                    "cdx:gomod:binary:name": "server",
                    "cdx:gomod:build:env:GOOS": "linux",
                    "cdx:gomod:build:env:GOARCH": "amd64",
                    "cdx:gomod:build:env:CGO_ENABLED": "0",
                    "cdx:gomod:build:env:GOVERSION": "go1.27.3",
                }.items()],
            },
            "components": [
                {"bom-ref": "lib", "type": "library", "name": "example.test/library", "version": "v1.2.3",
                 "purl": "pkg:golang/example.test/library@v1.2.3?goarch=amd64&goos=linux&type=module",
                 "hashes": [{"alg": "SHA-256", "content": "0" * 64}]},
                {"bom-ref": "std", "type": "library", "name": "std", "version": "go1.27.3",
                 "purl": "pkg:golang/std@go1.27.3?goarch=amd64&goos=linux&type=module"},
            ],
            "dependencies": [{"ref": "app", "dependsOn": ["lib"]}, {"ref": "lib"}, {"ref": "std"}],
        }

    def verify(self, document=None, build=None, digest=None, main=None):
        verify_document(document or self.document, build or self.build,
                        digest or self.digest, "server", main or self.main)

    def test_accepts_complete_binary_inventory(self):
        self.verify()
        self.document["dependencies"][1]["dependsOn"] = []
        self.verify()
        self.document["metadata"]["component"]["components"] = []
        self.verify()

    def test_rejects_invalid_document_versions(self):
        for spelling in ("true", "1.0", "1e0", '"1"', "2"):
            document = copy.deepcopy(self.document)
            document["version"] = json.loads(spelling)
            with self.subTest(version=spelling), self.assertRaisesRegex(InvalidSBOM, "unexpected document version"):
                self.verify(document=document)

    def test_rejects_changed_binary_and_wrong_application(self):
        for kwargs in [{"digest": "b" * 64}, {"main": "example.test/panel/cmd/client"}]:
            with self.subTest(kwargs=kwargs), self.assertRaises(InvalidSBOM):
                self.verify(**kwargs)

    def test_rejects_missing_extra_and_duplicate_modules(self):
        for change in ["missing", "extra", "duplicate"]:
            document = copy.deepcopy(self.document)
            if change == "missing":
                document["components"].pop(0)
            else:
                component = copy.deepcopy(document["components"][0])
                if change == "extra":
                    component.update({"name": "unexpected", "bom-ref": "extra"})
                document["components"].append(component)
            with self.subTest(change=change), self.assertRaises(InvalidSBOM):
                self.verify(document=document)

    def test_rejects_dependency_version_checksum_and_toolchain_tampering(self):
        for field in ["version", "hashes", "stdlib"]:
            document = copy.deepcopy(self.document)
            if field == "stdlib":
                document["components"][1]["version"] = "go1.0"
            elif field == "hashes":
                document["components"][0]["hashes"][0]["content"] = "f" * 64
            else:
                document["components"][0]["version"] = "v9.0.0"
            with self.subTest(field=field), self.assertRaises(InvalidSBOM):
                self.verify(document=document)

    def test_rejects_wrong_target_in_binary_metadata_and_purls(self):
        build = copy.deepcopy(self.build)
        build["Settings"][0]["Value"] = "windows"
        with self.assertRaises(InvalidSBOM):
            self.verify(build=build)
        for component in ["root", "library", "std"]:
            document = copy.deepcopy(self.document)
            item = document["metadata"]["component"] if component == "root" else document["components"][component == "std"]
            item["purl"] = item["purl"].replace("goos=linux", "goos=windows")
            with self.subTest(component=component), self.assertRaises(InvalidSBOM):
                self.verify(document=document)

    def test_rejects_duplicate_properties_and_broken_edges(self):
        document = copy.deepcopy(self.document)
        document["metadata"]["properties"].append(document["metadata"]["properties"][0])
        with self.assertRaises(InvalidSBOM):
            self.verify(document=document)
        for targets in [[], ["lib", "unknown"], ["lib", "lib"]]:
            document = copy.deepcopy(self.document)
            document["dependencies"][0]["dependsOn"] = targets
            with self.subTest(targets=targets), self.assertRaises(InvalidSBOM):
                self.verify(document=document)

    def test_rejects_invalid_library_references_even_when_graph_matches(self):
        for ref in (1, True, "", None, []):
            document = copy.deepcopy(self.document)
            document["components"][0]["bom-ref"] = ref
            document["dependencies"][0]["dependsOn"] = [ref]
            document["dependencies"][1]["ref"] = ref
            with self.subTest(ref=ref), self.assertRaisesRegex(InvalidSBOM, "component reference"):
                self.verify(document=document)

    def test_rejects_extra_library_nested_under_application(self):
        for ref in ("extra", "lib"):
            document = copy.deepcopy(self.document)
            document["metadata"]["component"]["components"] = [
                {"type": "library", "name": "example.test/extra", "bom-ref": ref}
            ]
            with self.subTest(ref=ref), self.assertRaisesRegex(InvalidSBOM, "nested application components"):
                self.verify(document=document)

    def test_library_nested_components_must_be_absent_or_an_empty_array(self):
        child = {"type": "library", "name": "example.test/child", "bom-ref": "child"}
        for index, component in enumerate(self.document["components"]):
            document = copy.deepcopy(self.document)
            library = document["components"][index]
            for fields in ({}, {"components": []}):
                library.update(fields)
                with self.subTest(library=component["name"], fields=fields):
                    self.verify(document=document)
            for invalid in (None, False, 0, "", {}, [child]):
                library["components"] = invalid
                with self.subTest(library=component["name"], components=invalid):
                    with self.assertRaisesRegex(InvalidSBOM, "component kind or nesting"):
                        self.verify(document=document)

    def test_requires_dependencies_array_for_standard_library_only_binary(self):
        self.build["Deps"] = []
        self.document["components"] = [component for component in self.document["components"]
                                       if component["name"] == "std"]
        self.document["dependencies"] = []
        self.verify()
        for invalid in ({}, ""):
            self.document["dependencies"] = invalid
            with self.subTest(dependencies=invalid), self.assertRaises(InvalidSBOM):
                self.verify()

    def test_requires_nonempty_string_dependency_references(self):
        for entry in ({}, {"ref": ""}, {"ref": 1}, {"ref": True}, {"ref": None}, {"ref": {}}):
            document = copy.deepcopy(self.document)
            document["dependencies"][1] = entry
            with self.subTest(entry=entry), self.assertRaises(InvalidSBOM):
                self.verify(document=document)

    def test_requires_array_of_nonempty_strings_for_dependency_targets(self):
        for targets in ({"lib": True}, "lib", 1, True, None, [""], [1], ["lib", {}]):
            document = copy.deepcopy(self.document)
            document["dependencies"][0]["dependsOn"] = targets
            with self.subTest(targets=targets), self.assertRaises(InvalidSBOM):
                self.verify(document=document)

    def test_rejects_uninventoried_module_replacements(self):
        build = copy.deepcopy(self.build)
        build["Deps"][0]["Replace"] = {"Path": "../local"}
        with self.assertRaises(InvalidSBOM):
            self.verify(build=build)

    def test_rejects_duplicate_json_members(self):
        with self.assertRaises(InvalidSBOM):
            json.loads('{"components": [], "components": []}', object_pairs_hook=unique_pairs)

    def test_duplicate_build_metadata_members_fail_closed_through_cli(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "server"
            sbom = root / "server.cdx.json"
            contents = b"synthetic unexecuted binary fixture"
            binary.write_bytes(contents)

            document = copy.deepcopy(self.document)
            binary_hash = next(
                item for item in document["metadata"]["properties"]
                if item["name"] == "cdx:gomod:binary:hash:SHA-256"
            )
            binary_hash["value"] = hashlib.sha256(contents).hexdigest()
            sbom.write_text(json.dumps(document), encoding="utf-8")

            command = ["go", "version", "-m", "-json", str(binary)]
            stdout = StringIO()
            stderr = StringIO()
            duplicate_metadata = '{"Path": "example.test/panel/cmd/server", "Path": "example.test/other/cmd/server"}'
            with patch(
                "verify_binary_sbom.subprocess.run",
                return_value=SimpleNamespace(stdout=duplicate_metadata),
            ) as metadata_command:
                with redirect_stdout(stdout), redirect_stderr(stderr):
                    result = main(["verify_binary_sbom.py", str(binary), str(sbom), self.main])

            self.assertEqual(result, 1)
            self.assertNotIn("binary-bound SBOM inventory and checksums verified", stdout.getvalue())
            self.assertIn("duplicate JSON member", stderr.getvalue())
            metadata_command.assert_called_once_with(
                command,
                check=True,
                capture_output=True,
                text=True,
                timeout=30,
            )

    def test_duplicate_sbom_members_fail_closed_through_cli(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "server"
            sbom = root / "server.cdx.json"
            binary.write_bytes(b"synthetic unexecuted binary fixture")
            sbom.write_text(
                '{"bomFormat": "CycloneDX", "bomFormat": "CycloneDX"}',
                encoding="utf-8",
            )

            stdout = StringIO()
            stderr = StringIO()
            with patch("verify_binary_sbom.subprocess.run") as metadata_command:
                with redirect_stdout(stdout), redirect_stderr(stderr):
                    result = main(["verify_binary_sbom.py", str(binary), str(sbom), self.main])

            self.assertEqual(result, 1)
            self.assertNotIn("binary-bound SBOM inventory and checksums verified", stdout.getvalue())
            self.assertIn("duplicate JSON member", stderr.getvalue())
            metadata_command.assert_not_called()

    def test_nonstandard_sbom_constants_fail_closed_through_cli(self):
        for constant in ("NaN", "Infinity", "-Infinity"):
            with self.subTest(constant=constant), TemporaryDirectory() as temporary_directory:
                root = Path(temporary_directory)
                binary = root / "server"
                sbom = root / "server.cdx.json"
                contents = b"synthetic unexecuted binary fixture"
                binary.write_bytes(contents)

                document = copy.deepcopy(self.document)
                binary_hash = next(
                    item for item in document["metadata"]["properties"]
                    if item["name"] == "cdx:gomod:binary:hash:SHA-256"
                )
                binary_hash["value"] = hashlib.sha256(contents).hexdigest()
                serialized = json.dumps(document)
                sbom.write_text(
                    serialized[:-1] + ', "ignoredExtension": ' + constant + '}',
                    encoding="utf-8",
                )

                stdout = StringIO()
                stderr = StringIO()
                with patch("verify_binary_sbom.subprocess.run") as metadata_command:
                    with redirect_stdout(stdout), redirect_stderr(stderr):
                        result = main(["verify_binary_sbom.py", str(binary), str(sbom), self.main])

                self.assertEqual(result, 1)
                self.assertNotIn("binary-bound SBOM inventory and checksums verified", stdout.getvalue())
                self.assertIn("non-standard JSON constant: " + constant, stderr.getvalue())
                metadata_command.assert_not_called()

    def test_nonstandard_build_metadata_constants_fail_closed_through_cli(self):
        for constant in ("NaN", "Infinity", "-Infinity"):
            with self.subTest(constant=constant), TemporaryDirectory() as temporary_directory:
                root = Path(temporary_directory)
                binary = root / "server"
                sbom = root / "server.cdx.json"
                contents = b"synthetic unexecuted binary fixture"
                binary.write_bytes(contents)

                document = copy.deepcopy(self.document)
                binary_hash = next(
                    item for item in document["metadata"]["properties"]
                    if item["name"] == "cdx:gomod:binary:hash:SHA-256"
                )
                binary_hash["value"] = hashlib.sha256(contents).hexdigest()
                sbom.write_text(json.dumps(document), encoding="utf-8")

                command = ["go", "version", "-m", "-json", str(binary)]
                metadata = json.dumps(self.build)
                metadata = metadata[:-1] + ", \"ignoredExtension\": " + constant + "}"
                stdout = StringIO()
                stderr = StringIO()
                with patch(
                    "verify_binary_sbom.subprocess.run",
                    return_value=SimpleNamespace(stdout=metadata),
                ) as metadata_command:
                    with redirect_stdout(stdout), redirect_stderr(stderr):
                        result = main(["verify_binary_sbom.py", str(binary), str(sbom), self.main])

                self.assertEqual(result, 1)
                self.assertNotIn("binary-bound SBOM inventory and checksums verified", stdout.getvalue())
                self.assertIn("non-standard JSON constant: " + constant, stderr.getvalue())
                metadata_command.assert_called_once_with(
                    command,
                    check=True,
                    capture_output=True,
                    text=True,
                    timeout=30,
                )

    def test_reads_build_metadata_without_executing_binary(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "server"
            sbom = root / "server.cdx.json"
            contents = b"synthetic unexecuted binary fixture"
            binary.write_bytes(contents)

            document = copy.deepcopy(self.document)
            binary_hash = next(
                item for item in document["metadata"]["properties"]
                if item["name"] == "cdx:gomod:binary:hash:SHA-256"
            )
            binary_hash["value"] = hashlib.sha256(contents).hexdigest()
            sbom.write_text(json.dumps(document), encoding="utf-8")

            with patch(
                "verify_binary_sbom.subprocess.run",
                return_value=SimpleNamespace(stdout=json.dumps(self.build)),
            ) as metadata_command:
                verify_files(binary, sbom, self.main)

            metadata_command.assert_called_once_with(
                ["go", "version", "-m", "-json", str(binary)],
                check=True,
                capture_output=True,
                text=True,
                timeout=30,
            )

    def test_metadata_command_failure_fails_closed(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "server"
            sbom = root / "server.cdx.json"
            contents = b"synthetic unexecuted binary fixture"
            binary.write_bytes(contents)

            document = copy.deepcopy(self.document)
            binary_hash = next(
                item for item in document["metadata"]["properties"]
                if item["name"] == "cdx:gomod:binary:hash:SHA-256"
            )
            binary_hash["value"] = hashlib.sha256(contents).hexdigest()
            sbom.write_text(json.dumps(document), encoding="utf-8")

            command = ["go", "version", "-m", "-json", str(binary)]
            stdout = StringIO()
            stderr = StringIO()
            with patch(
                "verify_binary_sbom.subprocess.run",
                side_effect=subprocess.CalledProcessError(1, command),
            ) as metadata_command:
                with redirect_stdout(stdout), redirect_stderr(stderr):
                    result = main(["verify_binary_sbom.py", str(binary), str(sbom), self.main])

            self.assertEqual(result, 1)
            self.assertNotIn("binary-bound SBOM inventory and checksums verified", stdout.getvalue())
            self.assertIn("SBOM verification failed:", stderr.getvalue())
            metadata_command.assert_called_once_with(
                command,
                check=True,
                capture_output=True,
                text=True,
                timeout=30,
            )

    def test_malformed_binary_metadata_fails_closed(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "server"
            sbom = root / "server.cdx.json"
            contents = b"synthetic unexecuted binary fixture"
            binary.write_bytes(contents)

            document = copy.deepcopy(self.document)
            binary_hash = next(
                item for item in document["metadata"]["properties"]
                if item["name"] == "cdx:gomod:binary:hash:SHA-256"
            )
            binary_hash["value"] = hashlib.sha256(contents).hexdigest()
            sbom.write_text(json.dumps(document), encoding="utf-8")

            command = ["go", "version", "-m", "-json", str(binary)]
            stdout = StringIO()
            stderr = StringIO()
            with patch(
                "verify_binary_sbom.subprocess.run",
                return_value=SimpleNamespace(stdout="{ malformed JSON"),
            ) as metadata_command:
                with redirect_stdout(stdout), redirect_stderr(stderr):
                    result = main(["verify_binary_sbom.py", str(binary), str(sbom), self.main])

            self.assertEqual(result, 1)
            self.assertNotIn("binary-bound SBOM inventory and checksums verified", stdout.getvalue())
            self.assertIn("SBOM verification failed:", stderr.getvalue())
            metadata_command.assert_called_once_with(
                command,
                check=True,
                capture_output=True,
                text=True,
                timeout=30,
            )

    def test_rejects_symlink_inputs_before_go_metadata_subprocess(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "tongd"
            sbom = root / "tongd.cdx.json"
            linked_binary = root / "linked-tongd"
            linked_sbom = root / "linked-tongd.cdx.json"
            binary.write_bytes(b"not executed")
            sbom.write_text("{}", encoding="utf-8")

            symlinks = ((linked_binary, binary), (linked_sbom, sbom))
            emulated_links = set()
            for link, target in symlinks:
                try:
                    link.symlink_to(target)
                except (OSError, NotImplementedError):
                    emulated_links.add(link)

            real_lstat = Path.lstat

            def synthetic_lstat(path, *args, **kwargs):
                if path in emulated_links:
                    return SimpleNamespace(st_mode=stat.S_IFLNK | 0o777)
                return real_lstat(path, *args, **kwargs)

            def assert_symlink_paths_rejected():
                for invalid_binary, invalid_sbom in (
                    (linked_binary, sbom),
                    (binary, linked_sbom),
                ):
                    with self.subTest(binary=invalid_binary, sbom=invalid_sbom):
                        with self.assertRaisesRegex(InvalidSBOM, "regular file"):
                            verify_files(invalid_binary, invalid_sbom, self.main)

            with patch("verify_binary_sbom.subprocess.run") as go_version:
                if emulated_links:
                    with patch.object(Path, "lstat", new=synthetic_lstat):
                        assert_symlink_paths_rejected()
                else:
                    assert_symlink_paths_rejected()
                go_version.assert_not_called()

    def test_rejects_directory_inputs_before_go_metadata_subprocess(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "tongd"
            sbom = root / "tongd.cdx.json"
            input_directory = root / "input-directory"
            binary.write_bytes(b"not executed")
            sbom.write_text("{}", encoding="utf-8")
            input_directory.mkdir()

            invalid_pairs = [
                (input_directory, sbom),
                (binary, input_directory),
            ]
            with patch("verify_binary_sbom.subprocess.run") as go_version:
                for invalid_binary, invalid_sbom in invalid_pairs:
                    with self.subTest(binary=invalid_binary, sbom=invalid_sbom):
                        with self.assertRaisesRegex(InvalidSBOM, "regular file"):
                            verify_files(invalid_binary, invalid_sbom, self.main)
                go_version.assert_not_called()

    def test_rejects_oversized_sbom_before_go_metadata_subprocess(self):
        with TemporaryDirectory() as temporary_directory:
            root = Path(temporary_directory)
            binary = root / "tongd"
            sbom = root / "tongd.cdx.json"
            binary.write_bytes(b"not executed")
            sbom.write_bytes(b"x" * (4 * 1024 * 1024 + 1))

            with patch("verify_binary_sbom.subprocess.run") as go_version:
                with self.assertRaisesRegex(InvalidSBOM, "SBOM exceeds size bound"):
                    verify_files(binary, sbom, self.main)
                go_version.assert_not_called()


if __name__ == "__main__":
    unittest.main()
