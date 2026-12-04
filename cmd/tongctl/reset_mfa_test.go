//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/parmtech/tong-panel/internal/database"
)

// resetMFAArgs builds the flag list for a reset-mfa run.
func resetMFAArgs(path, tenant, username string, confirm bool) []string {
	args := []string{"--db", path, "--tenant", tenant, "--username", username}
	if confirm {
		args = append(args, "--confirm-total-loss")
	}
	return args
}

// totalLossSecretFromOutput extracts the printed secret from reset-mfa
// output. The confirmation prompt has no trailing newline, so the
// secret line follows it on the same line — the secret is the text
// after the last ": " on the output, up to the next newline.
func totalLossSecretFromOutput(t *testing.T, output string) string {
	t.Helper()
	if !strings.Contains(output, "total-loss secret (show once") {
		t.Fatalf("reset-mfa output has no total-loss secret line: %q", output)
	}
	parts := strings.Split(output, ": ")
	secret := strings.TrimSpace(strings.Split(parts[len(parts)-1], "\n")[0])
	if len(secret) != 64 {
		t.Fatalf("printed total-loss secret length=%d, want 64", len(secret))
	}
	return secret
}

func TestResetMFACommandSucceeds(t *testing.T) {
	t.Setenv(resetMFAOptInEnv, "yes")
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
	var output bytes.Buffer
	if err := localResetMFA(resetMFAArgs(path, "Initial Tenant", "first_owner", true), strings.NewReader("first_owner\n"), &output); err != nil {
		t.Fatalf("reset-mfa failed: %v", err)
	}
	secret := totalLossSecretFromOutput(t, output.String())
	if strings.Count(output.String(), secret) != 1 {
		t.Fatal("reset-mfa printed the secret more than once")
	}
	// The enrollment is revoked and the secret row is purpose-scoped
	// and hash-only.
	db, err = database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var status string
	if err := db.QueryRow("SELECT status FROM mfa_totp_enrollments").Scan(&status); err != nil || status != "revoked" {
		t.Fatalf("enrollment status=%q err=%v, want revoked", status, err)
	}
	raw, err := hex.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256(raw)
	var purpose string
	if err := db.QueryRow("SELECT purpose FROM bootstrap_secrets WHERE secret_sha256=?", wantHash[:]).Scan(&purpose); err != nil || purpose != "total-loss" {
		t.Fatalf("total-loss secret purpose=%q err=%v, want total-loss", purpose, err)
	}
	for _, action := range []string{"auth.total_loss_secret_issued", "auth.total_loss_ceremony_completed"} {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM audit_events WHERE action=?", action).Scan(&count); err != nil || count != 1 {
			t.Fatalf("audit rows for %q=%d err=%v, want 1", action, count, err)
		}
	}
}

func TestResetMFACommandRefusals(t *testing.T) {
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
	cases := []struct {
		name  string
		setup func(t *testing.T) ([]string, string)
	}{
		{
			name: "no opt-in",
			setup: func(t *testing.T) ([]string, string) {
				t.Setenv(resetMFAOptInEnv, "")
				return resetMFAArgs(path, "Initial Tenant", "first_owner", true), "first_owner\n"
			},
		},
		{
			name: "no confirm flag",
			setup: func(t *testing.T) ([]string, string) {
				t.Setenv(resetMFAOptInEnv, "yes")
				return resetMFAArgs(path, "Initial Tenant", "first_owner", false), "first_owner\n"
			},
		},
		{
			name: "wrong typed confirmation",
			setup: func(t *testing.T) ([]string, string) {
				t.Setenv(resetMFAOptInEnv, "yes")
				return resetMFAArgs(path, "Initial Tenant", "first_owner", true), "somebody-else\n"
			},
		},
		{
			name: "empty typed confirmation",
			setup: func(t *testing.T) ([]string, string) {
				t.Setenv(resetMFAOptInEnv, "yes")
				return resetMFAArgs(path, "Initial Tenant", "first_owner", true), ""
			},
		},
		{
			name: "unknown username",
			setup: func(t *testing.T) ([]string, string) {
				t.Setenv(resetMFAOptInEnv, "yes")
				return resetMFAArgs(path, "Initial Tenant", "nobody", true), "nobody\n"
			},
		},
		{
			name: "missing flags",
			setup: func(t *testing.T) ([]string, string) {
				t.Setenv(resetMFAOptInEnv, "yes")
				return []string{"--db", path}, ""
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, input := tc.setup(t)
			var output bytes.Buffer
			if err := localResetMFA(args, strings.NewReader(input), &output); err == nil {
				t.Fatalf("reset-mfa accepted %s", tc.name)
			}
			if strings.Contains(output.String(), "total-loss secret (show once") {
				t.Fatalf("refused reset-mfa (%s) printed a secret", tc.name)
			}
		})
	}
	// A refused run changes nothing: the enrollment is still active
	// and no total-loss secret exists.
	db, err = database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var status string
	if err := db.QueryRow("SELECT status FROM mfa_totp_enrollments").Scan(&status); err != nil || status != "active" {
		t.Fatalf("enrollment status after refusals=%q err=%v, want active", status, err)
	}
	var secrets int
	if err := db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE purpose='total-loss'").Scan(&secrets); err != nil || secrets != 0 {
		t.Fatalf("total-loss secret rows after refusals=%d err=%v, want 0", secrets, err)
	}
}

