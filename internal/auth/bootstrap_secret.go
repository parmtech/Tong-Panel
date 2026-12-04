package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/parmtech/tong-panel/internal/database"
)

// ErrBootstrapSecretDenied intentionally covers a wrong, expired, reused
// or superseded bootstrap secret, an already-bootstrapped panel, and a
// missing or malformed secret. Callers must not distinguish the cases.
var ErrBootstrapSecretDenied = errors.New("bootstrap secret unavailable")

// ErrBootstrapNoUnactivatedOwner is the F3 re-issue refusal for an empty
// database: no owner exists at all, so there is nothing to re-issue
// for — the operator uses the normal bootstrap command instead. It is a
// named error (not the generic denial) because the caller is the local
// operator, who needs to know which command to run.
var ErrBootstrapNoUnactivatedOwner = errors.New("no unactivated owner: use the normal bootstrap command")

// ErrBootstrapOwnerActivated is the re-issue / first-issue refusal once
// an owner has completed setup: the state is then a normal account and
// recovery goes through the MFA-reset flow / total-loss ceremony, never
// re-issue. Named, for the local operator.
var ErrBootstrapOwnerActivated = errors.New("an owner has completed setup: use the MFA-reset flow")

// ErrTotalLossNoActivatedOwner is the total-loss issuance / ceremony
// refusal when no owner has completed setup: the database is empty, or
// the only owner is unactivated (password-only, no enrollment, no
// recovery set). The operator uses the normal bootstrap command / F3
// re-issue instead. Named, for the local operator, who needs to know
// which command to run. (TP2 round 22, Comment B — the inverse gate
// of Issue's T6 gate.)
var ErrTotalLossNoActivatedOwner = errors.New("no activated owner: use the normal bootstrap command")

// BootstrapSecretStore is the trusted-caller-only store for the
// installer-generated first-login secret (Option A, TP2 Decision 1,
// issue #1 comment 7402735757). It stores only the SHA-256 hash of the
// 256-bit secret, its expiry and its consumption. The secret value is
// returned exactly once, at issuance, and never written to the database,
// a log or an audit event. There is no HTTP route on this store; the
// installer calls Issue at Stage 6 and the setup service calls
// consumeInTransaction when the operator presents the secret.
type BootstrapSecretStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewBootstrapSecretStore(db *sql.DB) (*BootstrapSecretStore, error) {
	if db == nil {
		return nil, ErrBootstrapSecretDenied
	}
	return &BootstrapSecretStore{db: db, now: time.Now}, nil
}

// Issue generates a fresh 256-bit bootstrap secret, stores only its
// SHA-256 hash, and returns the secret once (hex-encoded, 64 chars).
// A re-run supersedes any live secret of the same purpose: unconsumed
// first-login rows are deleted in the same transaction, so exactly one
// live first-login secret exists (a live total-loss secret is never
// touched by a first-login issue, and vice versa). Issue refuses
// when an owner has COMPLETED setup (TP2 round-10 T6 gate — "no owner
// has completed setup", not "no owner exists"): it is allowed on an
// empty database and when an unactivated owner exists (TP4 Stage 6
// creates the password-only owner before the secret is issued, so the
// installer calls Issue after the owner exists). The caller (the
// installer, at Stage 6) must show the secret once on the local console
// and keep its creation audit in the install journal: no audit_events
// row can be written here, because no tenant exists yet for its FK
// (or, when an unactivated owner exists, because the setup audit is
// materialised at completion).
func (s *BootstrapSecretStore) Issue(ctx context.Context) (string, error) {
	return s.issueWithGate(ctx, "first-login", func(ctx context.Context, conn *sql.Conn) error {
		if activatedOwnerExists(ctx, conn) {
			return ErrBootstrapSecretDenied
		}
		return nil
	}, nil)
}

