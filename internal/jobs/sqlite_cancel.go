package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/parmtech/tong-panel/internal/auth"
)

// Cancelled denotes a queued job withdrawn before any worker lease.
// In-flight jobs cannot be cancelled safely without host-side fencing.
const Cancelled = "cancelled"

func cancelAuthorizationError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return ErrNotFound
}

// ErrJobNotCancelable means the job has already been leased or finalized.
var ErrJobNotCancelable = errors.New("job is not safely cancellable")

// CancelFor atomically withdraws only the active requester's own queued job.
// It uses the same BEGIN IMMEDIATE lock as ClaimNext, preventing cancel/claim
// from both succeeding. It never sends a signal to workers or the Linux host.
// A repeat cancel is idempotent without a duplicate audit record.
func (s *SQLiteStore) CancelFor(tenant, requester, id string) (Job, error) {
	if s == nil {
		return Job{}, ErrNotFound
	}
	return s.CancelForContext(s.ctx, tenant, requester, id)
}

// CancelForContext withdraws a queued job while honoring caller cancellation.
// HTTP handlers should pass their request context to bound lock and pool waits.
func (s *SQLiteStore) CancelForContext(ctx context.Context, tenant, requester, id string) (Job, error) {
	return s.CancelForSession(ctx, tenant, requester, id, nil)
}

// CancelForSession rechecks a browser session under the same writer reservation
// as cancellation and its audit. A nil proof retains the trusted bearer path.
func (s *SQLiteStore) CancelForSession(ctx context.Context, tenant, requester, id string, proof *auth.SessionReadProof) (Job, error) {
	var sessionNow func() time.Time
	if proof != nil {
		sessionNow = proof.Now
	}
	return s.cancelForSession(ctx, tenant, requester, id, proof, sessionNow)
}

// The private clock argument allows deterministic checks of expiry between
// authorization and commit without exposing a configurable authentication clock.
func (s *SQLiteStore) cancelForSession(ctx context.Context, tenant, requester, id string, proof *auth.SessionReadProof, sessionNow func() time.Time) (Job, error) {
	if s == nil || s.db == nil || tenant == "" || requester == "" ||
		len(tenant) > 128 || len(requester) > 128 || len(id) != 32 {
		return Job{}, ErrNotFound
	}
	if proof != nil && !proof.MatchesDatabase(s.db) {
		return Job{}, errSessionReadUnavailable
	}
	var cancelled Job
	var observedExpiry string
	var observedAt time.Time
	var observedAbsolute bool
	err := withImmediate(ctx, s.db, func(q sqliteSession) error {
		checkDeadline := func() error { return nil }
		if proof != nil {
			digest := proof.Digest()
			var expiry string
			var idle int64
			err := q.QueryRowContext(ctx, jobSessionReadAuthorization, digest[:], tenant, requester).Scan(&expiry, &idle)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSessionDenied
			}
			if err != nil {
				return err
			}
			expires, err := time.Parse(time.RFC3339Nano, expiry)
			if err != nil {
				return ErrSessionDenied
			}
			checkDeadline = func() error {
				now := sessionNow()
				absolute := !now.Before(expires)
				if absolute || idle <= now.Unix() {
					observedExpiry, observedAt, observedAbsolute = expiry, now, absolute
					return ErrSessionDenied
				}
				return nil
			}
			if err := checkDeadline(); err != nil {
				return err
			}
		}
		// Recheck current access, not just the identity that created the job.
		// Never reveal another tenant's or another requester's job IDs.
		if err := authorizedRequester(ctx, q, tenant, requester, "jobs:cancel"); err != nil {
			return cancelAuthorizationError(err)
		}
		var err error
		cancelled, err = scanJob(q.QueryRowContext(ctx,
			"SELECT id,tenant_id,kind,state,idempotency_key,created_at,updated_at,requested_by "+
				"FROM jobs WHERE tenant_id=? AND requested_by=? AND id=?",
			tenant, requester, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		switch cancelled.State {
		case Cancelled:
			return checkDeadline() // repeat request: no duplicate audit event
		case Queued:
			// Only an unclaimed job may transition to cancelled.
		default:
			return ErrJobNotCancelable
		}

		now := s.now().UTC()
		result, err := q.ExecContext(ctx,
			"UPDATE jobs SET state='cancelled',available_at=NULL,updated_at=? "+
				"WHERE tenant_id=? AND requested_by=? AND id=? AND state='queued'",
			dbTime(now), tenant, requester, id)
		if err != nil {
			return err
		}
		if !oneRow(result) {
			return ErrJobNotCancelable
		}
		cancelled.State, cancelled.UpdatedAt = Cancelled, now
		// Fail closed and roll back the cancellation if audit insert fails.
		if err := appendAudit(ctx, q, cancelled, "job.cancelled", now); err != nil {
			return err
		}
		return checkDeadline()
	})
	if observedExpiry != "" {
		// withImmediate must release its writer and connection before the
		// conditional revoker acquires a writer on the same single-connection pool.
		if revokeErr := proof.RevokeObservedExpiry(ctx, observedExpiry, observedAt, observedAbsolute); revokeErr != nil {
			return Job{}, fmt.Errorf("record job cancellation session expiry: %w", revokeErr)
		}
		return Job{}, ErrSessionDenied
	}
	if errors.Is(err, ErrSessionDenied) {
		return Job{}, ErrSessionDenied
	}
	return cancelled, err
}
