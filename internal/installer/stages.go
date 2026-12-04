package installer

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"strings"
	"time"
)

// journaled runs one mutation step: record planned, run it, mark applied,
// run its verification, mark verified. On failure the step is marked failed
// and the error returned. A step whose latest row is verified is skipped
// (resume). A step whose latest row is applied but unverified is
// RE-VERIFIED, not re-applied (design §4.4): its mutation already ran and
// its effects are still present — re-running it would be wrong for
// non-idempotent steps (Stage 6 bootstrap fails on a non-empty DB). A
// step with no verification function and an applied row is re-run instead:
// its run() succeeding is the only check it has. Failed, rolled-back and
// planned rows are re-run as a new attempt row (the journal stays
// append-only; Complete() judges the latest attempt per step).
func journaled(ctx context.Context, j *Journal, stepID, action, inverse string, run func() error, verify func() error) error {
	latest, err := j.LatestStep(ctx, stepID)
	if err != nil {
		return err
	}
	if latest != nil && latest.State == StepVerified {
		return nil
	}
	if latest != nil && latest.State == StepApplied && verify != nil {
		if err := verify(); err != nil {
			_ = j.SetState(ctx, latest.Seq, StepFailed, err.Error())
			return fmt.Errorf("verify-effects failed for %s: %w", stepID, err)
		}
		return j.SetState(ctx, latest.Seq, StepVerified, "")
	}
	seq, err := j.Record(ctx, stepID, action, inverse)
	if err != nil {
		return err
	}
	if err := run(); err != nil {
		_ = j.SetState(ctx, seq, StepFailed, err.Error())
		return err
	}
	if err := j.SetState(ctx, seq, StepApplied, ""); err != nil {
		return err
	}
	if verify != nil {
		if err := verify(); err != nil {
			_ = j.SetState(ctx, seq, StepFailed, err.Error())
			return fmt.Errorf("verify-effects failed for %s: %w", stepID, err)
		}
	}
	return j.SetState(ctx, seq, StepVerified, "")
}

