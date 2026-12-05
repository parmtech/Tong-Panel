### Journal — 2026-12-02T08:49:26+11:00 — P3 deploy-recovery transition guards (`c922a8d`)

Unpushed local commit `c922a8d81b979e16bc8d7d6dc65d7d9ece60b1ea` (tree `58464f33a96c725da2b27ca35b52ccd3d6bb7be8`, parent `52e6c9f3200c075d2b542b3f7ba825f9553e947e`) is 164 ahead/0 behind published PR #171 head `6c9e20e2d68267e2fc634ac296e273af51cbcf89`.

- **Change:** test-only `StartCandidate` coverage verifies the transition fails before artifact recording and preserves ready state, flags, and prior route. No production code changed.
- **Exact-head result (`c922a8d`):** P3 deploy-recovery Go package passed with Go 1.27.4 (0.242s).
- **Prior-head result:** `52e6c9f` added empty returned job-ID assertions for both payload-conflict responses; its exact P3 package result was 0.233s.
- **Limits/status:** no hosted exact-head CI, Linux quota runtime, race, or guest result exists for `c922a8d`. All approval, acceptance, production, and release gates remain open; do not push, merge, deploy, or release.
- **Tracker:** comment [#7326879537](https://github.com/parmtech/Tong-Panel/issues/172#issuecomment-7326879537) was read back at its checkpoint and described the then-current source; later comment #7327021758 supersedes it.

