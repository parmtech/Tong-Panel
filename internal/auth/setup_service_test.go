package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/database"
)

// setupFixture is an empty (unbootstrapped) panel with all the
// components the first-login flow needs, sharing one controllable clock.
type setupFixture struct {
	setup      *SetupService
	secrets    *BootstrapSecretStore
	recovery   *SQLiteRecoveryStore
	enrollment *MFAEnrollmentStore
	box        *MFASecretBox
	limiter    *SQLiteLoginLimiter
	budget     *PasswordVerifyBudget
	db         *sql.DB
	clock      *time.Time
	peerIP     string
	password   []byte
}

func setupTestConfig() ProductionAuthConfig {
	return ProductionAuthConfig{
		PublicOrigin:     "https://panel.test",
		TrustedProxies:   []string{"127.0.0.1"},
		LimiterSecret:    bytes.Repeat([]byte{0x11}, 32),
		TOTPKey:          bytes.Repeat([]byte{0x22}, 32),
		RecoveryPepper:   bytes.Repeat([]byte{0x33}, 32),
		DevTokensAllowed: false,
	}
}

func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "panel.db")
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	clock := &now
	box := newTestMFABox(t)
	limit, err := NewSQLiteLoginLimiter(db, bytes.Repeat([]byte{0x44}, 32))
	if err != nil {
		t.Fatal(err)
	}
	limit.now = func() time.Time { return *clock }
	budget, err := NewPasswordVerifyBudget(4)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := NewSQLiteRecoveryStore(db, bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatal(err)
	}
	recovery.now = func() time.Time { return *clock }
	enrollment, err := NewMFAEnrollmentStore(db, box)
	if err != nil {
		t.Fatal(err)
	}
	enrollment.now = func() time.Time { return *clock }
	secrets, err := NewBootstrapSecretStore(db)
	if err != nil {
		t.Fatal(err)
	}
	secrets.now = func() time.Time { return *clock }
	setup, err := NewSetupService(db, box, limit, budget, recovery, secrets, setupTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	setup.now = func() time.Time { return *clock }
	return &setupFixture{
		setup: setup, secrets: secrets, recovery: recovery, enrollment: enrollment, box: box,
		limiter: limit, budget: budget, db: db, clock: clock,
		peerIP: "192.0.2.21", password: []byte("correct horse battery staple"),
	}
}

func (f *setupFixture) issueSecret(t *testing.T) string {
	t.Helper()
	secret, err := f.secrets.Issue(context.Background())
	if err != nil {
		t.Fatalf("issue bootstrap secret: %v", err)
	}
	return secret
}

func (f *setupFixture) presentSecret(t *testing.T, secret string) SetupSession {
	t.Helper()
	session, err := f.setup.PresentSecret(context.Background(), secret, f.peerIP)
	if err != nil {
		t.Fatalf("present bootstrap secret: %v", err)
	}
	return session
}

func (f *setupFixture) setPassword(t *testing.T, session SetupSession) {
	t.Helper()
	if err := f.setup.SetPassword(context.Background(), session.Token, "alice", "Acme Panel", f.password, f.peerIP); err != nil {
		t.Fatalf("set setup password: %v", err)
	}
}

