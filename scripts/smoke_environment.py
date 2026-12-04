#!/usr/bin/env python3
"""Shared helpers for disposable developer-binary smoke checks."""

import os
import subprocess
import sys


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def child_environment(**fixture):
    # Absolute executable paths and explicit fixture paths need no PATH/HOME.
    # SystemRoot preserves Windows loader compatibility; match its key ignoring case.
    result = {}
    if sys.platform == "win32":
        for key, value in os.environ.items():
            if key.upper() == "SYSTEMROOT":
                result["SystemRoot"] = value
                break
    result.update(fixture)
    return result


if __name__ == "__main__":
    if len(sys.argv) < 2:
        sys.exit("usage: smoke_environment.py BINARY [ARG ...]")
    sys.exit(subprocess.run(sys.argv[1:], env=child_environment(), timeout=15).returncode)
