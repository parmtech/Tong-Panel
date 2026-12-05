### Journal -- 2026-12-01T12:45:00Z -- focus-scoped Escape for Files text preview (`c7797c7`)

Local source commit `c7797c732405558a2eba3125d6c35bd527ee8e75` adds an Escape handler that only closes an open Files preview when focus is on its opener or within the preview. Closing clears the preview content and returns focus. Escape while the preview is hidden or focus is outside remains unconsumed. The focused synthetic Playwright case passed 1/1, including `defaultPrevented` assertions. TypeScript compilation and byte-for-byte embedded `app.js` parity passed at 54,072 bytes (SHA-256 `87e6c740d2199873a7f5ffc12442c7e0d7d332001bddc5a49a233730204876e9`); scoped diff-check passed.

The bundle generation also replaced one stale Files status string with its existing TypeScript wording. This keeps the embedded copy in sync. The test uses intercepted synthetic responses: no authenticated real-handler, full browser, hosted CI, or human accessibility review was run. Issue #155 remains open and P2 acceptance is not established.

The candidate is unpushed, 116 commits ahead; PR #171 stays at published head `6c9e20e`. Progress-only tracker comment [#7311602833](https://github.com/parmtech/Tong-Panel/issues/172#issuecomment-7311602833) was posted at 12:45:30Z and confirmed latest in the 12:45:40Z-12:45:46Z readback (53 comments). Check #134417046900 remains nonterminal. No approval or release gate changed.

