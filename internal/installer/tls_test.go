package installer

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/parmtech/tong-panel/internal/database"
)

func TestGenerateSelfSignedCert(t *testing.T) {
	certPEM, keyPEM, err := GenerateSelfSignedCert("panel.example.com", 90)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("cert PEM not decodable")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	if len(cert.DNSNames) != 1 || cert.DNSNames[0] != "panel.example.com" {
		t.Fatalf("cert DNSNames = %v, want [panel.example.com]", cert.DNSNames)
	}
	if time.Until(cert.NotAfter) < 89*24*time.Hour || time.Until(cert.NotAfter) > 91*24*time.Hour {
		t.Fatalf("cert validity = %v, want ~90 days", time.Until(cert.NotAfter))
	}
	kblock, _ := pem.Decode(keyPEM)
	if kblock == nil {
		t.Fatalf("key PEM not decodable")
	}
	if _, err := x509.ParseECPrivateKey(kblock.Bytes); err != nil {
		t.Fatalf("parse key: %v", err)
	}
	// WriteTLSFiles: key 0600, cert 0644, dir 0700.
	root := t.TempDir()
	certPath, keyPath, err := WriteTLSFiles(root, certPEM, keyPEM)
	if err != nil {
		t.Fatalf("WriteTLSFiles: %v", err)
	}
	fi, err := os.Stat(keyPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("TLS key mode = %v, want 0600 (err %v)", fi.Mode().Perm(), err)
	}
	fi, err = os.Stat(certPath)
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("TLS cert mode = %v, want 0644 (err %v)", fi.Mode().Perm(), err)
	}
}

func TestBootstrapSecretEntropy(t *testing.T) {
	// ≥128 bits from a CSPRNG (TP3 round-4 observation O1): 32 bytes hex.
	secret, hash, err := GenerateBootstrapSecret()
	if err != nil {
		t.Fatalf("GenerateBootstrapSecret: %v", err)
	}
	if len(secret) != 64 {
		t.Fatalf("bootstrap secret hex length = %d, want 64 (256 bits)", len(secret))
	}
	if len(hash) != 64 {
		t.Fatalf("bootstrap secret hash length = %d, want 64", len(hash))
	}
	other, _, err := GenerateBootstrapSecret()
	if err != nil || other == secret {
		t.Fatalf("bootstrap secrets must be unique")
	}
	// The hash is the SHA-256 of the secret's RAW bytes (the value TP6's
	// setup flow verifies) — not of the hex string. Decode the hex and
	// hash the bytes; the two differ, and the wrong one would fail
	// verification at first login.
	raw, err := hex.DecodeString(secret)
	if err != nil || len(raw) != 32 {
		t.Fatalf("secret must be 32 raw bytes as hex: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != hash {
		t.Fatalf("secret hash = %q, want sha256(raw bytes) %q", hash, got)
	}
}

func TestBootstrapLifetimeIs30Minutes(t *testing.T) {
	// TP2 round 10, T5: the bootstrap secret's lifetime is the decided
	// 30 minutes (Decision 1), not the 1 hour the installer first shipped.
	if BootstrapLifetime != 30*time.Minute {
		t.Fatalf("BootstrapLifetime = %v, want 30m", BootstrapLifetime)
	}
}

func TestBootstrapAdmin(t *testing.T) {
	root := t.TempDir()
	secret, handoff, reissued, err := BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now())
	if err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	if reissued {
		t.Fatalf("first bootstrap must issue, not re-issue")
	}
	if len(secret) != 64 {
		t.Fatalf("bootstrap secret length = %d, want 64", len(secret))
	}
	// The secret value is never in the handoff file or the journal.
	data, err := os.ReadFile(filepath.Join(root, BootstrapFile))
	if err != nil {
		t.Fatalf("read handoff: %v", err)
	}
	if len(data) == 0 || strings.Contains(string(data), secret) {
		t.Fatalf("handoff file must not contain the secret value")
	}
	if handoff.Username != "admin" || handoff.SecretSHA256 == "" {
		t.Fatalf("handoff: %+v", handoff)
	}
	// The handoff hash is the SHA-256 of the secret's raw bytes (the
	// value TP6's setup flow verifies) — not of the hex string.
	if got := bootstrapSecretHash(secret); got != handoff.SecretSHA256 {
		t.Fatalf("handoff hash %q != sha256(raw secret) %q", handoff.SecretSHA256, got)
	}
	if !handoff.ExpiresAt.After(handoff.CreatedAt) {
		t.Fatalf("handoff expiry must be after creation")
	}
	// The handoff expires 30 minutes after creation (Decision 1).
	if got := handoff.ExpiresAt.Sub(handoff.CreatedAt); got != 30*time.Minute {
		t.Fatalf("handoff lifetime = %v, want 30m", got)
	}
	// The panel database exists, is 0600, and has the owner in it.
	// (The TestMain fake maps the panel user to root, so the Stage 6
	// chown is a no-op here and the DB is still owned by the installer.)
	if err := VerifyPanelDBFile(filepath.Join(root, PanelDBPath), os.Geteuid()); err != nil {
		t.Fatalf("VerifyPanelDBFile: %v", err)
	}
	// A second bootstrap on the same (now populated) database RE-ISSUES
	// (TP2 round-12 F3): the owner is unactivated, so a fresh secret is
	// issued, the stale handoff is overwritten, and nothing about the
	// owner changes. It must NOT fail on the non-empty database.
	secret2, handoff2, reissued2, err := BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now())
	if err != nil {
		t.Fatalf("second bootstrap (re-issue) must succeed: %v", err)
	}
	if !reissued2 {
		t.Fatalf("second bootstrap on an unactivated owner must re-issue")
	}
	if secret2 == secret {
		t.Fatalf("re-issue must produce a fresh secret")
	}
	if handoff2.SecretSHA256 == handoff.SecretSHA256 {
		t.Fatalf("re-issue must overwrite the handoff with the fresh hash")
	}
	if got := bootstrapSecretHash(secret2); got != handoff2.SecretSHA256 {
		t.Fatalf("re-issued handoff hash %q != sha256(raw secret) %q", handoff2.SecretSHA256, got)
	}
	// Still exactly one owner, and it is the same one (re-issue never
	// creates a second owner).
	if got := countOwners(t, root); got != 1 {
		t.Fatalf("owner count after re-issue = %d, want 1", got)
	}
}

