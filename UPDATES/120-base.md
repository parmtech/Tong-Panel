### Journal — 18 November 2026, 09:10:46 UTC — Files DELETE design review

**Open Files DELETE security finding.** A cookie session can be revoked after middleware authorization and before the quarantine rename hides the path. Removal does not revalidate the proof. A second check by itself leaves a race. Holding `BEGIN IMMEDIATE` through traversal, unlink and `fsync` would serialize revocation while occupying the single SQLite writer and cannot roll filesystem effects back. The architecture decision is open. One proposal uses a durable delete intent, a journal and dedicated retained staging. It requires choosing whether authorization is accepted at intent commit or shares a cross-process operation fence with every revoker. Existing `.tong-stage-*` paths are excluded from usage accounting and stale cleanup can delete them. Deterministic revocation-race and crash-recovery tests are planned. The review added no implementation or tests.

The delegation platform offered GPT-6.2 Astra Max for routine workers and GPT-6.1 Medium for Sol’s focused tasks. GPT-6 Luna Max was unavailable for delegation. These are configured model choices. Serving identities cannot be independently inspected.

