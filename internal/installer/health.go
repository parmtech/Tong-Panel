package installer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"github.com/parmtech/tong-panel/internal/database"
)

// HealthCheck is one Stage 7 check result (design §4.7).
type HealthCheck struct {
	ID     string `json:"id"`
	Status string `json:"status"` // pass | fail | deferred
	Detail string `json:"detail"`
}

// HealthReport is the Stage 7 result. The installer signals success only
// when every hard check passes. Deferred checks are NOT passes: they are
// named gaps (components that do not exist yet) recorded in the install
// report, and the report states plainly that the install is a development
// install until they are resolved.
type HealthReport struct {
	Checks []HealthCheck `json:"checks"`
}

// StartServices starts the production panel service and nginx explicitly,
// only at Stage 7 and only by the installer — never in package maintainer
// scripts (design §4.4). On upgrade the same rule holds: maintainer
// scripts never start services; only the installer restarts them, as a
// journaled step. The panel service started here is the PRODUCTION unit
// (ProductionServiceName); the dev unit is never started by the installer
// (D-C design §3). On a start failure the daemon's startup log is
// surfaced (TP2 round 10, Q10): the error carries the last 50 lines of
// `journalctl -u <service>` so the install report says WHY the daemon
// failed, not just "service failed". If journalctl itself fails, the
// error records that the log was unavailable instead of hiding the
// start failure behind a second error.
func StartServices(ctx context.Context, exec Executor) error {
	if _, _, err := exec.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	for _, svc := range []string{ProductionServiceName, "nginx.service"} {
		if _, _, err := exec.Run(ctx, "systemctl", "enable", "--now", svc); err != nil {
			log, logErr := startupLog(ctx, exec, svc)
			if logErr != nil {
				return fmt.Errorf("systemctl enable --now %s: %w (daemon startup log unavailable: %v)", svc, err, logErr)
			}
			return fmt.Errorf("systemctl enable --now %s: %w\ndaemon startup log:\n%s", svc, err, log)
		}
	}
	return nil
}

// startupLog returns the last 50 lines of the service's journal
// (TP2 round 10, Q10). The depth (50) is TP4's choice, recorded as an
// open question for TP2 (D-C design §8 Q7).
func startupLog(ctx context.Context, exec Executor, svc string) (string, error) {
	out, _, err := exec.Run(ctx, "journalctl", "-u", svc, "--no-pager", "-n", "50")
	if err != nil {
		return "", err
	}
	return out, nil
}

// CheckPanelHTTP probes tongd's /healthz on loopback. tongd is HTTP-only
// (loopback); the HTTPS check below goes through the nginx front-end.
// The probe URL is a parameter so tests can point it at a local server;
// production passes http://127.0.0.1:8090/healthz.
func CheckPanelHTTP(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("panel /healthz probe: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("panel /healthz returned %s", resp.Status)
	}
	return nil
}

// CheckPanelReadyz probes tongd's /readyz on loopback (TP2 round 10,
// Q4): the readiness assertion, distinct from the /healthz liveness
// probe above. /readyz is answered by the daemon itself, in its own
// (panel UID) context, and proves the DB is readable + the config is
// valid — status only, never data or secret material. Only that probe
// satisfies Stage 7's readiness assertion: a CLI DB read (CheckPanelDB
// below) runs as root and would NOT have caught S1, whose whole failure
// was a permission denial in the daemon's context. /healthz stays
// liveness-only by design and cannot substitute. The probe URL is a
// parameter so tests can point it at a local server; production passes
// http://127.0.0.1:8090/readyz. nginx must not proxy it publicly (Q7 —
// the panel vhost returns 404 for it).
func CheckPanelReadyz(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("panel /readyz readiness probe: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("panel /readyz returned %s", resp.Status)
	}
	return nil
}

// CheckPanelHTTPS probes the panel over HTTPS through the nginx front-end,
// verifying the certificate against the panel's own generated certificate
// (not the system roots — the self-signed cert is not in them) and the
// hostname match. HTTPS is not reported as working until it is verified
// (INSTALLER_SPEC must-pass rule). The probe URL is a parameter so tests
// can point it at a local TLS server; production passes
// https://<hostname>/healthz.
func CheckPanelHTTPS(ctx context.Context, url, hostname, certPath string) error {
	pool := x509.NewCertPool()
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return fmt.Errorf("read panel certificate: %w", err)
	}
	if !pool.AppendCertsFromPEM(certPEM) {
		return fmt.Errorf("panel certificate could not be parsed")
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: hostname},
		},
		Timeout: 10 * time.Second,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("panel HTTPS probe: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("panel HTTPS /healthz returned %s", resp.Status)
	}
	return nil
}

