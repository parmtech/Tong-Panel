package auth

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// resetFixture builds on the recovery fixture: an enrolled owner with
// a fresh recovery-code set, ready for a reset. The reset itself now
// runs through the shared setup session (D-H, TP2 round 13) — see
// setup_reset_test.go. This file keeps the grant-issue tests (the
// recovery side) and the enrollment-store tests (the revoked-row
// replacement the reset depends on).
type resetFixture struct {
	service    *InternalRecoveryService
	enrollment *MFAEnrollmentStore
	recovery   *SQLiteRecoveryStore
	db         *sql.DB
	codes      []string
	password   []byte
	now        time.Time
	peerIP     string
}

func newResetFixture(t *testing.T) *resetFixture {
	t.Helper()
	service, store, db, _, codes, password, now := setupInternalRecovery(t)
	// The fixture's stored PHC is a fixed test constant, not the Argon2
	// of the password: verify by comparison, exactly as the recovery
	// tests do, so the flow exercises the service logic rather than
	// the KDF (which the password tests cover separately).
	service.budget.verify = func(got []byte, phc string) bool {
		return bytes.Equal(got, password) && phc == admissionTestPHC
	}
	// setupInternalRecovery does not expose the enrollment store; build
	// one from the same handle for the fresh-enrollment steps.
	box := newTestMFABox(t)
	enrollment, err := NewMFAEnrollmentStore(db, box)
	if err != nil {
		t.Fatal(err)
	}
	enrollment.now = func() time.Time { return now }
	return &resetFixture{
		service: service, enrollment: enrollment, recovery: store,
		db: db, codes: codes, password: password, now: now,
		peerIP: "192.0.2.21",
	}
}

func (f *resetFixture) recover(t *testing.T) string {
	t.Helper()
	res, err := f.service.RecoverTrusted(context.Background(), "tenant-a", "alice", f.peerIP, f.password, f.codes[0])
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if res.Grant == "" || len(res.Grant) != 64 {
		t.Fatalf("recovery grant=%q, want 64 hex chars", res.Grant)
	}
	return res.Grant
}

func (f *resetFixture) enrollmentStatus(t *testing.T) (string, bool) {
	t.Helper()
	var status string
	var revokedAt *string
	err := f.db.QueryRow("SELECT status,revoked_at FROM mfa_totp_enrollments WHERE identity_id='user-a'").Scan(&status, &revokedAt)
	if err != nil {
		t.Fatal(err)
	}
	return status, revokedAt != nil
}

func TestMFAResetGrantIssueFailureRollsRecoveryBack(t *testing.T) {
	f := newResetFixture(t)
	ctx := context.Background()
	// Break the grants table so the grant issue fails: the recovery
	// transaction must roll back and the code must stay usable.
	if _, err := f.db.Exec("DROP TABLE mfa_reset_grants"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.RecoverTrusted(ctx, "tenant-a", "alice", f.peerIP, f.password, f.codes[0]); err == nil {
		t.Fatal("recovery succeeded with the grants table dropped")
	}
	var remaining int
	if err := f.db.QueryRow("SELECT count(*) FROM mfa_recovery_codes WHERE tenant_id='tenant-a' AND identity_id='user-a'").Scan(&remaining); err != nil || remaining != 8 {
		t.Fatalf("recovery codes remaining=%d err=%v, want 8 (code not consumed)", remaining, err)
	}
	var attempts int
	if err := f.db.QueryRow("SELECT attempts FROM mfa_recovery_sets WHERE tenant_id='tenant-a' AND identity_id='user-a'").Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("recovery attempts=%d err=%v, want 0 (rolled back)", attempts, err)
	}
}

func TestMFAResetFailedRecoveryIssuesNoGrant(t *testing.T) {
	f := newResetFixture(t)
	ctx := context.Background()
	if _, err := f.service.RecoverTrusted(ctx, "tenant-a", "alice", f.peerIP, f.password, "0000000000000000000000000000000000000000000000000000000000000000"); !errors.Is(err, ErrRecoveryDenied) {
		t.Fatalf("wrong-code recovery error=%v, want ErrRecoveryDenied", err)
	}
	var grantRows int
	if err := f.db.QueryRow("SELECT count(*) FROM mfa_reset_grants").Scan(&grantRows); err != nil || grantRows != 0 {
		t.Fatalf("grant rows after failed recovery=%d err=%v, want 0", grantRows, err)
	}
}

func TestBeginTrustedAfterRevokedEnrollment(t *testing.T) {
	f := newResetFixture(t)
	ctx := context.Background()
	// Revoke the enrollment (the state the reset completion leaves
	// before re-activation), then begin over the revoked row — the
	// fix this test pins.
	if _, err := f.db.Exec("UPDATE mfa_totp_enrollments SET status='revoked',revoked_at=? WHERE identity_id='user-a' AND status='active'", f.now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if status, revoked := f.enrollmentStatus(t); status != "revoked" || !revoked {
		t.Fatalf("enrollment status=%q revoked=%v, want revoked with revoked_at", status, revoked)
	}
	if _, err := f.enrollment.BeginTrusted(ctx, "tenant-a", "user-a"); err != nil {
		t.Fatalf("begin over revoked enrollment: %v", err)
	}
	// Begin over a live pending still refuses.
	if _, err := f.enrollment.BeginTrusted(ctx, "tenant-a", "user-a"); !errors.Is(err, ErrMFAEnrollmentUnavailable) {
		t.Fatalf("begin over live pending error=%v, want ErrMFAEnrollmentUnavailable", err)
	}
}

func TestBeginTrustedStillRefusesActiveEnrollment(t *testing.T) {
	f := newResetFixture(t)
	ctx := context.Background()
	// The fixture's enrollment is active: a fresh begin must refuse.
	if _, err := f.enrollment.BeginTrusted(ctx, "tenant-a", "user-a"); !errors.Is(err, ErrMFAEnrollmentUnavailable) {
		t.Fatalf("begin over active enrollment error=%v, want ErrMFAEnrollmentUnavailable", err)
	}
}
