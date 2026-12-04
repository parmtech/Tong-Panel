package jobs

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSQLiteCancelSessionExpiresBeforeCommit(t *testing.T) {
	for _, deadline := range []string{"absolute", "idle"} {
		for _, state := range []string{Queued, Cancelled} {
			t.Run(deadline+"/"+state, func(t *testing.T) {
				s, _ := openTestSQLiteStore(t)
				job, err := s.CreateFor("tenant-a", "user-a", KindNoop, "cancel-session-expiry")
				if err != nil {
					t.Fatal(err)
				}
				wantAudits := 0
				if state == Cancelled {
					job, err = s.CancelFor("tenant-a", "user-a", job.ID)
					if err != nil {
						t.Fatal(err)
					}
					wantAudits = 1
				}
				proof := jobSessionProof(t, s)
				start := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
				boundary := start.Add(time.Minute)
				expires, idle := start.Add(time.Hour), start.Add(time.Hour).Unix()
				if deadline == "absolute" {
					expires = boundary
				} else {
					idle = boundary.Unix()
				}
				if _, err := s.db.Exec("UPDATE sessions SET expires_at=?,idle_deadline_unix=?", expires.Format(time.RFC3339Nano), idle); err != nil {
					t.Fatal(err)
				}
				calls := 0
				now := func() time.Time {
					calls++
					if calls == 1 {
						return start
					}
					return boundary
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				got, err := s.cancelForSession(ctx, "tenant-a", "user-a", job.ID, proof, now)
				if !errors.Is(err, ErrSessionDenied) || got != (Job{}) || calls != 2 {
					t.Fatalf("expired cancel: job=%+v err=%v clock calls=%d", got, err, calls)
				}
				persisted, err := s.Get("tenant-a", job.ID)
				if err != nil || persisted.State != state || !persisted.UpdatedAt.Equal(job.UpdatedAt) {
					t.Fatalf("cancellation was not rolled back: job=%+v err=%v", persisted, err)
				}
				var audits int
				if err := s.db.QueryRow("SELECT count(*) FROM audit_events WHERE subject_id=? AND action='job.cancelled'", job.ID).Scan(&audits); err != nil || audits != wantAudits {
					t.Fatalf("audit count=%d, want %d: %v", audits, wantAudits, err)
				}
				var revokedAt string
				if err := s.db.QueryRow("SELECT revoked_at FROM sessions").Scan(&revokedAt); err != nil || revokedAt != boundary.Format(time.RFC3339Nano) {
					t.Fatalf("revoked_at=%q, want boundary: %v", revokedAt, err)
				}
				// Returning the clock to its original time cannot restore access.
				got, err = s.cancelForSession(ctx, "tenant-a", "user-a", job.ID, proof, func() time.Time { return start })
				if !errors.Is(err, ErrSessionDenied) || got != (Job{}) {
					t.Fatalf("clock rollback restored cancellation: job=%+v err=%v", got, err)
				}
			})
		}
	}
}

func TestSQLiteCancelSessionExpiryPersistenceFailureIsUnavailable(t *testing.T) {
	s, _ := openTestSQLiteStore(t)
	job, err := s.CreateFor("tenant-a", "user-a", KindNoop, "cancel-session-persistence")
	if err != nil {
		t.Fatal(err)
	}
	proof := jobSessionProof(t, s)
	start := proof.Now()
	boundary := start.Add(time.Minute)
	if _, err := s.db.Exec("UPDATE sessions SET expires_at=?,idle_deadline_unix=?", boundary.Format(time.RFC3339Nano), start.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	got, err := s.cancelForSession(ctx, "tenant-a", "user-a", job.ID, proof, func() time.Time {
		calls++
		if calls == 1 {
			return start
		}
		// Prevent the post-rollback revoker from acquiring its connection.
		cancel()
		return boundary
	})
	if got != (Job{}) || !errors.Is(err, context.Canceled) || errors.Is(err, ErrSessionDenied) {
		t.Fatalf("persistence failure: job=%+v err=%v", got, err)
	}
	persisted, err := s.Get("tenant-a", job.ID)
	if err != nil || persisted.State != Queued {
		t.Fatalf("failed revocation committed cancellation: job=%+v err=%v", persisted, err)
	}
	var audits int
	if err := s.db.QueryRow("SELECT count(*) FROM audit_events WHERE subject_id=? AND action='job.cancelled'", job.ID).Scan(&audits); err != nil || audits != 0 {
		t.Fatalf("audit count=%d, want 0: %v", audits, err)
	}
}