// CheckAgentSocket probes the privileged agent socket with a ping. The
// agent daemon binary does not exist yet (internal/agent is a library), so
// this returns a deferred result rather than a pass or a fail; the install
// report records it as NOT VERIFIED.
//
// The protocol (internal/agent): exactly one newline-delimited JSON frame,
// {"op":"ping"}, max 512 bytes; the agent answers {"ok":true,
// "message":"pong"}. A live agent is verified by reading that reply, not
// merely by a successful write.
func CheckAgentSocket(root string) HealthCheck {
	conn, err := net.DialTimeout("unix", join(root, AgentSocketPath), 5*time.Second)
	if err != nil {
		return HealthCheck{ID: "agent_socket", Status: "deferred",
			Detail: "privileged agent socket not present: no agent daemon binary serves it yet (internal/agent is a library) — NOT VERIFIED"}
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return HealthCheck{ID: "agent_socket", Status: "fail", Detail: "agent socket deadline failed: " + err.Error()}
	}
	if _, err := conn.Write([]byte("{\"op\":\"ping\"}\n")); err != nil {
		return HealthCheck{ID: "agent_socket", Status: "fail", Detail: "agent socket write failed: " + err.Error()}
	}
	var reply struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		return HealthCheck{ID: "agent_socket", Status: "fail", Detail: "agent socket reply unreadable: " + err.Error()}
	}
	if !reply.OK || reply.Message != "pong" {
		return HealthCheck{ID: "agent_socket", Status: "fail", Detail: "agent socket did not answer pong"}
	}
	return HealthCheck{ID: "agent_socket", Status: "pass", Detail: "privileged agent socket responds to ping"}
}

// CheckPanelDB opens the panel database read-only and proves it is a
// valid panel database at the expected schema version with its core tables
// present. This is a Stage 7 diagnostic (design §4.7, self-audit S7): the
// /healthz probe is liveness-only and never touches the DB, so Stage 7
// could pass while the DB was unreadable. It proves the DB file is valid
// — it is NOT the readiness assertion (TP2 round 10, Q4): it runs as
// root, so it cannot prove the panel service user can read the DB. That
// is what the /readyz probe (answered by the daemon as the panel user)
// asserts, and Stage 7 fails unless /readyz answers.
func CheckPanelDB(root string) HealthCheck {
	dbPath := join(root, PanelDBPath)
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return HealthCheck{ID: "panel_db", Status: "fail", Detail: "open panel database read-only: " + err.Error()}
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return HealthCheck{ID: "panel_db", Status: "fail", Detail: "panel database user_version unreadable: " + err.Error()}
	}
	if version != database.SchemaVersion {
		return HealthCheck{ID: "panel_db", Status: "fail", Detail: fmt.Sprintf("panel database schema version %d, want %d", version, database.SchemaVersion)}
	}
	for _, table := range []string{"tenants", "identities"} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			return HealthCheck{ID: "panel_db", Status: "fail", Detail: "panel database table " + table + " unreadable: " + err.Error()}
		}
	}
	return HealthCheck{ID: "panel_db", Status: "pass", Detail: fmt.Sprintf("panel database opens read-only at schema version %d with core tables present", version)}
}

// CheckFileModes verifies ownership and modes of the install manifest:
// exact 0600 modes. The panel database and the bootstrap handoff are
// owned by the panel service user (Stage 6 chowns them to it — TP2
// round 10, Q2/Q3, so the daemon can read them); the journal is owned
// by the installing user (the installer owns the journal). The old check
// required only "not group/world writable", so a 0640 secret or a file
// owned by another user passed (self-audit S7). The TLS key is NOT in
// this manifest: it is the effective key (operator-provided on a
// production install, the installer's in lab mode) and is checked by
// CheckTLSKeyFile, which knows whether to assert ownership. The vhost,
// drop-in, and socket dir are not covered: the first two are 0644 config
// by design, and the socket dir is created by the daemon, which does not
// exist yet.
func CheckFileModes(root string) HealthCheck {
	panelUID, _, err := panelServiceUser()
	if err != nil {
		return HealthCheck{ID: "file_modes", Status: "fail", Detail: err.Error()}
	}
	for _, want := range []struct {
		path string
		uid  int
	}{
		{join(root, PanelDBPath), panelUID},
		{join(root, BootstrapFile), panelUID},
		{join(root, JournalPath), os.Geteuid()},
	} {
		fi, err := os.Stat(want.path)
		if err != nil {
			return HealthCheck{ID: "file_modes", Status: "fail", Detail: "manifest file missing: " + want.path + ": " + err.Error()}
		}
		if fi.Mode().Perm() != SecretFileMode {
			return HealthCheck{ID: "file_modes", Status: "fail", Detail: fmt.Sprintf("manifest file %s has mode %o, want 0600", want.path, fi.Mode().Perm())}
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return HealthCheck{ID: "file_modes", Status: "fail", Detail: "manifest file ownership cannot be verified: " + want.path}
		}
		if int(st.Uid) != want.uid {
			return HealthCheck{ID: "file_modes", Status: "fail", Detail: fmt.Sprintf("manifest file %s owned by uid %d, want uid %d", want.path, st.Uid, want.uid)}
		}
	}
	return HealthCheck{ID: "file_modes", Status: "pass", Detail: "panel manifest files are 0600 with the panel user owning the DB and handoff and the installing user owning the journal"}
}

