package installer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testRoot creates an install root on the home filesystem (not /tmp): the
// disk reserve allocates ~1.5 GiB with fallocate, and /tmp here is a 512M
// tmpfs. The directory is removed when the test ends.
func testRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp(".", "installer-test-*")
	if err != nil {
		t.Fatalf("testRoot: %v", err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abs) })
	// The preflight snapshot reads os-release from under the root.
	osRelease := "NAME=\"Ubuntu\"\nVERSION_ID=\"24.04\"\nID=ubuntu\nVERSION_CODENAME=noble\n"
	if err := os.MkdirAll(filepath.Join(abs, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "etc/os-release"), []byte(osRelease), 0o644); err != nil {
		t.Fatal(err)
	}
	// The .deb postinst creates the panel data tree (TP2 round 10, Q3)
	// and the config directory (TP2 round 16): tests simulate a host
	// where the package is installed, so both exist. A root WITHOUT
	// either is the missing-tree / missing-config-dir test below.
	if err := os.MkdirAll(filepath.Join(abs, PanelDataTree), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(abs, PanelConfigDir), 0o700); err != nil {
		t.Fatal(err)
	}
	return abs
}

// writePanelConfig simulates `tongctl setup` having run (TP2 round 16):
// the panel config file exists, so Stage 7 takes the daemon path. The
// installer only stats the file — its content is the setup command's
// business — so a minimal strict key=value body is enough.
func writePanelConfig(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, PanelConfigFile),
		[]byte("public_origin = https://panel.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeProductionUnit simulates the release package having installed the
// production service unit (D-C design §5, second gate): the unit file
// exists, so Stage 7's daemon half is attempted. The installer only stats
// the file — its content is the release package's business — so a minimal
// body is enough. A root WITHOUT it is the runtime-missing state: Stage 7
// defers the daemon half instead of failing.
func writeProductionUnit(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ProductionServiceUnitFile),
		[]byte("[Unit]\nDescription=Tong Panel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testRootWithoutConfigDir is testRoot minus /etc/tong-panel: a host where
// the .deb postinst never created the config directory. Stage 4 must fail
// closed on it (the package-install verification, TP2 round 33 — F4),
// and the failed run must not create the directory.
func testRootWithoutConfigDir(t *testing.T) string {
	t.Helper()
	root := testRoot(t)
	if err := os.RemoveAll(filepath.Join(root, PanelConfigDir)); err != nil {
		t.Fatal(err)
	}
	return root
}

// testRootWithoutTree is testRoot minus the panel data tree: a host where
// the .deb postinst never ran (or the package is broken). Since TP2 round
// 33 (F4) the tree checks moved from Stage 2 to the stage4-package-install
// verification — and the installer's own steps (the Stage 2 reserve, the
// Stage 3 journal open) create the tree before then — so a run on this
// root succeeds and creates the tree (see
// TestInstallFailsWhenPanelTreeMissing). It also lacks the config
// directory, so a test that needs only the tree missing must create the
// config directory itself.
func testRootWithoutTree(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp(".", "installer-test-*")
	if err != nil {
		t.Fatalf("testRootWithoutTree: %v", err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abs) })
	osRelease := "NAME=\"Ubuntu\"\nVERSION_ID=\"24.04\"\nID=ubuntu\nVERSION_CODENAME=noble\n"
	if err := os.MkdirAll(filepath.Join(abs, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "etc/os-release"), []byte(osRelease), 0o644); err != nil {
		t.Fatal(err)
	}
	return abs
}

func testInstallOptions(t *testing.T, root string, exec *fakeExec, stdin string) Options {
	t.Helper()
	dir := t.TempDir()
	pkg, checksums, sig, keyring := writeReleaseFiles(t, dir)
	return Options{
		Root:          root,
		Profile:       ProfileMinimal,
		PackagePath:   pkg,
		ChecksumsPath: checksums,
		SignaturePath: sig,
		KeyringPath:   keyring,
		Version:       "0.1.0",
		Hostname:      "localhost",
		AdminUser:     "admin",
		TenantName:    "Default",
		// This sandbox's root filesystem has ~7.4 GiB free, below the
		// provisional 8 GiB profile minimum; the gate is correct to refuse
		// at 8 GiB, so tests run with a 1 GiB floor.
		MinDiskBytes: 1 << 30,
		Stdin:        strings.NewReader(stdin),
		Exec:         exec,
		Verify:       fakeVerifier{},
	}
}

func scriptInstallCommands(t *testing.T, exec *fakeExec, pkg string) {
	t.Helper()
	exec.script("dpkg-deb", []string{"--field", pkg, "Package"}, "tong-panel-dev\n", "", nil)
	exec.script("dpkg-deb", []string{"--field", pkg, "Version"}, "0.1.0\n", "", nil)
	exec.script("apt-get", []string{"update"}, "", "", nil)
	exec.script("apt-get", []string{"install", "-y", "--no-install-recommends", "nginx", "php8.3-fpm"}, "", "", nil)
	// VerifyAptPackages (stage4-apt-packages verify-effects): each
	// previewed package must report "install ok installed".
	exec.script("dpkg-query", []string{"-W", "-f=${Status}", "nginx"}, "install ok installed", "", nil)
	exec.script("dpkg-query", []string{"-W", "-f=${Status}", "php8.3-fpm"}, "install ok installed", "", nil)
	exec.script("dpkg", []string{"--install", pkg}, "", "", nil)
	exec.script("dpkg-query", []string{"-W", "-f=${Status} ${Version}", "tong-panel-dev"}, "install ok installed 0.1.0", "", nil)
	exec.script("systemctl", []string{"daemon-reload"}, "", "", nil)
	exec.script("nginx", []string{"-t"}, "syntax is ok", "", nil)
	exec.script("systemctl", []string{"enable", "--now", "tong-panel.service"}, "", "", nil)
	exec.script("systemctl", []string{"enable", "--now", "nginx.service"}, "", "", nil)
	// Rollback commands (only used when a stage fails).
	exec.script("dpkg", []string{"--remove", "tong-panel-dev"}, "", "", nil)
	exec.script("systemctl", []string{"disable", "--now", "tong-panel.service"}, "", "", nil)
}

func TestInstallPreviewOnly(t *testing.T) {
	ctx := context.Background()
	root := testRoot(t)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "")
	opts.PreviewOnly = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, secret, err := Install(ctx, opts)
	if err != nil {
		t.Fatalf("Install --preview-only: %v", err)
	}
	if secret != "" {
		t.Fatalf("preview-only must not generate a bootstrap secret")
	}
	if !report.Success {
		t.Fatalf("preview-only report must succeed: %+v", report)
	}
	if len(report.Stages) != 3 {
		t.Fatalf("preview-only must run exactly stages 1-3, got %+v", report.Stages)
	}
	// No mutation happened: no panel DB, no TLS files, no drop-in.
	for _, p := range []string{PanelDBPath, TLSCertFile, TLSKeyFile, ProductionServiceDropInFile} {
		if _, err := os.Stat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("preview-only must not create %s", p)
		}
	}
	// The journal exists (opened at Stage 3) with the preview step verified.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal after preview-only: %v", err)
	}
	defer j.Close()
	steps, err := j.Steps(ctx)
	if err != nil || len(steps) < 1 || steps[0].StepID != "stage3-preview" || steps[0].State != StepVerified {
		t.Fatalf("journal after preview-only: %+v err=%v", steps, err)
	}
	// The disk reserve is released on the preview-only return (self-audit
	// S6): a preview run must leave no placeholders behind.
	for _, p := range []string{
		filepath.Join(root, "usr", ".tong-panel-install-reserve"),
		filepath.Join(root, "var/lib/tong-panel", ".tong-panel-install-reserve"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("preview-only must release the disk reserve: %s still exists", p)
		}
	}
}

