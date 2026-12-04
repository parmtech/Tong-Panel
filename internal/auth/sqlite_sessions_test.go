package auth

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/database"
	"github.com/parmtech/tong-panel/internal/rbac"
)

func openSessionDB(t *testing.T) (string, *sql.DB, *SQLiteSessionStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "panel.db")
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`INSERT INTO tenants(id,name) VALUES('tenant-a','A'),('tenant-b','B');
		INSERT INTO identities(id,username) VALUES('user-a','alice'),('user-b','bob');
		INSERT INTO memberships(tenant_id,identity_id,role) VALUES
		('tenant-a','user-a','owner'),('tenant-b','user-b','customer');`)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewSQLiteSessionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return path, db, store
}

func TestSQLiteSessionIssueContextCancelsWriterWaitWithoutMutation(t *testing.T) {
	path, primary, _ := openSessionDB(t)
	peer, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	store, err := NewSQLiteSessionStore(peer)
	if err != nil {
		t.Fatal(err)
	}

	writer, err := primary.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer writer.ExecContext(context.Background(), "ROLLBACK")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	started := time.Now()
	_, _, _, err = store.IssueContext(ctx, rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}, time.Hour)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("IssueContext error=%v, want caller deadline", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("session issue cancellation took too long: %v", elapsed)
	}
	var count int
	if err := peer.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 0 {
		t.Fatalf("session rows changed after canceled issue: count=%d err=%v", count, err)
	}
	if got := readBusyTimeout(t, peer); got != 5000 {
		t.Fatalf("busy_timeout after canceled issue=%d, want 5000", got)
	}

	if _, err := writer.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.IssueContext(context.Background(), rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}, time.Hour); err != nil {
		t.Fatalf("session issue retry after writer release: %v", err)
	}
	if err := peer.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 1 {
		t.Fatalf("successful retry session count=%d err=%v", count, err)
	}
}

func readBusyTimeout(t *testing.T, db *sql.DB) int {
	t.Helper()
	var timeout int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	return timeout
}

