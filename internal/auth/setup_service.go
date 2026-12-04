// Package auth — first-login setup service (D1, TP2 Decision 1) and
// MFA-reset setup service (D3 / D-H, TP2 Decisions 2, 12, 13, 16).
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/parmtech/tong-panel/internal/database"
)

// ErrSetupDenied intentionally covers every setup failure — wrong,
// expired, reused or superseded secret or grant; an owner that has
// completed setup; a missing or expired setup session; a password
// outside 12–1024 bytes or a failed re-proof; a wrong or expired TOTP
// code; an out-of-order step; limiter denial; and infrastructure
// failures. Callers must not distinguish the cases (TP3 2.8: generic
// failures at the HTTP layer).
var ErrSetupDenied = errors.New("setup unavailable")

// errSetupStepNotAccepted is an internal signal, not a caller-facing
// error: a TOTP code that was valid at preflight but aged out before
// the writer transaction. The caller maps it to (false, nil) — the
// operator retries with a fresh code — rather than to a denial.
var errSetupStepNotAccepted = errors.New("setup TOTP step not accepted")

// SetupSession is the credential returned once when a bootstrap secret
// or a reset grant is presented. The token travels as the __Host-
// session cookie (Path /, per the round-16 D-E correction — a __Host-
// cookie MUST have Path /) and the CSRF value travels in the
// presentation response body; both are 256-bit values, and only their
// hashes are stored.
type SetupSession struct {
	Token   string
	CSRF    string
	Expires time.Time
}

// SetupState is the public state of a live setup session, for the HTTP
// layer's fencing. It carries no secret material.
type SetupState struct {
	PendingIdentityID string
	Username          string
	TenantName        string
	PasswordSet       bool
	TOTPActivated     bool
	Expires           time.Time
	Mode              string
	TenantID          string
	IdentityID        string
}

// SetupService is the trusted-caller-only setup service (D-H: one
// shared implementation, three issuance paths). It turns a verified
// entry proof — a bootstrap secret for first login, a reset grant
// for MFA reset, or a total-loss secret for the total-loss ceremony
// (TP2 round 22) — into a setup-scoped session and carries the operator
// through exactly two acts (TP2 Decision 1, round-12 F4): setting the
// strong owner password (first login) or re-proving it (reset and
// total-loss), and enrolling TOTP. Recovery-code issuance is a sub-step of the
// enrollment act — the codes are issued atomically with activation in
// CompleteSetup and returned once — and completion is the terminal
// transaction, not a third act. The service issues no ordinary session
// (Decision 2's no-session rule is scoped to ordinary/login sessions;
// a setup session is a different object — round-16 F2) and cannot
// touch any panel function: the owner it activates can only log in
// afterwards through the ordinary login path. There is no general
// login route here.
type SetupService struct {
	db       *sql.DB
	box      *MFASecretBox
	limiter  *SQLiteLoginLimiter
	budget   *PasswordVerifyBudget
	recovery *SQLiteRecoveryStore
	secrets  *BootstrapSecretStore
	config   ProductionAuthConfig
	proxies  *TrustedProxySet
	now      func() time.Time
}

func NewSetupService(db *sql.DB, box *MFASecretBox, limiter *SQLiteLoginLimiter, budget *PasswordVerifyBudget, recovery *SQLiteRecoveryStore, secrets *BootstrapSecretStore, config ProductionAuthConfig) (*SetupService, error) {
	if db == nil || box == nil || box.aead == nil ||
		limiter == nil || limiter.db != db || budget == nil ||
		budget.slots == nil || budget.verify == nil ||
		recovery == nil || recovery.db != db ||
		secrets == nil || secrets.db != db {
		return nil, ErrSetupDenied
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	proxies, err := NewTrustedProxySet(config.TrustedProxies)
	if err != nil {
		return nil, err
	}
	return &SetupService{
		db: db, box: box, limiter: limiter, budget: budget,
		recovery: recovery, secrets: secrets, config: config,
		proxies: proxies, now: time.Now,
	}, nil
}

// setupErr maps every failure to the single generic denial, except
// caller cancellation, which keeps its standard identity for trusted
// callers. Infrastructure errors (limiter, database) are deliberately
// indistinguishable from credential failures.
func setupErr(err error, ctx context.Context) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrSetupDenied) {
		return err
	}
	return ErrSetupDenied
}

// ValidateOrigin enforces the exact-Origin rule for setup requests
// against the configured public origin (ADR-009, TP3 6.3): TLS-only,
// exactly one Origin header, exact match. The live Host check in the
// API layer stays as the second layer.
func (s *SetupService) ValidateOrigin(r *http.Request) bool {
	if s == nil {
		return false
	}
	return ValidateConfiguredOrigin(s.config.PublicOrigin, r)
}

// ClientIP resolves the client address for the limiter and audit from
// the socket peer and X-Forwarded-For, trusting forwarded headers only
// from the configured proxies (T18). A spoofed header from an
// untrusted peer is ignored; a malformed header from a trusted proxy
// fails closed.
func (s *SetupService) ClientIP(r *http.Request) (string, error) {
	if s == nil || r == nil {
		return "", ErrSetupDenied
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return "", ErrSetupDenied
	}
	ip, err := ResolveClientIP(peer, r.Header.Get("X-Forwarded-For"), s.proxies)
	if err != nil {
		return "", ErrSetupDenied
	}
	return ip, nil
}

// setupRow is the stored state of one in-flight setup. mode is
// 'bootstrap' (secret-issued first login), 'reset' (grant-issued MFA
// reset) or 'total-loss' (total-loss-secret-issued MFA reset, TP2
// round 22); tenant_id/identity_id are the EXISTING subject the
// session is bound to (NULL for a bootstrap session with no owner
// yet — the owner is created at completion — and set for a bootstrap
// session bound to an unactivated owner and for every reset and
// total-loss session).
// secret_sha256 is the entry-proof hash (bootstrap-secret hash, reset-grant hash, or total-loss-secret hash). password_reproved_at is reset and total-loss mode only.
type setupRow struct {
	id                string
	secretHash        []byte
	pendingIdentityID string
	tokenHash         []byte
	csrfHash          []byte
	expires           time.Time
	presentedAt       time.Time
	ownerUsername     sql.NullString
	tenantName        sql.NullString
	passwordPHC       sql.NullString
	passwordSetAt     sql.NullString
	totpEnvelope      sql.NullString
	totpPendingExpiry sql.NullString
	totpLastStep      sql.NullInt64
	totpActivated     int
	totpConfirmedAt   sql.NullString
	mode              string
	tenantID          sql.NullString
	identityID        sql.NullString
	passwordReproved  sql.NullString
}

// passwordActDone reports whether the password act is done for this
// row's mode: a stored verifier (bootstrap) or a recorded re-proof
// (reset and total-loss — both re-prove the existing password, TP2
// round 22 Comment A).
func (r setupRow) passwordActDone() bool {
	if r.mode == "reset" || r.mode == "total-loss" {
		return r.passwordReproved.Valid
	}
	return r.passwordPHC.Valid
}

