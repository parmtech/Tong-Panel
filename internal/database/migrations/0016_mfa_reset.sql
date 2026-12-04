-- MFA reset after recovery (TP2 Decision 2, issue #1 comment 7402736526).
--
-- The reset grant is issued automatically on every successful recovery
-- and returned once over the same trusted channel. Only its SHA-256
-- hash is stored (256-bit entropy). One live grant per identity at most
-- (identity_id PK); a new recovery replaces any unspent grant. The
-- grant does not change the enrollment and issues no session.
CREATE TABLE mfa_reset_grants (
  identity_id TEXT PRIMARY KEY NOT NULL,
  tenant_id TEXT NOT NULL,
  grant_sha256 BLOB NOT NULL CHECK(length(grant_sha256)=32),
  expires_at TEXT NOT NULL,
  consumed_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  FOREIGN KEY (tenant_id, identity_id) REFERENCES memberships(tenant_id, identity_id) ON DELETE CASCADE
) STRICT;

-- The enrollment status gains 'revoked'. SQLite cannot alter a CHECK
-- constraint, so the table is rebuilt (create new, copy rows, drop old,
-- rename). No foreign key references mfa_totp_enrollments, so the rebuild
-- is safe with foreign_keys=ON. All existing rows are preserved verbatim
-- (revoked_at stays NULL for them); a revoked row keeps its old
-- activated_at (a revoked pending enrollment never activated, so its
-- activated_at stays NULL) and must carry revoked_at.
CREATE TABLE mfa_totp_enrollments_new (
  identity_id TEXT PRIMARY KEY NOT NULL REFERENCES identities(id) ON DELETE RESTRICT,
  secret_envelope TEXT NOT NULL CHECK(
    length(secret_envelope) BETWEEN 35 AND 256 AND
    secret_envelope LIKE 'v1:%'
  ),
  status TEXT NOT NULL CHECK(status IN ('pending','active','revoked')),
  pending_expires_at TEXT NOT NULL,
  activated_at TEXT,
  revoked_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK((status='pending' AND activated_at IS NULL AND revoked_at IS NULL)
     OR (status='active' AND activated_at IS NOT NULL AND revoked_at IS NULL)
     OR (status='revoked' AND revoked_at IS NOT NULL))
) STRICT;
INSERT INTO mfa_totp_enrollments_new(identity_id,secret_envelope,status,pending_expires_at,activated_at,created_at)
  SELECT identity_id,secret_envelope,status,pending_expires_at,activated_at,created_at FROM mfa_totp_enrollments;
DROP TABLE mfa_totp_enrollments;
ALTER TABLE mfa_totp_enrollments_new RENAME TO mfa_totp_enrollments;
