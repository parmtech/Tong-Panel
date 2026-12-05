### Journal — 18 November 2026, 03:19:37 UTC — SBOM version and Nginx preview response

- The SBOM verifier in `scripts/verify_binary_sbom.py` now accepts only the JSON integer `1` for the CycloneDX document version. `scripts/test_verify_binary_sbom.py` rejects boolean, decimal, exponent, string, and other integer versions. The focused suite passed 13/13.
- The site-preview client accepts HTTP 200 with the exact `text/plain` media type. Media type case and parameters are supported. Tests cover 204, 206, and a look-alike media type and confirm these responses leave preview text unread. The focused suite passed 9/9.
- The changes are local to `codex/tong-panel-candidate-20261116` at `7be5822`. The 03:15:37 UTC GitHub read still showed the published check #134417046900 as nonterminal. The preceding read at 02:58:32–02:58:40 UTC also showed 30/31 completed-success checks and 16/16 successful Actions runs. [PR #171](https://github.com/parmtech/Tong-Panel/pull/171) · [Resume guide](docs/AI_AGENT_START_HERE.md)

