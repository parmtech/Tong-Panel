package installer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
)

// ErrBootstrapOwnerActivated is the re-issue refusal once an owner has
// COMPLETED setup (TP2 round-12 F3, two-sided gate): the state is then a
// normal account and recovery goes through the MFA-reset flow / total-loss
// ceremony, never re-issue. Named, for the local operator. It mirrors
// TP6's auth.ErrBootstrapOwnerActivated (same message) — the installer
// defines it locally because TP6's store lives on TP6's branch and this
// branch must keep compiling until the branches land together.
var ErrBootstrapOwnerActivated = errors.New("an owner has completed setup: use the MFA-reset flow")

// bootstrapSecretStore is the seam to TP6's auth.BootstrapSecretStore
// (TP2 Decision 1, issue #1 comment 7402735757; TP2 round-12 F3, comment
// 7403427124). The methods match TP6's store — Issue for a fresh
// install, Reissue for an unactivated owner — so the swap is one line.
// Issue matches TP6's store exactly (verified against round-7 code).
// Reissue was a forward declaration matching the decided F3 shape until
// TP6 round 8 landed it; it has now been VERIFIED against TP6 round-8
// code (commit fcb82da, internal/auth/bootstrap_secret.go:93 —
// `func (s *BootstrapSecretStore) Reissue(ctx context.Context)
// (string, error)` — MATCH, no signature difference; the same
// signature is still present at TP6 round 9, commit 190abf7). The
// store lives on TP6's branch (tong-panel/adr-accepted-auth-agent,
// internal/auth/bootstrap_secret.go) with schema ≥16 (migration 0015,
// bootstrap_secrets table); it is NOT in this branch, and copying it here
// would duplicate auth code across workstreams and collide at the
// combined push. Until TP6's branch lands, newBootstrapSecretStore
// returns the generated stand-in below, which preserves today's
// behaviour exactly (generate + hash-only handoff, no DB row). Do NOT
// extend the stand-in: persistence is the store's job, and the setup
// service consumes the row the real store writes. Swap precondition
// (TP2 round-24, Comment C, issue #1 comment 7406116215, restated TP2
// round-26 Comment C F6, issue #1 comment 7406545595): TP6's branch
// landed (SchemaVersion ≥16 — the branch has migration 0015, the
// bootstrap_secrets table) AND the Reissue signature verified against
// TP6 round-8 code — the verification step is DONE (see above); the
// swap itself is NOT done until the branches land — then replace the
// constructor with auth.NewBootstrapSecretStore(db) and delete the
// stand-in.
type bootstrapSecretStore interface {
	// Issue generates a fresh 256-bit bootstrap secret and returns it
	// once (hex-encoded, 64 chars). The real store persists only its
	// SHA-256 hash (30-minute lifetime, single use, superseding any live
	// secret); the stand-in generates and returns without persisting.
	Issue(ctx context.Context) (string, error)
	// Reissue issues a fresh secret for an unactivated owner (TP2
	// round-12 F3). Two-sided gate: refuses on an empty database and
	// once an owner has completed setup. The real store enforces the
	// gate in the same transaction as the insert; the stand-in relies
	// on BootstrapAdmin's ownerSetupState gate (same rule, checked
	// before the call).
	Reissue(ctx context.Context) (string, error)
}

// generatedBootstrapSecretStore is the stand-in for TP6's store (see
// bootstrapSecretStore). It generates a fresh secret per call and keeps
// nothing: no row, no state. The handoff hash is computed by the caller
// from the returned secret (sha256 of the raw bytes — the value TP6's
// setup flow verifies; see GenerateBootstrapSecret).
type generatedBootstrapSecretStore struct{}

func (generatedBootstrapSecretStore) Issue(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	secret, _, err := GenerateBootstrapSecret()
	return secret, err
}

func (generatedBootstrapSecretStore) Reissue(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	secret, _, err := GenerateBootstrapSecret()
	return secret, err
}

