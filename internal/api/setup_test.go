package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
)

// setupAPI is a server with the first-login setup surface configured
// on an empty (unbootstrapped) panel, sharing one controllable clock.
type setupAPI struct {
	server  *Server
	handler http.Handler
	db      *sql.DB
	setup   *auth.SetupService
	secret  string
}

func newSetupAPI(t *testing.T) *setupAPI {
	t.Helper()
	path := filepath.Join(t.TempDir(), "api.db")
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	box, err := auth.NewMFASecretBox("key_2026", bytes.Repeat([]byte{0x93}, 32))
	if err != nil {
		t.Fatal(err)
	}
	limit, err := auth.NewSQLiteLoginLimiter(db, bytes.Repeat([]byte{0x44}, 32))
	if err != nil {
		t.Fatal(err)
	}
	budget, err := auth.NewPasswordVerifyBudget(4)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := auth.NewSQLiteRecoveryStore(db, bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := auth.NewBootstrapSecretStore(db)
	if err != nil {
		t.Fatal(err)
	}
	config := auth.ProductionAuthConfig{
		PublicOrigin:     "https://panel.test",
		TrustedProxies:   []string{"127.0.0.1"},
		LimiterSecret:    bytes.Repeat([]byte{0x11}, 32),
		TOTPKey:          bytes.Repeat([]byte{0x22}, 32),
		RecoveryPepper:   bytes.Repeat([]byte{0x33}, 32),
		DevTokensAllowed: false,
	}
	setup, err := auth.NewSetupService(db, box, limit, budget, recovery, secrets, config)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSQLiteSessionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := secrets.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Setup: setup, Sessions: sessions}
	return &setupAPI{server: server, handler: server.Handler(), db: db, setup: setup, secret: secret}
}

// setupRequest builds a setup request with the exact configured Origin
// and, when a session is given, its cookie and CSRF token.
func setupRequest(t *testing.T, method, path string, body any, session *setupSessionCookie) *http.Request {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "https://panel.test"+path, reader)
	req.Header.Set("Origin", "https://panel.test")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != nil {
		req.AddCookie(&http.Cookie{Name: auth.BrowserCookieName, Value: session.token})
		req.Header.Set("X-CSRF-Token", session.csrf)
	}
	return req
}

type setupSessionCookie struct {
	token string
	csrf  string
}

func (a *setupAPI) present(t *testing.T) setupSessionCookie {
	t.Helper()
	req := setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": a.secret}, nil)
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("present secret status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.CSRFToken == "" {
		t.Fatalf("present secret response invalid: %s %v", rec.Body.String(), err)
	}
	var token string
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.BrowserCookieName {
			token = c.Value
		}
	}
	if token == "" {
		t.Fatal("present secret set no session cookie")
	}
	return setupSessionCookie{token: token, csrf: body.CSRFToken}
}

func (a *setupAPI) doSetup(t *testing.T, method, path string, body any, session setupSessionCookie) *httptest.ResponseRecorder {
	t.Helper()
	req := setupRequest(t, method, path, body, &session)
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	return rec
}

func TestSetupRoutes404WithoutSetup(t *testing.T) {
	s, _, _ := setupSQLAPI(t)
	h := s.Handler()
	for _, path := range []string{
		"/setup/first-login",
		"/setup/mfa-reset",
		"/setup/total-loss",
		"/setup/first-login/password",
		"/setup/first-login/mfa/begin",
		"/setup/first-login/mfa/confirm",
		"/setup/first-login/complete",
	} {
		for _, method := range []string{"GET", "POST"} {
			req := httptest.NewRequest(method, "https://panel.test"+path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s: status=%d, want 404 (no setup surface)", method, path, rec.Code)
			}
		}
	}
}

