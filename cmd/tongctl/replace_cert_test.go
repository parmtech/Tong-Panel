//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
)

// replaceFixture is a complete install for replace-panel-cert tests:
// a valid panel.conf + secrets file, a vhost serving the old pair,
// and an install journal with a stage5-tls row. The old pair is a
// lab self-signed certificate; the new pair is a CA-signed leaf
// from testStage5CA (its roots pool is passed to the command, the
// way production passes nil for the system pool).
type replaceFixture struct {
	dir       string // 0700 panel dir (config, secrets, vhost)
	config    string
	secrets   string
	dbPath    string // panel database (migrations applied, one owner tenant — the audit writes under it)
	journal   string
	vhost     string
	oldCert   string
	oldKey    string
	newCert   string
	newKey    string
	roots     *x509.CertPool
	oldFP     string // the old certificate's real SHA-256 fingerprint
	origConf  []byte
	origVhost []byte
}

func newReplaceFixture(t *testing.T, journalMode string) *replaceFixture {
	return newReplaceFixtureVersion(t, journalMode, "1")
}

// newReplaceFixtureVersion is newReplaceFixture with the journal's
// schema_version controlled — "" writes no meta table at all, for
// the N5 pre-version-journal tests.
func newReplaceFixtureVersion(t *testing.T, journalMode string, schemaVersion string) *replaceFixture {
	t.Helper()
	dir := setupPanelDir(t, os.Geteuid())
	hostname := "panel.example.com"

	oldCert, oldKey := testStage5SelfSigned(t, dir, hostname)
	newCert, newKey, roots := testStage5CA(t, dir, hostname)

	// The secrets file: three base64 32-byte secrets (the loader's
	// format — the same values the auth package's fixture uses).
	encode := func(b byte) string {
		raw := make([]byte, 32)
		for i := range raw {
			raw[i] = b
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	secrets := filepath.Join(dir, "auth-secrets")
	if err := os.WriteFile(secrets, []byte(
		"limiter_secret = "+encode(0x11)+"\n"+
			"totp_key = "+encode(0x22)+"\n"+
			"recovery_pepper = "+encode(0x33)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	config := filepath.Join(dir, "panel.conf")
	dbPath := filepath.Join(dir, "panel.db")
	// The panel database: migrations applied, one owner tenant, so
	// the command's audit write has a tenant to audit under (the
	// audit FK requires an existing tenant).
	db, err := database.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"INSERT INTO tenants(id, name) VALUES('tenant-a', 'Acme Panel')",
		"INSERT INTO identities(id, username) VALUES('user-a', 'alice')",
		"INSERT INTO memberships(tenant_id, identity_id, role) VALUES('tenant-a', 'user-a', 'owner')",
	} {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	configBody := "public_origin = https://panel.example.com\n" +
		"trusted_proxies = 127.0.0.1\n" +
		"database_path = " + dbPath + "\n" +
		"listen_address = 127.0.0.1:8090\n" +
		"secrets_file = " + secrets + "\n" +
		"# panel_tls_cert and panel_tls_key are written by `tongctl setup` — do not hand-edit them.\n" +
		"panel_tls_cert = " + oldCert + "\n" +
		"panel_tls_key = " + oldKey + "\n"
	if err := os.WriteFile(config, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// The vhost as the installer renders it (PanelNginxVhost):
	// the two ssl_certificate lines carry the old paths.
	vhost := filepath.Join(dir, "tong-panel")
	vhostBody := "server {\n" +
		"    listen 80;\n" +
		"    server_name panel.example.com;\n" +
		"    location / {\n" +
		"        return 308 https://$host$request_uri;\n" +
		"    }\n" +
		"}\n\n" +
		"server {\n" +
		"    listen 443 ssl;\n" +
		"    server_name panel.example.com;\n" +
		"    ssl_certificate " + oldCert + ";\n" +
		"    ssl_certificate_key " + oldKey + ";\n" +
		"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
		"    ssl_session_tickets off;\n" +
		"    location / {\n" +
		"        proxy_pass http://127.0.0.1:8090;\n" +
		"        proxy_set_header Host $host;\n" +
		"        proxy_set_header X-Forwarded-Proto https;\n" +
		"    }\n" +
		"}\n"
	if err := os.WriteFile(vhost, []byte(vhostBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// The journal's stage5-tls row, with the old certificate's REAL
	// fingerprint (described from the file, not the fixed fake the
	// stage5Detail helper uses), so the replaces record is exact.
	oldPEM, err := os.ReadFile(oldCert)
	if err != nil {
		t.Fatal(err)
	}
	oldProv, err := auth.DescribeCertificate(oldPEM)
	if err != nil {
		t.Fatal(err)
	}
	detail := auth.OperatorCertProvenance{
		Mode:        journalMode,
		CertPath:    oldCert,
		KeyPath:     oldKey,
		Fingerprint: oldProv.Fingerprint,
		Subject:     oldProv.Subject,
		Issuer:      oldProv.Issuer,
		ExpiresAt:   oldProv.ExpiresAt,
		ChainNote:   "self-signed (lab-only) — must be replaced before production use",
	}.String()
	journal := writeTestJournalVersion(t, []stage5JournalRow{
		{stepID: "stage5-tls", state: "verified", detail: detail},
	}, schemaVersion)

	f := &replaceFixture{
		dir: dir, config: config, secrets: secrets, dbPath: dbPath, journal: journal,
		vhost: vhost, oldCert: oldCert, oldKey: oldKey,
		newCert: newCert, newKey: newKey, roots: roots,
		oldFP: oldProv.Fingerprint,
	}
	f.origConf, err = os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	f.origVhost, err = os.ReadFile(vhost)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// args builds the flag list for a replace run against the fixture.
func (f *replaceFixture) args(cert, key string) []string {
	return []string{
		"--cert", cert, "--key", key,
		"--config", f.config, "--journal", f.journal, "--vhost", f.vhost,
	}
}

// nginxStub records nginx calls and fails the named one ("" = all
// succeed). onReload, when set, runs on the reload call — a test
// hook for failing the command after the reload (for example by
// removing the journal, so the journal append fails). It stands in
// for the nginx binary, which the sandbox does not have.
type nginxStub struct {
	calls    []string
	failAt   string
	onReload func()
}

func (s *nginxStub) run(ctx context.Context, args ...string) (string, error) {
	call := strings.Join(args, " ")
	s.calls = append(s.calls, call)
	if call == "-s reload" && s.onReload != nil {
		s.onReload()
	}
	if s.failAt != "" && call == s.failAt {
		return "stubbed nginx failure", errors.New("nginx failed (stubbed)")
	}
	return "", nil
}

func installNginxStub(t *testing.T, failAt string) *nginxStub {
	t.Helper()
	stub := &nginxStub{failAt: failAt}
	orig := runNginxCommand
	runNginxCommand = stub.run
	t.Cleanup(func() { runNginxCommand = orig })
	return stub
}

// journalRows reads the journal's steps for stepID, latest first.
func journalRows(t *testing.T, journalPath, stepID string) []struct {
	state, detail string
} {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+journalPath+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(context.Background(),
		"SELECT state, detail FROM steps WHERE step_id=? ORDER BY seq DESC", stepID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []struct {
		state, detail string
	}
	for rows.Next() {
		var r struct {
			state, detail string
		}
		if err := rows.Scan(&r.state, &r.detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// auditRow is one audit_events row for an action, in insertion order.
type auditRow struct {
	subject, actorKind, actorRef string
}

// auditRows reads the panel database's audit rows for action, oldest
// first.
func auditRows(t *testing.T, dbPath, action string) []auditRow {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(context.Background(),
		"SELECT subject_id, actor_kind, actor_ref FROM audit_events WHERE action=? ORDER BY created_at", action)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.subject, &r.actorKind, &r.actorRef); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// auditCount returns the number of audit rows for action.
func auditCount(t *testing.T, dbPath, action string) int {
	t.Helper()
	return len(auditRows(t, dbPath, action))
}

func TestReplacePanelCertLabToProduction(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "")

	var out bytes.Buffer
	if err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots); err != nil {
		t.Fatalf("replace lab certificate: %v", err)
	}

	// panel.conf now names the new pair (loader round-trip), with
	// its mode + owner preserved and no temp files left behind.
	cfg, err := auth.LoadPanelConfig(f.config, os.Geteuid())
	if err != nil {
		t.Fatalf("rewritten panel.conf failed to load: %v", err)
	}
	if cfg.TLSCertPath != f.newCert || cfg.TLSKeyPath != f.newKey {
		t.Fatalf("panel.conf cert = %s / %s, want %s / %s", cfg.TLSCertPath, cfg.TLSKeyPath, f.newCert, f.newKey)
	}
	if info, err := os.Stat(f.config); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("panel.conf mode = %v, want 0600", info.Mode())
	}
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".replace-panel-cert-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}

	// The vhost serves the new pair; every other byte is unchanged.
	vhost, err := os.ReadFile(f.vhost)
	if err != nil {
		t.Fatal(err)
	}
	wantVhost, err := replaceVhostCertLines(f.origVhost, f.newCert, f.newKey)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(vhost, wantVhost) {
		t.Fatalf("vhost differs from the expected rewrite:\n%s", vhost)
	}

	// nginx -t, then reload, in that order — and nothing else.
	if len(stub.calls) != 2 || stub.calls[0] != "-t" || stub.calls[1] != "-s reload" {
		t.Fatalf("nginx calls = %v, want [-t, -s reload]", stub.calls)
	}

	// The journal records the replacement: new provenance + what
	// it replaces + the lab-only transition.
	rows := journalRows(t, f.journal, replaceCertStepID)
	if len(rows) != 1 || rows[0].state != "verified" {
		t.Fatalf("journal replacement rows = %+v, want one verified row", rows)
	}
	newPEM, err := os.ReadFile(f.newCert)
	if err != nil {
		t.Fatal(err)
	}
	newProv, err := auth.DescribeCertificate(newPEM)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"sha256 " + newProv.Fingerprint,
		"replaces sha256 " + f.oldFP + " (lab-self-signed)",
		"install is now production (lab-only marking cleared)",
	} {
		if !strings.Contains(rows[0].detail, want) {
			t.Fatalf("journal detail %q must contain %q", rows[0].detail, want)
		}
	}

	// The success is audited: one auth.panel_cert_replaced row, a
	// system event naming the new certificate's fingerprint, and no
	// audit warning in the output.
	replaced := auditRows(t, f.dbPath, auditActionPanelCertReplaced)
	if len(replaced) != 1 || replaced[0].subject != newProv.Fingerprint || replaced[0].actorKind != "system" || replaced[0].actorRef != "auth.panel_cert" {
		t.Fatalf("audit rows = %+v, want one system auth.panel_cert_replaced row for the new fingerprint", replaced)
	}
	if auditCount(t, f.dbPath, auditActionPanelCertReplaceFailed) != 0 {
		t.Fatal("a successful replacement must not write a failure audit row")
	}
	if strings.Contains(out.String(), "could not be written to the audit log") {
		t.Fatalf("output %q must not carry an audit warning on success", out.String())
	}

	// The report names the transition and that the daemon was not
	// restarted.
	for _, want := range []string{"Panel certificate replaced", "lab-only marking cleared", "daemon was not restarted"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output %q must contain %q", out.String(), want)
		}
	}
}

func TestReplacePanelCertRefusesSelfSigned(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "")

	badDir := filepath.Join(t.TempDir(), "bad")
	if err := os.MkdirAll(badDir, 0o700); err != nil {
		t.Fatal(err)
	}
	badCert, badKey := testStage5SelfSigned(t, badDir, "panel.example.com")
	var out bytes.Buffer
	err := localReplacePanelCert(f.args(badCert, badKey), &out, f.roots)
	if err == nil {
		t.Fatal("self-signed replacement must be refused")
	}
	if !strings.Contains(err.Error(), "self-signed") {
		t.Fatalf("error %q must name the self-signed failure", err)
	}

	// Nothing changed: panel.conf + vhost byte-identical, nginx
	// never called.
	conf, _ := os.ReadFile(f.config)
	if !bytes.Equal(conf, f.origConf) {
		t.Fatal("panel.conf changed on a refused replacement")
	}
	vhost, _ := os.ReadFile(f.vhost)
	if !bytes.Equal(vhost, f.origVhost) {
		t.Fatal("vhost changed on a refused replacement")
	}
	if len(stub.calls) != 0 {
		t.Fatalf("nginx calls = %v, want none", stub.calls)
	}

	// N1 option (a): a refused replacement writes NO journal row —
	// the failure is audited, not journaled, so a later install run
	// is never poisoned by a "failed" panel-cert-replaced row.
	if rows := journalRows(t, f.journal, replaceCertStepID); len(rows) != 0 {
		t.Fatalf("journal replacement rows = %+v, want none (a refused replacement journals nothing)", rows)
	}
	// The failure is audited: one auth.panel_cert_replace_failed
	// row naming the attempted certificate (the self-signed cert
	// parses, so its fingerprint is the subject), as a system event.
	badPEM, err := os.ReadFile(badCert)
	if err != nil {
		t.Fatal(err)
	}
	badProv, err := auth.DescribeCertificate(badPEM)
	if err != nil {
		t.Fatal(err)
	}
	failed := auditRows(t, f.dbPath, auditActionPanelCertReplaceFailed)
	if len(failed) != 1 || failed[0].subject != badProv.Fingerprint || failed[0].actorKind != "system" || failed[0].actorRef != "auth.panel_cert" {
		t.Fatalf("audit rows = %+v, want one system auth.panel_cert_replace_failed row for the attempted fingerprint", failed)
	}
	if auditCount(t, f.dbPath, auditActionPanelCertReplaced) != 0 {
		t.Fatal("a refused replacement must not write a success audit row")
	}
}

// TestReplacePanelCertFailedReplacementLeavesNoFailedRow is the N1
// regression test (TP2 round 37, Comment A): a failed replacement
// leaves NO "failed" panel-cert-replaced row in the journal, and the
// next run is unaffected — a successful replacement on the same
// install then proceeds and journals its verified row. The journal
// state asserted here is exactly what the installer's Complete()
// reads (it judges ALL step IDs), so zero failed rows for this step
// is what "the next install run is unaffected" means.
func TestReplacePanelCertFailedReplacementLeavesNoFailedRow(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "")

	// A refused replacement (self-signed new pair): the error names
	// the refusal, nothing on disk changes, nginx never runs.
	badDir := filepath.Join(t.TempDir(), "bad")
	if err := os.MkdirAll(badDir, 0o700); err != nil {
		t.Fatal(err)
	}
	badCert, badKey := testStage5SelfSigned(t, badDir, "panel.example.com")
	var out bytes.Buffer
	if err := localReplacePanelCert(f.args(badCert, badKey), &out, f.roots); err == nil {
		t.Fatal("self-signed replacement must be refused")
	}
	if len(stub.calls) != 0 {
		t.Fatalf("nginx calls = %v, want none", stub.calls)
	}

	// No panel-cert-replaced row at all — in particular no "failed"
	// one — and exactly one failure audit row.
	if rows := journalRows(t, f.journal, replaceCertStepID); len(rows) != 0 {
		t.Fatalf("journal replacement rows after the refusal = %+v, want none", rows)
	}
	if n := auditCount(t, f.dbPath, auditActionPanelCertReplaceFailed); n != 1 {
		t.Fatalf("failure audit rows after the refusal = %d, want 1", n)
	}

	// The next run — a successful replacement on the same install —
	// is unaffected: it succeeds and journals its verified row.
	if err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots); err != nil {
		t.Fatalf("replacement after a failed one: %v", err)
	}
	if len(stub.calls) != 2 || stub.calls[0] != "-t" || stub.calls[1] != "-s reload" {
		t.Fatalf("nginx calls = %v, want [-t, -s reload]", stub.calls)
	}
	rows := journalRows(t, f.journal, replaceCertStepID)
	if len(rows) != 1 || rows[0].state != "verified" {
		t.Fatalf("journal replacement rows after the success = %+v, want one verified row", rows)
	}
	for _, row := range rows {
		if row.state == "failed" {
			t.Fatalf("journal still holds a failed panel-cert-replaced row: %+v", row)
		}
	}
	if n := auditCount(t, f.dbPath, auditActionPanelCertReplaced); n != 1 {
		t.Fatalf("success audit rows = %d, want 1", n)
	}
	if n := auditCount(t, f.dbPath, auditActionPanelCertReplaceFailed); n != 1 {
		t.Fatalf("failure audit rows = %d, want 1 (the earlier refusal only)", n)
	}
}

// TestReplacePanelCertRefusesJournalWithoutSchemaVersion is the N5
// test (TP2 round 37, Comment A): a journal with steps but no
// schema_version — a pre-version journal — is refused at journal
// open, before any file mutation. The refusal happens after
// panel.conf loads, so it is audited; it happens before the old
// record is read and before the new certificate is described, so
// no fingerprint was known yet and the audit subject is "none".
func TestReplacePanelCertRefusesJournalWithoutSchemaVersion(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixtureVersion(t, "lab-self-signed", "")
	stub := installNginxStub(t, "")
	var out bytes.Buffer
	err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots)
	if err == nil {
		t.Fatal("replacement against an unversioned journal must be refused")
	}
	if !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("error %q must name the missing schema_version", err)
	}
	conf, _ := os.ReadFile(f.config)
	if !bytes.Equal(conf, f.origConf) {
		t.Fatal("panel.conf changed on a refused replacement")
	}
	vhost, _ := os.ReadFile(f.vhost)
	if !bytes.Equal(vhost, f.origVhost) {
		t.Fatal("vhost changed on a refused replacement")
	}
	if len(stub.calls) != 0 {
		t.Fatalf("nginx calls = %v, want none", stub.calls)
	}
	if rows := journalRows(t, f.journal, replaceCertStepID); len(rows) != 0 {
		t.Fatalf("journal replacement rows = %+v, want none", rows)
	}
	failed := auditRows(t, f.dbPath, auditActionPanelCertReplaceFailed)
	if len(failed) != 1 || failed[0].subject != "none" || failed[0].actorKind != "system" || failed[0].actorRef != "auth.panel_cert" {
		t.Fatalf("audit rows = %+v, want one system auth.panel_cert_replace_failed row with subject \"none\"", failed)
	}
	if auditCount(t, f.dbPath, auditActionPanelCertReplaced) != 0 {
		t.Fatal("a refused replacement must not write a success audit row")
	}
}

// TestReplacePanelCertRefusesJournalSchemaVersionMismatch is the
// N5 mismatch test (TP2 round 37, Comment A): a journal written
// against another schema version is refused at journal open, before
// any file mutation, and the refusal is audited with subject "none"
// (no fingerprint was known yet — see the test above).
func TestReplacePanelCertRefusesJournalSchemaVersionMismatch(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixtureVersion(t, "lab-self-signed", "2")
	stub := installNginxStub(t, "")
	var out bytes.Buffer
	err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots)
	if err == nil {
		t.Fatal("replacement against a mismatched-version journal must be refused")
	}
	if !strings.Contains(err.Error(), "schema version 2") {
		t.Fatalf("error %q must name the recorded schema version", err)
	}
	conf, _ := os.ReadFile(f.config)
	if !bytes.Equal(conf, f.origConf) {
		t.Fatal("panel.conf changed on a refused replacement")
	}
	vhost, _ := os.ReadFile(f.vhost)
	if !bytes.Equal(vhost, f.origVhost) {
		t.Fatal("vhost changed on a refused replacement")
	}
	if len(stub.calls) != 0 {
		t.Fatalf("nginx calls = %v, want none", stub.calls)
	}
	if rows := journalRows(t, f.journal, replaceCertStepID); len(rows) != 0 {
		t.Fatalf("journal replacement rows = %+v, want none", rows)
	}
	failed := auditRows(t, f.dbPath, auditActionPanelCertReplaceFailed)
	if len(failed) != 1 || failed[0].subject != "none" || failed[0].actorKind != "system" || failed[0].actorRef != "auth.panel_cert" {
		t.Fatalf("audit rows = %+v, want one system auth.panel_cert_replace_failed row with subject \"none\"", failed)
	}
	if auditCount(t, f.dbPath, auditActionPanelCertReplaced) != 0 {
		t.Fatal("a refused replacement must not write a success audit row")
	}
}

func TestReplacePanelCertRefusesVhostMismatch(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "")

	// The vhost serves different paths than panel.conf configures
	// (an operator hand-edit, or a stale vhost): refuse, do not
	// guess which is current.
	mismatched, err := replaceVhostCertLines(f.origVhost, "/etc/tong-panel/tls/other.crt", "/etc/tong-panel/tls/other.key")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.vhost, mismatched, 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots)
	if err == nil {
		t.Fatal("vhost/config mismatch must be refused")
	}
	if !strings.Contains(err.Error(), "reconcile them by hand") {
		t.Fatalf("error %q must name the mismatch", err)
	}
	conf, _ := os.ReadFile(f.config)
	if !bytes.Equal(conf, f.origConf) {
		t.Fatal("panel.conf changed on a refused replacement")
	}
	if len(stub.calls) != 0 {
		t.Fatalf("nginx calls = %v, want none", stub.calls)
	}
	if rows := journalRows(t, f.journal, replaceCertStepID); len(rows) != 0 {
		t.Fatalf("journal rows = %+v, want none (a pre-write refusal is not a replacement attempt)", rows)
	}
	// The refusal is audited (the config had loaded, so the
	// database path was known): one failure row naming the
	// attempted new certificate (verification had succeeded, so
	// its fingerprint is the subject).
	newPEM, err := os.ReadFile(f.newCert)
	if err != nil {
		t.Fatal(err)
	}
	newProv, err := auth.DescribeCertificate(newPEM)
	if err != nil {
		t.Fatal(err)
	}
	failed := auditRows(t, f.dbPath, auditActionPanelCertReplaceFailed)
	if len(failed) != 1 || failed[0].subject != newProv.Fingerprint {
		t.Fatalf("audit rows = %+v, want one auth.panel_cert_replace_failed row for the new fingerprint", failed)
	}
}