// newBootstrapSecretStore builds the store Stage 6 issues the bootstrap
// secret through. A package-level variable (not a parameter) so tests can
// substitute a fake and assert which of Issue/Reissue Stage 6 calls —
// the same pattern as lookupPanelUser in this file. SWAP (one line, when
// TP6's branch lands and the schema is ≥16): return
// auth.NewBootstrapSecretStore(db).
var newBootstrapSecretStore = func(db *sql.DB) (bootstrapSecretStore, error) {
	if db == nil {
		return nil, errors.New("bootstrap secret store requires a database")
	}
	return generatedBootstrapSecretStore{}, nil
}

// ownerState is the F3/D-J gate state of the panel database: whether an
// owner exists, and whether that owner has completed setup (TP2 round-12
// F4 activation definition: a password verifier AND a confirmed active
// MFA enrollment AND a recovery set issued once).
type ownerState int

const (
	// ownerStateEmpty: no owner-role membership at all — the normal
	// first-bootstrap case.
	ownerStateEmpty ownerState = iota
	// ownerStateUnactivated: an owner exists but has not completed
	// setup (password-only, or interrupted before completion) — the
	// F3 re-issue case.
	ownerStateUnactivated
	// ownerStateActivated: an owner has completed setup — a normal
	// account; re-issue is refused, recovery goes through MFA reset.
	ownerStateActivated
)

// ownerSetupState reports the panel database's owner state. This gate
// mirrors TP6's activatedOwnerExists (internal/auth/bootstrap_secret.go,
// TP6 round 8, commit fcb82da) — same tables, same joins, same
// activation definition (F4: a password verifier AND a confirmed active
// MFA enrollment AND a recovery set issued once) — with one difference,
// noted honestly: the recovery-set check is BOUND to the active
// enrollment via enrollment_sha256 (the decided binding rule, TP2
// round-24 Comment B), while TP6's round-8 function joins the set on
// (tenant_id, identity_id) only and does not yet bind it. The binding
// is implemented as a Go-hashed parameter lookup (read the active
// enrollment's secret_envelope, SHA-256 it in Go, query the set with
// the hash — the pattern TP6's set-read uses), not as a SQL join,
// because SQLite has no SHA-256 function. Once TP6 binds its
// functions, the gate and the function will match including the
// binding. It is a read-only gate check: it changes nothing. On this branch no
// owner can be activated (the setup flow that activates one does not
// exist yet), so any owner found is unactivated — but the check is the
// full F4 definition, not a shortcut, so it stays correct when the
// setup flow lands. At the store swap this helper is deleted and the
// gate moves into the store (which enforces it in the issue
// transaction); the installer keeps the read for the Stage 6 branch.
func ownerSetupState(ctx context.Context, db *sql.DB) (ownerState, error) {
	var owners int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM memberships WHERE role='owner'").Scan(&owners); err != nil {
		return ownerStateEmpty, fmt.Errorf("count owners: %w", err)
	}
	if owners == 0 {
		return ownerStateEmpty, nil
	}
	// F4 activation: password verifier + confirmed active enrollment +
	// recovery set issued once for THAT enrollment. The binding is the
	// decided rule (TP2 round 24, Comment B): the recovery set must be
	// bound to the active enrollment via enrollment_sha256 — the same
	// binding TP6's set-read uses — so a stale set row for a revoked
	// enrollment cannot make an owner read as activated. The set's
	// enrollment_sha256 is SHA-256(secret_envelope) and SQLite has no
	// SHA-256 function, so the gate reads the active enrollment's
	// envelope, hashes it in Go, and queries the set with the hash as
	// a parameter — the pattern TP6's set-read already uses
	// (mfa_recovery_sqlite.go: consumeInTransaction). The candidates
	// are collected first and the set queries run after the rows are
	// closed, so the gate never holds an open result set while
	// querying.
	type candidate struct {
		tenantID, identityID, envelope string
	}
	var candidates []candidate
	rows, err := db.QueryContext(ctx, `SELECT m.tenant_id, m.identity_id, e.secret_envelope
		FROM memberships m
		JOIN identities i ON i.id=m.identity_id AND i.password_phc IS NOT NULL
		JOIN mfa_totp_enrollments e ON e.identity_id=m.identity_id AND e.status='active'
		WHERE m.role='owner'`)
	if err != nil {
		return ownerStateEmpty, fmt.Errorf("read activated owner candidates: %w", err)
	}
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.tenantID, &c.identityID, &c.envelope); err != nil {
			rows.Close()
			return ownerStateEmpty, fmt.Errorf("read activated owner candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ownerStateEmpty, fmt.Errorf("read activated owner candidates: %w", err)
	}
	rows.Close()
	activated := false
	for _, c := range candidates {
		hash := sha256.Sum256([]byte(c.envelope))
		var sets int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM mfa_recovery_sets WHERE tenant_id=? AND identity_id=? AND enrollment_sha256=?",
			c.tenantID, c.identityID, hash[:]).Scan(&sets); err != nil {
			return ownerStateEmpty, fmt.Errorf("check recovery set for enrollment: %w", err)
		}
		if sets > 0 {
			activated = true
			break
		}
	}
	if activated {
		return ownerStateActivated, nil
	}
	// More than one unactivated owner is ambiguous (which owner is the
	// secret for?) — TP6's store fails closed on it, and so does this
	// gate. It cannot happen through the installer or the CLI (both
	// refuse a non-empty database), so reaching it means the database
	// was built by other means.
	if owners > 1 {
		return ownerStateEmpty, errors.New("multiple unactivated owners: cannot determine which owner the bootstrap secret is for")
	}
	return ownerStateUnactivated, nil
}

