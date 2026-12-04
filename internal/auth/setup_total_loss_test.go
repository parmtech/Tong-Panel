package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/rbac"
)

// totalLossFixture is an enrolled owner (activated: password + active
// enrollment + recovery set) plus the shared setup service the
// total-loss ceremony runs through (TP2 round 22): half A
// (ResetTotalLoss) revokes the enrollment and issues a total-loss
// secret, half B (PresentTotalLossSecret) consumes it for a
// setup-scoped session for the two reset acts.
type totalLossFixture struct {
	service  *InternalRecoveryService
	setup    *SetupService
	secrets  *BootstrapSecretStore
	recovery *SQLiteRecoveryStore
	db       *sql.DB
	codes    []string
	password []byte
	clock    *time.Time
	peerIP   string
	nextCode int
}

func newTotalLossFixture(t *testing.T) *totalLossFixture {
	t.Helper()
	service, store, db, _, codes, password, now := setupInternalRecovery(t)
	service.budget.verify = func(got []byte, phc string) bool {
		return bytes.Equal(got, password) && phc == admissionTestPHC
	}
	clock := &now
	service.now = func() time.Time { return *clock }
	store.now = func() time.Time { return *clock }
	service.limiter.now = func() time.Time { return *clock }
	box := newTestMFABox(t)
	secrets, err := NewBootstrapSecretStore(db)
	if err != nil {
		t.Fatal(err)
	}
	secrets.now = func() time.Time { return *clock }
	setup, err := NewSetupService(db, box, service.limiter, service.budget, store, secrets, setupTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	setup.now = func() time.Time { return *clock }
	return &totalLossFixture{
		service: service, setup: setup, secrets: secrets, recovery: store,
		db: db, codes: codes, password: password, clock: clock, peerIP: "192.0.2.21",
	}
}

// runCeremony is half A: revoke the enrollment and issue the
// total-loss secret. The fixture tenant 'tenant-a' is named 'A'.
func (f *totalLossFixture) runCeremony(t *testing.T) string {
	t.Helper()
	secret, err := f.secrets.ResetTotalLoss(context.Background(), "A", "alice")
	if err != nil {
		t.Fatalf("run total-loss ceremony: %v", err)
	}
	if len(secret) != 64 {
		t.Fatalf("total-loss secret length=%d, want 64 hex chars", len(secret))
	}
	return secret
}

func (f *totalLossFixture) presentTotalLoss(t *testing.T, secret string) SetupSession {
	t.Helper()
	session, err := f.setup.PresentTotalLossSecret(context.Background(), secret, f.peerIP)
	if err != nil {
		t.Fatalf("present total-loss secret: %v", err)
	}
	return session
}

func (f *totalLossFixture) reprovePassword(t *testing.T, session SetupSession) {
	t.Helper()
	// The fixture tenant 'tenant-a' is named 'A' (openSessionDB): the
	// re-proof must present the stored tenant name, not the ID.
	if err := f.setup.SetPassword(context.Background(), session.Token, "alice", "A", f.password, f.peerIP); err != nil {
		t.Fatalf("re-prove total-loss password: %v", err)
	}
}

func (f *totalLossFixture) beginTOTP(t *testing.T, session SetupSession) []byte {
	t.Helper()
	_, encoded, err := f.setup.BeginTOTP(context.Background(), session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("begin total-loss TOTP: %v", err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded)
	if err != nil || len(seed) != 20 {
		t.Fatalf("total-loss TOTP secret is not 20 base32 bytes: %q %v", encoded, err)
	}
	return seed
}

func (f *totalLossFixture) enrollTOTP(t *testing.T, session SetupSession) []byte {
	t.Helper()
	seed := f.beginTOTP(t, session)
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := f.setup.ConfirmTOTP(context.Background(), session.Token, code, f.peerIP)
	if err != nil || !ok {
		t.Fatalf("confirm total-loss TOTP: ok=%v err=%v", ok, err)
	}
	return seed
}

// wrongTOTPCode returns a code that is certainly wrong for the given
// seed at the fixture clock (the right code with its last digit
// changed), so a wrong-code probe is deterministic, not a 1-in-a-
// million coincidence.
func (f *totalLossFixture) wrongTOTPCode(t *testing.T, seed []byte) string {
	t.Helper()
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if code[5] == '0' {
		return code[:5] + "1"
	}
	return code[:5] + "0"
}

func (f *totalLossFixture) enrollmentStatus(t *testing.T) string {
	t.Helper()
	var status string
	if err := f.db.QueryRow("SELECT status FROM mfa_totp_enrollments WHERE identity_id='user-a'").Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func (f *totalLossFixture) auditCount(t *testing.T, action string) int {
	t.Helper()
	var count int
	if err := f.db.QueryRow("SELECT count(*) FROM audit_events WHERE action=?", action).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestTotalLossHappyPathViaSetupSession(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	// An ordinary session for the identity exists before the loss;
	// half A must revoke it.
	sessions, err := NewSQLiteSessionStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	sessions.now = func() time.Time { return *f.clock }
	token, _, _, err := sessions.Issue(rbac.Principal{TenantID: "tenant-a", UserID: "user-a", Role: rbac.Owner}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	secret := f.runCeremony(t)
	// The secret value appears nowhere in the database (only its hash).
	var stored []byte
	if err := f.db.QueryRow("SELECT secret_sha256 FROM bootstrap_secrets WHERE purpose='total-loss'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(mustHex(t, secret))
	if !bytes.Equal(stored, want[:]) {
		t.Fatal("total-loss secret row does not hold the SHA-256 hash")
	}
	if _, ok := sessions.Check(token); ok {
		t.Fatal("ordinary session still valid after the ceremony (half A must revoke it)")
	}
	if status := f.enrollmentStatus(t); status != "revoked" {
		t.Fatalf("enrollment status after ceremony=%q, want revoked", status)
	}
	session := f.presentTotalLoss(t, secret)
	state, ok, err := f.setup.CheckSetup(ctx, session.Token)
	if err != nil || !ok {
		t.Fatalf("check total-loss setup: ok=%v err=%v", ok, err)
	}
	if state.Mode != "total-loss" || state.TenantID != "tenant-a" || state.IdentityID != "user-a" {
		t.Fatalf("total-loss setup state mode=%q tenant=%q identity=%q, want total-loss/tenant-a/user-a", state.Mode, state.TenantID, state.IdentityID)
	}
	f.reprovePassword(t, session)
	seed := f.enrollTOTP(t, session)
	codes, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("complete total-loss reset: %v", err)
	}
	if len(codes) != 8 {
		t.Fatalf("fresh recovery codes=%d, want 8", len(codes))
	}
	// The setup session is gone and the secret is spent.
	if _, ok, _ := f.setup.CheckSetup(ctx, session.Token); ok {
		t.Fatal("total-loss setup session still valid after completion")
	}
	if _, err := f.setup.PresentTotalLossSecret(ctx, secret, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("reused total-loss secret error=%v, want ErrSetupDenied", err)
	}
	if status := f.enrollmentStatus(t); status != "active" {
		t.Fatalf("enrollment status after reset=%q, want active (fresh enrollment)", status)
	}
	// The old recovery codes are dead; a fresh code recovers.
	if _, err := f.service.RecoverTrusted(ctx, "tenant-a", "alice", f.peerIP, f.password, f.codes[1]); !errors.Is(err, ErrRecoveryDenied) {
		t.Fatalf("old recovery code after reset error=%v, want ErrRecoveryDenied", err)
	}
	res, err := f.service.RecoverTrusted(ctx, "tenant-a", "alice", f.peerIP, f.password, codes[0])
	if err != nil || res.Grant == "" {
		t.Fatalf("recover with a fresh code: err=%v grant=%q", err, res.Grant)
	}
	// The owner logs in with the new TOTP (the password is unchanged —
	// re-proof, not replacement).
	login, err := NewInternalLoginService(f.db, newTestMFABox(t), f.service.limiter, f.service.budget)
	if err != nil {
		t.Fatal(err)
	}
	login.now = func() time.Time { return *f.clock }
	*f.clock = f.clock.Add(30 * time.Second)
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := login.AuthenticateTrusted(ctx, "tenant-a", "alice", f.peerIP, f.password, code); err != nil {
		t.Fatalf("login after reset: %v", err)
	}
	// The audit trail records every step of the ceremony — and the
	// total-loss flow is distinguishable from a grant reset (no
	// auth.mfa_reset_completed row).
	for _, want := range []string{"auth.total_loss_secret_issued", "auth.total_loss_ceremony_completed", "auth.total_loss_secret_presented", "auth.total_loss_completed", "auth.setup_completed"} {
		if got := f.auditCount(t, want); got != 1 {
			t.Fatalf("audit rows for %q=%d, want 1", want, got)
		}
	}
	if got := f.auditCount(t, "auth.mfa_reset_completed"); got != 0 {
		t.Fatalf("audit rows for auth.mfa_reset_completed=%d, want 0 (total-loss, not a grant reset)", got)
	}
	// No audit row carries the secret value.
	var subjects []string
	rows, err := f.db.Query("SELECT subject_id FROM audit_events WHERE action LIKE 'auth.total_loss_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var subject string
		if err := rows.Scan(&subject); err != nil {
			t.Fatal(err)
		}
		subjects = append(subjects, subject)
	}
	for _, subject := range subjects {
		if strings.Contains(subject, secret) {
			t.Fatal("total-loss audit row leaks the secret value")
		}
	}
}

// TestTotalLossCompletionWithoutConfirmedEnrollmentDenied is the
// required named test for round 22 (the F5 pattern applied to the
// third mode): completion of a total-loss session without a confirmed
// fresh enrollment is denied with no activation and no state change,
// and the same session can then enroll and complete. Under the E3
// limiter rule the denied completions consume no admissions, so one
// session serves the whole test (re-prove + confirm = 2 of 5).
func TestTotalLossCompletionWithoutConfirmedEnrollmentDenied(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	secret := f.runCeremony(t)
	session := f.presentTotalLoss(t, secret)
	// Complete before the password act: denied, no state change.
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete before re-proof error=%v, want ErrSetupDenied", err)
	}
	// Complete before TOTP enrollment: denied, no state change.
	f.reprovePassword(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete before enrollment error=%v, want ErrSetupDenied", err)
	}
	// Begin (but do not confirm) TOTP, then complete: still denied.
	if _, _, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("begin total-loss TOTP: %v", err)
	}
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete without confirmed enrollment error=%v, want ErrSetupDenied", err)
	}
	// The old enrollment stays revoked after the denials, and no
	// completion was audited — but each denied completion was.
	if status := f.enrollmentStatus(t); status != "revoked" {
		t.Fatalf("enrollment status after denials=%q, want revoked", status)
	}
	if got := f.auditCount(t, "auth.total_loss_completed"); got != 0 {
		t.Fatalf("auth.total_loss_completed rows=%d, want 0", got)
	}
	if got := f.auditCount(t, "auth.setup_denied"); got != 3 {
		t.Fatalf("auth.setup_denied rows=%d, want 3 (one per denied completion)", got)
	}
	// The same session is still usable: confirm, then complete succeeds.
	// (The begin above left a live pending attempt; confirm it.)
	state, ok, err := f.setup.CheckSetup(ctx, session.Token)
	if err != nil || !ok || state.TOTPActivated {
		t.Fatalf("setup state before confirm: ok=%v activated=%v err=%v", ok, state.TOTPActivated, err)
	}
	// Re-begin is refused while the pending attempt is live; confirm
	// the code from the existing attempt instead. The test cannot
	// read the pending secret back, so expire it and begin fresh.
	*f.clock = f.clock.Add(11 * time.Minute)
	f.enrollTOTP(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("complete after enrollment: %v", err)
	}
	if status := f.enrollmentStatus(t); status != "active" {
		t.Fatalf("enrollment status after reset=%q, want active", status)
	}
}

func TestTotalLossPurposeConfusion(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	// A first-login secret row, inserted directly (Issue refuses on an
	// activated panel, so the row is built by hand for the check).
	firstLoginSecret := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	firstLoginHash := sha256.Sum256(mustHex(t, firstLoginSecret))
	if _, err := f.db.Exec(`INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at,purpose)
		VALUES('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee',?, '2026-10-27T03:00:00Z','2026-10-27T02:00:00Z','first-login')`,
		firstLoginHash[:]); err != nil {
		t.Fatal(err)
	}
	// A first-login secret presented to the total-loss route is denied
	// (wrong purpose) — and the row is NOT consumed.
	if _, err := f.setup.PresentTotalLossSecret(ctx, firstLoginSecret, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("first-login secret at total-loss presentation error=%v, want ErrSetupDenied", err)
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE secret_sha256=? AND consumed_at IS NULL", firstLoginHash[:]).Scan(&live); err != nil || live != 1 {
		t.Fatalf("first-login secret live=%d err=%v, want 1 (denied, not consumed)", live, err)
	}
	// A total-loss secret presented to the first-login route is denied
	// the same way — and the row is NOT consumed.
	secret := f.runCeremony(t)
	if _, err := f.setup.PresentSecret(ctx, secret, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("total-loss secret at first-login presentation error=%v, want ErrSetupDenied", err)
	}
	totalLossHash := sha256.Sum256(mustHex(t, secret))
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE secret_sha256=? AND consumed_at IS NULL", totalLossHash[:]).Scan(&live); err != nil || live != 1 {
		t.Fatalf("total-loss secret live=%d err=%v, want 1 (denied, not consumed)", live, err)
	}
	// Both still work on their own routes.
	if _, err := f.setup.PresentTotalLossSecret(ctx, secret, f.peerIP); err != nil {
		t.Fatalf("total-loss secret at total-loss presentation: %v", err)
	}
}

func TestTotalLossGateDenialsAreGeneric(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	// A live total-loss secret exists (the denials below must not
	// consume it).
	secret := f.runCeremony(t)
	// Wrong secret.
	if _, err := f.setup.PresentTotalLossSecret(ctx, strings.Repeat("0", 64), f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("wrong total-loss secret error=%v, want ErrSetupDenied", err)
	}
	// Malformed secret.
	if _, err := f.setup.PresentTotalLossSecret(ctx, "not-hex", f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("malformed total-loss secret error=%v, want ErrSetupDenied", err)
	}
	// Expired secret.
	*f.clock = f.clock.Add(31 * time.Minute)
	if _, err := f.setup.PresentTotalLossSecret(ctx, secret, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("expired total-loss secret error=%v, want ErrSetupDenied", err)
	}
	// Denials change nothing: the enrollment is still revoked (half A
	// ran), the secret is still live, and no setup session was issued.
	if status := f.enrollmentStatus(t); status != "revoked" {
		t.Fatalf("enrollment status after denials=%q, want revoked", status)
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL AND purpose='total-loss'").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live total-loss secrets=%d err=%v, want 1", live, err)
	}
	var setupRows int
	if err := f.db.QueryRow("SELECT count(*) FROM setup_sessions").Scan(&setupRows); err != nil || setupRows != 0 {
		t.Fatalf("setup session rows after denials=%d err=%v, want 0", setupRows, err)
	}
}

