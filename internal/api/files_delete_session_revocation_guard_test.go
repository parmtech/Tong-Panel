package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/rbac"
)

type filesDeleteRevocationTestFiles struct {
	entries     map[string][]byte
	removeCalls int
}

func (f *filesDeleteRevocationTestFiles) ListForTenant(string, string, int) ([]TenantFileEntry, error) {
	return nil, ErrFilesUnavailable
}

func (f *filesDeleteRevocationTestFiles) ReadForTenant(string, string, int64) ([]byte, error) {
	return nil, ErrFilesUnavailable
}

func (f *filesDeleteRevocationTestFiles) WriteNewForTenant(string, string, io.Reader, int64) (int64, error) {
	return 0, ErrFilesUnavailable
}

func (f *filesDeleteRevocationTestFiles) RemoveForTenant(tenantID, relative string) (int64, error) {
	f.removeCalls++
	key := tenantID + "/" + relative
	content, ok := f.entries[key]
	if !ok {
		return 0, ErrFileNotFound
	}
	delete(f.entries, key)
	return int64(len(content)), nil
}

type filesDeleteRevocationTestQuota struct {
	used            int64
	reserved        int64
	reserveCalls    int
	removeUsedCalls int
}

func (q *filesDeleteRevocationTestQuota) Reserve(string, int64) (FileQuotaReservation, error) {
	q.reserveCalls++
	return filesDeleteRevocationTestReservation{}, nil
}

func (q *filesDeleteRevocationTestQuota) RemoveUsed(_ string, bytes int64) error {
	q.removeUsedCalls++
	if bytes < 0 || q.used < bytes {
		return ErrFileQuotaAccounting
	}
	q.used -= bytes
	return nil
}

type filesDeleteRevocationTestReservation struct{}

func (filesDeleteRevocationTestReservation) Commit(int64) error { return nil }
func (filesDeleteRevocationTestReservation) Release() error     { return nil }

type filesDeleteRevocationTestBarrier struct{ acquireCalls int }

func (b *filesDeleteRevocationTestBarrier) Acquire(context.Context, string, bool) (func(), error) {
	b.acquireCalls++
	return func() {}, nil
}

func callFilesDeleteAfterAuthentication(s *Server, token, csrf, bearer string, beforeDispatch func(*http.Request, rbac.Principal)) (*httptest.ResponseRecorder, bool) {
	req := httptest.NewRequest(http.MethodDelete, "https://panel.test/api/v1/files/content?path=private.txt", nil)
	req.TLS = &tls.ConnectionState{}
	req.AddCookie(&http.Cookie{Name: auth.BrowserCookieName, Value: token})
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Origin", "https://panel.test")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	authenticated := false
	s.protected(func(w http.ResponseWriter, r *http.Request, p rbac.Principal) {
		authenticated = true
		if beforeDispatch != nil {
			beforeDispatch(r, p)
		}
		s.fileContent(w, r, p)
	})(rec, req)
	return rec, authenticated
}

// The blanket cookie-backed DELETE guard causes the 403; it does not recheck revocation.
func TestFilesDeleteRemainsDeniedAfterCommittedPostAuthenticationRevocation(t *testing.T) {
	for _, tc := range []struct {
		name              string
		bearer            string
		wantStatus        int
		wantErrorCode     string
		wantAuthenticated bool
	}{
		{name: "committed revocation before fileContent", wantStatus: http.StatusForbidden, wantErrorCode: "forbidden", wantAuthenticated: true},
		{name: "cookie plus valid bearer", bearer: secret, wantStatus: http.StatusUnauthorized, wantErrorCode: "unauthorized", wantAuthenticated: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sessions, db, token, csrf := setupCookieAPI(t)
			const content = "preserve this file"
			fileKey := "tenant-a/private.txt"
			files := &filesDeleteRevocationTestFiles{entries: map[string][]byte{fileKey: []byte(content)}}
			quota := &filesDeleteRevocationTestQuota{used: int64(len(content)), reserved: 0}
			barrier := &filesDeleteRevocationTestBarrier{}
			s.Files = files
			s.FileQuota = quota
			s.FileMutationBarrier = barrier

			if tc.bearer != "" {
				if _, ok := s.Keys.Check("Bearer " + tc.bearer); !ok {
					t.Fatal("test bearer is not configured as a valid developer token")
				}
			}

			intercepted := false
			rec, authenticated := callFilesDeleteAfterAuthentication(s, token, csrf, tc.bearer, func(r *http.Request, p rbac.Principal) {
				intercepted = true
				if p.UserID != "u1" || p.TenantID != "tenant-a" {
					t.Fatalf("authenticated principal at dispatch = %q/%q, want u1/tenant-a", p.UserID, p.TenantID)
				}
				if !p.Can("files:write", p.TenantID) {
					t.Fatal("authenticated principal at dispatch cannot write files")
				}
				proof, ok := r.Context().Value(sessionProofKey{}).(auth.SessionReadProof)
				if !ok {
					t.Fatal("cookie session proof missing at fileContent dispatch")
				}
				if !proof.MatchesDatabase(db) {
					t.Fatal("cookie session proof is not bound to the authenticated database pool")
				}
				expectedProof, valid := sessions.ReadProof(token)
				if !valid || proof.Digest() != expectedProof.Digest() {
					t.Fatal("cookie session proof does not match the authenticated token")
				}
				if err := sessions.Revoke(token); err != nil {
					t.Fatalf("revoke authenticated session before fileContent dispatch: %v", err)
				}
				var revoked bool
				digest := proof.Digest()
				if err := db.QueryRow("SELECT revoked_at IS NOT NULL FROM sessions WHERE token_sha256=?", digest[:]).Scan(&revoked); err != nil || !revoked {
					t.Fatalf("session revocation was not committed before fileContent: revoked=%t err=%v", revoked, err)
				}
			})

			if authenticated != tc.wantAuthenticated {
				t.Fatalf("middleware dispatched=%t, want %t (status=%d body=%s)", authenticated, tc.wantAuthenticated, rec.Code, rec.Body.String())
			}
			if intercepted != tc.wantAuthenticated {
				t.Fatalf("dispatch interception ran=%t, want %t", intercepted, tc.wantAuthenticated)
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("DELETE status=%d body=%s, want %d", rec.Code, rec.Body.String(), tc.wantStatus)
			}
			var response failure
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Error.Code != tc.wantErrorCode {
				t.Fatalf("DELETE error=%s code=%q err=%v, want %q", rec.Body.String(), response.Error.Code, err, tc.wantErrorCode)
			}
			if barrier.acquireCalls != 0 {
				t.Fatalf("DELETE acquired mutation barrier %d times", barrier.acquireCalls)
			}
			if files.removeCalls != 0 {
				t.Fatalf("DELETE invoked file removal %d times", files.removeCalls)
			}
			if quota.reserveCalls != 0 || quota.removeUsedCalls != 0 {
				t.Fatalf("DELETE called quota adapter reserve=%d removeUsed=%d times", quota.reserveCalls, quota.removeUsedCalls)
			}
			if got := files.entries[fileKey]; !bytes.Equal(got, []byte(content)) {
				t.Fatalf("DELETE changed file content: got=%q", got)
			}
			if quota.used != int64(len(content)) || quota.reserved != 0 {
				t.Fatalf("DELETE changed quota: used=%d reserved=%d", quota.used, quota.reserved)
			}
		})
	}
}