func TestSQLiteSessionPersistenceRevocationAndMembershipRecheck(t *testing.T) {
	path, db, store := openSessionDB(t)
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	p := rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}
	token, csrf, expires, err := store.Issue(p, time.Hour)
	if err != nil || token == csrf || expires != now.Add(time.Hour) {
		t.Fatalf("issue failed: expires=%s err=%v", expires, err)
	}
	tokenHash, _ := sessionKey(token)
	csrfHash, _ := sessionKey(csrf)
	var storedToken, storedCSRF []byte
	if err := db.QueryRow("SELECT token_sha256,csrf_sha256 FROM sessions WHERE tenant_id='tenant-a'").Scan(&storedToken, &storedCSRF); err != nil {
		t.Fatal(err)
	}
	if len(storedToken) != 32 || len(storedCSRF) != 32 {
		t.Fatal("session table did not store fixed-size hashes")
	}
	if !equalBytes(storedToken, tokenHash[:]) || !equalBytes(storedCSRF, csrfHash[:]) {
		t.Fatal("stored session values are not the expected token hashes")
	}
	if got, ok := store.Check(token); !ok || got.UserID != p.UserID || !store.CheckCSRF(token, csrf) || store.CheckCSRF(token, token) {
		t.Fatal("valid session or CSRF check failed")
	}
	if _, _, _, err := store.Issue(rbac.Principal{UserID: "user-a", TenantID: "tenant-b", Role: rbac.Owner}, time.Hour); err == nil {
		t.Fatal("cross-tenant membership accepted")
	}
	if _, err := db.Exec("UPDATE tenants SET status='suspended' WHERE id='tenant-a'"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.Issue(p, time.Hour); err == nil {
		t.Fatal("session issued for suspended tenant")
	}
	if _, ok := store.Check(token); ok || store.CheckCSRF(token, csrf) {
		t.Fatal("existing session remained valid after tenant suspension")
	}
	if _, err := db.Exec("UPDATE tenants SET status='active' WHERE id='tenant-a'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE memberships SET role='admin' WHERE tenant_id='tenant-a' AND identity_id='user-a'"); err != nil {
		t.Fatal(err)
	}
	if got, ok := store.Check(token); !ok || got.Role != rbac.Admin {
		t.Fatal("session did not re-read current membership role")
	}
	if _, err := db.Exec("UPDATE identities SET disabled=1 WHERE id='user-a'"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Check(token); ok {
		t.Fatal("disabled identity session remained valid")
	}
	if _, err := db.Exec("UPDATE identities SET disabled=0 WHERE id='user-a'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reopened, _ := NewSQLiteSessionStore(db)
	reopened.now = func() time.Time { return now }
	if _, ok := reopened.Check(token); !ok {
		t.Fatal("active session did not survive process-style reopen")
	}
	if err := reopened.Revoke(token); err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Check(token); ok {
		t.Fatal("revoked session remained valid")
	}
}

func TestSQLiteSessionCheckRejectsRemovedMembership(t *testing.T) {
	_, db, store := openSessionDB(t)
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	p := rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}
	token, csrf, _, err := store.Issue(p, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM memberships WHERE tenant_id=? AND identity_id=?", p.TenantID, p.UserID); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Check(token); ok {
		t.Fatal("session remained valid after tenant membership removal")
	}
	if store.CheckCSRF(token, csrf) {
		t.Fatal("CSRF check accepted a session after tenant membership removal")
	}
}

// TestSQLiteSessionCheckDeniesTamperedTenantOrIdentity (TP3 checklist
// 3.6) pins the per-request re-resolution against a tampered session
// row: the principal is re-read from the membership join on every
// Check, so a session whose stored tenant or identity no longer
// resolves to a live membership is denied — the bearer token alone
// never establishes a tenant.
//
// Two layers enforce this, and the test exercises the second: the
// schema's FOREIGN KEY (sessions.tenant_id, identity_id) REFERENCES
// memberships ON DELETE CASCADE already blocks writing such a row
// through any foreign_keys(1) connection (a plain UPDATE fails with
// a constraint error), so the tamper here is written through a
// dedicated foreign_keys=OFF connection — simulating a row that
// reached the database another way (a buggy older writer, a restore,
// direct file manipulation). Even then, Check denies it, because the
// read path joins memberships rather than trusting the row. The
// stored row is server-side state (the client supplies only the
// token); a rewrite of the row itself requires database write access,
// which is already full compromise. What this test proves is the
// join, not the storage.
func TestSQLiteSessionCheckDeniesTamperedTenantOrIdentity(t *testing.T) {
	path, db, store := openSessionDB(t)
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	p := rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}
	token, csrf, _, err := store.Issue(p, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Check(token); !ok {
		t.Fatal("valid session was denied before tampering")
	}
	// A plain UPDATE through the FK-enforcing pool must fail: the
	// schema itself refuses a session naming a non-member pair.
	if _, err := db.Exec("UPDATE sessions SET tenant_id='tenant-b'"); err == nil {
		t.Fatal("foreign-key-enforcing connection accepted a tampered tenant_id")
	}
	// Write the tampered row through a dedicated connection with
	// foreign-key enforcement off for that connection only.
	tamper := func(tenant, identity string) {
		t.Helper()
		raw, err := database.Open(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		conn, err := raw.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(context.Background(), "UPDATE sessions SET tenant_id=?, identity_id=?", tenant, identity); err != nil {
			t.Fatal(err)
		}
	}
	// Tampered tenant: user-a has no membership in tenant-b.
	tamper("tenant-b", "user-a")
	if _, ok := store.Check(token); ok {
		t.Fatal("session with tampered tenant_id remained valid")
	}
	if store.CheckCSRF(token, csrf) {
		t.Fatal("CSRF check passed for a session with tampered tenant_id")
	}
	// Restoring the row restores the session: the denial was the
	// tamper, not the fixture.
	tamper("tenant-a", "user-a")
	if _, ok := store.Check(token); !ok {
		t.Fatal("session was not restored after the tenant_id was repaired")
	}
	// Tampered identity: user-b has no membership in tenant-a.
	tamper("tenant-a", "user-b")
	if _, ok := store.Check(token); ok {
		t.Fatal("session with tampered identity_id remained valid")
	}
	tamper("tenant-a", "user-a")
	if got, ok := store.Check(token); !ok || got.UserID != "user-a" || got.TenantID != "tenant-a" {
		t.Fatalf("session was not restored after the identity_id was repaired: %+v, %v", got, ok)
	}
}

func TestSQLiteSessionCheckSamplesExpiryAfterWriterWait(t *testing.T) {
	cases := []struct {
		name      string
		lifetime  time.Duration
		initial   time.Duration
		advance   time.Duration
		wantValid bool
	}{
		{name: "idle expiry during wait", lifetime: 4 * time.Hour, initial: 29 * time.Minute, advance: 31 * time.Minute},
		{name: "absolute expiry during wait", lifetime: 20 * time.Minute, initial: 19 * time.Minute, advance: 21 * time.Minute},
		{name: "still active after wait", lifetime: time.Hour, initial: 5 * time.Minute, advance: 5*time.Minute + 10*time.Second, wantValid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, db, store := openSessionDB(t)
			start := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
			store.now = func() time.Time { return start }
			token, csrf, _, err := store.Issue(
				rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner},
				tc.lifetime,
			)
			if err != nil {
				t.Fatal(err)
			}
			var currentUnix atomic.Int64
			currentUnix.Store(start.Add(tc.initial).Unix())
			var writerHeld atomic.Bool
			writerHeld.Store(true)
			sampled := make(chan struct{}, 1)
			releaseClock := make(chan struct{})
			store.now = func() time.Time {
				sample := time.Unix(currentUnix.Load(), 0).UTC()
				select {
				case sampled <- struct{}{}:
				default:
				}
				if writerHeld.Load() {
					<-releaseClock
				}
				return sample
			}

			// A second handle holds SQLite's writer reservation. Reads can proceed
			// in WAL mode, but the session refresh must wait to write.
			lockDB, err := database.Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer lockDB.Close()
			lockConn, err := lockDB.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer lockConn.Close()
			if _, err := lockConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}

			checked := make(chan bool, 1)
			go func() { _, ok := store.Check(token); checked <- ok }()
			deadline := time.Now().Add(3 * time.Second)
			for db.Stats().InUse == 0 && time.Now().Before(deadline) {
				select {
				case <-sampled:
					goto operationStarted
				default:
				}
				time.Sleep(time.Millisecond)
			}
			if db.Stats().InUse == 0 {
				t.Fatal("session check did not acquire a pooled connection")
			}

			// The fixed path cannot sample until BEGIN IMMEDIATE succeeds. The old
			// read-then-update path samples after SELECT but before waiting to write.
			select {
			case <-sampled:
			case <-time.After(2 * time.Second):
			}
		operationStarted:
			currentUnix.Store(start.Add(tc.advance).Unix())
			writerHeld.Store(false)
			close(releaseClock)
			if _, err := lockConn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			select {
			case ok := <-checked:
				if ok != tc.wantValid {
					t.Fatalf("session validity after writer wait=%t, want %t", ok, tc.wantValid)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("session check did not finish after releasing the writer")
			}
			if !tc.wantValid {
				if store.CheckCSRF(token, csrf) {
					t.Fatal("CSRF check accepted a session expired during writer wait")
				}
				hash, ok := sessionKey(token)
				if !ok {
					t.Fatal("issued session token was not parseable")
				}
				var idleDeadline int64
				var revoked bool
				if err := db.QueryRow("SELECT idle_deadline_unix,revoked_at IS NOT NULL FROM sessions WHERE token_sha256=?", hash[:]).
					Scan(&idleDeadline, &revoked); err != nil {
					t.Fatal(err)
				}
				if idleDeadline != start.Add(min(sqliteSessionIdle, tc.lifetime)).Unix() || !revoked {
					t.Fatalf("expired session refresh/revocation state deadline=%d revoked=%t", idleDeadline, revoked)
				}
			}
		})
	}
}

