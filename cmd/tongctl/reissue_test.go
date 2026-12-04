//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
)

// unactivatedOwnerDB builds a panel database with a password-only
// owner (BootstrapOwner) and an issued bootstrap secret, with the
// file created 0600 so the re-issue command's path checks pass.
// Returns the path and the issued secret.
func unactivatedOwnerDB(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	// t.TempDir() itself is group-accessible in this environment, so
	// the database lives in a nested 0700 directory (the same shape
	// the installer / bootstrap-owner create).
	nested := filepath.Join(dir, "panel")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(nested, "panel.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := auth.BootstrapOwner(context.Background(), db, "first_owner", "Initial Tenant", []byte("long bootstrap passphrase")); err != nil {
		t.Fatal(err)
	}
	secrets, err := auth.NewBootstrapSecretStore(db)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := secrets.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return path, secret
}

func TestReissueBootstrapSecretCLISucceedsAndSupersedes(t *testing.T) {
	t.Setenv("TONG_ALLOW_LOCAL_BOOTSTRAP_REISSUE", "yes")
	path, first := unactivatedOwnerDB(t)
	var output bytes.Buffer
	if err := localBootstrapSecretReissue([]string{"--db", path}, &output); err != nil {
		t.Fatalf("re-issue failed: %v", err)
	}
	second := strings.TrimSpace(strings.TrimPrefix(output.String(), "bootstrap secret (show once — present at /setup/first-login within 30 minutes): "))
	if second == "" || second == first {
		t.Fatalf("re-issue output invalid: %q", output.String())
	}
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var live int
	if err := db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live secrets=%d err=%v, want 1", live, err)
	}
	var audits int
	if err := db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.bootstrap_secret_reissued'").Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("re-issue audit rows=%d err=%v, want 1", audits, err)
	}
}

func TestReissueBootstrapSecretCLIRequiresOptIn(t *testing.T) {
	path, _ := unactivatedOwnerDB(t)
	if err := localBootstrapSecretReissue([]string{"--db", path}, &bytes.Buffer{}); err == nil {
		t.Fatal("re-issue accepted without the opt-in variable")
	}
}

func TestReissueBootstrapSecretCLIRefusesMissingAndActivated(t *testing.T) {
	t.Setenv("TONG_ALLOW_LOCAL_BOOTSTRAP_REISSUE", "yes")
	// Missing database: refuse without creating a file.
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.db")
	if err := localBootstrapSecretReissue([]string{"--db", missing}, &bytes.Buffer{}); err == nil {
		t.Fatal("re-issue accepted a missing database")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("re-issue created the missing database file")
	}
	// Activated owner: refuse (the flow is MFA reset / total loss).
	path, _ := unactivatedOwnerDB(t)
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := activateOwnerFixture(context.Background(), db); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	if err := localBootstrapSecretReissue([]string{"--db", path}, &bytes.Buffer{}); err == nil {
		t.Fatal("re-issue accepted an activated owner")
	}
}

// activateOwnerFixture marks the single owner in db as completed
// (password verifier + active TOTP enrollment + recovery set), so the
// re-issue gate sees an activated owner.
func activateOwnerFixture(ctx context.Context, db *sql.DB) error {
	var tenantID, identityID string
	if err := db.QueryRowContext(ctx, "SELECT tenant_id,identity_id FROM memberships WHERE role='owner'").Scan(&tenantID, &identityID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at)
		VALUES(?,'v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA','active','2026-12-04T06:00:00Z','2026-12-04T06:00:00Z')`, identityID); err != nil {
		return err
	}
	// The set is bound to the active enrollment's envelope (round-26
	// binding): a placeholder hash would leave the owner unactivated.
	envelopeHash := sha256.Sum256([]byte("v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"))
	if _, err := db.ExecContext(ctx, `INSERT INTO mfa_recovery_sets(tenant_id,identity_id,enrollment_sha256,window_started_unix)
		VALUES(?,?,?,0)`, tenantID, identityID, envelopeHash[:]); err != nil {
		return err
	}
	return nil
}