// scanSetupRow scans one setup_sessions row. Times are stored as
// RFC3339Nano text and parsed here: the SQLite driver does not scan
// TEXT into time.Time.
func scanSetupRow(row *sql.Row) (setupRow, error) {
	var r setupRow
	var expiresStr, presentedAtStr string
	err := row.Scan(&r.id, &r.secretHash, &r.pendingIdentityID, &r.tokenHash, &r.csrfHash,
		&expiresStr, &presentedAtStr, &r.ownerUsername, &r.tenantName, &r.passwordPHC,
		&r.passwordSetAt, &r.totpEnvelope, &r.totpPendingExpiry, &r.totpLastStep,
		&r.totpActivated, &r.totpConfirmedAt, &r.mode, &r.tenantID, &r.identityID, &r.passwordReproved)
	if err != nil {
		return r, err
	}
	r.expires, err = time.Parse(time.RFC3339Nano, expiresStr)
	if err != nil {
		return r, err
	}
	r.presentedAt, err = time.Parse(time.RFC3339Nano, presentedAtStr)
	if err != nil {
		return r, err
	}
	return r, nil
}

const setupRowColumns = `id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,
		expires_at,presented_at,owner_username,tenant_name,password_phc,password_set_at,
		totp_envelope,totp_pending_expires_at,totp_last_accepted_step,totp_activated,totp_confirmed_at,
		mode,tenant_id,identity_id,password_reproved_at`