func TestReplacePanelCertRollsBackOnReloadFailure(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "-s reload")

	var out bytes.Buffer
	err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots)
	if err == nil {
		t.Fatal("reload failure must fail the command")
	}
	if !strings.Contains(err.Error(), "nginx reload failed") || !strings.Contains(err.Error(), "restored") {
		t.Fatalf("error %q must name the reload failure and the restore", err)
	}

	// Both files are back to their original bytes.
	conf, _ := os.ReadFile(f.config)
	if !bytes.Equal(conf, f.origConf) {
		t.Fatal("panel.conf was not restored after the reload failure")
	}
	vhost, _ := os.ReadFile(f.vhost)
	if !bytes.Equal(vhost, f.origVhost) {
		t.Fatal("vhost was not restored after the reload failure")
	}

	// The reload failed, so the old certificate was never un-served
	// and the rollback needs no second reload: exactly -t + reload.
	if len(stub.calls) != 2 || stub.calls[0] != "-t" || stub.calls[1] != "-s reload" {
		t.Fatalf("nginx calls = %v, want [-t, -s reload]", stub.calls)
	}

	// N1 option (a): the rolled-back replacement writes NO journal
	// row — the failure is audited, not journaled.
	if rows := journalRows(t, f.journal, replaceCertStepID); len(rows) != 0 {
		t.Fatalf("journal replacement rows = %+v, want none (a rolled-back replacement journals nothing)", rows)
	}
	newPEM, err := os.ReadFile(f.newCert)
	if err != nil {
		t.Fatal(err)
	}
	newProv, err := auth.DescribeCertificate(newPEM)
	if err != nil {
		t.Fatal(err)
	}
	failed := auditRows(t, f.dbPath, auditActionPanelCertReplaceFailed)
	if len(failed) != 1 || failed[0].subject != newProv.Fingerprint {
		t.Fatalf("audit rows = %+v, want one auth.panel_cert_replace_failed row for the new fingerprint", failed)
	}
}

