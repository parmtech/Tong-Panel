package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/database"
)

// secretStoreFixture is an empty panel database with a bootstrap
// secret store on it.
type secretStoreFixture struct {
	store *BootstrapSecretStore
	db    *sql.DB
}

func newSecretStoreFixture(t *testing.T) *secretStoreFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secrets.db")
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := NewBootstrapSecretStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return &secretStoreFixture{store: store, db: db}
}

// insertUnactivatedOwner adds the TP4 installer state: a password-only
// owner (verifier set, no enrollment, no recovery codes) — NOT
// activated under the F4 definition.
func (f *secretStoreFixture) insertUnactivatedOwner(t *testing.T) {
	t.Helper()
	if _, err := f.db.Exec(`INSERT INTO tenants(id,name) VALUES('tenant-a','A');
		INSERT INTO identities(id,username,password_phc) VALUES('user-a','alice',?);
		INSERT INTO memberships(tenant_id,identity_id,role) VALUES('tenant-a','user-a','owner')`,
		admissionTestPHC); err != nil {
		t.Fatal(err)
	}
}

// enrollmentHash returns the SHA-256 of an enrollment's
// secret_envelope — the value mfa_recovery_sets.enrollment_sha256
// must hold for the set to belong to that enrollment (the round-26
// binding: a set counts toward activation only when it is bound to
// the ACTIVE enrollment). Fixtures that build an activated owner
// must insert this hash, not a placeholder: a placeholder hash
// makes the owner unactivated under the binding.
func enrollmentHash(envelope string) []byte {
	hash := sha256.Sum256([]byte(envelope))
	return hash[:]
}

// activateOwner completes the F4 conjunction for the fixture owner:
// an active enrollment plus a recovery set for it.
func (f *secretStoreFixture) activateOwner(t *testing.T) {
	t.Helper()
	f.insertUnactivatedOwner(t)
	if _, err := f.db.Exec(`INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at)
		VALUES('user-a','v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA','active','2026-12-04T06:00:00Z','2026-12-04T06:00:00Z');
		INSERT INTO mfa_recovery_sets(tenant_id,identity_id,enrollment_sha256,window_started_unix)
		VALUES('tenant-a','user-a',?,0)`, enrollmentHash("v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")); err != nil {
		t.Fatal(err)
	}
}

// mustHash returns the SHA-256 of a hex-encoded secret value, as bytes
// (the form stored in bootstrap_secrets.secret_sha256).
func mustHash(t *testing.T, secret string) []byte {
	t.Helper()
	hash := sha256.Sum256(mustHex(t, secret))
	return hash[:]
}

func TestBootstrapIssueAllowsUnactivatedOwner(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.insertUnactivatedOwner(t)
	if _, err := f.store.Issue(context.Background()); err != nil {
		t.Fatalf("Issue with unactivated owner: %v", err)
	}
}

func TestBootstrapIssueRefusesActivatedOwner(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.activateOwner(t)
	if _, err := f.store.Issue(context.Background()); !errors.Is(err, ErrBootstrapSecretDenied) {
		t.Fatalf("Issue with activated owner error=%v, want ErrBootstrapSecretDenied", err)
	}
}

// TestActivationBindingIgnoresStaleRecoverySet is the round-26 F1
// proof: an owner whose recovery set belongs to a SUPERSEDED
// enrollment is NOT activated. The owner completed setup once (old
// envelope + bound set), then re-enrolled (the same row re-activated
// with a fresh envelope, as completeReset does) without a fresh
// recovery set yet — the stale set row remains, but it is bound to
// the old envelope. The installer reads the same owner as
// unactivated (bound gate); the store must agree, so Issue and
// Reissue proceed and unactivatedOwner finds the owner. Rebinding
// the set to the new envelope flips the owner back to activated.
func TestActivationBindingIgnoresStaleRecoverySet(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.activateOwner(t)
	ctx := context.Background()
	// Control: bound set → activated.
	if _, err := f.store.Issue(ctx); !errors.Is(err, ErrBootstrapSecretDenied) {
		t.Fatalf("Issue with bound set error=%v, want ErrBootstrapSecretDenied", err)
	}
	// Re-enroll: the same row, a fresh envelope, still active. The
	// recovery set still holds the OLD envelope's hash.
	newEnvelope := "v1:CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	if _, err := f.db.Exec(`UPDATE mfa_totp_enrollments SET secret_envelope=? WHERE identity_id='user-a'`, newEnvelope); err != nil {
		t.Fatal(err)
	}
	// The stale set no longer counts: Issue proceeds, Reissue
	// proceeds, and unactivatedOwner finds this owner.
	if _, err := f.store.Issue(ctx); err != nil {
		t.Fatalf("Issue with stale set: %v, want success (owner not activated)", err)
	}
	if _, err := f.store.Reissue(ctx); err != nil {
		t.Fatalf("Reissue with stale set: %v, want success", err)
	}
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tenantID, identityID, found, err := unactivatedOwner(ctx, conn)
	// Close the dedicated connection before touching the pool again:
	// the panel database allows one open connection, so holding it
	// while the pool is needed would block forever.
	conn.Close()
	if err != nil || !found || tenantID != "tenant-a" || identityID != "user-a" {
		t.Fatalf("unactivatedOwner with stale set: tenant=%q identity=%q found=%v err=%v, want tenant-a/user-a found", tenantID, identityID, found, err)
	}
	// Rebind the set to the new envelope: the owner is activated again.
	newHash := sha256.Sum256([]byte(newEnvelope))
	if _, err := f.db.Exec(`UPDATE mfa_recovery_sets SET enrollment_sha256=? WHERE tenant_id='tenant-a' AND identity_id='user-a'`, newHash[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Issue(ctx); !errors.Is(err, ErrBootstrapSecretDenied) {
		t.Fatalf("Issue after rebind error=%v, want ErrBootstrapSecretDenied", err)
	}
}

func TestBootstrapIssueSupersedesLiveSecret(t *testing.T) {
	f := newSecretStoreFixture(t)
	first, err := f.store.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.store.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("re-issue returned the same secret")
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live secrets=%d err=%v, want 1", live, err)
	}
	// The first secret's hash is gone (superseded, not merely expired).
	hash, valid := secretHash(first)
	if !valid {
		t.Fatal("first secret not canonical")
	}
	var gone int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE secret_sha256=?", hash).Scan(&gone); err != nil || gone != 0 {
		t.Fatalf("superseded secret rows=%d err=%v, want 0", gone, err)
	}
}