func TestInstallFailsWhenPanelTreeMissing(t *testing.T) {
	// TP2 round 33, Comment C — F4: the tree checks moved from Stage 2
	// to the stage4-package-install verification, so a host without the
	// data tree is no longer refused before Stage 4 can install the
	// package. The data tree is created by the installer's own steps
	// (the Stage 2 disk reserve + the Stage 3 journal open) before the
	// Stage 4 verification runs, so a missing tree no longer fails the
	// install: the full lab run below succeeds (Stage 7 defers — no
	// panel.conf) and the tree exists afterwards. The config directory
	// is the check that still has teeth (nothing before Stage 4 creates
	// /etc/tong-panel/ — see TestInstallFailsWhenPanelConfigDirMissing).
	ctx := context.Background()
	root := testRootWithoutTree(t)
	// The config directory exists (as on a host whose postinst created
	// it); only the data tree is missing.
	if err := os.MkdirAll(filepath.Join(root, PanelConfigDir), 0o700); err != nil {
		t.Fatal(err)
	}
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, secret, err := Install(ctx, opts)
	if err != nil {
		t.Fatalf("install without the panel data tree must succeed once the checks move to Stage 4: %v", err)
	}
	if !report.Success {
		t.Fatalf("install without the panel data tree must report success: %+v", report)
	}
	if len(secret) != 64 {
		t.Fatalf("install without the panel data tree must still issue a bootstrap secret")
	}
	if _, err := os.Stat(filepath.Join(root, PanelDataTree)); err != nil {
		t.Fatalf("the install must have created the data tree: %v", err)
	}
	// The Stage 4 verification recorded the tree check passing: the
	// package-install row is verified.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	pkg, _ := j.LatestStep(ctx, "stage4-package-install")
	if pkg == nil || pkg.State != StepVerified {
		t.Fatalf("stage4-package-install must be verified: %+v", pkg)
	}
}

