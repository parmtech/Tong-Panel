package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/rbac"
)

// TP6 production-auth tests (ADR-009 accepted design, 2026-12-04).
// Checklist mapping (TP3 tp3-auth-verification-checklist-2026-12-04):
//   §3.5/C6 session policy, §3.3 rotation, §3.8 fixation (T17),
//   §6.3 CSRF/Origin, §6.4 proxy trust (T18, N13), §8.5 audit redaction,
//   §6.5 production configuration gates, G0.3 no public login route
//   (route test lives in internal/api/no_public_login_test.go).

func TestSessionPolicyIsTwelveHourAbsoluteThirtyMinuteIdle(t *testing.T) {
	if SessionAbsoluteLifetime != 12*time.Hour {
		t.Fatalf("absolute lifetime=%v, want 12h", SessionAbsoluteLifetime)
	}
	if SessionIdleTimeout != 30*time.Minute {
		t.Fatalf("idle timeout=%v, want 30m", SessionIdleTimeout)
	}
	if MaxSessionLifetime != SessionAbsoluteLifetime {
		t.Fatalf("MaxSessionLifetime=%v, want SessionAbsoluteLifetime %v", MaxSessionLifetime, SessionAbsoluteLifetime)
	}
	_, db, store := openSessionDB(t)
	fixed := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return fixed }
	p := rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}
	if _, _, _, err := store.Issue(p, 13*time.Hour); err == nil {
		t.Fatal("session longer than the 12h absolute was issued")
	}
	if _, _, _, err := store.Issue(p, SessionAbsoluteLifetime+time.Second); err == nil {
		t.Fatal("session longer than the 12h absolute was issued")
	}
	token, _, expires, err := store.Issue(p, SessionAbsoluteLifetime)
	if err != nil {
		t.Fatalf("12h session issue failed: %v", err)
	}
	if !expires.Equal(fixed.Add(12 * time.Hour)) {
		t.Fatalf("session expires=%v, want %v", expires, fixed.Add(12*time.Hour))
	}
	var idleDeadline int64
	var expiresAt string
	if err := db.QueryRow("SELECT expires_at,idle_deadline_unix FROM sessions WHERE token_sha256 IS NOT NULL").Scan(&expiresAt, &idleDeadline); err != nil {
		t.Fatalf("session row read failed: %v", err)
	}
	if idleDeadline != fixed.Add(30*time.Minute).Unix() {
		t.Fatalf("idle deadline=%d, want %d (now+30m)", idleDeadline, fixed.Add(30*time.Minute).Unix())
	}
	if _, ok := store.Check(token); !ok {
		t.Fatal("issued 12h session did not verify")
	}
}

func TestInternalLoginIssuesTwelveHourSessionWithThirtyMinuteIdle(t *testing.T) {
	service, db, _, password, clock, seed := setupTrustedLogin(t)
	code, err := TOTPCode(seed, *clock)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.AuthenticateTrusted(context.Background(), "tenant-a", "alice", "192.0.2.10", password, code)
	if err != nil {
		t.Fatalf("login failed: %v", err)
	}
	if !result.Expires.Equal(clock.Add(12 * time.Hour)) {
		t.Fatalf("login session expires=%v, want now+12h", result.Expires)
	}
	var idleDeadline int64
	if err := db.QueryRow("SELECT idle_deadline_unix FROM sessions").Scan(&idleDeadline); err != nil {
		t.Fatal(err)
	}
	if idleDeadline != clock.Add(30*time.Minute).Unix() {
		t.Fatalf("login idle deadline=%d, want %d (now+30m)", idleDeadline, clock.Add(30*time.Minute).Unix())
	}
}

func TestSessionRotationPreservesAbsoluteExpiryAndRevokesOld(t *testing.T) {
	_, _, store := openSessionDB(t)
	fixed := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return fixed }
	p := rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}
	oldToken, oldCSRF, expires, err := store.Issue(p, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !store.CheckCSRF(oldToken, oldCSRF) {
		t.Fatal("issued session CSRF did not verify")
	}
	newToken, newCSRF, newExpires, err := store.Rotate(context.Background(), oldToken)
	if err != nil {
		t.Fatalf("rotation failed: %v", err)
	}
	if !newExpires.Equal(expires) {
		t.Fatalf("rotation moved absolute expiry %v -> %v; rotation must never extend lifetime", expires, newExpires)
	}
	if newToken == oldToken || newCSRF == oldCSRF {
		t.Fatal("rotation reused token or CSRF material")
	}
	if _, ok := store.Check(oldToken); ok {
		t.Fatal("old token still authenticates after rotation")
	}
	if store.CheckCSRF(oldToken, oldCSRF) {
		t.Fatal("old CSRF still verifies after rotation")
	}
	if _, ok := store.Check(newToken); !ok {
		t.Fatal("rotated token did not verify")
	}
	if !store.CheckCSRF(newToken, newCSRF) {
		t.Fatal("rotated CSRF did not verify")
	}
}

