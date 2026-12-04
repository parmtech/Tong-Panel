package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
)

// localBootstrapSecretReissue is the F3 recovery command (TP2
// round-12): re-issue a fresh bootstrap secret for an unactivated
// owner whose first-login flow was interrupted (secret consumed or
// expired before TOTP enrollment completed). It must remain an
// explicitly opted-in, interactive-operator invoked LOCAL command.
// No remote vector, no password, no secret and no code is presented —
// the proof is host-root access, the same basis as first bootstrap.
// The re-issued secret is printed once on the local console; it is
// never logged, never written to a file, and the audit row records
// only its hash.
func localBootstrapSecretReissue(args []string, output io.Writer) error {
	if os.Getenv("TONG_ALLOW_LOCAL_BOOTSTRAP_REISSUE") != "yes" {
		return errors.New("bootstrap secret re-issue disabled: explicit local operator opt-in required")
	}
	if err := requireBootstrapPlatform(); err != nil {
		return err
	}
	flags := flag.NewFlagSet("reissue-bootstrap-secret", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var path string
	flags.StringVar(&path, "db", "", "existing local SQLite metadata file")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 || path == "" {
		return errors.New("usage: tongctl reissue-bootstrap-secret --db PATH")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// The database must already exist: re-issue refuses on an empty
	// database, and opening a missing path would create a stray empty
	// file. It must be a regular file, owned by the operator, 0600,
	// with a 0700 parent — the same discipline as bootstrap-owner.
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
	db, err := database.Open(context.Background(), absPath)
	if err != nil {
		return err
	}
	defer db.Close()
	secrets, err := auth.NewBootstrapSecretStore(db)
	if err != nil {
		return err
	}
	secret, err := secrets.Reissue(context.Background())
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "bootstrap secret (show once — present at /setup/first-login within 30 minutes): %s\n", secret)
	return err
}
