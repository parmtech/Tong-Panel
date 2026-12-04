-- Relax the setup_sessions pending_identity_id CHECK (TP2 rounds
-- 12/13: D-H shared implementation, T6 gate).
--
-- Migration 0015 constrained pending_identity_id to 32 lowercase hex
-- characters — correct for the minted ID (the no-owner bootstrap
-- case), but wrong for a bound subject: the pending ID is the identity
-- the TOTP envelope is sealed under, and for a bound session that is
-- the EXISTING identity ID (an unactivated owner, or the activated
-- owner re-enrolling after recovery). Identity IDs are not
-- schema-constrained to 32 hex (identities.id has no such CHECK), so
-- a bound session for a non-32-hex identity could never be inserted
-- — the grant presentation (and the bound-bootstrap presentation)
-- failed with a CHECK violation. SQLite cannot alter a CHECK, so the
-- table is rebuilt with the relaxed constraint (non-empty only); the
-- minted IDs are still 32 hex by construction. Every other column,
-- CHECK and the index are carried over unchanged from 0015 + 0017.
-- No foreign key references setup_sessions, so the rebuild is safe
-- with foreign_keys=ON. All rows are preserved.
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
  mode TEXT NOT NULL DEFAULT 'bootstrap' CHECK(mode IN ('bootstrap','reset')),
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
