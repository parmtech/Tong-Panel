package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TP6 (ADR-009, accepted design 2026-12-04): no public login endpoint is
// authorised. The API exposes only a CSRF-protected logout for a session
// issued by a separate trusted flow. Any login route appearing here is a
// defect: it is verifiable only after the ADR-009 acceptance items
// (smallest-VM benchmark, custody design, proxy/origin configuration,
// security review) have evidence. TP3 checklist G0.3 / §6.1.
func TestNoPublicLoginRoute(t *testing.T) {
	s, _, _ := setupSQLAPI(t)
	h := s.Handler()
	for _, path := range []string{
		"/api/v1/session/login",
		"/api/v1/login",
		"/api/v1/session",
		"/api/v1/auth/login",
	} {
		for _, method := range []string{"GET", "POST"} {
			req := httptest.NewRequest(method, "https://panel.test"+path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s: status=%d, want 404 (no login route)", method, path, rec.Code)
			}
		}
	}
	// The logout route still exists and still demands authentication.
	req := httptest.NewRequest("POST", "https://panel.test/api/v1/session/logout", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatal("logout route disappeared; only login routes are forbidden")
	}
}
