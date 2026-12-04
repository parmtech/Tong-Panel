package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
	"github.com/parmtech/tong-panel/internal/jobs"
	"github.com/parmtech/tong-panel/internal/rbac"
	"github.com/parmtech/tong-panel/internal/sites"
)

type siteTXTStub struct {
	mu      sync.RWMutex
	records map[string][]string
	errors  map[string]error
	calls   []string
}

func (s *siteTXTStub) LookupTXT(_ context.Context, name string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, name)
	return append([]string(nil), s.records[name]...), s.errors[name]
}

func (s *siteTXTStub) set(name string, values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[string][]string)
	}
	s.records[name] = append([]string(nil), values...)
	delete(s.errors, name)
}

func (s *siteTXTStub) setError(name string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.errors == nil {
		s.errors = make(map[string]error)
	}
	s.errors[name] = err
}

func (s *siteTXTStub) callCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.calls)
}

func setupSiteAPI(t *testing.T) (*Server, *siteTXTStub, *sql.DB) {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`INSERT INTO tenants(id,name) VALUES('tenant-a','A'),('tenant-b','B');
		INSERT INTO identities(id,username) VALUES('u1','alice'),('u2','bob'),('u3','charlie'),('u4','dave');
		INSERT INTO memberships(tenant_id,identity_id,role)
		VALUES('tenant-a','u1','customer'),('tenant-a','u2','customer'),('tenant-b','u3','customer'),('tenant-a','u4','auditor');`); err != nil {
		t.Fatal(err)
	}
	keys, err := auth.NewDevStore(map[string]rbac.Principal{
		secret:          {UserID: "u1", TenantID: "tenant-a", Role: rbac.Customer},
		sqlUserBToken:   {UserID: "u2", TenantID: "tenant-a", Role: rbac.Customer},
		sqlOtherToken:   {UserID: "u3", TenantID: "tenant-b", Role: rbac.Customer},
		sqlAuditorToken: {UserID: "u4", TenantID: "tenant-a", Role: rbac.Auditor},
	})
	if err != nil {
		t.Fatal(err)
	}
	q, err := jobs.NewSQLiteStore(db)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := sites.NewCatalog(db)
	if err != nil {
		t.Fatal(err)
	}
	lookup := &siteTXTStub{records: make(map[string][]string)}
	server := &Server{Keys: keys, SQLJobs: q, SiteCatalog: catalog, DomainTXTLookup: lookup}
	return server, lookup, db
}

