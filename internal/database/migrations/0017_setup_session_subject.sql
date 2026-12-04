-- Setup-session issuance source + subject binding (TP2 rounds 12/13/16:
-- D-H shared implementation, F3 secret re-issue, T6 gate).
--
-- mode: 'bootstrap' (secret-issued first login) or 'reset'
-- (grant-issued MFA reset). The secret_sha256 column holds the
-- entry-proof hash in both modes (bootstrap-secret hash, or
-- reset-grant hash) — it is the proof that issued the session, not
-- necessarily a bootstrap secret.
--
-- tenant_id / identity_id: the EXISTING subject the session is bound
-- to. NULL for a bootstrap session with no owner yet (the owner is
-- created at completion with the minted pending_identity_id); set for
-- a bootstrap session bound to an unactivated owner (TP4 Stage 6
-- creates the password-only owner before the secret is issued) and
-- for every reset session (the activated owner re-enrolling after
-- recovery). The mode/subject consistency is enforced by the setup
-- service, not by a schema CHECK: a table-level CHECK cannot be
-- added by ALTER TABLE, and the service sets the three columns
-- together in the issuing transaction.
--
-- password_reproved_at: reset mode only — the time the password act
-- re-proved the existing password (D-H: the password act is 'set'
-- in first login and 're-prove' in reset). NULL in bootstrap mode,
-- where the password act stores a new verifier instead.
ALTER TABLE setup_sessions ADD COLUMN mode TEXT NOT NULL DEFAULT 'bootstrap' CHECK(mode IN ('bootstrap','reset'));
ALTER TABLE setup_sessions ADD COLUMN tenant_id TEXT;
ALTER TABLE setup_sessions ADD COLUMN identity_id TEXT;
ALTER TABLE setup_sessions ADD COLUMN password_reproved_at TEXT;
