package installer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	_ "modernc.org/sqlite"
)

// StepState is the lifecycle of one journaled installer step (design §4.4).
type StepState string

const (
	// StepPlanned is recorded before a step runs.
	StepPlanned StepState = "planned"
	// StepApplied is recorded after a step's mutation ran, before its own
	// verification check passes. A step is never reported as success while
	// merely applied.
	StepApplied StepState = "applied"
	// StepVerified is recorded after a step's own verification check passes.
	StepVerified StepState = "verified"
	// StepRolledBack is recorded after a step's inverse ran during rollback.
	StepRolledBack StepState = "rolled_back"
	// StepFailed is recorded when a step fails (its inverse is still available).
	StepFailed StepState = "failed"
)

// Step is one journal entry: the intended action, its inverse (undo) action,
// and its state. The inverse is what rollback runs, in reverse order.
type Step struct {
	Seq     int64
	StepID  string
	Action  string
	Inverse string
	State   StepState
	Detail  string
}

// Journal is the installer's append-only, fsync'd record (design §4.4). It
// is a separate SQLite database from the panel database, opened at Stage 3
// (design §4.3) at the fixed journal path. Single writer, transactional,
// durable: synchronous=FULL so a power cut cannot silently lose a step.
type Journal struct {
	db   *sql.DB
	path string
}

// JournalSchemaVersion is the version of the journal's own schema (the
// steps + meta tables). It is recorded in the journal's meta table at
// creation (TP2 round 33, Comment C, issue #1 comment 7408722310 —
// F2): a journal written by another installer version is never read
// as-is. OpenJournal fails closed ("cannot resume") when the recorded
// schema version or package version differs from this build's.
const JournalSchemaVersion = 1

// OpenJournal opens (creating parent directory 0700 and file 0600) the
// journal at path and creates the steps table if absent. It records the
// journal schema version + the package version in the meta table (F2),
// and fails closed with a "cannot resume" error when an existing journal
// carries a different version — or no version at all (a journal written
// before version tracking existed).
func OpenJournal(ctx context.Context, path string, packageVersion string) (*Journal, error) {
	if packageVersion == "" {
		return nil, errors.New("journal: package version is required (a versionless journal cannot be resumed safely)")
	}
	if path == "" {
		return nil, errors.New("journal path is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve journal path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), InstallerDirMode); err != nil {
		return nil, fmt.Errorf("create journal directory: %w", err)
	}
	db, err := sql.Open("sqlite", journalURI(abs))
	if err != nil {
		return nil, fmt.Errorf("open journal: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect journal: %w", err)
	}
	const schema = `CREATE TABLE IF NOT EXISTS steps (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		step_id TEXT NOT NULL,
		action TEXT NOT NULL,
		inverse TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
	)`
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create journal schema: %w", err)
	}
	// The meta table carries the version a journal was written with (F2):
	// the journal's own schema version + the package version. It is a
	// separate table because the steps table is append-only by design and
	// a version is not a step.
	const metaSchema = `CREATE TABLE IF NOT EXISTS meta (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`
	if _, err := db.ExecContext(ctx, metaSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create journal meta schema: %w", err)
	}
	if err := os.Chmod(abs, SecretFileMode); err != nil {
		db.Close()
		return nil, fmt.Errorf("secure journal file: %w", err)
	}
	// F2: enforce the recorded version before returning the journal — a
	// mismatch fails closed here, at open, never as a silent skip of the
	// steps the old version recorded.
	if err := checkAndRecordVersion(ctx, db, packageVersion); err != nil {
		db.Close()
		return nil, err
	}
	// Design §5.3 requires fsync on journal writes AND on the directory
	// entry. SQLite synchronous=FULL covers the file's own writes; the
	// directory entry (the file's existence after a power cut) is the gap
	// this closes. Power-loss survival itself is proven by the §8
	// interrupted-install tests, not by this call.
	if err := fsyncDir(filepath.Dir(abs)); err != nil {
		db.Close()
		return nil, fmt.Errorf("fsync journal directory: %w", err)
	}
	return &Journal{db: db, path: abs}, nil
}