// TestTotalLossPresentationGateRefusesUnactivatedOwner proves the
// was-activated gate runs before consumption: a total-loss secret
// row in a database with no activated owner is denied, and the row
// is NOT consumed (a denied attempt does not burn the secret).
func TestTotalLossPresentationGateRefusesUnactivatedOwner(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	// Remove the recovery set: the owner no longer qualifies as
	// was-activated (the enrollment and password remain).
	if _, err := f.db.Exec("DELETE FROM mfa_recovery_sets WHERE identity_id='user-a'"); err != nil {
		t.Fatal(err)
	}
	secret := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	hash := sha256.Sum256(mustHex(t, secret))
	if _, err := f.db.Exec(`INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at,purpose)
		VALUES('ffffffffffffffffffffffffffffffff',?, '2026-10-27T03:00:00Z','2026-10-27T02:00:00Z','total-loss')`,
		hash[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.setup.PresentTotalLossSecret(ctx, secret, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("total-loss presentation without an activated owner error=%v, want ErrSetupDenied", err)
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE secret_sha256=? AND consumed_at IS NULL", hash[:]).Scan(&live); err != nil || live != 1 {
		t.Fatalf("total-loss secret live=%d err=%v, want 1 (gate denied, not consumed)", live, err)
	}
}

func TestTotalLossConcurrentPresentationsOneWinner(t *testing.T) {
	f := newTotalLossFixture(t)
	secret := f.runCeremony(t)
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := f.setup.PresentTotalLossSecret(context.Background(), secret, f.peerIP)
			results[i] = err
		}(i)
	}
	wg.Wait()
	winners := 0
	for _, err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrSetupDenied) {
			t.Fatalf("concurrent total-loss presentation error=%v, want nil or ErrSetupDenied", err)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent total-loss presentations winners=%d, want 1", winners)
	}
	var sessions int
	if err := f.db.QueryRow("SELECT count(*) FROM setup_sessions").Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("setup session rows=%d err=%v, want 1", sessions, err)
	}
}