// loadSetupRow reads a setup session by token hash. It reports whether
// the row exists, is unrevoked and is unexpired. It takes no lock: the
// service methods re-check inside their writer transactions, so a stale
// read here is harmless.
func (s *SetupService) loadSetupRow(ctx context.Context, tokenHash []byte) (setupRow, bool, error) {
	var row setupRow
	r, err := scanSetupRow(s.db.QueryRowContext(ctx, `SELECT `+setupRowColumns+`
		FROM setup_sessions WHERE token_sha256=? AND revoked_at IS NULL`, tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	row = r
	if !s.now().UTC().Before(row.expires) {
		return row, false, nil
	}
	return row, true, nil
}

// CheckSetup validates a setup session token for the HTTP layer. It
// returns the public state, or false for any invalid, expired or
// revoked token. It never accepts an ordinary session: setup sessions
// live in a separate table, so a token issued by the login path cannot
// resolve here, and vice versa.
func (s *SetupService) CheckSetup(ctx context.Context, token string) (SetupState, bool, error) {
	var state SetupState
	if s == nil || s.db == nil {
		return state, false, nil
	}
	hash, ok := sessionKey(token)
	if !ok {
		return state, false, nil
	}
	row, valid, err := s.loadSetupRow(ctx, hash[:])
	if err != nil || !valid {
		return state, false, err
	}
	state = SetupState{
		PendingIdentityID: row.pendingIdentityID,
		Username:          row.ownerUsername.String,
		TenantName:        row.tenantName.String,
		PasswordSet:       row.passwordActDone(),
		TOTPActivated:     row.totpActivated == 1,
		Expires:           row.expires,
		Mode:              row.mode,
		TenantID:          row.tenantID.String,
		IdentityID:        row.identityID.String,
	}
	return state, true, nil
}

// CheckSetupCSRF validates the CSRF token bound to a setup session.
// It performs the same lookup as CheckSetup, so a revoked or expired
// session fails here too.
func (s *SetupService) CheckSetupCSRF(ctx context.Context, token, csrf string) (bool, error) {
	if s == nil || s.db == nil {
		return false, nil
	}
	hash, ok := sessionKey(token)
	if !ok {
		return false, nil
	}
	row, valid, err := s.loadSetupRow(ctx, hash[:])
	if err != nil || !valid {
		return false, err
	}
	csrfKey, ok := sessionKey(csrf)
	if !ok {
		return false, nil
	}
	return subtle.ConstantTimeCompare(row.csrfHash, csrfKey[:]) == 1, nil
}

// setupTransaction runs fn in a writer transaction, rolling back on any
// error or uncommitted return. It mirrors the recovery store's helper.
func (s *SetupService) setupTransaction(ctx context.Context, fn func(*sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	restoreBusyTimeout, err := database.BeginImmediate(ctx, conn, 0)
	if err != nil {
		return err
	}
	defer restoreBusyTimeout()
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()
	if err := fn(conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

// setupAuditID mints an audit row ID.
func setupAuditID() (string, error) {
	return bootstrapID()
}

// setupAudit writes one audit_events row in the caller's transaction.
// The tenant must already exist (the table's FK requires it), so this
// is only called from CompleteSetup, after the tenant row exists (or
// already existed, for the bound-subject branches). createdAt may be
// the true time of an earlier step (the presentation); the setup row
// carries the step timestamps for exactly this reason. A call with no
// actor identity is a system event (actor_ref names the subsystem); a
// call with one is a user event for that identity.
func setupAudit(ctx context.Context, conn *sql.Conn, tenant, actorIdentityID, actorRef, action, subjectID string, createdAt time.Time) error {
	id, err := setupAuditID()
	if err != nil {
		return err
	}
	if actorIdentityID == "" {
		_, err = conn.ExecContext(ctx, `INSERT INTO audit_events(id,tenant_id,actor_kind,actor_ref,action,subject_id,request_id,created_at)
			VALUES(?,?,'system',?,?,?,?,?)`, id, tenant, actorRef, action, subjectID, id, createdAt.Format(time.RFC3339Nano))
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO audit_events(id,tenant_id,actor_identity_id,actor_kind,action,subject_id,request_id,created_at)
		VALUES(?,?,?,'user',?,?,?,?)`, id, tenant, actorIdentityID, action, subjectID, id, createdAt.Format(time.RFC3339Nano))
	return err
}

// auditSetupDeniedBestEffort writes one auth.setup_denied audit row
// for an identity-bound total-loss denial, in its own writer
// transaction, and ignores every failure. It is best-effort by
// design: the denial itself is the outcome, and an audit-write
// failure must not change it (and must not leak whether the audit
// store is healthy). It is only called where the tenant and identity
// are known — a presentation denial cannot name a tenant (the audit
// FK requires one), so presentation denials are not audited, and
// neither are first-login / reset denials (unchanged behaviour). The
// row records THAT a total-loss denial happened for this identity
// (the reason class); it records no password, secret, code, or
// distinguishing detail.
func (s *SetupService) auditSetupDeniedBestEffort(ctx context.Context, tenantID, identityID string) {
	if s == nil || s.db == nil || tenantID == "" || identityID == "" {
		return
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	restoreBusyTimeout, err := database.BeginImmediate(ctx, conn, 0)
	if err != nil {
		return
	}
	defer restoreBusyTimeout()
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()
	_ = setupAudit(ctx, conn, tenantID, "", "auth.setup", "auth.setup_denied", identityID, s.now().UTC())
	_, _ = conn.ExecContext(ctx, "COMMIT")
}

// limiterBucketForProof returns the limiter account-bucket key for a
// presented entry proof (bootstrap secret or reset grant): the SHA-256
// of the presented value, hex-encoded (round-13 Comment C — the
// account bucket is keyed by the presented secret's hash, so a wrong
// guess consumes only its own bucket, never the legitimate proof's
// budget). A malformed presentation gets the fixed "malformed" bucket:
// the source bucket still counts it, and the account bucket being
// shared is harmless (malformed presentations are denied anyway).
// The bucket key is a hash, never the proof value.
func limiterBucketForProof(hash []byte, valid bool) string {
	if !valid {
		return "malformed"
	}
	return hex.EncodeToString(hash)
}

// limiterBucketForSession returns the limiter account-bucket key for
// an act under an issued setup session: the session's token hash
// (round-13 Comment C — the setup session is the identity-in-setup).
func limiterBucketForSession(token string) string {
	hash, ok := sessionKey(token)
	if !ok {
		return "malformed"
	}
	return hex.EncodeToString(hash[:])
}

// admitSetup runs the limiter for one setup act, before any
// verification work (Decision 3: limiter before verification, no
// correct-credential bypass). The account bucket is the caller-supplied
// key; the source bucket is the trusted peer IP.
func (s *SetupService) admitSetup(ctx context.Context, accountKey, peerIP string) error {
	allowed, err := s.limiter.Admit(ctx, "setup", accountKey, peerIP)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrSetupDenied
	}
	return nil
}

// mintSetupSession creates the token/CSRF pair and the setup row in the
// caller's writer transaction. The caller has already verified the
// entry proof and decided the subject binding; this only mints and
// inserts. mode is 'bootstrap', 'reset' or 'total-loss'; tenantID/identityID are the
// existing subject (empty for a bootstrap session with no owner yet);
// pendingID is the identity the TOTP envelope is sealed under (the
// existing identity, or a freshly minted ID the owner is created with
// at completion); proofHash is the entry-proof hash (secret or grant).
func (s *SetupService) mintSetupSession(ctx context.Context, conn *sql.Conn, mode, tenantID, identityID, pendingID string, proofHash []byte, now time.Time) (SetupSession, error) {
	var session SetupSession
	var tokenRaw, csrfRaw, idRaw [32]byte
	if _, err := rand.Read(tokenRaw[:]); err != nil {
		return session, err
	}
	if _, err := rand.Read(csrfRaw[:]); err != nil {
		return session, err
	}
	if _, err := rand.Read(idRaw[:16]); err != nil {
		return session, err
	}
	defer clear(tokenRaw[:])
	defer clear(csrfRaw[:])
	tokenHash := sha256.Sum256(tokenRaw[:])
	csrfHash := sha256.Sum256(csrfRaw[:])
	expires := now.Add(SetupSessionLifetime)
	var tenantArg, identityArg any
	if tenantID != "" {
		tenantArg = tenantID
	}
	if identityID != "" {
		identityArg = identityID
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO setup_sessions(id,secret_sha256,pending_identity_id,token_sha256,csrf_sha256,expires_at,presented_at,mode,tenant_id,identity_id) VALUES(?,?,?,?,?,?,?,?,?,?)",
		hex.EncodeToString(idRaw[:16]), proofHash, pendingID,
		tokenHash[:], csrfHash[:], expires.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
		mode, tenantArg, identityArg); err != nil {
		return session, err
	}
	return SetupSession{
		Token:   hex.EncodeToString(tokenRaw[:]),
		CSRF:    hex.EncodeToString(csrfRaw[:]),
		Expires: expires,
	}, nil
}

// cleanupExpiredSetups deletes expired setup rows and consumed
// bootstrap-secret rows whose setup is gone, so an abandoned setup
// leaves no credential material behind. It runs inside the caller's
// writer transaction.
func cleanupExpiredSetups(ctx context.Context, conn *sql.Conn, now time.Time) error {
	if _, err := conn.ExecContext(ctx, "DELETE FROM setup_sessions WHERE expires_at<=? AND revoked_at IS NULL", now.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM bootstrap_secrets WHERE consumed_at IS NOT NULL AND secret_sha256 NOT IN (SELECT secret_sha256 FROM setup_sessions)"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM bootstrap_secrets WHERE consumed_at IS NULL AND expires_at<=?", now.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return nil
}

// PresentSecret verifies a bootstrap secret and issues the setup
// session (first-login issuance path). The limiter runs before
// verification, on the presented secret's hash (round-13 Comment C).
// Verification, consumption and the T6 gate run in one writer
// transaction: hash match, unconsumed, unexpired, and no owner has
// completed setup — any mismatch is the same generic denial, and
// concurrent presentations have exactly one winner. The gate is
// checked BEFORE consumption, so a denied attempt does not burn the
// secret. On success the secret is marked consumed (single-use from
// that moment) and a 15-minute setup session is issued. Subject
// binding: if an unactivated owner exists (TP4 Stage 6 creates the
// password-only owner before the secret is issued), the session binds
// to it (pending ID = the existing identity ID); if no owner exists,
// the session carries a freshly minted pending identity ID and the
// owner is created at completion with that ID.
func (s *SetupService) PresentSecret(ctx context.Context, secret, peerIP string) (session SetupSession, err error) {
	if s == nil || s.db == nil || s.secrets == nil || s.limiter == nil {
		return session, ErrSetupDenied
	}
	defer func() { err = setupErr(err, ctx) }()
	if err := ctx.Err(); err != nil {
		return session, err
	}
	hash, valid := secretHash(secret)
	if err := s.admitSetup(ctx, limiterBucketForProof(hash, valid), peerIP); err != nil {
		return session, err
	}
	now := s.now().UTC()
	err = s.setupTransaction(ctx, func(conn *sql.Conn) error {
		if activatedOwnerExists(ctx, conn) {
			return ErrSetupDenied
		}
		consumedHash, ok, err := s.secrets.consumeInTransaction(ctx, conn, secret, "first-login", now)
		if err != nil {
			return err
		}
		if !ok {
			return ErrSetupDenied
		}
		tenantID, identityID, found, err := unactivatedOwner(ctx, conn)
		if err != nil {
			return ErrSetupDenied
		}
		pendingID := identityID
		if !found {
			var pendingRaw [16]byte
			if _, err := rand.Read(pendingRaw[:]); err != nil {
				return err
			}
			pendingID = hex.EncodeToString(pendingRaw[:])
			tenantID, identityID = "", ""
		}
		issued, err := s.mintSetupSession(ctx, conn, "bootstrap", tenantID, identityID, pendingID, consumedHash, now)
		if err != nil {
			return err
		}
		session = issued
		return cleanupExpiredSetups(ctx, conn, now)
	})
	if err != nil {
		return session, err
	}
	return session, nil
}

// PresentGrant verifies a reset grant and issues the setup session
// (MFA-reset issuance path, D-H). The limiter runs before
// verification, on the presented grant's hash — the same discipline
// as the secret path. Verification and consumption run in one writer
// transaction: the grant must match, be unconsumed and unexpired,
// and the identity it names must exist with an active enrollment
// (the enrollment the reset replaces); any mismatch is the same
// generic denial, and concurrent presentations have exactly one
// winner. The session binds to the existing activated owner
// (pending ID = the identity ID) with mode 'reset'. No ordinary
// session is issued (Decision 2's no-session rule, scoped to
// ordinary/login sessions — round-16 F2); the setup session is the
// only credential the grant yields, and it authorises exactly the
// two acts.
func (s *SetupService) PresentGrant(ctx context.Context, grant, peerIP string) (session SetupSession, err error) {
	if s == nil || s.db == nil || s.limiter == nil {
		return session, ErrSetupDenied
	}
	defer func() { err = setupErr(err, ctx) }()
	if err := ctx.Err(); err != nil {
		return session, err
	}
	hash, valid := resetGrantHash(grant)
	if err := s.admitSetup(ctx, limiterBucketForProof(hash, valid), peerIP); err != nil {
		return session, err
	}
	if !valid {
		return session, ErrSetupDenied
	}
	now := s.now().UTC()
	err = s.setupTransaction(ctx, func(conn *sql.Conn) error {
		var tenantID, identityID string
		var consumed sql.NullString
		var expires string
		err := conn.QueryRowContext(ctx,
			"SELECT tenant_id,identity_id,consumed_at,expires_at FROM mfa_reset_grants WHERE grant_sha256=?",
			hash).Scan(&tenantID, &identityID, &consumed, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSetupDenied
		}
		if err != nil {
			return err
		}
		if consumed.Valid {
			return ErrSetupDenied
		}
		expiry, err := time.Parse(time.RFC3339Nano, expires)
		if err != nil || !now.Before(expiry) {
			return ErrSetupDenied
		}
		// The identity must exist, be enabled, belong to an active
		// tenant, and hold an active enrollment — the enrollment the
		// reset replaces. The completion re-checks the enrollment
		// snapshot; this is the presentation-time gate.
		var enrollment sql.NullString
		err = conn.QueryRowContext(ctx, `SELECT e.secret_envelope FROM identities i
			JOIN memberships m ON m.identity_id=i.id AND m.tenant_id=?
			JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
			JOIN mfa_totp_enrollments e ON e.identity_id=i.id AND e.status='active'
			WHERE i.id=? AND i.disabled=0 AND i.password_phc IS NOT NULL`,
			tenantID, identityID).Scan(&enrollment)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSetupDenied
		}
		if err != nil {
			return err
		}
		if !enrollment.Valid {
			return ErrSetupDenied
		}
		result, err := conn.ExecContext(ctx,
			"UPDATE mfa_reset_grants SET consumed_at=? WHERE identity_id=? AND tenant_id=? AND grant_sha256=? AND consumed_at IS NULL",
			now.Format(time.RFC3339Nano), identityID, tenantID, hash)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSetupDenied
		}
		issued, err := s.mintSetupSession(ctx, conn, "reset", tenantID, identityID, identityID, hash, now)
		if err != nil {
			return err
		}
		session = issued
		return cleanupExpiredSetups(ctx, conn, now)
	})
	if err != nil {
		return session, err
	}
	return session, nil
}

// PresentTotalLossSecret verifies a total-loss secret and issues the
// setup session (total-loss issuance path, TP2 round 22, Comments B
// + C). The limiter runs before verification, on the presented
// secret's hash — the same discipline as the secret path.
// Verification, the was-activated gate and consumption run in one
// writer transaction: hash match, purpose='total-loss', unconsumed,
// unexpired, and the owner has completed setup once (owner-role
// membership + password verifier + recovery set; the enrollment may
// be active or revoked) — any mismatch is the same generic denial,
// and concurrent presentations have exactly one winner. The gate is
// checked BEFORE consumption, so a denied attempt does not burn the
// secret. On success the secret is marked consumed (single-use from
// that moment), a 15-minute setup session bound to the existing
// activated owner is issued (pending ID = the identity ID, mode
// 'total-loss'), and auth.total_loss_secret_presented is audited in
// the same transaction. A first-login secret presented here is denied
// (wrong purpose), as a total-loss secret presented to
// /setup/first-login is. No ordinary session is issued.
func (s *SetupService) PresentTotalLossSecret(ctx context.Context, secret, peerIP string) (session SetupSession, err error) {
	if s == nil || s.db == nil || s.secrets == nil || s.limiter == nil {
		return session, ErrSetupDenied
	}
	defer func() { err = setupErr(err, ctx) }()
	if err := ctx.Err(); err != nil {
		return session, err
	}
	hash, valid := secretHash(secret)
	if err := s.admitSetup(ctx, limiterBucketForProof(hash, valid), peerIP); err != nil {
		return session, err
	}
	now := s.now().UTC()
	err = s.setupTransaction(ctx, func(conn *sql.Conn) error {
		verifiedHash, ok, err := s.secrets.verifySecretRow(ctx, conn, secret, "total-loss", now)
		if err != nil {
			return err
		}
		if !ok {
			return ErrSetupDenied
		}
		tenantID, identityID, found, err := wasActivatedOwner(ctx, conn)
		if err != nil {
			return ErrSetupDenied
		}
		if !found {
			return ErrSetupDenied
		}
		consumed, err := s.secrets.consumeSecretRow(ctx, conn, verifiedHash, now)
		if err != nil {
			return err
		}
		if !consumed {
			return ErrSetupDenied
		}
		issued, err := s.mintSetupSession(ctx, conn, "total-loss", tenantID, identityID, identityID, verifiedHash, now)
		if err != nil {
			return err
		}
		session = issued
		if err := setupAudit(ctx, conn, tenantID, "", "auth.setup", "auth.total_loss_secret_presented", hex.EncodeToString(verifiedHash), now); err != nil {
			return err
		}
		return cleanupExpiredSetups(ctx, conn, now)
	})
	if err != nil {
		return session, err
	}
	return session, nil
}

// SetPassword is the first of the two setup acts. In bootstrap mode
// it records the owner username, tenant name and Argon2id password
// hash on the setup row (the identity does not exist yet — the values
// are stored here and the owner is created at completion, or the
// existing unactivated owner is activated with them). In reset mode
// it RE-PROVES the existing password (D-H: the password act is 'set'
// in first login and 're-prove' in reset): the presented username and
// tenant must match the bound identity, and the password is verified
// against the stored verifier — the verifier is NOT changed. The
// limiter runs before any KDF work, on the setup session's own token
// hash (round-13 Comment C), so password hashing/verification is
// admission-bounded exactly as in the login path. Bounds are checked
// before any KDF work (12–1024 bytes, TP3 2.2). Setting the password
// again overwrites it: the operator may correct a typo, and the setup
// token is already the whole credential for this flow.
func (s *SetupService) SetPassword(ctx context.Context, token, username, tenantName string, password []byte, peerIP string) (err error) {
	if s == nil || s.db == nil || s.limiter == nil || s.budget == nil {
		return ErrSetupDenied
	}
	defer func() { err = setupErr(err, ctx) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !bootstrapUsername(username) || !bootstrapTenantName(tenantName) {
		return ErrSetupDenied
	}
	if len(password) < 12 || len(password) > maxPasswordBytes {
		return ErrSetupDenied
	}
	if err := s.admitSetup(ctx, limiterBucketForSession(token), peerIP); err != nil {
		return err
	}
	tokenHash, ok := sessionKey(token)
	if !ok {
		return ErrSetupDenied
	}
	row, valid, err := s.loadSetupRow(ctx, tokenHash[:])
	if err != nil {
		return err
	}
	if !valid {
		return ErrSetupDenied
	}
	if row.mode == "reset" || row.mode == "total-loss" {
		return s.reprovePassword(ctx, tokenHash[:], row, username, tenantName, password)
	}
	// Hashing precedes locking, as in the login path.
	phc, err := s.budget.Hash(password)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	return s.setupTransaction(ctx, func(conn *sql.Conn) error {
		current, err := s.loadSetupRowTx(ctx, conn, tokenHash[:])
		if err != nil {
			return err
		}
		if current == nil || current.mode != "bootstrap" {
			return ErrSetupDenied
		}
		if activatedOwnerExists(ctx, conn) {
			return ErrSetupDenied
		}
		// A bound unactivated owner must match the presented names.
		if current.identityID.Valid {
			if err := s.checkBoundNames(ctx, conn, current, username, tenantName); err != nil {
				return err
			}
		}
		result, err := conn.ExecContext(ctx,
			"UPDATE setup_sessions SET owner_username=?,tenant_name=?,password_phc=?,password_set_at=? WHERE id=? AND revoked_at IS NULL",
			username, tenantName, phc, now.Format(time.RFC3339Nano), current.id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSetupDenied
		}
		return nil
	})
}

// checkBoundNames verifies that a presented username/tenant name match
// the existing subject a setup session is bound to. It is the
// reset-mode and bound-bootstrap-mode guard: the acts address the
// bound identity, never an arbitrary one.
func (s *SetupService) checkBoundNames(ctx context.Context, conn *sql.Conn, row *setupRow, username, tenantName string) error {
	var storedUsername, storedTenant string
	err := conn.QueryRowContext(ctx, `SELECT i.username,t.name FROM identities i
		JOIN tenants t ON t.id=?
		WHERE i.id=?`, row.tenantID.String, row.identityID.String).
		Scan(&storedUsername, &storedTenant)
	if err != nil {
		return ErrSetupDenied
	}
	if storedUsername != username || storedTenant != tenantName {
		return ErrSetupDenied
	}
	return nil
}

// reprovePassword is the reset-mode and total-loss-mode password act:
// it verifies the presented password against the bound identity's
// stored verifier and records the re-proof time on the setup row. The
// verifier is never changed here. A wrong password is the same generic
// denial as any other step failure, with no state change. In
// total-loss mode a wrong re-proof is also audited (best-effort,
// auth.setup_denied — the identity is known, so the audit FK is
// satisfied; a presentation denial cannot be audited, because no
// tenant is known then).
func (s *SetupService) reprovePassword(ctx context.Context, tokenHash []byte, row setupRow, username, tenantName string, password []byte) error {
	if !row.tenantID.Valid || !row.identityID.Valid {
		return ErrSetupDenied
	}
	var storedPHC sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT i.password_phc FROM identities i
		JOIN tenants t ON t.id=?
		WHERE i.id=? AND i.disabled=0 AND t.status='active'`,
		row.tenantID.String, row.identityID.String).Scan(&storedPHC)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSetupDenied
		}
		return err
	}
	if !storedPHC.Valid {
		return ErrSetupDenied
	}
	if err := s.checkBoundNamesTx(ctx, row, username, tenantName); err != nil {
		return err
	}
	verified, err := s.budget.Verify(password, storedPHC.String)
	if err != nil || !verified {
		if row.mode == "total-loss" {
			s.auditSetupDeniedBestEffort(ctx, row.tenantID.String, row.identityID.String)
		}
		return ErrSetupDenied
	}
	now := s.now().UTC()
	return s.setupTransaction(ctx, func(conn *sql.Conn) error {
		current, err := s.loadSetupRowTx(ctx, conn, tokenHash)
		if err != nil {
			return err
		}
		if current == nil || (current.mode != "reset" && current.mode != "total-loss") {
			return ErrSetupDenied
		}
		result, err := conn.ExecContext(ctx,
			"UPDATE setup_sessions SET password_reproved_at=? WHERE id=? AND revoked_at IS NULL",
			now.Format(time.RFC3339Nano), current.id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSetupDenied
		}
		return nil
	})
}

// checkBoundNamesTx is checkBoundNames on the service handle (outside
// a writer transaction) — the re-proof read path.
func (s *SetupService) checkBoundNamesTx(ctx context.Context, row setupRow, username, tenantName string) error {
	var storedUsername, storedTenant string
	err := s.db.QueryRowContext(ctx, `SELECT i.username,t.name FROM identities i
		JOIN tenants t ON t.id=?
		WHERE i.id=?`, row.tenantID.String, row.identityID.String).
		Scan(&storedUsername, &storedTenant)
	if err != nil {
		return ErrSetupDenied
	}
	if storedUsername != username || storedTenant != tenantName {
		return ErrSetupDenied
	}
	return nil
}

// setupOTPAUTHURI renders the otpauth URI for a TOTP secret, for the
// operator's authenticator app (QR scan). The secret is base32 without
// padding; the issuer is the panel product name and the account is the
// owner username chosen in the password act.
func setupOTPAUTHURI(username string, secret []byte) string {
	issuer := "Tong Panel"
	encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
	label := url.PathEscape(issuer + ":" + username)
	return "otpauth://totp/" + label +
		"?secret=" + encoded +
		"&issuer=" + url.QueryEscape(issuer) +
		"&algorithm=SHA1&digits=6&period=30"
}

// BeginTOTP is the second setup act, first half: it generates a fresh
// 160-bit TOTP secret, seals it under the pending identity ID, and
// stores the envelope on the setup row with a 10-minute pending
// window. It replaces only an expired pending attempt, never a live
// one — the same guard BeginTrusted applies to ordinary enrollment.
// The secret and its otpauth URI are returned once, over TLS. The
// limiter runs before verification, on the setup session's token hash
// — except in total-loss mode, where round-20 E3 applies (TP2 round
// 22, Comment A): begin does no verification work, so no admission
// is consumed there. The password act must be done first (a verifier
// stored, or a re-proof recorded, per the row's mode).
func (s *SetupService) BeginTOTP(ctx context.Context, token, peerIP string) (uri, base32Secret string, err error) {
	if s == nil || s.db == nil || s.box == nil {
		return "", "", ErrSetupDenied
	}
	defer func() { err = setupErr(err, ctx) }()
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	tokenHash, ok := sessionKey(token)
	if !ok {
		return "", "", ErrSetupDenied
	}
	row, valid, err := s.loadSetupRow(ctx, tokenHash[:])
	if err != nil {
		return "", "", err
	}
	if !valid || !row.passwordActDone() {
		return "", "", ErrSetupDenied
	}
	// E3: begin does no verification work, so it consumes no
	// admission in ANY mode (round 20, confirmed round 30 — E3 is
	// by act, not by mode: only acts that do verification work are
	// admitted; the 15-min session bound is the discipline for the
	// rest). The old mode condition (total-loss only) is removed.
	secret := make([]byte, 20)
	delivered := false
	defer func() {
		if !delivered {
			clear(secret)
		}
	}()
	if _, err := rand.Read(secret); err != nil {
		return "", "", err
	}
	if row.totpEnvelope.Valid {
		expiry, perr := time.Parse(time.RFC3339Nano, row.totpPendingExpiry.String)
		if perr == nil && row.totpActivated == 0 && s.now().UTC().Before(expiry) {
			return "", "", ErrSetupDenied
		}
	}
	envelope, err := s.box.Seal(row.pendingIdentityID, secret)
	if err != nil {
		return "", "", err
	}
	now := s.now().UTC()
	pendingExpiry := now.Add(10 * time.Minute)
	err = s.setupTransaction(ctx, func(conn *sql.Conn) error {
		var currentEnvelope sql.NullString
		var currentExpiry sql.NullString
		var currentActivated int
		var currentExpires string
		err := conn.QueryRowContext(ctx,
			"SELECT totp_envelope,totp_pending_expires_at,totp_activated,expires_at FROM setup_sessions WHERE token_sha256=? AND revoked_at IS NULL",
			tokenHash[:]).Scan(&currentEnvelope, &currentExpiry, &currentActivated, &currentExpires)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSetupDenied
		}
		if err != nil {
			return err
		}
		expiry, err := time.Parse(time.RFC3339Nano, currentExpires)
		if err != nil || !now.Before(expiry) {
			return ErrSetupDenied
		}
		// The password act must still be done inside the transaction
		// (a concurrent completion deletes the row; the re-check
		// below covers it via the row lookup, and the password state
		// is re-read here for the mode).
		var passwordDone int
		err = conn.QueryRowContext(ctx,
			"SELECT CASE WHEN mode IN ('reset','total-loss') THEN password_reproved_at IS NOT NULL ELSE password_phc IS NOT NULL END FROM setup_sessions WHERE token_sha256=? AND revoked_at IS NULL",
			tokenHash[:]).Scan(&passwordDone)
		if err != nil || passwordDone != 1 {
			return ErrSetupDenied
		}
		if currentEnvelope.Valid && currentActivated == 0 {
			pending, perr := time.Parse(time.RFC3339Nano, currentExpiry.String)
			if perr == nil && now.Before(pending) {
				return ErrSetupDenied
			}
		}
		result, err := conn.ExecContext(ctx,
			"UPDATE setup_sessions SET totp_envelope=?,totp_pending_expires_at=?,totp_last_accepted_step=NULL,totp_activated=0,totp_confirmed_at=NULL WHERE token_sha256=? AND revoked_at IS NULL",
			envelope, pendingExpiry.Format(time.RFC3339Nano), tokenHash[:])
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSetupDenied
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	delivered = true
	encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
	return setupOTPAUTHURI(row.ownerUsername.String, secret), encoded, nil
}

// ConfirmTOTP is the second setup act, second half: it verifies the
// current TOTP code against the pending envelope and activates the
// enrollment (on the setup row — the identities row does not exist
// yet in the no-owner bootstrap case). The accepted step is recorded
// on the setup row, so the same code cannot be replayed; the replay
// state for the real identity is written at completion from this
// recorded step. A wrong code returns (false, nil) with no state
// change, exactly as ConfirmTrusted does. A concurrent confirm has
// exactly one winner. The limiter runs before verification, on the
// setup session's token hash.
func (s *SetupService) ConfirmTOTP(ctx context.Context, token, code, peerIP string) (confirmed bool, err error) {
	if s == nil || s.db == nil || s.box == nil {
		return false, ErrSetupDenied
	}
	defer func() { err = setupErr(err, ctx) }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := s.admitSetup(ctx, limiterBucketForSession(token), peerIP); err != nil {
		return false, err
	}
	tokenHash, ok := sessionKey(token)
	if !ok {
		return false, ErrSetupDenied
	}
	preflightNow := s.now().UTC()
	row, valid, err := s.loadSetupRow(ctx, tokenHash[:])
	if err != nil {
		return false, err
	}
	if !valid || !row.totpEnvelope.Valid || row.totpActivated != 0 {
		return false, nil
	}
	pendingExpiry, err := time.Parse(time.RFC3339Nano, row.totpPendingExpiry.String)
	if err != nil || !preflightNow.Before(pendingExpiry) {
		return false, nil
	}
	secret, err := s.box.Open(row.pendingIdentityID, row.totpEnvelope.String)
	if err != nil {
		return false, err
	}
	defer clear(secret)
	if _, ok := acceptedTOTPStep(secret, code, preflightNow); !ok {
		return false, nil
	}
	err = s.setupTransaction(ctx, func(conn *sql.Conn) error {
		var envelope, expiry string
		var activated int
		var sessionExpires string
		err := conn.QueryRowContext(ctx,
			"SELECT totp_envelope,totp_pending_expires_at,totp_activated,expires_at FROM setup_sessions WHERE token_sha256=? AND revoked_at IS NULL",
			tokenHash[:]).Scan(&envelope, &expiry, &activated, &sessionExpires)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSetupDenied
		}
		if err != nil {
			return err
		}
		if envelope != row.totpEnvelope.String || expiry != row.totpPendingExpiry.String || activated != 0 {
			return ErrSetupDenied
		}
		now := s.now().UTC()
		pending, err := time.Parse(time.RFC3339Nano, expiry)
		if err != nil || !now.Before(pending) {
			return ErrSetupDenied
		}
		sessionExpiry, err := time.Parse(time.RFC3339Nano, sessionExpires)
		if err != nil || !now.Before(sessionExpiry) {
			return ErrSetupDenied
		}
		step, ok := acceptedTOTPStep(secret, code, now)
		if !ok {
			return errSetupStepNotAccepted
		}
		result, err := conn.ExecContext(ctx,
			"UPDATE setup_sessions SET totp_activated=1,totp_last_accepted_step=?,totp_confirmed_at=? WHERE token_sha256=? AND revoked_at IS NULL AND totp_envelope=? AND totp_pending_expires_at=? AND totp_activated=0",
			step, now.Format(time.RFC3339Nano), tokenHash[:], envelope, expiry)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSetupDenied
		}
		return nil
	})
	if err != nil {
		// A code that aged out between preflight and the writer
		// transaction is a retry-with-a-fresh-code, not a denial.
		if errors.Is(err, errSetupStepNotAccepted) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// CompleteSetup is the terminal transaction of the setup flow — it is
// NOT an act the setup session authorises (round-12 F4). It is
// permitted only when both decided acts are done, and it checks the
// activation precondition (round-12 F4): a password verifier AND a
// confirmed active MFA enrollment AND a recovery set issued once.
// The three branches share that precondition and the code issue:
//
//   - bootstrap, no subject: create the owner (tenant, identity,
//     owner membership), activate the enrollment, issue the first
//     recovery-code set, delete the setup session and the bootstrap
//     secret row, and write the audit (auth.setup_secret_presented
//     with the true presentation time and the secret hash,
//     auth.bootstrap, auth.setup_completed).
//   - bootstrap, bound subject: ACTIVATE the existing unactivated
//     owner (set its password verifier, activate the enrollment,
//     issue the codes) — the tenant and identity already exist, so
//     no rows are created for them. The T6 gate is re-checked in the
//     transaction, so concurrent completions have exactly one winner.
//   - reset: revoke the old enrollment (conditional on the exact
//     envelope snapshot — the enrollment the grant replaces),
//     clear the replay state, re-revoke all sessions, activate the
//     fresh enrollment from the setup row, issue fresh recovery codes
//     (the old set is replaced, so old codes are dead), delete the
//     setup session, and audit auth.mfa_reset_completed +
//     auth.setup_completed. The password verifier is NOT changed
//     (the password act re-proved it).
//   - total-loss: the same reset branch, except the enrollment is
//     already revoked by half A (so the revoke is skipped when the
//     row is revoked, and a concurrent re-activation is the
//     one-winner guard), and the audit action is
//     auth.total_loss_completed instead of auth.mfa_reset_completed
//     (TP2 round 22, Comment C).
//
// The recovery codes are returned once. The limiter runs before
// verification, on the setup session's token hash — except in
// total-loss mode, where round-20 E3 applies (TP2 round 22, Comment
// A): completion does no verification work, so no admission is
// consumed there. After this call the operator logs in normally
// (password + new TOTP); no ordinary session is issued here.
func (s *SetupService) CompleteSetup(ctx context.Context, token, peerIP string) (codes []string, err error) {
	if s == nil || s.db == nil || s.recovery == nil {
		return nil, ErrSetupDenied
	}
	defer func() { err = setupErr(err, ctx) }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tokenHash, ok := sessionKey(token)
	if !ok {
		return nil, ErrSetupDenied
	}
	// E3: completion does no verification work, so it consumes no
	// admission in ANY mode (round 20, confirmed round 30 — E3 is
	// by act, not by mode). The old mode condition (total-loss
	// only) is removed; the F4 precondition is re-checked in the
	// transaction below (which loads its own row).
	_, valid, err := s.loadSetupRow(ctx, tokenHash[:])
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, ErrSetupDenied
	}
	codes, err = s.recovery.newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	err = s.setupTransaction(ctx, func(conn *sql.Conn) error {
		row, err := s.loadSetupRowTx(ctx, conn, tokenHash[:])
		if err != nil {
			return err
		}
		// The F4 precondition, checked before any activation: both
		// acts done (password verifier set or re-proved, TOTP
		// confirmed). A completion without a confirmed enrollment
		// is denied with no state change (round-12 F2, round-16 F5,
		// round-22 total-loss named test).
		if row == nil || !row.passwordActDone() || row.totpActivated != 1 || !row.totpEnvelope.Valid {
			return ErrSetupDenied
		}
		now := s.now().UTC()
		tenantID := row.tenantID.String
		identityID := row.pendingIdentityID
		envelope := row.totpEnvelope.String
		confirmedAt := row.totpConfirmedAt.String
		lastStep := row.totpLastStep.Int64
		switch {
		case row.mode == "reset" || row.mode == "total-loss":
			if !row.tenantID.Valid || !row.identityID.Valid {
				return ErrSetupDenied
			}
			tenantID = row.tenantID.String
			identityID = row.identityID.String
			return s.completeReset(ctx, conn, row, tenantID, identityID, envelope, confirmedAt, lastStep, codes, now)
		case row.identityID.Valid:
			tenantID = row.tenantID.String
			identityID = row.identityID.String
			return s.completeActivate(ctx, conn, row, tenantID, identityID, envelope, confirmedAt, lastStep, codes, now)
		default:
			tenantID, err = bootstrapID()
			if err != nil {
				return err
			}
			return s.completeCreate(ctx, conn, row, tenantID, identityID, envelope, confirmedAt, lastStep, codes, now)
		}
	})
	if err != nil {
		s.auditTotalLossF4Denial(ctx, tokenHash[:])
		return nil, err
	}
	return codes, nil
}

// auditTotalLossF4Denial writes a best-effort auth.setup_denied row
// when a total-loss completion was denied for an unmet F4
// precondition (password act not done, or no confirmed enrollment).
// It re-loads the row after the failed transaction: a row that passes
// F4 (or is gone — a concurrent completion won) is not a denial of
// this kind and is not audited. A presentation denial cannot be
// audited (no tenant is known then), and first-login / reset denials
// are unchanged.
func (s *SetupService) auditTotalLossF4Denial(ctx context.Context, tokenHash []byte) {
	row, valid, err := s.loadSetupRow(ctx, tokenHash)
	if err != nil || !valid || row.mode != "total-loss" {
		return
	}
	if row.passwordActDone() && row.totpActivated == 1 && row.totpEnvelope.Valid {
		return
	}
	s.auditSetupDeniedBestEffort(ctx, row.tenantID.String, row.identityID.String)
}

// completeCreate is the no-subject bootstrap branch: insert the tenant,
// identity and owner membership, then activate the enrollment and
// issue the codes. The T6 gate is re-checked here (an owner completing
// setup concurrently wins; this one is denied).
func (s *SetupService) completeCreate(ctx context.Context, conn *sql.Conn, row *setupRow, tenantID, identityID, envelope, confirmedAt string, lastStep int64, codes []string, now time.Time) error {
	if activatedOwnerExists(ctx, conn) {
		return ErrSetupDenied
	}
	tenantName := row.tenantName.String
	username := row.ownerUsername.String
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO tenants(id,name) VALUES(?,?)", tenantID, tenantName); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO identities(id,username,password_phc) VALUES(?,?,?)",
		identityID, username, row.passwordPHC.String); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO memberships(tenant_id,identity_id,role) VALUES(?,?,'owner')",
		tenantID, identityID); err != nil {
		return err
	}
	if err := s.activateEnrollment(ctx, conn, identityID, envelope, row.totpPendingExpiry.String, confirmedAt, lastStep, true); err != nil {
		return err
	}
	if err := s.recovery.issueCodesInTransaction(ctx, conn, tenantID, identityID, envelope, codes, now); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM setup_sessions WHERE id=?", row.id); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM bootstrap_secrets WHERE secret_sha256=?", row.secretHash); err != nil {
		return err
	}
	secretHex := hex.EncodeToString(row.secretHash)
	if err := setupAudit(ctx, conn, tenantID, "", "auth.setup", "auth.setup_secret_presented", secretHex, row.presentedAt); err != nil {
		return err
	}
	if err := setupAudit(ctx, conn, tenantID, identityID, "", "auth.bootstrap", identityID, now); err != nil {
		return err
	}
	if err := setupAudit(ctx, conn, tenantID, identityID, "", "auth.setup_completed", identityID, now); err != nil {
		return err
	}
	return nil
}