func TestReplacePanelCertRollsBackOnJournalFailure(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "")

	// The journal disappears after the reload (simulating the
	// journal becoming unavailable mid-command — a disk failure,
	// another process removing it): the replacement is live, the
	// journal append fails, and the command must roll everything
	// back, including re-serving the old certificate. (A chmod
	// cannot make the file unwritable here: the tests run as root,
	// and root bypasses file permissions.)
	stub.onReload = func() { os.Remove(f.journal) }

	var out bytes.Buffer
	err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots)
	if err == nil {
		t.Fatal("journal failure must fail the command")
	}
	if !strings.Contains(err.Error(), "journal") || !strings.Contains(err.Error(), "restored") {
		t.Fatalf("error %q must name the journal failure and the restore", err)
	}
	conf, _ := os.ReadFile(f.config)
	if !bytes.Equal(conf, f.origConf) {
		t.Fatal("panel.conf was not restored after the journal failure")
	}
	vhost, _ := os.ReadFile(f.vhost)
	if !bytes.Equal(vhost, f.origVhost) {
		t.Fatal("vhost was not restored after the journal failure")
	}

	// The new certificate WAS reloaded, so the rollback reloads
	// nginx again to re-serve the old one: -t, reload, -t, reload.
	if len(stub.calls) != 4 || stub.calls[0] != "-t" || stub.calls[1] != "-s reload" || stub.calls[2] != "-t" || stub.calls[3] != "-s reload" {
		t.Fatalf("nginx calls = %v, want [-t, -s reload, -t, -s reload]", stub.calls)
	}

	// The journal is gone, so no journal row can exist — but the
	// failure is still audited (the panel database survives): one
	// failure row naming the attempted new certificate.
	newPEM, err := os.ReadFile(f.newCert)
	if err != nil {
		t.Fatal(err)
	}
	newProv, err := auth.DescribeCertificate(newPEM)
	if err != nil {
		t.Fatal(err)
	}
	failed := auditRows(t, f.dbPath, auditActionPanelCertReplaceFailed)
	if len(failed) != 1 || failed[0].subject != newProv.Fingerprint {
		t.Fatalf("audit rows = %+v, want one auth.panel_cert_replace_failed row for the new fingerprint", failed)
	}
}