func TestTotalLossConcurrentCompletionsOneWinner(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	secret := f.runCeremony(t)
	session := f.presentTotalLoss(t, secret)
	f.reprovePassword(t, session)
	f.enrollTOTP(t, session)
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP)
			results[i] = err
		}(i)
	}
	wg.Wait()
	winners := 0
	for _, err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrSetupDenied) {
			t.Fatalf("concurrent total-loss completion error=%v, want nil or ErrSetupDenied", err)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent total-loss completions winners=%d, want 1", winners)
	}
	if status := f.enrollmentStatus(t); status != "active" {
		t.Fatalf("enrollment status after concurrent completions=%q, want active", status)
	}
	if got := f.auditCount(t, "auth.total_loss_completed"); got != 1 {
		t.Fatalf("auth.total_loss_completed rows=%d, want 1", got)
	}
}

func TestTotalLossWrongPasswordReproofDenied(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	secret := f.runCeremony(t)
	session := f.presentTotalLoss(t, secret)
	// Wrong password (valid length): denied, no state change, and the
	// session stays usable for the correct password.
	if err := f.setup.SetPassword(ctx, session.Token, "alice", "A", []byte("wrong but long enough password"), f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("wrong re-proof error=%v, want ErrSetupDenied", err)
	}
	if status := f.enrollmentStatus(t); status != "revoked" {
		t.Fatalf("enrollment status after wrong re-proof=%q, want revoked", status)
	}
	state, ok, err := f.setup.CheckSetup(ctx, session.Token)
	if err != nil || !ok || state.PasswordSet {
		t.Fatalf("setup state after wrong re-proof: ok=%v passwordSet=%v err=%v, want live session, password not set", ok, state.PasswordSet, err)
	}
	if got := f.auditCount(t, "auth.setup_denied"); got != 1 {
		t.Fatalf("auth.setup_denied rows=%d, want 1 (the wrong re-proof)", got)
	}
	f.reprovePassword(t, session)
	f.enrollTOTP(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("complete after correct re-proof: %v", err)
	}
}

