// The production /readyz readiness func (TP2 round 37, Comment C —
// Q1–Q10 decided, issue #1 comment 7410700094; TP6 round-14 design
// draft + round-15 implementation plan).
//
// Placement is Option A (Q10): the func is built here, in cmd/tongd,
// where the opened *sql.DB is in scope, and injected into
// api.Server.Readiness. It is set only on the production path; the
// dev path builds its server without it, so /readyz answers 404
// there (Q7 — production-only endpoint).
//
// Q4: the func is constructed only after runProductionDaemon's
// startup gates have passed (config loaded + validated, TLS files
// checked, database opened), so the daemon running IS the startup
// validation outcome — the probe reports it and never re-reads or
// re-validates the config per probe.
//
// Q3: the check is the full CheckPanelDB shape — a live read at
// request time (PRAGMA user_version + core tables tenants/identities
// exist) AND user_version == database.SchemaVersion. The version
// equality is the only catch for a DB swapped under the running
// daemon; a serving daemon's DB is at the current version by
// construction (Open migrates), so there is no false-failure mode.
//
// Q5: no activated owner is required — the daemon must be ready
// before first login. Q6: no separate session-store check (same DB).
// The probe is read-only and repeatable: it writes nothing — no
// rows, no sessions, no limiter admissions, no audit rows.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/parmtech/tong-panel/internal/database"
)

// readinessCheckTimeout bounds the handler's own cost well under
// the installer's 10-second probe timeout (Q9): a slow read fails
// fast rather than hanging the probe.
const readinessCheckTimeout = 2 * time.Second

// productionReadiness builds the injected /readyz func for the
// production daemon. A failed check logs its cause in the daemon log
// (Q2 — the cause goes in the log, surfaced via journalctl, never in
// the 503 response, which carries no reason) and returns the error;
// the handler maps it to 503 {"status":"not_ready"}.
func productionReadiness(db *sql.DB, logger *log.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		checkCtx, cancel := context.WithTimeout(ctx, readinessCheckTimeout)
		defer cancel()
		if err := checkPanelDBReady(checkCtx, db); err != nil {
			if logger != nil {
				logger.Printf("readiness check failed: %v", err)
			}
			return err
		}
		return nil
	}
}

// checkPanelDBReady mirrors the installer's CheckPanelDB shape
// (internal/installer/health.go) against the daemon's already-open
// database handle: a live read of PRAGMA user_version, the version
// equality against database.SchemaVersion, and the core tables
// tenants/identities being readable. It never writes.
func checkPanelDBReady(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("panel database is not open")
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("panel database user_version unreadable: %w", err)
	}
	if version != database.SchemaVersion {
		return fmt.Errorf("panel database schema version %d, want %d", version, database.SchemaVersion)
	}
	for _, table := range []string{"tenants", "identities"} {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			return fmt.Errorf("panel database table %s unreadable: %w", table, err)
		}
	}
	return nil
}