func TestReplacePanelCertNoStage5RecordProceeds(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "")

	// No stage5-tls row at all (the keys were written from flags
	// at setup): the replacement still proceeds, describing the
	// old certificate from the configured files.
	journal := writeTestJournal(t, nil)
	var out bytes.Buffer
	args := []string{
		"--cert", f.newCert, "--key", f.newKey,
		"--config", f.config, "--journal", journal, "--vhost", f.vhost,
	}
	if err := localReplacePanelCert(args, &out, f.roots); err != nil {
		t.Fatalf("replace without a stage5-tls record: %v", err)
	}
	if len(stub.calls) != 2 {
		t.Fatalf("nginx calls = %v, want [-t, -s reload]", stub.calls)
	}
	rows := journalRows(t, journal, replaceCertStepID)
	if len(rows) != 1 || rows[0].state != "verified" {
		t.Fatalf("journal replacement rows = %+v, want one verified row", rows)
	}
	if !strings.Contains(rows[0].detail, "replaces sha256 "+f.oldFP) || !strings.Contains(rows[0].detail, "no stage5-tls record") {
		t.Fatalf("journal detail %q must cite the old fingerprint and the missing record", rows[0].detail)
	}
	// The success is audited under the owner tenant.
	newPEM, err := os.ReadFile(f.newCert)
	if err != nil {
		t.Fatal(err)
	}
	newProv, err := auth.DescribeCertificate(newPEM)
	if err != nil {
		t.Fatal(err)
	}
	replaced := auditRows(t, f.dbPath, auditActionPanelCertReplaced)
	if len(replaced) != 1 || replaced[0].subject != newProv.Fingerprint {
		t.Fatalf("audit rows = %+v, want one auth.panel_cert_replaced row for the new fingerprint", replaced)
	}
}

