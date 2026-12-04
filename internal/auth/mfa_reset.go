package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// InternalRecoveryResult carries what a successful recovery returns to
// its trusted caller. The Grant is the MFA-reset grant (TP2 Decision 2):
// a 256-bit bearer returned exactly once, over the same trusted channel
// as the recovery itself. It is empty whenever recovery fails, and it
// must never be logged, stored in plaintext, or returned to any other
// caller. The grant is consumed by SetupService.PresentGrant (D-H
// shared setup-session implementation, TP2 round 13): it issues a
// setup-scoped session for the two reset acts, never an ordinary
// session. There is no direct reset method on this service.
type InternalRecoveryResult struct {
	Grant string
}

// newResetGrant generates one reset grant value (256 random bits,
// hex-encoded). Only its SHA-256 hash is ever stored.
func newResetGrant() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	defer clear(raw[:])
	return hex.EncodeToString(raw[:]), nil
}

// resetGrantHash decodes a presented grant to its SHA-256 hash. Only
// canonical lowercase hex of exactly 64 characters is accepted.
func resetGrantHash(grant string) ([]byte, bool) {
	if len(grant) != 64 {
		return nil, false
	}
	raw, err := hex.DecodeString(grant)
	if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != grant {
		return nil, false
	}
	hash := sha256.Sum256(raw)
	clear(raw)
	return hash[:], true
}

// issueResetGrantInTransaction stores a fresh reset grant for an
// identity in the caller's writer transaction, replacing any unspent
// grant (one live grant per identity at most — the PK enforces it).
// The caller must have already proven the recovery in the same
// transaction; a grant-issue failure therefore rolls the recovery back
// with it. The grant expires 15 minutes after issue (MFAResetGrantLifetime).
func (s *InternalRecoveryService) issueResetGrantInTransaction(ctx context.Context, conn *sql.Conn, tenant, identity, grant string, nowTime time.Time) error {
	hash, valid := resetGrantHash(grant)
	if !valid {
		return ErrRecoveryDenied
	}
	expires := nowTime.Add(MFAResetGrantLifetime)
	if _, err := conn.ExecContext(ctx, `INSERT INTO mfa_reset_grants(identity_id,tenant_id,grant_sha256,expires_at)
		VALUES(?,?,?,?)
		ON CONFLICT(identity_id) DO UPDATE SET
			tenant_id=excluded.tenant_id,
			grant_sha256=excluded.grant_sha256,
			expires_at=excluded.expires_at,
			consumed_at=NULL`,
		identity, tenant, hash, expires.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return recoveryAudit(ctx, conn, tenant, identity, "auth.mfa_reset_granted")
}

// verifyAndConsumeResetGrantInTransaction verifies a presented grant
// and marks it consumed, in the caller's writer transaction. The hash
// must match, the grant must be unconsumed and unexpired, and the
// tenant + identity must match the password-verified identity. Any
// mismatch is the same generic denial. The conditional consume makes
// concurrent resets have exactly one winner.
func (s *InternalRecoveryService) verifyAndConsumeResetGrantInTransaction(ctx context.Context, conn *sql.Conn, tenant, identity, grant string, nowTime time.Time) (bool, error) {
	hash, valid := resetGrantHash(grant)
	if !valid {
		return false, nil
	}
	var consumed sql.NullString
	var expires string
	err := conn.QueryRowContext(ctx,
		"SELECT consumed_at,expires_at FROM mfa_reset_grants WHERE identity_id=? AND tenant_id=? AND grant_sha256=?",
		identity, tenant, hash).Scan(&consumed, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if consumed.Valid {
		return false, nil
	}
	expiry, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || !nowTime.Before(expiry) {
		return false, nil
	}
	result, err := conn.ExecContext(ctx,
		"UPDATE mfa_reset_grants SET consumed_at=? WHERE identity_id=? AND tenant_id=? AND grant_sha256=? AND consumed_at IS NULL",
		nowTime.Format(time.RFC3339Nano), identity, tenant, hash)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