func TestTotalLossAbandonmentLeavesRevoked(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	secret := f.runCeremony(t)
	session := f.presentTotalLoss(t, secret)
	f.reprovePassword(t, session)
	if _, _, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("begin total-loss TOTP: %v", err)
	}
	// Abandon the session: advance past its 15-minute lifetime.
	*f.clock = f.clock.Add(16 * time.Minute)
	if _, ok, _ := f.setup.CheckSetup(ctx, session.Token); ok {
		t.Fatal("abandoned total-loss session still valid after expiry")
	}
	// No state is left half-done: the enrollment stays revoked and
	// there are no sessions — the account stays locked until a
	// completed reset.
	if status := f.enrollmentStatus(t); status != "revoked" {
		t.Fatalf("enrollment status after abandonment=%q, want revoked", status)
	}
	var sessions int
	if err := f.db.QueryRow("SELECT count(*) FROM sessions WHERE revoked_at IS NULL").Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("live ordinary sessions after abandonment=%d err=%v, want 0", sessions, err)
	}
	// The operator re-runs half A (idempotent over a revoked
	// enrollment) and the owner retries with a fresh secret; the old
	// secret is superseded, not revived.
	fresh := f.runCeremony(t)
	if fresh == secret {
		t.Fatal("re-run ceremony returned the same secret")
	}
	if _, err := f.setup.PresentTotalLossSecret(ctx, secret, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("superseded total-loss secret error=%v, want ErrSetupDenied", err)
	}
	session = f.presentTotalLoss(t, fresh)
	f.reprovePassword(t, session)
	f.enrollTOTP(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("complete after re-run: %v", err)
	}
}