func TestBootstrapAdminChownsToPanelUser(t *testing.T) {
	// TP2 round 10, Q2/Q3: Stage 6 chowns the DB and the handoff to the
	// panel service user so the daemon can read them. Chown needs
	// privilege; if this environment cannot do it, skip, don't fake it.
	if os.Geteuid() != 0 {
		t.Skip("chown test needs root")
	}
	orig := lookupPanelUser
	lookupPanelUser = func(string) (*user.User, error) {
		return &user.User{Uid: "12345", Gid: "12345", Username: PanelServiceUser}, nil
	}
	t.Cleanup(func() { lookupPanelUser = orig })
	root := t.TempDir()
	if _, _, _, err := BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now()); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	for _, p := range []string{PanelDBPath, BootstrapFile} {
		fi, err := os.Stat(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("ownership cannot be verified on this platform")
		}
		if int(st.Uid) != 12345 {
			t.Fatalf("%s owned by uid %d, want 12345", p, st.Uid)
		}
	}
}

func TestBootstrapAdminFailsWithoutServiceUser(t *testing.T) {
	// TP2 round 10, Q2: a missing service user is a packaging failure —
	// Stage 6 fails closed with a named error BEFORE creating any file.
	orig := lookupPanelUser
	lookupPanelUser = func(string) (*user.User, error) {
		return nil, errors.New("user: unknown user tong-panel")
	}
	t.Cleanup(func() { lookupPanelUser = orig })
	root := t.TempDir()
	_, _, _, err := BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now())
	if err == nil {
		t.Fatalf("bootstrap without the service user must fail")
	}
	if !strings.Contains(err.Error(), "service user tong-panel does not exist") {
		t.Fatalf("missing-user error must name the service user: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, PanelDBPath)); !os.IsNotExist(err) {
		t.Fatalf("the failed bootstrap must not have created the database")
	}
}