func TestInstallFailsWhenPanelConfigDirMissing(t *testing.T) {
	// TP2 round 16: the .deb owns /etc/tong-panel. A host without it is
	// a packaging failure — the install fails closed with a named error
	// instead of creating the directory silently. TP2 round 33, Comment C
	// — F4: the check moved from Stage 2 to the stage4-package-install
	// verification, so the failure now surfaces at Stage 4 (after the
	// package install) rather than at Stage 2 — and nothing before Stage
	// 4 creates /etc/tong-panel/, so the check still proves the postinst
	// did not create it.
	ctx := context.Background()
	root := testRootWithoutConfigDir(t)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	_, _, err := Install(ctx, opts)
	if err == nil {
		t.Fatalf("install without the panel config directory must fail")
	}
	if !strings.Contains(err.Error(), "panel config directory missing") {
		t.Fatalf("missing-config-dir error must name the directory: %v", err)
	}
	if !strings.Contains(err.Error(), "stage 4") {
		t.Fatalf("missing-config-dir error must surface at Stage 4: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, PanelConfigDir)); !os.IsNotExist(err) {
		t.Fatalf("the failed run must not have created the config directory")
	}
	// The package-install row is rolled back (its verify marked it failed,
	// then the rollback marked it rolled_back after the remove-package
	// inverse) — so a resume would re-run it rather than skip it.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	pkg, _ := j.LatestStep(ctx, "stage4-package-install")
	if pkg == nil || pkg.State != StepRolledBack {
		t.Fatalf("stage4-package-install must be rolled_back after the missing-config-dir verify + rollback: %+v", pkg)
	}
}

func TestInstallDefersDaemonChecksUntilSetup(t *testing.T) {
	// TP2 round 16: on a fresh install (no panel.conf — `tongctl setup`
	// has not run) Stage 7 starts nothing, probes nothing live, and
	// verifies only what it can without the daemon. The install succeeds
	// and the report names `tongctl setup` as the next step. After setup
	// (panel.conf written) a re-run takes the daemon path and asserts
	// the live probes — proving the re-run re-verifies the deferred half.
	ctx := context.Background()
	root := testRoot(t)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	// Sandbox install with no operator certificate: lab mode
	// (self-signed). Production without a certificate fails closed
	// at Stage 5 (TP2 round 21), so these tests run as --lab.
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, secret, err := Install(ctx, opts)
	if err != nil {
		t.Fatalf("fresh install without panel.conf must succeed (daemon checks deferred): %v", err)
	}
	if len(secret) != 64 {
		t.Fatalf("deferred install must still issue a bootstrap secret")
	}
	if !report.Success {
		t.Fatalf("deferred install report must succeed: %+v", report)
	}
	// The daemon was never started: no systemctl enable --now ran.
	if exec.called("systemctl", "enable", "--now", "tong-panel.service") {
		t.Fatalf("Stage 7 must not start the panel service before setup")
	}
	// The report names the deferral and the next step.
	found := false
	for _, d := range report.Deferred {
		if strings.Contains(d, "tongctl setup") {
			found = true
		}
	}
	if !found {
		t.Fatalf("report must list the daemon deferral naming tongctl setup: %v", report.Deferred)
	}
	found = false
	for _, p := range report.PostInstall {
		if strings.Contains(p, "tongctl setup") {
			found = true
		}
	}
	if !found {
		t.Fatalf("report must name tongctl setup as the next step: %v", report.PostInstall)
	}
	last := report.Stages[len(report.Stages)-1]
	if last.Stage != "7-health" || !strings.Contains(last.Detail, "deferred") {
		t.Fatalf("7-health stage must record the deferral: %+v", last)
	}
	// The journal records stage7-health verified with the deferral in
	// its detail, and no stage7-start-services row exists (nothing was
	// started to record). The journal detail names the setup reason;
	// the report stage detail is the generic pointer to the tasks.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	health, _ := j.LatestStep(ctx, "stage7-health")
	if health == nil || health.State != StepVerified || !strings.Contains(health.Detail, "DEFERRED") {
		t.Fatalf("stage7-health must be verified with a DEFERRED detail: %+v", health)
	}
	if !strings.Contains(health.Detail, "tongctl setup") {
		t.Fatalf("journal stage7-health detail must name the setup reason: %+v", health)
	}
	if start, _ := j.LatestStep(ctx, "stage7-start-services"); start != nil {
		t.Fatalf("no stage7-start-services row must exist before setup: %+v", start)
	}
	// Setup runs: write panel.conf + the production unit, then re-run
	// with --resume. Stage 7 now takes the daemon path (services start,
	// live probes run) and fails because no panel is actually listening
	// — the re-run re-verifies the deferred half instead of trusting
	// the first run.
	writePanelConfig(t, root)
	writeProductionUnit(t, root)
	opts2 := opts
	opts2.Stdin = strings.NewReader("install tong-panel 0.1.0\n")
	opts2.Resume = true
	if _, _, err := Install(ctx, opts2); err == nil {
		t.Fatalf("re-run after setup must fail at Stage 7 with no live panel")
	}
	if !exec.called("systemctl", "enable", "--now", "tong-panel.service") {
		t.Fatalf("re-run after setup must start the panel service")
	}
	// Rollback undid the start step (its inverse is systemctl-disable);
	// stage7-health has no inverse, so its run-1 verified row stands —
	// the re-run's failure is in the error above and the start call.
	start2, _ := j.LatestStep(ctx, "stage7-start-services")
	if start2 == nil || start2.State != StepRolledBack {
		t.Fatalf("stage7-start-services must be rolled_back after the failed re-run: %+v", start2)
	}
}

func TestInstallDefersDaemonWhenRuntimeMissing(t *testing.T) {
	// D-C design §5, second gate: setup has run (panel.conf exists)
	// but the production runtime is not installed (no unit file — D-C
	// still open, no production daemon shipped yet). Stage 7 must defer
	// the daemon half for the RUNTIME reason — not the setup reason —
	// and the install must succeed without starting anything. The
	// installer must not substitute the dev service.
	ctx := context.Background()
	root := testRoot(t)
	writePanelConfig(t, root)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	// Sandbox install with no operator certificate: lab mode
	// (self-signed). Production without a certificate fails closed
	// at Stage 5 (TP2 round 21), so these tests run as --lab.
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, secret, err := Install(ctx, opts)
	if err != nil {
		t.Fatalf("install with setup run but no production runtime must succeed (daemon half deferred): %v", err)
	}
	if len(secret) != 64 {
		t.Fatalf("deferred install must still issue a bootstrap secret")
	}
	if !report.Success {
		t.Fatalf("deferred install report must succeed: %+v", report)
	}
	if exec.called("systemctl", "enable", "--now", "tong-panel.service") {
		t.Fatalf("Stage 7 must not start the production service when its unit is not installed")
	}
	if exec.called("systemctl", "enable", "--now", "tong-panel-dev.service") {
		t.Fatalf("Stage 7 must never start the dev service as a substitute")
	}
	// The deferral reason names the runtime (D-C), not setup.
	found := false
	for _, d := range report.Deferred {
		if strings.Contains(d, "production daemon runtime") {
			found = true
		}
	}
	if !found {
		t.Fatalf("report must list the production-runtime deferral: %v", report.Deferred)
	}
	last := report.Stages[len(report.Stages)-1]
	if last.Stage != "7-health" || !strings.Contains(last.Detail, "deferred") {
		t.Fatalf("7-health stage must record the deferral: %+v", last)
	}
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	health, _ := j.LatestStep(ctx, "stage7-health")
	if health == nil || health.State != StepVerified || !strings.Contains(health.Detail, "DEFERRED") {
		t.Fatalf("stage7-health must be verified with a DEFERRED detail: %+v", health)
	}
	// The journal detail names the runtime reason (the report stage
	// detail is the generic pointer to the post-install tasks).
	if !strings.Contains(health.Detail, "production daemon runtime not installed") {
		t.Fatalf("journal stage7-health detail must name the runtime reason: %+v", health)
	}
	if start, _ := j.LatestStep(ctx, "stage7-start-services"); start != nil {
		t.Fatalf("no stage7-start-services row must exist when the runtime is missing: %+v", start)
	}
}

func TestStartServicesSurfacesStartupLog(t *testing.T) {
	// TP2 round 10, Q10: when the daemon fails to start, the install
	// report must surface the daemon's startup log, not just "service
	// failed". StartServices runs journalctl for the failing service
	// and includes its output in the error.
	ctx := context.Background()
	exec := newFakeExec()
	exec.script("systemctl", []string{"daemon-reload"}, "", "", nil)
	exec.script("systemctl", []string{"enable", "--now", "tong-panel.service"}, "", "Failed to start", errFake)
	exec.script("journalctl", []string{"-u", "tong-panel.service", "--no-pager", "-n", "50"}, "tongd: config file not found: /etc/tong-panel/panel.conf\n", "", nil)
	if err := StartServices(ctx, exec); err == nil {
		t.Fatalf("StartServices must fail when enable --now fails")
	} else if !strings.Contains(err.Error(), "config file not found") {
		t.Fatalf("StartServices error must carry the startup log: %v", err)
	}
	// When journalctl itself fails, the start failure is still reported
	// (with the log noted unavailable), not hidden behind a second error.
	exec2 := newFakeExec()
	exec2.script("systemctl", []string{"daemon-reload"}, "", "", nil)
	exec2.script("systemctl", []string{"enable", "--now", "tong-panel.service"}, "", "Failed to start", errFake)
	exec2.script("journalctl", []string{"-u", "tong-panel.service", "--no-pager", "-n", "50"}, "", "", errFake)
	if err := StartServices(ctx, exec2); err == nil {
		t.Fatalf("StartServices must fail when enable --now fails")
	} else if !strings.Contains(err.Error(), "startup log unavailable") {
		t.Fatalf("StartServices error must note the unavailable log: %v", err)
	}
}

func TestJournaledReverifiesAppliedStep(t *testing.T) {
	// Self-audit S3a: a step whose mutation ran but whose verification
	// never ran (crash between applied and verified) must be RE-VERIFIED,
	// not re-applied — re-running the mutation would be wrong for
	// non-idempotent steps (Stage 6 bootstrap fails on a non-empty DB).
	ctx := context.Background()
	j, err := OpenJournal(ctx, filepath.Join(t.TempDir(), "journal.sqlite"), "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	seq, _ := j.Record(ctx, "s1", "do a thing", "remove-file /tmp/x")
	if err := j.SetState(ctx, seq, StepApplied, ""); err != nil {
		t.Fatal(err)
	}
	ran, verified := false, false
	if err := journaled(ctx, j, "s1", "do a thing", "remove-file /tmp/x",
		func() error { ran = true; return nil },
		func() error { verified = true; return nil }); err != nil {
		t.Fatalf("journaled on an applied step: %v", err)
	}
	if ran {
		t.Fatalf("applied step must be re-verified, not re-run")
	}
	if !verified {
		t.Fatalf("applied step must be re-verified")
	}
	steps, _ := j.Steps(ctx)
	if len(steps) != 1 || steps[0].State != StepVerified || steps[0].Seq != seq {
		t.Fatalf("applied step must be verified in place (no new row): %+v", steps)
	}

	// A failing re-verification marks the SAME row failed.
	seq2, _ := j.Record(ctx, "s2", "do another", "")
	_ = j.SetState(ctx, seq2, StepApplied, "")
	err = journaled(ctx, j, "s2", "do another", "",
		func() error { t.Fatalf("re-verify path must not run the mutation"); return nil },
		func() error { return fmt.Errorf("check failed") })
	if err == nil {
		t.Fatalf("failing re-verification must fail")
	}
	latest, _ := j.LatestStep(ctx, "s2")
	if latest == nil || latest.State != StepFailed || latest.Seq != seq2 {
		t.Fatalf("failing re-verification must mark the same row failed: %+v", latest)
	}
	steps, _ = j.Steps(ctx)
	if len(steps) != 2 {
		t.Fatalf("failing re-verification must not add a row: %+v", steps)
	}
}

func TestJournaledReverifiesReservePlaceholders(t *testing.T) {
	// TP3 round-10 re-review, low finding: stage4-reserve-held's verify
	// was a no-op (returned nil), so a resume after an
	// applied-but-unverified reserve step trusted the placeholders
	// without checking they were still held. The verify must now check
	// they exist — a missing placeholder fails the resume closed.
	ctx := context.Background()
	root := t.TempDir()
	placeholders := []string{
		filepath.Join(root, "usr", ".tong-panel-install-reserve"),
		filepath.Join(root, "var/lib/tong-panel", ".tong-panel-install-reserve"),
	}
	for _, p := range placeholders {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte{}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	j, err := OpenJournal(ctx, filepath.Join(root, "journal.sqlite"), "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	// First run: the step verifies.
	runs := 0
	if err := journaled(ctx, j, "stage4-reserve-held", "disk reserve held for the install", "release-reserve",
		func() error { runs++; return CheckReservePlaceholders(placeholders) },
		func() error { return CheckReservePlaceholders(placeholders) }); err != nil {
		t.Fatalf("journaled reserve-held: %v", err)
	}
	if runs != 1 {
		t.Fatalf("reserve-held must run once, got %d", runs)
	}
	// Simulate the crash window: run() succeeded (applied) but verify()
	// never ran. Set the row back to applied.
	latest, _ := j.LatestStep(ctx, "stage4-reserve-held")
	if latest == nil {
		t.Fatal("reserve-held row missing")
	}
	if err := j.SetState(ctx, latest.Seq, StepApplied, ""); err != nil {
		t.Fatal(err)
	}
	// A placeholder vanished in the meantime: the re-verify must fail
	// closed naming the missing placeholder, must NOT re-run the
	// mutation, and must mark the same row failed.
	if err := os.Remove(placeholders[1]); err != nil {
		t.Fatal(err)
	}
	err = journaled(ctx, j, "stage4-reserve-held", "disk reserve held for the install", "release-reserve",
		func() error { runs++; return CheckReservePlaceholders(placeholders) },
		func() error { return CheckReservePlaceholders(placeholders) })
	if err == nil {
		t.Fatalf("re-verify with a missing placeholder must fail")
	}
	if !strings.Contains(err.Error(), "reserve placeholder missing") {
		t.Fatalf("missing-placeholder error must name the placeholder: %v", err)
	}
	if runs != 1 {
		t.Fatalf("re-verify path must not re-run the mutation, runs=%d", runs)
	}
	latest, _ = j.LatestStep(ctx, "stage4-reserve-held")
	if latest == nil || latest.State != StepFailed {
		t.Fatalf("failing re-verification must mark the row failed: %+v", latest)
	}
	// The helper itself: missing fails, present passes.
	if err := CheckReservePlaceholders(placeholders); err == nil {
		t.Fatalf("CheckReservePlaceholders must fail on a missing placeholder")
	}
	if err := os.WriteFile(placeholders[1], []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckReservePlaceholders(placeholders); err != nil {
		t.Fatalf("CheckReservePlaceholders must pass when all exist: %v", err)
	}
}

func TestJournaledRetriesFailedAndRolledBackSteps(t *testing.T) {
	ctx := context.Background()
	j, err := OpenJournal(ctx, filepath.Join(t.TempDir(), "journal.sqlite"), "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	// A failed attempt is re-run as a new row (append-only preserved).
	seq1, _ := j.Record(ctx, "s1", "do a thing", "")
	_ = j.SetState(ctx, seq1, StepFailed, "boom")
	runs := 0
	if err := journaled(ctx, j, "s1", "do a thing", "",
		func() error { runs++; return nil }, nil); err != nil {
		t.Fatalf("journaled retry of a failed step: %v", err)
	}
	if runs != 1 {
		t.Fatalf("failed step must be re-run once, got %d", runs)
	}
	steps, _ := j.Steps(ctx)
	if len(steps) != 2 {
		t.Fatalf("retry must add a row (append-only): %+v", steps)
	}
	if latest, _ := j.LatestStep(ctx, "s1"); latest == nil || latest.State != StepVerified {
		t.Fatalf("retried step must be verified: %+v", latest)
	}
	// A verified latest row is skipped, never re-run.
	if err := journaled(ctx, j, "s1", "do a thing", "",
		func() error { t.Fatalf("verified step must not re-run"); return nil }, nil); err != nil {
		t.Fatalf("journaled on a verified step: %v", err)
	}
	// A rolled-back row is re-run too: rollback undid the effects, so
	// the step is not done.
	latest, _ := j.LatestStep(ctx, "s1")
	_ = j.SetState(ctx, latest.Seq, StepRolledBack, "rolled back")
	if err := journaled(ctx, j, "s1", "do a thing", "",
		func() error { runs++; return nil }, nil); err != nil {
		t.Fatalf("journaled retry of a rolled-back step: %v", err)
	}
	if runs != 2 {
		t.Fatalf("rolled-back step must be re-run, runs=%d", runs)
	}
	// ... and the journal is complete again once every latest row verifies.
	if complete, _ := j.Complete(ctx); !complete {
		t.Fatalf("journal must complete after the rolled-back step is retried and verified")
	}
}

func TestInstallResumeReRunsRolledBackSteps(t *testing.T) {
	// Install-level resume: run 1 fails at Stage 7 (no live panel) and
	// rolls back; run 2 with --resume must re-run the rolled-back steps
	// as new attempts — never skip them on the strength of an older row —
	// and the journal must stay append-only consistent. (A fully
	// successful resume cannot be tested here: Stage 7 needs a live
	// panel, and the HTTPS probe needs the panel's own generated cert.)
	ctx := context.Background()
	root := testRoot(t)
	// Setup has run (panel.conf exists) and the production runtime is
	// installed (unit file exists): both runs take the daemon path and
	// fail at Stage 7. Without panel.conf the first run would defer and
	// succeed (see TestInstallDefersDaemonChecksUntilSetup); without the
	// unit it would defer for the runtime reason instead (see
	// TestInstallDefersDaemonWhenRuntimeMissing).
	writePanelConfig(t, root)
	writeProductionUnit(t, root)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	// Sandbox install with no operator certificate: lab mode
	// (self-signed). Production without a certificate fails closed
	// at Stage 5 (TP2 round 21), so these tests run as --lab.
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	if _, _, err := Install(ctx, opts); err == nil {
		t.Fatalf("run 1 must fail at Stage 7 with no live panel")
	}
	// Same release files and preview file, fresh consent reader, resume on.
	opts2 := opts
	opts2.Stdin = strings.NewReader("install tong-panel 0.1.0\n")
	opts2.Resume = true
	if _, _, err := Install(ctx, opts2); err == nil {
		t.Fatalf("run 2 must fail at Stage 7 again (still no live panel)")
	}
	// dpkg --install ran once per attempt: resume re-ran the mutations.
	installs := 0
	exec.mu.Lock()
	for _, c := range exec.calls {
		if c.Name == "dpkg" && len(c.Args) > 0 && c.Args[0] == "--install" {
			installs++
		}
	}
	exec.mu.Unlock()
	if installs != 2 {
		t.Fatalf("resume must re-run the package install: dpkg --install called %d times, want 2", installs)
	}
	// The journal has two attempts of the package step; the latest is
	// rolled_back (run 2 rolled back too), and the journal is correctly
	// NOT complete — the install failed twice.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal after resume: %v", err)
	}
	defer j.Close()
	steps, _ := j.Steps(ctx)
	attempts := 0
	for _, s := range steps {
		if s.StepID == "stage4-package-install" {
			attempts++
		}
	}
	if attempts < 2 {
		t.Fatalf("resume must add a second attempt row: %d rows for stage4-package-install", attempts)
	}
	latest, _ := j.LatestStep(ctx, "stage4-package-install")
	if latest == nil || latest.State != StepRolledBack {
		t.Fatalf("latest package-install row must be rolled_back after run 2: %+v", latest)
	}
	if complete, _ := j.Complete(ctx); complete {
		t.Fatalf("twice-failed install must not complete")
	}
}

func TestInstallFailsAtHealthAndRollsBack(t *testing.T) {
	ctx := context.Background()
	root := testRoot(t)
	// Setup has run (panel.conf exists) and the production runtime is
	// installed (unit file exists): Stage 7 takes the daemon path, so
	// the missing live panel fails it. Without panel.conf Stage 7 would
	// defer instead (see TestInstallDefersDaemonChecksUntilSetup);
	// without the unit it would defer for the runtime reason (see
	// TestInstallDefersDaemonWhenRuntimeMissing).
	writePanelConfig(t, root)
	writeProductionUnit(t, root)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	// Sandbox install with no operator certificate: lab mode
	// (self-signed). Production without a certificate fails closed
	// at Stage 5 (TP2 round 21), so these tests run as --lab.
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	// Stages 1-6 run for real (with fake host commands); Stage 7 must fail
	// because no panel is actually listening in this test, and the install
	// must roll back instead of claiming success.
	report, _, err := Install(ctx, opts)
	if err == nil {
		t.Fatalf("Install must fail at Stage 7 with no live panel")
	}
	if report.Success {
		t.Fatalf("failed install must not report success")
	}
	if len(report.Stages) == 0 || report.Stages[len(report.Stages)-1].Stage != "7-health" {
		t.Fatalf("last stage must be 7-health: %+v", report.Stages)
	}
	// Rollback ran: the package removal was invoked and the installer
	// files were removed.
	if !exec.called("dpkg", "--remove", "tong-panel-dev") {
		t.Fatalf("rollback must remove the package")
	}
	for _, p := range []string{ProductionServiceDropInFile, NginxPanelVhostAvailable, TLSCertFile, TLSKeyFile, BootstrapFile} {
		if _, err := os.Stat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("rollback must remove %s", p)
		}
	}
	// The report names the deferred items honestly instead of passing them.
	if len(report.Deferred) == 0 {
		t.Fatalf("failed install report must list deferred items")
	}
}

func TestInstallResumeReRunsNginxValidate(t *testing.T) {
	// TP3 round-14 F5: stage5-nginx-validate's verified row stands after
	// a rollback (a pure check has no inverse — nothing to roll back),
	// while the vhost + lab certificate it validated are removed and
	// recreated by the resumed run. On the initial install Stage 7's
	// daemon checks are deferred, so no later probe would catch a
	// vhost/certificate pair that fails nginx's config load. Stage 5
	// re-asserts nginx -t on every run, so a resumed install whose
	// nginx -t now fails must fail at Stage 5 — not sail through to
	// Stage 7. Before the fix this test's run 2 failed at Stage 7
	// instead (the validation was skipped, the install reached the
	// daemon checks).
	ctx := context.Background()
	root := testRoot(t)
	writePanelConfig(t, root)
	writeProductionUnit(t, root)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	// Run 1 fails at Stage 7 (no live panel) and rolls back: the vhost
	// + lab certificate are removed by their inverses, but the
	// stage5-nginx-validate row stays verified (no inverse).
	if _, _, err := Install(ctx, opts); err == nil {
		t.Fatalf("run 1 must fail at Stage 7 with no live panel")
	}
	for _, p := range []string{NginxPanelVhostAvailable, TLSCertFile, TLSKeyFile} {
		if _, err := os.Stat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("run 1 rollback must remove %s", p)
		}
	}
	// Run 2 (resume): the vhost + lab certificate are recreated, but
	// nginx -t now fails — the resumed install must fail at Stage 5.
	exec2 := newFakeExec()
	opts2 := opts
	opts2.Exec = exec2
	opts2.Stdin = strings.NewReader("install tong-panel 0.1.0\n")
	opts2.Resume = true
	scriptInstallCommands(t, exec2, opts2.PackagePath)
	exec2.script("nginx", []string{"-t"}, "", "nginx: [emerg] cannot load certificate", errFake)
	if _, _, err := Install(ctx, opts2); err == nil || !strings.Contains(err.Error(), "nginx -t") {
		t.Fatalf("run 2 must fail at Stage 5 with an nginx -t error: %v", err)
	}
	if !exec2.called("nginx", "-t") {
		t.Fatalf("run 2 must re-run nginx -t (the re-assertion)")
	}
	// The journaled row must not keep claiming a validation the latest
	// run just refuted.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal after run 2: %v", err)
	}
	defer j.Close()
	latest, _ := j.LatestStep(ctx, "stage5-nginx-validate")
	if latest == nil || latest.State != StepFailed {
		t.Fatalf("stage5-nginx-validate row must be failed after the failed re-assertion: %+v", latest)
	}
}

func TestInstallResumeVersionMismatchCannotResume(t *testing.T) {
	// TP2 round 33, Comment C — F2, install level: a journal written by
	// another package version must fail closed at Stage 3 on a resume
	// ("cannot resume"), never be read as-is — a verified row from the
	// old version would skip the current package's step.
	ctx := context.Background()
	root := testRoot(t)
	// Seed a journal written by package version 9.9.9.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "9.9.9")
	if err != nil {
		t.Fatalf("seed journal: %v", err)
	}
	if _, err := j.Record(ctx, "stage4-package-install", "dpkg --install x", ""); err != nil {
		t.Fatalf("seed step: %v", err)
	}
	j.Close()
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.Resume = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	_, _, err = Install(ctx, opts)
	if err == nil {
		t.Fatalf("resume with a 9.9.9 journal under version 0.1.0 must fail closed")
	}
	if !strings.Contains(err.Error(), "cannot resume") {
		t.Fatalf("version-mismatch error must say 'cannot resume': %v", err)
	}
	if !strings.Contains(err.Error(), "9.9.9") {
		t.Fatalf("version-mismatch error must name the journal's version: %v", err)
	}
	// The failure is at Stage 3, before any mutation: no package install ran.
	if exec.called("dpkg", "--install", opts.PackagePath) {
		t.Fatalf("version-mismatch failure must happen before Stage 4")
	}
}

func TestInstallResumeMissingJournalCannotResume(t *testing.T) {
	// TP2 round 33, Comment C — F3: on --resume, a missing journal file
	// is an explicit "cannot resume" failure at Stage 3 — never a silent
	// fresh install.
	ctx := context.Background()
	root := testRoot(t)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.Resume = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	_, _, err := Install(ctx, opts)
	if err == nil {
		t.Fatalf("resume with no journal file must fail closed")
	}
	if !strings.Contains(err.Error(), "cannot resume") {
		t.Fatalf("missing-journal error must say 'cannot resume': %v", err)
	}
	if !strings.Contains(err.Error(), "no install journal") {
		t.Fatalf("missing-journal error must name the missing journal: %v", err)
	}
	// The failure is at Stage 3, before any mutation: no package install ran.
	if exec.called("dpkg", "--install", opts.PackagePath) {
		t.Fatalf("missing-journal failure must happen before Stage 4")
	}
}

func TestInstallResumeCorruptJournalCannotResume(t *testing.T) {
	// TP2 round 33, Comment C — F3 (corrupt case) + F8 T-11: a resume
	// with a corrupt journal (the SQLite header clobbered) must fail
	// closed at Stage 3 with an explicit "cannot resume" message — the
	// corrupt case is fail-closed by construction, and this test proves
	// it. One test covers both bars (the F3 corrupt test and T-11).
	ctx := context.Background()
	root := testRoot(t)
	journalPath := filepath.Join(root, JournalPath)
	j, err := OpenJournal(ctx, journalPath, "0.1.0")
	if err != nil {
		t.Fatalf("seed journal: %v", err)
	}
	if _, err := j.Record(ctx, "stage4-package-install", "dpkg --install x", ""); err != nil {
		t.Fatalf("seed step: %v", err)
	}
	j.Close()
	// Corrupt the journal: clobber the SQLite header (the "SQLite
	// format 3" magic) so the open fails at Ping/CREATE TABLE.
	f, err := os.OpenFile(journalPath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open journal for corruption: %v", err)
	}
	if _, err := f.WriteAt([]byte("XXXXXXXXXXXXXXXX"), 0); err != nil {
		t.Fatalf("corrupt journal: %v", err)
	}
	f.Close()
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.Resume = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	_, _, err = Install(ctx, opts)
	if err == nil {
		t.Fatalf("resume with a corrupt journal must fail closed")
	}
	if !strings.Contains(err.Error(), "cannot resume") {
		t.Fatalf("corrupt-journal error must say 'cannot resume': %v", err)
	}
	// The failure is at Stage 3, before any mutation: no package install ran.
	if exec.called("dpkg", "--install", opts.PackagePath) {
		t.Fatalf("corrupt-journal failure must happen before Stage 4")
	}
}

func TestInstallResumeSecondGeneration(t *testing.T) {
	// TP2 round 33, Comment C — F8 T-9: resume a failed resume (second
	// generation). Three consecutive failed generations (each fails at
	// Stage 7, no live panel, and rolls back) must each re-run the
	// rolled-back steps as new attempts — the journal must not get stuck
	// after the first rollback, and no step may be skipped on the
	// strength of an older row.
	ctx := context.Background()
	root := testRoot(t)
	writePanelConfig(t, root)
	writeProductionUnit(t, root)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	for gen := 1; gen <= 3; gen++ {
		run := opts
		run.Stdin = strings.NewReader("install tong-panel 0.1.0\n")
		if gen > 1 {
			run.Resume = true
		}
		if _, _, err := Install(ctx, run); err == nil {
			t.Fatalf("generation %d must fail at Stage 7 with no live panel", gen)
		}
	}
	// dpkg --install ran once per generation: each resume re-ran the mutations.
	installs := 0
	exec.mu.Lock()
	for _, c := range exec.calls {
		if c.Name == "dpkg" && len(c.Args) > 0 && c.Args[0] == "--install" {
			installs++
		}
	}
	exec.mu.Unlock()
	if installs != 3 {
		t.Fatalf("each generation must re-run the package install: dpkg --install called %d times, want 3", installs)
	}
	// The journal has three attempts of the package step; the latest is
	// rolled_back, and the journal is correctly NOT complete.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal after generation 3: %v", err)
	}
	defer j.Close()
	steps, _ := j.Steps(ctx)
	attempts := 0
	for _, s := range steps {
		if s.StepID == "stage4-package-install" {
			attempts++
		}
	}
	if attempts != 3 {
		t.Fatalf("three generations must add three attempt rows: %d rows for stage4-package-install", attempts)
	}
	latest, _ := j.LatestStep(ctx, "stage4-package-install")
	if latest == nil || latest.State != StepRolledBack {
		t.Fatalf("latest package-install row must be rolled_back after generation 3: %+v", latest)
	}
	if complete, _ := j.Complete(ctx); complete {
		t.Fatalf("thrice-failed install must not complete")
	}
}

func TestInstallResumeAfterCompletedInstall(t *testing.T) {
	// TP2 round 33, Comment C — F8 T-10: resume after a completed
	// install. The re-run re-runs Stages 1–3 (including interactive
	// consent) and records new stage3-preview / stage3-consent rows and
	// a new stage7-health row — but it re-runs NO mutation: every
	// journaled step is skipped as verified. (The draft's "No-op /
	// 'already complete'" bar is re-worded to "no mutation re-run" by
	// TP5; the substance — no re-install — holds.)
	ctx := context.Background()
	root := testRoot(t)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, _, err := Install(ctx, opts)
	if err != nil {
		t.Fatalf("run 1 (fresh install) must succeed: %v", err)
	}
	if !report.Success {
		t.Fatalf("run 1 report must succeed: %+v", report)
	}
	// Run 2 with --resume: the completed install, re-run.
	opts2 := opts
	opts2.Stdin = strings.NewReader("install tong-panel 0.1.0\n")
	opts2.Resume = true
	report2, _, err := Install(ctx, opts2)
	if err != nil {
		t.Fatalf("run 2 (resume after completion) must succeed: %v", err)
	}
	if !report2.Success {
		t.Fatalf("run 2 report must succeed: %+v", report2)
	}
	// No mutation re-ran: dpkg --install was called exactly once (run 1).
	installs := 0
	exec.mu.Lock()
	for _, c := range exec.calls {
		if c.Name == "dpkg" && len(c.Args) > 0 && c.Args[0] == "--install" {
			installs++
		}
	}
	exec.mu.Unlock()
	if installs != 1 {
		t.Fatalf("resume after completion must not re-run the package install: dpkg --install called %d times, want 1", installs)
	}
	// The journal proves it: exactly one package-install row (verified),
	// but two rows each of stage3-preview, stage3-consent and
	// stage7-health (one per run).
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal after run 2: %v", err)
	}
	defer j.Close()
	steps, _ := j.Steps(ctx)
	count := map[string]int{}
	for _, s := range steps {
		count[s.StepID]++
	}
	if count["stage4-package-install"] != 1 {
		t.Fatalf("stage4-package-install must have exactly 1 row: %d", count["stage4-package-install"])
	}
	for _, id := range []string{"stage3-preview", "stage3-consent", "stage7-health"} {
		if count[id] != 2 {
			t.Fatalf("%s must have exactly 2 rows (one per run): %d", id, count[id])
		}
	}
	pkg, _ := j.LatestStep(ctx, "stage4-package-install")
	if pkg == nil || pkg.State != StepVerified {
		t.Fatalf("stage4-package-install must stay verified: %+v", pkg)
	}
	if complete, _ := j.Complete(ctx); !complete {
		t.Fatalf("twice-run completed install must complete")
	}
}

