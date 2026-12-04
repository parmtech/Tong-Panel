package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/jobs"
	"github.com/parmtech/tong-panel/internal/rbac"
)

func TestJobCancelRechecksCookieSessionAfterAuthentication(t *testing.T) {
	for _, state := range []string{"active", "revoked", "rotated", "absolute expiry", "idle expiry", "malformed expiry"} {
		t.Run(state, func(t *testing.T) {
			s, sessions, db, _, job := setupJobSessionRead(t)
			token, csrf, _, err := sessions.Issue(rbac.Principal{TenantID: "tenant-a", UserID: "u1", Role: rbac.Customer}, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			authenticated := false
			// Commit the session change after real cookie/CSRF authentication,
			// before the handler begins its cancellation transaction.
			handler := s.protected(func(w http.ResponseWriter, r *http.Request, p rbac.Principal) {
				authenticated = true
				var err error
				switch state {
				case "revoked":
					err = sessions.Revoke(token)
				case "rotated":
					_, _, _, err = sessions.Rotate(context.Background(), token)
				case "absolute expiry":
					_, err = db.Exec("UPDATE sessions SET expires_at=? WHERE identity_id='u1' AND revoked_at IS NULL", time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano))
				case "idle expiry":
					_, err = db.Exec("UPDATE sessions SET idle_deadline_unix=0 WHERE identity_id='u1' AND revoked_at IS NULL")
				case "malformed expiry":
					_, err = db.Exec("UPDATE sessions SET expires_at='malformed' WHERE identity_id='u1' AND revoked_at IS NULL")
				}
				if err != nil {
					t.Fatal(err)
				}
				s.jobDetail(w, r, p)
			})
			response := cookieCall(handler, http.MethodDelete, "/api/v1/jobs/"+job.ID, token, csrf, "https://panel.test", "")
			if !authenticated {
				t.Fatalf("request never authenticated: %d %s", response.Code, response.Body.String())
			}
			wantState, wantAudits := jobs.Queued, 0
			if state == "active" {
				wantState, wantAudits = jobs.Cancelled, 1
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), job.ID) {
					t.Fatalf("authorized cancellation: %d %s", response.Code, response.Body.String())
				}
			} else {
				assertPageAPIError(t, response, http.StatusUnauthorized, "unauthorized")
				for _, private := range []string{job.ID, job.IdempotencyKey, job.RequestedBy} {
					if strings.Contains(response.Body.String(), private) {
						t.Fatalf("denied cancellation exposed job field %q", private)
					}
				}
			}
			var persisted string
			if err := db.QueryRow("SELECT state FROM jobs WHERE id=?", job.ID).Scan(&persisted); err != nil || persisted != wantState {
				t.Fatalf("persisted state=%q, want %q: %v", persisted, wantState, err)
			}
			var audits int
			if err := db.QueryRow("SELECT count(*) FROM audit_events WHERE subject_id=? AND action='job.cancelled'", job.ID).Scan(&audits); err != nil || audits != wantAudits {
				t.Fatalf("cancellation audit count=%d, want %d: %v", audits, wantAudits, err)
			}
			if state == "absolute expiry" || state == "idle expiry" {
				proof, _ := sessions.ReadProof(token)
				digest := proof.Digest()
				var revoked bool
				if err := db.QueryRow("SELECT revoked_at IS NOT NULL FROM sessions WHERE token_sha256=?", digest[:]).Scan(&revoked); err != nil || !revoked {
					t.Fatalf("observed expiry was not durably revoked: revoked=%v err=%v", revoked, err)
				}
			}
		})
	}
}
