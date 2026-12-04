package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/parmtech/tong-panel/internal/preflight"
)

// Options configure one install run. Root is the filesystem root ("/" in
// production, a temp dir in tests). Exec runs host commands; Verify checks
// release signatures. Now is the clock (tests inject a fixed time).
type Options struct {
	Root          string
	Profile       Profile
	PackagePath   string
	ChecksumsPath string
	SignaturePath string
	KeyringPath   string
	Version       string
	Hostname      string
	AdminUser     string
	TenantName    string
	// MinDiskBytes is the minimum free disk the preflight gate requires.
	// Zero means the provisional 8 GiB profile minimum (smallest-VM
	// benchmark). Tests set it lower; production never does.
	MinDiskBytes uint64
	// PanelTLSCertPath / PanelTLSKeyPath are the operator-provided
	// panel-origin certificate + key (TP2 round 21, Comment A): PEM,
	// publicly-trusted, verified fail-closed at Stage 5. Both must be
	// supplied together, or neither. Empty on a production install
	// means Stage 5 fails closed; see Lab.
	PanelTLSCertPath string
	PanelTLSKeyPath  string
	// Lab is the explicit lab/dev opt-in (TP2 round 21, Comment A):
	// Stage 5 generates a temporary self-signed panel certificate and
	// the install is marked lab-only in the report, the preview and
	// the journal. Production is the default; a production install
	// with no operator-provided certificate fails closed at Stage 5.
	// Lab and operator-certificate inputs together are refused.
	Lab         bool
	PreviewOnly bool
	PreviewFile string
	Unattended  bool
	Resume      bool
	DevUnsigned bool
	Stdin       io.Reader
	Stdout      io.Writer
	Exec        Executor
	Verify      Verifier
	Now         func() time.Time
}

// InstallReport is written at the end of a run (success or failure). It
// lists what was verified, what was deferred (NOT VERIFIED), and the
// post-install tasks. It never claims success for a deferred part.
type InstallReport struct {
	Version     string        `json:"version"`
	Profile     Profile       `json:"profile"`
	Hostname    string        `json:"hostname"`
	Success     bool          `json:"success"`
	Stages      []StageResult `json:"stages"`
	Deferred    []string      `json:"deferred_not_verified"`
	PostInstall []string      `json:"post_install_tasks"`
	UnsignedDev bool          `json:"unsigned_dev"`
	// LabOnly is set when the install ran with --lab: the panel serves
	// a temporary self-signed certificate (TLSCert, mode
	// lab-self-signed) that must be replaced before production use.
	LabOnly bool `json:"lab_only"`
	// TLSCert is the Stage 5 certificate provenance line (operator
	// certificate fingerprint/subject/issuer/expiry/paths, or the
	// lab self-signed record). Empty when Stage 5 never ran.
	TLSCert     string `json:"tls_certificate"`
	JournalPath string `json:"journal_path"`
}

// StageResult is one stage's outcome.
type StageResult struct {
	Stage  string `json:"stage"`
	Status string `json:"status"` // pass | fail | skipped
	Detail string `json:"detail"`
}

func (o *Options) stdout() io.Writer {
	if o.Stdout != nil {
		return o.Stdout
	}
	return os.Stdout
}

func (o *Options) stdin() io.Reader {
	if o.Stdin != nil {
		return o.Stdin
	}
	return os.Stdin
}

