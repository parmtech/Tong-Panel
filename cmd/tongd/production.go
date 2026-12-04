// Production startup path (TP2 round 29, Comment A — D-C decided as
// (i) one binary, two startup paths; issue #1 comment 7407245694).
//
// A set TONG_PANEL_CONFIG selects this path. It loads the installer-
// written config through the strict loader, validates it with the
// fail-closed ProductionAuthConfig gates, and serves the panel on the
// configured loopback address — behind nginx, with no dev tokens, no
// dev metrics, and no development worker. The development path in
// main.go is untouched: it runs only when no production config is
// configured.
//
// Fail-fast rules (all before any listener is bound):
//   - a missing config names `tongctl setup`; any other load or
//     validation failure fails closed;
//   - a set TONG_DEV_TOKEN fails startup in a default build (the D2
//     gate, reused here); the production server never receives dev
//     keys, in any build;
//   - the TLS certificate pair must be configured (setup writes the
//     keys from the install journal) and both files must exist as
//     regular files, the key at mode exactly 0600. Their content is
//     NOT re-verified here: the journal record is Stage 5's verified
//     record, and re-verifying would refuse a lab self-signed pair
//     (round 11);
//   - the panel database must already exist (the installer creates it
//     at Stage 6). The daemon never creates a database file: starting
//     on an empty store would serve a first-login surface no owner
//     could ever complete, masking a failed install.
//
// Startup logging names only gates, paths and the listen address.
// It never includes a secret value, a token, or a file's contents
// (TP2 round 25: the daemon must not log secret material; Stage 7
// surfaces this log).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/parmtech/tong-panel/internal/api"
	"github.com/parmtech/tong-panel/internal/auth"
	"github.com/parmtech/tong-panel/internal/database"
	"github.com/parmtech/tong-panel/internal/jobs"
	"github.com/parmtech/tong-panel/internal/sites"
)

// productionTOTPKeyID is the stable key identifier bound into the
// TOTP seed envelopes (AEAD associated data). It is fixed for the
// lifetime of the current TOTP key: rotating the key needs a new key
// ID, which is a future operator decision — the secrets file carries
// no key-version field.
const productionTOTPKeyID = "panel-totp-key-v1"

// productionPasswordBudget is the number of concurrent Argon2id
// derivations the production daemon allows. It is 1 — the most
// conservative value — until the C1 smallest-VM KDF benchmark
// (still blocked) measures what the smallest host can sustain; the
// setup flow's verifications are sequential, so 1 serialises
// concurrent logins but can never exhaust the host's memory.
const productionPasswordBudget = 1

var errProductionDatabaseMissing = errors.New("panel database not found; the installer creates it at Stage 6 — run the installer before starting the daemon")

// runProductionDaemon starts the panel from a validated production
// config. Every failure is fail-closed and names its gate.
func runProductionDaemon(ctx context.Context, logger *log.Logger, configPath string) error {
	if ctx.Err() != nil {
		return nil
	}
	if _, err := os.Stat(configPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("panel config not found at %s (TONG_PANEL_CONFIG); run `tongctl setup` as root to create it (defaults: /etc/tong-panel/panel.conf and /etc/tong-panel/auth-secrets)", configPath)
		}
		return fmt.Errorf("panel config at %s cannot be read: %w", configPath, err)
	}
	cfg, err := auth.LoadPanelConfig(configPath, os.Geteuid())
	if err != nil {
		return err
	}
	// D2, reused: a default build refuses a set TONG_DEV_TOKEN at
	// startup. The returned keys are discarded — the production
	// server is built with Keys: nil, so no dev bearer token can
	// authenticate on any endpoint, in any build.
	if _, err := loadDevTokenKeys(); err != nil {
		return err
	}
	if err := checkProductionTLSFiles(cfg); err != nil {
		return err
	}
	if err := checkProductionDatabase(cfg.DatabasePath); err != nil {
		return err
	}
	db, err := database.Open(ctx, cfg.DatabasePath)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("production SQLite store unavailable: %w", err)
	}
	defer db.Close()
	limiter, err := auth.NewSQLiteLoginLimiter(db, cfg.Auth.LimiterSecret[:])
	if err != nil {
		return fmt.Errorf("production login limiter unavailable: %w", err)
	}
	box, err := auth.NewMFASecretBox(productionTOTPKeyID, cfg.Auth.TOTPKey[:])
	if err != nil {
		return fmt.Errorf("production TOTP secret box unavailable: %w", err)
	}
	recovery, err := auth.NewSQLiteRecoveryStore(db, cfg.Auth.RecoveryPepper[:])
	if err != nil {
		return fmt.Errorf("production recovery store unavailable: %w", err)
	}
	secretsStore, err := auth.NewBootstrapSecretStore(db)
	if err != nil {
		return fmt.Errorf("production bootstrap secret store unavailable: %w", err)
	}
	budget, err := auth.NewPasswordVerifyBudget(productionPasswordBudget)
	if err != nil {
		return fmt.Errorf("production password verify budget unavailable: %w", err)
	}
	setup, err := auth.NewSetupService(db, box, limiter, budget, recovery, secretsStore, cfg.Auth)
	if err != nil {
		return fmt.Errorf("production setup service unavailable: %w", err)
	}
	sessions, err := auth.NewSQLiteSessionStore(db)
	if err != nil {
		return fmt.Errorf("production session store unavailable: %w", err)
	}
	sqlJobs, err := jobs.NewSQLiteStore(db)
	if err != nil {
		return fmt.Errorf("production jobs store unavailable: %w", err)
	}
	catalog, err := sites.NewCatalog(db)
	if err != nil {
		return fmt.Errorf("production site catalog unavailable: %w", err)
	}
	server := &api.Server{
		Keys:            nil, // production never serves dev tokens
		SQLJobs:         sqlJobs,
		Sessions:        sessions,
		Setup:           setup,
		Readiness:       productionReadiness(db, logger), // /readyz (TP2 round 37 Q10, Option A)
		SiteCatalog:     catalog,
		DomainTXTLookup: sites.NetTXTLookup{},
	}
	httpServer := &http.Server{Addr: cfg.ListenAddress, Handler: publicHandler(server), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	return runProductionServer(ctx, httpServer, logger)
}