func TestReplacePanelCertProductionRotation(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "operator")
	stub := installNginxStub(t, "")

	var out bytes.Buffer
	if err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots); err != nil {
		t.Fatalf("replace production certificate: %v", err)
	}
	if len(stub.calls) != 2 {
		t.Fatalf("nginx calls = %v, want [-t, -s reload]", stub.calls)
	}
	rows := journalRows(t, f.journal, replaceCertStepID)
	if len(rows) != 1 || rows[0].state != "verified" {
		t.Fatalf("journal replacement rows = %+v, want one verified row", rows)
	}
	if !strings.Contains(rows[0].detail, "certificate rotated") || strings.Contains(rows[0].detail, "lab-only") {
		t.Fatalf("journal detail %q must say rotated, not lab-only", rows[0].detail)
	}
	// The rotation is audited.
	newPEM, err := os.ReadFile(f.newCert)
	if err != nil {
		t.Fatal(err)
	}
	newProv, err := auth.DescribeCertificate(newPEM)
	if err != nil {
		t.Fatal(err)
	}
	replaced := auditRows(t, f.dbPath, auditActionPanelCertReplaced)
	if len(replaced) != 1 || replaced[0].subject != newProv.Fingerprint {
		t.Fatalf("audit rows = %+v, want one auth.panel_cert_replaced row for the new fingerprint", replaced)
	}
}