// countOwners opens the panel database and counts owner-role memberships.
func countOwners(t *testing.T, root string) int {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(root, PanelDBPath))
	if err != nil {
		t.Fatalf("open panel database: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM memberships WHERE role='owner'").Scan(&n); err != nil {
		t.Fatalf("count owners: %v", err)
	}
	return n
}

// activateOwner turns the installer-created password-only owner into an
// ACTIVATED owner (TP2 round-12 F4: password verifier + confirmed active
// enrollment + recovery set) by inserting the enrollment and recovery-set
// rows directly. The setup flow is the production path for this; the test
// builds the state to prove the F3 gate refuses it. The recovery set is
// inserted with the REAL envelope hash (TP2 round 24, Comment B): the
// gate binds the set to the active enrollment via enrollment_sha256 =
// SHA-256(secret_envelope), so a dummy hash would pass only because the
// binding was unchecked — the helper must prove the binding, not the
// dummy.
func activateOwner(t *testing.T, root string) {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(root, PanelDBPath))
	if err != nil {
		t.Fatalf("open panel database: %v", err)
	}
	defer db.Close()
	var tenantID, identityID string
	if err := db.QueryRowContext(context.Background(),
		"SELECT tenant_id, identity_id FROM memberships WHERE role='owner' LIMIT 1").Scan(&tenantID, &identityID); err != nil {
		t.Fatalf("find owner membership: %v", err)
	}
	envelope := "v1:0123456789012345678901234567890123456789"
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO mfa_totp_enrollments(identity_id, secret_envelope, status, pending_expires_at, activated_at)
		 VALUES(?, ?, 'active', '2999-01-01T00:00:00Z', '2026-12-04T00:00:00Z')`,
		identityID, envelope); err != nil {
		t.Fatalf("insert active enrollment: %v", err)
	}
	hash := sha256.Sum256([]byte(envelope))
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO mfa_recovery_sets(tenant_id, identity_id, enrollment_sha256, window_started_unix)
		 VALUES(?, ?, ?, 0)`,
		tenantID, identityID, hash[:]); err != nil {
		t.Fatalf("insert recovery set: %v", err)
	}
}

// fakeSecretStore is a scripted bootstrapSecretStore: it records which of
// Issue/Reissue Stage 6 called and returns a fixed secret, so the call
// site (not the generation) is what the test proves.
type fakeSecretStore struct {
	issueCalls   int
	reissueCalls int
	secret       string
}

func (f *fakeSecretStore) Issue(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.issueCalls++
	return f.secret, nil
}

func (f *fakeSecretStore) Reissue(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.reissueCalls++
	return f.secret, nil
}

func TestBootstrapAdminCallsStoreIssueThenReissue(t *testing.T) {
	// The Stage 6 call site (TP2 round-12 F3 / round-15 D-J): a fresh
	// install calls Issue; a second bootstrap against the unactivated
	// owner calls Reissue — never BootstrapOwner again.
	fake := &fakeSecretStore{secret: strings.Repeat("a", 64)}
	orig := newBootstrapSecretStore
	newBootstrapSecretStore = func(*sql.DB) (bootstrapSecretStore, error) { return fake, nil }
	t.Cleanup(func() { newBootstrapSecretStore = orig })
	root := t.TempDir()
	secret, handoff, reissued, err := BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now())
	if err != nil {
		t.Fatalf("first BootstrapAdmin: %v", err)
	}
	if reissued || fake.issueCalls != 1 || fake.reissueCalls != 0 {
		t.Fatalf("fresh install must call Issue once: issue=%d reissue=%d reissued=%v", fake.issueCalls, fake.reissueCalls, reissued)
	}
	if secret != fake.secret || handoff.SecretSHA256 != bootstrapSecretHash(fake.secret) {
		t.Fatalf("handoff must carry the issued secret's hash: %+v", handoff)
	}
	secret2, _, reissued2, err := BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now())
	if err != nil {
		t.Fatalf("second BootstrapAdmin (re-issue): %v", err)
	}
	if !reissued2 || fake.issueCalls != 1 || fake.reissueCalls != 1 {
		t.Fatalf("unactivated owner must call Reissue once: issue=%d reissue=%d reissued=%v", fake.issueCalls, fake.reissueCalls, reissued2)
	}
	if secret2 != fake.secret {
		t.Fatalf("re-issue must return the store's secret")
	}
}