// completeActivate is the bound-subject bootstrap branch: the tenant
// and identity already exist (TP4 Stage 6 created the password-only
// owner). It sets the owner's password verifier, activates the
// enrollment and issues the codes. The owner must still be
// unactivated (T6 re-check); the presented names must still match
// the bound subject.
func (s *SetupService) completeActivate(ctx context.Context, conn *sql.Conn, row *setupRow, tenantID, identityID, envelope, confirmedAt string, lastStep int64, codes []string, now time.Time) error {
	if activatedOwnerExists(ctx, conn) {
		return ErrSetupDenied
	}
	username := row.ownerUsername.String
	tenantName := row.tenantName.String
	if err := s.checkBoundNames(ctx, conn, row, username, tenantName); err != nil {
		return err
	}
	// The subject must still be the unactivated owner: exactly one
	// owner membership for this identity, and no active enrollment
	// (an enrollment appearing meanwhile means another completion
	// won, or the owner was activated out of band).
	var activeEnrollments int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM mfa_totp_enrollments WHERE identity_id=? AND status='active'",
		identityID).Scan(&activeEnrollments); err != nil {
		return err
	}
	if activeEnrollments != 0 {
		return ErrSetupDenied
	}
	result, err := conn.ExecContext(ctx,
		"UPDATE identities SET password_phc=? WHERE id=? AND password_phc IS NOT NULL",
		row.passwordPHC.String, identityID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrSetupDenied
	}
	if err := s.activateEnrollment(ctx, conn, identityID, envelope, row.totpPendingExpiry.String, confirmedAt, lastStep, true); err != nil {
		return err
	}
	if err := s.recovery.issueCodesInTransaction(ctx, conn, tenantID, identityID, envelope, codes, now); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM setup_sessions WHERE id=?", row.id); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM bootstrap_secrets WHERE secret_sha256=?", row.secretHash); err != nil {
		return err
	}
	secretHex := hex.EncodeToString(row.secretHash)
	if err := setupAudit(ctx, conn, tenantID, "", "auth.setup", "auth.setup_secret_presented", secretHex, row.presentedAt); err != nil {
		return err
	}
	if err := setupAudit(ctx, conn, tenantID, identityID, "", "auth.bootstrap", identityID, now); err != nil {
		return err
	}
	if err := setupAudit(ctx, conn, tenantID, identityID, "", "auth.setup_completed", identityID, now); err != nil {
		return err
	}
	return nil
}