// runMutations is Stage 4 (design §4.4): mutations run in order, each staged
// then verified before the next. Free disk space is re-checked against the
// reserve at every step: if it drops below the reserve, the install aborts
// to rollback (design §6).
func runMutations(ctx context.Context, o Options, j *Journal, info PackageInfo, packages []string, reservePaths []string) error {
	// 1. Package install (pinned version from the signed release).
	if err := journaled(ctx, j, "stage4-apt-update", "apt-get update", "",
		func() error { return AptUpdate(ctx, o.Exec) }, nil); err != nil {
		return err
	}
	if err := journaled(ctx, j, "stage4-apt-packages", "apt-get install "+strings.Join(packages, " "), "",
		func() error { return AptInstall(ctx, o.Exec, packages...) },
		func() error { return VerifyAptPackages(ctx, o.Exec, packages...) }); err != nil {
		return err
	}
	if err := journaled(ctx, j, "stage4-package-install", "dpkg --install "+o.PackagePath,
		"remove-package "+info.Name,
		func() error { return InstallPackage(ctx, o.Exec, o.PackagePath, info.Name, info.Version) },
		func() error {
			// Verify the package state AND the trees its postinst must
			// create (TP2 round 33, Comment C — F4): the tree checks moved
			// here from Stage 2, so a fresh host where the package is not
			// yet installed is no longer refused before Stage 4 can
			// install it. Same fail-closed rule, just later: a missing
			// tree after the package install fails the install closed.
			// (The .deb owns both trees — the data tree per TP2 round 10
			// Q3, the config directory per TP2 round 16.)
			if err := VerifyPackageState(ctx, o.Exec, info.Name, info.Version); err != nil {
				return err
			}
			if err := VerifyPanelTree(o.Root); err != nil {
				return err
			}
			return VerifyPanelConfigDir(o.Root)
		}); err != nil {
		return err
	}
	// 2. System users + directories. The .deb postinst creates the
	// tong-panel service user and owns the /var/lib/tong-panel tree
	// (TP2 round 10, Q2/Q3) — the installer creates neither; the trees
	// are verified as part of the package-install step above (TP2 round
	// 33, Comment C — F4). The installer creates only its own
	// subdirectories with least-privilege modes. The inverse removes
	// only the agent socket directory: the var/lib/tong-panel tree
	// holds the journal, which rollback must never delete (it is the
	// evidence of what the failed install did and what rollback
	// undid).
	dirs := []string{
		join(o.Root, "var/lib/tong-panel/installer"),
		join(o.Root, "var/lib/tong-panel"),
		join(o.Root, AgentSocketDir),
	}
	if err := journaled(ctx, j, "stage4-directories", "create installer directories (0700)",
		"remove-dir "+join(o.Root, AgentSocketDir),
		func() error {
			for _, d := range dirs {
				if err := os.MkdirAll(d, InstallerDirMode); err != nil {
					return err
				}
			}
			return nil
		},
		func() error {
			for _, d := range dirs {
				fi, err := os.Stat(d)
				if err != nil {
					return err
				}
				if fi.Mode().Perm() != InstallerDirMode {
					return fmt.Errorf("directory %s has mode %o, want 0700", d, fi.Mode().Perm())
				}
			}
			return nil
		}); err != nil {
		return err
	}
	// 3. Service configuration: the systemd drop-in pointing the
	// production service at its configuration file, staged then
	// atomically moved, then daemon-reload. The drop-in is config, not
	// a service start. It sets TONG_PANEL_CONFIG only (D-C design §3).
	dropInPath := join(o.Root, ProductionServiceDropInFile)
	dropIn := ProductionServiceDropIn(join(o.Root, PanelConfigFile))
	if err := journaled(ctx, j, "stage4-service-config", "write systemd drop-in "+ProductionServiceDropInFile,
		"remove-file "+dropInPath,
		func() error {
			if err := WriteFileStaged(dropInPath, []byte(dropIn), 0o644, nil); err != nil {
				return err
			}
			_, _, err := o.Exec.Run(ctx, "systemctl", "daemon-reload")
			return err
		},
		func() error {
			got, err := os.ReadFile(dropInPath)
			if err != nil {
				return err
			}
			if string(got) != dropIn {
				return fmt.Errorf("drop-in content mismatch")
			}
			return nil
		}); err != nil {
		return err
	}
	// 4. Panel + privileged host agent installation under the ADR-007
	// boundary: the installer creates the socket directory and its
	// permissions (done above). It does not grant the panel root or
	// unrestricted sudo. The agent daemon binary does not exist yet; the
	// socket itself is created by the daemon when it ships.
	// 5. TLS bootstrap and admin bootstrap are Stages 5 and 6.
	// Nginx front-end: the panel vhost is staged then atomically moved
	// into place. It references the EFFECTIVE panel certificate paths
	// (TP2 round 21): the operator-provided paths on a production
	// install, the installer's TLS files in lab mode — the paths are
	// known at Stage 4 from the install options, so the vhost, the
	// Stage 7 HTTPS probe and the report agree on which certificate
	// the panel serves. The step verifies by content match (read-back);
	// `nginx -t` runs at Stage 5 (stage5-nginx-validate), AFTER the
	// certificate exists — it used to run here, before Stage 5 created
	// any certificate files, so on a real fresh install it would fail
	// loading the missing certificate (round 14 ordering fix).
	vhost := PanelNginxVhost(o.Hostname, o.effectiveTLSCertPath(), o.effectiveTLSKeyPath(), PanelListenAddr)
	vhostPath := join(o.Root, NginxPanelVhostAvailable)
	if err := journaled(ctx, j, "stage4-nginx-vhost", "write nginx panel vhost "+NginxPanelVhostAvailable,
		"remove-file "+vhostPath,
		func() error {
			if err := WriteFileStaged(vhostPath, []byte(vhost), 0o644, nil); err != nil {
				return err
			}
			if err := os.MkdirAll(join(o.Root, "etc/nginx/sites-enabled"), InstallerDirMode); err != nil {
				return err
			}
			if err := os.Symlink(vhostPath, join(o.Root, NginxPanelVhostEnabled)); err != nil && !os.IsExist(err) {
				return err
			}
			return nil
		},
		func() error {
			got, err := os.ReadFile(vhostPath)
			if err != nil {
				return err
			}
			if string(got) != vhost {
				return fmt.Errorf("nginx vhost content mismatch")
			}
			return nil
		}); err != nil {
		return err
	}
	// The disk reserve is held for the whole install; record it as a
	// journaled step so rollback releases the placeholders (its inverse
	// reads the placeholder list from the step detail).
	reserveList := strings.Join(reservePaths, ",")
	if err := journaled(ctx, j, "stage4-reserve-held", "disk reserve held for the install", "release-reserve",
		func() error { return CheckReservePlaceholders(reservePaths) },
		func() error { return CheckReservePlaceholders(reservePaths) }); err != nil {
		return err
	}
	// The rollback inverse reads the placeholder paths from this step's
	// detail; record them now that the step is verified. The LATEST row
	// is the one rollback reads (a retried step has several rows).
	latest, err := j.LatestStep(ctx, "stage4-reserve-held")
	if err != nil {
		return err
	}
	if latest != nil && latest.State == StepVerified {
		return j.SetState(ctx, latest.Seq, StepVerified, reserveList)
	}
	return nil
}

