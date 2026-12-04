"""Structural regression checks for immutable external workflow actions."""

import re
from pathlib import Path
import unittest


USES_LINE = re.compile(r"^\s*(?:-\s*)?uses\s*:\s*(.*?)\s*$")
EXTERNAL_COMMIT_REF = re.compile(
    r"^(?:[A-Za-z0-9_.-]+/)+[A-Za-z0-9_.-]+@[0-9a-fA-F]{40}$"
)


def workflow_uses(text):
    """Return (line number, reference) pairs for YAML uses keys."""
    references = []
    for line_number, line in enumerate(text.splitlines(), start=1):
        match = USES_LINE.match(line)
        if match is None:
            continue

        value = match.group(1).strip()
        if value.startswith(("'", '"')):
            quote = value[0]
            closing = value.find(quote, 1)
            reference = value[1:closing] if closing > 0 else value
        else:
            reference = value.split("#", maxsplit=1)[0].strip()
        references.append((line_number, reference))
    return references


def is_pinned_reference(reference):
    if reference.startswith("./"):
        return len(reference) > 2 and not any(char.isspace() for char in reference)
    return EXTERNAL_COMMIT_REF.fullmatch(reference) is not None


def find_unpinned_references(workflow_root):
    problems = []
    workflow_files = sorted(
        path for path in workflow_root.rglob("*")
        if path.is_file() and path.suffix.lower() in {".yml", ".yaml"}
    )
    if not workflow_files:
        return [f"{workflow_root}: no workflow YAML files found"]

    for path in workflow_files:
        for line_number, reference in workflow_uses(path.read_text(encoding="utf-8")):
            if not is_pinned_reference(reference):
                problems.append(f"{path}:{line_number}: unpinned action reference {reference!r}")
    return problems


def block_event_paths(text, event):
    """Extract path filters from a block-style workflow event."""
    lines = text.splitlines()
    event_lines = [index for index, line in enumerate(lines) if line == f"  {event}:"]
    if len(event_lines) != 1:
        raise AssertionError(f"expected exactly one top-level {event} event")

    event_block = []
    for line in lines[event_lines[0] + 1:]:
        if line.strip() and len(line) - len(line.lstrip(" ")) <= 2:
            break
        event_block.append(line)

    paths_lines = [index for index, line in enumerate(event_block) if line == "    paths:"]
    if len(paths_lines) != 1:
        raise AssertionError(f"expected exactly one {event}.paths block")

    paths = set()
    for line in event_block[paths_lines[0] + 1:]:
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if line.startswith("      - "):
            value = line[len("      - "):].strip()
            if len(value) >= 2 and value[0] in "'\"" and value[-1] == value[0]:
                value = value[1:-1]
            if not value:
                raise AssertionError(f"empty {event}.paths item: {line!r}")
            paths.add(value)
        elif len(line) - len(line.lstrip(" ")) == 4:
            if line[4:].startswith("-"):
                raise AssertionError(f"misindented {event}.paths item: {line!r}")
            break
        else:
            raise AssertionError(f"malformed {event}.paths item: {line!r}")
    return paths


def inline_event_paths(text, event):
    """Extract path filters from an inline workflow event paths list."""
    lines = text.splitlines()
    event_lines = [index for index, line in enumerate(lines) if line == f"  {event}:"]
    if len(event_lines) != 1:
        raise AssertionError(f"expected exactly one top-level {event} event")

    event_block = []
    for line in lines[event_lines[0] + 1:]:
        if line.strip() and len(line) - len(line.lstrip(" ")) <= 2:
            break
        event_block.append(line)

    paths_lines = [line for line in event_block if line.startswith("    paths:")]
    if len(paths_lines) != 1:
        raise AssertionError(f"expected exactly one inline {event}.paths entry")
    match = re.fullmatch(r"    paths:\s*\[(.*)\]\s*", paths_lines[0])
    if match is None:
        raise AssertionError(f"malformed inline {event}.paths entry: {paths_lines[0]!r}")

    paths = set()
    for item in match.group(1).split(","):
        item = item.strip()
        if len(item) < 2 or item[0] not in "'\"" or item[-1] != item[0]:
            raise AssertionError(f"malformed inline {event}.paths item: {item!r}")
        paths.add(item[1:-1])
    return paths


