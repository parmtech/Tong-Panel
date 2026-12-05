### Journal — 2026-12-02T08:52:25+11:00 — P5 unhealthy duplicate-ID fail-closed regression (`3b48edb`)

Unpushed local commit `3b48edbb637691ccfcfa2fca9878560f91b7bf20` (tree `4e094594c3e8efc593957e95020984d82d889e65`, parent `c922a8d81b979e16bc8d7d6dc65d7d9ece60b1ea`) is 165 ahead/0 behind published PR #171 head `6c9e20e2d68267e2fc634ac296e273af51cbcf89`.

- **Change:** test-only P5 placement coverage verifies duplicate node IDs fail closed when one duplicate is unhealthy, before eligibility filtering. No product runtime or placement policy changed.
- **Exact-head result (`3b48edb`):** P5 placement module suite passed on Windows with Go 1.27.4 (0.195s). Independent workflow review confirms PR and main-push filter selection and `go test -race` module-matrix execution; this is eligibility, not a hosted result.
- **Prior-head result:** P3 deploy-recovery package passed at `c922a8d` (0.242s), including test-only payload-conflict empty-ID and pre-artifact StartCandidate assertions. The `52e6c9f` P3 package result (0.233s) remains scoped to that commit.
- **Limits/status:** no hosted exact-head CI, Linux quota runtime, race, or guest result exists for `3b48edb`. The P2 published tuple split, stable-parent assumption, and all gates remain open. Do not push, merge, deploy, or release.
- **Tracker:** comment [#7326879537](https://github.com/parmtech/Tong-Panel/issues/172#issuecomment-7326879537) was the latest targeted readback at that checkpoint; it is superseded by #7327021758.

