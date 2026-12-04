// tongctl setup is the config author TP2 decided in round 16 (issue #1,
// comment 7404273990): run by the operator as root, on the host, after
// the installer run and before the first daemon start. It generates the
// three 32-byte secrets (CSPRNG), writes /etc/tong-panel/panel.conf +
// /etc/tong-panel/auth-secrets (0600, panel UID, parent 0700), prints the
// secrets once for the operator's offline copy (C5), and verifies both
// files through the same strict loader the daemon uses. It fails closed
// with a named error if either file already exists — no overwrite; a
// re-setup / rotation is a separate, operator-initiated act. It never
// touches the database, the bootstrap secret, or any live server state.
// It DOES re-render the nginx panel vhost's upstream from the
// listen_address it writes (TP2 round 43, Comment C Q5 — the vhost
// upstream follows panel.conf): the installer bakes the default
// upstream into the vhost at Stage 4, and only setup knows the address
// chosen after the install, so only setup can render it.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/parmtech/tong-panel/internal/auth"
)

// Fixed paths (round-10 Q1 / round-16 Comment D). The flags override
// them, for tests and non-standard installs; the defaults are the
// decided production locations.
const (
	defaultPanelConfigPath   = "/etc/tong-panel/panel.conf"
	defaultPanelSecretsPath  = "/etc/tong-panel/auth-secrets"
	defaultPanelUser         = "tong-panel"
	defaultPanelDatabasePath = "/var/lib/tong-panel/panel.db"
	defaultPanelListen       = "127.0.0.1:8090"
)

// setupOptInEnv is the explicit local-operator opt-in for this command,
// the same CLI surface discipline as bootstrap-owner
// (TONG_ALLOW_LOCAL_OWNER_BOOTSTRAP) and reissue
// (TONG_ALLOW_LOCAL_BOOTSTRAP_REISSUE). The exact name is the
// implementer's choice (round-16 Comment D leaves the flags to TP6);
// TP2 may rename it.
const setupOptInEnv = "TONG_ALLOW_LOCAL_PANEL_SETUP"

