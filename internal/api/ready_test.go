package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestReadyzAnswersReadyWhenTheFuncSucceeds: 200 {"status":"ready"}
// (Q1), exact body, and the injected func is called.
func TestReadyzAnswersReadyWhenTheFuncSucceeds(t *testing.T) {
	called := false
	srv := &Server{Readiness: func(ctx context.Context) error {
		called = true
		return nil
	}}
	req := httptest.NewRequest("GET", "/readyz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz status = %d, want 200", rec.Code)
	}
	if strings.TrimSpace(rec.Body.String()) != `{"status":"ready"}` {
		t.Fatalf("readyz body = %q, want {\"status\":\"ready\"}", rec.Body.String())
	}
	if !called {
		t.Fatal("readiness func was not called")
	}
}

// TestReadyzAnswersNotReadyWithoutAReason: a failing func gives 503
// {"status":"not_ready"} with NO reason (Q2) — the body must not
// contain the error text.
func TestReadyzAnswersNotReadyWithoutAReason(t *testing.T) {
	srv := &Server{Readiness: func(ctx context.Context) error {
		return errors.New("panel database schema version 999, want 19")
	}}
	req := httptest.NewRequest("GET", "/readyz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz status = %d, want 503", rec.Code)
	}
	if strings.TrimSpace(rec.Body.String()) != `{"status":"not_ready"}` {
		t.Fatalf("readyz body = %q, want {\"status\":\"not_ready\"} with no reason", rec.Body.String())
	}
}

// TestReadyzIs404WithoutAReadinessFunc: the dev path builds its
// server without Readiness, so /readyz answers 404 there (Q7 —
// production-only endpoint).
func TestReadyzIs404WithoutAReadinessFunc(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest("GET", "/readyz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("readyz status = %d, want 404", rec.Code)
	}
}

// TestReadyzMethodHandling: identical to /healthz — non-GET is 405
// with Allow: GET (Q10).
func TestReadyzMethodHandling(t *testing.T) {
	srv := &Server{Readiness: func(ctx context.Context) error { return nil }}
	for _, method := range []string{"POST", "PUT", "DELETE", "HEAD"} {
		req := httptest.NewRequest(method, "/readyz", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s readyz status = %d, want 405", method, rec.Code)
		}
		if rec.Header().Get("Allow") != "GET" {
			t.Fatalf("%s readyz Allow = %q, want GET", method, rec.Header().Get("Allow"))
		}
	}
}
