### Journal — 2026-12-02T11:25:06+11:00 — active pointer repair and Markdown refresh (45a8152)

A strict read-only audit found active aliases still pointing to the 10:53 local snapshot and 23:44 GitHub read, plus a missing top-level record for the 00:08:38Z–00:08:41Z PR/ref/check/issue/comment read. I corrected the current local-source and documentation pointers, GitHub readback aliases and observation windows, issue-comment readback fields, and current-candidate CI pointer; the GitHub readback now has its own top-level record. Earlier timestamped snapshots remain preserved. A strict alias/history re-audit is running.

The independent top-level Markdown review found no discrepancy. A broader audit found that 15 other active Markdown files still led with the prior tracker read. I refreshed those paragraphs to point to the 00:08:38Z–00:08:41Z targeted read and retained 23:50:46Z–23:50:48Z as the last ProjectV2 membership observation. The earlier full observations remain in timestamped machine-state history. Blueprint review found no safely authorized product-source slice: P0-06 remains unchecked, P2 row 9 UNMET, P3 NOT PROVEN, human accessibility acceptance open, and session/Files security decisions pending. A full 17-file consistency pass and source/blueprint crosswalk are running.

The unpushed local candidate remains at 45a, 20 modified paths with two test-only files; Node ACME passed 11/11 and the Playwright setup failed before assertions. No external write or gate change occurred.

