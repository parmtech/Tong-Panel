### Journal — 18 November 2026, 03:42:36 UTC — installer recovery test

- The interrupted-install fixture in `scripts/test_dpkg_crash_recovery_lab.py` now requires exit code 1 and empty output from `dpkg-query` to establish that the package is missing. `scripts/test_run_dpkg_labs.py` tests the expected code 1 and an error code 2 with the same empty output. The mocked suite passed 5/5. A live package or guest recovery run remains pending.
- The two modified dpkg test files brought the worktree from 29 tracked modifications at 03:33:02 UTC to 31 at 03:42:36 UTC. Earlier focused suites passed for Files (22/22), ACME snapshot (7/7), Nginx preview (9/9), and the strict SBOM verifier (13/13).
- Local workflow path filters predict 13 matching workflows. Exact-head hosted runs for these changes remain pending. The 03:15:37 UTC GitHub read covered published head `6c9e20e`. Its check #134417046900 remained nonterminal. [PR #171](https://github.com/parmtech/Tong-Panel/pull/171) · [Resume guide](docs/AI_AGENT_START_HERE.md)