// localPanelSetup implements `tongctl setup`. It returns a plain error;
// main prints it and exits 1.
func localPanelSetup(args []string, output io.Writer) error {
	if os.Getenv(setupOptInEnv) != "yes" {
		return errors.New("panel setup disabled: explicit local operator opt-in required")
	}
	if err := requireBootstrapPlatform(); err != nil {
		return err
	}
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var origin, configPath, secretsPath, username, databasePath, listen, proxies, journalPath, tlsCertFlag, tlsKeyFlag, vhostPath string
	flags.StringVar(&origin, "origin", "", "public origin, e.g. https://panel.example.com (required)")
	flags.StringVar(&configPath, "config", defaultPanelConfigPath, "panel config path to write")
	flags.StringVar(&secretsPath, "secrets", defaultPanelSecretsPath, "panel secrets path to write")
	flags.StringVar(&username, "user", defaultPanelUser, "system user that owns the config and secrets")
	flags.StringVar(&databasePath, "db", defaultPanelDatabasePath, "SQLite metadata path the config records")
	flags.StringVar(&listen, "listen", defaultPanelListen, "loopback listen address, e.g. 127.0.0.1:8090")
	flags.StringVar(&proxies, "trusted-proxies", "", "comma-separated trusted proxy IPs/CIDRs (optional)")
	flags.StringVar(&journalPath, "journal", defaultPanelJournalPath, "installer journal to read the Stage 5 TLS record from")
	flags.StringVar(&tlsCertFlag, "panel-tls-cert", "", "panel TLS certificate path (verifies with the five Stage 5 checks; overrides the journal record)")
	flags.StringVar(&tlsKeyFlag, "panel-tls-key", "", "panel TLS key path (verifies with the five Stage 5 checks; overrides the journal record)")
	flags.StringVar(&vhostPath, "vhost", defaultPanelVhostPath, "nginx panel vhost file whose upstream follows listen_address (TP2 round 43 Q5)")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 || strings.TrimSpace(origin) == "" {
		return errors.New("usage: tongctl setup --origin URL [--config PATH] [--secrets PATH] [--user NAME] [--db PATH] [--listen ADDR] [--trusted-proxies IP[,IP...]] [--journal PATH] [--panel-tls-cert PATH --panel-tls-key PATH] [--vhost PATH]")
	}
	journalExplicit := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "journal" {
			journalExplicit = true
		}
	})
	if (tlsCertFlag == "") != (tlsKeyFlag == "") {
		return errors.New("panel TLS certificate and key must be supplied together (--panel-tls-cert and --panel-tls-key)")
	}
	// Fail fast, before generating or printing anything: a bad origin or
	// listen address must not leave files behind.
	canonicalOrigin, err := auth.ParseConfiguredOrigin(origin)
	if err != nil {
		return fmt.Errorf("public origin: %w", err)
	}
	canonicalListen, err := auth.ParseLoopbackListenAddress(listen)
	if err != nil {
		return fmt.Errorf("listen address: %w", err)
	}
	var trusted []string
	for _, entry := range strings.Split(proxies, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		trusted = append(trusted, entry)
	}
	configPath, err = filepath.Abs(configPath)
	if err != nil {
		return err
	}
	secretsPath, err = filepath.Abs(secretsPath)
	if err != nil {
		return err
	}
	if configPath == secretsPath {
		return errors.New("panel config and secrets must be different files")
	}
	if !filepath.IsAbs(databasePath) {
		return errors.New("database path must be an absolute path")
	}
	// The panel user must already exist (the .deb postinst creates it).
	// Setup never creates a system user as a side effect — that would
	// hide a packaging failure.
	panelUser, err := user.Lookup(username)
	if err != nil {
		return fmt.Errorf("panel user %q does not exist: the installer (.deb postinst) creates it first", username)
	}
	panelUID, err := strconv.Atoi(panelUser.Uid)
	if err != nil {
		return fmt.Errorf("panel user %q has an unparsable UID", username)
	}
	// A chown is needed unless the files will already be owned by the
	// operator; only root can chown to the panel UID.
	if os.Geteuid() != 0 && panelUID != os.Geteuid() {
		return fmt.Errorf("panel setup must run as root to set up the panel for user %q", username)
	}
	// Resolve the TLS certificate (TP2 round 28, Comment A F1 — the
	// Stage 5 → setup handoff), before generating or writing
	// anything: a refused certificate must leave no files behind.
	// The roots pool is nil in production (the system pool); tests
	// pass a test pool to the resolver directly.
	tlsCert, tlsKey, tlsNote, err := resolveSetupTLS(canonicalOrigin, journalPath, journalExplicit, tlsCertFlag, tlsKeyFlag, nil)
	if err != nil {
		return err
	}
	// Both parent directories must already exist, owned by the panel
	// UID, and not accessible by group or others (the .deb postinst
	// creates /etc/tong-panel/ 0700, panel UID).
	for _, parent := range []string{filepath.Dir(configPath), filepath.Dir(secretsPath)} {
		if err := requirePanelOwnedPath(parent, true, panelUID); err != nil {
			return err
		}
	}
	// No overwrite, ever: check both files before generating anything,
	// so a refused run prints no secret and writes nothing.
	for _, path := range []string{configPath, secretsPath} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("panel file already exists at %s: setup refuses to overwrite an existing config; re-setup/rotation is a separate operator-initiated act", path)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	secrets, err := newPanelSecrets()
	if err != nil {
		return err
	}
	// Write the secrets first, then the config that names them. Either
	// write failing removes what this run already wrote, so a failed
	// setup never leaves a half-written state that blocks a re-run.
	written := make([]string, 0, 2)
	write := func(path string, content []byte) error {
		if err := writePanelSetupFile(path, content, panelUID); err != nil {
			return err
		}
		written = append(written, path)
		return nil
	}
	if err := write(secretsPath, secretsFileContent(secrets)); err != nil {
		removePanelSetupFiles(written)
		return err
	}
	if err := write(configPath, panelConfigContent(canonicalOrigin, trusted, databasePath, canonicalListen, secretsPath, tlsCert, tlsKey)); err != nil {
		removePanelSetupFiles(written)
		return err
	}
	// Verify through the same strict loader the daemon uses: parse,
	// modes, ownership and Validate. The loaded secrets must be exactly
	// the generated ones.
	loaded, err := auth.LoadPanelConfig(configPath, panelUID)
	if err != nil {
		removePanelSetupFiles(written)
		return fmt.Errorf("setup verification failed: %w", err)
	}
	if !bytes.Equal(loaded.Auth.LimiterSecret, secrets.LimiterSecret[:]) ||
		!bytes.Equal(loaded.Auth.TOTPKey, secrets.TOTPKey[:]) ||
		!bytes.Equal(loaded.Auth.RecoveryPepper, secrets.RecoveryPepper[:]) {
		removePanelSetupFiles(written)
		return errors.New("setup verification failed: loaded secrets do not match the generated secrets")
	}
	// Q8 Q5 (TP2 round 43, Comment C): the vhost upstream follows
	// panel.conf — re-render it from the listen_address just
	// written. A failure here removes what this run wrote (the same
	// discipline as a failed config write), so a refused setup never
	// leaves a half-written state that blocks a re-run.
	vhostNote, err := rerenderVhostUpstream(configPath, panelUID, vhostPath)
	if err != nil {
		removePanelSetupFiles(written)
		return fmt.Errorf("vhost upstream re-render failed: %w", err)
	}
	// Print the secrets ONCE, only after verification succeeded. The
	// operator's offline copy (C5) is taken as part of this act; the
	// command never shows them again.
	var b strings.Builder
	fmt.Fprintf(&b, "Panel setup complete.\n")
	fmt.Fprintf(&b, "Config: %s (0600, %s)\n", configPath, username)
	fmt.Fprintf(&b, "Secrets: %s (0600, %s)\n", secretsPath, username)
	fmt.Fprintf(&b, "%s\n", tlsNote)
	fmt.Fprintf(&b, "%s\n", vhostNote)
	fmt.Fprintf(&b, "Record these three secrets offline NOW — they are printed once and never shown again:\n")
	fmt.Fprintf(&b, "limiter_secret = %s\n", base64.StdEncoding.EncodeToString(secrets.LimiterSecret[:]))
	fmt.Fprintf(&b, "totp_key = %s\n", base64.StdEncoding.EncodeToString(secrets.TOTPKey[:]))
	fmt.Fprintf(&b, "recovery_pepper = %s\n", base64.StdEncoding.EncodeToString(secrets.RecoveryPepper[:]))
	fmt.Fprintf(&b, "The daemon reads them via TONG_PANEL_CONFIG=%s (set by the service drop-in).\n", configPath)
	_, err = io.WriteString(output, b.String())
	return err
}

