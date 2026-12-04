// The panel certificate replacement (TP2 round 27, Comment B, issue #1
// comment 7406744179): `tongctl replace-panel-cert` replaces the panel
// certificate on any install — lab-to-production and production
// rotation are one mechanism. It is a separate operation, not an
// install re-run: it does NOT re-execute Stage 5, touch the owner, or
// require the daemon to stop. The daemon never holds the certificate
// (loopback HTTP behind nginx), so it is not restarted. It DOES write
// one audit row to the panel database per outcome (TP2 round 37,
// Comment A — the audit half of N1 option (a)); it touches nothing
// else in the database.
//
// In order:
//  1. Verify the new pair with the same five Stage 5 checks (round 21
//     as tightened by round 28 F3 — the leaf must verify against the
//     root pool whether or not intermediates are supplied) + key mode
//     exactly 0600, against the panel hostname from panel.conf's
//     public_origin. Any failure fails closed: the old certificate
//     stays, panel.conf is unchanged, nginx is not reloaded, the
//     failure is reported to the operator + recorded in the audit log
//     (N1 option (a) — failures are NOT journaled; the journal is the
//     installer's completion record and a failed replacement creates
//     no state for it to record).
//  2. Write the new paths into panel.conf (panel_tls_cert +
//     panel_tls_key).
//  3. Rewrite the nginx panel vhost's ssl_certificate lines to the
//     new paths, then `nginx -t`, then `nginx -s reload`. The vhost
//     is what nginx actually serves — the file the installer wrote
//     at Stage 4 with the certificate paths baked in — so without
//     this step the reload would keep serving the old certificate.
//     The decision's five steps do not name the vhost; this step is
//     the only way step 4's stated outcome ("the new certificate is
//     served") holds, so it is done here, scoped to the two lines
//     and refused when the vhost is not in the expected shape (the
//     current lines must match panel.conf's current paths, or the
//     command refuses rather than guessing which is current).
//  4. Journal the replacement (the new provenance + what it
//     replaces) in the install journal; the journal is the record
//     (the install report is not rewritten — it is the installer's
//     record of the install). Only successes are journaled (N1
//     option (a), TP2 round 37 Comment A, issue #1 comment
//     7410698199): a failed replacement writes no journal row, so a
//     later `tongctl install` run is never poisoned by a "failed"
//     panel-cert-replaced row (the installer's Complete() judges ALL
//     step IDs). N5 from the same comment is built (TP6 round 18):
//     the journal's meta table is read at journal open, before any
//     file mutation, and a missing/mismatched schema_version fails
//     closed (see checkJournalSchemaVersion in stage5_tls.go); the
//     package-version half is explicitly NOT checked.
//  5. The lab-only marking is cleared by that journal row: the
//     install is production once a publicly-trusted certificate is
//     in place (the row records the transition).
//
// Fail-closed, stated once more: after panel.conf or the vhost has
// been written, any later failure (nginx -t, reload, journal)
// restores both files from the in-memory originals and, when the new
// certificate was already reloaded, reloads nginx again to re-serve
// the old certificate — so a failed command leaves the system
// exactly as found. A production install with no operator
// certificate still fails closed at Stage 5 — this command replaces
// a certificate after install, it is not a way around the Stage 5
// gate.
package main

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/parmtech/tong-panel/internal/auth"

	_ "modernc.org/sqlite"
)

// replaceCertOptInEnv is the explicit local-operator opt-in for this
// command (the same pattern as the other local operator CLIs): the
// command mutates host state (panel.conf, the nginx vhost, the live
// certificate), so it refuses to run without it.
const replaceCertOptInEnv = "TONG_ALLOW_LOCAL_CERT_REPLACE"

// defaultPanelVhostPath is the nginx panel vhost's production
// location (the installer writes it at Stage 4). The --vhost flag
// overrides it, for tests and non-standard installs.
const defaultPanelVhostPath = "/etc/nginx/sites-available/tong-panel"

// replaceCertStepID is the install journal step the replacement is
// recorded under — a new step, not a re-run of stage5-tls (the
// command does not re-execute Stage 5).
const replaceCertStepID = "panel-cert-replaced"