func TestResetMFACommandRefusesMissingDB(t *testing.T) {
	t.Setenv(resetMFAOptInEnv, "yes")
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.db")
	if err := localResetMFA(resetMFAArgs(missing, "Initial Tenant", "first_owner", true), strings.NewReader("first_owner\n"), &bytes.Buffer{}); err == nil {
		t.Fatal("reset-mfa accepted a missing database")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("reset-mfa created the missing database file")
	}
}

// TestResetMFACommandIdempotentReRun proves the ceremony succeeds over
// an already-revoked enrollment: the second run issues a fresh secret
// (superseding the first) and leaves the enrollment revoked.
func TestResetMFACommandIdempotentReRun(t *testing.T) {
	t.Setenv(resetMFAOptInEnv, "yes")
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
	var first, second bytes.Buffer
	if err := localResetMFA(resetMFAArgs(path, "Initial Tenant", "first_owner", true), strings.NewReader("first_owner\n"), &first); err != nil {
		t.Fatalf("first reset-mfa: %v", err)
	}
	if err := localResetMFA(resetMFAArgs(path, "Initial Tenant", "first_owner", true), strings.NewReader("first_owner\n"), &second); err != nil {
		t.Fatalf("re-run reset-mfa over a revoked enrollment: %v", err)
	}
	if totalLossSecretFromOutput(t, first.String()) == totalLossSecretFromOutput(t, second.String()) {
		t.Fatal("re-run reset-mfa returned the same secret")
	}
	db, err = database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var live int
	if err := db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL AND purpose='total-loss'").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live total-loss secrets=%d err=%v, want 1", live, err)
	}
	var ceremonies int
	if err := db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.total_loss_ceremony_completed'").Scan(&ceremonies); err != nil || ceremonies != 2 {
		t.Fatalf("ceremony audit rows=%d err=%v, want 2", ceremonies, err)
	}
}

// TestResetMFACommandConcurrentRuns proves two concurrent ceremonies
// do not corrupt state: both succeed (the re-run is idempotent — the
// draft's "one winner" wording is superseded by the round-22
// idempotency decision), exactly one live secret survives (the last
// issue wins), and the enrollment stays revoked.
func TestResetMFACommandConcurrentRuns(t *testing.T) {
	t.Setenv(resetMFAOptInEnv, "yes")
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
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var output bytes.Buffer
			results[i] = localResetMFA(resetMFAArgs(path, "Initial Tenant", "first_owner", true), strings.NewReader("first_owner\n"), &output)
		}(i)
	}
	wg.Wait()
	for _, err := range results {
		if err != nil {
			t.Fatalf("concurrent reset-mfa error=%v, want nil (idempotent re-run)", err)
		}
	}
	db, err = database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var live int
	if err := db.QueryRow("SELECT count(*) FROM bootstrap_secrets WHERE consumed_at IS NULL AND purpose='total-loss'").Scan(&live); err != nil || live != 1 {
		t.Fatalf("live total-loss secrets=%d err=%v, want 1", live, err)
	}
	var status string
	if err := db.QueryRow("SELECT status FROM mfa_totp_enrollments").Scan(&status); err != nil || status != "revoked" {
		t.Fatalf("enrollment status=%q err=%v, want revoked", status, err)
	}
}