func createTestSite(t *testing.T, h http.Handler, token, siteID, domain string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"site_id":%q,"primary_domain":%q,"aliases":["www.%s"]}`, siteID, domain, domain)
	return call(h, http.MethodPost, "/api/v1/sites", token, "", body)
}

func TestSiteAPIRequiresAuthAndEnforcesTenantScope(t *testing.T) {
	server, _, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := call(h, http.MethodPost, "/api/v1/sites", "", "", `{"site_id":"site-a","primary_domain":"a.example.test"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated site creation returned %d", r.Code)
	}
	created := createTestSite(t, h, secret, "site-a", "a.example.test")
	if created.Code != http.StatusCreated {
		t.Fatalf("site creation returned %d: %s", created.Code, created.Body.String())
	}
	var record sites.SiteRecord
	if err := json.Unmarshal(created.Body.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.TenantID != "tenant-a" || record.SiteID != "site-a" ||
		record.DocumentRoot != "sites/site-a/public" || len(record.Domains) != 2 ||
		record.Domains[0].OwnershipState != "pending" {
		t.Fatalf("site response trusted client scope or malformed: %+v", record)
	}
	if r := call(h, http.MethodGet, "/api/v1/sites/site-a", sqlOtherToken, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant site read returned %d: %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodPost, "/api/v1/sites", sqlAuditorToken, "", `{"site_id":"site-b","primary_domain":"b.example.test"}`); r.Code != http.StatusForbidden {
		t.Fatalf("auditor created a site: %d", r.Code)
	}
	if r := call(h, http.MethodPost, "/api/v1/sites", secret, "", `{"site_id":"site-b","primary_domain":"b.example.test","tenant_id":"tenant-b"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("client-supplied tenant scope was not rejected: %d %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodPost, "/api/v1/sites", secret, "", `{"site_id":"site-a","primary_domain":"a.example.test"}`); r.Code != http.StatusConflict {
		t.Fatalf("duplicate site returned %d", r.Code)
	}
}

func TestSiteAndDatabaseCreateRejectInvalidJSONWithoutSideEffects(t *testing.T) {
	server, _, db := setupSiteAPI(t)
	h := server.Handler()
	assertCounts := func(t *testing.T, wantSites, wantDatabases int) {
		t.Helper()
		var siteCount, databaseCount int
		if err := db.QueryRow("SELECT count(*) FROM sites").Scan(&siteCount); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow("SELECT count(*) FROM site_databases").Scan(&databaseCount); err != nil {
			t.Fatal(err)
		}
		if siteCount != wantSites || databaseCount != wantDatabases {
			t.Fatalf("site/database rows = %d/%d, want %d/%d", siteCount, databaseCount, wantSites, wantDatabases)
		}
	}
	assertRejected := func(t *testing.T, path, body, wantCode string) {
		t.Helper()
		rec := call(h, http.MethodPost, path, secret, "", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s returned %d: %s, want 400", path, rec.Code, rec.Body.String())
		}
		var problem failure
		if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil || problem.Error.Code != wantCode {
			t.Fatalf("POST %s error=%s code=%q err=%v, want %q", path, rec.Body.String(), problem.Error.Code, err, wantCode)
		}
	}

	t.Run("site trailing JSON", func(t *testing.T) {
		assertRejected(t, "/api/v1/sites", `{"site_id":"trailing-site","primary_domain":"trailing.example.test"} {}`, "invalid_site_request")
		assertCounts(t, 0, 0)
	})
	t.Run("site oversized body", func(t *testing.T) {
		body := `{"site_id":"oversized-site","primary_domain":"oversized.example.test"}` + strings.Repeat(" ", maxSiteRequestBytes+1)
		assertRejected(t, "/api/v1/sites", body, "invalid_site_request")
		assertCounts(t, 0, 0)
	})

	created := createTestSite(t, h, secret, "database-validation-site", "database-validation.example.test")
	if created.Code != http.StatusCreated {
		t.Fatalf("create prerequisite site returned %d: %s", created.Code, created.Body.String())
	}
	assertCounts(t, 1, 0)
	databasePath := "/api/v1/sites/database-validation-site/databases"
	t.Run("database trailing JSON", func(t *testing.T) {
		assertRejected(t, databasePath, `{"database_id":"trailing-db"} {}`, "invalid_database_request")
		assertCounts(t, 1, 0)
	})
	t.Run("database oversized body", func(t *testing.T) {
		const databaseRequestLimit = 4096
		body := `{"database_id":"oversized-db"}` + strings.Repeat(" ", databaseRequestLimit+1)
		assertRejected(t, databasePath, body, "invalid_database_request")
		assertCounts(t, 1, 0)
	})
}

func TestSiteCreateCanceledContextDoesNotWriteErrorResponse(t *testing.T) {
	server, _, db := setupSiteAPI(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sites", strings.NewReader(`{"site_id":"canceled","primary_domain":"canceled.example.test"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.siteCollection(rec, req, rbac.Principal{UserID: "u1", TenantID: "tenant-a", Role: rbac.Customer})
	if rec.Body.Len() != 0 {
		t.Fatalf("canceled site request wrote a response: %d %s", rec.Code, rec.Body.String())
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sites WHERE site_id='canceled'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("canceled site request committed %d rows err=%v", count, err)
	}
}

func TestSiteDatabaseMetadataAPIIsTenantScopedAndSecretFree(t *testing.T) {
	server, _, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-db", "db.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	const path = "/api/v1/sites/site-db/databases"
	if r := call(h, http.MethodGet, path, "", "", ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous metadata list returned %d", r.Code)
	}
	if r := call(h, http.MethodPost, path, "", "", `{"database_id":"wordpress"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous metadata create returned %d", r.Code)
	}
	if r := call(h, http.MethodGet, path, sqlOtherToken, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant metadata list returned %d", r.Code)
	}
	if r := call(h, http.MethodPost, path, sqlAuditorToken, "", `{"database_id":"wordpress"}`); r.Code != http.StatusForbidden {
		t.Fatalf("auditor created metadata: %d", r.Code)
	}
	if r := call(h, http.MethodGet, path, sqlAuditorToken, "", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"databases":[]`) {
		t.Fatalf("auditor read-only empty list returned %d: %s", r.Code, r.Body.String())
	}
	for _, body := range []string{
		`{"database_id":"bad;drop"}`,
		`{"database_id":"wordpress","tenant_id":"tenant-b"}`,
		`{"database_id":"wordpress","database_name":"unsafe"}`,
		`{"database_id":"wordpress","username":"unsafe"}`,
	} {
		if r := call(h, http.MethodPost, path, secret, "", body); r.Code != http.StatusBadRequest {
			t.Errorf("invalid/injected metadata request %s returned %d: %s", body, r.Code, r.Body.String())
		}
	}
	if r := call(h, http.MethodPost, path, secret, "", ""); r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON metadata request returned %d", r.Code)
	}
	created := call(h, http.MethodPost, path, secret, "", `{"database_id":"wordpress"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("database metadata create returned %d: %s", created.Code, created.Body.String())
	}
	const recordPath = path + "/wordpress"
	if r := call(h, http.MethodGet, recordPath, sqlOtherToken, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant metadata read returned %d: %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodGet, recordPath, sqlAuditorToken, "", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"DatabaseID":"wordpress"`) {
		t.Fatalf("Auditor metadata read returned %d: %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodGet, recordPath+"?tenant_id=tenant-b", secret, "", ""); r.Code != http.StatusBadRequest {
		t.Fatalf("metadata query override returned %d", r.Code)
	}
	if r := call(h, http.MethodGet, path+"/missing", secret, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("missing metadata read returned %d", r.Code)
	}
	if r := call(h, http.MethodDelete, recordPath, secret, "", ""); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("metadata deletion returned %d", r.Code)
	}
	var record sites.SiteDatabaseRecord
	if err := json.Unmarshal(created.Body.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.TenantID != "tenant-a" || record.SiteID != "site-db" || record.DatabaseID != "wordpress" ||
		!regexp.MustCompile(`^tp_[a-z2-7]{26}$`).MatchString(record.DatabaseName) ||
		!regexp.MustCompile(`^tu_[a-z2-7]{26}$`).MatchString(record.Username) ||
		strings.Contains(strings.ToLower(created.Body.String()), "password") {
		t.Fatalf("response contains unsafe scope or secret metadata: %+v %s", record, created.Body.String())
	}
	if r := call(h, http.MethodPost, path, secret, "", `{"database_id":"wordpress"}`); r.Code != http.StatusConflict {
		t.Fatalf("duplicate metadata create returned %d: %s", r.Code, r.Body.String())
	}
	listed := call(h, http.MethodGet, path, secret, "", "")
	if listed.Code != http.StatusOK || strings.Count(listed.Body.String(), `"DatabaseID":"wordpress"`) != 1 {
		t.Fatalf("same-tenant metadata list returned %d: %s", listed.Code, listed.Body.String())
	}
	if r := call(h, http.MethodGet, "/api/v1/sites/missing/databases", secret, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("missing site metadata list returned %d", r.Code)
	}
	if r := call(h, http.MethodDelete, path, secret, "", ""); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("unsupported metadata deletion returned %d", r.Code)
	}
}

func TestConcurrentSiteDatabaseMetadataCreateHasSingleWinner(t *testing.T) {
	server, _, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-db-race", "dbrace.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	path := "/api/v1/sites/site-db-race/databases"
	start := make(chan struct{})
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			<-start
			codes <- call(h, http.MethodPost, path, secret, "", `{"database_id":"wordpress"}`).Code
		}()
	}
	close(start)
	a, b := <-codes, <-codes
	if !((a == http.StatusCreated && b == http.StatusConflict) ||
		(a == http.StatusConflict && b == http.StatusCreated)) {
		t.Fatalf("concurrent database metadata create statuses=(%d,%d), want one create and one conflict", a, b)
	}
	listed := call(h, http.MethodGet, path, secret, "", "")
	if listed.Code != http.StatusOK || strings.Count(listed.Body.String(), `"DatabaseID":"wordpress"`) != 1 {
		t.Fatalf("race published more than one metadata record: %d %s", listed.Code, listed.Body.String())
	}
}