// runTLS is Stage 5 (design §4.5, TP2 round 21 Comment A): the panel
// certificate, fail-closed. Three cases:
//
//   - Production with an operator-provided certificate + key
//     (--panel-tls-cert/--panel-tls-key): Stage 5 VERIFIES the pair
//     (match, valid for the panel hostname, not expired,
//     publicly-trusted — not self-signed — and the key file 0600) and
//     records the provenance in the journal + report. It writes NO
//     files: the key stays operator-held at its path, and
//     `tongctl setup` writes panel_tls_cert + panel_tls_key into
//     panel.conf from the journal's stage5-tls record (the installer
//     never writes panel.conf — TP2 round 16). The step's inverse is
//     empty: verification mutates nothing, so there is nothing to roll
//     back (the same pattern as stage4-apt-update).
//   - Lab (--lab): Stage 5 generates the temporary self-signed panel
//     certificate (90 days, panel hostname only) and writes it with
//     least-privilege modes. The install is marked lab-only in the
//     report, the preview and the journal, and the certificate must be
//     replaced before production use.
//   - Production with NO operator certificate and no --lab: Stage 5
//     fails closed. Production is the default; there is no silent
//     fallback to a self-signed certificate.
//
// ACME issuance for the panel origin is NOT built here: it is deferred
// to a future version (TP2 round 31, Comment A, comment 7407813670) —
// v1 is operator-provisioned only.
//
// Ordering fix (round 14): the nginx vhost's `nginx -t` validation
// used to run at Stage 4, before Stage 5 created any certificate
// files — on a real fresh install it would fail loading the missing
// certificate and Stage 4 would fail. The validation now runs here,
// as stage5-nginx-validate, AFTER the certificate exists in both
// modes (the operator's files already exist; the lab certificate was
// just generated). Stage 4's vhost step verifies by content match
// instead.
func runTLS(ctx context.Context, o Options, j *Journal) (TLSCertProvenance, error) {
	var prov TLSCertProvenance
	if o.PanelTLSCertPath != "" {
		// Production: verify the operator-provided pair, fail-closed.
		// The run and the verify both do the full check (mode + read +
		// verify, re-reading the files fresh), so a resume after an
		// applied-but-unverified row re-verifies a possibly rotated
		// certificate instead of trusting a stale row. The provenance
		// is re-derived after the gate passes (a verified row skipped
		// on resume never runs the closures, so it cannot supply it).
		err := journaled(ctx, j, "stage5-tls", "verify operator-provided panel certificate", "",
			func() error { _, err := verifyOperatorPair(o); return err },
			func() error { _, err := verifyOperatorPair(o); return err })
		if err != nil {
			return prov, err
		}
		p, err := verifyOperatorPair(o)
		if err != nil {
			return prov, err
		}
		prov = p
	} else if o.Lab {
		// Lab: generate the temporary self-signed certificate.
		err := journaled(ctx, j, "stage5-tls", "generate temporary self-signed panel certificate (LAB-ONLY)",
			"remove-files "+join(o.Root, TLSCertFile)+" "+join(o.Root, TLSKeyFile),
			func() error {
				certPEM, keyPEM, err := GenerateSelfSignedCert(o.Hostname, 90)
				if err != nil {
					return err
				}
				_, _, err = WriteTLSFiles(o.Root, certPEM, keyPEM)
				return err
			},
			func() error {
				if _, err := os.Stat(join(o.Root, TLSCertFile)); err != nil {
					return err
				}
				fi, err := os.Stat(join(o.Root, TLSKeyFile))
				if err != nil {
					return err
				}
				if fi.Mode().Perm() != SecretFileMode {
					return fmt.Errorf("TLS key has mode %o, want 0600", fi.Mode().Perm())
				}
				return nil
			})
		if err != nil {
			return prov, err
		}
		certPEM, err := os.ReadFile(join(o.Root, TLSCertFile))
		if err != nil {
			return prov, fmt.Errorf("read generated panel certificate: %w", err)
		}
		leaf, err := x509.ParseCertificate(mustOneCertPEM(certPEM))
		if err != nil {
			return prov, fmt.Errorf("parse generated panel certificate: %w", err)
		}
		fp := sha256.Sum256(leaf.Raw)
		prov = TLSCertProvenance{
			Mode:        "lab-self-signed",
			CertPath:    join(o.Root, TLSCertFile),
			KeyPath:     join(o.Root, TLSKeyFile),
			Fingerprint: hex.EncodeToString(fp[:]),
			Subject:     leaf.Subject.CommonName,
			Issuer:      leaf.Issuer.CommonName,
			ExpiresAt:   leaf.NotAfter,
			ChainNote:   "self-signed (lab-only) — must be replaced before production use",
		}
	} else {
		// Production with no operator certificate: fail closed. There
		// is no silent fallback to a self-signed certificate.
		return prov, fmt.Errorf("production install requires an operator-provided panel certificate (--panel-tls-cert/--panel-tls-key) or the explicit lab opt-in (--lab); refusing to install with a self-signed certificate")
	}
	// Validate the nginx vhost against the certificate that now exists
	// (operator files, or the just-generated lab certificate). This
	// used to run at Stage 4, before any certificate existed — see the
	// ordering fix above. A pure check with no persistent state, so
	// verify is nil (the same justification as stage4-apt-update) and
	// there is nothing to roll back.
	if err := journaled(ctx, j, "stage5-nginx-validate", "nginx -t (vhost + panel certificate)", "",
		func() error {
			_, stderr, err := o.Exec.Run(ctx, "nginx", "-t")
			if err != nil {
				return fmt.Errorf("nginx -t failed: %s: %w", stderr, err)
			}
			return nil
		}, nil); err != nil {
		return prov, err
	}
	// Re-assert nginx -t on EVERY Stage 5 run, not only the first.
	// The journaled step above is the record, but its verified row
	// stands after a rollback (a pure check has no inverse — there is
	// nothing to roll back) while the vhost + certificate it validated
	// are removed and recreated by the resumed run. Without this
	// re-assertion a resume would trust a validation of state that no
	// longer exists (TP3 round-14 F5): on the initial install Stage
	// 7's daemon checks are deferred, so no later probe would catch a
	// vhost/certificate combination that passes the five Stage 5
	// checks but fails nginx's config load (e.g. a certificate path
	// that breaks nginx config syntax). The risk is narrow — the vhost
	// and the lab certificate are recreated deterministically, and a
	// production pair is re-verified by the five checks on every run
	// (the provenance re-derivation above) — but the verification
	// chain must not have a hole the install's success claim rests
	// on. nginx -t is read-only and fast, so running it twice on a
	// fresh install is the price of the guarantee. This mirrors the
	// provenance re-derivation above, which re-reads the certificate
	// fresh for the same reason. If the re-assertion fails, the
	// journaled row is marked failed too, so the journal does not
	// keep claiming a validation the latest run just refuted.
	if _, stderr, err := o.Exec.Run(ctx, "nginx", "-t"); err != nil {
		if latest, lerr := j.LatestStep(ctx, "stage5-nginx-validate"); lerr == nil && latest != nil && latest.State == StepVerified {
			_ = j.SetState(ctx, latest.Seq, StepFailed, fmt.Sprintf("nginx -t failed on re-assertion: %s", stderr))
		}
		return prov, fmt.Errorf("nginx -t failed: %s: %w", stderr, err)
	}
	// Record the provenance on the stage5-tls row (the LATEST row is
	// the one setup + the report read): the journal is where `tongctl
	// setup` finds the verified certificate paths for panel.conf.
	latest, err := j.LatestStep(ctx, "stage5-tls")
	if err != nil {
		return prov, err
	}
	if latest != nil && latest.State == StepVerified {
		if err := j.SetState(ctx, latest.Seq, StepVerified, prov.String()); err != nil {
			return prov, err
		}
	}
	return prov, nil
}

