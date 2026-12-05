### Journal — 2026-12-02T07:16:20+11:00 — reject invalid UTF-8 P4 matrices (`3d1bf8c`)

Local test-only commit `3d1bf8c48de87c69454e23c82f3facb6ade9ac64` (tree `d1eaad518d94a59fd2d0f7dbc57d6c477248a0c4`, parent `07862dc44ffeb16a1ad68fdbfb4d6b80214fd722`) was unpushed and 147 ahead/0 behind the published PR #171 head `6c9e20e2d68267e2fc634ac296e273af51cbcf89`.

- **P4 matrix auditor:** added a regression rejecting invalid UTF-8 matrix input. The exact-head matrix-auditor suite passed 34/34; this was the only suite rerun at `3d1bf8c`.
- **Prior-head evidence (`07862dc`):** P3 deploy-recovery Go package passed with verified temporary Go 1.27.4; P4 matrix-auditor suite 33/33; workflow path-filter suite 9/9; P2 package-lifecycle suite 33/33. The restore CLI test passed `py_compile` only; Linux runtime was not run on the Windows host. These results remain scoped to `07862dc`.
- **Limits/status:** no hosted exact-head CI, Linux restore runtime, race, or guest result exists for `3d1bf8c`. The commit adds no product runtime behavior or acceptance evidence. All P0/P1/P2, owner/security, production, accessibility, merge, deployment and release gates remain open. Do not push, merge, deploy or release.