// completeReset is the grant-issued and total-loss-issued branch:
// revoke the old enrollment (conditional on the exact envelope
// snapshot — the enrollment the grant replaces), clear the replay
// state, re-revoke all sessions, activate the fresh enrollment from
// the setup row, and issue fresh recovery codes. The password
// verifier is unchanged (re-proved, not set). The grant was consumed
// at presentation; the consumed grant row is the record of the
// presentation (no separate audit row for it). The total-loss secret
// was consumed at presentation too, and its presentation was audited
// there (auth.total_loss_secret_presented).
//
// The enrollment's state at completion differs by mode, and the
// branch handles both: in grant mode it must be 'active' (the
// enrollment the grant replaces — a concurrent reset completing
// first changes it, and this completion is then denied); in
// total-loss mode half A already revoked it, so 'revoked' is the
// normal state and the revoke is skipped — the conditional
// re-activation below (status='revoked') is the one-winner guard
// for concurrent completions. (The half-B draft's "snapshot re-check
// still applies" is realised there: there is no old-envelope snapshot
// in the setup row to compare against, so the conditional
// re-activation on the revoked row is the equivalent guard.) A
// 'pending' enrollment, or no row at all, is denied in both modes.
// The audit action varies by mode (TP2 round 22, Comment C):
// 'reset' → auth.mfa_reset_completed; 'total-loss' →
// auth.total_loss_completed. Both also write auth.setup_completed.
func (s *SetupService) completeReset(ctx context.Context, conn *sql.Conn, row *setupRow, tenantID, identityID, envelope, confirmedAt string, lastStep int64, codes []string, now time.Time) error {
	// Re-check the enrollment the reset replaces, and branch on its
	// state (see the doc comment above).
	var enrollmentStatus, currentEnrollment string
	err := conn.QueryRowContext(ctx,
		"SELECT status,secret_envelope FROM mfa_totp_enrollments WHERE identity_id=?",
		identityID).Scan(&enrollmentStatus, &currentEnrollment)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSetupDenied
	}
	if err != nil {
		return err
	}
	switch {
	case enrollmentStatus == "active":
		if err := s.enrollmentRevoke(ctx, conn, identityID, currentEnrollment, now); err != nil {
			return err
		}
	case enrollmentStatus == "revoked" && row.mode == "total-loss":
		// Half A already revoked it; the conditional re-activation
		// below is the one-winner guard.
	default:
		return ErrSetupDenied
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM totp_replay_state WHERE identity_id=?", identityID); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "UPDATE sessions SET revoked_at=? WHERE identity_id=? AND revoked_at IS NULL", now.Format(time.RFC3339Nano), identityID); err != nil {
		return err
	}
	// The enrollment row is the same row just revoked (one row per
	// identity): replace its envelope and re-activate it.
	if err := s.activateEnrollment(ctx, conn, identityID, envelope, row.totpPendingExpiry.String, confirmedAt, lastStep, false); err != nil {
		return err
	}
	if err := s.recovery.issueCodesInTransaction(ctx, conn, tenantID, identityID, envelope, codes, now); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM setup_sessions WHERE id=?", row.id); err != nil {
		return err
	}
	resetAction := "auth.mfa_reset_completed"
	if row.mode == "total-loss" {
		resetAction = "auth.total_loss_completed"
	}
	if err := setupAudit(ctx, conn, tenantID, identityID, "", resetAction, identityID, now); err != nil {
		return err
	}
	if err := setupAudit(ctx, conn, tenantID, identityID, "", "auth.setup_completed", identityID, now); err != nil {
		return err
	}
	return nil
}