// mustOneCertPEM returns the DER bytes of the first CERTIFICATE block in
// a PEM file. It is used only for the lab certificate the installer just
// generated (exactly one certificate), so a missing block is a
// programming error, not an operator error — the caller reports it.
func mustOneCertPEM(certPEM []byte) []byte {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil
	}
	return block.Bytes
}

// operatorCertRoots is the root pool VerifyOperatorCert verifies the
// operator-provided panel certificate against. A package-level
// variable (not a parameter) so tests can substitute a test pool: the
// sandbox's system pool cannot contain a test CA, and installing one
// would mutate the host's trust store. Nil (the default) means the
// system pool — production always verifies against the system pool
// (TP2 round 28, Comment B — F3). Tests that set it must reset it
// (defer) so the production default is restored.
var operatorCertRoots *x509.CertPool

// verifyOperatorPair runs the full Stage 5 verification of the
// operator-provided certificate + key and returns its provenance:
// the key file is mode 0600 (CheckOperatorKeyMode), both files parse,
// the key matches the certificate, the certificate is valid for the
// panel hostname, not expired, not self-signed, and — whether or not
// the PEM contains intermediates — its leaf verifies against the root
// pool (VerifyOperatorCert; TP2 round 28, Comment B — F3 tightening).
// Every failure is a Stage 5 failure.
func verifyOperatorPair(o Options) (TLSCertProvenance, error) {
	var prov TLSCertProvenance
	if err := CheckOperatorKeyMode(o.PanelTLSKeyPath); err != nil {
		return prov, err
	}
	certPEM, err := os.ReadFile(o.PanelTLSCertPath)
	if err != nil {
		return prov, fmt.Errorf("read operator panel certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(o.PanelTLSKeyPath)
	if err != nil {
		return prov, fmt.Errorf("read operator panel TLS key: %w", err)
	}
	p, err := VerifyOperatorCert(certPEM, keyPEM, o.Hostname, operatorCertRoots)
	if err != nil {
		return prov, err
	}
	p.CertPath = o.PanelTLSCertPath
	p.KeyPath = o.PanelTLSKeyPath
	return p, nil
}

// runBootstrap is Stage 6 (design §4.6): create the admin owner and the
// bootstrap handoff, or re-issue a fresh secret for an unactivated owner
// (TP2 round-12 F3 / round-15 D-J). Returns the bootstrap secret for the
// caller to show once to the operator.
//
// Resume wiring (D-J): the run step branches on the database state — it
// does NOT re-run BootstrapOwner on a non-empty database (that would
// refuse). A crash that created the owner but never wrote the handoff
// leaves a planned row + an unactivated owner; the resume re-runs this
// step, which re-issues a fresh secret and writes the handoff, and the
// step verifies. The journal records which path was taken (issue vs
// re-issue, hash only) so the re-issue is audited as
// auth.bootstrap_secret_reissued.
func runBootstrap(ctx context.Context, o Options, j *Journal) (string, error) {
	var secret string
	var handoff BootstrapHandoff
	var reissued bool
	err := journaled(ctx, j, "stage6-bootstrap", "create admin owner + bootstrap secret",
		// Rollback removes the bootstrap handoff and the panel database the
		// failed install created (including WAL sidecars). The journal stays.
		"remove-files "+join(o.Root, BootstrapFile)+" "+join(o.Root, PanelDBPath)+" "+join(o.Root, PanelDBPath)+"-wal "+join(o.Root, PanelDBPath)+"-shm",
		func() error {
			s, h, r, err := BootstrapAdmin(ctx, o.Root, o.AdminUser, o.TenantName, o.now())
			if err != nil {
				return err
			}
			secret = s
			handoff = h
			reissued = r
			return nil
		},
		func() error {
			// The handoff is read from disk, not from the run closure:
			// on resume after an applied-but-unverified row the run
			// closure never executes, so the closure's handoff is the
			// zero value and its expiry would always read expired.
			data, err := os.ReadFile(join(o.Root, BootstrapFile))
			if err != nil {
				return err
			}
			var filed BootstrapHandoff
			if err := json.Unmarshal(data, &filed); err != nil {
				return fmt.Errorf("bootstrap handoff unreadable: %w", err)
			}
			// A handoff whose secret has already expired is not a live
			// bootstrap: fail closed so the report never claims a live
			// secret. The operator recovers with the F3 re-issue (re-run
			// the installer, which re-issues for the unactivated owner).
			// The check only bites on resume after an applied row: a
			// fresh run issues seconds before verifying.
			if !o.now().Before(filed.ExpiresAt) {
				return fmt.Errorf("bootstrap handoff expired at %s; re-issue a fresh secret", filed.ExpiresAt.Format(time.RFC3339))
			}
			// Stage 6 chowns the DB and the handoff to the panel service
			// user (TP2 round 10, Q2/Q3): the verify step checks that
			// ownership, not the installing user's — the daemon reads
			// both as the panel user.
			uid, _, err := panelServiceUser()
			if err != nil {
				return err
			}
			if err := VerifyPanelDBFile(join(o.Root, PanelDBPath), uid); err != nil {
				return err
			}
			return verifyFileOwnedBy(join(o.Root, BootstrapFile), uid)
		})
	if err != nil {
		return secret, err
	}
	// Record which path Stage 6 took in the journal (hash only, never the
	// value): the re-issue is the audit event auth.bootstrap_secret_reissued.
	detail := "bootstrap secret issued (sha256 " + handoff.SecretSHA256 + ")"
	if reissued {
		detail = "bootstrap secret re-issued for unactivated owner (sha256 " + handoff.SecretSHA256 + "); previous secret superseded"
	}
	latest, lerr := j.LatestStep(ctx, "stage6-bootstrap")
	if lerr == nil && latest != nil && latest.State == StepVerified {
		_ = j.SetState(ctx, latest.Seq, StepVerified, detail)
	}
	return secret, err
}

// panelSetupRan reports whether `tongctl setup` has run: the panel
// config file exists (TP2 round 16, comment 7404273990). The installer
// checks existence only — it has no strict loader for panel.conf (that
// is the setup command's and the daemon's job); a malformed config still
// fails closed when the daemon starts and /readyz does not answer.
// A missing config is not an error here: it is the normal fresh-install
// state, and Stage 7 defers the daemon checks instead of failing.
func panelSetupRan(root string) bool {
	_, err := os.Stat(join(root, PanelConfigFile))
	return err == nil
}

// productionUnitInstalled reports whether the production daemon runtime
// exists: the production service unit file is installed (D-C design §5,
// second gate). The release package installs the unit; a missing unit
// file means the runtime is not installed, so there is nothing to start
// — and the installer must not substitute the dev service (starting a
// dev daemon with a production config is undefined behaviour). A missing
// unit is not an error here: Stage 7 defers the daemon half instead of
// failing.
func productionUnitInstalled(root string) bool {
	_, err := os.Stat(join(root, ProductionServiceUnitFile))
	return err == nil
}

// daemonDeferReason is why Stage 7's daemon half is deferred, or "" when
// it is not deferred (D-C design §5). Two gates, in order: setup has run
// (panel.conf exists — TP2 round 16) and the production runtime is
// installed (the production unit exists — D-C). The reason names the
// failing gate so the report tells the operator the right next step.
func daemonDeferReason(root string) string {
	if !panelSetupRan(root) {
		return "daemon start + panel HTTP + /readyz + HTTPS DEFERRED until after `tongctl setup` writes /etc/tong-panel/panel.conf (TP2 round 16) — the daemon cannot start without its config; re-run the installer after setup to verify daemon readiness"
	}
	if !productionUnitInstalled(root) {
		return "daemon start + panel HTTP + /readyz + HTTPS DEFERRED — production daemon runtime not installed (unit tong-panel.service missing; D-C open, no production daemon shipped yet) — re-running the installer before the runtime exists defers again"
	}
	return ""
}

// runHealth is Stage 7 (design §4.7): start services explicitly as part of
// Stage 7, before the health check runs, then run the checks. The install
// succeeds only when every hard check passes; deferred checks are recorded
// in the report, not passed.
//
// Sequencing (TP2 round 16, comment 7404273990; D-C design §5): the
// daemon-start + /readyz assertion is deferred until after `tongctl
// setup` has run AND the production runtime is installed. On a fresh
// install (no panel.conf) Stage 7 starts nothing, probes nothing live,
// and verifies only what it can without the daemon (panel DB diagnostic,
// file modes, agent socket); the daemon checks are recorded deferred and
// the install report names `tongctl setup` as the next step. After setup
// but before the runtime ships, Stage 7 still defers — now for the
// runtime reason — and the report says so. Once both gates hold, the
// same Stage 7 starts the production service and asserts the live
// probes — a re-run of the installer re-verifies, so the deferred half
// is completed by re-running, not by a second mechanism. Returns whether
// the daemon half was deferred.
func runHealth(ctx context.Context, o Options, j *Journal) (deferred bool, err error) {
	deferReason := daemonDeferReason(o.Root)
	if deferReason == "" {
		if err := journaled(ctx, j, "stage7-start-services", "systemctl enable --now "+ProductionServiceName+" nginx.service",
			"systemctl-disable "+ProductionServiceName,
			func() error { return StartServices(ctx, o.Exec) },
			func() error {
				// A started service answers /healthz; the full check below
				// proves it. Here, only confirm systemctl accepted the start
				// (the exec returning nil already proves that).
				return nil
			}); err != nil {
			return false, err
		}
	}
	// The TLS-key ownership check runs only in lab mode (o.Lab): there
	// the key is installer-owned. On a production install the key is
	// operator-held, so Stage 7 asserts its mode (0600) but not its
	// owner (TP2 round 21).
	report := RunHealthChecks(ctx, o.Root, o.Hostname, deferReason, o.effectiveTLSCertPath(), o.effectiveTLSKeyPath(), o.Lab)
	for _, c := range report.Checks {
		if c.Status == "fail" {
			return false, fmt.Errorf("health check %s failed: %s", c.ID, c.Detail)
		}
	}
	seq, err := j.Record(ctx, "stage7-health", "health check green", "")
	if err != nil {
		return false, err
	}
	detail := "panel HTTP + /readyz readiness + HTTPS verified; panel DB diagnostic passed; agent socket deferred; file modes verified"
	if deferReason != "" {
		detail = "panel DB diagnostic passed; file modes verified; agent socket deferred; " + deferReason
	}
	return deferReason != "", j.SetState(ctx, seq, StepVerified, detail)
}
