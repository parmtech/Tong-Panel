### Journal — 18 November 2026, 17:59:53 UTC — Home, Files and CLI commits

At 17:59:53 UTC on 18 November 2026, `codex/tong-panel-candidate-20261116` pointed to unpushed `efd0b7e8a7eba32ff7d64c6d01e00b2ac4546134`, tree `8e092d2ee3804945e872de2e72dd397a95f488d7`, parent `1c14eaea7d9b48e9b0219ab162a9f431e7105f03`, committed at 17:57:36 UTC. The branch was 91 commits ahead of the integration ref and zero behind. The working tree contained 13 modified tracked handoff documents and zero untracked files.

`a297108` added searchable read-only Home destinations. `1c14eae` validated Files rows and cursors against UTF-8 byte order, the requested prefix and the previous cursor. It also rejects malformed raw UTF-8 and updates the responsive browser fixture. `efd0b7e` validates CLI preflight arguments before reading host state.

At `efd0b7e`, the web Node suite passed 184/184 with zero skips and the focused Files suite passed 42/42. Go 1.27.4 passed `go test -count=1 ./cmd/tongctl ./internal/preflight`. TypeScript 5.9.3 reproduced the embedded `app.js` byte-for-byte with SHA-256 `4C0CEA2086AD2D80EF1193B029495942DBABBA19374DFC1337459601E169008C`. The focused Home browser test passed 1/1 and the responsive Files cases passed 3/3. The full local browser run was still in progress. Building the Windows race fixture required cgo and a C compiler, both unavailable in that environment.

Sol completed the read-only design review. QA is implementing a supplementary check for the unsigned package. Its scope is to compare the byte length and SHA-256 of each expected checkout asset with the response served by the extracted daemon. Requests to known URLs cannot establish whether the daemon embeds additional assets. Provenance, licence coverage, signing and release approval remain open.