// newPanelSecrets generates the three 32-byte secrets from the OS CSPRNG.
func newPanelSecrets() (auth.PanelSecrets, error) {
	var secrets auth.PanelSecrets
	for _, dst := range []*[32]byte{&secrets.LimiterSecret, &secrets.TOTPKey, &secrets.RecoveryPepper} {
		if _, err := rand.Read(dst[:]); err != nil {
			return secrets, fmt.Errorf("generating panel secret: %w", err)
		}
	}
	return secrets, nil
}

// secretsFileContent renders the secrets file: each secret base64 on its
// own keyed line, nothing else (the strict loader rejects any other key).
func secretsFileContent(secrets auth.PanelSecrets) []byte {
	var b strings.Builder
	b.WriteString("# Tong Panel secrets — written by `tongctl setup`. Never edit by hand.\n")
	b.WriteString("# Losing this file means re-enrollment / re-issue, never recovery from a backup.\n")
	fmt.Fprintf(&b, "limiter_secret = %s\n", base64.StdEncoding.EncodeToString(secrets.LimiterSecret[:]))
	fmt.Fprintf(&b, "totp_key = %s\n", base64.StdEncoding.EncodeToString(secrets.TOTPKey[:]))
	fmt.Fprintf(&b, "recovery_pepper = %s\n", base64.StdEncoding.EncodeToString(secrets.RecoveryPepper[:]))
	return []byte(b.String())
}

// panelConfigContent renders panel.conf in strict key=value form. The
// trusted_proxies line is omitted when no proxy is trusted; the
// panel_tls_cert / panel_tls_key lines are omitted when no TLS
// certificate is configured for this run.
func panelConfigContent(origin string, proxies []string, databasePath, listen, secretsPath, tlsCert, tlsKey string) []byte {
	var b strings.Builder
	b.WriteString("# Tong Panel configuration — written by `tongctl setup`.\n")
	b.WriteString("# Edit only non-secret fields (public_origin, trusted_proxies) as root.\n")
	b.WriteString("# panel_tls_cert and panel_tls_key are written by `tongctl setup` from the install journal's stage5-tls record (or from verified --panel-tls-cert / --panel-tls-key flags) — do not hand-edit them.\n")
	b.WriteString("# The secrets live in the file named by secrets_file, never here.\n")
	fmt.Fprintf(&b, "public_origin = %s\n", origin)
	if len(proxies) > 0 {
		fmt.Fprintf(&b, "trusted_proxies = %s\n", strings.Join(proxies, ", "))
	}
	fmt.Fprintf(&b, "database_path = %s\n", databasePath)
	fmt.Fprintf(&b, "listen_address = %s\n", listen)
	fmt.Fprintf(&b, "secrets_file = %s\n", secretsPath)
	if tlsCert != "" {
		fmt.Fprintf(&b, "panel_tls_cert = %s\n", tlsCert)
	}
	if tlsKey != "" {
		fmt.Fprintf(&b, "panel_tls_key = %s\n", tlsKey)
	}
	return []byte(b.String())
}