func TestReplacePanelCertRefusals(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "yes")
	f := newReplaceFixture(t, "lab-self-signed")
	stub := installNginxStub(t, "")

	// Missing journal: refused, nothing changed.
	var out bytes.Buffer
	err := localReplacePanelCert([]string{
		"--cert", f.newCert, "--key", f.newKey,
		"--config", f.config, "--journal", filepath.Join(f.dir, "no-such-journal.sqlite"), "--vhost", f.vhost,
	}, &out, f.roots)
	if err == nil || !strings.Contains(err.Error(), "journal not found") {
		t.Fatalf("missing journal error = %v, want a journal-not-found refusal", err)
	}

	// Same certificate (same paths): a no-op, refused.
	err = localReplacePanelCert(f.args(f.oldCert, f.oldKey), &out, f.roots)
	if err == nil || !strings.Contains(err.Error(), "nothing to replace") {
		t.Fatalf("same-certificate error = %v, want a nothing-to-replace refusal", err)
	}

	// New key at the wrong mode (0644): refused by the five checks.
	badKey := filepath.Join(f.dir, "bad.key")
	newKeyPEM, err := os.ReadFile(f.newKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badKey, newKeyPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	err = localReplacePanelCert(f.args(f.newCert, badKey), &out, f.roots)
	if err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("bad key mode error = %v, want a 0600 refusal", err)
	}

	// Missing flags: usage error.
	err = localReplacePanelCert([]string{"--cert", f.newCert}, &out, f.roots)
	if err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("missing-flag error = %v, want a usage error", err)
	}

	conf, _ := os.ReadFile(f.config)
	if !bytes.Equal(conf, f.origConf) {
		t.Fatal("panel.conf changed across the refusals")
	}
	vhost, _ := os.ReadFile(f.vhost)
	if !bytes.Equal(vhost, f.origVhost) {
		t.Fatal("vhost changed across the refusals")
	}
	if len(stub.calls) != 0 {
		t.Fatalf("nginx calls = %v, want none", stub.calls)
	}

	// The three post-config refusals (missing journal, same
	// certificate, bad key mode) are each audited once as failures;
	// the missing-flags usage error happens before the config loads,
	// so it has no database to audit into and writes no row. No
	// journal row is written by any refusal.
	if rows := journalRows(t, f.journal, replaceCertStepID); len(rows) != 0 {
		t.Fatalf("journal rows = %+v, want none", rows)
	}
	if n := auditCount(t, f.dbPath, auditActionPanelCertReplaceFailed); n != 3 {
		t.Fatalf("failure audit rows = %d, want 3 (one per post-config refusal)", n)
	}
	if n := auditCount(t, f.dbPath, auditActionPanelCertReplaced); n != 0 {
		t.Fatalf("success audit rows = %d, want 0", n)
	}
}

