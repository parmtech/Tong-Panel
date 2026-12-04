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

// resetSetupFixture is an enrolled owner with a fresh recovery-code
// set, plus the shared setup service the MFA reset runs through
// (D-H, TP2 round 13): the grant is presented to the setup service,
// which issues a setup-scoped session for the two reset acts.
type resetSetupFixture struct {
	service  *InternalRecoveryService
	setup    *SetupService
	recovery *SQLiteRecoveryStore
	db       *sql.DB
	codes    []string
	password []byte
	clock    *time.Time
	peerIP   string
	nextCode int
}

func newResetSetupFixture(t *testing.T) *resetSetupFixture {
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
	return &resetSetupFixture{
		service: service, setup: setup, recovery: store, db: db,
		codes: codes, password: password, clock: clock, peerIP: "192.0.2.21",
	}
}

func (f *resetSetupFixture) recover(t *testing.T) string {
	t.Helper()
	if f.nextCode >= len(f.codes) {
		t.Fatal("reset fixture ran out of recovery codes")
	}
	code := f.codes[f.nextCode]
	f.nextCode++
	res, err := f.service.RecoverTrusted(context.Background(), "tenant-a", "alice", f.peerIP, f.password, code)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if res.Grant == "" || len(res.Grant) != 64 {
		t.Fatalf("recovery grant=%q, want 64 hex chars", res.Grant)
	}
	return res.Grant
}

func (f *resetSetupFixture) presentGrant(t *testing.T, grant string) SetupSession {
	t.Helper()
	session, err := f.setup.PresentGrant(context.Background(), grant, f.peerIP)
	if err != nil {
		t.Fatalf("present reset grant: %v", err)
	}
	return session
}

func (f *resetSetupFixture) reprovePassword(t *testing.T, session SetupSession) {
	t.Helper()
	// The fixture tenant 'tenant-a' is named 'A' (openSessionDB): the
	// re-proof must present the stored tenant name, not the ID.
	if err := f.setup.SetPassword(context.Background(), session.Token, "alice", "A", f.password, f.peerIP); err != nil {
		t.Fatalf("re-prove reset password: %v", err)
	}
}

func (f *resetSetupFixture) enrollTOTP(t *testing.T, session SetupSession) []byte {
	t.Helper()
	_, encoded, err := f.setup.BeginTOTP(context.Background(), session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("begin reset TOTP: %v", err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded)
	if err != nil || len(seed) != 20 {
		t.Fatalf("reset TOTP secret is not 20 base32 bytes: %q %v", encoded, err)
	}
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := f.setup.ConfirmTOTP(context.Background(), session.Token, code, f.peerIP)
	if err != nil || !ok {
		t.Fatalf("confirm reset TOTP: ok=%v err=%v", ok, err)
	}
	return seed
}

func (f *resetSetupFixture) enrollmentStatus(t *testing.T) string {
	t.Helper()
	var status string
	if err := f.db.QueryRow("SELECT status FROM mfa_totp_enrollments WHERE identity_id='user-a'").Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestMFAResetHappyPathViaSetupSession(t *testing.T) {
	f := newResetSetupFixture(t)
	ctx := context.Background()
	grant := f.recover(t)
	// The grant value appears nowhere in the database (only its hash).
	var stored []byte
	if err := f.db.QueryRow("SELECT grant_sha256 FROM mfa_reset_grants WHERE identity_id='user-a'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(mustHex(t, grant))
	if !bytes.Equal(stored, want[:]) {
		t.Fatal("reset grant row does not hold the SHA-256 hash")
	}
	session := f.presentGrant(t, grant)
	state, ok, err := f.setup.CheckSetup(ctx, session.Token)
	if err != nil || !ok {
		t.Fatalf("check reset setup: ok=%v err=%v", ok, err)
	}
	if state.Mode != "reset" || state.TenantID != "tenant-a" || state.IdentityID != "user-a" {
		t.Fatalf("reset setup state mode=%q tenant=%q identity=%q, want reset/tenant-a/user-a", state.Mode, state.TenantID, state.IdentityID)
	}
	f.reprovePassword(t, session)
	seed := f.enrollTOTP(t, session)
	codes, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("complete MFA reset: %v", err)
	}
	if len(codes) != 8 {
		t.Fatalf("fresh recovery codes=%d, want 8", len(codes))
	}
	// The setup session is gone and the grant is spent.
	if _, ok, _ := f.setup.CheckSetup(ctx, session.Token); ok {
		t.Fatal("reset setup session still valid after completion")
	}
	if _, err := f.setup.PresentGrant(ctx, grant, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("reused grant error=%v, want ErrSetupDenied", err)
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
	// The owner logs in with the new TOTP (the password is unchanged).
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
	// The audit trail records the grant and the reset.
	var actions []string
	rows, err := f.db.Query("SELECT action FROM audit_events WHERE action LIKE 'auth.mfa_reset_%' OR action='auth.setup_completed' ORDER BY created_at")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, action)
	}
	for _, want := range []string{"auth.mfa_reset_granted", "auth.mfa_reset_completed", "auth.setup_completed"} {
		found := false
		for _, got := range actions {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("reset audit actions %v missing %q", actions, want)
		}
	}
}

func TestMFAResetGrantDenialsAreGeneric(t *testing.T) {
	f := newResetSetupFixture(t)
	ctx := context.Background()
	// A live grant exists (the denials below must not consume it).
	f.recover(t)
	// Wrong grant.
	if _, err := f.setup.PresentGrant(ctx, strings.Repeat("0", 64), f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("wrong grant error=%v, want ErrSetupDenied", err)
	}
	// Malformed grant.
	if _, err := f.setup.PresentGrant(ctx, "not-hex", f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("malformed grant error=%v, want ErrSetupDenied", err)
	}
	// Expired grant.
	f2 := newResetSetupFixture(t)
	grant2 := f2.recover(t)
	*f2.clock = f2.clock.Add(16 * time.Minute)
	if _, err := f2.setup.PresentGrant(ctx, grant2, f2.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("expired grant error=%v, want ErrSetupDenied", err)
	}
	// Reset without any grant (no recovery ever ran).
	f3 := newResetSetupFixture(t)
	if _, err := f3.setup.PresentGrant(ctx, strings.Repeat("1", 64), f3.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("reset without grant error=%v, want ErrSetupDenied", err)
	}
	// Denials change nothing: the enrollment is still active, the
	// grant is still live, and no setup session was issued.
	if status := f.enrollmentStatus(t); status != "active" {
		t.Fatalf("enrollment status after denials=%q, want active", status)
	}
	var grantRows int
	if err := f.db.QueryRow("SELECT count(*) FROM mfa_reset_grants WHERE consumed_at IS NULL").Scan(&grantRows); err != nil || grantRows != 1 {
		t.Fatalf("live grant rows=%d err=%v, want 1", grantRows, err)
	}
	var setupRows int
	if err := f.db.QueryRow("SELECT count(*) FROM setup_sessions").Scan(&setupRows); err != nil || setupRows != 0 {
		t.Fatalf("setup session rows after denials=%d err=%v, want 0", setupRows, err)
	}
}

func TestMFAResetConcurrentPresentationsOneWinner(t *testing.T) {
	f := newResetSetupFixture(t)
	grant := f.recover(t)
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := f.setup.PresentGrant(context.Background(), grant, f.peerIP)
			results[i] = err
		}(i)
	}
	wg.Wait()
	winners := 0
	for _, err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrSetupDenied) {
			t.Fatalf("concurrent grant presentation error=%v, want nil or ErrSetupDenied", err)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent grant presentations winners=%d, want 1", winners)
	}
	var sessions int
	if err := f.db.QueryRow("SELECT count(*) FROM setup_sessions").Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("setup session rows=%d err=%v, want 1", sessions, err)
	}
}