func TestInstallValidation(t *testing.T) {
	ctx := context.Background()
	root := testRoot(t)
	opts := testInstallOptions(t, root, newFakeExec(), "")
	opts.DevUnsigned = true
	opts.Unattended = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	if _, _, err := Install(ctx, opts); err == nil || !strings.Contains(err.Error(), "dev-unsigned") {
		t.Fatalf("unsigned + unattended must be refused: %v", err)
	}
	opts = testInstallOptions(t, root, newFakeExec(), "")
	opts.Version = ""
	if _, _, err := Install(ctx, opts); err == nil {
		t.Fatalf("missing version must be refused")
	}
	opts = testInstallOptions(t, root, newFakeExec(), "")
	opts.Profile = "enterprise"
	if _, _, err := Install(ctx, opts); err == nil {
		t.Fatalf("unknown profile must be refused")
	}
	// Stage 5 inputs (TP2 round 21): the operator certificate and key
	// are supplied together or not at all, and never with --lab.
	opts = testInstallOptions(t, root, newFakeExec(), "")
	opts.PanelTLSCertPath = "/etc/tong-panel/operator/fullchain.pem"
	if _, _, err := Install(ctx, opts); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("certificate without key must be refused: %v", err)
	}
	opts = testInstallOptions(t, root, newFakeExec(), "")
	opts.PanelTLSKeyPath = "/etc/tong-panel/operator/privkey.pem"
	if _, _, err := Install(ctx, opts); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("key without certificate must be refused: %v", err)
	}
	opts = testInstallOptions(t, root, newFakeExec(), "")
	opts.PanelTLSCertPath = "/etc/tong-panel/operator/fullchain.pem"
	opts.PanelTLSKeyPath = "/etc/tong-panel/operator/privkey.pem"
	opts.Lab = true
	if _, _, err := Install(ctx, opts); err == nil || !strings.Contains(err.Error(), "--lab") {
		t.Fatalf("--lab with an operator certificate must be refused: %v", err)
	}
}