func TestDomainVerificationAPIIsSingleUseTenantBoundAndStoresOnlyDigest(t *testing.T) {
	server, lookup, db := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-a", "a.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	const beginPath = "/api/v1/sites/site-a/domains/a.example.test/verification"
	if r := call(h, http.MethodPost, beginPath, sqlOtherToken, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant verification begin returned %d", r.Code)
	}
	if r := call(h, http.MethodPost, beginPath, sqlAuditorToken, "", ""); r.Code != http.StatusForbidden {
		t.Fatalf("auditor started verification: %d", r.Code)
	}
	begin := call(h, http.MethodPost, beginPath, secret, "", "")
	if begin.Code != http.StatusCreated {
		t.Fatalf("verification begin returned %d: %s", begin.Code, begin.Body.String())
	}
	var instruction sites.DomainVerificationInstruction
	if err := json.Unmarshal(begin.Body.Bytes(), &instruction); err != nil {
		t.Fatal(err)
	}
	if instruction.Name != "_tong-panel-challenge.a.example.test" || len(instruction.Value) != 43 || instruction.ExpiresAt <= 0 {
		t.Fatalf("invalid verification instruction: %+v", instruction)
	}
	var stored string
	if err := db.QueryRow("SELECT verification_token_sha256 FROM site_domains WHERE domain='a.example.test'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 64 || stored == instruction.Value {
		t.Fatalf("one-time proof was not stored as a digest: %q", stored)
	}

	const completePath = "/api/v1/sites/site-a/domains/a.example.test/verification/complete"
	if r := call(h, http.MethodPost, completePath, secret, "", `{"value":"wrong-token"}`); r.Code != http.StatusForbidden {
		t.Fatalf("bad proof returned %d: %s", r.Code, r.Body.String())
	}
	if lookup.callCount() != 0 {
		t.Fatal("DNS lookup occurred before the submitted proof was authenticated")
	}
	lookup.set(instruction.Name+".", "unrelated", instruction.Value)
	if r := call(h, http.MethodPost, completePath, secret, "", fmt.Sprintf(`{"value":%q}`, instruction.Value)); r.Code != http.StatusOK {
		t.Fatalf("valid TXT proof returned %d: %s", r.Code, r.Body.String())
	}
	verified := call(h, http.MethodGet, "/api/v1/sites/site-a", secret, "", "")
	if verified.Code != http.StatusOK || !strings.Contains(verified.Body.String(), `"OwnershipState":"verified"`) {
		t.Fatalf("verified state not visible to same tenant: %d %s", verified.Code, verified.Body.String())
	}
	if r := call(h, http.MethodPost, completePath, secret, "", fmt.Sprintf(`{"value":%q}`, instruction.Value)); r.Code != http.StatusConflict {
		t.Fatalf("replayed proof returned %d: %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodPost, completePath, secret, "", `{"value":"ok","tenant_id":"tenant-b"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("unexpected completion field was accepted: %d", r.Code)
	}
}

func TestDomainVerificationAPIRetriesTransientDNSFailureWithSameChallenge(t *testing.T) {
	server, lookup, db := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-retry", "retry.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}

	const beginPath = "/api/v1/sites/site-retry/domains/retry.example.test/verification"
	begin := call(h, http.MethodPost, beginPath, secret, "", "")
	if begin.Code != http.StatusCreated {
		t.Fatalf("verification begin returned %d: %s", begin.Code, begin.Body.String())
	}
	var instruction sites.DomainVerificationInstruction
	if err := json.Unmarshal(begin.Body.Bytes(), &instruction); err != nil {
		t.Fatal(err)
	}

	var digestBefore string
	var expiryBefore int64
	if err := db.QueryRow(`SELECT verification_token_sha256,verification_expires_at
		FROM site_domains WHERE tenant_id='tenant-a' AND site_id='site-retry' AND domain='retry.example.test'`).Scan(&digestBefore, &expiryBefore); err != nil {
		t.Fatal(err)
	}
	if digestBefore == instruction.Value || expiryBefore != instruction.ExpiresAt {
		t.Fatal("challenge was not stored as an expiring digest")
	}

	const completePath = "/api/v1/sites/site-retry/domains/retry.example.test/verification/complete"
	resolverErr := errors.New("synthetic TXT resolver timeout")
	lookup.setError(instruction.Name+".", resolverErr)
	failed := call(h, http.MethodPost, completePath, secret, "", fmt.Sprintf(`{"value":%q}`, instruction.Value))
	if failed.Code != http.StatusServiceUnavailable {
		t.Fatalf("transient DNS failure returned %d: %s", failed.Code, failed.Body.String())
	}
	var failureBody failure
	if err := json.Unmarshal(failed.Body.Bytes(), &failureBody); err != nil {
		t.Fatal(err)
	}
	if failureBody.Error.Code != "sites_unavailable" || strings.Contains(failed.Body.String(), resolverErr.Error()) {
		t.Fatalf("DNS error was not reported generically: %s", failed.Body.String())
	}

	var stateAfterFailure, digestAfterFailure string
	var expiryAfterFailure int64
	if err := db.QueryRow(`SELECT ownership_state,verification_token_sha256,verification_expires_at
		FROM site_domains WHERE tenant_id='tenant-a' AND site_id='site-retry' AND domain='retry.example.test'`).Scan(&stateAfterFailure, &digestAfterFailure, &expiryAfterFailure); err != nil {
		t.Fatal(err)
	}
	if stateAfterFailure != "pending" || digestAfterFailure != digestBefore || expiryAfterFailure != expiryBefore {
		t.Fatalf("DNS failure changed challenge state: state=%q digest unchanged=%t expiry unchanged=%t",
			stateAfterFailure, digestAfterFailure == digestBefore, expiryAfterFailure == expiryBefore)
	}
	var verifiedAudits int
	if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE action='site.domain_verified'
		AND tenant_id='tenant-a' AND subject_id='site-retry/retry.example.test'`).Scan(&verifiedAudits); err != nil {
		t.Fatal(err)
	}
	if verifiedAudits != 0 {
		t.Fatalf("failed DNS attempt recorded %d success audit events", verifiedAudits)
	}

	lookup.set(instruction.Name+".", instruction.Value)
	retried := call(h, http.MethodPost, completePath, secret, "", fmt.Sprintf(`{"value":%q}`, instruction.Value))
	if retried.Code != http.StatusOK {
		t.Fatalf("retry with same challenge returned %d: %s", retried.Code, retried.Body.String())
	}
	var stateAfterRetry string
	if err := db.QueryRow(`SELECT ownership_state FROM site_domains
		WHERE tenant_id='tenant-a' AND site_id='site-retry' AND domain='retry.example.test'`).Scan(&stateAfterRetry); err != nil {
		t.Fatal(err)
	}
	if stateAfterRetry != "verified" {
		t.Fatalf("retry left ownership state %q, want verified", stateAfterRetry)
	}
	if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE action='site.domain_verified'
		AND tenant_id='tenant-a' AND subject_id='site-retry/retry.example.test'`).Scan(&verifiedAudits); err != nil {
		t.Fatal(err)
	}
	if verifiedAudits != 1 {
		t.Fatalf("retry recorded %d success audit events, want one", verifiedAudits)
	}
	if lookup.callCount() != 2 {
		t.Fatalf("synthetic TXT lookup count=%d, want failed attempt and retry", lookup.callCount())
	}
}

