// The Stage 5 → setup TLS handoff (TP2 round 28, Comment A F1):
// `tongctl setup` writes panel_tls_cert + panel_tls_key into
// panel.conf from the install journal's stage5-tls record (the
// decided primary mechanism). The journal's stage5-tls row is
// Stage 5's own verified record — the provenance line the installer
// wrote there (mode, fingerprint, subject, issuer, expiry, paths)
// — so setup writes its paths as recorded and does NOT re-verify
// them with the five checks (re-verifying with a different rule
// could refuse a record Stage 5 wrote, and a lab record is a
// self-signed certificate by design, which the five checks would
// refuse). What setup DOES check on a journal record: the row is
// the latest stage5-tls row and its state is "verified" (a failed,
// rolled-back or merely applied row is not a verified record), the
// detail parses as a provenance line, both paths are absolute, and
// both files exist as regular files with the key at mode 0600 — so
// a malformed record or a deleted certificate fails closed instead
// of writing dangling paths into panel.conf.
//
// The detail is a prose provenance line (the installer's
// TLSCertProvenance.String), not a structured record — the parser
// below is anchored on that format, and any format change makes it
// fail closed with a named error (never a guessed path). If the
// installer ever writes a structured detail, this parser is the
// place to teach it the new shape.
//
// The journal is opened read-only: setup never writes to the
// installer's record.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	_ "modernc.org/sqlite"
)

// defaultPanelJournalPath is the installer journal's production
// location (design §4.3 — opened at Stage 3). The --journal flag
// overrides it, for tests and non-standard installs.
const defaultPanelJournalPath = "/var/lib/tong-panel/installer/journal.sqlite"

// journalSchemaVersion is the journal schema version this command
// was built against (TP2 round 37, Comment A — N5): the installer's
// JournalSchemaVersion (internal/installer/journal.go:59), which is
// 1 today (TP2 round 39, Comment B O1). If the installer bumps the
// version, the command is rebuilt against the new one — the command
// never accepts a journal written against a different schema.
const journalSchemaVersion = 1

// checkJournalSchemaVersion reads the install journal's meta table
// at journal open (TP2 round 37, Comment A — N5) and fails closed
// when schema_version is absent (a pre-version journal, or a journal
// whose meta table is missing) or differs from
// journalSchemaVersion. The package-version half of the installer's
// F2 check is explicitly NOT checked here: tongctl carries no version
// source, and the installer fails closed on the package version at
// its next open. Call this before any file mutation — the replacement
// must never write panel.conf, the vhost, or the journal against a
// journal it cannot trust.
func checkJournalSchemaVersion(journalPath string) error {
	if err := requireJournalOwnedPath(journalPath, false); err != nil {
		return fmt.Errorf("installer journal: %w", err)
	}
	if err := requireJournalOwnedPath(filepath.Dir(journalPath), true); err != nil {
		return fmt.Errorf("installer journal: %w", err)
	}
	abs, err := filepath.Abs(journalPath)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+abs+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("installer journal: open %s: %w", journalPath, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var version string
	err = db.QueryRowContext(context.Background(),
		"SELECT value FROM meta WHERE key='schema_version'").Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("installer journal has no schema_version recorded (it predates version tracking): finish or re-run the install — refusing to replace against an unversioned journal")
	}
	if err != nil {
		// A missing meta table (a pre-version journal) surfaces as
		// a query error, not ErrNoRows — it is the same refusal.
		return fmt.Errorf("installer journal has no readable schema_version: %w", err)
	}
	if version != strconv.Itoa(journalSchemaVersion) {
		return fmt.Errorf("installer journal schema version %s, this command was built against %d: refusing to replace against a journal written by another installer version", version, journalSchemaVersion)
	}
	return nil
}

// Stage5TLSRecord is the verified certificate the install journal's
// stage5-tls row records: the mode ("operator" or "lab-self-signed"),
// the SHA-256 fingerprint of the leaf's DER encoding, and the
// certificate + key paths the panel serves.
type Stage5TLSRecord struct {
	Mode        string
	Fingerprint string
	CertPath    string
	KeyPath     string
}

