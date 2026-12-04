package database

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// TestBootstrapSetupAndResetMigrationsPreserveEnrollments builds a v14
// database (before the first-login and MFA-reset migrations), seeds a
// pending and an active TOTP enrollment, then opens it through the
// normal path (which applies 0015 bootstrap_setup and 0016 mfa_reset)
// and verifies the enrollment rows survive the 0016 table rebuild
// verbatim and the new 'revoked' status is usable. This is the
// migration-reversibility evidence for the two new migrations: the
// rebuild copies rows rather than destroying them.
func TestBootstrapSetupAndResetMigrationsPreserveEnrollments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v14.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	names := []string{"initial", "job_leases", "audit_actor_provenance", "totp_replay_state", "mfa_enrollment", "login_attempt_buckets", "session_idle", "tenant_file_quota", "site_catalog", "domain_verification", "site_database_catalog", "mfa_recovery", "jobs_pagination", "domain_verification_evidence"}
	for index, name := range names {
		script, err := migrations.ReadFile(fmt.Sprintf("migrations/%04d_%s.sql", index+1, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := old.Exec(`PRAGMA user_version=14;
		INSERT INTO tenants(id,name) VALUES('tenant-a','A');
		INSERT INTO identities(id,username) VALUES('user-a','alice'),('user-b','bob');
		INSERT INTO memberships(tenant_id,identity_id,role) VALUES('tenant-a','user-a','owner'),('tenant-a','user-b','customer');
		INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at)
			VALUES('user-a','v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA','pending','2026-12-04T07:00:00Z',NULL);
		INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at)
			VALUES('user-b','v1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB','active','2026-12-04T06:00:00Z','2026-12-04T06:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("version=%d err=%v, want %d", version, err, SchemaVersion)
	}
	for _, want := range []struct {
		id, envelope, status string
	}{
		{"user-a", "v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "pending"},
		{"user-b", "v1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", "active"},
	} {
		var envelope, status string
		if err := db.QueryRow("SELECT secret_envelope,status FROM mfa_totp_enrollments WHERE identity_id=?", want.id).Scan(&envelope, &status); err != nil || envelope != want.envelope || status != want.status {
			t.Fatalf("enrollment %s: envelope=%q status=%q err=%v", want.id, envelope, status, err)
		}
	}
	// The new tables exist and are empty.
	for _, table := range []string{"bootstrap_secrets", "setup_sessions", "mfa_reset_grants"} {
		var count int
		if err := db.QueryRow(fmt.Sprintf("SELECT count(*) FROM %s", table)).Scan(&count); err != nil || count != 0 {
			t.Fatalf("table %s: count=%d err=%v, want 0", table, count, err)
		}
	}
	// The 'revoked' status is usable and its CHECK holds.
	if _, err := db.Exec(`UPDATE mfa_totp_enrollments SET status='revoked',revoked_at='2026-12-04T06:30:00Z' WHERE identity_id='user-b'`); err != nil {
		t.Fatalf("revoke enrollment: %v", err)
	}
	var status string
	if err := db.QueryRow("SELECT status FROM mfa_totp_enrollments WHERE identity_id='user-b'").Scan(&status); err != nil || status != "revoked" {
		t.Fatalf("status after revoke=%q err=%v", status, err)
	}
	// A revoked row without revoked_at is refused by the CHECK.
	if _, err := db.Exec(`UPDATE mfa_totp_enrollments SET revoked_at=NULL WHERE identity_id='user-b'`); err == nil {
		t.Fatal("revoked row without revoked_at was accepted")
	}
}

// TestSetupSessionPendingIDMigrationRelaxesCheck builds a v17 database
// (before the D-H pending-ID fix), seeds a bootstrap setup row with a
// minted 32-hex pending ID, then opens it through the normal path
// (which applies 0018 setup_session_pending_id) and verifies the row
// survives, a bound-subject row with a non-32-hex identity ID
// ('user-a') can now be inserted, and an empty pending ID is still
// refused.
func TestSetupSessionPendingIDMigrationRelaxesCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v17.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	names := []string{"initial", "job_leases", "audit_actor_provenance", "totp_replay_state", "mfa_enrollment", "login_attempt_buckets", "session_idle", "tenant_file_quota", "site_catalog", "domain_verification", "site_database_catalog", "mfa_recovery", "jobs_pagination", "domain_verification_evidence", "bootstrap_setup", "mfa_reset", "setup_session_subject"}
	for index, name := range names {
		script, err := migrations.ReadFile(fmt.Sprintf("migrations/%04d_%s.sql", index+1, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
	}
	zeroHash := make([]byte, 32)
	if _, err := old.Exec(`PRAGMA user_version=17;
		INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at)
			VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',?, 'cccccccccccccccccccccccccccccccc', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z');`,
		zeroHash, zeroHash, zeroHash); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("version=%d err=%v, want %d", version, err, SchemaVersion)
	}
	var pending string
	if err := db.QueryRow("SELECT pending_identity_id FROM setup_sessions WHERE id='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'").Scan(&pending); err != nil || pending != "cccccccccccccccccccccccccccccccc" {
		t.Fatalf("migrated row pending=%q err=%v, want the minted 32-hex ID", pending, err)
	}
	oneHash := make([]byte, 32)
	for i := range oneHash {
		oneHash[i] = 0x01
	}
	if _, err := db.Exec(`INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,mode,tenant_id,identity_id)
		VALUES('dddddddddddddddddddddddddddddddd',?, 'user-a', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z','reset','tenant-a','user-a')`,
		oneHash, oneHash, oneHash); err != nil {
		t.Fatalf("insert bound-subject row with a non-32-hex pending ID: %v", err)
	}
	twoHash := make([]byte, 32)
	for i := range twoHash {
		twoHash[i] = 0x02
	}
	if _, err := db.Exec(`INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at)
		VALUES('ffffffffffffffffffffffffffffffff',?, '', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z')`,
		twoHash, twoHash, twoHash); err == nil {
		t.Fatal("empty pending_identity_id was accepted")
	}
}

