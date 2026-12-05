### Journal — 2026-12-02T04:16:27+11:00 — strict SBOM JSON and P0 scanner constraints (`6e05376`)

Local commit `6e053769cf9b863608c8ffdddffa9eac9b679228` (tree `049b491e98c914b937a920deeaaffd9d9b10b890`, parent `e5c8dc0831e437a8a40c09401bcc4083f2f1d775`) is unpushed and 138 ahead/0 behind the published integration ref.

- **SBOM verifier (`e5c8dc0`):** unique_pairs duplicate-member rejection already existed in both parse paths at 96c0e45, which added build-metadata duplicate-key CLI coverage. e5c8dc0 adds strict parse_constant rejection for NaN, Infinity, and -Infinity in both paths and SBOM-input duplicate-member CLI coverage. The exact-head focused suite passed 25/25.
- **P0 crosswalk scanner (`6e05376`):** bare `test(...)` calls are recognized only at line start with single/double-quoted static titles. The focused suite passed 14/14; the structural scan found 15 threat rows, 66 local references, and 55 named symbols. It does not parse code, execute referenced tests, or assess mitigations. Twenty-two template-literal titles in browser `.spec.mjs` tests remain excluded as before.
- The standalone P5 Go test remains unrun because Go is unavailable on PATH. No hosted exact-head CI, Linux runtime, or race result exists for `6e05376`. These verifier/auditor changes do not alter Tong Panel runtime behavior or acceptance gates.