// enrollmentRevoke revokes the active enrollment conditional on the
// exact envelope snapshot, reusing the enrollment store's revoke
// (which the setup service does not own — the store is held by the
// recovery service). It is implemented here through the shared
// helper so the setup completion does not need the enrollment store.
func (s *SetupService) enrollmentRevoke(ctx context.Context, conn *sql.Conn, identityID, envelope string, now time.Time) error {
	result, err := conn.ExecContext(ctx,
		"UPDATE mfa_totp_enrollments SET status='revoked',revoked_at=? WHERE identity_id=? AND status='active' AND secret_envelope=?",
		now.Format(time.RFC3339Nano), identityID, envelope)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrSetupDenied
	}
	return nil
}

// activateEnrollment writes the fresh enrollment and its replay state.
// When insert is true the enrollment row is new (bootstrap branches);
// when false the row already exists (reset branch — the row just
// revoked) and is updated in place.
func (s *SetupService) activateEnrollment(ctx context.Context, conn *sql.Conn, identityID, envelope, pendingExpiry, confirmedAt string, lastStep int64, insert bool) error {
	if insert {
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO mfa_totp_enrollments(identity_id,secret_envelope,status,pending_expires_at,activated_at) VALUES(?,?,'active',?,?)",
			identityID, envelope, pendingExpiry, confirmedAt); err != nil {
			return err
		}
	} else {
		result, err := conn.ExecContext(ctx,
			"UPDATE mfa_totp_enrollments SET secret_envelope=?,status='active',pending_expires_at=?,activated_at=?,revoked_at=NULL WHERE identity_id=? AND status='revoked'",
			envelope, pendingExpiry, confirmedAt, identityID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSetupDenied
		}
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO totp_replay_state(identity_id,last_accepted_step) VALUES(?,?) "+
			"ON CONFLICT(identity_id) DO UPDATE SET last_accepted_step=excluded.last_accepted_step",
		identityID, lastStep); err != nil {
		return err
	}
	return nil
}

// loadSetupRowTx reads a live setup row inside the caller's writer
// transaction. It returns (nil, nil) when the row is missing, revoked
// or expired.
func (s *SetupService) loadSetupRowTx(ctx context.Context, conn *sql.Conn, tokenHash []byte) (*setupRow, error) {
	r, err := scanSetupRow(conn.QueryRowContext(ctx, `SELECT `+setupRowColumns+`
		FROM setup_sessions WHERE token_sha256=? AND revoked_at IS NULL`, tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !s.now().UTC().Before(r.expires) {
		return nil, nil
	}
	return &r, nil
}
