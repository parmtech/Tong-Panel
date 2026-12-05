### Journal — 2026-12-02T11:55:30+11:00 — ACME pagehide assertions and GitHub refresh

- Local candidate: HEAD 45a815242d07790e628170356f3d4d3c2710775e remained unpushed with 20 modified paths: 17 Markdown files, machine-state JSON, and the two ACME test files. Runtime source and workflow paths were unchanged.
- The ACME component test now dispatches pagehide through the registered EventTarget listener and checks abort plus late-result suppression. The browser matrix includes loaded and pending pagehide cases. The unit test passed 11/11; Playwright setup still failed before assertions because TONG_UI_FIXTURE_BINARY was unset.
- Targeted GitHub read at 00:49:49Z–00:50:00Z confirmed PR/integration head 6c9e20e, 16/16 Actions success, 30/31 checks completed-success with one stale in_progress/success result, and issue #172's stale c1/0-of-12 body. REST fields were empty and ProjectV2 had no linked issue item, so approval values remained unknown.
- No external write or gate change occurred. The follow-on machine-state alias refresh and test reviews were still pending.