func (f *setupFixture) enrollTOTP(t *testing.T, session SetupSession) []byte {
	t.Helper()
	uri, encoded, err := f.setup.BeginTOTP(context.Background(), session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("begin setup TOTP: %v", err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded)
	if err != nil || len(seed) != 20 {
		t.Fatalf("setup TOTP secret is not 20 base32 bytes: %q %v", encoded, err)
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "otpauth" || u.Host != "totp" {
		t.Fatalf("setup otpauth URI malformed: %q %v", uri, err)
	}
	if got := u.Query().Get("issuer"); got != "Tong Panel" {
		t.Fatalf("setup otpauth issuer=%q, want Tong Panel", got)
	}
	if got := u.Query().Get("secret"); got != encoded {
		t.Fatalf("setup otpauth secret param mismatch")
	}
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := f.setup.ConfirmTOTP(context.Background(), session.Token, code, f.peerIP)
	if err != nil || !ok {
		t.Fatalf("confirm setup TOTP: ok=%v err=%v", ok, err)
	}
	return seed
}

func TestSetupHappyPathCreatesOwnerAndLogsIn(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	secret := f.issueSecret(t)
	session := f.presentSecret(t, secret)
	f.setPassword(t, session)
	seed := f.enrollTOTP(t, session)
	codes, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	if len(codes) != 8 {
		t.Fatalf("recovery codes=%d, want 8", len(codes))
	}
	for _, code := range codes {
		if len(code) != 64 || hex.EncodeToString(mustHex(t, code)) != code {
			t.Fatalf("recovery code is not canonical 64-hex: %q", code)
		}
	}
	// The setup session and the secret row are gone.
	if _, ok, _ := f.setup.CheckSetup(ctx, session.Token); ok {
		t.Fatal("setup session still valid after completion")
	}
	var secretRows int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets").Scan(&secretRows); err != nil || secretRows != 0 {
		t.Fatalf("bootstrap secret rows=%d err=%v, want 0", secretRows, err)
	}
	var setupRows int
	if err := f.db.QueryRow("SELECT count(*) FROM setup_sessions").Scan(&setupRows); err != nil || setupRows != 0 {
		t.Fatalf("setup session rows=%d err=%v, want 0", setupRows, err)
	}
	// The owner can log in normally with the new password + TOTP.
	login, err := NewInternalLoginService(f.db, f.box, f.limiter, f.budget)
	if err != nil {
		t.Fatal(err)
	}
	login.now = func() time.Time { return *f.clock }
	*f.clock = f.clock.Add(30 * time.Second)
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	// AuthenticateTrusted needs the tenant: read it back.
	var tenantID string
	if err := f.db.QueryRow("SELECT id FROM tenants").Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	result, err := login.AuthenticateTrusted(ctx, tenantID, "alice", f.peerIP, f.password, code)
	if err != nil {
		t.Fatalf("login after setup: %v", err)
	}
	if result.Principal.UserID == "" || result.Expires.Sub(*f.clock) != SessionAbsoluteLifetime {
		t.Fatalf("login result has no principal or wrong lifetime: %+v", result)
	}
	// The audit trail records the bootstrap.
	var auditActions []string
	rows, err := f.db.Query("SELECT action FROM audit_events ORDER BY created_at")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatal(err)
		}
		auditActions = append(auditActions, action)
	}
	for _, want := range []string{"auth.setup_secret_presented", "auth.bootstrap", "auth.setup_completed", "auth.recovery_codes_issued", "auth.login"} {
		found := false
		for _, got := range auditActions {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("audit actions %v missing %q", auditActions, want)
		}
	}
	// The first recovery code works (and the set is bound to the new enrollment).
	recoverySvc, err := NewInternalRecoveryService(f.db, f.recovery, f.enrollment, f.limiter, f.budget)
	if err != nil {
		t.Fatal(err)
	}
	recoverySvc.now = func() time.Time { return *f.clock }
	res, err := recoverySvc.RecoverTrusted(ctx, tenantID, "alice", f.peerIP, f.password, codes[0])
	if err != nil {
		t.Fatalf("recover with a setup-issued code: %v", err)
	}
	if res.Grant == "" {
		t.Fatal("successful recovery issued no reset grant")
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSetupSecretDenialsAreGeneric(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	secret := f.issueSecret(t)
	// Wrong secret.
	if _, err := f.setup.PresentSecret(ctx, strings.Repeat("0", 64), f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("wrong secret error=%v, want ErrSetupDenied", err)
	}
	// Malformed secret.
	if _, err := f.setup.PresentSecret(ctx, "not-hex", f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("malformed secret error=%v, want ErrSetupDenied", err)
	}
	// Expired secret.
	*f.clock = f.clock.Add(31 * time.Minute)
	if _, err := f.setup.PresentSecret(ctx, secret, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("expired secret error=%v, want ErrSetupDenied", err)
	}
	// Reused secret: present once, then again.
	f2 := newSetupFixture(t)
	secret2 := f2.issueSecret(t)
	if _, err := f2.setup.PresentSecret(ctx, secret2, f2.peerIP); err != nil {
		t.Fatalf("first presentation: %v", err)
	}
	if _, err := f2.setup.PresentSecret(ctx, secret2, f2.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("reused secret error=%v, want ErrSetupDenied", err)
	}
	// Secret presented when an owner has COMPLETED setup: the T6 gate
	// closes. (A password-only owner does NOT close it — see
	// TestSetupHappyPathActivatesExistingUnactivatedOwner.)
	f3 := newSetupFixture(t)
	secret3 := f3.issueSecret(t)
	if _, err := BootstrapOwner(ctx, f3.db, "alice", "Acme Panel", f3.password); err != nil {
		t.Fatalf("bootstrap owner: %v", err)
	}
	var tenantID, identityID string
	if err := f3.db.QueryRow("SELECT tenant_id,identity_id FROM memberships WHERE role='owner'").Scan(&tenantID, &identityID); err != nil {
		t.Fatal(err)
	}
	envelope := "v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if _, err := f3.db.Exec(`INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at)
		VALUES(?,'v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA','active','2026-12-04T06:00:00Z','2026-12-04T06:00:00Z')`, identityID); err != nil {
		t.Fatal(err)
	}
	// The set is bound to the active enrollment's envelope (round-26
	// binding): a placeholder hash would leave the owner unactivated.
	envelopeHash := sha256.Sum256([]byte(envelope))
	if _, err := f3.db.Exec(`INSERT INTO mfa_recovery_sets(tenant_id,identity_id,enrollment_sha256,window_started_unix)
		VALUES(?,?,?,0)`, tenantID, identityID, envelopeHash[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := f3.setup.PresentSecret(ctx, secret3, f3.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("secret with activated owner error=%v, want ErrSetupDenied", err)
	}
	// Issue refuses once an owner has completed setup.
	if _, err := f3.secrets.Issue(ctx); !errors.Is(err, ErrBootstrapSecretDenied) {
		t.Fatalf("issue with activated owner error=%v, want ErrBootstrapSecretDenied", err)
	}
}

// TestSetupHappyPathActivatesExistingUnactivatedOwner is the TP4
// installer shape: the password-only owner already exists when the
// secret is presented (Stage 6 creates the owner, then the secret).
// The setup session binds to that owner (T6 gate: "no owner has
// completed setup", not "no owner exists") and completion ACTIVATES
// it — no second tenant or identity is created, and the owner can
// then log in normally.
func TestSetupHappyPathActivatesExistingUnactivatedOwner(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	if _, err := BootstrapOwner(ctx, f.db, "alice", "Acme Panel", f.password); err != nil {
		t.Fatalf("bootstrap owner: %v", err)
	}
	secret := f.issueSecret(t)
	session := f.presentSecret(t, secret)
	// The session binds to the existing owner.
	state, ok, err := f.setup.CheckSetup(ctx, session.Token)
	if err != nil || !ok {
		t.Fatalf("check setup: ok=%v err=%v", ok, err)
	}
	if state.Mode != "bootstrap" || state.IdentityID == "" || state.TenantID == "" {
		t.Fatalf("setup state mode=%q tenant=%q identity=%q, want bootstrap + bound subject", state.Mode, state.TenantID, state.IdentityID)
	}
	var tenants, identities int
	if err := f.db.QueryRow("SELECT count(*) FROM tenants").Scan(&tenants); err != nil || tenants != 1 {
		t.Fatalf("tenants=%d err=%v, want 1", tenants, err)
	}
	if err := f.db.QueryRow("SELECT count(*) FROM identities").Scan(&identities); err != nil || identities != 1 {
		t.Fatalf("identities=%d err=%v, want 1", identities, err)
	}
	f.setPassword(t, session)
	seed := f.enrollTOTP(t, session)
	codes, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	if len(codes) != 8 {
		t.Fatalf("recovery codes=%d, want 8", len(codes))
	}
	// Still one tenant and one identity — completion activated the
	// existing owner instead of creating a second one.
	if err := f.db.QueryRow("SELECT count(*) FROM tenants").Scan(&tenants); err != nil || tenants != 1 {
		t.Fatalf("tenants after completion=%d err=%v, want 1", tenants, err)
	}
	if err := f.db.QueryRow("SELECT count(*) FROM identities").Scan(&identities); err != nil || identities != 1 {
		t.Fatalf("identities after completion=%d err=%v, want 1", identities, err)
	}
	// The owner can log in normally with the new password + TOTP.
	login, err := NewInternalLoginService(f.db, f.box, f.limiter, f.budget)
	if err != nil {
		t.Fatal(err)
	}
	login.now = func() time.Time { return *f.clock }
	*f.clock = f.clock.Add(30 * time.Second)
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	var tenantID string
	if err := f.db.QueryRow("SELECT id FROM tenants").Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := login.AuthenticateTrusted(ctx, tenantID, "alice", f.peerIP, f.password, code); err != nil {
		t.Fatalf("login after activation: %v", err)
	}
}

func TestSetupSecretHashOnlyStorage(t *testing.T) {
	f := newSetupFixture(t)
	secret := f.issueSecret(t)
	var stored []byte
	if err := f.db.QueryRow("SELECT secret_sha256 FROM bootstrap_secrets").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(mustHex(t, secret))
	if !bytes.Equal(stored, want[:]) {
		t.Fatal("bootstrap secret row does not hold the SHA-256 hash")
	}
	var leaked int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE secret_sha256=? OR id=?", []byte(secret), secret).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("secret value leaked into bootstrap_secrets: count=%d err=%v", leaked, err)
	}
}

func TestSetupConcurrentPresentationsOneWinner(t *testing.T) {
	f := newSetupFixture(t)
	secret := f.issueSecret(t)
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := f.setup.PresentSecret(context.Background(), secret, f.peerIP)
			results[i] = err
		}(i)
	}
	wg.Wait()
	winners := 0
	for _, err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrSetupDenied) {
			t.Fatalf("concurrent presentation error=%v, want nil or ErrSetupDenied", err)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent presentations winners=%d, want 1", winners)
	}
}

func TestSetupPasswordBoundsAndOrdering(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	secret := f.issueSecret(t)
	session := f.presentSecret(t, secret)
	// TOTP before password: out of order.
	if _, _, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("begin TOTP before password error=%v, want ErrSetupDenied", err)
	}
	// Password too short / too long / bad names.
	for _, tc := range []struct {
		name     string
		username string
		tenant   string
		password []byte
	}{
		{"short password", "alice", "Acme Panel", []byte("short")},
		{"long password", "alice", "Acme Panel", bytes.Repeat([]byte("x"), 1025)},
		{"bad username", "ALICE", "Acme Panel", f.password},
		{"bad tenant", "alice", "", f.password},
	} {
		if err := f.setup.SetPassword(ctx, session.Token, tc.username, tc.tenant, tc.password, f.peerIP); !errors.Is(err, ErrSetupDenied) {
			t.Fatalf("%s: error=%v, want ErrSetupDenied", tc.name, err)
		}
	}
	// Wrong token.
	if err := f.setup.SetPassword(ctx, strings.Repeat("0", 64), "alice", "Acme Panel", f.password, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("wrong token error=%v, want ErrSetupDenied", err)
	}
	// Expired setup session.
	*f.clock = f.clock.Add(16 * time.Minute)
	if err := f.setup.SetPassword(ctx, session.Token, "alice", "Acme Panel", f.password, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("expired session error=%v, want ErrSetupDenied", err)
	}
}

func TestSetupTOTPGuards(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	secret := f.issueSecret(t)
	session := f.presentSecret(t, secret)
	f.setPassword(t, session)
	// Wrong code.
	uri, encoded, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatal(err)
	}
	_ = uri
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.setup.ConfirmTOTP(ctx, session.Token, "000000", f.peerIP); err != nil || ok {
		t.Fatalf("wrong TOTP code: ok=%v err=%v", ok, err)
	}
	// Second begin while the first pending is live: denied.
	if _, _, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("second begin while pending live error=%v, want ErrSetupDenied", err)
	}
	// Confirm with the right code (the session's last admission in
	// its 5-admission budget: the happy path uses 4, one retry fits).
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.setup.ConfirmTOTP(ctx, session.Token, code, f.peerIP); err != nil || !ok {
		t.Fatalf("confirm TOTP: ok=%v err=%v", ok, err)
	}
	// Replayed confirm on a fresh session (this session's budget is
	// spent): confirm once, then confirm the same code again — the
	// second is false with no error.
	f2 := newSetupFixture(t)
	secret2 := f2.issueSecret(t)
	session2 := f2.presentSecret(t, secret2)
	f2.setPassword(t, session2)
	_, encoded2, err := f2.setup.BeginTOTP(ctx, session2.Token, f2.peerIP)
	if err != nil {
		t.Fatal(err)
	}
	seed2, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded2)
	if err != nil {
		t.Fatal(err)
	}
	code2, err := TOTPCode(seed2, *f2.clock)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f2.setup.ConfirmTOTP(ctx, session2.Token, code2, f2.peerIP); err != nil || !ok {
		t.Fatalf("confirm TOTP (second session): ok=%v err=%v", ok, err)
	}
	if ok, err := f2.setup.ConfirmTOTP(ctx, session2.Token, code2, f2.peerIP); err != nil || ok {
		t.Fatalf("replayed TOTP confirm: ok=%v err=%v", ok, err)
	}
	// Expired pending: begin again after the window, then confirm with a stale code.
	f3 := newSetupFixture(t)
	secret3 := f3.issueSecret(t)
	session3 := f3.presentSecret(t, secret3)
	f3.setPassword(t, session3)
	_, encoded3, err := f3.setup.BeginTOTP(ctx, session3.Token, f3.peerIP)
	if err != nil {
		t.Fatal(err)
	}
	seed3, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded3)
	if err != nil {
		t.Fatal(err)
	}
	*f3.clock = f3.clock.Add(11 * time.Minute)
	stale, err := TOTPCode(seed3, *f3.clock)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f3.setup.ConfirmTOTP(ctx, session3.Token, stale, f3.peerIP); err != nil || ok {
		t.Fatalf("expired pending confirm: ok=%v err=%v", ok, err)
	}
	if _, _, err := f3.setup.BeginTOTP(ctx, session3.Token, f3.peerIP); err != nil {
		t.Fatalf("begin after pending expiry: %v", err)
	}
}

func TestSetupCompletionGuards(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	secret := f.issueSecret(t)
	session := f.presentSecret(t, secret)
	// Complete before password: denied.
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete before password error=%v, want ErrSetupDenied", err)
	}
	f.setPassword(t, session)
	// Complete before TOTP: denied.
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete before TOTP error=%v, want ErrSetupDenied", err)
	}
	// The success path runs on a fresh session: each session's
	// admission budget is 5 (Decision 3 constants), and the denial
	// probes above already spent 2 of this session's admissions
	// (present + set password — the two denied completions consume
	// none: E3, completion does no verification work, in any mode).
	f2 := newSetupFixture(t)
	secret2 := f2.issueSecret(t)
	session2 := f2.presentSecret(t, secret2)
	f2.setPassword(t, session2)
	f2.enrollTOTP(t, session2)
	if _, err := f2.setup.CompleteSetup(ctx, session2.Token, f2.peerIP); err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	// Complete again: the session is gone.
	if _, err := f2.setup.CompleteSetup(ctx, session2.Token, f2.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("second complete error=%v, want ErrSetupDenied", err)
	}
}

// TestSetupCompletionWithoutConfirmedEnrollmentDenied is the
// service-level F4 test TP2 round 12 required by name (comment
// 7403429068): completion requires the password verifier AND a
// confirmed active MFA enrollment AND a recovery set issued once.
// A completion attempted after the password act and a begun-but-
// unconfirmed TOTP enrollment is denied with the generic error,
// changes no state, and leaves the session usable — the same
// fixture then completes once the enrollment is confirmed.
// (The wired-endpoint bar with this name lives in
// internal/api/setup_test.go; this is the service-level bar,
// where CompleteSetup enforces the F4 precondition. Added in
// TP6 round 16 on TP3 round 23's F2 routing — the name existed
// only at the handler level; the service level had only
// TestSetupCompletionGuards, which stays as is.)
func TestSetupCompletionWithoutConfirmedEnrollmentDenied(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	secret := f.issueSecret(t)
	session := f.presentSecret(t, secret)
	f.setPassword(t, session)
	// Begin TOTP but do NOT confirm: the enrollment is pending.
	_, encoded, err := f.setup.BeginTOTP(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded)
	if err != nil || len(seed) != 20 {
		t.Fatalf("setup TOTP secret is not 20 base32 bytes: %q %v", encoded, err)
	}
	code, err := TOTPCode(seed, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	// Complete without a confirmed enrollment: denied, generic.
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("complete without confirmed enrollment error=%v, want ErrSetupDenied", err)
	}
	// No state change: the session is still usable, no owner was
	// created, no enrollment is active, no recovery set was issued.
	// (The pending enrollment row itself is expected — it is the
	// begun-but-unconfirmed state, not an activation.)
	if _, ok, _ := f.setup.CheckSetup(ctx, session.Token); !ok {
		t.Fatal("denied completion consumed the setup session")
	}
	count := func(table, where string) int {
		t.Helper()
		q := "SELECT COUNT(*) FROM " + table
		if where != "" {
			q += " WHERE " + where
		}
		var n int
		if err := f.db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	if n := count("identities", ""); n != 0 {
		t.Fatalf("identities=%d after denied completion, want 0 (no owner created)", n)
	}
	if n := count("memberships", ""); n != 0 {
		t.Fatalf("memberships=%d after denied completion, want 0", n)
	}
	if n := count("mfa_totp_enrollments", "status='active'"); n != 0 {
		t.Fatalf("active enrollments=%d after denied completion, want 0", n)
	}
	if n := count("mfa_recovery_sets", ""); n != 0 {
		t.Fatalf("recovery sets=%d after denied completion, want 0", n)
	}
	// Control: confirm the enrollment on the SAME session, then
	// completion succeeds — the denial above was the missing
	// confirmation, not a broken session. Admissions fit one
	// session (present + set password + confirm = 3 of 5; begin
	// and complete consume none under E3).
	if ok, err := f.setup.ConfirmTOTP(ctx, session.Token, code, f.peerIP); err != nil || !ok {
		t.Fatalf("confirm setup TOTP: ok=%v err=%v", ok, err)
	}
	codes, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP)
	if err != nil {
		t.Fatalf("complete setup after confirmation: %v", err)
	}
	if len(codes) != 8 {
		t.Fatalf("recovery codes=%d, want 8", len(codes))
	}
	// Complete again: the session is gone (single use).
	if _, err := f.setup.CompleteSetup(ctx, session.Token, f.peerIP); !errors.Is(err, ErrSetupDenied) {
		t.Fatalf("second complete error=%v, want ErrSetupDenied", err)
	}
}

func TestSetupSessionIsolationFromOrdinarySessions(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	secret := f.issueSecret(t)
	session := f.presentSecret(t, secret)
	// An ordinary session check must not accept a setup token.
	sessions, err := NewSQLiteSessionStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sessions.Check(session.Token); ok {
		t.Fatal("ordinary session check accepted a setup token")
	}
	// A setup check must not accept an ordinary token.
	if _, ok, _ := f.setup.CheckSetup(ctx, strings.Repeat("0", 64)); ok {
		t.Fatal("setup check accepted a bogus token")
	}
	// A setup CSRF check with the wrong value fails.
	if ok, _ := f.setup.CheckSetupCSRF(ctx, session.Token, strings.Repeat("0", 64)); ok {
		t.Fatal("setup CSRF check accepted a wrong value")
	}
	if ok, _ := f.setup.CheckSetupCSRF(ctx, session.Token, session.CSRF); !ok {
		t.Fatal("setup CSRF check rejected the issued value")
	}
}