func TestBootstrapAdminRefusesActivatedOwner(t *testing.T) {
	// F3 two-sided gate: once an owner has COMPLETED setup, re-issue is
	// refused with a named error — recovery goes through the MFA-reset
	// flow, never re-issue. The refusal must not touch the handoff.
	root := t.TempDir()
	_, handoff, _, err := BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now())
	if err != nil {
		t.Fatalf("first BootstrapAdmin: %v", err)
	}
	activateOwner(t, root)
	_, _, _, err = BootstrapAdmin(context.Background(), root, "admin", "Default", time.Now())
	if err == nil {
		t.Fatalf("bootstrap against an activated owner must fail")
	}
	if !errors.Is(err, ErrBootstrapOwnerActivated) {
		t.Fatalf("refusal must be ErrBootstrapOwnerActivated: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, BootstrapFile))
	if err != nil {
		t.Fatalf("read handoff: %v", err)
	}
	var filed BootstrapHandoff
	if err := json.Unmarshal(data, &filed); err != nil {
		t.Fatalf("handoff unreadable: %v", err)
	}
	if filed.SecretSHA256 != handoff.SecretSHA256 {
		t.Fatalf("refused bootstrap must not overwrite the handoff")
	}
	if got := countOwners(t, root); got != 1 {
		t.Fatalf("owner count after refusal = %d, want 1", got)
	}
}

func TestOwnerSetupState(t *testing.T) {
	// The F3/D-J gate, at the helper level: empty → unactivated →
	// activated as the database gains the owner and then the F4 facts.
	ctx := context.Background()
	root := t.TempDir()
	dbPath := filepath.Join(root, PanelDBPath)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open empty database: %v", err)
	}
	state, err := ownerSetupState(ctx, db)
	db.Close()
	if err != nil || state != ownerStateEmpty {
		t.Fatalf("empty database state = %v (%v), want empty", state, err)
	}
	if _, _, _, err := BootstrapAdmin(ctx, root, "admin", "Default", time.Now()); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	db, err = database.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	state, err = ownerSetupState(ctx, db)
	db.Close()
	if err != nil || state != ownerStateUnactivated {
		t.Fatalf("password-only owner state = %v (%v), want unactivated", state, err)
	}
	activateOwner(t, root)
	db, err = database.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	state, err = ownerSetupState(ctx, db)
	db.Close()
	if err != nil || state != ownerStateActivated {
		t.Fatalf("activated owner state = %v (%v), want activated", state, err)
	}
}