func TestReplacePanelCertRequiresOptIn(t *testing.T) {
	t.Setenv(replaceCertOptInEnv, "")
	f := newReplaceFixture(t, "lab-self-signed")
	var out bytes.Buffer
	err := localReplacePanelCert(f.args(f.newCert, f.newKey), &out, f.roots)
	if err == nil || !strings.Contains(err.Error(), "opt-in") {
		t.Fatalf("error = %v, want an opt-in refusal", err)
	}
}

func TestParseAndReplaceVhostCertLines(t *testing.T) {
	vhost := "server {\n    listen 443 ssl;\n    ssl_certificate /old/cert.crt;\n    ssl_certificate_key /old/key.key;\n    location / {\n        proxy_pass http://127.0.0.1:8090;\n    }\n}\n"
	cert, key, err := parseVhostCertLines([]byte(vhost))
	if err != nil {
		t.Fatal(err)
	}
	if cert != "/old/cert.crt" || key != "/old/key.key" {
		t.Fatalf("parsed cert/key = %s / %s", cert, key)
	}
	replaced, err := replaceVhostCertLines([]byte(vhost), "/new/cert.crt", "/new/key.key")
	if err != nil {
		t.Fatal(err)
	}
	want := "server {\n    listen 443 ssl;\n    ssl_certificate /new/cert.crt;\n    ssl_certificate_key /new/key.key;\n    location / {\n        proxy_pass http://127.0.0.1:8090;\n    }\n}\n"
	if string(replaced) != want {
		t.Fatalf("rewritten vhost = %q, want %q", replaced, want)
	}

	// No cert lines: refused. Two cert lines: refused.
	if _, _, err := parseVhostCertLines([]byte("server {\n}\n")); err == nil {
		t.Fatal("vhost without cert lines must be refused")
	}
	if _, err := replaceVhostCertLines([]byte(vhost+vhost), "/new/cert.crt", "/new/key.key"); err == nil {
		t.Fatal("vhost with duplicate cert lines must be refused")
	}
}

