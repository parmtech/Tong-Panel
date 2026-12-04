package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/database"
)

// openReadinessDB opens a fresh panel database (migrations applied)
// for the readiness unit tests and returns the handle; the caller
// closes it.
func openReadinessDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := database.Open(context.Background(), t.TempDir()+"/panel.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestCheckPanelDBReadyHealthy: a migrated database passes —
// version equal + core tables readable.
func TestCheckPanelDBReadyHealthy(t *testing.T) {
	db := openReadinessDB(t)
	if err := checkPanelDBReady(context.Background(), db); err != nil {
		t.Fatalf("healthy database not ready: %v", err)
	}
}

// TestCheckPanelDBReadyRefusesWrongVersion: the version-equality
// half of Q3 — a database swapped under the running daemon (a
// version the daemon did not migrate to) is not ready.
func TestCheckPanelDBReadyRefusesWrongVersion(t *testing.T) {
	db := openReadinessDB(t)
	if _, err := db.ExecContext(context.Background(), "PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	err := checkPanelDBReady(context.Background(), db)
	if err == nil {
		t.Fatal("database at schema version 999 must not be ready")
	}
	if !strings.Contains(err.Error(), "999") || !strings.Contains(err.Error(), fmt.Sprintf("want %d", database.SchemaVersion)) {
		t.Fatalf("error %q must name the version and the wanted one", err)
	}
}

// TestCheckPanelDBReadyRefusesMissingTable: the core-tables half of
// Q3 — a database without identities is not ready.
func TestCheckPanelDBReadyRefusesMissingTable(t *testing.T) {
	db := openReadinessDB(t)
	if _, err := db.ExecContext(context.Background(), "DROP TABLE identities"); err != nil {
		t.Fatal(err)
	}
	err := checkPanelDBReady(context.Background(), db)
	if err == nil {
		t.Fatal("database without the identities table must not be ready")
	}
	if !strings.Contains(err.Error(), "identities") {
		t.Fatalf("error %q must name the missing table", err)
	}
}

// TestCheckPanelDBReadyCancelledContext: a cancelled probe fails
// fast (the Q9 cost bound) rather than hanging.
func TestCheckPanelDBReadyCancelledContext(t *testing.T) {
	db := openReadinessDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := checkPanelDBReady(ctx, db); err == nil {
		t.Fatal("cancelled readiness check must fail")
	}
}

// TestProductionReadinessLogsTheCause: a failed check logs its cause
// in the daemon log (Q2) and returns the error; a healthy check
// returns nil and logs nothing.
func TestProductionReadinessLogsTheCause(t *testing.T) {
	db := openReadinessDB(t)
	var logBuf bytes.Buffer
	logger := log.New(&logBuf, "", 0)
	ready := productionReadiness(db, logger)
	if err := ready(context.Background()); err != nil {
		t.Fatalf("healthy database: readiness = %v, want nil", err)
	}
	if logBuf.Len() != 0 {
		t.Fatalf("healthy readiness logged %q, want nothing", logBuf.String())
	}

	if _, err := db.ExecContext(context.Background(), "PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	err := ready(context.Background())
	if err == nil {
		t.Fatal("database at schema version 999 must fail readiness")
	}
	if !strings.Contains(logBuf.String(), "readiness check failed") || !strings.Contains(logBuf.String(), "999") {
		t.Fatalf("daemon log %q must carry the failure cause", logBuf.String())
	}
}

// TestProductionReadinessNilLogger: a nil logger is tolerated (the
// func still returns the error; the handler maps it to 503).
func TestProductionReadinessNilLogger(t *testing.T) {
	db := openReadinessDB(t)
	if _, err := db.ExecContext(context.Background(), "PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	ready := productionReadiness(db, nil)
	if err := ready(context.Background()); err == nil {
		t.Fatal("database at schema version 999 must fail readiness even without a logger")
	}
}
