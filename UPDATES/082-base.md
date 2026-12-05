### Journal — 2026-12-02T03:51:58+11:00 — P5 capability literal and P6 SBOM duplicate-key regressions (`96c0e45`)

Local test-only commit `96c0e4586f685493089499d9dfbf1b4130c772b1` (tree `6d7b7274d87ab753ae270813bf4cf1bef6c5f3a2`, parent `669cecc43a0e9ec8569a9d36aaba6363889384dc`) is unpushed and 136 ahead/0 behind the published integration ref. It adds two regression cases without changing production behavior or approval gates.

- **P5 capability model:** the test verifies pattern-like `site.*` does not grant `site.read`, while an exact `site.*` request remains a positive control. The standalone Go test could not run because Go was unavailable on PATH; no model implementation changed.
- **P6 SBOM verifier:** mocked duplicate `Path` members in `go version -m -json` metadata must make the CLI report the duplicate and fail without printing success. The coordinator reran `python -m unittest discover -s scripts -p 'test_verify_binary_sbom.py'` (22/22 passed).

`git diff --check` passed. No hosted exact-head CI covers `96c0e45`; the prior `669cecc` P0/P1/P2 test evidence remains separately scoped in the previous entry. P0/P1/P2 acceptance, P5/P6 approval, security, publication, production, and release gates remain unchanged; no GitHub write or push occurred.