// Reissue issues a fresh 256-bit bootstrap secret for an unactivated
// owner (TP2 round-12 F3: interrupted-first-login recovery). The
// operator re-runs the bootstrap command as root for a fresh secret;
// the proof is host-root access, the same basis as first bootstrap.
// Two-sided gate, both refusals named: it refuses when the database
// is empty (no owner at all — use the normal bootstrap command
// instead) and when an owner has completed setup (use the MFA-reset
// flow / total-loss ceremony instead). It is allowed ONLY when an
// unactivated owner exists. It does not change the owner, the
// password, or any enrollment; it does not issue a session; it does
// not bypass MFA — the new setup session still forces password + TOTP
// enrollment, and completion still requires a confirmed enrollment.
// A live previous first-login secret is superseded by the re-issue
// (one live first-login secret per installation at most). The caller prints the secret once
// and audits auth.bootstrap_secret_reissued (IDs + hash only, never
// the value) — the audit is written in the same transaction as the
// issue, so a re-issue without an audit row cannot exist.
func (s *BootstrapSecretStore) Reissue(ctx context.Context) (string, error) {
	var tenantID string
	return s.issueWithGate(ctx, "first-login", func(ctx context.Context, conn *sql.Conn) error {
		if activatedOwnerExists(ctx, conn) {
			return ErrBootstrapOwnerActivated
		}
		tenant, _, found, err := unactivatedOwner(ctx, conn)
		if err != nil {
			return err
		}
		if !found {
			return ErrBootstrapNoUnactivatedOwner
		}
		tenantID = tenant
		return nil
	}, func(ctx context.Context, conn *sql.Conn, secretHashHex string, now time.Time) error {
		return setupAudit(ctx, conn, tenantID, "", "auth.bootstrap", "auth.bootstrap_secret_reissued", secretHashHex, now)
	})
}

// IssueTotalLoss generates a fresh 256-bit total-loss secret for the
// host-operator ceremony (half A, TP2 round 22, Comment B): the
// purpose-scoped issuance the half-A draft's `Issue` call cannot do,
// because Issue refuses once an owner has completed setup (the T6
// gate — the exact state a total-loss owner is in). 256-bit CSPRNG,
// SHA-256 hash only, 30-minute lifetime, single use, superseding any
// live total-loss secret in the same transaction (one live total-loss
// secret per installation at most — the same supersede rule as
// Issue/Reissue, scoped to this purpose, so a first-login secret is
// never superseded by a total-loss issue and vice versa). Gate (the
// inverse of Issue's): refuses on an empty database and with only an
// unactivated owner; allowed only when an activated owner exists —
// where "activated" is the was-activated predicate (owner + password
// + recovery set; the enrollment may be active or revoked), because
// half A is re-runnable over a revoked enrollment (idempotent
// re-run, half-A draft §4) and the T6 predicate would refuse it. It
// does not change the owner, the password, or any enrollment; it does
// not issue a session; it does not bypass MFA — the setup session
// still forces password re-proof + fresh TOTP enrollment, and
// completion still requires a confirmed enrollment. The caller (half
// A) prints the secret once and the issuing transaction audits
// auth.total_loss_secret_issued (IDs + hash only, never the value).
func (s *BootstrapSecretStore) IssueTotalLoss(ctx context.Context) (string, error) {
	var tenantID string
	return s.issueWithGate(ctx, "total-loss", func(ctx context.Context, conn *sql.Conn) error {
		tenant, _, found, err := wasActivatedOwner(ctx, conn)
		if err != nil {
			return err
		}
		if !found {
			return ErrTotalLossNoActivatedOwner
		}
		tenantID = tenant
		return nil
	}, func(ctx context.Context, conn *sql.Conn, secretHashHex string, now time.Time) error {
		return setupAudit(ctx, conn, tenantID, "", "auth.mfa_reset", "auth.total_loss_secret_issued", secretHashHex, now)
	})
}

