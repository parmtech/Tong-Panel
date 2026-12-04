package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/database"

	_ "modernc.org/sqlite"
)

// productionFixtureOptions controls the production test fixture.
type productionFixtureOptions struct {
	createDB   bool
	includeTLS bool
	keyMode    os.FileMode
}

func defaultProductionFixtureOptions() productionFixtureOptions {
	return productionFixtureOptions{createDB: true, includeTLS: true, keyMode: 0o600}
}

// writeProductionFixture writes a valid panel.conf + auth-secrets pair
// (0600, owned by the test user), a dummy TLS certificate pair, and —
// unless opts.createDB is false — a real panel database (migrations
// applied), and returns the config path, the database path, and the
// base64 secrets (so the test can assert the startup log never
// contains secret material).
func writeProductionFixture(t *testing.T, port int, opts productionFixtureOptions) (configPath, dbPath string, secrets []string) {
	t.Helper()
	dir := t.TempDir()
	encode := func(b byte) string {
		raw := make([]byte, 32)
		for i := range raw {
			raw[i] = b
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	secrets = []string{encode(0x11), encode(0x22), encode(0x33)}
	secretsPath := filepath.Join(dir, "auth-secrets")
	secretsContent := "limiter_secret = " + secrets[0] + "\n" +
		"totp_key = " + secrets[1] + "\n" +
		"recovery_pepper = " + secrets[2] + "\n"
	if err := os.WriteFile(secretsPath, []byte(secretsContent), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dir, "panel.db")
	if opts.createDB {
		db, err := database.Open(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	config := "public_origin = https://panel.example.com\n" +
		"database_path = " + dbPath + "\n" +
		"listen_address = 127.0.0.1:" + itoa(port) + "\n" +
		"secrets_file = " + secretsPath + "\n"
	if opts.includeTLS {
		certPath := filepath.Join(dir, "panel.crt")
		// Content is deliberately dummy: the daemon checks the TLS
		// files exist (and the key's mode), it does not re-verify
		// their content — the journal record is Stage 5's verified
		// record, and a lab pair is self-signed by design.
		if err := os.WriteFile(certPath, []byte("dummy certificate"), 0o644); err != nil {
			t.Fatal(err)
		}
		keyPath := filepath.Join(dir, "panel.key")
		if err := os.WriteFile(keyPath, []byte("dummy key"), opts.keyMode); err != nil {
			t.Fatal(err)
		}
		config += "panel_tls_cert = " + certPath + "\n" +
			"panel_tls_key = " + keyPath + "\n"
	}
	configPath = filepath.Join(dir, "panel.conf")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, dbPath, secrets
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [8]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

// freeLoopbackPort returns an unused 127.0.0.1 port for the test's
// config. The daemon binds it immediately after, so the race window
// is small; the sandbox is quiet.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// setProductionEnv configures the environment for a production
// daemon run: TONG_PANEL_CONFIG set, every dev variable cleared.
func setProductionEnv(t *testing.T, configPath string) {
	t.Helper()
	t.Setenv("TONG_PANEL_CONFIG", configPath)
	t.Setenv("TONG_DEV_LISTEN_ADDR", "")
	t.Setenv("TONG_DEV_TOKEN", "")
	t.Setenv("TONG_DEV_SQLITE_DB", "")
	t.Setenv("TONG_DEV_RUN_NOOP_WORKER", "")
	t.Setenv("TONG_DATA_DIR", "")
}

// startProductionDaemon runs runDevelopmentDaemon in the background
// with a production config and waits for /healthz to answer 200.
// It returns the base URL, the captured startup log, and a stop
// function that cancels the daemon and returns its exit error.
// lockedBuffer is a bytes.Buffer safe for one goroutine to write
// (the daemon's logger) while another reads (the test's poll loop).
// log.Logger serialises its own calls, but the underlying writer
// must be safe — a plain bytes.Buffer is not.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startProductionDaemon(t *testing.T, configPath string) (string, string, func() error) {
	t.Helper()
	setProductionEnv(t, configPath)
	var logBuf lockedBuffer
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- runDevelopmentDaemon(ctx, log.New(&logBuf, "", 0)) }()
	// One receive on errCh, shared by the explicit stop and the
	// test cleanup: receiving twice would block forever, because
	// the daemon sends exactly once.
	var stopOnce sync.Once
	var stopErr error
	stopFn := func() error {
		stopOnce.Do(func() {
			cancel()
			stopErr = <-errCh
		})
		return stopErr
	}
	t.Cleanup(func() { _ = stopFn() })
	// The listen port is in the config; recover it from the log line
	// once the server reports itself listening.
	deadline := time.Now().Add(10 * time.Second)
	var base string
	for time.Now().Before(deadline) {
		if addr := listeningAddress(logBuf.String()); addr != "" {
			base = "http://" + addr
			if ok := healthOK(base); ok {
				return base, logBuf.String(), stopFn
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := stopFn(); err != nil {
		t.Fatalf("production daemon failed to start: %v (log: %s)", err, logBuf.String())
	}
	t.Fatalf("production daemon did not answer /healthz within 10s (log: %s)", logBuf.String())
	return "", "", nil
}

// listeningAddress extracts the address from the production startup
// log line ("production panel listening on 127.0.0.1:8090").
func listeningAddress(logText string) string {
	const prefix = "production panel listening on "
	idx := strings.Index(logText, prefix)
	if idx < 0 {
		return ""
	}
	rest := logText[idx+len(prefix):]
	if end := strings.IndexAny(rest, " \n\r"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

func healthOK(base string) bool {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(base + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func TestProductionDaemonServesPanelAndSetup(t *testing.T) {
	port := freeLoopbackPort(t)
	configPath, _, secrets := writeProductionFixture(t, port, defaultProductionFixtureOptions())
	// A dev listen address must be ignored: production listens on
	// the config's address, never on a dev variable.
	otherPort := freeLoopbackPort(t)
	t.Setenv("TONG_DEV_LISTEN_ADDR", "127.0.0.1:"+itoa(otherPort))
	base, startupLog, stop := startProductionDaemon(t, configPath)
	if !strings.Contains(startupLog, "production panel listening on 127.0.0.1:"+itoa(port)) {
		t.Fatalf("startup log does not name the configured listen address: %q", startupLog)
	}
	for _, secret := range secrets {
		if strings.Contains(startupLog, secret) {
			t.Fatalf("startup log contains secret material")
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	// /healthz answers.
	resp, err := client.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok"`) {
		t.Fatalf("healthz status=%d body=%s", resp.StatusCode, body)
	}
	// /api/v1/version answers (the api mount is live).
	resp, err = client.Get(base + "/api/v1/version")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("version status=%d, want 200", resp.StatusCode)
	}
	// The setup surface is mounted: a POST with the right Origin
	// and a wrong secret is a generic 401, not a 404; a GET is a
	// 405 from the setup handler, not the UI fallback's 404.
	req, err := http.NewRequest(http.MethodPost, base+"/setup/first-login", strings.NewReader(`{"secret":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://panel.example.com")
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "unauthorized") {
		t.Fatalf("first-login wrong-secret status=%d body=%s, want generic 401", resp.StatusCode, body)
	}
	resp, err = client.Get(base + "/setup/first-login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("first-login GET status=%d, want 405 from the mounted handler", resp.StatusCode)
	}
	// No dev metrics endpoint in production.
	resp, err = client.Get(base + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("metrics status=%d, want 404 (no dev metrics in production)", resp.StatusCode)
	}
	// No dev bearer token: /api/v1/me without a session is 401.
	resp, err = client.Get(base + "/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me without a session status=%d, want 401", resp.StatusCode)
	}
	// Nothing listens on the dev address.
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+itoa(otherPort), 500*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatal("production daemon listened on TONG_DEV_LISTEN_ADDR")
	}
	if err := stop(); err != nil {
		t.Fatalf("production daemon did not stop cleanly: %v", err)
	}
}

func TestProductionDaemonRefusesMissingDatabase(t *testing.T) {
	port := freeLoopbackPort(t)
	opts := defaultProductionFixtureOptions()
	opts.createDB = false
	configPath, dbPath, _ := writeProductionFixture(t, port, opts)
	setProductionEnv(t, configPath)
	err := runDevelopmentDaemon(context.Background(), log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("daemon started with a missing panel database")
	}
	if !strings.Contains(err.Error(), "Stage 6") {
		t.Fatalf("missing-database error does not name Stage 6: %v", err)
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Fatal("daemon created the panel database file while failing")
	}
}

func TestProductionDaemonRefusesMissingTLS(t *testing.T) {
	port := freeLoopbackPort(t)
	opts := defaultProductionFixtureOptions()
	opts.includeTLS = false
	configPath, _, _ := writeProductionFixture(t, port, opts)
	setProductionEnv(t, configPath)
	err := runDevelopmentDaemon(context.Background(), log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("daemon started with no TLS certificate configured")
	}
	if !strings.Contains(err.Error(), "TLS certificate") || !strings.Contains(err.Error(), "tongctl setup") {
		t.Fatalf("missing-TLS error does not name the certificate and setup: %v", err)
	}
}

func TestProductionDaemonRefusesBadTLSKeyMode(t *testing.T) {
	port := freeLoopbackPort(t)
	opts := defaultProductionFixtureOptions()
	opts.keyMode = 0o644
	configPath, _, _ := writeProductionFixture(t, port, opts)
	setProductionEnv(t, configPath)
	err := runDevelopmentDaemon(context.Background(), log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("daemon started with a group-readable TLS key")
	}
	if !strings.Contains(err.Error(), "0600") {
		t.Fatalf("bad-key-mode error does not name 0600: %v", err)
	}
}

// readyBody GETs path and returns the status + trimmed body.
func readyBody(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, strings.TrimSpace(string(body))
}

// setDBUserVersion writes PRAGMA user_version on the panel database
// through a second connection (the daemon holds the first) — the
// stand-in for a database swapped under the running daemon.
func setDBUserVersion(t *testing.T, dbPath string, version int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(context.Background(), fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
		t.Fatalf("set user_version=%d: %v", version, err)
	}
}

// TestProductionDaemonServesReadyz: the production daemon answers
// /readyz 200 {"status":"ready"} on a fresh install — no owner has
// completed setup yet, so this is also the Q5 proof (an activated
// owner is NOT required). The body carries no secret material, and a
// POST is 405 with Allow: GET.
func TestProductionDaemonServesReadyz(t *testing.T) {
	port := freeLoopbackPort(t)
	configPath, _, secrets := writeProductionFixture(t, port, defaultProductionFixtureOptions())
	base, _, stop := startProductionDaemon(t, configPath)
	client := &http.Client{Timeout: 5 * time.Second}
	status, body := readyBody(t, client, base+"/readyz")
	if status != http.StatusOK || body != `{"status":"ready"}` {
		t.Fatalf("readyz status=%d body=%q, want 200 {\"status\":\"ready\"}", status, body)
	}
	for _, secret := range secrets {
		if strings.Contains(body, secret) {
			t.Fatal("readyz body contains secret material")
		}
	}
	req, err := http.NewRequest(http.MethodPost, base+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET" {
		t.Fatalf("readyz POST status=%d Allow=%q, want 405 + Allow: GET", resp.StatusCode, resp.Header.Get("Allow"))
	}
	if err := stop(); err != nil {
		t.Fatalf("production daemon did not stop cleanly: %v", err)
	}
}

// TestProductionDaemonReadyzFailsWhenDBVersionChanges is the
// sharpest test in the round-15 plan: /readyz goes non-200 while
// /healthz still answers 200 (the S1 state, distinguished). A
// database swapped under the running daemon — simulated by writing
// a wrong user_version through a second connection — makes the live
// read fail the version equality (Q3); /healthz never touches the
// database, so it stays 200; restoring the version makes /readyz
// 200 again (the probe is repeatable).
func TestProductionDaemonReadyzFailsWhenDBVersionChanges(t *testing.T) {
	port := freeLoopbackPort(t)
	configPath, dbPath, _ := writeProductionFixture(t, port, defaultProductionFixtureOptions())
	base, _, stop := startProductionDaemon(t, configPath)
	client := &http.Client{Timeout: 5 * time.Second}
	if status, body := readyBody(t, client, base+"/readyz"); status != http.StatusOK || body != `{"status":"ready"}` {
		t.Fatalf("readyz before the swap status=%d body=%q, want 200 ready", status, body)
	}

	setDBUserVersion(t, dbPath, 999)
	status, body := readyBody(t, client, base+"/readyz")
	if status != http.StatusServiceUnavailable || body != `{"status":"not_ready"}` {
		t.Fatalf("readyz after the swap status=%d body=%q, want 503 {\"status\":\"not_ready\"} with no reason", status, body)
	}
	if status, body := readyBody(t, client, base+"/healthz"); status != http.StatusOK || body != `{"status":"ok"}` {
		t.Fatalf("healthz after the swap status=%d body=%q, want 200 ok (liveness is not readiness)", status, body)
	}

	setDBUserVersion(t, dbPath, database.SchemaVersion)
	if status, body := readyBody(t, client, base+"/readyz"); status != http.StatusOK || body != `{"status":"ready"}` {
		t.Fatalf("readyz after restoring the version status=%d body=%q, want 200 ready again", status, body)
	}
	if err := stop(); err != nil {
		t.Fatalf("production daemon did not stop cleanly: %v", err)
	}
}