// checkAndRecordVersion enforces the F2 rule (TP2 round 33, Comment C):
// the journal carries a version, and a mismatch fails closed with an
// explicit "cannot resume" error. Both fields are checked — the journal
// schema version (so a journal written against a different journal
// schema is never read as-is) and the package version (so a verified row
// from another package version never skips the current package's step,
// e.g. stage4-package-install or stage6-bootstrap). A journal with
// steps but no recorded version predates version tracking and also fails
// closed: its version is unknowable, so resuming it would be a silent
// skip. A fresh journal (no steps, no version) records both versions and
// proceeds.
func checkAndRecordVersion(ctx context.Context, db *sql.DB, packageVersion string) error {
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM meta`)
	if err != nil {
		return fmt.Errorf("read journal version: %w", err)
	}
	meta := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return fmt.Errorf("read journal version: %w", err)
		}
		meta[k] = v
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read journal version: %w", err)
	}
	rows.Close()
	schemaVer, hasSchema := meta["schema_version"]
	pkgVer, hasPkg := meta["package_version"]
	if !hasSchema || !hasPkg {
		var stepCount int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM steps`).Scan(&stepCount); err != nil {
			return fmt.Errorf("count journal steps: %w", err)
		}
		if stepCount > 0 {
			return errors.New("cannot resume: journal has no recorded version (it predates version tracking) — run a fresh install instead")
		}
		// Fresh journal: record both versions.
		if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES ('schema_version', ?), ('package_version', ?)`,
			strconv.Itoa(JournalSchemaVersion), packageVersion); err != nil {
			return fmt.Errorf("record journal version: %w", err)
		}
		return nil
	}
	if schemaVer != strconv.Itoa(JournalSchemaVersion) {
		return fmt.Errorf("cannot resume: journal schema version %s, this installer expects %d", schemaVer, JournalSchemaVersion)
	}
	if pkgVer != packageVersion {
		return fmt.Errorf("cannot resume: journal was written by package version %s, this install is version %s", pkgVer, packageVersion)
	}
	return nil
}

// fsyncDir syncs a directory entry so a newly created file inside it is
// durable across a power cut.
func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory for fsync: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("fsync directory: %w", err)
	}
	return nil
}

func journalURI(abs string) string {
	// Same durability posture as the panel database (internal/database):
	// WAL + FULL synchronous, foreign keys on, bounded busy wait.
	return "file:" + abs + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
}

// Close closes the journal database.
func (j *Journal) Close() error { return j.db.Close() }

// Path returns the journal file path.
func (j *Journal) Path() string { return j.path }

// Record appends a step in the planned state and returns its sequence number.
func (j *Journal) Record(ctx context.Context, stepID, action, inverse string) (int64, error) {
	res, err := j.db.ExecContext(ctx,
		"INSERT INTO steps(step_id, action, inverse, state) VALUES(?,?,?,?)",
		stepID, action, inverse, string(StepPlanned))
	if err != nil {
		return 0, fmt.Errorf("journal record step %s: %w", stepID, err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("journal record step %s: %w", stepID, err)
	}
	return seq, nil
}

// SetState moves a step to a new state. A step is never marked verified
// until its own verification check passes (design §4.4).
func (j *Journal) SetState(ctx context.Context, seq int64, state StepState, detail string) error {
	res, err := j.db.ExecContext(ctx,
		"UPDATE steps SET state=?, detail=? WHERE seq=?", string(state), detail, seq)
	if err != nil {
		return fmt.Errorf("journal set state seq %d: %w", seq, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("journal set state seq %d: %w", seq, err)
	}
	if n != 1 {
		return fmt.Errorf("journal set state seq %d: step not found", seq)
	}
	return nil
}

// Steps returns all journal entries in sequence order.
func (j *Journal) Steps(ctx context.Context) ([]Step, error) {
	rows, err := j.db.QueryContext(ctx,
		"SELECT seq, step_id, action, inverse, state, detail FROM steps ORDER BY seq")
	if err != nil {
		return nil, fmt.Errorf("journal list steps: %w", err)
	}
	defer rows.Close()
	var steps []Step
	for rows.Next() {
		var s Step
		var state string
		if err := rows.Scan(&s.Seq, &s.StepID, &s.Action, &s.Inverse, &state, &s.Detail); err != nil {
			return nil, fmt.Errorf("journal list steps: %w", err)
		}
		s.State = StepState(state)
		steps = append(steps, s)
	}
	return steps, rows.Err()
}

// LatestSteps returns the latest row per step_id, in sequence order.
// The journal is append-only: a retried step has several rows, and only
// the latest row is the step's current state. Every decision that asks
// "what is the state of step X" (completion, resume, rollback) must use
// this, never the raw history — a failed or rolled-back row from an
// earlier attempt must not veto a later verified attempt (self-audit S3).
func (j *Journal) LatestSteps(ctx context.Context) ([]Step, error) {
	rows, err := j.db.QueryContext(ctx,
		`SELECT seq, step_id, action, inverse, state, detail FROM steps
		 WHERE seq IN (SELECT MAX(seq) FROM steps GROUP BY step_id)
		 ORDER BY seq`)
	if err != nil {
		return nil, fmt.Errorf("journal latest steps: %w", err)
	}
	defer rows.Close()
	var steps []Step
	for rows.Next() {
		var s Step
		var state string
		if err := rows.Scan(&s.Seq, &s.StepID, &s.Action, &s.Inverse, &state, &s.Detail); err != nil {
			return nil, fmt.Errorf("journal latest steps: %w", err)
		}
		s.State = StepState(state)
		steps = append(steps, s)
	}
	return steps, rows.Err()
}

// LatestStep returns the latest row for one step_id, or nil when the step
// was never recorded.
func (j *Journal) LatestStep(ctx context.Context, stepID string) (*Step, error) {
	var s Step
	var state string
	err := j.db.QueryRowContext(ctx,
		`SELECT seq, step_id, action, inverse, state, detail FROM steps
		 WHERE step_id=? ORDER BY seq DESC LIMIT 1`, stepID).
		Scan(&s.Seq, &s.StepID, &s.Action, &s.Inverse, &state, &s.Detail)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("journal latest step %s: %w", stepID, err)
	}
	s.State = StepState(state)
	return &s, nil
}

// Complete reports whether every step's LATEST row is verified and none is
// left applied-only. Stage 7 requires this (design §4.7). Historical rows
// (a failed attempt superseded by a verified retry, a rolled-back row) do
// not count: the journal is append-only, and a resumed run can only ever
// report success if completion is judged on the latest attempt per step.
func (j *Journal) Complete(ctx context.Context) (bool, error) {
	steps, err := j.LatestSteps(ctx)
	if err != nil {
		return false, err
	}
	if len(steps) == 0 {
		return false, nil
	}
	for _, s := range steps {
		if s.State != StepVerified {
			return false, nil
		}
	}
	return true, nil
}

// LastVerifiedSeq returns the sequence number of the last verified step, or
// 0 when no step is verified. Diagnostic only: resume decisions use the
// per-step latest state (LatestStep), not this number — after a rollback a
// verified row's seq is still the maximum even though the step was undone.
func (j *Journal) LastVerifiedSeq(ctx context.Context) (int64, error) {
	var seq sql.NullInt64
	err := j.db.QueryRowContext(ctx,
		"SELECT MAX(seq) FROM steps WHERE state=?", string(StepVerified)).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("journal last verified: %w", err)
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}
