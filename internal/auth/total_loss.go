package auth

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/parmtech/tong-panel/internal/database"
)

// ResetTotalLoss runs half A of the total-loss ceremony (TP2 Decision
// 2, option (b), as decided in round 22): the local-only
// host-operator act that revokes the owner's MFA enrollment and
// issues a fresh total-loss secret for half B. It is the CLI-facing
// ceremony; the operator runs it on the panel host, with the daemon
// stopped, after verifying total loss out of band. It does NOT set a
// password (the password act is re-proof in the half-B setup session,
// round 22 Comment A — the half-A draft's "password-setting belongs
// to half B" line is corrected there), it does NOT issue a session,
// and it does NOT bypass MFA — the owner still has to complete half
// B (re-prove the password + enroll fresh TOTP) before they can log
// in again.
//
// In one writer transaction (BEGIN IMMEDIATE), in order:
//  1. Resolve the identity by tenant name + username, requiring an
//     owner-role membership (exactly one — the names are ambiguous
//     otherwise, and the ceremony fails closed rather than guessing).
//  2. Re-check the was-activated gate for that identity (a password
//     verifier and a recovery set exist — the owner completed setup
//     once). A pending-only owner, or one with no recovery set, is
//     refused: use first login instead.
//  3. Revoke the enrollment: if it is 'active', revoke it conditional
//     on the exact envelope snapshot (a concurrent change aborts the
//     ceremony); if it is already 'revoked', the re-run succeeds
//     (idempotent — the owner abandoned a half-B session and the
//     operator runs the ceremony again). Any other status is refused.
//  4. Delete the TOTP replay state for the identity.
//  5. Re-revoke ALL sessions for the identity (a session issued
//     before the loss must not survive the reset).
//  6. Issue a fresh total-loss secret (IssueTotalLoss's primitive,
//     in the same transaction — revoke first, issue second, so a
//     losing concurrent run cannot invalidate the winner's secret)
//     and audit auth.total_loss_secret_issued.
//  7. Audit auth.total_loss_ceremony_completed (system actor,
//     actor_ref 'auth.mfa_reset', subject = the identity ID).
//
// The secret is returned once; the caller prints it once and never
// writes it to a log or a file. An audit-write failure rolls the
// whole ceremony back (no revoke, no secret, no session change).
// There is no automated daemon-running check here: no pid/lock
// mechanism exists for tongd in v1 (tongd writes no pid file and
// holds no lock file). TP2 round 30 DECIDED the warning + single
// writer transaction is the accepted shape for v1 and half-A draft
// §6 Q3 is ANSWERED (comment 7407498071, confirmed round 33,
// comment 7408720593) — the operator stops the daemon first, and the
// single writer transaction is the consistency guard (a running
// daemon's writes serialize against it, or fail with a busy error).
// A pid/lock mechanism for tongd is a future item, not a v1 blocker.
func (s *BootstrapSecretStore) ResetTotalLoss(ctx context.Context, tenantName, username string) (string, error) {
	if s == nil || s.db == nil {
		return "", ErrTotalLossNoActivatedOwner
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !bootstrapTenantName(tenantName) || !bootstrapUsername(username) {
		return "", ErrTotalLossNoActivatedOwner
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	restoreBusyTimeout, err := database.BeginImmediate(ctx, conn, 0)
	if err != nil {
		return "", err
	}
	defer restoreBusyTimeout()
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	now := s.now().UTC()
	var tenantID, identityID string
	rows, err := conn.QueryContext(ctx, `SELECT m.tenant_id,m.identity_id FROM memberships m
		JOIN tenants t ON t.id=m.tenant_id AND t.name=?
		JOIN identities i ON i.id=m.identity_id AND i.username=?
		WHERE m.role='owner'`, tenantName, username)
	if err != nil {
		return "", err
	}
	count := 0
	for rows.Next() {
		count++
		if err := rows.Scan(&tenantID, &identityID); err != nil {
			rows.Close()
			return "", err
		}
		if count > 1 {
			rows.Close()
			return "", errors.New("multiple owner memberships match the given tenant and username")
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count == 0 {
		return "", ErrTotalLossNoActivatedOwner
	}
	var hasPassword, hasRecovery int
	if err := conn.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM identities WHERE id=? AND password_phc IS NOT NULL),
		(SELECT COUNT(*) FROM mfa_recovery_sets WHERE tenant_id=? AND identity_id=?)`,
		identityID, tenantID, identityID).Scan(&hasPassword, &hasRecovery); err != nil {
		return "", err
	}
	if hasPassword == 0 || hasRecovery == 0 {
		return "", ErrTotalLossNoActivatedOwner
	}
	var status, envelope string
	if err := conn.QueryRowContext(ctx,
		"SELECT status,secret_envelope FROM mfa_totp_enrollments WHERE identity_id=?",
		identityID).Scan(&status, &envelope); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrTotalLossNoActivatedOwner
		}
		return "", err
	}
	switch status {
	case "active":
		result, err := conn.ExecContext(ctx,
			"UPDATE mfa_totp_enrollments SET status='revoked',revoked_at=? WHERE identity_id=? AND status='active' AND secret_envelope=?",
			now.Format(time.RFC3339Nano), identityID, envelope)
		if err != nil {
			return "", err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return "", err
		}
		if n != 1 {
			return "", errors.New("total-loss ceremony aborted: the MFA enrollment changed")
		}
	case "revoked":
		// Idempotent re-run: already revoked, proceed to a fresh secret.
	default:
		return "", ErrTotalLossNoActivatedOwner
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM totp_replay_state WHERE identity_id=?", identityID); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, "UPDATE sessions SET revoked_at=? WHERE identity_id=? AND revoked_at IS NULL", now.Format(time.RFC3339Nano), identityID); err != nil {
		return "", err
	}
	secret, err := s.issueInTransaction(ctx, conn, "total-loss", func(ctx context.Context, conn *sql.Conn) error {
		tenant, _, found, err := wasActivatedOwner(ctx, conn)
		if err != nil {
			return err
		}
		if !found || tenant != tenantID {
			return ErrTotalLossNoActivatedOwner
		}
		return nil
	}, func(ctx context.Context, conn *sql.Conn, secretHashHex string, now time.Time) error {
		return setupAudit(ctx, conn, tenantID, "", "auth.mfa_reset", "auth.total_loss_secret_issued", secretHashHex, now)
	})
	if err != nil {
		return "", err
	}
	if err := setupAudit(ctx, conn, tenantID, "", "auth.mfa_reset", "auth.total_loss_ceremony_completed", identityID, now); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return "", err
	}
	committed = true
	return secret, nil
}
