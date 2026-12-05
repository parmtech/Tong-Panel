### Journal — 2026-12-02T09:05:01+11:00 — P2 restore-generation prior-outcome identity assertion (`838cbbc`)

Unpushed local commit `838cbbc9eb19cd89f56f875462cc154dc4c1ca61` (tree `363accdb9048042933675f68de7990f193553256`, parent `93fc19c2a3eb2c82706284e95c4674fc8b1f2630`) was 168 ahead/0 behind published PR #171 head `6c9e20e2d68267e2fc634ac296e273af51cbcf89`.

- **Change:** test-only follow-up asserts that denying a string activation failpoint preserves the exact prior `last_outcome` object as well as its values. No production runtime or policy changed.
- **Exact-head result (`838cbbc`):** P2 restore-generation module passed 22/22 locally. The workflow path is selected for PR/main-push and the dedicated job discovers `test_model.py`; no hosted exact-head run was reported.
- **Prior-head result:** the first typed-failpoint rejection and unchanged active-bundle/prior-outcome assertions passed 22/22 at `93fc19c`.
- **Tracker:** comment [#7327265454](https://github.com/parmtech/Tong-Panel/issues/172#issuecomment-7327265454) described `838cbbc` and was read back at its checkpoint; it is superseded by #7327828434.