// CheckTLSKeyFile verifies the effective TLS private key file (TP2 round
// 21): mode exactly 0600, always. Ownership is asserted only when
// checkOwner is true — in lab mode the key is installer-owned (the
// installing user). On a production install the key is operator-held, so
// its owner is the operator's business and Stage 7 asserts the mode
// only, never the owner.
func CheckTLSKeyFile(keyPath string, checkOwner bool) HealthCheck {
	fi, err := os.Stat(keyPath)
	if err != nil {
		return HealthCheck{ID: "tls_key_mode", Status: "fail", Detail: "TLS key file missing: " + keyPath + ": " + err.Error()}
	}
	if fi.Mode().Perm() != SecretFileMode {
		return HealthCheck{ID: "tls_key_mode", Status: "fail", Detail: fmt.Sprintf("TLS key %s has mode %o, want 0600", keyPath, fi.Mode().Perm())}
	}
	if !checkOwner {
		return HealthCheck{ID: "tls_key_mode", Status: "pass", Detail: "TLS key is 0600 (operator-held; ownership not asserted)"}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return HealthCheck{ID: "tls_key_mode", Status: "fail", Detail: "TLS key ownership cannot be verified: " + keyPath}
	}
	if int(st.Uid) != os.Geteuid() {
		return HealthCheck{ID: "tls_key_mode", Status: "fail", Detail: fmt.Sprintf("TLS key %s owned by uid %d, want uid %d", keyPath, st.Uid, os.Geteuid())}
	}
	return HealthCheck{ID: "tls_key_mode", Status: "pass", Detail: "TLS key is 0600 and owned by the installing user"}
}

// RunHealthChecks runs the Stage 7 health checks (design §4.7). The
// effective TLS certificate + key paths are parameters (TP2 round 21):
// the operator-provided paths on a production install, the installer's
// TLS files in lab mode. The HTTPS probe verifies against the effective
// certificate (the one the panel actually serves); the TLS-key
// file-modes check covers the effective key — with an ownership check
// only in lab mode, where the key is installer-owned (checkTLSKeyOwner).
// On a production install the key is operator-held, so Stage 7 asserts
// its mode (0600) but not its owner.
//
// daemonDeferReason is why the daemon half of Stage 7 is deferred, or ""
// when it is not deferred at all (D-C design §5). There are two gates:
// setup has run (panel.conf exists) and the production runtime is
// installed (the production service unit exists). The reason names the
// failing gate so the report tells the operator the right next step;
// a missing config is the normal fresh-install state, and a missing
// unit means D-C is still open (no production daemon shipped yet).
// The daemon-independent checks (panel DB diagnostic, agent socket,
// file modes) still run and still fail the install when they fail.
// On a production install the key is operator-held, so Stage 7 asserts
// its mode (0600) but not its owner.
func RunHealthChecks(ctx context.Context, root, hostname, daemonDeferReason, tlsCertPath, tlsKeyPath string, checkTLSKeyOwner bool) HealthReport {
	var checks []HealthCheck
	if daemonDeferReason != "" {
		checks = append(checks,
			HealthCheck{ID: "panel_http", Status: "deferred",
				Detail: "panel HTTP probe deferred: " + daemonDeferReason},
			HealthCheck{ID: "panel_readyz", Status: "deferred",
				Detail: "panel /readyz readiness assertion deferred: " + daemonDeferReason + "; re-run the installer once the daemon can start to verify it"},
			HealthCheck{ID: "panel_https", Status: "deferred",
				Detail: "panel HTTPS probe deferred: " + daemonDeferReason},
		)
	} else {
		if err := CheckPanelHTTP(ctx, "http://"+PanelListenAddr+"/healthz"); err != nil {
			checks = append(checks, HealthCheck{ID: "panel_http", Status: "fail", Detail: err.Error()})
		} else {
			checks = append(checks, HealthCheck{ID: "panel_http", Status: "pass", Detail: "panel responds on loopback /healthz"})
		}
		// Readiness is a separate check from liveness (TP2 round 10, Q4):
		// /healthz answering proves the listener is up; only /readyz,
		// answered by the daemon as the panel user, proves the DB is
		// readable and the config valid.
		if err := CheckPanelReadyz(ctx, "http://"+PanelListenAddr+"/readyz"); err != nil {
			checks = append(checks, HealthCheck{ID: "panel_readyz", Status: "fail", Detail: err.Error()})
		} else {
			checks = append(checks, HealthCheck{ID: "panel_readyz", Status: "pass", Detail: "panel readiness probe /readyz answers on loopback"})
		}
		if err := CheckPanelHTTPS(ctx, "https://"+hostname+"/healthz", hostname, tlsCertPath); err != nil {
			checks = append(checks, HealthCheck{ID: "panel_https", Status: "fail", Detail: err.Error()})
		} else {
			checks = append(checks, HealthCheck{ID: "panel_https", Status: "pass", Detail: "panel responds over HTTPS with a valid certificate and correct hostname"})
		}
	}
	checks = append(checks, CheckPanelDB(root))
	checks = append(checks, CheckAgentSocket(root))
	checks = append(checks, CheckFileModes(root))
	checks = append(checks, CheckTLSKeyFile(tlsKeyPath, checkTLSKeyOwner))
	return HealthReport{Checks: checks}
}