func TestInstallFailsClosedWithoutOperatorCert(t *testing.T) {
	// TP2 round 21: production is the default, and a production
	// install with no operator-provided certificate fails closed at
	// Stage 5 — there is no silent fallback to a self-signed
	// certificate. The failure is journaled and rolled back like any
	// other Stage 5 failure, and `nginx -t` never runs (it now runs
	// at Stage 5, after the certificate exists — the round-14 ordering
	// fix — so a Stage 5 failure means no validation ran).
	ctx := context.Background()
	root := testRoot(t)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, _, err := Install(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "stage 5 TLS") {
		t.Fatalf("production install without a certificate must fail at Stage 5: err=%v", err)
	}
	if !strings.Contains(err.Error(), "--panel-tls-cert") {
		t.Fatalf("Stage 5 failure must name the operator-certificate flags: %v", err)
	}
	if report.Success {
		t.Fatalf("failed install must not report success")
	}
	// Rollback ran: the package was removed and no TLS files exist
	// (Stage 5 wrote none — it verifies, it does not generate).
	if !exec.called("dpkg", "--remove", "tong-panel-dev") {
		t.Fatalf("rollback must remove the package")
	}
	for _, p := range []string{TLSCertFile, TLSKeyFile} {
		if _, err := os.Stat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("failed production install must not create %s", p)
		}
	}
	if exec.called("nginx", "-t") {
		t.Fatalf("nginx -t must not run when Stage 5 fails before the certificate exists")
	}
	// The install report records the 5-tls stage as failed. The
	// journal has NO stage5-tls row: the refusal happens before any
	// journaled step (nothing was verified, nothing was mutated), so
	// there is no row to mark failed — a resume re-runs Stage 5 and
	// refuses again the same way.
	last := report.Stages[len(report.Stages)-1]
	if last.Stage != "5-tls" || last.Status != "fail" {
		t.Fatalf("report must record stage 5-tls as failed: %+v", report.Stages)
	}
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	if tls, _ := j.LatestStep(ctx, "stage5-tls"); tls != nil {
		t.Fatalf("stage5-tls must have no journal row (the refusal precedes any journaled step): %+v", tls)
	}
}

