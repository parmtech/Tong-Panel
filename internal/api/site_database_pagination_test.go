package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/rbac"
	"github.com/parmtech/tong-panel/internal/sites"
)

func TestSiteDatabaseContinuationRechecksCookieSession(t *testing.T) {
	s, _, db := setupSiteAPI(t)
	h := s.Handler()
	if w := createTestSite(t, h, secret, "example", "primary.example.test"); w.Code != http.StatusCreated {
		t.Fatalf("create site: status %d", w.Code)
	}
	for _, id := range []string{"db-a", "db-b"} {
		if w := call(h, http.MethodPost, "/api/v1/sites/example/databases", secret, "", `{"database_id":"`+id+`"}`); w.Code != http.StatusCreated {
			t.Fatalf("create database metadata: status %d", w.Code)
		}
	}
	store, err := auth.NewSQLiteSessionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	s.Sessions = store
	token, _, expires, err := store.Issue(rbac.Principal{TenantID: "tenant-a", UserID: "u2", Role: rbac.Customer}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cookie, err := auth.SecureSessionCookie(token, expires)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/sites/example/databases?page=1&limit=1"
	var page struct {
		Databases []sites.SiteDatabaseRecord `json:"databases"`
		NextAfter string                     `json:"next_after"`
	}
	first := callSiteDetailResource(s, path, cookie.Value, true, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first cookie page: status %d", first.Code)
	}
	if err := json.Unmarshal(first.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Databases) != 1 || page.Databases[0].DatabaseID != "db-a" || page.NextAfter != "db-a" {
		t.Fatalf("first cookie page: %+v", page)
	}
	continuation := path + "&after=" + url.QueryEscape(page.NextAfter)
	active := callSiteDetailResource(s, continuation, cookie.Value, true, nil)
	if active.Code != http.StatusOK {
		t.Fatalf("active continuation: status %d", active.Code)
	}
	if err := json.Unmarshal(active.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Databases) != 1 || page.Databases[0].DatabaseID != "db-b" || page.NextAfter != "" {
		t.Fatalf("active continuation: %+v", page)
	}
	stale := callSiteDetailResource(s, continuation, cookie.Value, true, func() {
		// Revoke only after middleware authentication; membership stays active.
		if err := store.Revoke(token); err != nil {
			t.Fatal(err)
		}
	})
	if stale.Code != http.StatusUnauthorized || strings.TrimSpace(stale.Body.String()) != `{"error":{"code":"unauthorized","message":"Unauthorized"}}` {
		t.Fatalf("revoked continuation must return only a generic 401: status %d, body %s", stale.Code, stale.Body.String())
	}
	var role string
	if err := db.QueryRow("SELECT role FROM memberships WHERE tenant_id='tenant-a' AND identity_id='u2'").Scan(&role); err != nil || role != "customer" {
		t.Fatalf("revocation changed active membership: role %q, error %v", role, err)
	}
}

func TestSiteDatabasePaginationAPICompatibility(t *testing.T) {
	s, _, _ := setupSiteAPI(t)
	h := s.Handler()
	if w := createTestSite(t, h, secret, "example", "primary.example.test"); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	for _, id := range []string{"db-a", "db-b"} {
		w := call(h, http.MethodPost, "/api/v1/sites/example/databases", secret, "", `{"database_id":"`+id+`"}`)
		if w.Code != 201 {
			t.Fatalf("create %d %s", w.Code, w.Body.String())
		}
	}
	legacy := call(h, http.MethodGet, "/api/v1/sites/example/databases", secret, "", "")
	if legacy.Code != 200 || strings.Contains(legacy.Body.String(), "next_after") {
		t.Fatalf("legacy %d %s", legacy.Code, legacy.Body.String())
	}
	first := call(h, http.MethodGet, "/api/v1/sites/example/databases?page=1&limit=1", secret, "", "")
	if first.Code != 200 || !strings.Contains(first.Body.String(), `"next_after":"db-a"`) || strings.Contains(first.Body.String(), `"DatabaseID":"db-b"`) {
		t.Fatalf("first %d %s", first.Code, first.Body.String())
	}
	last := call(h, http.MethodGet, "/api/v1/sites/example/databases?page=1&limit=1&after=db-a", secret, "", "")
	if last.Code != 200 || !strings.Contains(last.Body.String(), `"DatabaseID":"db-b"`) || !strings.Contains(last.Body.String(), `"next_after":""`) {
		t.Fatalf("last %d %s", last.Code, last.Body.String())
	}
	for _, q := range []string{"?limit=1", "?page=0", "?page=1&limit=51", "?page=1&after=..", "?page=1&after=x&after=y", "?page=1&tenant=other"} {
		if w := call(h, http.MethodGet, "/api/v1/sites/example/databases"+q, secret, "", ""); w.Code != 400 {
			t.Errorf("%s: %d %s", q, w.Code, w.Body.String())
		}
	}
	if w := call(h, http.MethodGet, "/api/v1/sites/missing/databases?page=1", secret, "", ""); w.Code != 404 {
		t.Fatalf("missing site %d %s", w.Code, w.Body.String())
	}
}