// readStage5TLSRecord opens the installer journal read-only and
// returns the latest stage5-tls row's record. found=false when the
// journal has no stage5-tls row at all (Stage 5 never ran); an error
// when the journal cannot be opened or read, the latest row is not
// verified, or its detail does not parse. The caller decides what
// "no record" means.
func readStage5TLSRecord(journalPath string) (Stage5TLSRecord, bool, error) {
	var record Stage5TLSRecord
	if err := requireJournalOwnedPath(journalPath, false); err != nil {
		return record, false, fmt.Errorf("installer journal: %w", err)
	}
	if err := requireJournalOwnedPath(filepath.Dir(journalPath), true); err != nil {
		return record, false, fmt.Errorf("installer journal: %w", err)
	}
	abs, err := filepath.Abs(journalPath)
	if err != nil {
		return record, false, err
	}
	db, err := sql.Open("sqlite", "file:"+abs+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return record, false, fmt.Errorf("installer journal: open %s: %w", journalPath, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var state, detail string
	err = db.QueryRowContext(context.Background(),
		"SELECT state, detail FROM steps WHERE step_id='stage5-tls' ORDER BY seq DESC LIMIT 1").Scan(&state, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return record, false, nil
	}
	if err != nil {
		return record, false, fmt.Errorf("installer journal: read stage5-tls: %w", err)
	}
	if state != "verified" {
		return record, false, fmt.Errorf("installer journal stage5-tls is %q, not verified: the install did not complete Stage 5 — finish or re-run the install, or pass --panel-tls-cert/--panel-tls-key", state)
	}
	record, err = parseStage5TLSDetail(detail)
	if err != nil {
		return record, false, err
	}
	return record, true, nil
}

// stage5TLSDetailRE parses the provenance line the installer writes
// as the stage5-tls row's detail (TLSCertProvenance.String):
// "<mode> certificate: sha256 <hex>, subject "<cn>", issuer "<cn>",
// expires <rfc3339>, cert <path>, key <path>; <chain note>". The
// subject/issuer are Go-quoted strings (escapes handled); the cert
// path runs to the LAST ", key " and the key path to the LAST "; ",
// so a path containing a comma or semicolon still parses — the
// paths are then validated as absolute, existing regular files by
// the caller, which is the fail-closed guard for a mis-parse.
var stage5TLSDetailRE = regexp.MustCompile(`^(operator|lab-self-signed) certificate: sha256 ([0-9a-f]{64}), subject "(?:[^"\\]|\\.)*", issuer "(?:[^"\\]|\\.)*", expires ([^,]+), cert (.+), key (.+); (.*)$`)

func parseStage5TLSDetail(detail string) (Stage5TLSRecord, error) {
	var record Stage5TLSRecord
	match := stage5TLSDetailRE.FindStringSubmatch(detail)
	if match == nil {
		return record, errors.New("installer journal stage5-tls record is not a provenance line: refusing to guess the certificate paths — finish or re-run the install, or pass --panel-tls-cert/--panel-tls-key")
	}
	record.Mode = match[1]
	record.Fingerprint = match[2]
	record.CertPath = match[4]
	record.KeyPath = match[5]
	if !filepath.IsAbs(record.CertPath) || !filepath.IsAbs(record.KeyPath) {
		return record, fmt.Errorf("installer journal stage5-tls record has non-absolute certificate paths: refusing to write them into panel.conf")
	}
	return record, nil
}

// requireJournalOwnedPath is the local-CLI path discipline for the
// installer journal (same rules as requireSecureOwnedPath, with
// journal-accurate errors): Lstat, dir/regular check, not accessible
// by group or others, owned by the local operator.
func requireJournalOwnedPath(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if directory {
		if !info.IsDir() {
			return errors.New("installer journal parent must be a directory")
		}
	} else if !info.Mode().IsRegular() {
		return errors.New("installer journal must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return errors.New("installer journal and parent must not be accessible by group or others")
	}
	return requireSecureOwner(info)
}
