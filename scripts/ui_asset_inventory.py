#!/usr/bin/env python3
"""Generate or check the unsigned developer archive's supplementary UI inventory."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile


REPO = Path(__file__).resolve().parents[1]
MAX_MANIFEST_BYTES = 4 * 1024 * 1024
TARGET = {"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0", "GOTOOLCHAIN": "local"}


class InventoryError(ValueError):
    pass


def require(condition, message):
    if not condition:
        raise InventoryError(message)


def unique_members(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, "duplicate JSON member")
        result[key] = value
    return result


def package_path(name):
    require(isinstance(name, str) and name, "invalid embed path")
    name.encode("utf-8", "strict")
    parts = name.split("/")
    require(all(part not in ("", ".", "..") for part in parts)
            and "\\" not in name and ":" not in name
            and all(ord(char) >= 32 and ord(char) != 127 for char in name),
            "invalid embed path")
    return name


def validate_manifest(document):
    require(isinstance(document, dict) and set(document) == {"schema_version", "assets"}
            and type(document["schema_version"]) is int and document["schema_version"] == 1,
            "invalid UI inventory schema")
    assets = document["assets"]
    require(isinstance(assets, list), "invalid UI inventory rows")
    previous = ""
    for row in assets:
        require(isinstance(row, dict) and set(row) == {"path", "bytes", "sha256"},
                "invalid UI inventory row")
        name = package_path(row["path"])
        require(name.startswith("ui/") and name > previous, "unordered, duplicate or non-UI path")
        require(type(row["bytes"]) is int and row["bytes"] >= 0, "invalid UI asset byte count")
        require(isinstance(row["sha256"], str) and re.fullmatch(r"[0-9a-f]{64}", row["sha256"]),
                "invalid UI asset SHA-256")
        previous = name
    require(any(row["path"] == "ui/index.html" for row in assets), "missing UI index")
    return document


def read_manifest(path):
    require(path.is_file() and not path.is_symlink(), "inventory must be a regular file")
    with path.open("rb") as source:
        raw = source.read(MAX_MANIFEST_BYTES + 1)
    require(len(raw) <= MAX_MANIFEST_BYTES, "UI inventory exceeds size limit")
    return validate_manifest(json.loads(raw.decode("utf-8"), object_pairs_hook=unique_members))


def source_inventory(repo):
    package_dir = (repo / "cmd" / "tongd").resolve(strict=True)
    listed = subprocess.run(["go", "list", "-json", "./cmd/tongd"], cwd=repo,
                            env={**os.environ, **TARGET}, check=True, capture_output=True,
                            timeout=60)
    package = json.loads(listed.stdout, object_pairs_hook=unique_members)
    require(isinstance(package, dict) and package.get("Name") == "main"
            and isinstance(package.get("Dir"), str)
            and Path(package["Dir"]).resolve() == package_dir, "unexpected Go package")
    names = package.get("EmbedFiles")
    require(isinstance(names, list), "missing production Go EmbedFiles")
    assets = []
    for name in sorted(package_path(item) for item in names):
        if not name.startswith("ui/"):
            continue
        path = package_dir / name
        require(path.resolve(strict=True) == path and path.is_file(), "invalid UI embed file")
        size = 0
        digest = hashlib.sha256()
        with path.open("rb") as source:
            while chunk := source.read(64 * 1024):
                size += len(chunk)
                digest.update(chunk)
        assets.append({"path": name, "bytes": size, "sha256": digest.hexdigest()})
    return validate_manifest({"schema_version": 1, "assets": assets})


def write_manifest(path, document, repo):
    target = path.resolve()
    require(not path.is_symlink() and not target.is_relative_to((repo / "cmd" / "tongd" / "ui").resolve()),
            "write the inventory outside the embedded UI tree")
    encoded = (json.dumps(validate_manifest(document), indent=2) + "\n").encode("utf-8")
    require(len(encoded) <= MAX_MANIFEST_BYTES, "UI inventory exceeds size limit")
    with tempfile.TemporaryDirectory(dir=target.parent) as temporary:
        staged = Path(temporary) / "inventory.json"
        staged.write_bytes(encoded)
        staged.replace(target)


def check_manifest(path, expected):
    require(read_manifest(path) == expected, "UI inventory differs from the Go-selected source assets")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("generate", "check"))
    parser.add_argument("manifest", type=Path)
    args = parser.parse_args()
    inventory = source_inventory(REPO)
    if args.action == "generate":
        write_manifest(args.manifest, inventory, REPO)
    else:
        check_manifest(args.manifest, inventory)
    print(f"{args.action}: {len(inventory['assets'])} Go-selected UI assets")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RecursionError, subprocess.SubprocessError) as error:
        sys.exit(f"UI inventory failed: {error}")