func TestInstallLabMarksLabOnly(t *testing.T) {
	// --lab: Stage 5 generates the temporary self-signed certificate
	// and the install is marked lab-only in the report, the preview
	// and the journal. The nginx validation runs at Stage 5 (after
	// the certificate exists) exactly once.
	ctx := context.Background()
	root := testRoot(t)
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.Lab = true
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, secret, err := Install(ctx, opts)
	if err != nil {
		t.Fatalf("lab install must succeed (daemon checks deferred): %v", err)
	}
	if len(secret) != 64 {
		t.Fatalf("lab install must still issue a bootstrap secret")
	}
	if !report.LabOnly {
		t.Fatalf("lab install report must be marked lab-only: %+v", report)
	}
	if !strings.Contains(report.TLSCert, "lab-self-signed") {
		t.Fatalf("lab report must record the self-signed provenance: %q", report.TLSCert)
	}
	// The preview (written at Stage 3, before Stage 5) already shows
	// the lab marking, so the operator consents knowingly.
	previewData, err := os.ReadFile(opts.PreviewFile)
	if err != nil {
		t.Fatalf("read preview: %v", err)
	}
	var pv Preview
	if err := json.Unmarshal(previewData, &pv); err != nil {
		t.Fatalf("preview must be valid JSON: %v", err)
	}
	if !pv.LabOnly || pv.TLSCertPath != join(root, TLSCertFile) || pv.TLSKeyPath != join(root, TLSKeyFile) {
		t.Fatalf("lab preview must be marked lab-only with the installer TLS paths: %+v", pv)
	}
	// The journal's stage5-tls row is verified with the provenance.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	tls, _ := j.LatestStep(ctx, "stage5-tls")
	if tls == nil || tls.State != StepVerified || !strings.Contains(tls.Detail, "lab-self-signed") {
		t.Fatalf("stage5-tls must be verified with the lab provenance: %+v", tls)
	}
	// nginx -t runs at Stage 5 (after the certificate was generated)
	// — not at Stage 4 — and twice on a fresh install: the journaled
	// validation step, then the re-assertion (TP3 round-14 F5: Stage 5
	// re-asserts nginx -t on every run, so a resume after a rollback
	// re-validates the recreated vhost + certificate). A resumed run
	// calls it once (the re-assertion only — the journaled step is
	// skipped); see TestInstallResumeReRunsNginxValidate.
	nginxT := 0
	exec.mu.Lock()
	for _, c := range exec.calls {
		if c.Name == "nginx" && len(c.Args) > 0 && c.Args[0] == "-t" {
			nginxT++
		}
	}
	exec.mu.Unlock()
	if nginxT != 2 {
		t.Fatalf("nginx -t must run twice on a fresh install (Stage 5 validation + re-assertion): ran %d times", nginxT)
	}
	// The vhost serves the installer's (lab) certificate paths.
	vhost, err := os.ReadFile(filepath.Join(root, NginxPanelVhostAvailable))
	if err != nil {
		t.Fatalf("read vhost: %v", err)
	}
	if !strings.Contains(string(vhost), join(root, TLSCertFile)) {
		t.Fatalf("lab vhost must reference the installer certificate: %s", vhost)
	}
}