func TestParseAndReplaceVhostUpstream(t *testing.T) {
	vhost := "server {\n    listen 443 ssl;\n    ssl_certificate /old/cert.crt;\n    ssl_certificate_key /old/key.key;\n    location / {\n        proxy_pass http://127.0.0.1:8090;\n    }\n}\n"
	upstream, err := parseVhostUpstream([]byte(vhost))
	if err != nil {
		t.Fatal(err)
	}
	if upstream != "127.0.0.1:8090" {
		t.Fatalf("parsed upstream = %s, want 127.0.0.1:8090", upstream)
	}
	replaced, err := replaceVhostUpstream([]byte(vhost), "127.0.0.1:9090")
	if err != nil {
		t.Fatal(err)
	}
	want := "server {\n    listen 443 ssl;\n    ssl_certificate /old/cert.crt;\n    ssl_certificate_key /old/key.key;\n    location / {\n        proxy_pass http://127.0.0.1:9090;\n    }\n}\n"
	if string(replaced) != want {
		t.Fatalf("rewritten vhost = %q, want %q", replaced, want)
	}

	// No proxy_pass line: refused. Two proxy_pass lines: refused.
	// A non-loopback upstream: refused, never rewritten.
	if _, err := parseVhostUpstream([]byte("server {\n}\n")); err == nil {
		t.Fatal("vhost without a proxy_pass line must be refused")
	}
	if _, err := replaceVhostUpstream([]byte(vhost+vhost), "127.0.0.1:9090"); err == nil {
		t.Fatal("vhost with duplicate proxy_pass lines must be refused")
	}
	foreign := strings.Replace(vhost, "127.0.0.1:8090", "203.0.113.7:8090", 1)
	if _, err := parseVhostUpstream([]byte(foreign)); err == nil {
		t.Fatal("vhost with a non-loopback upstream must be refused")
	}
	if _, err := replaceVhostUpstream([]byte(foreign), "127.0.0.1:9090"); err == nil {
		t.Fatal("re-render must not rewrite a non-loopback upstream")
	}
}

func TestReplaceConfigCertLines(t *testing.T) {
	conf := "# panel_tls_cert and panel_tls_key are written by `tongctl setup` — do not hand-edit them.\npublic_origin = https://panel.example.com\npanel_tls_cert = /old/cert.crt\npanel_tls_key = /old/key.key\n"
	replaced, err := replaceConfigCertLines([]byte(conf), "/new/cert.crt", "/new/key.key")
	if err != nil {
		t.Fatal(err)
	}
	want := "# panel_tls_cert and panel_tls_key are written by `tongctl setup` — do not hand-edit them.\npublic_origin = https://panel.example.com\npanel_tls_cert = /new/cert.crt\npanel_tls_key = /new/key.key\n"
	if string(replaced) != want {
		t.Fatalf("rewritten config = %q, want %q", replaced, want)
	}
	if _, err := replaceConfigCertLines([]byte("public_origin = https://panel.example.com\n"), "/new/cert.crt", "/new/key.key"); err == nil {
		t.Fatal("config without TLS lines must be refused")
	}
}
