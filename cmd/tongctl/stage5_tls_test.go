//go:build linux

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"math/big"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/auth"
	_ "modernc.org/sqlite"
)

// stage5JournalRow is one steps-table row for a journal fixture.
type stage5JournalRow struct {
	stepID string
	state  string
	detail string
}

// writeTestJournal builds an installer-journal fixture: the steps
// table (the installer's schema) with the given rows, the file 0600
// in a nested 0700 directory (t.TempDir() is group-accessible here,
// so the journal directory is always nested — the same discipline
// as the panel directory). It returns the journal path.
func writeTestJournal(t *testing.T, rows []stage5JournalRow) string {
	return writeTestJournalVersion(t, rows, "1")
}

// writeTestJournalVersion is writeTestJournal with the journal's
// schema_version controlled: the version is recorded in the meta
// table (the installer's F2 shape: key/value rows) — "" writes no
// meta table at all, standing in for a pre-version journal (N5:
// checkJournalSchemaVersion must refuse it).
func writeTestJournalVersion(t *testing.T, rows []stage5JournalRow, schemaVersion string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "installer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "journal.sqlite")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const schema = `CREATE TABLE steps (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		step_id TEXT NOT NULL,
		action TEXT NOT NULL,
		inverse TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
	)`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if schemaVersion != "" {
		const metaSchema = `CREATE TABLE meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`
		if _, err := db.Exec(metaSchema); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO meta (key, value) VALUES ('schema_version', ?)`, schemaVersion); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO steps(step_id, action, state, detail) VALUES(?,?,?,?)`,
			row.stepID, "test action", row.state, row.detail); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// stage5Detail renders a stage5-tls detail line in the installer's
// provenance format, via the auth provenance type (same format —
// the test proves the two agree by parsing it back).
func stage5Detail(t *testing.T, mode, certPath, keyPath string) string {
	t.Helper()
	return auth.OperatorCertProvenance{
		Mode:        mode,
		CertPath:    certPath,
		KeyPath:     keyPath,
		Fingerprint: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Subject:     "panel.example.com",
		Issuer:      "Test Tong Panel CA",
		ExpiresAt:   time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		ChainNote:   "chain verified to a trusted root",
	}.String()
}

// testStage5CA builds a test CA + leaf for the hostname (the same
// construction as the auth package's test helper) and writes the
// leaf cert (0644) + key (0600) into dir. It returns the cert path,
// key path, and the roots pool trusting the test CA.
func testStage5CA(t *testing.T, dir, hostname string) (certPath, keyPath string, roots *x509.CertPool) {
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
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "panel.crt")
	keyPath = filepath.Join(dir, "panel.key")
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	if err := os.WriteFile(certPath, leafPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, leafKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(caCert)
	return certPath, keyPath, roots
}

// testStage5SelfSigned writes a self-signed leaf + key for the
// hostname into dir (the lab shape): valid hostname and dates, but
// it signed itself, so the five checks must refuse it.
func testStage5SelfSigned(t *testing.T, dir, hostname string) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "self.crt")
	keyPath = filepath.Join(dir, "self.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestReadStage5TLSRecord(t *testing.T) {
	certPath := "/etc/tong-panel/tls/panel.crt"
	keyPath := "/etc/tong-panel/tls/panel.key"

	t.Run("operator record parses", func(t *testing.T) {
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", stage5Detail(t, "operator", certPath, keyPath)},
		})
		record, found, err := readStage5TLSRecord(journal)
		if err != nil || !found {
			t.Fatalf("record err=%v found=%v", err, found)
		}
		if record.Mode != "operator" || record.CertPath != certPath || record.KeyPath != keyPath {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("lab record parses", func(t *testing.T) {
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", stage5Detail(t, "lab-self-signed", certPath, keyPath)},
		})
		record, found, err := readStage5TLSRecord(journal)
		if err != nil || !found {
			t.Fatalf("record err=%v found=%v", err, found)
		}
		if record.Mode != "lab-self-signed" {
			t.Fatalf("mode = %q", record.Mode)
		}
	})

	t.Run("latest row wins", func(t *testing.T) {
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", stage5Detail(t, "operator", certPath, keyPath)},
			{"stage5-tls", "verified", stage5Detail(t, "lab-self-signed", "/other/cert", "/other/key")},
		})
		record, found, err := readStage5TLSRecord(journal)
		if err != nil || !found {
			t.Fatalf("record err=%v found=%v", err, found)
		}
		if record.Mode != "lab-self-signed" || record.CertPath != "/other/cert" {
			t.Fatalf("record = %+v, want the latest row", record)
		}
	})

	t.Run("no row", func(t *testing.T) {
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage4-vhost", "verified", "vhost written"},
		})
		_, found, err := readStage5TLSRecord(journal)
		if err != nil || found {
			t.Fatalf("record err=%v found=%v, want not found", err, found)
		}
	})

	for _, state := range []string{"planned", "applied", "failed", "rolled_back"} {
		t.Run("unverified row "+state, func(t *testing.T) {
			journal := writeTestJournal(t, []stage5JournalRow{
				{"stage5-tls", state, stage5Detail(t, "operator", certPath, keyPath)},
			})
			if _, _, err := readStage5TLSRecord(journal); err == nil {
				t.Fatalf("stage5-tls in state %q was accepted", state)
			}
		})
	}

	t.Run("malformed detail", func(t *testing.T) {
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", "not a provenance line"},
		})
		if _, _, err := readStage5TLSRecord(journal); err == nil {
			t.Fatal("malformed stage5-tls detail was accepted")
		}
	})

	t.Run("non-absolute path", func(t *testing.T) {
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", stage5Detail(t, "operator", "panel.crt", keyPath)},
		})
		if _, _, err := readStage5TLSRecord(journal); err == nil {
			t.Fatal("relative certificate path in the journal was accepted")
		}
	})

	t.Run("subject with a comma parses", func(t *testing.T) {
		detail := auth.OperatorCertProvenance{
			Mode:        "operator",
			CertPath:    certPath,
			KeyPath:     keyPath,
			Fingerprint: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Subject:     "Example, Inc",
			Issuer:      "Test CA, Ltd",
			ExpiresAt:   time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			ChainNote:   "chain verified to a trusted root",
		}.String()
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", detail},
		})
		record, found, err := readStage5TLSRecord(journal)
		if err != nil || !found || record.CertPath != certPath || record.KeyPath != keyPath {
			t.Fatalf("record err=%v found=%v record=%+v", err, found, record)
		}
	})

	t.Run("path with a comma parses", func(t *testing.T) {
		commaCert := "/etc/tong-panel/tls/a, b.crt"
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", stage5Detail(t, "operator", commaCert, keyPath)},
		})
		record, found, err := readStage5TLSRecord(journal)
		if err != nil || !found || record.CertPath != commaCert {
			t.Fatalf("record err=%v found=%v record=%+v", err, found, record)
		}
	})

	t.Run("group-accessible journal refused", func(t *testing.T) {
		journal := writeTestJournal(t, []stage5JournalRow{
			{"stage5-tls", "verified", stage5Detail(t, "operator", certPath, keyPath)},
		})
		if err := os.Chmod(journal, 0o640); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readStage5TLSRecord(journal); err == nil {
			t.Fatal("group-readable journal was accepted")
		}
	})

	t.Run("missing journal file", func(t *testing.T) {
		if _, _, err := readStage5TLSRecord(filepath.Join(t.TempDir(), "no-such-journal.sqlite")); err == nil {
			t.Fatal("missing journal was accepted")
		}
	})
}

func TestResolveSetupTLSFlags(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, roots := testStage5CA(t, dir, "panel.example.com")
	journal := writeTestJournal(t, []stage5JournalRow{
		{"stage5-tls", "verified", stage5Detail(t, "operator", "/journal/cert", "/journal/key")},
	})

	// Flags override the journal record and verify fresh (the test
	// pool stands in for the system pool).
	cert, key, note, err := resolveSetupTLS("https://panel.example.com", journal, true, certPath, keyPath, roots)
	if err != nil {
		t.Fatal(err)
	}
	if cert != certPath || key != keyPath {
		t.Fatalf("paths = %q %q, want the flag paths", cert, key)
	}
	if !strings.Contains(note, "sha256") || strings.Contains(note, "/journal/cert") {
		t.Fatalf("note = %q, want the verified provenance, not the journal paths", note)
	}

	// A self-signed pair fails the five checks.
	selfCert, selfKey := testStage5SelfSigned(t, dir, "panel.example.com")
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", journal, true, selfCert, selfKey, roots); err == nil {
		t.Fatal("self-signed flag certificate was accepted")
	}

	// A leaf from a CA that is not in the roots fails (F3).
	foreignDir := t.TempDir()
	foreignCert, foreignKey, _ := testStage5CA(t, foreignDir, "panel.example.com")
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", journal, true, foreignCert, foreignKey, roots); err == nil {
		t.Fatal("untrusted-CA flag certificate was accepted")
	}

	// A mismatched key fails.
	_, otherKey, _ := testStage5CA(t, t.TempDir(), "panel.example.com")
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", journal, true, certPath, otherKey, roots); err == nil {
		t.Fatal("mismatched flag key was accepted")
	}

	// A key at mode 0644 fails.
	looseKey := filepath.Join(dir, "loose.key")
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(looseKey, keyPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", journal, true, certPath, looseKey, roots); err == nil {
		t.Fatal("0644 flag key was accepted")
	}

	// A certificate for another hostname fails.
	otherCert, otherKeyPath, otherRoots := testStage5CA(t, t.TempDir(), "other.example.com")
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", journal, true, otherCert, otherKeyPath, otherRoots); err == nil {
		t.Fatal("certificate for another hostname was accepted")
	}
}

func TestResolveSetupTLSJournal(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, _ := testStage5CA(t, dir, "panel.example.com")
	journal := writeTestJournal(t, []stage5JournalRow{
		{"stage5-tls", "verified", stage5Detail(t, "operator", certPath, keyPath)},
	})
	cert, key, note, err := resolveSetupTLS("https://panel.example.com", journal, true, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cert != certPath || key != keyPath {
		t.Fatalf("paths = %q %q, want the journal paths", cert, key)
	}
	if !strings.Contains(note, "install journal") {
		t.Fatalf("note = %q, want the journal source named", note)
	}

	// The journal record's files must exist — a deleted certificate
	// fails closed instead of writing a dangling path.
	deletedDir := t.TempDir()
	deletedCert, deletedKey, _ := testStage5CA(t, deletedDir, "panel.example.com")
	deletedJournal := writeTestJournal(t, []stage5JournalRow{
		{"stage5-tls", "verified", stage5Detail(t, "operator", deletedCert, deletedKey)},
	})
	if err := os.Remove(deletedCert); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", deletedJournal, true, "", "", nil); err == nil {
		t.Fatal("journal record with a deleted certificate was accepted")
	}

	// A journal that exists but has no stage5-tls row refuses.
	emptyJournal := writeTestJournal(t, []stage5JournalRow{
		{"stage4-vhost", "verified", "vhost written"},
	})
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", emptyJournal, true, "", "", nil); err == nil {
		t.Fatal("journal without a stage5-tls record was accepted")
	}

	// A missing journal at the default path means no install has run:
	// setup proceeds without TLS keys and says so.
	missing := filepath.Join(t.TempDir(), "no-such-dir", "journal.sqlite")
	cert, key, note, err = resolveSetupTLS("https://panel.example.com", missing, false, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cert != "" || key != "" {
		t.Fatalf("paths = %q %q, want empty", cert, key)
	}
	if !strings.Contains(note, "No TLS certificate configured") {
		t.Fatalf("note = %q, want the no-TLS note", note)
	}

	// An explicitly passed --journal that does not exist refuses.
	if _, _, _, err := resolveSetupTLS("https://panel.example.com", missing, true, "", "", nil); err == nil {
		t.Fatal("explicitly passed missing journal was accepted")
	}
}

func TestLocalPanelSetupWritesJournalTLSKeys(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"operator", "lab-self-signed"} {
		t.Run(mode, func(t *testing.T) {
			dir := setupPanelDir(t, os.Geteuid())
			tlsDir := t.TempDir()
			certPath, keyPath, _ := testStage5CA(t, tlsDir, "panel.example.com")
			journal := writeTestJournal(t, []stage5JournalRow{
				{"stage5-tls", "verified", stage5Detail(t, mode, certPath, keyPath)},
			})
			args := append(setupArgs(dir, current.Username), "--journal", journal)
			var output bytes.Buffer
			if err := localPanelSetup(args, &output); err != nil {
				t.Fatal(err)
			}
			loaded, err := auth.LoadPanelConfig(filepath.Join(dir, "panel.conf"), os.Geteuid())
			if err != nil {
				t.Fatal(err)
			}
			if loaded.TLSCertPath != certPath || loaded.TLSKeyPath != keyPath {
				t.Fatalf("TLS paths = %q %q, want %q %q", loaded.TLSCertPath, loaded.TLSKeyPath, certPath, keyPath)
			}
			if !strings.Contains(output.String(), "install journal") {
				t.Fatalf("output does not name the journal source: %s", output.String())
			}
			// The header says the cert paths are written by setup,
			// not hand-edited.
			content, err := os.ReadFile(filepath.Join(dir, "panel.conf"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(content), "do not hand-edit them") {
				t.Fatalf("panel.conf header does not carry the cert-paths note:\n%s", content)
			}
			if !strings.Contains(string(content), "panel_tls_cert = "+certPath) ||
				!strings.Contains(string(content), "panel_tls_key = "+keyPath) {
				t.Fatalf("panel.conf does not carry the TLS keys:\n%s", content)
			}
		})
	}
}

func TestLocalPanelSetupRefusesJournalWithoutStage5(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := setupPanelDir(t, os.Geteuid())
	journal := writeTestJournal(t, []stage5JournalRow{
		{"stage4-vhost", "verified", "vhost written"},
	})
	args := append(setupArgs(dir, current.Username), "--journal", journal)
	var output bytes.Buffer
	if err := localPanelSetup(args, &output); err == nil {
		t.Fatal("setup accepted a journal without a stage5-tls record")
	}
	if strings.Contains(output.String(), "limiter_secret = ") {
		t.Fatal("refused setup printed a secret")
	}
	if _, err := os.Stat(filepath.Join(dir, "panel.conf")); !os.IsNotExist(err) {
		t.Fatal("refused setup wrote a config file")
	}
}

func TestLocalPanelSetupRefusesBadFlagCert(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// Half-supplied flags refuse.
	dir := setupPanelDir(t, os.Geteuid())
	var output bytes.Buffer
	args := append(setupArgs(dir, current.Username), "--panel-tls-cert", "/etc/tls/panel.crt")
	if err := localPanelSetup(args, &output); err == nil {
		t.Fatal("half-supplied TLS flags were accepted")
	}
	// A self-signed pair refuses against the system pool (check 4 —
	// the failure does not depend on the roots).
	tlsDir := t.TempDir()
	selfCert, selfKey := testStage5SelfSigned(t, tlsDir, "panel.example.com")
	args = append(setupArgs(dir, current.Username), "--panel-tls-cert", selfCert, "--panel-tls-key", selfKey)
	output.Reset()
	if err := localPanelSetup(args, &output); err == nil {
		t.Fatal("self-signed flag certificate was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "panel.conf")); !os.IsNotExist(err) {
		t.Fatal("refused setup wrote a config file")
	}
}

// TestCheckJournalSchemaVersion is the N5 unit test (TP2 round 37,
// Comment A): the journal's meta table is read at journal open and
// a missing/mismatched schema_version fails closed; the
// package-version half is explicitly NOT checked (the fixture writes
// no package_version row at all, and the correct-version case passes
// without one).
func TestCheckJournalSchemaVersion(t *testing.T) {
	// The current version passes.
	good := writeTestJournalVersion(t, nil, "1")
	if err := checkJournalSchemaVersion(good); err != nil {
		t.Fatalf("version 1 journal: %v", err)
	}
	// A different version fails closed, naming the recorded version.
	bad := writeTestJournalVersion(t, nil, "2")
	err := checkJournalSchemaVersion(bad)
	if err == nil || !strings.Contains(err.Error(), "schema version 2") {
		t.Fatalf("version 2 journal error = %v, want a schema-version mismatch refusal", err)
	}
	// No meta table at all (a pre-version journal) fails closed.
	unversioned := writeTestJournalVersion(t, nil, "")
	if err := checkJournalSchemaVersion(unversioned); err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("unversioned journal error = %v, want a schema_version refusal", err)
	}
	// Meta table present but no schema_version row: the same refusal.
	empty := writeTestJournalVersion(t, nil, "1")
	db, err := sql.Open("sqlite", "file:"+empty+"?mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM meta WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkJournalSchemaVersion(empty); err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("empty-meta journal error = %v, want a schema_version refusal", err)
	}
	// A missing journal file fails closed on the path discipline.
	if err := checkJournalSchemaVersion(filepath.Join(t.TempDir(), "no-such-journal.sqlite")); err == nil {
		t.Fatal("missing journal must be refused")
	}
}
