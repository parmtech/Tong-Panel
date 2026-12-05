### Journal — 18 November 2026, 18:25:11 UTC — package, child environment and schedule-model verification

At 18:25:11 UTC on 18 November 2026, `codex/tong-panel-candidate-20261116` remained at unpushed `bc89653b92defa400e07f84286113f934e45a565`, tree `8dd6b285776bb243accd44048d8e1ccdbf85503b`, parent `efd0b7e8a7eba32ff7d64c6d01e00b2ac4546134`, committed at 18:03:28 UTC. The branch was 92 commits ahead of the integration ref and zero behind. The worktree had 22 modified tracked files and five untracked files. Thirteen were handoff files. The other 14 paths belonged to the uncommitted package, smoke-environment and P2 model work.

The unsigned-package check matched 11 expected UI assets (138,498 bytes) on Windows/amd64. With Go 1.27.4 on PATH, the coordinator reran the Python suites in normal and optimized modes. Each mode passed 5/5 smoke-environment, 15/15 UI-inventory, and 19/19 binary-SBOM tests. Noop-worker tests recorded two passes and one Linux-only skip per mode. The two in-memory schedule suites each passed 16/16 per mode. Linux runtime and hosted verification for the changes remain pending.

The shared helper launches the disposable smoke children with explicit fixture values. On Windows it also carries forward `SystemRoot` for the loader. The package verifier uses that helper through `smoke_development_bind.environment`. Local results cover the exercised child launches. Production isolation and approval remain open. Sol reported that the Windows/amd64 extracted daemon matched all 11 expected assets. Local Windows limits remain for development-bind and worker shutdown, P1 SQLite cleanup, and the doctor check for `/etc/os-release`. No Linux runtime result was available.

The P2 schedule-to-run model now serializes registration and schedule snapshots with the same in-memory lock used for delivery. The coordinator ran the schedule-to-run suite and its scheduled-backup handoff consumer in normal and optimized Python. Each suite passed 16/16 in each mode. The author reported 400/400 repeated concurrency cases. These results cover one process. Durable scheduling, cross-process operation and integrated restore remain pending.

**Package and workflow.** `.github/workflows/p1-preview-package.yml`, `docs/P1_DEVELOPER_SBOM.md`, `scripts/test_ui_asset_inventory.py`, `scripts/ui_asset_inventory.py`, `scripts/verify_served_ui_assets.py`.

**Shared smoke environment.** `scripts/smoke_bootstrap_owner.py`, `scripts/smoke_development_bind.py`, `scripts/smoke_noop_worker.py`, `scripts/smoke_p1.py`, `scripts/smoke_support_bundle.py`, `scripts/smoke_environment.py`, `scripts/test_smoke_environment.py`. The package workflow also uses the environment helper.

**P2 model.** `prototypes/p2-backup-schedule-run-model/model.py`, `prototypes/p2-backup-schedule-run-model/test_model.py`.

The published observation remains 18:10:59–18:14:49 UTC. Check #134417046900 is nonterminal. P2 row 9 remains **UNMET**, issue #172 records 0/12 with all approvals false, and issues #152 and #155 remain open.