// issueWithGate generates a fresh secret of the given purpose and
// stores its hash, running the caller's gate inside the same writer
// transaction as the insert (so a concurrent completion cannot slip
// between the gate check and the issue). A re-run supersedes any live
// secret of the same purpose (the purposes are independent: a
// first-login issue never supersedes a total-loss secret and vice
// versa). The audit callback, when given, runs in the same transaction
// after the insert (so an issue without its audit row cannot exist);
// it receives the secret's SHA-256 hash in hex — never the secret
// value.
func (s *BootstrapSecretStore) issueWithGate(ctx context.Context, purpose string, gate func(context.Context, *sql.Conn) error, audit func(context.Context, *sql.Conn, string, time.Time) error) (string, error) {
	if s == nil || s.db == nil {
		return "", ErrBootstrapSecretDenied
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	restoreBusyTimeout, err := database.BeginImmediate(ctx, conn, 0)
	if err != nil {
		return "", err
	}
	defer restoreBusyTimeout()
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	secret, err := s.issueInTransaction(ctx, conn, purpose, gate, audit)
	if err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return "", err
	}
	committed = true
	return secret, nil
}

// issueInTransaction is the issuance core: it generates a fresh secret
// and stores its hash in the caller's writer transaction (the caller
// holds BEGIN IMMEDIATE). The gate (when given) runs first, inside
// the same transaction; then any live secret of the same purpose is
// superseded; then the new row is inserted; then the audit callback
// (when given) runs. Half A calls this directly, so its revoke +
// issue + audits share one transaction; Issue / Reissue /
// IssueTotalLoss call it through issueWithGate, which opens the
// transaction for them.
func (s *BootstrapSecretStore) issueInTransaction(ctx context.Context, conn *sql.Conn, purpose string, gate func(context.Context, *sql.Conn) error, audit func(context.Context, *sql.Conn, string, time.Time) error) (string, error) {
	if purpose != "first-login" && purpose != "total-loss" {
		return "", ErrBootstrapSecretDenied
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	defer clear(raw[:])
	hash := sha256.Sum256(raw[:])
	secret := hex.EncodeToString(raw[:])
	var idRaw [16]byte
	if _, err := rand.Read(idRaw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(idRaw[:])
	now := s.now().UTC()
	expires := now.Add(BootstrapSecretLifetime)
	if gate != nil {
		if err := gate(ctx, conn); err != nil {
			return "", err
		}
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM bootstrap_secrets WHERE consumed_at IS NULL AND purpose=?", purpose); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO bootstrap_secrets(id,secret_sha256,expires_at,created_at,purpose) VALUES(?,?,?,?,?)",
		id, hash[:], expires.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), purpose); err != nil {
		return "", err
	}
	if audit != nil {
		if err := audit(ctx, conn, hex.EncodeToString(hash[:]), now); err != nil {
			return "", err
		}
	}
	return secret, nil
}

// activatedOwnerExists reports whether any owner-role membership has
// COMPLETED setup (TP2 round-12 F4 activation definition): a password
// verifier AND a confirmed active MFA enrollment AND a recovery set
// issued once for that enrollment. The recovery-set join is BOUND to
// the active enrollment (TP2 round 26, Comment A F1 — the binding
// rule extends to this function): the set counts only when its
// enrollment_sha256 is the SHA-256 of the active enrollment's
// secret_envelope. A set issued for a superseded enrollment (a stale
// row — the owner re-enrolled after a reset, so the set belongs to
// the old envelope) does NOT make the owner activated, so the
// installer (which binds its gate the same way) and this store agree
// on the re-issue path. The binding uses the Go-hash pattern (round
// 26 F4 — SQLite has no SHA-256 function): read the active
// envelope, hash it in Go, query the set with the hash — the same
// query the recovery set-read uses (mfa_recovery_sqlite.go). A
// tenant or identity without an owner role does not count. A
// database error reports "not activated" (the pre-existing shape:
// the caller's transaction fails on the next write if the DB is
// broken).
func activatedOwnerExists(ctx context.Context, conn *sql.Conn) bool {
	rows, err := conn.QueryContext(ctx, `SELECT m.tenant_id,m.identity_id,e.secret_envelope FROM memberships m
		JOIN identities i ON i.id=m.identity_id AND i.password_phc IS NOT NULL
		JOIN mfa_totp_enrollments e ON e.identity_id=m.identity_id AND e.status='active'
		WHERE m.role='owner'`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var tenantID, identityID, envelope string
		if err := rows.Scan(&tenantID, &identityID, &envelope); err != nil {
			return false
		}
		if recoverySetBoundToEnvelope(ctx, conn, tenantID, identityID, envelope) {
			return true
		}
	}
	return false
}

// recoverySetBoundToEnvelope reports whether a recovery set exists
// for the tenant/identity whose enrollment_sha256 is the SHA-256 of
// the given active enrollment's secret_envelope. SQLite has no
// SHA-256 function, so the hash is computed in Go and passed as a
// parameter — the same query the recovery set-read uses. A database
// error reports "not bound".
func recoverySetBoundToEnvelope(ctx context.Context, conn *sql.Conn, tenantID, identityID, envelope string) bool {
	hash := sha256.Sum256([]byte(envelope))
	var exists int
	err := conn.QueryRowContext(ctx, "SELECT 1 FROM mfa_recovery_sets WHERE tenant_id=? AND identity_id=? AND enrollment_sha256=?", tenantID, identityID, hash[:]).Scan(&exists)
	return err == nil
}

// unactivatedOwner returns the single owner-role membership that has
// NOT completed setup (the TP4 installer-created password-only owner,
// or the CLI-created owner awaiting enrollment). It returns
// found=false when no owner exists at all, and an error when more
// than one unactivated owner exists — binding a setup session would
// then be ambiguous, and the caller must fail closed rather than
// guess which owner the secret is for. The activation check is the
// bound F4 conjunction (TP2 round 26, Comment A F1): password +
// active enrollment + a recovery set whose enrollment_sha256 is the
// SHA-256 of the active enrollment's secret_envelope (Go-hash
// pattern — SQLite has no SHA-256 function, so the set cannot be
// bound in SQL; the envelope is read per owner and the set is
// queried with the Go-computed hash). An owner whose set belongs to
// a superseded enrollment is unactivated — the installer reads the
// same owner the same way, so the two agree on the re-issue path.
func unactivatedOwner(ctx context.Context, conn *sql.Conn) (tenantID, identityID string, found bool, err error) {
	rows, err := conn.QueryContext(ctx, `SELECT m.tenant_id,m.identity_id,
		(SELECT i.password_phc FROM identities i WHERE i.id=m.identity_id) AS password_phc,
		(SELECT e.secret_envelope FROM mfa_totp_enrollments e WHERE e.identity_id=m.identity_id AND e.status='active') AS envelope
		FROM memberships m WHERE m.role='owner'`)
	if err != nil {
		return "", "", false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var tenant, identity string
		var phc, envelope sql.NullString
		if err := rows.Scan(&tenant, &identity, &phc, &envelope); err != nil {
			return "", "", false, err
		}
		activated := false
		if phc.Valid && envelope.Valid {
			activated = recoverySetBoundToEnvelope(ctx, conn, tenant, identity, envelope.String)
		}
		if activated {
			continue
		}
		count++
		tenantID, identityID = tenant, identity
		if count > 1 {
			return "", "", false, errors.New("multiple unactivated owners")
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", false, err
	}
	return tenantID, identityID, count == 1, nil
}

// wasActivatedOwner returns the single owner-role membership that
// HAS completed setup once (TP2 round 22, Comment B — half B's gate,
// the "was-activated" predicate). It requires an owner-role
// membership, a password verifier, and a recovery set issued for the
// enrollment — the recovery set exists only if setup completed, so
// it is the proof the owner completed setup once. The enrollment
// row's status is deliberately IGNORED: half A revokes it, so it is
// normally 'revoked' at presentation time, and requiring 'revoked'
// would break re-presentation after an abandoned session. It returns
// found=false when no owner qualifies, and an error when more than
// one qualifies — binding a setup session would then be ambiguous,
// and the caller must fail closed rather than guess which owner the
// secret is for. The round-26 binding extension does NOT apply to
// this predicate (round 26, Comment A F1 — it checks history, "a
// set was ever issued", not current state, so a stale set row still
// proves the owner completed setup once); the binding applies to
// the activation functions (activatedOwnerExists / unactivatedOwner)
// above, which check current state.
func wasActivatedOwner(ctx context.Context, conn *sql.Conn) (tenantID, identityID string, found bool, err error) {
	rows, err := conn.QueryContext(ctx, `SELECT m.tenant_id,m.identity_id FROM memberships m
		JOIN identities i ON i.id=m.identity_id AND i.password_phc IS NOT NULL
		JOIN mfa_recovery_sets s ON s.tenant_id=m.tenant_id AND s.identity_id=m.identity_id
		WHERE m.role='owner'`)
	if err != nil {
		return "", "", false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if err := rows.Scan(&tenantID, &identityID); err != nil {
			return "", "", false, err
		}
		if count > 1 {
			return "", "", false, errors.New("multiple activated owners")
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", false, err
	}
	return tenantID, identityID, count == 1, nil
}

// secretHash decodes a presented bootstrap secret to its SHA-256 hash.
// Only canonical lowercase hex of exactly 64 characters is accepted;
// anything else is denied without a database lookup.
func secretHash(secret string) ([]byte, bool) {
	if len(secret) != 64 {
		return nil, false
	}
	raw, err := hex.DecodeString(secret)
	if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != secret {
		return nil, false
	}
	hash := sha256.Sum256(raw)
	clear(raw)
	return hash[:], true
}

// verifySecretRow checks a presented secret against the live row of
// the given purpose without consuming it: the hash must match, the
// row must be unconsumed and unexpired, and the purpose must match —
// all in the caller's transaction, so a purpose mismatch is
// indistinguishable from a wrong secret. Any mismatch returns false
// with no state change. The caller decides the gate and the consume;
// PresentTotalLossSecret verifies first, checks the was-activated
// gate, and only then consumes, so a denied attempt does not burn
// the secret.
func (s *BootstrapSecretStore) verifySecretRow(ctx context.Context, conn *sql.Conn, secret, purpose string, nowTime time.Time) (hash []byte, ok bool, err error) {
	hash, valid := secretHash(secret)
	if !valid {
		return nil, false, nil
	}
	var consumed sql.NullString
	var expires string
	err = conn.QueryRowContext(ctx,
		"SELECT consumed_at,expires_at FROM bootstrap_secrets WHERE secret_sha256=? AND purpose=?",
		hash, purpose).Scan(&consumed, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if consumed.Valid {
		return nil, false, nil
	}
	expiry, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || !nowTime.Before(expiry) {
		return nil, false, nil
	}
	return hash, true, nil
}

// consumeSecretRow marks a verified secret consumed, in the caller's
// writer transaction. The conditional UPDATE is the one-winner rule:
// concurrent presentations of the same secret consume it exactly
// once, and the loser is denied with no second session.
func (s *BootstrapSecretStore) consumeSecretRow(ctx context.Context, conn *sql.Conn, hash []byte, nowTime time.Time) (bool, error) {
	result, err := conn.ExecContext(ctx,
		"UPDATE bootstrap_secrets SET consumed_at=? WHERE secret_sha256=? AND consumed_at IS NULL",
		nowTime.Format(time.RFC3339Nano), hash)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// consumeInTransaction verifies a presented secret against the live
// row of the given purpose and marks it consumed, in the caller's
// writer transaction. The caller must hold BEGIN IMMEDIATE and must
// re-check the empty-owner gate in the same transaction (a concurrent
// bootstrap is the TOCTOU this guards). Verification requires the hash
// to match, consumed_at to be NULL and the secret to be unexpired;
// any mismatch returns false with no state change and no distinction
// between the cases. The hash lookup IS the comparison: the secret
// carries 256 bits of entropy, so the hash cannot be enumerated and
// no timing signal is usable (the same justification TP2 gave for the
// fast SHA-256 hash). On success the row is marked consumed
// (consumed_at set) — the secret is single-use from that moment — and
// the row itself is deleted by the setup completion that consumes the
// setup session, or on expiry cleanup.
func (s *BootstrapSecretStore) consumeInTransaction(ctx context.Context, conn *sql.Conn, secret, purpose string, nowTime time.Time) (hash []byte, ok bool, err error) {
	hash, ok, err = s.verifySecretRow(ctx, conn, secret, purpose, nowTime)
	if err != nil || !ok {
		return nil, false, err
	}
	ok, err = s.consumeSecretRow(ctx, conn, hash, nowTime)
	if err != nil || !ok {
		return nil, false, err
	}
	return hash, true, nil
}