func TestSessionFixationLoginIssuesFreshToken(t *testing.T) {
	service, _, sessions, password, clock, seed := setupTrustedLogin(t)
	// An attacker-fixed pre-login session: minted before login, never
	// supplied to the login call (AuthenticateTrusted takes no token).
	fixedToken, _, _, err := sessions.Issue(
		rbac.Principal{UserID: "user-a", TenantID: "tenant-a", Role: rbac.Owner}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	code, err := TOTPCode(seed, *clock)
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.AuthenticateTrusted(context.Background(), "tenant-a", "alice", "192.0.2.10", password, code)
	if err != nil {
		t.Fatalf("first login failed: %v", err)
	}
	if first.Token == fixedToken {
		t.Fatal("login adopted the pre-login (attacker-fixed) session token")
	}
	// A second login mints another fresh token; the pre-login token is
	// untouched (still its own session, not upgraded into the login).
	*clock = clock.Add(61 * time.Second)
	code, err = TOTPCode(seed, *clock)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.AuthenticateTrusted(context.Background(), "tenant-a", "alice", "192.0.2.10", password, code)
	if err != nil {
		t.Fatalf("second login failed: %v", err)
	}
	if second.Token == first.Token || second.Token == fixedToken {
		t.Fatal("login reused a previous session token")
	}
	if _, ok := sessions.Check(fixedToken); !ok {
		t.Fatal("pre-login session was unexpectedly revoked or replaced by login")
	}
}

func TestResolveClientIPIgnoresSpoofedForwardedFor(t *testing.T) {
	trusted, err := NewTrustedProxySet([]string{"10.0.0.1", "203.0.113.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	// N13: spoofed X-Forwarded-For from an untrusted source must not
	// change rate-limit identity or audit attribution.
	got, err := ResolveClientIP("198.51.100.7", "192.0.2.1, 10.0.0.9", trusted)
	if err != nil || got != "198.51.100.7" {
		t.Fatalf("untrusted spoof changed identity: got %q err %v", got, err)
	}
	// Trusted proxy: the client it observed is the leftmost entry.
	got, err = ResolveClientIP("10.0.0.1", "192.0.2.55, 10.0.0.2", trusted)
	if err != nil || got != "192.0.2.55" {
		t.Fatalf("trusted proxy resolution: got %q err %v", got, err)
	}
	// Trusted proxy, no header: the peer itself.
	got, err = ResolveClientIP("203.0.113.9", "", trusted)
	if err != nil || got != "203.0.113.9" {
		t.Fatalf("trusted proxy without header: got %q err %v", got, err)
	}
	// Trusted proxy, malformed header: fail closed, never guess.
	if _, err := ResolveClientIP("10.0.0.1", "not-an-ip", trusted); err == nil {
		t.Fatal("malformed X-Forwarded-For from a trusted proxy was accepted")
	}
	// No trusted proxies at all: headers are always ignored.
	none, err := NewTrustedProxySet(nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err = ResolveClientIP("10.0.0.1", "192.0.2.55", none)
	if err != nil || got != "10.0.0.1" {
		t.Fatalf("empty allowlist trusted a header: got %q err %v", got, err)
	}
	if _, err := NewTrustedProxySet([]string{"not-an-ip"}); err == nil {
		t.Fatal("unparseable trusted-proxy entry was accepted")
	}
	if _, err := ResolveClientIP("bogus", "", trusted); err == nil {
		t.Fatal("invalid socket peer IP was accepted")
	}
}

func TestValidateConfiguredOrigin(t *testing.T) {
	allowed := "https://panel.example.com"
	newReq := func(origin string, duplicate bool) *http.Request {
		req := httptest.NewRequest("POST", "https://panel.example.com/api/v1/session/logout", nil)
		req.TLS = &tls.ConnectionState{}
		if origin != "" {
			req.Header.Set("Origin", origin)
			if duplicate {
				req.Header.Add("Origin", origin)
			}
		}
		return req
	}
	cases := []struct {
		name    string
		origin  string
		dup     bool
		want    bool
		noTLS   bool
		allowed string
	}{
		{name: "exact match", origin: allowed, want: true, allowed: allowed},
		{name: "missing origin", origin: "", want: false, allowed: allowed},
		{name: "wrong host", origin: "https://evil.example.com", want: false, allowed: allowed},
		{name: "http not https", origin: "http://panel.example.com", want: false, allowed: allowed},
		{name: "origin with path", origin: allowed + "/x", want: false, allowed: allowed},
		{name: "origin with query", origin: allowed + "?x=1", want: false, allowed: allowed},
		{name: "duplicate origin", origin: allowed, dup: true, want: false, allowed: allowed},
		{name: "padded origin", origin: " " + allowed, want: false, allowed: allowed},
		{name: "unconfigured origin", origin: allowed, want: false, allowed: ""},
		{name: "http configured origin", origin: "http://panel.example.com", want: false, allowed: "http://panel.example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newReq(tc.origin, tc.dup)
			if tc.noTLS {
				req.TLS = nil
			}
			if got := ValidateConfiguredOrigin(tc.allowed, req); got != tc.want {
				t.Fatalf("ValidateConfiguredOrigin=%v, want %v", got, tc.want)
			}
		})
	}
	t.Run("no TLS", func(t *testing.T) {
		req := newReq(allowed, false)
		req.TLS = nil
		if ValidateConfiguredOrigin(allowed, req) {
			t.Fatal("origin accepted without TLS")
		}
	})
}

func TestAuditRedaction(t *testing.T) {
	phc, err := HashPassword([]byte("correct horse battery staple"))
	if err != nil {
		t.Fatal(err)
	}
	cookieValue := strings.Repeat("ab12", 16) // 64 hex chars
	logLine := "login user-a cookie __Host-tong_session=" + cookieValue +
		" verifier " + phc + " auth Bearer " + strings.Repeat("x", 40) +
		" X-CSRF-Token: " + strings.Repeat("y", 64)
	redacted := RedactSecrets(logLine)
	for _, secret := range []string{phc, cookieValue, strings.Repeat("x", 40), strings.Repeat("y", 64)} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("redacted output still contains secret material: %q", redacted)
		}
	}
	if !strings.Contains(redacted, "login user-a") || !strings.Contains(redacted, "[redacted]") {
		t.Fatalf("redaction destroyed benign context: %q", redacted)
	}
	if RedactSecrets("login user-a action auth.login") != "login user-a action auth.login" {
		t.Fatal("redaction changed secret-free text")
	}
	if !ContainsSecretMaterial(phc) || !ContainsSecretMaterial("__Host-tong_session="+cookieValue) {
		t.Fatal("secret material was not detected")
	}
	if ContainsSecretMaterial("auth.login user-a tenant-a") {
		t.Fatal("benign audit text flagged as secret material")
	}
	if !AuditFieldsSafe("auth.login", "user-a", "tenant-a") {
		t.Fatal("safe audit fields reported unsafe")
	}
	if AuditFieldsSafe("auth.login", "verifier "+phc) {
		t.Fatal("audit field carrying a PHC verifier reported safe")
	}
}

func TestProductionAuthConfigValidate(t *testing.T) {
	secret := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	valid := ProductionAuthConfig{
		PublicOrigin:   "https://panel.example.com",
		TrustedProxies: []string{"10.0.0.1"},
		LimiterSecret:  secret(0x11),
		TOTPKey:        secret(0x22),
		RecoveryPepper: secret(0x33),
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid production config rejected: %v", err)
	}
	if err := (ProductionAuthConfig{TrustedProxies: nil}).Validate(); err == nil {
		t.Fatal("empty production config accepted")
	}
	bad := valid
	bad.PublicOrigin = "http://panel.example.com"
	if err := bad.Validate(); err == nil {
		t.Fatal("http public origin accepted")
	}
	bad = valid
	bad.PublicOrigin = "https://panel.example.com/admin"
	if err := bad.Validate(); err == nil {
		t.Fatal("public origin with a path accepted")
	}
	bad = valid
	bad.TrustedProxies = []string{"bogus"}
	if err := bad.Validate(); err == nil {
		t.Fatal("unparseable trusted proxy accepted")
	}
	bad = valid
	bad.RecoveryPepper = secret(0x33)[:16]
	if err := bad.Validate(); err == nil {
		t.Fatal("short recovery pepper accepted")
	}
	bad = valid
	bad.LimiterSecret = nil
	if err := bad.Validate(); err == nil {
		t.Fatal("missing limiter secret accepted")
	}
	bad = valid
	bad.DevTokensAllowed = true
	if err := bad.Validate(); err == nil {
		t.Fatal("development tokens accepted for production login")
	}
	// Empty allowlist is valid: it means no proxy is trusted.
	none := valid
	none.TrustedProxies = nil
	if err := none.Validate(); err != nil {
		t.Fatalf("empty trusted-proxy allowlist rejected: %v", err)
	}
}