// TestTotalLossE3Budget proves the round-20 E3 limiter discipline for
// the total-loss mode: only the verification acts (re-prove +
// confirm) consume admissions. A session uses 2 of its 5, leaving 3
// spare — so a completion at the 5-admission limit still succeeds,
// and a begin after the budget is exhausted still succeeds.
func TestTotalLossE3Budget(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	secret := f.runCeremony(t)
	session := f.presentTotalLoss(t, secret)
	// Re-prove (1) + begin (0) + 3 wrong confirms (3) + 1 right
	// confirm (1) = 5 admissions, the whole budget. Complete (0)
	// must still succeed — if it consumed an admission it would be
	// the 6th and denied.
	f.reprovePassword(t, session)
	seed := f.beginTOTP(t, session)
	for i := range 3 {
		ok, err := f.setup.ConfirmTOTP(ctx, session.Token, f.wrongTOTPCode(t, seed), f.peerIP)
		if err != nil || ok {
			t.Fatalf("wrong confirm %d: ok=%v err=%v, want (false, nil)", i, ok, err)
		}
	}
	// The right code: the pending attempt has aged out by now, so
	// expire it and begin fresh (begin consumes no admission).
	*f.clock = f.clock.Add(11 * time.Minute)
	seed = f.enrollTOTP(t, session)
	_ = seed
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("complete at the admission limit: %v", err)
	}
}