// BootstrapSecretBytes is the bootstrap secret's entropy: 256 bits from a
// CSPRNG, well above the 128-bit minimum. The journal records the secret's
// hash so the first-use event can be correlated in audit; a hash of a
// low-entropy secret would be brute-forceable from the install report, so
// the secret must never be low-entropy (TP3 round-4 observation O1).
const BootstrapSecretBytes = 32

// BootstrapLifetime is the bootstrap secret's expiry: 30 minutes from
// creation. Decided (Decision 1, TP2 round 9; confirmed TP2 round 10,
// Q9): the clock starts at generation, not at first daemon start — a
// secret must never sit unexpired while the daemon never starts. The
// decided fallback for a slow operator is re-running the bootstrap
// command as root for a fresh secret.
const BootstrapLifetime = 30 * time.Minute

// lookupPanelUser resolves the panel service user. A package-level
// variable (not a parameter) so tests can substitute a fake: the
// sandbox has no tong-panel user, and creating a system user from a
// test would mutate the host. Tests fake it to uid/gid 0 (root), which
// makes the Stage 6 chown a no-op; the real-UID chown is covered by
// TestBootstrapAdminChownsToPanelUser.
var lookupPanelUser = user.Lookup

// panelServiceUser returns the panel service user's numeric uid/gid
// (TP2 round 10, Q2: the user is created by the .deb postinst, never by
// the installer). A missing user is a packaging failure: the caller
// fails closed with a named error instead of creating the user.
func panelServiceUser() (uid, gid int, err error) {
	u, err := lookupPanelUser(PanelServiceUser)
	if err != nil {
		return 0, 0, fmt.Errorf("service user %s does not exist — the .deb postinst creates it (TP2 round 10, Q2); reinstall the package: %w", PanelServiceUser, err)
	}
	uid, err = strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("service user %s has an unparsable uid %q: %w", PanelServiceUser, u.Uid, err)
	}
	gid, err = strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("service user %s has an unparsable gid %q: %w", PanelServiceUser, u.Gid, err)
	}
	return uid, gid, nil
}