// TestOwnerSetupStateStaleSetNotActivated proves the decided binding
// (TP2 round 24, Comment B): the recovery set must be bound to the
// ACTIVE enrollment via enrollment_sha256. A stale set row — issued for
// an enrollment that is no longer the active one — must NOT make the
// owner read as activated, even though a set row for the identity
// exists. The old gate (join on tenant_id + identity_id only) would
// have read this state as activated; the new gate must not.
func TestOwnerSetupStateStaleSetNotActivated(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, _, _, err := BootstrapAdmin(ctx, root, "admin", "Default", time.Now()); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	dbPath := filepath.Join(root, PanelDBPath)
	db, err := database.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	var tenantID, identityID string
	if err := db.QueryRowContext(ctx,
		"SELECT tenant_id, identity_id FROM memberships WHERE role='owner' LIMIT 1").Scan(&tenantID, &identityID); err != nil {
		db.Close()
		t.Fatalf("find owner membership: %v", err)
	}
	// The ACTIVE enrollment (envelope E2) and a recovery set bound to a
	// DIFFERENT envelope (E1 — the revoked enrollment's envelope, whose
	// enrollment row no longer exists). The set is stale: it was issued
	// for E1, not for the active E2.
	activeEnvelope := "v1:2222222222222222222222222222222222222222"
	staleEnvelope := "v1:1111111111111111111111111111111111111111"
	if _, err := db.ExecContext(ctx,
		`INSERT INTO mfa_totp_enrollments(identity_id, secret_envelope, status, pending_expires_at, activated_at)
		 VALUES(?, ?, 'active', '2999-01-01T00:00:00Z', '2026-12-04T00:00:00Z')`,
		identityID, activeEnvelope); err != nil {
		db.Close()
		t.Fatalf("insert active enrollment: %v", err)
	}
	staleHash := sha256.Sum256([]byte(staleEnvelope))
	if _, err := db.ExecContext(ctx,
		`INSERT INTO mfa_recovery_sets(tenant_id, identity_id, enrollment_sha256, window_started_unix)
		 VALUES(?, ?, ?, 0)`,
		tenantID, identityID, staleHash[:]); err != nil {
		db.Close()
		t.Fatalf("insert stale recovery set: %v", err)
	}
	state, err := ownerSetupState(ctx, db)
	if err != nil || state != ownerStateUnactivated {
		db.Close()
		t.Fatalf("active enrollment + stale set state = %v (%v), want unactivated", state, err)
	}
	// The literal case from the decision: the enrollment the set
	// belonged to is gone (revoked and removed) and the stale set row
	// still exists for it. Still unactivated. (The 'revoked' status
	// itself arrives with TP6's migration 0016, schema v16 — on this
	// branch, schema v14, the enrollment table only allows
	// pending/active, so deletion is the faithful equivalent of the
	// revoked enrollment's row no longer being the active one.)
	if _, err := db.ExecContext(ctx,
		"DELETE FROM mfa_totp_enrollments WHERE identity_id=?", identityID); err != nil {
		db.Close()
		t.Fatalf("delete enrollment: %v", err)
	}
	state, err = ownerSetupState(ctx, db)
	if err != nil || state != ownerStateUnactivated {
		db.Close()
		t.Fatalf("deleted enrollment + stale set state = %v (%v), want unactivated", state, err)
	}
	// Round trip: re-create the enrollment as active and replace the
	// stale set with one bound to the active envelope — now the owner
	// IS activated. This proves the gate reads the binding, not just
	// the presence of any set row.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO mfa_totp_enrollments(identity_id, secret_envelope, status, pending_expires_at, activated_at)
		 VALUES(?, ?, 'active', '2999-01-01T00:00:00Z', '2026-12-04T00:00:00Z')`,
		identityID, activeEnvelope); err != nil {
		db.Close()
		t.Fatalf("re-create enrollment: %v", err)
	}
	activeHash := sha256.Sum256([]byte(activeEnvelope))
	if _, err := db.ExecContext(ctx,
		"UPDATE mfa_recovery_sets SET enrollment_sha256=? WHERE tenant_id=? AND identity_id=?",
		activeHash[:], tenantID, identityID); err != nil {
		db.Close()
		t.Fatalf("re-bind recovery set: %v", err)
	}
	state, err = ownerSetupState(ctx, db)
	db.Close()
	if err != nil || state != ownerStateActivated {
		t.Fatalf("active enrollment + bound set state = %v (%v), want activated", state, err)
	}
}

func TestCheckPanelHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	if err := CheckPanelHTTP(context.Background(), srv.URL+"/healthz"); err != nil {
		t.Fatalf("CheckPanelHTTP against a live /healthz: %v", err)
	}
	if err := CheckPanelHTTP(context.Background(), srv.URL+"/missing"); err == nil {
		t.Fatalf("CheckPanelHTTP must fail on a non-200 response")
	}
}

func TestCheckPanelReadyz(t *testing.T) {
	// TP2 round 10, Q4: /readyz is the readiness assertion, distinct
	// from the /healthz liveness probe — a server that answers /healthz
	// but not /readyz is not ready.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/readyz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	if err := CheckPanelReadyz(context.Background(), srv.URL+"/readyz"); err != nil {
		t.Fatalf("CheckPanelReadyz against a live /readyz: %v", err)
	}
	if err := CheckPanelReadyz(context.Background(), srv.URL+"/missing"); err == nil {
		t.Fatalf("CheckPanelReadyz must fail on a non-200 response")
	}
	// Liveness is not readiness: a server that answers /healthz but has
	// no /readyz fails the readiness probe while the liveness probe passes.
	if err := CheckPanelHTTP(context.Background(), srv.URL+"/healthz"); err != nil {
		t.Fatalf("CheckPanelHTTP against a live /healthz: %v", err)
	}
	noReadyz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer noReadyz.Close()
	if err := CheckPanelHTTP(context.Background(), noReadyz.URL+"/healthz"); err != nil {
		t.Fatalf("liveness probe must pass on a /healthz-only server: %v", err)
	}
	if err := CheckPanelReadyz(context.Background(), noReadyz.URL+"/readyz"); err == nil {
		t.Fatalf("readiness probe must fail on a server with no /readyz")
	}
	// A server that answers /readyz with 503 (not ready) fails.
	unready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unready.Close()
	if err := CheckPanelReadyz(context.Background(), unready.URL+"/readyz"); err == nil {
		t.Fatalf("CheckPanelReadyz must fail on a 503 response")
	}
}

func TestCheckPanelHTTPS(t *testing.T) {
	root := t.TempDir()
	certPEM, keyPEM, err := GenerateSelfSignedCert("localhost", 90)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath, err := WriteTLSFiles(root, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	// Serve /healthz over TLS with the panel's own certificate.
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.ServeTLS(ln, certPath, keyPath) }()
	defer srv.Close()
	url := "https://" + ln.Addr().String() + "/healthz"
	if err := CheckPanelHTTPS(context.Background(), url, "localhost", certPath); err != nil {
		t.Fatalf("CheckPanelHTTPS against the panel cert: %v", err)
	}
	// Wrong hostname must fail the match.
	if err := CheckPanelHTTPS(context.Background(), url, "panel.example.com", certPath); err == nil {
		t.Fatalf("CheckPanelHTTPS must fail on hostname mismatch")
	}
}

func TestCheckPanelDB(t *testing.T) {
	ctx := context.Background()
	// A real panel DB (via BootstrapAdmin) passes.
	root := t.TempDir()
	if _, _, _, err := BootstrapAdmin(ctx, root, "admin", "Default", time.Now()); err != nil {
		t.Fatalf("BootstrapAdmin: %v", err)
	}
	if got := CheckPanelDB(root); got.Status != "pass" {
		t.Fatalf("CheckPanelDB on a valid panel DB: %+v", got)
	}
	// Missing DB fails.
	if got := CheckPanelDB(t.TempDir()); got.Status != "fail" {
		t.Fatalf("missing panel DB must fail: %+v", got)
	}
	// A non-database file fails.
	bad := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bad, "var/lib/tong-panel"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, PanelDBPath), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CheckPanelDB(bad); got.Status != "fail" {
		t.Fatalf("garbage panel DB must fail: %+v", got)
	}
	// Wrong schema version fails: open the valid DB and roll its
	// user_version back.
	dbPath := filepath.Join(root, PanelDBPath)
	db, err := database.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := CheckPanelDB(root); got.Status != "fail" || !strings.Contains(got.Detail, "schema version 1") {
		t.Fatalf("wrong schema version must fail with the version named: %+v", got)
	}
}

func TestCheckFileModes(t *testing.T) {
	root := t.TempDir()
	// The TLS key is NOT in the file-modes manifest (round 14): it is
	// the effective key, checked separately by CheckTLSKeyFile.
	for _, p := range []string{PanelDBPath, JournalPath, BootstrapFile} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := CheckFileModes(root); got.Status != "pass" {
		t.Fatalf("CheckFileModes: %+v", got)
	}
	// A world-writable panel file fails.
	if err := os.Chmod(filepath.Join(root, PanelDBPath), 0o666); err != nil {
		t.Fatal(err)
	}
	if got := CheckFileModes(root); got.Status != "fail" {
		t.Fatalf("world-writable DB must fail: %+v", got)
	}
	// A group-readable secret fails too: the check is exact 0600, not
	// merely "not group/world writable" (self-audit S7).
	if err := os.Chmod(filepath.Join(root, PanelDBPath), 0o640); err != nil {
		t.Fatal(err)
	}
	if got := CheckFileModes(root); got.Status != "fail" {
		t.Fatalf("0640 DB must fail the exact-mode check: %+v", got)
	}
	if err := os.Chmod(filepath.Join(root, PanelDBPath), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CheckFileModes(root); got.Status != "pass" {
		t.Fatalf("restored 0600 DB must pass again: %+v", got)
	}
	// A panel-owned file (the DB) owned by another user fails too.
	dbPath := filepath.Join(root, PanelDBPath)
	if err := os.Chown(dbPath, 65534, 65534); err != nil {
		t.Fatalf("chown panel DB for the sub-case: %v", err)
	}
	if got := CheckFileModes(root); got.Status != "fail" {
		t.Fatalf("panel DB owned by another user must fail: %+v", got)
	}
}

func TestCheckTLSKeyFile(t *testing.T) {
	root := t.TempDir()
	keyPath := filepath.Join(root, "privkey.pem")
	if err := os.WriteFile(keyPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Lab mode (installer-owned key): 0600 + installing-user ownership.
	if got := CheckTLSKeyFile(keyPath, true); got.Status != "pass" {
		t.Fatalf("lab key 0600 owned by the installing user must pass: %+v", got)
	}
	// A group-readable key fails the exact-mode check.
	if err := os.Chmod(keyPath, 0o640); err != nil {
		t.Fatal(err)
	}
	if got := CheckTLSKeyFile(keyPath, true); got.Status != "fail" {
		t.Fatalf("0640 key must fail: %+v", got)
	}
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	// Production mode (operator-held key): mode only, ownership is
	// the operator's business and is not asserted.
	if got := CheckTLSKeyFile(keyPath, false); got.Status != "pass" {
		t.Fatalf("production key 0600 must pass without an ownership check: %+v", got)
	}
	// Ownership is asserted in lab mode only: a key owned by another
	// user fails with checkOwner=true and passes with checkOwner=false.
	// Chown needs privilege; if this environment cannot do it, the
	// sub-case is skipped, not faked.
	if err := os.Chown(keyPath, 65534, 65534); err != nil {
		t.Logf("ownership sub-case skipped (cannot chown here): %v", err)
		return
	}
	if got := CheckTLSKeyFile(keyPath, true); got.Status != "fail" {
		t.Fatalf("lab key owned by another user must fail: %+v", got)
	}
	if got := CheckTLSKeyFile(keyPath, false); got.Status != "pass" {
		t.Fatalf("production key owned by another user must pass (mode only): %+v", got)
	}
	// A missing key fails in both modes.
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if got := CheckTLSKeyFile(keyPath, true); got.Status != "fail" {
		t.Fatalf("missing key must fail: %+v", got)
	}
	if got := CheckTLSKeyFile(keyPath, false); got.Status != "fail" {
		t.Fatalf("missing key must fail in production mode too: %+v", got)
	}
}

// testCA builds a test certificate authority (self-signed CA) plus a
// leaf certificate signed by it for the given hostname, and returns the
// leaf PEM (with and without the CA appended as the intermediate
// chain), the leaf key PEM, and a CertPool trusting the test CA. The
// CA is a TEST CA only — it never leaves the test.
func testCA(t *testing.T, hostname string, notAfter time.Time) (leafOnly, fullchain, leafKeyPEM []byte, roots *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Tong Panel CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	fullchainPEM := append(append([]byte{}, leafPEM...), caPEM...)
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	roots = x509.NewCertPool()
	roots.AddCert(caCert)
	return leafPEM, fullchainPEM, leafKeyPEM, roots
}

func TestVerifyOperatorCert(t *testing.T) {
	hostname := "panel.example.com"
	leafOnly, fullchain, leafKey, roots := testCA(t, hostname, time.Now().Add(90*24*time.Hour))

	// Full chain supplied: verifies to the test root, chain recorded.
	prov, err := VerifyOperatorCert(fullchain, leafKey, hostname, roots)
	if err != nil {
		t.Fatalf("valid operator certificate with chain must verify: %v", err)
	}
	if !prov.ChainVerified {
		t.Fatalf("chain must be recorded verified: %+v", prov)
	}
	if prov.Mode != "operator" || prov.Subject != hostname || prov.Fingerprint == "" {
		t.Fatalf("provenance must carry mode/subject/fingerprint: %+v", prov)
	}
	if prov.ExpiresAt.IsZero() {
		t.Fatalf("provenance must carry the expiry: %+v", prov)
	}

	// Leaf only (no intermediates supplied): the leaf alone must
	// verify against the supplied root pool (TP2 round 28, Comment B
	// — F3 tightening). The test CA is a root in the pool, so the
	// leaf verifies directly and the chain is recorded verified,
	// with the note recording the direct-pool path.
	prov, err = VerifyOperatorCert(leafOnly, leafKey, hostname, roots)
	if err != nil {
		t.Fatalf("leaf-only operator certificate must verify: %v", err)
	}
	if !prov.ChainVerified {
		t.Fatalf("leaf-only certificate whose issuer is a root in the pool must be recorded verified: %+v", prov)
	}
	if prov.ChainNote == "" {
		t.Fatalf("leaf-only verification must record how the chain was established: %+v", prov)
	}

	// Leaf only from a CA that is NOT in the supplied roots: a
	// private-CA leaf that is merely not-self-signed must no longer
	// pass as "publicly-trusted" (TP2 round 28, Comment B — F3).
	foreignLeaf, _, foreignLeafKey, _ := testCA(t, hostname, time.Now().Add(90*24*time.Hour))
	if _, err := VerifyOperatorCert(foreignLeaf, foreignLeafKey, hostname, roots); err == nil {
		t.Fatalf("leaf-only certificate from an untrusted CA must fail (F3)")
	}

	// A key that does not match the certificate fails.
	_, otherKey, err := GenerateSelfSignedCert(hostname, 90)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyOperatorCert(fullchain, otherKey, hostname, roots); err == nil {
		t.Fatalf("mismatched key must fail")
	}

	// A certificate for another hostname fails.
	if _, err := VerifyOperatorCert(fullchain, leafKey, "other.example.com", roots); err == nil {
		t.Fatalf("certificate for another hostname must fail")
	}

	// An expired certificate fails.
	expiredLeaf, expiredChain, expiredKey, expiredRoots := testCA(t, hostname, time.Now().Add(-time.Hour))
	_ = expiredLeaf
	if _, err := VerifyOperatorCert(expiredChain, expiredKey, hostname, expiredRoots); err == nil {
		t.Fatalf("expired certificate must fail")
	}

	// A self-signed certificate fails the publicly-trusted check —
	// it is not an operator-provided certificate, however valid its
	// hostname and dates are.
	selfCert, selfKey, err := GenerateSelfSignedCert(hostname, 90)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyOperatorCert(selfCert, selfKey, hostname, roots); err == nil {
		t.Fatalf("self-signed certificate must fail (not publicly-trusted)")
	}

	// A chain that does not verify to the supplied roots fails.
	_, foreignChain, foreignKey, _ := testCA(t, hostname, time.Now().Add(90*24*time.Hour))
	if _, err := VerifyOperatorCert(foreignChain, foreignKey, hostname, roots); err == nil {
		t.Fatalf("certificate chaining to an untrusted CA must fail")
	}

	// Garbage does not parse.
	if _, err := VerifyOperatorCert([]byte("not a certificate"), leafKey, hostname, roots); err == nil {
		t.Fatalf("unparseable certificate must fail")
	}
}

func TestCheckOperatorKeyMode(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "privkey.pem")
	if err := os.WriteFile(keyPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckOperatorKeyMode(keyPath); err != nil {
		t.Fatalf("0600 key must pass: %v", err)
	}
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckOperatorKeyMode(keyPath); err == nil {
		t.Fatalf("0644 key must fail Stage 5")
	}
	if err := CheckOperatorKeyMode(filepath.Join(dir, "missing.pem")); err == nil {
		t.Fatalf("missing key must fail")
	}
}