func TestTotalLossIssueRefusesEmptyDB(t *testing.T) {
	f := newSecretStoreFixture(t)
	if _, err := f.store.IssueTotalLoss(context.Background()); !errors.Is(err, ErrTotalLossNoActivatedOwner) {
		t.Fatalf("IssueTotalLoss on empty DB error=%v, want ErrTotalLossNoActivatedOwner", err)
	}
}

func TestTotalLossIssueRefusesUnactivatedOwner(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.insertUnactivatedOwner(t)
	if _, err := f.store.IssueTotalLoss(context.Background()); !errors.Is(err, ErrTotalLossNoActivatedOwner) {
		t.Fatalf("IssueTotalLoss with unactivated owner error=%v, want ErrTotalLossNoActivatedOwner", err)
	}
}

func TestTotalLossIssueAllowsActivatedOwner(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.activateOwner(t)
	secret, err := f.store.IssueTotalLoss(context.Background())
	if err != nil {
		t.Fatalf("IssueTotalLoss with activated owner: %v", err)
	}
	if len(secret) != 64 {
		t.Fatalf("total-loss secret length=%d, want 64 hex chars", len(secret))
	}
	var purpose string
	if err := f.db.QueryRow("SELECT purpose FROM bootstrap_secrets WHERE secret_sha256=?", mustHash(t, secret)).Scan(&purpose); err != nil || purpose != "total-loss" {
		t.Fatalf("total-loss secret purpose=%q err=%v, want total-loss", purpose, err)
	}
	// The issue is audited (hash only, never the value) in the same
	// transaction as the issue.
	var auditSubject string
	if err := f.db.QueryRow("SELECT subject_id FROM audit_events WHERE action='auth.total_loss_secret_issued'").Scan(&auditSubject); err != nil {
		t.Fatalf("total-loss issue audit row: %v", err)
	}
	wantHash := sha256.Sum256(mustHex(t, secret))
	if auditSubject != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("total-loss issue audit subject=%q, want the secret hash hex", auditSubject)
	}
	if strings.Contains(auditSubject, secret) {
		t.Fatal("total-loss issue audit leaks the secret value")
	}
}

// TestTotalLossIssueAllowsRevokedEnrollment is the idempotent re-run
// case: half A revokes the enrollment, so the was-activated predicate
// must ignore enrollment status — a re-run over a revoked enrollment
// still issues a fresh secret.
func TestTotalLossIssueAllowsRevokedEnrollment(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.activateOwner(t)
	if _, err := f.db.Exec("UPDATE mfa_totp_enrollments SET status='revoked',revoked_at='2026-12-04T06:30:00Z' WHERE identity_id='user-a'"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.IssueTotalLoss(context.Background()); err != nil {
		t.Fatalf("IssueTotalLoss with revoked enrollment: %v", err)
	}
}

func TestTotalLossIssueSupersedesLiveTotalLossSecret(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.activateOwner(t)
	first, err := f.store.IssueTotalLoss(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.store.IssueTotalLoss(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("re-issue returned the same secret")
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL AND purpose='total-loss'").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live total-loss secrets=%d err=%v, want 1", live, err)
	}
	var gone int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE secret_sha256=?", mustHash(t, first)).Scan(&gone); err != nil || gone != 0 {
		t.Fatalf("superseded total-loss secret rows=%d err=%v, want 0", gone, err)
	}
}