func TestConcurrentDomainVerificationCompletionHasOneWinner(t *testing.T) {
	server, lookup, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-race", "race.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	begin := call(h, http.MethodPost, "/api/v1/sites/site-race/domains/race.example.test/verification", secret, "", "")
	if begin.Code != http.StatusCreated {
		t.Fatalf("verification begin returned %d: %s", begin.Code, begin.Body.String())
	}
	var instruction sites.DomainVerificationInstruction
	if err := json.Unmarshal(begin.Body.Bytes(), &instruction); err != nil {
		t.Fatal(err)
	}
	lookup.set(instruction.Name+".", instruction.Value)
	path := "/api/v1/sites/site-race/domains/race.example.test/verification/complete"
	body := fmt.Sprintf(`{"value":%q}`, instruction.Value)
	start := make(chan struct{})
	codes := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			codes <- call(h, http.MethodPost, path, secret, "", body).Code
		}()
	}
	close(start)
	a, b := <-codes, <-codes
	winners := 0
	for _, code := range []int{a, b} {
		if code == http.StatusOK {
			winners++
		} else if code != http.StatusConflict && code != http.StatusGone {
			t.Fatalf("unexpected concurrent completion status %d, %d", a, b)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent proof completions had %d winners (%d, %d), want one", winners, a, b)
	}
}