class WorkflowActionPinTests(unittest.TestCase):
    def test_requires_full_commit_sha_for_external_references(self):
        sha = "a" * 40
        self.assertTrue(is_pinned_reference(f"actions/checkout@{sha}"))
        self.assertTrue(is_pinned_reference("./.github/actions/local-check"))
        for reference in (
            "actions/checkout@v4",
            "actions/checkout@abc123",
            "actions/checkout@" + "a" * 39,
            "actions/checkout@" + "g" * 40,
            "../.github/actions/local-check",
            "docker://example/action:latest",
        ):
            with self.subTest(reference=reference):
                self.assertFalse(is_pinned_reference(reference))

    def test_extracts_uses_values_and_ignores_run_text(self):
        text = """jobs:
  build:
    steps:
      - uses: actions/checkout@aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa # v4
      - uses: './.github/actions/local-check'
        run: echo uses: actions/example@v1
"""
        self.assertEqual(
            workflow_uses(text),
            [
                (4, "actions/checkout@aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
                (5, "./.github/actions/local-check"),
            ],
        )

    def test_repository_workflow_external_references_are_pinned(self):
        repo_root = Path(__file__).resolve().parent.parent
        problems = find_unpinned_references(repo_root / ".github" / "workflows")
        self.assertEqual(problems, [], "\n".join(problems))


class WorkflowPathFilterTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.repo_root = Path(__file__).resolve().parent.parent

    def test_block_event_paths_rejects_empty_path_items(self):
        workflow = "\n".join((
            "on:",
            "  push:",
            "    paths:",
            "      - ",
            "      - 'go.sum'",
            "",
        ))
        with self.assertRaisesRegex(AssertionError, "empty push.paths item"):
            block_event_paths(workflow, "push")

    def test_p1_smoke_tracks_embedded_ui_and_sql_migrations(self):
        workflow = (self.repo_root / ".github/workflows/p1-smoke.yml").read_text(encoding="utf-8")
        required = {"cmd/tongd/ui/**", "internal/database/migrations/**"}
        for event in ("push", "pull_request"):
            with self.subTest(event=event):
                missing = required - block_event_paths(workflow, event)
                self.assertFalse(missing, f"{event}.paths omits {sorted(missing)}")

    def test_ui_browser_tracks_files_and_sites_fixture_dependencies(self):
        workflow = (self.repo_root / ".github/workflows/ui-browser-checks.yml").read_text(encoding="utf-8")
        required = {"internal/files/**", "internal/sites/**"}
        for event in ("push", "pull_request"):
            with self.subTest(event=event):
                missing = required - inline_event_paths(workflow, event)
                self.assertFalse(missing, f"{event}.paths omits {sorted(missing)}")

    def test_go_checks_tracks_root_checksum_manifest(self):
        workflow = (self.repo_root / ".github/workflows/go-checks.yml").read_text(encoding="utf-8")
        required = {"go.sum"}
        for event in ("push", "pull_request"):
            with self.subTest(event=event):
                missing = required - block_event_paths(workflow, event)
                self.assertFalse(missing, f"{event}.paths omits {sorted(missing)}")

    def test_ui_checks_tracks_typescript_project_configuration(self):
        workflow = (self.repo_root / ".github/workflows/ui-checks.yml").read_text(encoding="utf-8")
        required = {"web/tsconfig.json"}
        for event in ("push", "pull_request"):
            with self.subTest(event=event):
                missing = required - block_event_paths(workflow, event)
                self.assertFalse(missing, f"{event}.paths omits {sorted(missing)}")

    def test_api_contract_tracks_embedded_database_migrations(self):
        workflow = (self.repo_root / ".github/workflows/api-contract-checks.yml").read_text(encoding="utf-8")
        required = {"internal/database/migrations/**"}
        for event in ("push", "pull_request"):
            with self.subTest(event=event):
                missing = required - inline_event_paths(workflow, event)
                self.assertFalse(missing, f"{event}.paths omits {sorted(missing)}")


if __name__ == "__main__":
    unittest.main()