// checkProductionTLSFiles is the daemon-side TLS startup check (the
// loader only checks the paths are absolute). Both keys must be
// configured; both files must exist as regular files; the key must
// be mode exactly 0600, as the installer and setup both wrote it.
// Content is deliberately not re-verified (see the file header).
func checkProductionTLSFiles(cfg *auth.PanelConfig) error {
	if cfg.TLSCertPath == "" || cfg.TLSKeyPath == "" {
		return errors.New("production panel has no TLS certificate configured (panel_tls_cert/panel_tls_key); run `tongctl setup` as root to write them from the install journal's stage5-tls record")
	}
	if fi, err := os.Stat(cfg.TLSCertPath); err != nil {
		return fmt.Errorf("production TLS certificate unreadable: %w", err)
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("production TLS certificate %s is not a regular file", cfg.TLSCertPath)
	}
	if fi, err := os.Stat(cfg.TLSKeyPath); err != nil {
		return fmt.Errorf("production TLS key unreadable: %w", err)
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("production TLS key %s is not a regular file", cfg.TLSKeyPath)
	}
	return auth.CheckOperatorKeyMode(cfg.TLSKeyPath)
}

// checkProductionDatabase requires the installer-created panel
// database to already exist as a regular file. Its ownership and
// mode are the installer's (Stage 6's) responsibility and are NOT
// checked here — a wrong guess would refuse a valid install — only
// existence and file type are the daemon's to enforce.
func checkProductionDatabase(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", errProductionDatabaseMissing, path)
		}
		return fmt.Errorf("panel database at %s cannot be read: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("panel database %s is not a regular file", path)
	}
	return nil
}

// runProductionServer binds the loopback listener and serves until
// the context ends, then shuts down gracefully. It is the production
// twin of runDevelopmentServer without the worker, the metrics
// wrapper, or ephemeral-port support: the configured port is never 0
// (the loader rejects it), so there is nothing ephemeral to allow.
func runProductionServer(ctx context.Context, server *http.Server, logger *log.Logger) error {
	if server == nil || ctx == nil {
		return errors.New("invalid production server configuration")
	}
	if ctx.Err() != nil {
		return nil
	}
	listenAddress, err := validateDevelopmentListenAddress(server.Addr, false)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", listenAddress)
	if err != nil {
		return errors.New("production listener unavailable")
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	if logger != nil {
		logger.Printf("production panel listening on %s", listener.Addr())
	}
	var result error
	serveReceived := false
	select {
	case <-ctx.Done():
	case err := <-serveDone:
		serveReceived = true
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			result = errors.New("production HTTP server failed")
		}
	}
	shutdownContext, stopShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	shutdownErr := server.Shutdown(shutdownContext)
	stopShutdown()
	if shutdownErr != nil {
		_ = server.Close()
		if result == nil {
			result = errors.New("production HTTP shutdown failed")
		}
	}
	if !serveReceived {
		<-serveDone
	}
	return result
}