func TestSiteDomainAPIOnlyRemovesTenantAliasAndReleasesClaim(t *testing.T) {
	server, _, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-a", "a.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	const aliasPath = "/api/v1/sites/site-a/domains/www.a.example.test"
	const primaryPath = "/api/v1/sites/site-a/domains/a.example.test"
	if r := call(h, http.MethodDelete, aliasPath, "", "", ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous alias removal returned %d", r.Code)
	}
	if r := call(h, http.MethodDelete, aliasPath, sqlOtherToken, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant alias removal returned %d", r.Code)
	}
	if r := call(h, http.MethodDelete, aliasPath, sqlAuditorToken, "", ""); r.Code != http.StatusForbidden {
		t.Fatalf("auditor alias removal returned %d", r.Code)
	}
	if r := call(h, http.MethodDelete, primaryPath, secret, "", ""); r.Code != http.StatusConflict {
		t.Fatalf("primary domain removal returned %d: %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodDelete, aliasPath, secret, "", ""); r.Code != http.StatusNoContent {
		t.Fatalf("tenant alias removal returned %d: %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodDelete, aliasPath, secret, "", ""); r.Code != http.StatusNotFound {
		t.Fatalf("repeated alias removal returned %d", r.Code)
	}
	var record sites.SiteRecord
	got := call(h, http.MethodGet, "/api/v1/sites/site-a", secret, "", "")
	if got.Code != http.StatusOK {
		t.Fatalf("site read after alias removal returned %d", got.Code)
	}
	if err := json.Unmarshal(got.Body.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if len(record.Domains) != 1 || record.Domains[0].Name != "a.example.test" || record.Domains[0].Kind != "primary" {
		t.Fatalf("alias remained in site record: %+v", record.Domains)
	}
	// A released name is globally claimable again, but only by a new tenant/site request.
	reclaimed := call(h, http.MethodPost, "/api/v1/sites", sqlOtherToken, "", `{"site_id":"site-b","primary_domain":"b.example.test","aliases":["www.a.example.test"]}`)
	if reclaimed.Code != http.StatusCreated {
		t.Fatalf("released alias could not be claimed: %d %s", reclaimed.Code, reclaimed.Body.String())
	}
}

func TestConcurrentSiteAliasRemovalHasOneWinner(t *testing.T) {
	server, _, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-race", "race.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	path := "/api/v1/sites/site-race/domains/www.race.example.test"
	start := make(chan struct{})
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			<-start
			codes <- call(h, http.MethodDelete, path, secret, "", "").Code
		}()
	}
	close(start)
	a, b := <-codes, <-codes
	if !((a == http.StatusNoContent && b == http.StatusNotFound) ||
		(a == http.StatusNotFound && b == http.StatusNoContent)) {
		t.Fatalf("concurrent alias removal statuses=(%d,%d), want one removal and one not found", a, b)
	}
}

func TestSiteDomainAPIAddsTenantScopedPendingAlias(t *testing.T) {
	server, _, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-a", "a.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site A: %d %s", r.Code, r.Body.String())
	}
	const path = "/api/v1/sites/site-a/domains"
	if r := call(h, http.MethodPost, path, "", "", `{"domain":"alias.example.test"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous alias add returned %d", r.Code)
	}
	if r := call(h, http.MethodPost, path, sqlOtherToken, "", `{"domain":"alias.example.test"}`); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant alias add returned %d", r.Code)
	}
	if r := call(h, http.MethodPost, path, sqlAuditorToken, "", `{"domain":"alias.example.test"}`); r.Code != http.StatusForbidden {
		t.Fatalf("auditor alias add returned %d", r.Code)
	}
	added := call(h, http.MethodPost, path, secret, "", `{"domain":"ALIAS.Example.Test."}`)
	if added.Code != http.StatusCreated {
		t.Fatalf("alias add returned %d: %s", added.Code, added.Body.String())
	}
	var claim sites.DomainClaim
	if err := json.Unmarshal(added.Body.Bytes(), &claim); err != nil {
		t.Fatal(err)
	}
	if claim.Name != "alias.example.test" || claim.Kind != "alias" || claim.OwnershipState != "pending" {
		t.Fatalf("unexpected alias claim: %+v", claim)
	}
	if r := call(h, http.MethodPost, path, secret, "", `{"domain":"alias.example.test"}`); r.Code != http.StatusConflict {
		t.Fatalf("duplicate alias add returned %d", r.Code)
	}
	if r := call(h, http.MethodPost, path, secret, "", `{"domain":"other.example.test","tenant_id":"tenant-b"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("tenant injection returned %d", r.Code)
	}
	if r := call(h, http.MethodPost, path, secret, "", `{"domain":"bad..example.test"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid alias returned %d", r.Code)
	}
	got := call(h, http.MethodGet, "/api/v1/sites/site-a", secret, "", "")
	var record sites.SiteRecord
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &record) != nil {
		t.Fatalf("site read after alias add: %d %s", got.Code, got.Body.String())
	}
	found := false
	for _, d := range record.Domains {
		if d.Name == "alias.example.test" {
			found = d.Kind == "alias" && d.OwnershipState == "pending"
		}
	}
	if !found {
		t.Fatalf("pending alias missing from tenant site record: %+v", record.Domains)
	}
	if r := createTestSite(t, h, sqlOtherToken, "site-b", "b.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site B: %d %s", r.Code, r.Body.String())
	}
	if r := call(h, http.MethodPost, "/api/v1/sites/site-b/domains", sqlOtherToken, "", `{"domain":"ALIAS.Example.Test."}`); r.Code != http.StatusConflict {
		t.Fatalf("cross-tenant duplicate alias claim returned %d", r.Code)
	}
}

func TestConcurrentSiteAliasAddHasSingleWinner(t *testing.T) {
	server, _, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-a", "a.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	path := "/api/v1/sites/site-a/domains"
	start := make(chan struct{})
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			<-start
			codes <- call(h, http.MethodPost, path, secret, "", `{"domain":"race.example.test"}`).Code
		}()
	}
	close(start)
	a, b := <-codes, <-codes
	if !((a == http.StatusCreated && b == http.StatusConflict) ||
		(a == http.StatusConflict && b == http.StatusCreated)) {
		t.Fatalf("concurrent alias creation statuses=(%d,%d), want one claim and one conflict", a, b)
	}
}

func TestConcurrentSiteAliasAddAtLimit(t *testing.T) {
	server, _, db := setupSiteAPI(t)
	ctx := context.Background()
	spec := sites.SiteSpec{TenantID: "tenant-a", SiteID: "site-a", PrimaryDomain: "primary.example.test", DocumentRoot: "sites/site-a/public"}
	for i := range sites.MaxAliases - 1 {
		spec.Aliases = append(spec.Aliases, fmt.Sprintf("alias-%d.example.test", i))
	}
	if err := server.SiteCatalog.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(2)
	h := server.Handler()
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, domain := range []string{"left.example.test", "right.example.test"} {
		go func() {
			<-start
			results <- call(h, http.MethodPost, "/api/v1/sites/site-a/domains", secret, "", fmt.Sprintf(`{"domain":%q}`, domain))
		}()
	}
	close(start)
	added, denied := <-results, <-results
	if denied.Code == http.StatusCreated {
		added, denied = denied, added
	}
	if added.Code != http.StatusCreated || denied.Code != http.StatusBadRequest {
		t.Fatalf("concurrent alias responses: %d %s, %d %s", added.Code, added.Body.String(), denied.Code, denied.Body.String())
	}
	var problem failure
	if err := json.Unmarshal(denied.Body.Bytes(), &problem); err != nil || problem.Error.Code != "invalid_site_request" {
		t.Fatalf("over-limit response: %s, err=%v", denied.Body.String(), err)
	}
	record, err := server.SiteCatalog.Get(ctx, spec.TenantID, spec.SiteID)
	if err != nil || len(record.Domains) != sites.MaxAliases+1 {
		t.Fatalf("domains=%d err=%v, want primary and %d aliases", len(record.Domains), err, sites.MaxAliases)
	}
	var audits int
	if err := db.QueryRow("SELECT count(*) FROM audit_events WHERE action='site.alias_added'").Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("alias add audit records=%d err=%v, want one", audits, err)
	}
}

func TestAddedAliasUsesItsOwnDNSProofBeforeBecomingVerified(t *testing.T) {
	server, lookup, _ := setupSiteAPI(t)
	h := server.Handler()
	if r := createTestSite(t, h, secret, "site-a", "a.example.test"); r.Code != http.StatusCreated {
		t.Fatalf("create site: %d %s", r.Code, r.Body.String())
	}
	added := call(h, http.MethodPost, "/api/v1/sites/site-a/domains", secret, "", `{"domain":"alias.example.test"}`)
	if added.Code != http.StatusCreated {
		t.Fatalf("add alias: %d %s", added.Code, added.Body.String())
	}
	beginPath := "/api/v1/sites/site-a/domains/alias.example.test/verification"
	begin := call(h, http.MethodPost, beginPath, secret, "", "")
	if begin.Code != http.StatusCreated {
		t.Fatalf("begin alias proof: %d %s", begin.Code, begin.Body.String())
	}
	var instruction sites.DomainVerificationInstruction
	if err := json.Unmarshal(begin.Body.Bytes(), &instruction); err != nil {
		t.Fatal(err)
	}
	if instruction.Name != "_tong-panel-challenge.alias.example.test" {
		t.Fatalf("alias challenge name=%q", instruction.Name)
	}
	lookup.set(instruction.Name+".", instruction.Value)
	completePath := beginPath + "/complete"
	completeBody := fmt.Sprintf(`{"value":%q}`, instruction.Value)
	if r := call(h, http.MethodPost, completePath, secret, "", completeBody); r.Code != http.StatusOK {
		t.Fatalf("complete alias proof: %d %s", r.Code, r.Body.String())
	}
	got := call(h, http.MethodGet, "/api/v1/sites/site-a", secret, "", "")
	if got.Code != http.StatusOK {
		t.Fatalf("site read after alias verification: %d %s", got.Code, got.Body.String())
	}
	var record sites.SiteRecord
	if err := json.Unmarshal(got.Body.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	states := make(map[string]string, len(record.Domains))
	for _, domain := range record.Domains {
		states[domain.Name] = domain.OwnershipState
	}
	if states["alias.example.test"] != "verified" || states["a.example.test"] != "pending" {
		t.Fatalf("unexpected per-domain ownership states: %#v", states)
	}
}
