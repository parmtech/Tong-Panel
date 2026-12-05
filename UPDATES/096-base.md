### Journal — 18 November 2026, 18:38:38–18:38:39 UTC — smoke workflows and model evidence

Between 18:38:38 and 18:38:39 UTC on 18 November 2026, `codex/tong-panel-candidate-20261116` remained at unpushed `bc89653b92defa400e07f84286113f934e45a565`, tree `8dd6b285776bb243accd44048d8e1ccdbf85503b`, parent `efd0b7e8a7eba32ff7d64c6d01e00b2ac4546134`, committed at 18:03:28 UTC. The branch was 92 commits ahead of the integration ref and zero behind. The 27 modified tracked files and five untracked files comprised 13 handoff files and 19 uncommitted implementation, test, workflow and package-documentation paths.

On the post-QA worktree, the coordinator ran five Python suites in normal and optimized modes. Each mode passed 7/7 smoke-environment tests, 15/15 UI-inventory tests with Go 1.27.4 on PATH, 31/31 P4 compatibility-matrix tests, 17/17 P2 schedule-to-run tests and 16/16 scheduled-backup handoff tests. The new work has no hosted CI or Linux guest execution.

**P1/P2 workflow integration.** Both P1 smoke workflows run the doctor binary built for that job through `scripts/smoke_environment.py`. The standalone workflow invokes `"$RUNNER_TEMP/tongctl" doctor`. The package workflow uses the extracted binary. The P2 guest runner stages `smoke_environment.py` alongside `smoke_p1.py` and invokes the extracted `tongctl` through that helper. All three doctor-report validators use explicit checks that run under optimized Python. The six smoke entry points support Python’s `-I` and `-P` modes, and the P1 loopback request ignores ambient HTTP proxy settings. Before the final standalone doctor command changed, Files QA reported 18 positive and negative validator cases across three doctor validators, three parsed workflow YAMLs, 42 Bash syntax checks including the guest script, eight Python syntax checks, direct loopback HTTP, and successful two-file staging imports in both Python modes. After the command change, the documentation reviewer parsed the standalone doctor shell block and `scripts/clean_vm_smoke.sh` with `bash -n`, verified that the preceding build produces the invoked binary, and passed the guest-stage regression in both Python modes. Linux doctor execution, a fresh guest and hosted workflow execution remain pending.

**P2 model.** The P2 schedule-to-run model serializes registration, delivery and snapshots in one process. The strengthened test gives each constructed lock a fresh native lock and overlaps a delivery and snapshot read with another tenant’s registration. The coordinator reran the schedule suite (17/17) and its handoff consumer (16/16) in both Python modes. In one independent normal-Python mutation run, replacing the registration lock with a fresh lock made both intended assertions fail. The duplicate was admitted and distinct registrations received the same reference. The 400/400 concurrency repetitions belong to the earlier 16-test schedule suite. Durable scheduling, cross-process operation and integrated restore remain open.

**P4 matrix.** The P4 compatibility-matrix regression keeps valid evidence for cases 1 and 10, adds a second passing case-1 record with a distinct nonempty artifact and checks that the sole error identifies that duplicate. Removing it restores a clean synthetic audit. The coordinator and independent reviewers passed the full 31-test suite in both Python modes. This test supplies no product-support approval.

**Unsigned package and inventory.** `.github/workflows/p1-preview-package.yml`, `docs/P1_DEVELOPER_SBOM.md`, `scripts/test_ui_asset_inventory.py`, `scripts/ui_asset_inventory.py`, `scripts/verify_served_ui_assets.py`.

**Shared smoke environment.** `scripts/smoke_bootstrap_owner.py`, `scripts/smoke_development_bind.py`, `scripts/smoke_noop_worker.py`, `scripts/smoke_p1.py`, `scripts/smoke_support_bundle.py`, `scripts/smoke_environment.py`, `scripts/test_smoke_environment.py`.

**Additional P1/P2 integration paths.** `.github/workflows/p1-smoke.yml`, `.github/workflows/p2-clean-vm-smoke.yml`, `scripts/clean_vm_smoke.sh`, `scripts/test_probe_https_isolation.py`.

**P2 schedule model.** `prototypes/p2-backup-schedule-run-model/model.py`, `prototypes/p2-backup-schedule-run-model/test_model.py`.

**P4 regression.** `scripts/test_p4_compatibility_matrix_audit.py`.

The 18:10:59–18:14:49 UTC GitHub read remains the external checkpoint. The check and individual job #134417046900 still report in progress. P2 row 9 is **UNMET**, #172 records 0/12 and false approval flags, and #152 and #155 remain open. The local working-tree results supply no deployment, signing, accessibility or release approval.