// BootstrapHandoff is the first-login handoff file (design §4.6). It is
// the seam between the installer and the panel's first-login flow (TP6's
// auth surface, branch tong-panel/adr-accepted-auth-agent): the flow
// presents the bootstrap secret, this file's hash verifies it, and the flow
// then forces a strong admin password (Argon2id, ADR-009) and MFA
// enrollment before the panel is usable. The secret VALUE is never in this
// file, never in the journal, never in any log — only its hash, its
// existence, its expiry, and its destruction are recorded. The flow must
// delete this file after first use or expiry, and journal the destruction.
type BootstrapHandoff struct {
	Username     string    `json:"username"`
	SecretSHA256 string    `json:"secret_sha256"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// GenerateBootstrapSecret returns a new bootstrap secret (hex of
// BootstrapSecretBytes CSPRNG bytes) and its SHA-256. The caller shows the
// secret once to the operator and never stores it. The hash is the SHA-256
// of the RAW 32 bytes — not of the hex string. That is the value TP6's
// setup flow verifies (auth.secretHash hex-decodes the presented secret
// and hashes the raw bytes), so a handoff hashed any other way would fail
// verification. (The installer first shipped the hash of the hex string;
// that was an interop bug, fixed here as part of wiring the store call
// site.)
func GenerateBootstrapSecret() (secret, secretSHA256 string, err error) {
	var raw [BootstrapSecretBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generate bootstrap secret: %w", err)
	}
	secret = hex.EncodeToString(raw[:])
	sum := sha256.Sum256(raw[:])
	return secret, hex.EncodeToString(sum[:]), nil
}

// verifyFileOwnedBy checks a file's ownership and mode: owned by the
// given uid and mode 0600. Used for the panel DB (before bootstrap, the
// installing user; after, the panel service user) and the bootstrap
// handoff (panel service user).
func verifyFileOwnedBy(path string, uid int) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s ownership cannot be verified on this platform", path)
	}
	if int(st.Uid) != uid {
		return fmt.Errorf("%s must be owned by uid %d, got uid %d", path, uid, st.Uid)
	}
	if fi.Mode().Perm() != SecretFileMode {
		return fmt.Errorf("%s must be mode 0600, got %o", path, fi.Mode().Perm())
	}
	return nil
}

// VerifyPanelDBFile checks the panel database file's ownership and mode
// before auth.BootstrapOwner is called (its documented precondition: "The
// local CLI MUST verify secure file ownership and mode before calling it").
// The file must be owned by the given uid (the installing user at this
// point — root in production) and mode 0600.
func VerifyPanelDBFile(path string, uid int) error {
	return verifyFileOwnedBy(path, uid)
}

// BootstrapAdmin creates the first local owner in an empty panel database
// and the bootstrap handoff for the first-login flow — or, when an
// unactivated owner already exists, re-issues a fresh bootstrap secret
// for that owner (TP2 round-12 F3, round-15 D-J closure). The owner is
// created with a random unknowable password (256-bit CSPRNG, generated,
// used once, discarded, never shown or stored): the account cannot be
// logged into with any password until the operator sets one through the
// first-login flow after presenting the bootstrap secret. There is no
// default admin account and no universal password (design §4.6).
//
// The secret comes from the bootstrap secret store (TP6's
// BootstrapSecretStore once its branch lands; the generated stand-in
// until then — see bootstrapSecretStore): Issue on an empty database,
// Reissue when an unactivated owner exists. The re-issue changes nothing
// about the owner, the password, or any enrollment; it does not issue a
// session and does not bypass MFA — the new setup session still forces
// password + TOTP enrollment. A re-issue supersedes any live secret (one
// live secret per installation at most) and overwrites a stale handoff
// with the fresh one (D-J). When an owner has COMPLETED setup the call
// refuses with ErrBootstrapOwnerActivated: recovery then goes through the
// MFA-reset flow, never re-issue.
//
// The panel service user must exist before any file is created (TP2
// round 10, Q2): a missing user fails closed with a named error. The
// database and the handoff are chowned to the panel user after creation
// (TP2 round 10, Q3 — the installer writes as root and chowns to the
// panel UID): the daemon runs as that user and must be able to read the
// DB and the handoff. A chown failure is fatal — a DB the daemon cannot
// read is not an installed panel.
//
// The caller receives the bootstrap secret to show once to the operator
// and whether this call re-issued (for the journal audit — the re-issue
// is audited as auth.bootstrap_secret_reissued, hash only). The secret
// must not be logged, journaled, or written to any file.
func BootstrapAdmin(ctx context.Context, root, username, tenantName string, now time.Time) (secret string, handoff BootstrapHandoff, reissued bool, err error) {
	uid, gid, err := panelServiceUser()
	if err != nil {
		return "", handoff, false, err
	}
	dbPath := join(root, PanelDBPath)
	db, err := database.Open(ctx, dbPath)
	if err != nil {
		return "", handoff, false, fmt.Errorf("open panel database: %w", err)
	}
	defer db.Close()
	// database.Open creates the file with default modes; tighten it to
	// 0600 before the ownership/mode check and before BootstrapOwner runs.
	if err := os.Chmod(dbPath, SecretFileMode); err != nil {
		return "", handoff, false, fmt.Errorf("secure panel database: %w", err)
	}
	if err := VerifyPanelDBFile(dbPath, os.Geteuid()); err != nil {
		return "", handoff, false, err
	}
	// The F3/D-J gate: empty database → create the owner and issue;
	// unactivated owner → re-issue only (never re-create, never touch
	// the password or enrollments); activated owner → refuse.
	state, err := ownerSetupState(ctx, db)
	if err != nil {
		return "", handoff, false, err
	}
	if state == ownerStateActivated {
		return "", handoff, false, ErrBootstrapOwnerActivated
	}
	store, err := newBootstrapSecretStore(db)
	if err != nil {
		return "", handoff, false, fmt.Errorf("bootstrap secret store: %w", err)
	}
	if state == ownerStateEmpty {
		// Random unknowable password: created, used once, discarded.
		var pw [32]byte
		if _, err := rand.Read(pw[:]); err != nil {
			return "", handoff, false, fmt.Errorf("generate admin password: %w", err)
		}
		if _, err := auth.BootstrapOwner(ctx, db, username, tenantName, pw[:]); err != nil {
			return "", handoff, false, fmt.Errorf("bootstrap owner: %w", err)
		}
		secret, err = store.Issue(ctx)
	} else {
		// Unactivated owner (interrupted first login, or a crashed
		// Stage 6 that created the owner but never wrote the handoff):
		// fresh secret, same owner, nothing else changed.
		secret, err = store.Reissue(ctx)
		reissued = true
	}
	if err != nil {
		return "", handoff, false, fmt.Errorf("issue bootstrap secret: %w", err)
	}
	// The handoff carries the SHA-256 of the issued secret's raw bytes
	// (the value TP6's setup flow verifies) — never the secret itself.
	secretHash := bootstrapSecretHash(secret)
	if secretHash == "" {
		return "", handoff, false, errors.New("issued bootstrap secret is malformed (not 64 hex chars)")
	}
	handoff = BootstrapHandoff{
		Username:     username,
		SecretSHA256: secretHash,
		CreatedAt:    now.UTC(),
		ExpiresAt:    now.Add(BootstrapLifetime).UTC(),
	}
	data, err := json.MarshalIndent(handoff, "", "  ")
	if err != nil {
		return "", handoff, false, fmt.Errorf("encode bootstrap handoff: %w", err)
	}
	handoffPath := join(root, BootstrapFile)
	if err := WriteFileStaged(handoffPath, data, SecretFileMode, nil); err != nil {
		return "", handoff, false, err
	}
	// Hand the database and the handoff to the panel service user. The
	// daemon reads both as that user; root-owned 0600 files would be
	// unreadable to it (self-audit S1). The journal and the TLS key stay
	// root-owned: the installer owns the journal, nginx reads the key as
	// root.
	for _, p := range []string{dbPath, handoffPath} {
		if err := os.Chown(p, uid, gid); err != nil {
			return "", handoff, false, fmt.Errorf("chown %s to %s: %w", p, PanelServiceUser, err)
		}
	}
	return secret, handoff, reissued, nil
}

// bootstrapSecretHash is the SHA-256 of a bootstrap secret's raw bytes
// (the secret is the hex encoding of 32 CSPRNG bytes). This is the value
// the handoff carries and TP6's setup flow verifies — see
// GenerateBootstrapSecret. It returns "" for a malformed secret (wrong
// length or non-hex), which the caller treats as an issuance failure.
func bootstrapSecretHash(secret string) string {
	raw, err := hex.DecodeString(secret)
	if err != nil || len(raw) != BootstrapSecretBytes {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