// TestTotalLossMigrationAddsPurposeAndMode builds a v18 database
// (before the total-loss migration), seeds a first-login secret row
// and a reset setup row, then opens it through the normal path (which
// applies 0019 total_loss_setup) and verifies the rows survive with
// the secret purpose defaulting to 'first-login' and the setup mode
// unchanged, and that the new 'total-loss' purpose and mode are
// usable while bogus values are refused.
func TestTotalLossMigrationAddsPurposeAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v18.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	names := []string{"initial", "job_leases", "audit_actor_provenance", "totp_replay_state", "mfa_enrollment", "login_attempt_buckets", "session_idle", "tenant_file_quota", "site_catalog", "domain_verification", "site_database_catalog", "mfa_recovery", "jobs_pagination", "domain_verification_evidence", "bootstrap_setup", "mfa_reset", "setup_session_subject", "setup_session_pending_id"}
	for index, name := range names {
		script, err := migrations.ReadFile(fmt.Sprintf("migrations/%04d_%s.sql", index+1, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
	}
	zeroHash := make([]byte, 32)
	if _, err := old.Exec(`PRAGMA user_version=18;
		INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at)
			VALUES('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',?, '2026-12-04T07:00:00Z','2026-12-04T06:30:00Z');
		INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,mode,tenant_id,identity_id)
			VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',?, 'user-a', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z','reset','tenant-a','user-a');`,
		zeroHash, zeroHash, zeroHash, zeroHash); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("version=%d err=%v, want %d", version, err, SchemaVersion)
	}
	var purpose string
	if err := db.QueryRow("SELECT purpose FROM bootstrap_secrets WHERE id='aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'").Scan(&purpose); err != nil || purpose != "first-login" {
		t.Fatalf("migrated secret purpose=%q err=%v, want first-login", purpose, err)
	}
	var mode string
	if err := db.QueryRow("SELECT mode FROM setup_sessions WHERE id='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'").Scan(&mode); err != nil || mode != "reset" {
		t.Fatalf("migrated setup mode=%q err=%v, want reset", mode, err)
	}
	oneHash := make([]byte, 32)
	for i := range oneHash {
		oneHash[i] = 0x01
	}
	if _, err := db.Exec(`INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at,purpose)
		VALUES('cccccccccccccccccccccccccccccccc',?, '2026-12-04T07:00:00Z','2026-12-04T06:30:00Z','total-loss')`,
		oneHash); err != nil {
		t.Fatalf("insert total-loss secret row: %v", err)
	}
	twoHash := make([]byte, 32)
	for i := range twoHash {
		twoHash[i] = 0x02
	}
	if _, err := db.Exec(`INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,mode,tenant_id,identity_id)
		VALUES('dddddddddddddddddddddddddddddddd',?, 'user-a', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z','total-loss','tenant-a','user-a')`,
		twoHash, twoHash, twoHash); err != nil {
		t.Fatalf("insert total-loss setup row: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at,purpose)
		VALUES('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee',?, '2026-12-04T07:00:00Z','2026-12-04T06:30:00Z','other')`,
		oneHash); err == nil {
		t.Fatal("bogus secret purpose was accepted")
	}
	if _, err := db.Exec(`INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,mode)
		VALUES('ffffffffffffffffffffffffffffffff',?, 'user-a', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z','other')`,
		twoHash, twoHash, twoHash); err == nil {
		t.Fatal("bogus setup mode was accepted")
	}
}

// (before the D-H shared-implementation columns), seeds a bootstrap
// setup row, then opens it through the normal path (which applies 0017
// setup_session_subject) and verifies the row survives with mode
// defaulting to 'bootstrap' and the new subject columns NULL, and that
// a reset-mode row (bound to an existing identity, with a re-proof
// time) can be inserted.
func TestSetupSessionSubjectMigrationAddsModeColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v16.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	names := []string{"initial", "job_leases", "audit_actor_provenance", "totp_replay_state", "mfa_enrollment", "login_attempt_buckets", "session_idle", "tenant_file_quota", "site_catalog", "domain_verification", "site_database_catalog", "mfa_recovery", "jobs_pagination", "domain_verification_evidence", "bootstrap_setup", "mfa_reset"}
	for index, name := range names {
		script, err := migrations.ReadFile(fmt.Sprintf("migrations/%04d_%s.sql", index+1, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
	}
	zeroHash := make([]byte, 32)
	if _, err := old.Exec(`PRAGMA user_version=16;
		INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at)
			VALUES('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',?, '2026-12-04T07:00:00Z','2026-12-04T06:30:00Z');
		INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at)
			VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',?, 'cccccccccccccccccccccccccccccccc', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z');`,
		zeroHash, zeroHash, zeroHash, zeroHash); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("version=%d err=%v, want %d", version, err, SchemaVersion)
	}
	var mode string
	var tenantID, identityID, reprovedAt sql.NullString
	if err := db.QueryRow("SELECT mode,tenant_id,identity_id,password_reproved_at FROM setup_sessions WHERE id='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'").Scan(&mode, &tenantID, &identityID, &reprovedAt); err != nil {
		t.Fatal(err)
	}
	if mode != "bootstrap" || tenantID.Valid || identityID.Valid || reprovedAt.Valid {
		t.Fatalf("migrated row: mode=%q tenant=%v identity=%v reproved=%v, want bootstrap/NULL/NULL/NULL", mode, tenantID, identityID, reprovedAt)
	}
	// A reset-mode row binds to an existing subject and records the
	// re-proof time; a bad mode value is refused by the CHECK.
	oneHash := make([]byte, 32)
	for i := range oneHash {
		oneHash[i] = 0x01
	}
	if _, err := db.Exec(`INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,mode,tenant_id,identity_id,password_reproved_at)
		VALUES('dddddddddddddddddddddddddddddddd',?, 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z','reset','tenant-a','user-a','2026-12-04T06:31:00Z')`,
		oneHash, oneHash, oneHash); err != nil {
		t.Fatalf("insert reset-mode row: %v", err)
	}
	twoHash := make([]byte, 32)
	for i := range twoHash {
		twoHash[i] = 0x02
	}
	if _, err := db.Exec(`INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,mode)
		VALUES('ffffffffffffffffffffffffffffffff',?, 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', ?, ?, '2026-12-04T06:45:00Z','2026-12-04T06:30:00Z','bogus')`,
		twoHash, twoHash, twoHash); err == nil {
		t.Fatal("bogus setup mode was accepted")
	}
}
