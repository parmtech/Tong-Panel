-- Total-loss setup (TP2 round 22, issue #1 comments 7405640392 /
-- 7405641340 / 7405642081): the total-loss ceremony (Decision 2,
-- option (b)) — half A (the local-only host-operator CLI act) issues
-- a purpose-scoped secret, half B (a third setup-session mode)
-- consumes it.
--
-- bootstrap_secrets gains a purpose column: 'first-login' (the
-- installer / F3 re-issue secret) or 'total-loss' (the half-A
-- ceremony secret). Existing rows are 'first-login' by default — no
-- backfill, no behaviour change for the first-login flow. The purpose
-- is set at issue time and checked at presentation time (in the same
-- transaction as the hash verification, so a purpose mismatch is
-- indistinguishable from a wrong secret); it is never mutable.
ALTER TABLE bootstrap_secrets ADD COLUMN purpose TEXT NOT NULL DEFAULT 'first-login' CHECK(purpose IN ('first-login','total-loss'));

-- The setup_sessions mode CHECK is extended to the third mode,
-- 'total-loss'. SQLite cannot alter a CHECK, so the table is rebuilt
-- (create-new/copy/drop/rename), as migration 0016 did for the
-- enrollment table. Every other column, CHECK and the index are
-- carried over unchanged from 0015 + 0017 + 0018. Rows preserved; no
-- foreign key references setup_sessions, so the rebuild is safe with
-- foreign_keys=ON.
CREATE TABLE setup_sessions_new (
  id TEXT PRIMARY KEY NOT NULL CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  secret_sha256 BLOB NOT NULL CHECK(length(secret_sha256)=32),
  pending_identity_id TEXT NOT NULL CHECK(length(pending_identity_id)>0),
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
  mode TEXT NOT NULL DEFAULT 'bootstrap' CHECK(mode IN ('bootstrap','reset','total-loss')),
  tenant_id TEXT,
  identity_id TEXT,
  password_reproved_at TEXT,
  CHECK((totp_envelope IS NULL AND totp_pending_expires_at IS NULL) OR (totp_envelope IS NOT NULL AND totp_pending_expires_at IS NOT NULL)),
  CHECK(totp_activated=0 OR totp_envelope IS NOT NULL)
) STRICT;
INSERT INTO setup_sessions_new(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,revoked_at,owner_username,tenant_name,password_phc,password_set_at,totp_envelope,totp_pending_expires_at,totp_last_accepted_step,totp_activated,totp_confirmed_at,created_at,mode,tenant_id,identity_id,password_reproved_at)
  SELECT id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,revoked_at,owner_username,tenant_name,password_phc,password_set_at,totp_envelope,totp_pending_expires_at,totp_last_accepted_step,totp_activated,totp_confirmed_at,created_at,mode,tenant_id,identity_id,password_reproved_at
  FROM setup_sessions;
DROP TABLE setup_sessions;
ALTER TABLE setup_sessions_new RENAME TO setup_sessions;
CREATE INDEX setup_sessions_expiry ON setup_sessions(expires_at) WHERE revoked_at IS NULL;