// resolveSetupTLS resolves the panel TLS certificate for this setup
// run (TP2 round 28, Comment A F1 — the Stage 5 → setup handoff).
// It returns the certificate + key paths to write into panel.conf
// (both empty when no certificate is configured) and the note line
// for the success output. Precedence:
//
//   - --panel-tls-cert / --panel-tls-key flags (both required
//     together): the operator supplies different paths, verified
//     fresh with the five Stage 5 checks or refused.
//   - the installer journal's stage5-tls record (the decided
//     primary mechanism): the verified paths are written as
//     recorded (see stage5_tls.go for why they are not re-verified).
//   - neither: panel.conf is written without the cert keys, and the
//     note says so (the daemon will have no TLS certificate until
//     the install supplies one or the operator passes the flags).
//
// A journal file that EXISTS but has no verified stage5-tls record
// refuses: the install did not complete Stage 5. A missing journal
// at the default path means no install has run — setup proceeds
// without the keys; an explicitly passed --journal that does not
// exist refuses.
func resolveSetupTLS(origin, journalPath string, journalExplicit bool, certFlag, keyFlag string, roots *x509.CertPool) (certPath, keyPath, note string, err error) {
	hostname := panelHostname(origin)
	if certFlag != "" {
		prov, verr := verifyTLSFilePair(certFlag, keyFlag, hostname, true, roots)
		if verr != nil {
			return "", "", "", verr
		}
		prov.CertPath, prov.KeyPath = certFlag, keyFlag
		return certFlag, keyFlag, "TLS certificate: " + prov.String(), nil
	}
	if _, statErr := os.Lstat(journalPath); os.IsNotExist(statErr) {
		if journalExplicit {
			return "", "", "", fmt.Errorf("installer journal not found at %s: finish or re-run the install, or pass --panel-tls-cert/--panel-tls-key", journalPath)
		}
		return "", "", fmt.Sprintf("No TLS certificate configured: no installer journal found at %s and no --panel-tls-cert/--panel-tls-key flags given — panel.conf has no panel_tls_cert/panel_tls_key; run the installer first, or pass the flags.", journalPath), nil
	}
	record, found, err := readStage5TLSRecord(journalPath)
	if err != nil {
		return "", "", "", err
	}
	if !found {
		return "", "", "", errors.New("installer journal has no stage5-tls record: the install did not complete Stage 5 — finish or re-run the install, or pass --panel-tls-cert/--panel-tls-key")
	}
	if _, verr := verifyTLSFilePair(record.CertPath, record.KeyPath, hostname, false, roots); verr != nil {
		return "", "", "", verr
	}
	return record.CertPath, record.KeyPath, fmt.Sprintf("TLS certificate: %s (%s, from the install journal stage5-tls record)", record.CertPath, record.Mode), nil
}

// rerenderVhostUpstream re-renders the nginx panel vhost's upstream
// from the listen_address panel.conf records (TP2 round 43,
// Comment C Q5 — the vhost upstream follows panel.conf). It returns
// the note line for the setup output.
//
// The address comes ONLY from the panel.conf file (read back through
// the strict loader) — never from the --listen flag or the default:
// a missing or unreadable panel.conf fails closed here and the vhost
// is left untouched, never written with a stale upstream. The vhost
// must carry exactly one proxy_pass line to a loopback address (the
// installer's PanelNginxVhost shape); any other shape is refused
// rather than guessed. When the vhost's upstream already equals the
// configured address, the file is left byte-identical. A missing
// vhost file is NOT a refusal — the front-end does not exist yet on
// such an install, so there is no stale upstream to guard; the note
// says so and setup continues.
//
// No nginx process is invoked: the daemon is not running yet (setup
// runs before the first daemon start), so there is nothing live to
// reload, and the rewrite is a single-token substitution inside an
// already-matched line, valid by construction. The rewrite is atomic
// (replaceFileAtomically, owner/mode preserved) — the same vhost
// path `replace-panel-cert` uses.
func rerenderVhostUpstream(configPath string, panelUID int, vhostPath string) (note string, err error) {
	cfg, err := auth.LoadPanelConfig(configPath, panelUID)
	if err != nil {
		return "", fmt.Errorf("panel config %s: %w", configPath, err)
	}
	upstream := cfg.ListenAddress
	orig, err := os.ReadFile(vhostPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Sprintf("Vhost not found at %s — the upstream was not re-rendered; the front-end does not exist yet, so there is no stale upstream. Re-render it once the vhost exists.", vhostPath), nil
		}
		return "", fmt.Errorf("nginx panel vhost %s: %w", vhostPath, err)
	}
	current, err := parseVhostUpstream(orig)
	if err != nil {
		return "", fmt.Errorf("nginx panel vhost %s: %w", vhostPath, err)
	}
	if current == upstream {
		return fmt.Sprintf("Vhost upstream already http://%s — unchanged (%s).", upstream, vhostPath), nil
	}
	rewritten, err := replaceVhostUpstream(orig, upstream)
	if err != nil {
		return "", fmt.Errorf("nginx panel vhost %s: %w", vhostPath, err)
	}
	if _, err := replaceFileAtomically(vhostPath, rewritten, nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("Vhost upstream re-rendered to http://%s (%s).", upstream, vhostPath), nil
}