func TestSetupHappyPathOverHTTP(t *testing.T) {
	a := newSetupAPI(t)
	session := a.present(t)
	// Set the password.
	rec := a.doSetup(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("set password status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Begin TOTP.
	rec = a.doSetup(t, "POST", "/setup/first-login/mfa/begin", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	var begin struct {
		URI    string `json:"otpauth_uri"`
		Secret string `json:"totp_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begin); err != nil || begin.URI == "" || begin.Secret == "" {
		t.Fatalf("begin TOTP response invalid: %s %v", rec.Body.String(), err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(begin.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code, err := auth.TOTPCode(seed, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	// Confirm TOTP.
	rec = a.doSetup(t, "POST", "/setup/first-login/mfa/confirm", map[string]string{"code": code}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("confirm TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Complete: recovery codes once, setup cookie cleared.
	rec = a.doSetup(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete status=%d body=%s", rec.Code, rec.Body.String())
	}
	var done struct {
		Codes []string `json:"recovery_codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &done); err != nil || len(done.Codes) != 8 {
		t.Fatalf("complete response invalid: %s %v", rec.Body.String(), err)
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.BrowserCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("complete did not clear the setup cookie")
	}
	// The setup session is dead now.
	rec = a.doSetup(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, session)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("act after completion status=%d, want 401", rec.Code)
	}
	// And the owner exists and can log in (service level).
	var tenantID string
	if err := a.db.QueryRow("SELECT id FROM tenants").Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	if tenantID == "" {
		t.Fatal("no tenant after setup completion")
	}
}

func TestSetupHandlerDenialMatrix(t *testing.T) {
	a := newSetupAPI(t)
	h := a.handler
	// Missing Origin.
	req := httptest.NewRequest("POST", "https://panel.test/setup/first-login", strings.NewReader(`{"secret":"`+a.secret+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing Origin status=%d, want 401", rec.Code)
	}
	// Wrong Origin.
	req = setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": a.secret}, nil)
	req.Header.Set("Origin", "https://evil.test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong Origin status=%d, want 401", rec.Code)
	}
	// Duplicate Origin.
	req = setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": a.secret}, nil)
	req.Header.Add("Origin", "https://panel.test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate Origin status=%d, want 401", rec.Code)
	}
	// Wrong secret: generic 401, no distinguishing detail.
	req = setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": strings.Repeat("0", 64)}, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret status=%d, want 401", rec.Code)
	}
	var failure struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil || failure.Error.Code != "unauthorized" {
		t.Fatalf("wrong secret body=%s, want generic unauthorized", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), a.secret) {
		t.Fatal("wrong secret response leaks the presented secret")
	}
	// A valid presentation, then the act denials.
	session := a.present(t)
	// Missing CSRF.
	req = setupRequest(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, nil)
	req.AddCookie(&http.Cookie{Name: auth.BrowserCookieName, Value: session.token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status=%d, want 403", rec.Code)
	}
	// Wrong CSRF.
	bad := session
	bad.csrf = strings.Repeat("0", 64)
	rec = a.doSetup(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, bad)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong CSRF status=%d, want 403", rec.Code)
	}
	// Setup token on an ordinary endpoint: denied.
	req = httptest.NewRequest("GET", "https://panel.test/api/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.BrowserCookieName, Value: session.token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("setup token on /me status=%d, want 401", rec.Code)
	}
	// Dev bearer token on a setup endpoint: denied (no cookie).
	s2, _, _ := setupSQLAPI(t)
	s2.Setup = a.setup
	h2 := s2.Handler()
	req = setupRequest(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("dev token on setup endpoint status=%d, want 401", rec.Code)
	}
	// Expired setup sessions are covered at the service level
	// (TestSetupPasswordBoundsAndOrdering advances the fixture clock);
	// the API layer cannot advance real time.
}

func TestSetupHandlerTrustedProxy(t *testing.T) {
	a := newSetupAPI(t)
	// A trusted proxy (loopback, in the allowlist) may supply XFF.
	req := setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": a.secret}, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("trusted-proxy presentation status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A spoofed XFF from an untrusted peer is ignored; the peer is used.
	a2 := newSetupAPI(t)
	req = setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": a2.secret}, nil)
	req.RemoteAddr = "192.0.2.99:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	rec = httptest.NewRecorder()
	a2.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("spoofed-XFF presentation status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A malformed XFF from a trusted proxy fails closed.
	a3 := newSetupAPI(t)
	req = setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": a3.secret}, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "not-an-ip")
	rec = httptest.NewRecorder()
	a3.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed trusted XFF status=%d, want 401", rec.Code)
	}
}