func TestInstallWithOperatorCert(t *testing.T) {
	// Production with an operator-provided certificate: Stage 5
	// verifies it (leaf-only PEM — the leaf alone must verify against
	// the root pool; TP2 round 28, Comment B — F3 tightening) and the
	// install succeeds with the operator's paths in the vhost, the
	// report and the journal — and the installer's TLS files are never
	// created. The test CA is substituted as the root pool (the
	// operatorCertRoots seam): the sandbox's system pool cannot
	// contain a test CA.
	ctx := context.Background()
	root := testRoot(t)
	dir := t.TempDir()
	leafOnly, _, leafKey, roots := testCA(t, "localhost", time.Now().Add(90*24*time.Hour))
	oldRoots := operatorCertRoots
	operatorCertRoots = roots
	t.Cleanup(func() { operatorCertRoots = oldRoots })
	certPath := filepath.Join(dir, "fullchain.pem")
	keyPath := filepath.Join(dir, "privkey.pem")
	if err := os.WriteFile(certPath, leafOnly, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, leafKey, 0o600); err != nil {
		t.Fatal(err)
	}
	exec := newFakeExec()
	opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
	opts.PanelTLSCertPath = certPath
	opts.PanelTLSKeyPath = keyPath
	opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
	scriptInstallCommands(t, exec, opts.PackagePath)
	report, secret, err := Install(ctx, opts)
	if err != nil {
		t.Fatalf("install with a valid operator certificate must succeed (daemon checks deferred): %v", err)
	}
	if len(secret) != 64 {
		t.Fatalf("operator-cert install must still issue a bootstrap secret")
	}
	if report.LabOnly {
		t.Fatalf("operator-cert install must not be lab-only: %+v", report)
	}
	if !strings.Contains(report.TLSCert, "operator") || !strings.Contains(report.TLSCert, certPath) {
		t.Fatalf("report must record the operator provenance with its paths: %q", report.TLSCert)
	}
	// The installer's TLS files were never created (Stage 5 writes
	// nothing on the production path — the key stays operator-held).
	for _, p := range []string{TLSCertFile, TLSKeyFile} {
		if _, err := os.Stat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("operator-cert install must not create %s", p)
		}
	}
	// The vhost serves the operator's certificate, not the installer's.
	vhost, err := os.ReadFile(filepath.Join(root, NginxPanelVhostAvailable))
	if err != nil {
		t.Fatalf("read vhost: %v", err)
	}
	if !strings.Contains(string(vhost), certPath) || !strings.Contains(string(vhost), keyPath) {
		t.Fatalf("vhost must reference the operator certificate + key: %s", vhost)
	}
	// The journal's stage5-tls row is verified with the provenance —
	// and the chain is recorded verified (the leaf verified directly
	// against the root pool; F3), not as not-supplied.
	j, err := OpenJournal(ctx, filepath.Join(root, JournalPath), "0.1.0")
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	tls, _ := j.LatestStep(ctx, "stage5-tls")
	if tls == nil || tls.State != StepVerified || !strings.Contains(tls.Detail, "operator") || !strings.Contains(tls.Detail, certPath) {
		t.Fatalf("stage5-tls must be verified with the operator provenance: %+v", tls)
	}
	if !strings.Contains(tls.Detail, "chain verified to a trusted root") {
		t.Fatalf("stage5-tls must record the chain verified (F3 direct-pool verification): %+v", tls)
	}
}