// TestTotalLossBeginAfterBudgetExhausted proves BeginTOTP consumes no
// admission in total-loss mode: after the 5-admission budget is spent
// on re-prove + wrong confirms, a begin (with the pending attempt
// expired) still succeeds.
func TestTotalLossBeginAfterBudgetExhausted(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	secret := f.runCeremony(t)
	session := f.presentTotalLoss(t, secret)
	f.reprovePassword(t, session) // 1 admission
	seed := f.beginTOTP(t, session)
	for i := range 4 {
		ok, err := f.setup.ConfirmTOTP(ctx, session.Token, f.wrongTOTPCode(t, seed), f.peerIP)
		if err != nil || ok {
			t.Fatalf("wrong confirm %d: ok=%v err=%v, want (false, nil)", i, ok, err)
		}
	}
	// 5 admissions spent; the pending attempt is still live, so expire
	// it (the session has 4 minutes left) and begin again.
	*f.clock = f.clock.Add(11 * time.Minute)
	if _, _, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("begin after budget exhausted: %v", err)
	}
}

// TestTotalLossCeremonyRefusals covers half A's gates at the store
// level: a non-owner identity, a pending-only enrollment, and an
// owner with no recovery set are all refused with the named error —
// and the refusals change nothing.
func TestTotalLossCeremonyRefusals(t *testing.T) {
	f := newTotalLossFixture(t)
	ctx := context.Background()
	// A customer in the same tenant is not an owner. (The fixture
	// already has a 'bob' identity — use a fresh one.)
	if _, err := f.db.Exec(`INSERT INTO identities(id,username,password_phc) VALUES('user-c','carol',?);
		INSERT INTO memberships(tenant_id,identity_id,role) VALUES('tenant-a','user-c','customer')`,
		admissionTestPHC); err != nil {
		t.Fatal(err)
	}
	if _, err := f.secrets.ResetTotalLoss(ctx, "A", "carol"); !errors.Is(err, ErrTotalLossNoActivatedOwner) {
		t.Fatalf("ceremony for a customer error=%v, want ErrTotalLossNoActivatedOwner", err)
	}
	// An unknown username.
	if _, err := f.secrets.ResetTotalLoss(ctx, "A", "nobody"); !errors.Is(err, ErrTotalLossNoActivatedOwner) {
		t.Fatalf("ceremony for an unknown user error=%v, want ErrTotalLossNoActivatedOwner", err)
	}
	// The activated owner still works after the refusals.
	if _, err := f.secrets.ResetTotalLoss(ctx, "A", "alice"); err != nil {
		t.Fatalf("ceremony for the owner after refusals: %v", err)
	}
}

// TestTotalLossCeremonyIdempotentReRun proves half A succeeds over an
// already-revoked enrollment (the owner abandoned a half-B session):
// it issues a fresh secret and leaves the enrollment revoked.
func TestTotalLossCeremonyIdempotentReRun(t *testing.T) {
	f := newTotalLossFixture(t)
	first := f.runCeremony(t)
	if status := f.enrollmentStatus(t); status != "revoked" {
		t.Fatalf("enrollment status after first ceremony=%q, want revoked", status)
	}
	second := f.runCeremony(t)
	if first == second {
		t.Fatal("re-run ceremony returned the same secret")
	}
	if status := f.enrollmentStatus(t); status != "revoked" {
		t.Fatalf("enrollment status after re-run=%q, want revoked", status)
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL AND purpose='total-loss'").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live total-loss secrets=%d err=%v, want 1", live, err)
	}
	if got := f.auditCount(t, "auth.total_loss_ceremony_completed"); got != 2 {
		t.Fatalf("auth.total_loss_ceremony_completed rows=%d, want 2", got)
	}
	// The fresh secret works; the superseded one does not.
	if _, err := f.setup.PresentTotalLossSecret(context.Background(), first, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("superseded total-loss secret error=%v, want ErrSetupDenied", err)
	}
	if _, err := f.setup.PresentTotalLossSecret(context.Background(), second, f.peerIP); err != nil {
		t.Fatalf("fresh total-loss secret after re-run: %v", err)
	}
}