func TestMFAResetCompletionWithoutConfirmedEnrollmentDenied(t *testing.T) {
	f := newResetSetupFixture(t)
	ctx := context.Background()
	// Each denial probe runs on its own setup session: a session's
	// admission budget is 5 (Decision 3 constants), and a session
	// that has spent its budget on denials cannot complete at all —
	// so the probes must not share one session with the success path.
	// Complete before the password act: denied, no state change.
	session := f.presentGrant(t, f.recover(t))
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete before re-proof error=%v, want ErrSetupDenied", err)
	}
	// Complete before TOTP enrollment: denied, no state change.
	session = f.presentGrant(t, f.recover(t))
	f.reprovePassword(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete before enrollment error=%v, want ErrSetupDenied", err)
	}
	// Begin (but do not confirm) TOTP, then complete: still denied.
	session = f.presentGrant(t, f.recover(t))
	f.reprovePassword(t, session)
	_, _, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("begin reset TOTP: %v", err)
	}
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete without confirmed enrollment error=%v, want ErrSetupDenied", err)
	}
	// The old enrollment is still active after the denials.
	if status := f.enrollmentStatus(t); status != "active" {
		t.Fatalf("enrollment status after denials=%q, want active", status)
	}
	// The success path, on a fresh session: enroll and complete.
	session = f.presentGrant(t, f.recover(t))
	f.reprovePassword(t, session)
	f.enrollTOTP(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("complete after enrollment: %v", err)
	}
	if status := f.enrollmentStatus(t); status != "active" {
		t.Fatalf("enrollment status after reset=%q, want active", status)
	}
}

func TestMFAResetWrongPasswordReproofDenied(t *testing.T) {
	f := newResetSetupFixture(t)
	ctx := context.Background()
	grant := f.recover(t)
	session := f.presentGrant(t, grant)
	// Wrong password (valid length): denied, no state change, and the
	// session stays usable for the correct password.
	if err := f.setup.SetPassword(ctx, session.Token, "alice", "A", []byte("wrong but long enough password"), f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("wrong re-proof error=%v, want ErrSetupDenied", err)
	}
	if status := f.enrollmentStatus(t); status != "active" {
		t.Fatalf("enrollment status after wrong re-proof=%q, want active", status)
	}
	state, ok, err := f.setup.CheckSetup(ctx, session.Token)
	if err != nil || !ok || state.PasswordSet {
		t.Fatalf("setup state after wrong re-proof: ok=%v passwordSet=%v err=%v, want live session, password not set", ok, state.PasswordSet, err)
	}
	f.reprovePassword(t, session)
	f.enrollTOTP(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("complete after correct re-proof: %v", err)
	}
}

func TestMFAResetRevokesSessions(t *testing.T) {
	f := newResetSetupFixture(t)
	ctx := context.Background()
	// Issue a session for the identity, then reset: it must be revoked.
	sessions, err := NewSQLiteSessionStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	sessions.now = func() time.Time { return *f.clock }
	token, _, _, err := sessions.Issue(rbac.Principal{TenantID: "tenant-a", UserID: "user-a", Role: rbac.Owner}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	grant := f.recover(t)
	session := f.presentGrant(t, grant)
	f.reprovePassword(t, session)
	f.enrollTOTP(t, session)
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); err != nil {
		t.Fatalf("complete MFA reset: %v", err)
	}
	if _, ok := sessions.Check(token); ok {
		t.Fatal("session still valid after MFA reset")
	}
}