func TestInstallWithBadOperatorCertFails(t *testing.T) {
	// Each Stage 5 verification failure fails the install: a key with
	// the wrong mode, a certificate for another hostname, and a
	// self-signed certificate presented as operator-provided.
	ctx := context.Background()
	dir := t.TempDir()
	leafOnly, _, leafKey, _ := testCA(t, "localhost", time.Now().Add(90*24*time.Hour))
	// A leaf for another hostname WITH its matching key: the failure
	// is the hostname check, not the key-match check (which is covered
	// at unit level in TestVerifyOperatorCert).
	foreignLeaf, _, foreignKey, _ := testCA(t, "other.example.com", time.Now().Add(90*24*time.Hour))
	// A leaf for the panel hostname from a CA that is NOT in the
	// system pool: the F3 case — a private-CA leaf must fail the root
	// pool check (the seam is unset here, so the system pool applies).
	untrustedLeaf, _, untrustedKey, _ := testCA(t, "localhost", time.Now().Add(90*24*time.Hour))
	cases := []struct {
		name    string
		certPEM []byte
		keyPEM  []byte
		keyMode os.FileMode
	}{
		{"key too permissive", leafOnly, leafKey, 0o644},
		{"certificate for another hostname", foreignLeaf, foreignKey, 0o600},
		{"certificate from an untrusted CA", untrustedLeaf, untrustedKey, 0o600},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := testRoot(t)
			certPath := filepath.Join(dir, "c-"+tc.name+".pem")
			keyPath := filepath.Join(dir, "k-"+tc.name+".pem")
			if err := os.WriteFile(certPath, tc.certPEM, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keyPath, tc.keyPEM, tc.keyMode); err != nil {
				t.Fatal(err)
			}
			exec := newFakeExec()
			opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
			opts.PanelTLSCertPath = certPath
			opts.PanelTLSKeyPath = keyPath
			opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
			scriptInstallCommands(t, exec, opts.PackagePath)
			if _, _, err := Install(ctx, opts); err == nil || !strings.Contains(err.Error(), "stage 5 TLS") {
				t.Fatalf("bad operator certificate must fail at Stage 5: %v", err)
			}
		})
	}
	// A self-signed certificate presented as operator-provided fails
	// the publicly-trusted check.
	t.Run("self-signed as operator cert", func(t *testing.T) {
		root := testRoot(t)
		selfCert, selfKey, err := GenerateSelfSignedCert("localhost", 90)
		if err != nil {
			t.Fatal(err)
		}
		certPath := filepath.Join(dir, "self-cert.pem")
		keyPath := filepath.Join(dir, "self-key.pem")
		if err := os.WriteFile(certPath, selfCert, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, selfKey, 0o600); err != nil {
			t.Fatal(err)
		}
		exec := newFakeExec()
		opts := testInstallOptions(t, root, exec, "install tong-panel 0.1.0\n")
		opts.PanelTLSCertPath = certPath
		opts.PanelTLSKeyPath = keyPath
		opts.PreviewFile = filepath.Join(t.TempDir(), "preview.json")
		scriptInstallCommands(t, exec, opts.PackagePath)
		if _, _, err := Install(ctx, opts); err == nil || !strings.Contains(err.Error(), "self-signed") {
			t.Fatalf("self-signed certificate as operator-provided must fail: %v", err)
		}
	})
}