// TestSetupCompletionWithoutConfirmedEnrollmentDenied is the wired
// endpoint bar for round-12 F2 (named test, required): completion
// attempted without a confirmed TOTP enrollment is denied with no
// activation and no state change, and the same session can then
// enroll and complete.
func TestSetupCompletionWithoutConfirmedEnrollmentDenied(t *testing.T) {
	a := newSetupAPI(t)
	session := a.present(t)
	rec := a.doSetup(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("set password status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Complete without any enrollment: generic 400, no owner created.
	rec = a.doSetup(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("complete without enrollment status=%d, want 400", rec.Code)
	}
	var failure struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil || failure.Error.Code != "setup_failed" {
		t.Fatalf("complete without enrollment body=%s, want generic setup_failed", rec.Body.String())
	}
	var tenants int
	if err := a.db.QueryRow("SELECT count(*) FROM tenants").Scan(&tenants); err != nil || tenants != 0 {
		t.Fatalf("tenants after denied completion=%d err=%v, want 0 (no activation)", tenants, err)
	}
	// The session is still usable: enroll, then complete succeeds.
	rec = a.doSetup(t, "POST", "/setup/first-login/mfa/begin", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	var begin struct {
		Secret string `json:"totp_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begin); err != nil || begin.Secret == "" {
		t.Fatalf("begin TOTP response invalid: %s %v", rec.Body.String(), err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(begin.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code, err := auth.TOTPCode(seed, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rec = a.doSetup(t, "POST", "/setup/first-login/mfa/confirm", map[string]string{"code": code}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("confirm TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = a.doSetup(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete after enrollment status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// resetAPI is a server with the setup surface configured on an
// ACTIVATED panel (an owner with TOTP + recovery codes), ready for
// the MFA-reset flow over HTTP. Real time is used throughout.
type resetAPI struct {
	server  *Server
	handler http.Handler
	db      *sql.DB
	setup   *auth.SetupService
	grant   string
	tenant  string
}

func newResetAPI(t *testing.T) *resetAPI {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reset-api.db")
	db, err := database.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	box, err := auth.NewMFASecretBox("key_2026", bytes.Repeat([]byte{0x93}, 32))
	if err != nil {
		t.Fatal(err)
	}
	limit, err := auth.NewSQLiteLoginLimiter(db, bytes.Repeat([]byte{0x44}, 32))
	if err != nil {
		t.Fatal(err)
	}
	budget, err := auth.NewPasswordVerifyBudget(4)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := auth.NewSQLiteRecoveryStore(db, bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := auth.NewMFAEnrollmentStore(db, box)
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := auth.NewBootstrapSecretStore(db)
	if err != nil {
		t.Fatal(err)
	}
	config := auth.ProductionAuthConfig{
		PublicOrigin:     "https://panel.test",
		TrustedProxies:   []string{"127.0.0.1"},
		LimiterSecret:    bytes.Repeat([]byte{0x11}, 32),
		TOTPKey:          bytes.Repeat([]byte{0x22}, 32),
		RecoveryPepper:   bytes.Repeat([]byte{0x33}, 32),
		DevTokensAllowed: false,
	}
	setup, err := auth.NewSetupService(db, box, limit, budget, recovery, secrets, config)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSQLiteSessionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	password := []byte("correct horse battery staple")
	owner, err := auth.BootstrapOwner(context.Background(), db, "alice", "Acme Panel", password)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := enrollment.BeginTrusted(context.Background(), owner.TenantID, owner.IdentityID)
	if err != nil {
		t.Fatal(err)
	}
	code, err := auth.TOTPCode(seed, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	ok, err := enrollment.ConfirmTrusted(context.Background(), owner.TenantID, owner.IdentityID, code)
	if err != nil || !ok {
		t.Fatalf("confirm fixture enrollment: ok=%v err=%v", ok, err)
	}
	codes, err := recovery.IssueTrusted(context.Background(), owner.TenantID, owner.IdentityID)
	if err != nil {
		t.Fatal(err)
	}
	recoverySvc, err := auth.NewInternalRecoveryService(db, recovery, enrollment, limit, budget)
	if err != nil {
		t.Fatal(err)
	}
	res, err := recoverySvc.RecoverTrusted(context.Background(), owner.TenantID, "alice", "127.0.0.1", password, codes[0])
	if err != nil || res.Grant == "" {
		t.Fatalf("recover for reset grant: err=%v grant=%q", err, res.Grant)
	}
	server := &Server{Setup: setup, Sessions: sessions}
	return &resetAPI{server: server, handler: server.Handler(), db: db, setup: setup, grant: res.Grant, tenant: owner.TenantID}
}

func (a *resetAPI) presentGrant(t *testing.T) setupSessionCookie {
	t.Helper()
	req := setupRequest(t, "POST", "/setup/mfa-reset", map[string]string{"grant": a.grant}, nil)
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("present grant status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.CSRFToken == "" {
		t.Fatalf("present grant response invalid: %s %v", rec.Body.String(), err)
	}
	var token string
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.BrowserCookieName {
			token = c.Value
		}
	}
	if token == "" {
		t.Fatal("present grant set no session cookie")
	}
	return setupSessionCookie{token: token, csrf: body.CSRFToken}
}

func (a *resetAPI) doReset(t *testing.T, method, path string, body any, session setupSessionCookie) *httptest.ResponseRecorder {
	t.Helper()
	req := setupRequest(t, method, path, body, &session)
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	return rec
}

// TestMFAResetHappyPathOverHTTP is the reset flow over the wire:
// grant presentation issues a setup session, the two acts run, and
// completion returns fresh recovery codes once and clears the cookie.
func TestMFAResetHappyPathOverHTTP(t *testing.T) {
	a := newResetAPI(t)
	session := a.presentGrant(t)
	rec := a.doReset(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("re-prove password status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = a.doReset(t, "POST", "/setup/first-login/mfa/begin", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	var begin struct {
		Secret string `json:"totp_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begin); err != nil || begin.Secret == "" {
		t.Fatalf("begin TOTP response invalid: %s %v", rec.Body.String(), err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(begin.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code, err := auth.TOTPCode(seed, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rec = a.doReset(t, "POST", "/setup/first-login/mfa/confirm", map[string]string{"code": code}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("confirm TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = a.doReset(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete status=%d body=%s", rec.Code, rec.Body.String())
	}
	var done struct {
		Codes []string `json:"recovery_codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &done); err != nil || len(done.Codes) != 8 {
		t.Fatalf("complete response invalid: %s %v", rec.Body.String(), err)
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.BrowserCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("complete did not clear the setup cookie")
	}
	// The grant is spent: presenting it again is a generic 401.
	req := setupRequest(t, "POST", "/setup/mfa-reset", map[string]string{"grant": a.grant}, nil)
	rec2 := httptest.NewRecorder()
	a.handler.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("reused grant status=%d, want 401", rec2.Code)
	}
	// The reset is audited.
	var count int
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.mfa_reset_completed'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("auth.mfa_reset_completed rows=%d err=%v, want 1", count, err)
	}
}

// totalLossAPI is a server with the setup surface configured on an
// ACTIVATED panel whose owner has lost MFA (the half-A ceremony has
// run: the enrollment is revoked, all sessions are revoked, and a
// total-loss secret is issued), ready for the total-loss flow over
// HTTP. Real time is used throughout.
type totalLossAPI struct {
	server  *Server
	handler http.Handler
	db      *sql.DB
	setup   *auth.SetupService
	secret  string
	tenant  string
}

func newTotalLossAPI(t *testing.T) *totalLossAPI {
	t.Helper()
	a := newResetAPI(t)
	// Run half A through the store: revoke the enrollment, revoke
	// sessions, issue the total-loss secret.
	secrets, err := auth.NewBootstrapSecretStore(a.db)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := secrets.ResetTotalLoss(context.Background(), "Acme Panel", "alice")
	if err != nil {
		t.Fatal(err)
	}
	return &totalLossAPI{server: a.server, handler: a.handler, db: a.db, setup: a.setup, secret: secret, tenant: a.tenant}
}

func (a *totalLossAPI) presentTotalLoss(t *testing.T) setupSessionCookie {
	t.Helper()
	req := setupRequest(t, "POST", "/setup/total-loss", map[string]string{"secret": a.secret}, nil)
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("present total-loss secret status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.CSRFToken == "" {
		t.Fatalf("present total-loss secret response invalid: %s %v", rec.Body.String(), err)
	}
	var token string
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.BrowserCookieName {
			token = c.Value
		}
	}
	if token == "" {
		t.Fatal("present total-loss secret set no session cookie")
	}
	return setupSessionCookie{token: token, csrf: body.CSRFToken}
}

func (a *totalLossAPI) doTotalLoss(t *testing.T, method, path string, body any, session setupSessionCookie) *httptest.ResponseRecorder {
	t.Helper()
	req := setupRequest(t, method, path, body, &session)
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	return rec
}

// TestTotalLossHappyPathOverHTTP is the total-loss flow over the wire:
// the half-A secret presents, the two acts run, and completion
// returns fresh recovery codes once and clears the cookie.
func TestTotalLossHappyPathOverHTTP(t *testing.T) {
	a := newTotalLossAPI(t)
	session := a.presentTotalLoss(t)
	rec := a.doTotalLoss(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("re-prove password status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = a.doTotalLoss(t, "POST", "/setup/first-login/mfa/begin", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	var begin struct {
		Secret string `json:"totp_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begin); err != nil || begin.Secret == "" {
		t.Fatalf("begin TOTP response invalid: %s %v", rec.Body.String(), err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(begin.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code, err := auth.TOTPCode(seed, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rec = a.doTotalLoss(t, "POST", "/setup/first-login/mfa/confirm", map[string]string{"code": code}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("confirm TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = a.doTotalLoss(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete status=%d body=%s", rec.Code, rec.Body.String())
	}
	var done struct {
		Codes []string `json:"recovery_codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &done); err != nil || len(done.Codes) != 8 {
		t.Fatalf("complete response invalid: %s %v", rec.Body.String(), err)
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.BrowserCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("complete did not clear the setup cookie")
	}
	// The secret is spent: presenting it again is a generic 401.
	req := setupRequest(t, "POST", "/setup/total-loss", map[string]string{"secret": a.secret}, nil)
	rec2 := httptest.NewRecorder()
	a.handler.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("reused total-loss secret status=%d, want 401", rec2.Code)
	}
	// The completion is audited as a total-loss reset, not a grant reset.
	var count int
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.total_loss_completed'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("auth.total_loss_completed rows=%d err=%v, want 1", count, err)
	}
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.mfa_reset_completed'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("auth.mfa_reset_completed rows=%d err=%v, want 0", count, err)
	}
}

// TestTotalLossCompletionWithoutConfirmedEnrollmentDenied is the wired
// endpoint bar for round 22 (named test, required — the F5 pattern
// applied to the third mode): total-loss completion without a
// confirmed fresh enrollment is denied with no state change, and the
// same session can then enroll and complete.
func TestTotalLossCompletionWithoutConfirmedEnrollmentDenied(t *testing.T) {
	a := newTotalLossAPI(t)
	session := a.presentTotalLoss(t)
	rec := a.doTotalLoss(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("re-prove password status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Complete without a confirmed fresh enrollment: generic 400.
	rec = a.doTotalLoss(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("complete without enrollment status=%d, want 400", rec.Code)
	}
	var failure struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil || failure.Error.Code != "setup_failed" {
		t.Fatalf("complete without enrollment body=%s, want generic setup_failed", rec.Body.String())
	}
	// No state change: the enrollment is still revoked and no reset
	// completed.
	var status string
	if err := a.db.QueryRow("SELECT status FROM mfa_totp_enrollments").Scan(&status); err != nil || status != "revoked" {
		t.Fatalf("enrollment status after denied completion=%q err=%v, want revoked", status, err)
	}
	var completed int
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.total_loss_completed'").Scan(&completed); err != nil || completed != 0 {
		t.Fatalf("auth.total_loss_completed rows=%d err=%v, want 0", completed, err)
	}
	// The session is still usable: enroll, then complete succeeds.
	rec = a.doTotalLoss(t, "POST", "/setup/first-login/mfa/begin", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	var begin struct {
		Secret string `json:"totp_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begin); err != nil || begin.Secret == "" {
		t.Fatalf("begin TOTP response invalid: %s %v", rec.Body.String(), err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(begin.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code, err := auth.TOTPCode(seed, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rec = a.doTotalLoss(t, "POST", "/setup/first-login/mfa/confirm", map[string]string{"code": code}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("confirm TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = a.doTotalLoss(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete after enrollment status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestTotalLossPurposeConfusionOverHTTP proves the purpose separation
// at the route level: a first-login secret presented to
// /setup/total-loss is a generic 401, and a total-loss secret
// presented to /setup/first-login is the same.
func TestTotalLossPurposeConfusionOverHTTP(t *testing.T) {
	a := newTotalLossAPI(t)
	// A first-login secret row, inserted directly (Issue refuses on an
	// activated panel).
	firstLoginSecret := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	raw, err := hex.DecodeString(firstLoginSecret)
	if err != nil {
		t.Fatal(err)
	}
	firstLoginHash := sha256.Sum256(raw)
	if _, err := a.db.Exec(`INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at,purpose)
		VALUES('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee',?, datetime('now','+30 minutes'), datetime('now'),'first-login')`,
		firstLoginHash[:]); err != nil {
		t.Fatal(err)
	}
	req := setupRequest(t, "POST", "/setup/total-loss", map[string]string{"secret": firstLoginSecret}, nil)
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("first-login secret at /setup/total-loss status=%d, want 401", rec.Code)
	}
	req = setupRequest(t, "POST", "/setup/first-login", map[string]string{"secret": a.secret}, nil)
	rec = httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("total-loss secret at /setup/first-login status=%d, want 401", rec.Code)
	}
}

// endpoint bar for round-16 F5 (named test, required): reset
// completion without a confirmed fresh enrollment is denied with no
// state change, and the same session can then enroll and complete.
func TestMFAResetCompletionWithoutConfirmedEnrollmentDenied(t *testing.T) {
	a := newResetAPI(t)
	session := a.presentGrant(t)
	rec := a.doReset(t, "POST", "/setup/first-login/password", map[string]string{
		"username": "alice", "tenant_name": "Acme Panel", "password": "correct horse battery staple",
	}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("re-prove password status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Complete without a confirmed fresh enrollment: generic 400.
	rec = a.doReset(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("complete without enrollment status=%d, want 400", rec.Code)
	}
	var failure struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil || failure.Error.Code != "setup_failed" {
		t.Fatalf("complete without enrollment body=%s, want generic setup_failed", rec.Body.String())
	}
	// No state change: the old enrollment is still active and no
	// reset completed.
	var status string
	if err := a.db.QueryRow("SELECT status FROM mfa_totp_enrollments").Scan(&status); err != nil || status != "active" {
		t.Fatalf("enrollment status after denied completion=%q err=%v, want active", status, err)
	}
	var resets int
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.mfa_reset_completed'").Scan(&resets); err != nil || resets != 0 {
		t.Fatalf("auth.mfa_reset_completed rows=%d err=%v, want 0", resets, err)
	}
	// The session is still usable: enroll, then complete succeeds.
	rec = a.doReset(t, "POST", "/setup/first-login/mfa/begin", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	var begin struct {
		Secret string `json:"totp_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begin); err != nil || begin.Secret == "" {
		t.Fatalf("begin TOTP response invalid: %s %v", rec.Body.String(), err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(begin.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code, err := auth.TOTPCode(seed, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rec = a.doReset(t, "POST", "/setup/first-login/mfa/confirm", map[string]string{"code": code}, session)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("confirm TOTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = a.doReset(t, "POST", "/setup/first-login/complete", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete after enrollment status=%d body=%s", rec.Code, rec.Body.String())
	}
}