// verifyTLSFilePair checks a certificate + key file pair: both paths
// absolute, both existing regular files, the key at mode exactly
// 0600. When verifyContent is true it also reads both files and runs
// the five Stage 5 checks on them (flag-supplied paths); when false
// it trusts the pair as recorded (journal paths) and returns an
// empty provenance. roots is the system pool when nil, so tests can
// pass a test pool.
func verifyTLSFilePair(certPath, keyPath, hostname string, verifyContent bool, roots *x509.CertPool) (auth.OperatorCertProvenance, error) {
	var prov auth.OperatorCertProvenance
	if !filepath.IsAbs(certPath) || !filepath.IsAbs(keyPath) {
		return prov, errors.New("panel TLS certificate and key paths must be absolute")
	}
	for _, path := range []string{certPath, keyPath} {
		info, err := os.Stat(path)
		if err != nil {
			return prov, fmt.Errorf("panel TLS file %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return prov, fmt.Errorf("panel TLS file %s must be a regular file", path)
		}
	}
	if err := auth.CheckOperatorKeyMode(keyPath); err != nil {
		return prov, err
	}
	if !verifyContent {
		return prov, nil
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return prov, fmt.Errorf("panel TLS certificate %s: %w", certPath, err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return prov, fmt.Errorf("panel TLS key %s: %w", keyPath, err)
	}
	return auth.VerifyOperatorCert(certPEM, keyPEM, hostname, roots)
}

// panelHostname returns the hostname of a canonical public origin
// ("https://host" — the form ParseConfiguredOrigin returns), for the
// certificate hostname check. The origin is already validated, so
// the parse cannot fail; a failure would return the whole origin
// rather than crash.
func panelHostname(origin string) string {
	if u, err := url.Parse(origin); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return strings.TrimPrefix(origin, "https://")
}

// writePanelSetupFile creates a setup file exactly once (O_EXCL, 0600)
// and chowns it to the panel UID when it is not already owned by it.
// A non-root operator can only run setup for their own UID, so the chown
// is skipped there — and the parent-dir check already refused any other
// target user for a non-root caller.
func writePanelSetupFile(path string, content []byte, panelUID int) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if _, err := file.Write(content); err != nil {
		file.Close()
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	owner, err := fileOwnerUID(info)
	if err != nil {
		return err
	}
	if owner != panelUID {
		if err := os.Chown(path, panelUID, -1); err != nil {
			return fmt.Errorf("chown %s to the panel user: %w", path, err)
		}
	}
	return nil
}

// removePanelSetupFiles removes files this run wrote, best effort, so a
// failed setup leaves nothing behind that would block a re-run.
func removePanelSetupFiles(paths []string) {
	for _, path := range paths {
		_ = os.Remove(path)
	}
}

// requirePanelOwnedPath checks a setup path (parent directory) is a
// directory owned by the panel UID and not accessible by group or
// others. A missing parent fails closed: the installer (.deb postinst)
// creates it.
func requirePanelOwnedPath(path string, directory bool, uid int) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("panel config parent %s: %w", path, err)
	}
	if directory {
		if !info.IsDir() {
			return fmt.Errorf("panel config parent %s must be a directory", path)
		}
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("panel config file %s must be a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("panel config and parent %s must not be accessible by group or others", path)
	}
	return requireOwnedByUID(info, uid)
}