// TestTotalLossIssueDoesNotSupersedeFirstLoginSecret proves the
// supersede rule is purpose-scoped: a total-loss issue leaves a live
// first-login secret alone, and vice versa.
func TestTotalLossIssueDoesNotSupersedeFirstLoginSecret(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.insertUnactivatedOwner(t)
	firstLogin, err := f.store.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Activate the owner out of band (enrollment + recovery set bound
	// to that enrollment's envelope).
	if _, err := f.db.Exec(`INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at)
		VALUES('user-a','v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA','active','2026-12-04T06:00:00Z','2026-12-04T06:00:00Z');
		INSERT INTO mfa_recovery_sets(tenant_id,identity_id,enrollment_sha256,window_started_unix)
		VALUES('tenant-a','user-a',?,0)`, enrollmentHash("v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.IssueTotalLoss(context.Background()); err != nil {
		t.Fatalf("IssueTotalLoss after activation: %v", err)
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL").Scan(&live); err != nil || live != 2 {
		t.Fatalf("live secrets=%d err=%v, want 2 (one per purpose)", live, err)
	}
	var firstLoginLive int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE secret_sha256=? AND consumed_at IS NULL", mustHash(t, firstLogin)).Scan(&firstLoginLive); err != nil || firstLoginLive != 1 {
		t.Fatalf("first-login secret live=%d err=%v, want 1", firstLoginLive, err)
	}
}

func TestTotalLossIssueRefusesAmbiguousOwners(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.activateOwner(t)
	// A second activated owner (separate Exec calls: the driver binds
	// parameters per statement, so multi-statement Exec with more
	// than one placeholder mis-binds them).
	if _, err := f.db.Exec(`INSERT INTO identities(id,username,password_phc) VALUES('user-b','bob',?);
		INSERT INTO memberships(tenant_id,identity_id,role) VALUES('tenant-a','user-b','owner')`,
		admissionTestPHC); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at)
		VALUES('user-b','v1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB','active','2026-12-04T06:00:00Z','2026-12-04T06:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO mfa_recovery_sets(tenant_id,identity_id,enrollment_sha256,window_started_unix)
		VALUES('tenant-a','user-b',?,0)`, enrollmentHash("v1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")); err != nil {
		t.Fatal(err)
	}
	_, err := f.store.IssueTotalLoss(context.Background())
	if err == nil || errors.Is(err, ErrTotalLossNoActivatedOwner) {
		t.Fatalf("IssueTotalLoss with two activated owners error=%v, want the ambiguity error", err)
	}
}

func TestBootstrapReissueRefusesEmptyDB(t *testing.T) {
	f := newSecretStoreFixture(t)
	if _, err := f.store.Reissue(context.Background()); !errors.Is(err, ErrBootstrapNoUnactivatedOwner) {
		t.Fatalf("Reissue on empty DB error=%v, want ErrBootstrapNoUnactivatedOwner", err)
	}
}

func TestBootstrapReissueAllowsUnactivatedOwner(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.insertUnactivatedOwner(t)
	// A live secret from the installer exists; the re-issue supersedes it.
	first, err := f.store.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.store.Reissue(context.Background())
	if err != nil {
		t.Fatalf("Reissue with unactivated owner: %v", err)
	}
	if first == second {
		t.Fatal("re-issue returned the same secret")
	}
	var live int
	if err := f.db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live secrets=%d err=%v, want 1", live, err)
	}
	// The re-issue is audited (hash only, never the value) in the same
	// transaction as the issue.
	var auditSubject string
	if err := f.db.QueryRow("SELECT subject_id FROM audit_events WHERE action='auth.bootstrap_secret_reissued'").Scan(&auditSubject); err != nil {
		t.Fatalf("re-issue audit row: %v", err)
	}
	wantHash := sha256.Sum256(mustHex(t, second))
	if auditSubject != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("re-issue audit subject=%q, want the secret hash hex", auditSubject)
	}
	if strings.Contains(auditSubject, second) {
		t.Fatal("re-issue audit leaks the secret value")
	}
}

func TestBootstrapReissueRefusesActivatedOwner(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.activateOwner(t)
	if _, err := f.store.Reissue(context.Background()); !errors.Is(err, ErrBootstrapOwnerActivated) {
		t.Fatalf("Reissue with activated owner error=%v, want ErrBootstrapOwnerActivated", err)
	}
}

func TestBootstrapReissueRefusesAmbiguousOwners(t *testing.T) {
	f := newSecretStoreFixture(t)
	f.insertUnactivatedOwner(t)
	if _, err := f.db.Exec(`INSERT INTO identities(id,username,password_phc) VALUES('user-b','bob',?);
		INSERT INTO memberships(tenant_id,identity_id,role) VALUES('tenant-a','user-b','owner')`,
		admissionTestPHC); err != nil {
		t.Fatal(err)
	}
	_, err := f.store.Reissue(context.Background())
	if err == nil || errors.Is(err, ErrBootstrapNoUnactivatedOwner) || errors.Is(err, ErrBootstrapOwnerActivated) {
		t.Fatalf("Reissue with two unactivated owners error=%v, want the ambiguity error", err)
	}
}