func (o *Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// effectiveTLSCertPath / effectiveTLSKeyPath are the certificate + key
// the panel serves (TP2 round 21, Comment A): the operator-provided
// paths on a production install, the installer's TLS files in lab mode
// (where Stage 5 generates the self-signed certificate). The nginx
// vhost (Stage 4), the Stage 7 HTTPS probe, and the TLS-key file-modes
// check all use these — never the installer's paths directly — so the
// vhost, the probe and the report agree on which certificate is served.
func (o *Options) effectiveTLSCertPath() string {
	if o.PanelTLSCertPath != "" {
		return o.PanelTLSCertPath
	}
	return join(o.Root, TLSCertFile)
}

func (o *Options) effectiveTLSKeyPath() string {
	if o.PanelTLSKeyPath != "" {
		return o.PanelTLSKeyPath
	}
	return join(o.Root, TLSKeyFile)
}

func (o *Options) validate() error {
	if o.Root == "" {
		o.Root = "/"
	}
	if !ValidProfile(o.Profile) {
		return fmt.Errorf("unknown profile %q (minimal, standard, app-developer)", o.Profile)
	}
	if strings.TrimSpace(o.Version) == "" {
		return errors.New("release version is required")
	}
	if strings.TrimSpace(o.Hostname) == "" {
		return errors.New("panel hostname is required")
	}
	if strings.TrimSpace(o.PackagePath) == "" || strings.TrimSpace(o.ChecksumsPath) == "" {
		return errors.New("package and checksum file paths are required")
	}
	if o.Exec == nil {
		o.Exec = RealExecutor{}
	}
	if o.Verify == nil {
		o.Verify = GPGVVerifier{Exec: o.Exec}
	}
	if o.DevUnsigned && o.Unattended {
		return errors.New("--dev-unsigned is never allowed in unattended mode")
	}
	// Stage 5 inputs (TP2 round 21, Comment A): the operator
	// certificate and key are supplied together or not at all, and
	// never together with --lab (lab means self-signed, production
	// means operator-provided — the two are contradictory). A
	// production install with neither is not a validation error here:
	// it fails closed at Stage 5, after Stages 1–4 have run, so the
	// failure is journaled and rolled back like any other Stage 5
	// failure.
	if (o.PanelTLSCertPath == "") != (o.PanelTLSKeyPath == "") {
		return errors.New("--panel-tls-cert and --panel-tls-key must be supplied together")
	}
	if o.Lab && o.PanelTLSCertPath != "" {
		return errors.New("--lab and --panel-tls-cert/--panel-tls-key cannot be combined: lab means a self-signed certificate, production means an operator-provided one")
	}
	if o.PreviewOnly && o.Unattended {
		return errors.New("--preview-only and --unattended cannot be combined")
	}
	if o.Unattended && strings.TrimSpace(o.PreviewFile) == "" {
		return errors.New("unattended mode requires --preview-file")
	}
	if o.AdminUser == "" {
		o.AdminUser = "admin"
	}
	if o.TenantName == "" {
		o.TenantName = "Default"
	}
	return nil
}

// Install runs the 7-stage install chain (design §4). It returns the report
// and an error only when the install failed; the report is written in both
// cases. The bootstrap secret is returned separately so the caller can show
// it once to the operator — it is never written to the report, the journal
// or any log.
func Install(ctx context.Context, o Options) (report InstallReport, bootstrapSecret string, err error) {
	if verr := o.validate(); verr != nil {
		return report, "", verr
	}
	report = InstallReport{
		Version: o.Version, Profile: o.Profile, Hostname: o.Hostname,
		UnsignedDev: o.DevUnsigned, LabOnly: o.Lab, JournalPath: join(o.Root, JournalPath),
	}
	if o.Root == "/" && os.Geteuid() != 0 {
		return report, "", errors.New("tongctl install must run as root (use --preview-only for a read-only run)")
	}
	// Stage 1 — signed immutable release. No privilege is used and no file
	// is written outside a disposable staging directory before this passes.
	stage := func(name string) func(error) {
		return func(e error) {
			if e != nil {
				report.Stages = append(report.Stages, StageResult{Stage: name, Status: "fail", Detail: e.Error()})
			} else {
				report.Stages = append(report.Stages, StageResult{Stage: name, Status: "pass"})
			}
		}
	}
	_, verr := VerifyRelease(ctx, ReleaseArtifacts{
		PackagePath: o.PackagePath, ChecksumsPath: o.ChecksumsPath,
		SignaturePath: o.SignaturePath, KeyringPath: o.KeyringPath, Version: o.Version,
	}, o.Verify, o.DevUnsigned)
	finish := stage("1-verify")
	if verr != nil {
		finish(verr)
		return report, "", fmt.Errorf("stage 1 verify: %w", verr)
	}
	finish(nil)
	if o.DevUnsigned {
		fmt.Fprintln(o.stdout(), "WARNING: unsigned development install — no signature was verified. Never use on a production host.")
	}
	info, rerr := ReadPackageInfo(ctx, o.Exec, o.PackagePath)
	if rerr != nil {
		return report, "", fmt.Errorf("stage 1 package info: %w", rerr)
	}
	if info.Version != o.Version {
		return report, "", fmt.Errorf("stage 1: .deb control Version %s does not match requested version %s", info.Version, o.Version)
	}
	// Stage 2 — preflight (read-only, non-destructive).
	snapshot, serr := DetectSnapshotForRoot(o.Root)
	if serr != nil {
		f := stage("2-preflight")
		f(serr)
		return report, "", fmt.Errorf("stage 2 preflight snapshot: %w", serr)
	}
	osID, osVersion := snapshotOS(snapshot)
	minDisk := o.MinDiskBytes
	if minDisk == 0 {
		minDisk = 8 << 30 // provisional 8 GiB (smallest-VM benchmark)
	}
	req := PreflightRequirements{
		MinimumFreeDiskBytes: minDisk,
		MinimumRAMBytes:      1 << 30,                 // provisional 1 GiB
		RequiredTCPPorts:     []uint16{80, 443, 8090}, // panel port (self-audit S5): occupied 8090 is a Stage 2 refusal, not a Stage 7 surprise
		Hostname:             o.Hostname,
		MailProfile:          o.Profile == ProfileStandard,
		ProfileDataBytes:     ProfileDataBytes(o.Profile),
	}
	preport := EvaluatePreflight(snapshot, req)
	if exists, why := ExistingPanel(o.Root); exists && !o.Resume {
		f := stage("2-preflight")
		err := fmt.Errorf("existing panel state: %s", why)
		f(err)
		return report, "", fmt.Errorf("stage 2 preflight: %w", err)
	}
	if DpkgLocked(o.Root) {
		f := stage("2-preflight")
		err := errors.New("dpkg/apt is locked by another process")
		f(err)
		return report, "", fmt.Errorf("stage 2 preflight: %w", err)
	}
	// Disk reserve (design §6): package payloads + profile data + 1 GiB
	// headroom, one placeholder per filesystem the install writes to.
	pkgStat, statErr := os.Stat(o.PackagePath)
	if statErr != nil {
		f := stage("2-preflight")
		f(statErr)
		return report, "", fmt.Errorf("stage 2 preflight: %w", statErr)
	}
	targets := ComputeReserve(uint64(pkgStat.Size()), req.ProfileDataBytes)
	reservePaths, rerr := ReserveDisk(o.Root, targets)
	if rerr != nil {
		f := stage("2-preflight")
		f(rerr)
		return report, "", fmt.Errorf("stage 2 preflight reserve: %w", rerr)
	}
	preport.Reserved = targets
	reportHash, werr := WritePreflightReport(o.Root, preport)
	if werr != nil {
		ReleaseReserve(reservePaths)
		f := stage("2-preflight")
		f(werr)
		return report, "", fmt.Errorf("stage 2 preflight report: %w", werr)
	}
	for _, c := range preport.Checks {
		if c.Status == "fail" {
			ReleaseReserve(reservePaths)
			f := stage("2-preflight")
			err := fmt.Errorf("preflight check %s failed: %s", c.ID, c.Detail)
			f(err)
			return report, "", fmt.Errorf("stage 2 preflight: %w", err)
		}
	}
	stage("2-preflight")(nil)
	// Stage 3 — preview + explicit consent. The journal opens here.
	packages, perr := ProfilePackages(o.Profile, osID, osVersion)
	if perr != nil {
		ReleaseReserve(reservePaths)
		f := stage("3-preview")
		f(perr)
		return report, "", fmt.Errorf("stage 3 preview: %w", perr)
	}
	diskBytes := uint64(pkgStat.Size()) + req.ProfileDataBytes + (1 << 30)
	preview := BuildPreview(o.Version, o.Profile, o.Hostname, packages, diskBytes, o.DevUnsigned, o.Lab, o.effectiveTLSCertPath(), o.effectiveTLSKeyPath())
	previewPath := o.PreviewFile
	if previewPath == "" {
		previewPath = "tong-panel-preview.json"
	}
	previewHash, werr := WritePreview(previewPath, preview)
	if werr != nil {
		ReleaseReserve(reservePaths)
		f := stage("3-preview")
		f(werr)
		return report, "", fmt.Errorf("stage 3 preview: %w", werr)
	}
	journalPath := join(o.Root, JournalPath)
	// F3 (TP2 round 33, Comment C): on --resume, a missing journal is an
	// explicit "cannot resume" failure at Stage 3 — never a silent fresh
	// install. OpenJournal creates a missing journal, so the check must
	// happen here, before the open.
	if o.Resume {
		if _, err := os.Stat(journalPath); err != nil {
			ReleaseReserve(reservePaths)
			f := stage("3-preview")
			rerr := fmt.Errorf("cannot resume: no install journal at %s — the interrupted install's journal is missing (run without --resume for a fresh install): %w", journalPath, err)
			f(rerr)
			return report, "", fmt.Errorf("stage 3 journal: %w", rerr)
		}
	}
	// F2: the journal records the package version at open and fails closed
	// on a mismatch (see journal.go checkAndRecordVersion).
	journal, jerr := OpenJournal(ctx, journalPath, o.Version)
	if jerr != nil {
		ReleaseReserve(reservePaths)
		f := stage("3-preview")
		// On a resume, an unreadable journal (corrupt, or a version
		// mismatch) is an explicit "cannot resume" failure (F2/F3) — never
		// a silent fresh install. The version-mismatch error already says
		// "cannot resume"; a raw open failure (e.g. a corrupt file) is
		// wrapped into the same shape here. On a fresh run the journal
		// cannot pre-exist (Stage 2 refuses existing state), so a failure
		// there is a filesystem error, not a resume failure, and keeps its
		// own wording.
		if o.Resume && !strings.Contains(jerr.Error(), "cannot resume") {
			jerr = fmt.Errorf("cannot resume: install journal unreadable: %w", jerr)
		}
		f(jerr)
		return report, "", fmt.Errorf("stage 3 journal: %w", jerr)
	}
	defer journal.Close()
	seq, rerr := journal.Record(ctx, "stage3-preview", "preview + preflight report + consent", "")
	if rerr != nil {
		ReleaseReserve(reservePaths)
		f := stage("3-preview")
		f(rerr)
		return report, "", fmt.Errorf("stage 3 journal: %w", rerr)
	}
	if err := journal.SetState(ctx, seq, StepVerified, "preflight report sha256 "+reportHash+"; preview sha256 "+previewHash); err != nil {
		ReleaseReserve(reservePaths)
		f := stage("3-preview")
		f(err)
		return report, "", fmt.Errorf("stage 3 journal: %w", err)
	}
	if o.PreviewOnly {
		// Stages 1–3 only; exits before any mutation. The disk reserve
		// is released here too: every other exit path after ReserveDisk
		// releases it, and a preview run must leave nothing behind
		// (self-audit S6 — the old code leaked the placeholders).
		ReleaseReserve(reservePaths)
		stage("3-preview")(nil)
		report.Success = true
		report.PostInstall = []string{"preview written to " + previewPath + " (sha256 " + previewHash + ")"}
		return report, "", nil
	}
	if o.Unattended {
		if err := CheckUnattendedPreview(o.PreviewFile, previewHash); err != nil {
			ReleaseReserve(reservePaths)
			f := stage("3-preview")
			f(err)
			return report, "", fmt.Errorf("stage 3 consent: %w", err)
		}
	} else {
		if err := RequestConsent(ctx, o.stdin(), o.Version); err != nil {
			ReleaseReserve(reservePaths)
			f := stage("3-preview")
			f(err)
			return report, "", fmt.Errorf("stage 3 consent: %w", err)
		}
	}
	consentKind := "interactive"
	if o.Unattended {
		consentKind = "unattended"
	}
	consentSeq, rerr := journal.Record(ctx, "stage3-consent", "operator consent ("+consentKind+")", "")
	if rerr != nil {
		ReleaseReserve(reservePaths)
		f := stage("3-preview")
		f(rerr)
		return report, "", fmt.Errorf("stage 3 journal: %w", rerr)
	}
	if err := journal.SetState(ctx, consentSeq, StepVerified, "version "+o.Version+"; preview sha256 "+previewHash); err != nil {
		ReleaseReserve(reservePaths)
		f := stage("3-preview")
		f(err)
		return report, "", fmt.Errorf("stage 3 journal: %w", err)
	}
	stage("3-preview")(nil)
	// Stage 4 — journaled mutations, each staged then verified.
	// Resume (--resume): runMutations skips steps the journal already has
	// verified, so an interrupted install continues after the last verified
	// step (design §5.3).
	if err := runMutations(ctx, o, journal, info, packages, reservePaths); err != nil {
		stage("4-mutations")(err)
		report.Deferred = deferredItems(o.Lab)
		if rerr := Rollback(ctx, journal, o.Exec); rerr != nil {
			return report, "", fmt.Errorf("stage 4 mutations failed: %v; rollback incomplete: %w", err, rerr)
		}
		ReleaseReserve(reservePaths)
		return report, "", fmt.Errorf("stage 4 mutations: %w (rolled back)", err)
	}
	stage("4-mutations")(nil)
	// Stage 5 — TLS bootstrap.
	prov, terr := runTLS(ctx, o, journal)
	if terr != nil {
		stage("5-tls")(terr)
		report.Deferred = deferredItems(o.Lab)
		if rerr := Rollback(ctx, journal, o.Exec); rerr != nil {
			return report, "", fmt.Errorf("stage 5 TLS failed: %v; rollback incomplete: %w", terr, rerr)
		}
		ReleaseReserve(reservePaths)
		return report, "", fmt.Errorf("stage 5 TLS: %w (rolled back)", terr)
	}
	report.TLSCert = prov.String()
	stage("5-tls")(nil)
	// Stage 6 — admin bootstrap + MFA.
	secret, berr := runBootstrap(ctx, o, journal)
	if berr != nil {
		stage("6-bootstrap")(berr)
		report.Deferred = deferredItems(o.Lab)
		if rerr := Rollback(ctx, journal, o.Exec); rerr != nil {
			return report, "", fmt.Errorf("stage 6 bootstrap failed: %v; rollback incomplete: %w", berr, rerr)
		}
		ReleaseReserve(reservePaths)
		return report, "", fmt.Errorf("stage 6 bootstrap: %w (rolled back)", berr)
	}
	bootstrapSecret = secret
	stage("6-bootstrap")(nil)
	// Stage 7 — health check, then "installed". Services are started
	// explicitly by the installer as part of Stage 7, before the health
	// check runs (design §4.4) — never by maintainer scripts — but only
	// after `tongctl setup` has run AND the production daemon runtime is
	// installed: the daemon cannot start without its config file, and
	// there is nothing to start without the production unit (D-C design
	// §5). On a fresh install Stage 7 verifies what it can without the
	// daemon and defers the daemon start + /readyz assertion (TP2 round
	// 16). A deferred Stage 7 is still a successful install: the report
	// names the next step (setup, then the production runtime), and
	// re-running the installer once both gates hold verifies daemon
	// readiness.
	stage7Deferred, herr := runHealth(ctx, o, journal)
	if herr != nil {
		stage("7-health")(herr)
		report.Deferred = deferredItems(o.Lab)
		if rerr := Rollback(ctx, journal, o.Exec); rerr != nil {
			return report, "", fmt.Errorf("stage 7 health failed: %v; rollback incomplete: %w", herr, rerr)
		}
		ReleaseReserve(reservePaths)
		return report, "", fmt.Errorf("stage 7 health: %w (rolled back)", herr)
	}
	stage("7-health")(nil)
	if stage7Deferred {
		report.Stages[len(report.Stages)-1].Detail = "daemon start + /readyz deferred (setup or production runtime not yet in place) — see post-install tasks"
	}
	ReleaseReserve(reservePaths)
	complete, cerr := journal.Complete(ctx)
	if cerr != nil || !complete {
		return report, "", fmt.Errorf("stage 7: journal is not complete (every step must be verified)")
	}
	report.Success = true
	report.Deferred = deferredItems(o.Lab)
	report.PostInstall = postInstallTasks(o)
	return report, bootstrapSecret, nil
}

// snapshotOS extracts the OS id/version from a snapshot's os-release text.
func snapshotOS(s preflight.Snapshot) (string, string) {
	id, version, err := preflight.ParseOSRelease(s.OSRelease)
	if err != nil {
		return "", ""
	}
	return id, version
}

// deferredItems lists what this build does NOT verify. The install report
// states these plainly; they are not passes. The TLS line is mode-aware:
// a production install serves the operator-provided certificate (no ACME
// client for the panel origin — deferred to a future version, TP2 round 31,
// Comment A), while a lab install serves a temporary self-signed one.
func deferredItems(lab bool) []string {
	tlsLine := "ACME certificate issuance for the panel origin — no issuance client exists in the branch (deferred to a future version, TP2 round 31, Comment A); the panel serves the operator-provided certificate, verified fail-closed at Stage 5"
	if lab {
		tlsLine = "ACME certificate issuance for the panel origin — no issuance client exists in the branch (deferred to a future version, TP2 round 31, Comment A); the panel certificate is the temporary self-signed lab-only one, which must be replaced before production use (replace it with `tongctl replace-panel-cert`, TP2 round 27, Comment B — see design §4.5)"
	}
	return []string{
		tlsLine,
		"Privileged host-agent daemon — internal/agent is a library; no daemon binary serves the agent socket yet",
		"First-login bootstrap-secret flow — TP6's auth surface (branch tong-panel/adr-accepted-auth-agent) consumes the bootstrap handoff file",
		"Daemon start + /readyz readiness — deferred until after `tongctl setup` writes /etc/tong-panel/panel.conf (TP2 round 16, comment 7404273990) AND the production daemon runtime is installed (D-C open: no production daemon shipped yet, unit tong-panel.service missing); Stage 7 verifies everything it can without the daemon, and re-running the installer once both gates hold asserts daemon readiness",
		"Production /metrics — disabled in the production path until a production-metrics design is decided + reviewed (TP2 round 10, Q5); the current mechanism is a dev bearer token and the production daemon must not accept one on any endpoint",
	}
}

// postInstallTasks lists what the operator must do after a successful install.
func postInstallTasks(o Options) []string {
	tasks := []string{
		"Run `tongctl setup` as root on the host to write /etc/tong-panel/panel.conf + auth-secrets (it prints the three secrets once — record them offline), then re-run the installer to verify daemon readiness (/readyz) — the re-run asserts it once the production daemon runtime exists (D-C, see deferred items); re-running before the runtime ships defers again",
		"Log in with the bootstrap secret (shown once above), set a strong admin password and enroll MFA before using the panel for anything beyond setup",
	}
	if o.Lab {
		// Lab-only: the self-signed certificate must be replaced before
		// production use. The replacement path is an open question for
		// TP2 (design §4.5): a re-run with --panel-tls-cert/--panel-tls-key
		// does not re-execute the verified Stage 5 step, and uninstall +
		// reinstall is not clean over an existing activated owner.
		tasks = append(tasks, "LAB-ONLY install: replace the temporary self-signed panel certificate with an operator-provided certificate before production use (via `tongctl replace-panel-cert`, TP2 round 27, Comment B — see design §4.5; do not serve production traffic on this certificate)")
	} else {
		tasks = append(tasks, "The panel serves the operator-provided certificate recorded in the install report; renew it through the operator's process before it expires, and re-run the installer after any renewal so Stage 7 re-verifies the HTTPS probe against the new certificate")
	}
	tasks = append(tasks,
		"Verify the bootstrap secret is destroyed after first use or expiry ("+BootstrapLifetime.String()+" — the clock keeps running through setup; if it expires first, re-run the installer as root for a fresh secret, TP2 round-12 F3)",
	)
	// `tongctl setup` writes panel_tls_cert + panel_tls_key into
	// panel.conf (TP2 round 16 — the config author; the installer
	// verifies the certificate at Stage 5 and records the verified
	// paths in the journal + report but never writes panel.conf).
	// Setup must write the Stage 5-verified paths; if the operator
	// supplies different paths to setup, setup must verify them with
	// the same five checks (TP2 round 21) or refuse.
	tasks = append(tasks, "When `tongctl setup` writes panel.conf, it must write panel_tls_cert + panel_tls_key with the Stage 5-verified certificate paths from the install journal (stage5-tls) — never unverified paths")
	return tasks
}
