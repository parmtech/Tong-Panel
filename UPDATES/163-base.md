### Journal ? offline model CI repair (17 November 2026, 14:06 Australia/Sydney)

- **Task/owner:** PR #171 exact-head model CI repair; coordinator.
- **Branch/commits:** codex/tong-panel-candidate-20261116; source fix 3ff61ebe489342c418b2590670123a6fd4f55c44 on PR parent 7f3c1c6a9fbeebfc1f1484b24ce447ef71308d13; PR #171.
- **State:** committed locally, not pushed at this snapshot. Fixes the P2 synthetic digest identity lookup and P3/P4 offline regression-test failures. No product code, workflow, credential or approval policy changed.
- **Verification:** P2 Python suite 17/17; git diff --check passed. Go/gofmt unavailable, so P3/P4 were not run locally. Exact-head hosted CI for 3ff is pending.
- **Blockers/limits:** 7f P2 clean-VM run completed successfully on both Debian and Ubuntu. No raw VM/serial logs read. P0-06 and all existing gates stay open.
- **Next:** finish/review handoff updates, reread PR/ref and tracker, push by normal fast-forward, then monitor exact-head CI and refresh GitHub snapshots without changing gates.