func TestSQLiteSessionCheckContextCancelsWriterWaitAndRestoresBusyTimeout(t *testing.T) {
	path, db, store := openSessionDB(t)
	token, _, _, err := store.Issue(rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	lockDB, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()
	lockConn, err := lockDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer lockConn.ExecContext(context.Background(), "ROLLBACK")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := store.CheckContext(ctx, token)
		result <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for db.Stats().InUse == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if db.Stats().InUse == 0 {
		t.Fatal("session check did not acquire a pooled connection")
	}
	started := time.Now()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("session check error=%v, want deadline exceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session check did not stop after request deadline")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("session cancellation took too long: %s", elapsed)
	}
	var busyTimeout int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
		t.Fatalf("busy_timeout=%d err=%v, want restored 5000ms", busyTimeout, err)
	}
}

func TestSQLiteSessionLegacyCheckKeepsFiniteWriterWait(t *testing.T) {
	path, _, store := openSessionDB(t)
	token, _, _, err := store.Issue(rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	lockDB, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()
	lockConn, err := lockDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer lockConn.ExecContext(context.Background(), "ROLLBACK")
	started := time.Now()
	_, _, ok, err := store.lookupWithTimeout(context.Background(), token, 100*time.Millisecond)
	if ok || err != nil {
		t.Fatalf("bounded session lookup valid=%t err=%v, want timed-out invalid result", ok, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("bounded session lookup took too long: %s", elapsed)
	}
}

func TestSQLiteSessionIssueSamplesExpiryAfterWriterWait(t *testing.T) {
	_, db, store := openSessionDB(t)
	start := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	var currentUnix atomic.Int64
	currentUnix.Store(start.Unix())
	store.now = func() time.Time { return time.Unix(currentUnix.Load(), 0).UTC() }
	db.SetMaxOpenConns(1)
	blocker, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	var sampleCalls atomic.Int64
	sampled := make(chan struct{}, 1)
	store.now = func() time.Time {
		if sampleCalls.Add(1) == 1 {
			sampled <- struct{}{}
		}
		return time.Unix(currentUnix.Load(), 0).UTC()
	}
	type issued struct {
		token   string
		expires time.Time
		err     error
	}
	waitsBefore := db.Stats().WaitCount
	result := make(chan issued, 1)
	go func() {
		token, _, expires, issueErr := store.Issue(
			rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}, 2*time.Hour)
		result <- issued{token: token, expires: expires, err: issueErr}
	}()
	waitForDBPoolWait(t, db, waitsBefore)
	late := start.Add(7 * time.Minute)
	currentUnix.Store(late.Unix())
	if err := blocker.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sampled:
	case <-time.After(3 * time.Second):
		t.Fatal("session issue did not sample time after connection wait")
	}
	var got issued
	select {
	case got = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("session issue did not finish after releasing the writer")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	wantExpiry := late.Add(2 * time.Hour)
	if !got.expires.Equal(wantExpiry) {
		t.Fatalf("session expiry=%s, want post-wait expiry %s", got.expires, wantExpiry)
	}
	hash, ok := sessionKey(got.token)
	if !ok {
		t.Fatal("issued session token was not parseable")
	}
	var expiry string
	var idleDeadline int64
	if err := db.QueryRow("SELECT expires_at,idle_deadline_unix FROM sessions WHERE token_sha256=?", hash[:]).Scan(&expiry, &idleDeadline); err != nil {
		t.Fatal(err)
	}
	parsedExpiry, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil || !parsedExpiry.Equal(wantExpiry) || idleDeadline != late.Add(sqliteSessionIdle).Unix() {
		t.Fatalf("stored session expiry=%s idle=%d err=%v; want expiry=%s idle=%d", expiry, idleDeadline, err, wantExpiry, late.Add(sqliteSessionIdle).Unix())
	}
}

func TestSQLiteSessionExpiryAndUserRevocation(t *testing.T) {
	_, _, store := openSessionDB(t)
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	p := rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}
	one, _, _, err := store.Issue(p, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	two, _, _, err := store.Issue(p, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeUser("user-a"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Check(one); ok {
		t.Fatal("first user session survived user-wide revocation")
	}
	if _, ok := store.Check(two); ok {
		t.Fatal("second user session survived user-wide revocation")
	}
	three, _, _, err := store.Issue(p, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, ok := store.Check(three); ok {
		t.Fatal("expired session remained valid")
	}
	if err := store.Revoke(three); err != nil {
		t.Fatal(err)
	}
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
