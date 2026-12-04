-- First-login bootstrap secret (Option A, TP2 Decision 1, issue #1
-- comment 7402735757) + setup sessions (D1).
--
-- The secret value is NEVER stored: only its SHA-256 hash (256-bit
-- entropy justifies the fast hash). The installer generates the secret
-- at Stage 6, shows it once, and calls IssueBootstrapSecret; the
-- first-login flow verifies and consumes it, then the setup session
-- carries the operator through password + TOTP enrollment. The owner
-- identity is created at completion, not before: an abandoned setup
-- must leave no owner behind, so a fresh secret can be issued.
--
-- No audit_events row can be written before the tenant exists (the
-- table's tenant FK requires a tenants row), so pre-completion setup
-- audit is carried on the setup_sessions row (presented_at and the
-- step timestamps) and materialised into audit_events at completion.
-- The secret-creation audit lives in the installer's journal.
CREATE TABLE bootstrap_secrets (
  id TEXT PRIMARY KEY NOT NULL CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  secret_sha256 BLOB NOT NULL UNIQUE CHECK(length(secret_sha256)=32),
  expires_at TEXT NOT NULL,
  consumed_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK(consumed_at IS NULL OR consumed_at >= created_at)
) STRICT;

-- One row per in-flight first-login setup. Bound to the bootstrap
-- secret it consumed and to the pending identity ID minted at
-- presentation (the identities row is created at completion with that
-- ID, so the TOTP envelope sealed under it stays valid). The row is
-- the setup state machine: password, pending TOTP envelope and
-- accepted step, step timestamps. It holds credential material
-- (password hash, encrypted TOTP envelope) and is deleted at
-- completion; an expired row is inert and deleted lazily on the next
-- setup attempt.
CREATE TABLE setup_sessions (
  id TEXT PRIMARY KEY NOT NULL CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  secret_sha256 BLOB NOT NULL CHECK(length(secret_sha256)=32),
  pending_identity_id TEXT NOT NULL CHECK(length(pending_identity_id)=32 AND pending_identity_id NOT GLOB '*[^0-9a-f]*'),
  token_sha256 BLOB NOT NULL UNIQUE CHECK(length(token_sha256)=32),
  csrf_sha256 BLOB NOT NULL CHECK(length(csrf_sha256)=32),
  expires_at TEXT NOT NULL,
  presented_at TEXT NOT NULL,
  revoked_at TEXT,
  owner_username TEXT CHECK(owner_username IS NULL OR length(owner_username) BETWEEN 3 AND 120),
  tenant_name TEXT CHECK(tenant_name IS NULL OR length(tenant_name) BETWEEN 1 AND 160),
  password_phc TEXT CHECK(password_phc IS NULL OR password_phc LIKE '$argon2id$%'),
  password_set_at TEXT,
  totp_envelope TEXT CHECK(totp_envelope IS NULL OR (length(totp_envelope) BETWEEN 35 AND 256 AND totp_envelope LIKE 'v1:%')),
  totp_pending_expires_at TEXT,
  totp_last_accepted_step INTEGER CHECK(totp_last_accepted_step IS NULL OR totp_last_accepted_step >= 0),
  totp_activated INTEGER NOT NULL DEFAULT 0 CHECK(totp_activated IN (0,1)),
  totp_confirmed_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK((totp_envelope IS NULL AND totp_pending_expires_at IS NULL) OR (totp_envelope IS NOT NULL AND totp_pending_expires_at IS NOT NULL)),
  CHECK(totp_activated=0 OR totp_envelope IS NOT NULL)
) STRICT;
CREATE INDEX setup_sessions_expiry ON setup_sessions(expires_at) WHERE revoked_at IS NULL;