// runNginxCommand runs nginx with the given arguments and returns
// its combined output. It is a variable so tests can stub the nginx
// calls (the sandbox has no nginx); production runs the real binary.
var runNginxCommand = func(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "nginx", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// replacedFile is one file the command has rewritten, with its
// original bytes, so a later failure can restore it.
type replacedFile struct {
	path string
	orig []byte
}

func localReplacePanelCert(args []string, output io.Writer, roots *x509.CertPool) (err error) {
	if os.Getenv(replaceCertOptInEnv) != "yes" {
		return errors.New("panel certificate replacement disabled: explicit local operator opt-in required (set TONG_ALLOW_LOCAL_CERT_REPLACE=yes)")
	}
	if err := requireBootstrapPlatform(); err != nil {
		return err
	}
	flags := flag.NewFlagSet("replace-panel-cert", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var configPath, certFlag, keyFlag, journalPath, vhostPath string
	flags.StringVar(&configPath, "config", defaultPanelConfigPath, "panel config path to update")
	flags.StringVar(&certFlag, "cert", "", "new panel certificate file (required)")
	flags.StringVar(&keyFlag, "key", "", "new panel private key file, mode 0600 (required)")
	flags.StringVar(&journalPath, "journal", defaultPanelJournalPath, "installer journal path to record the replacement in")
	flags.StringVar(&vhostPath, "vhost", defaultPanelVhostPath, "nginx panel vhost file to update")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 || certFlag == "" || keyFlag == "" {
		return errors.New("usage: tongctl replace-panel-cert --cert PATH --key PATH [--config PATH] [--journal PATH] [--vhost PATH]")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	certPath, err := filepath.Abs(certFlag)
	if err != nil {
		return fmt.Errorf("resolve --cert %s: %w", certFlag, err)
	}
	keyPath, err := filepath.Abs(keyFlag)
	if err != nil {
		return fmt.Errorf("resolve --key %s: %w", keyFlag, err)
	}

	// Load panel.conf (strict; fails closed on any problem) — the
	// hostname comes from public_origin and the current certificate
	// paths from panel_tls_cert/panel_tls_key.
	cfg, err := auth.LoadPanelConfig(configPath, os.Geteuid())
	if err != nil {
		return fmt.Errorf("panel config %s: %w", configPath, err)
	}
	// The audit covers every outcome from here on (TP2 round 37,
	// Comment A — N1 option (a) audit requirement): once panel.conf
	// has loaded, the database path is known, so every success and
	// every failure writes an auth audit event (success
	// auth.panel_cert_replaced, failure
	// auth.panel_cert_replace_failed; TP3 verifies by name).
	// Earlier refusals (opt-in, flags, unreadable config) have no
	// database to audit into and are reported to the operator only.
	// The audit is best-effort: a failed audit write warns, it never
	// changes the outcome. The deferred func runs on every return
	// below — the named return carries the outcome.
	var auditOldFP, auditNewFP string
	defer func() {
		action := auditActionPanelCertReplaced
		subject := auditNewFP
		if err != nil {
			action = auditActionPanelCertReplaceFailed
			if subject == "" {
				subject = auditOldFP
			}
			if subject == "" {
				// No certificate was involved in the outcome
				// (e.g. no TLS configured at all): the row still
				// records THAT the replacement failed, with no
				// fingerprint to name.
				subject = "none"
			}
		}
		auditPanelCertReplacementBestEffort(ctx, cfg.DatabasePath, action, subject, output)
	}()
	if cfg.TLSCertPath == "" || cfg.TLSKeyPath == "" {
		return errors.New("panel config has no TLS certificate configured (panel_tls_cert/panel_tls_key): run `tongctl setup` first — replace-panel-cert replaces a certificate, it does not install the first one")
	}
	if certPath == cfg.TLSCertPath && keyPath == cfg.TLSKeyPath {
		return errors.New("the new certificate paths are the ones already configured — nothing to replace")
	}
	hostname := panelHostname(cfg.Auth.PublicOrigin)

	// The journal must exist: a successful replacement is journaled,
	// and a missing journal means no completed install to record
	// against. (Failures are not journaled — N1 option (a).)
	if err := requireJournalOwnedPath(journalPath, false); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("installer journal not found at %s: the replacement cannot be journaled — finish or re-run the install, or pass --journal", journalPath)
		}
		return fmt.Errorf("installer journal: %w", err)
	}
	if err := requireJournalOwnedPath(filepath.Dir(journalPath), true); err != nil {
		return fmt.Errorf("installer journal: %w", err)
	}

	// N5 (TP2 round 37, Comment A): the journal's meta table is
	// read at journal open, before any file mutation — a missing
	// or mismatched schema_version fails closed here, so no
	// verification, no config/vhost write, and no journal write
	// ever runs against a journal this command cannot trust.
	if err := checkJournalSchemaVersion(journalPath); err != nil {
		return err
	}

	// The old certificate, for the journal's replaces record: the
	// journal's stage5-tls row when present; otherwise describe the
	// currently-configured certificate files (no trust check — the
	// old certificate may be a lab self-signed one).
	oldRecord, found, err := readStage5TLSRecord(journalPath)
	if err != nil {
		return err
	}
	var oldFingerprint, oldMode, replacesNote, transitionNote string
	if found {
		oldFingerprint, oldMode = oldRecord.Fingerprint, oldRecord.Mode
		replacesNote = "replaces sha256 " + oldFingerprint + " (" + oldMode + ")"
		if oldMode == "lab-self-signed" {
			transitionNote = "install is now production (lab-only marking cleared)"
		} else {
			transitionNote = "certificate rotated"
		}
	} else {
		oldPEM, err := os.ReadFile(cfg.TLSCertPath)
		if err != nil {
			return fmt.Errorf("current panel certificate %s: %w", cfg.TLSCertPath, err)
		}
		oldProv, err := auth.DescribeCertificate(oldPEM)
		if err != nil {
			return fmt.Errorf("current panel certificate %s: %w", cfg.TLSCertPath, err)
		}
		oldFingerprint, oldMode = oldProv.Fingerprint, "unknown"
		replacesNote = "replaces sha256 " + oldFingerprint + " (previous certificate, described from the configured files — the journal has no stage5-tls record)"
		transitionNote = "certificate rotated"
	}
	auditOldFP = oldFingerprint

	// The attempted certificate's fingerprint, for the audit row:
	// DescribeCertificate parses without any trust check, so it
	// names the attempt even when the five checks refuse it. When
	// the file does not parse at all, the fingerprint stays empty
	// and the audit falls back to the old certificate.
	if pem, rerr := os.ReadFile(certPath); rerr == nil {
		if prov, derr := auth.DescribeCertificate(pem); derr == nil {
			auditNewFP = prov.Fingerprint
		}
	}

	// Step 1: verify the new pair with the five Stage 5 checks
	// (verifyTLSFilePair: absolute paths, regular files, key mode
	// 0600, then the content checks against the panel hostname).
	newProv, err := verifyTLSFilePair(certPath, keyPath, hostname, true, roots)
	if err != nil {
		// Fail closed before anything is written. N1 option (a):
		// the failure is NOT journaled — the deferred audit
		// records it (auth.panel_cert_replace_failed) and the
		// returned error is the operator's report (the old
		// certificate is unchanged).
		return fmt.Errorf("new panel certificate failed the Stage 5 checks: %w (old certificate unchanged)", err)
	}
	newProv.CertPath, newProv.KeyPath = certPath, keyPath
	auditNewFP = newProv.Fingerprint
	if newProv.Fingerprint == oldFingerprint {
		return errors.New("the new certificate is the certificate already configured (same SHA-256 fingerprint) — nothing to replace")
	}

	// Steps 2–3: read the current files, check the vhost serves
	// the paths panel.conf configures (refuse on mismatch rather
	// than guessing which is current), and rewrite both.
	origConfig, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("panel config %s: %w", configPath, err)
	}
	origVhost, err := os.ReadFile(vhostPath)
	if err != nil {
		return fmt.Errorf("nginx panel vhost %s: %w", vhostPath, err)
	}
	curVhostCert, curVhostKey, err := parseVhostCertLines(origVhost)
	if err != nil {
		return fmt.Errorf("nginx panel vhost %s: %w", vhostPath, err)
	}
	if curVhostCert != cfg.TLSCertPath || curVhostKey != cfg.TLSKeyPath {
		return fmt.Errorf("nginx panel vhost %s serves certificate %s / key %s, but panel.conf configures %s / %s: refusing to guess which is current — reconcile them by hand first", vhostPath, curVhostCert, curVhostKey, cfg.TLSCertPath, cfg.TLSKeyPath)
	}
	newConfig, err := replaceConfigCertLines(origConfig, certPath, keyPath)
	if err != nil {
		return err
	}
	newVhost, err := replaceVhostCertLines(origVhost, certPath, keyPath)
	if err != nil {
		return fmt.Errorf("nginx panel vhost %s: %w", vhostPath, err)
	}

	// written tracks the files replaced so far, in order, for
	// rollback; reloaded records whether nginx was already told to
	// serve the new certificate.
	var written []replacedFile
	reloaded := false
	// fail restores the files written so far (and re-serves the old
	// certificate when the new one was already reloaded) and returns
	// the failure. N1 option (a): the failure is NOT journaled —
	// the deferred audit records it
	// (auth.panel_cert_replace_failed) and the returned error is the
	// operator's report. A rollback that itself fails leaves a mixed
	// state, which the error names precisely.
	fail := func(step string, stepErr error) error {
		rbErr := rollbackReplace(ctx, written, reloaded)
		detail := "certificate replacement failed at " + step + ": " + stepErr.Error() + "; panel.conf and the vhost were restored"
		if rbErr != nil {
			detail += "; ROLLBACK FAILED: " + rbErr.Error() + " — the system is in a mixed state: reconcile panel.conf, the vhost and the served certificate by hand"
		}
		return errors.New(detail)
	}

	// panel.conf first, validated by the strict loader before the
	// rename (the temp file is chowned to the config's owner, so
	// the loader is given that owner as the expected UID).
	configInfo, err := os.Stat(configPath)
	if err != nil {
		return fmt.Errorf("panel config %s: %w", configPath, err)
	}
	configUID, err := fileOwnerUID(configInfo)
	if err != nil {
		return fmt.Errorf("panel config %s: %w", configPath, err)
	}
	validateConfig := func(tmpPath string) error {
		if _, err := auth.LoadPanelConfig(tmpPath, configUID); err != nil {
			return fmt.Errorf("rewritten panel config failed validation: %w", err)
		}
		return nil
	}
	origConfigBytes, err := replaceFileAtomically(configPath, newConfig, validateConfig)
	if err != nil {
		return err
	}
	written = append(written, replacedFile{path: configPath, orig: origConfigBytes})

	origVhostBytes, err := replaceFileAtomically(vhostPath, newVhost, nil)
	if err != nil {
		return fail("vhost write", err)
	}
	written = append(written, replacedFile{path: vhostPath, orig: origVhostBytes})

	// nginx -t first (it validates the rewritten vhost), then the
	// reload that serves the new certificate.
	if out, err := runNginxCommand(ctx, "-t"); err != nil {
		return fail("nginx -t", fmt.Errorf("nginx -t failed: %s: %w", out, err))
	}
	if out, err := runNginxCommand(ctx, "-s", "reload"); err != nil {
		return fail("nginx reload", fmt.Errorf("nginx reload failed: %s: %w", out, err))
	}
	reloaded = true

	// Step 4: journal the replacement — the journal is the record.
	// Only successes are journaled (N1 option (a)).
	detail := newProv.String() + "; " + replacesNote + "; " + transitionNote
	if err := appendJournalReplacement(ctx, journalPath, detail); err != nil {
		return fail("journal", fmt.Errorf("journal the replacement: %w", err))
	}

	fmt.Fprintf(output, "Panel certificate replaced.\n  old: sha256 %s (%s) — %s\n  new: sha256 %s (operator) — %s\n  panel.conf and the nginx vhost updated; nginx reloaded; the replacement is journaled.\n  %s.\n  The daemon was not restarted (it never holds the certificate).\n",
		oldFingerprint, oldMode, cfg.TLSCertPath, newProv.Fingerprint, certPath, transitionNote)
	return nil
}

