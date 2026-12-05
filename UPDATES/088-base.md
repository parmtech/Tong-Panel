### Journal -- 2026-12-01T12:26:54Z -- concurrent password reset during login auto-rehash (`76562b8`)

Test-only commit `76562b8823712ec46d49faae6bd7ff36e0b1c1ac` adds `TestInternalLoginDoesNotOverwriteConcurrentPasswordChangeDuringRehash`. It starts with an outdated PHC and valid password/MFA, pauses the injected rehash callback, replaces the stored PHC with a valid simulated password-reset PHC, then resumes login. The stale login is denied; the reset PHC remains intact; no session, `auth.login` audit, or TOTP replay update is written. This simulates the persisted-state interleaving directly; it does not exercise a user-facing reset route.

The focused regression passed five repetitions. `go test -count=1 ./internal/auth`, `go vet ./internal/auth`, `gofmt`, and `git diff --check` passed on Go 1.27.4 Windows/amd64. Parent test-only commit `6ff1ab3` covers disabling an identity while password verification is paused; its focused test passed 25 repetitions with the auth package, vet, format, and diff checks passing. Both changes are unpushed and have no exact-head hosted CI, Linux race, guest, or browser result.

Progress-only tracker comment [#7311156077](https://github.com/parmtech/Tong-Panel/issues/172#issuecomment-7311156077) was posted at 12:27:21Z and confirmed latest in the 12:27:32Z-12:27:37Z readback (52 comments). PR #171 remains at published head `6c9e20e`; check #134417046900 remains nonterminal. No approval, acceptance, security, publication, or production gate changed.

