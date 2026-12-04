package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
)

// resetMFAOptInEnv gates the total-loss ceremony command. It is a
// separate opt-in from TONG_ALLOW_LOCAL_OWNER_BOOTSTRAP and
// TONG_ALLOW_LOCAL_BOOTSTRAP_REISSUE: enabling owner bootstrap must
// not enable an MFA reset, and vice versa. Default off.
const resetMFAOptInEnv = "TONG_ALLOW_LOCAL_MFA_RESET"

// localResetMFA is half A of the total-loss ceremony (TP2 Decision 2,
// option (b), as decided in round 22): the local-only host-operator
// act that revokes the owner's MFA enrollment and issues a fresh
// total-loss secret for half B. It must remain an explicitly opted-in,
// interactive-operator invoked LOCAL command. No remote vector, no
// password, no secret and no code is presented — the proof is
// host-root access, the same basis as first bootstrap.
//
// Confirmation is BOTH a flag and a typed prompt (round 18 / round
// 22 Comment D): --confirm-total-loss (explicit, scriptable, in the
// command line — auditable) AND an interactive prompt that names the
// identity and requires typing the username to confirm. Without the
// flag, or without the typed confirmation, the ceremony refuses —
// including over an already-revoked enrollment (the re-run still
// requires confirmation; the act is the same act). The ceremony
// refuses an active enrollment without explicit confirmation: it
// must not become a one-command MFA strip for an owner who still has
// their authenticator.
//
// The operator stops tongd before running this (documented step —
// there is no automated daemon check: no pid/lock mechanism exists
// for tongd in v1. TP2 round 30 DECIDED the warning + single writer
// transaction is the accepted shape for v1 and half-A draft §6 Q3
// is ANSWERED (comment 7407498071, confirmed round 33, comment
// 7408720593); a pid/lock mechanism is a future item, not a v1
// blocker). The
// total-loss secret is printed once on the local console; it is never
// logged, never written to a file, and the audit rows record only its
// hash (issued) and the identity (ceremony completed).
func localResetMFA(args []string, input io.Reader, output io.Writer) error {
	if os.Getenv(resetMFAOptInEnv) != "yes" {
		return errors.New("total-loss MFA reset disabled: explicit local operator opt-in required")
	}
	if err := requireBootstrapPlatform(); err != nil {
		return err
	}
	flags := flag.NewFlagSet("reset-mfa", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var dbPath, tenantName, username string
	var confirm bool
	flags.StringVar(&dbPath, "db", "", "existing local SQLite metadata file")
	flags.StringVar(&tenantName, "tenant", "", "tenant name of the owner")
	flags.StringVar(&username, "username", "", "username of the owner")
	flags.BoolVar(&confirm, "confirm-total-loss", false, "explicitly confirm total MFA loss for this owner")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 || dbPath == "" || tenantName == "" || username == "" {
		return errors.New("usage: tongctl reset-mfa --db PATH --tenant NAME --username NAME --confirm-total-loss")
	}
	if !confirm {
		return errors.New("refusing to reset MFA: pass --confirm-total-loss to explicitly confirm total loss for this owner")
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	// The database must already exist: the ceremony refuses when no
	// activated owner exists, and opening a missing path would create
	// a stray empty file. It must be a regular file, owned by the
	// operator, 0600, with a 0700 parent — the same discipline as
	// bootstrap-owner.
	info, err := os.Lstat(absPath)
	if err != nil {
		return errors.New("database does not exist: use the normal bootstrap command")
	}
	if !info.Mode().IsRegular() {
		return errors.New("database file must be a regular file")
	}
	if err := requireSecureOwnedPath(filepath.Dir(absPath), true); err != nil {
		return err
	}
	if err := requireSecureOwnedPath(absPath, false); err != nil {
		return err
	}
	// The typed confirmation names the identity and requires typing
	// the username. It runs before the ceremony touches the database.
	if _, err := fmt.Fprintf(output, "Stop tongd before running this ceremony; the panel database must not be in use.\n"); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(output, "Total MFA loss for owner %q in tenant %q: type the username to confirm: ", username, tenantName); err != nil {
		return err
	}
	typed, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(typed) != username {
		return errors.New("typed confirmation does not match the username; the ceremony is refused")
	}
	db, err := database.Open(context.Background(), absPath)
	if err != nil {
		return err
	}
	defer db.Close()
	secrets, err := auth.NewBootstrapSecretStore(db)
	if err != nil {
		return err
	}
	secret, err := secrets.ResetTotalLoss(context.Background(), tenantName, username)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(output, "total-loss secret (show once — present at /setup/total-loss within 30 minutes, then re-prove the password and enroll fresh TOTP): %s\n", secret); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "The owner's MFA enrollment is revoked and all of their sessions are revoked. They must complete the setup session to log in again.\n")
	return err
}