// rollbackReplace restores the files written so far (in reverse
// order) and, when the new certificate was already reloaded, reloads
// nginx again to re-serve the old certificate. It returns nil when
// the system is back as found, or an error describing the mixed
// state when the restore itself failed.
func rollbackReplace(ctx context.Context, written []replacedFile, reloaded bool) error {
	var firstErr error
	for i := len(written) - 1; i >= 0; i-- {
		if _, err := replaceFileAtomically(written[i].path, written[i].orig, nil); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("restore %s: %w", written[i].path, err)
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if !reloaded {
		return nil
	}
	if out, err := runNginxCommand(ctx, "-t"); err != nil {
		return fmt.Errorf("rollback nginx -t failed: %s: %w", out, err)
	}
	if out, err := runNginxCommand(ctx, "-s", "reload"); err != nil {
		return fmt.Errorf("rollback nginx reload failed: %s: %w", out, err)
	}
	return nil
}

// replaceFileAtomically replaces path's content with newContent,
// preserving the original file's owner and mode. The temp file is
// created in the same directory (same filesystem, so the rename is
// atomic), written, fsynced, chmodded/chowned to match the original,
// validated by validate when non-nil, then renamed over the
// original. It returns the original bytes, for rollback.
func replaceFileAtomically(path string, newContent []byte, validate func(tmpPath string) error) (orig []byte, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	orig, err = os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	uid, err := fileOwnerUID(info)
	if err != nil {
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".replace-panel-cert-*")
	if err != nil {
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(newContent); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	if err := os.Chown(tmpName, uid, -1); err != nil {
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	if validate != nil {
		if err := validate(tmpName); err != nil {
			return nil, fmt.Errorf("replace %s: %w", path, err)
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		return nil, fmt.Errorf("replace %s: %w", path, err)
	}
	return orig, nil
}

// replaceConfigCertLines rewrites the panel_tls_cert /
// panel_tls_key lines of a panel.conf to the new paths, preserving
// every other byte (including comments). Both lines must be present
// — the caller refused already when the loaded config has no TLS
// keys, so a missing line here is a rewrite bug, failed closed.
func replaceConfigCertLines(content []byte, certPath, keyPath string) ([]byte, error) {
	lines := strings.Split(string(content), "\n")
	var sawCert, sawKey bool
	for i, line := range lines {
		key, _, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "panel_tls_cert":
			lines[i] = "panel_tls_cert = " + certPath
			sawCert = true
		case "panel_tls_key":
			lines[i] = "panel_tls_key = " + keyPath
			sawKey = true
		}
	}
	if !sawCert || !sawKey {
		return nil, errors.New("panel.conf is missing its panel_tls_cert/panel_tls_key lines: refusing to guess the format — reconcile by hand")
	}
	return []byte(strings.Join(lines, "\n")), nil
}

var (
	// vhostCertLineRE / vhostKeyLineRE match the nginx panel vhost's
	// ssl_certificate lines as the installer renders them
	// (PanelNginxVhost): indented, one path, terminated by ";".
	// The key pattern cannot match the cert pattern (an underscore,
	// not whitespace, follows "ssl_certificate" in the key line).
	vhostCertLineRE = regexp.MustCompile(`(?m)^(\s*ssl_certificate\s+)(\S+)(;\s*)$`)
	vhostKeyLineRE  = regexp.MustCompile(`(?m)^(\s*ssl_certificate_key\s+)(\S+)(;\s*)$`)
)

// parseVhostCertLines reads the certificate + key paths the nginx
// panel vhost currently serves. Exactly one of each line must be
// present — a vhost in any other shape is refused, never guessed.
func parseVhostCertLines(content []byte) (certPath, keyPath string, err error) {
	cert := vhostCertLineRE.FindAllSubmatch(content, -1)
	if len(cert) != 1 {
		return "", "", fmt.Errorf("want exactly one ssl_certificate line, found %d", len(cert))
	}
	key := vhostKeyLineRE.FindAllSubmatch(content, -1)
	if len(key) != 1 {
		return "", "", fmt.Errorf("want exactly one ssl_certificate_key line, found %d", len(key))
	}
	return string(cert[0][2]), string(key[0][2]), nil
}

// replaceVhostCertLines rewrites the two ssl_certificate lines to
// the new paths, preserving every other byte of the vhost.
func replaceVhostCertLines(content []byte, certPath, keyPath string) ([]byte, error) {
	if _, _, err := parseVhostCertLines(content); err != nil {
		return nil, err
	}
	replace := func(re *regexp.Regexp, newPath string) func([]byte) []byte {
		return func(m []byte) []byte {
			parts := re.FindSubmatch(m)
			out := append([]byte{}, parts[1]...)
			out = append(out, newPath...)
			out = append(out, parts[3]...)
			return out
		}
	}
	out := vhostCertLineRE.ReplaceAllFunc(content, replace(vhostCertLineRE, certPath))
	out = vhostKeyLineRE.ReplaceAllFunc(out, replace(vhostKeyLineRE, keyPath))
	return out, nil
}

// vhostUpstreamLineRE matches the nginx panel vhost's proxy_pass line
// as the installer renders it (PanelNginxVhost): indented,
// "proxy_pass http://<upstream>;", one loopback address. `tongctl
// setup` re-renders this line from panel.conf's listen_address (TP2
// round 43, Comment C Q5); the line is the vhost's upstream, so it
// lives with the other vhost line helpers even though setup calls it.
var vhostUpstreamLineRE = regexp.MustCompile(`(?m)^(\s*proxy_pass\s+http://)(\S+)(;\s*)$`)

// parseVhostUpstream reads the loopback address the nginx panel vhost
// currently proxies to. Exactly one proxy_pass line must be present,
// and its address must be a loopback listen address — a vhost in any
// other shape is refused, never guessed (a non-loopback upstream
// means someone pointed the front-end elsewhere by hand, and
// rewriting it would be wrong).
func parseVhostUpstream(content []byte) (string, error) {
	matches := vhostUpstreamLineRE.FindAllSubmatch(content, -1)
	if len(matches) != 1 {
		return "", fmt.Errorf("want exactly one proxy_pass line, found %d", len(matches))
	}
	upstream := string(matches[0][2])
	canonical, err := auth.ParseLoopbackListenAddress(upstream)
	if err != nil {
		return "", fmt.Errorf("vhost upstream %q is not a loopback listen address: %w", upstream, err)
	}
	return canonical, nil
}

// replaceVhostUpstream rewrites the proxy_pass line to the new
// loopback address, preserving every other byte of the vhost.
func replaceVhostUpstream(content []byte, upstream string) ([]byte, error) {
	if _, err := parseVhostUpstream(content); err != nil {
		return nil, err
	}
	out := vhostUpstreamLineRE.ReplaceAllFunc(content, func(m []byte) []byte {
		parts := vhostUpstreamLineRE.FindSubmatch(m)
		out := append([]byte{}, parts[1]...)
		out = append(out, upstream...)
		out = append(out, parts[3]...)
		return out
	})
	return out, nil
}

// appendJournalReplacement records a COMPLETED certificate
// replacement step in the install journal (the journal is the record
// — the install report is not rewritten; it is the installer's
// record of the install). The row mirrors the installer's Record +
// SetState: inserted as "planned", then moved to "verified" with the
// detail. Only successes are journaled (N1 option (a), TP2 round 37,
// Comment A): a failed replacement writes no journal row, so a later
// `tongctl install` run is never poisoned by a "failed"
// panel-cert-replaced row — the installer's Complete() judges ALL
// step IDs. There is no state parameter by design: this function
// cannot write a "failed" row.
func appendJournalReplacement(ctx context.Context, journalPath, detail string) error {
	if err := requireJournalOwnedPath(journalPath, false); err != nil {
		return fmt.Errorf("installer journal: %w", err)
	}
	if err := requireJournalOwnedPath(filepath.Dir(journalPath), true); err != nil {
		return fmt.Errorf("installer journal: %w", err)
	}
	abs, err := filepath.Abs(journalPath)
	if err != nil {
		return err
	}
	// Same durability posture as the panel database and the
	// installer's journal (WAL + FULL synchronous, foreign keys on,
	// bounded busy wait) — the URI mirrors
	// internal/installer/journal.go's journalURI; the command never
	// imports the installer package.
	db, err := sql.Open("sqlite", "file:"+abs+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return fmt.Errorf("installer journal: open %s: %w", journalPath, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("installer journal: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		"INSERT INTO steps(step_id, action, inverse, state) VALUES(?,?,?,?)",
		replaceCertStepID, "replace panel certificate", "", "planned")
	if err != nil {
		return fmt.Errorf("installer journal: record replacement: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("installer journal: record replacement: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE steps SET state=?, detail=? WHERE seq=?", "verified", detail, seq); err != nil {
		return fmt.Errorf("installer journal: record replacement: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("installer journal: record replacement: %w", err)
	}
	return nil
}

// auditActionPanelCertReplaced / auditActionPanelCertReplaceFailed
// are the audit_events actions for a certificate replacement (TP2
// round 37, Comment A — N1 option (a) audit requirement; TP3
// verifies by name).
const (
	auditActionPanelCertReplaced      = "auth.panel_cert_replaced"
	auditActionPanelCertReplaceFailed = "auth.panel_cert_replace_failed"
)

// auditPanelCertReplacement writes one audit_events row for a
// replacement outcome. The actor is the system (actor_ref names the
// subsystem, per the audit actor-guard trigger — a system event must
// carry actor_ref and no actor identity); the subject is a
// certificate fingerprint (the new certificate on success, the
// attempted certificate — or the remaining one, when the attempt
// never parsed — on failure) — fingerprints and IDs only, never
// secret material and never the certificate itself. The reason for a
// failure is NOT in the row: audit_events has no reason column, so
// the reason is reported to the operator in the command's output
// (the returned error). The tenant is the install's owner tenant
// (the audit FK requires an existing tenant). The database is opened
// read-write without creating it (mode=rw) and without migrating it
// — the command writes an audit row, nothing else in the database.
func auditPanelCertReplacement(ctx context.Context, dbPath, action, subject string) error {
	if dbPath == "" {
		return errors.New("no panel database path")
	}
	fi, err := os.Stat(dbPath)
	if err != nil {
		return fmt.Errorf("panel database %s: %w", dbPath, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("panel database %s is not a regular file", dbPath)
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+abs+"?mode=rw&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("panel database: open %s: %w", dbPath, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var tenantID string
	if err := db.QueryRowContext(ctx, "SELECT tenant_id FROM memberships WHERE role='owner' ORDER BY tenant_id LIMIT 1").Scan(&tenantID); err != nil {
		return fmt.Errorf("panel database: owner tenant: %w", err)
	}
	var idRaw [16]byte
	if _, err := rand.Read(idRaw[:]); err != nil {
		return fmt.Errorf("audit id: %w", err)
	}
	id := hex.EncodeToString(idRaw[:])
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = db.ExecContext(ctx,
		`INSERT INTO audit_events(id,tenant_id,actor_kind,actor_ref,action,subject_id,request_id,created_at)
		 VALUES(?,?,'system',?,?,?,?,?)`,
		id, tenantID, "auth.panel_cert", action, subject, id, now)
	if err != nil {
		return fmt.Errorf("panel database: audit event: %w", err)
	}
	return nil
}

// auditPanelCertReplacementBestEffort writes the audit row and warns
// the operator when it cannot. Best-effort by design: the audit is
// the record, not the outcome — a failed audit write must not change
// a replacement that already succeeded (or a refusal that already
// happened), and must not leak whether the audit store is healthy
// into the returned error. On a real install the database exists and
// the write succeeds; the warning names the reason so the operator
// can investigate.
func auditPanelCertReplacementBestEffort(ctx context.Context, dbPath, action, subject string, output io.Writer) {
	if err := auditPanelCertReplacement(ctx, dbPath, action, subject); err != nil {
		fmt.Fprintf(output, "Warning: the replacement outcome could not be written to the audit log: %v\n", err)
	}
}
