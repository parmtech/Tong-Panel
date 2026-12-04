package installer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJournalRecordAndComplete(t *testing.T) {
	ctx := context.Background()
	j, err := OpenJournal(ctx, filepath.Join(t.TempDir(), "journal.sqlite"), "0.1.0")
	if err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	defer j.Close()

	complete, err := j.Complete(ctx)
	if err != nil || complete {
		t.Fatalf("empty journal must not be complete: complete=%v err=%v", complete, err)
	}
	seq, err := j.Record(ctx, "s1", "do a thing", "remove-file /tmp/x")
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := j.SetState(ctx, seq, StepApplied, ""); err != nil {
		t.Fatalf("SetState applied: %v", err)
	}
	complete, err = j.Complete(ctx)
	if err != nil || complete {
		t.Fatalf("applied-only step must not complete the journal: complete=%v err=%v", complete, err)
	}
	// A step is never marked verified until its own check passes; here the
	// check is the test itself.
	if err := j.SetState(ctx, seq, StepVerified, "checked"); err != nil {
		t.Fatalf("SetState verified: %v", err)
	}
	complete, err = j.Complete(ctx)
	if err != nil || !complete {
		t.Fatalf("all-verified journal must be complete: complete=%v err=%v", complete, err)
	}
	steps, err := j.Steps(ctx)
	if err != nil || len(steps) != 1 || steps[0].StepID != "s1" || steps[0].State != StepVerified {
		t.Fatalf("Steps: %+v err=%v", steps, err)
	}
	last, err := j.LastVerifiedSeq(ctx)
	if err != nil || last != seq {
		t.Fatalf("LastVerifiedSeq: %d err=%v", last, err)
	}
	// Journal file must be root-only mode 0600.
	fi, err := os.Stat(j.Path())
	if err != nil {
		t.Fatalf("stat journal: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("journal mode = %o, want 0600", fi.Mode().Perm())
	}
}

// openJournalRaw opens a journal file directly (bypassing OpenJournal's
// version check) so a test can tamper with its meta table before
// re-opening it through OpenJournal.
func openJournalRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", journalURI(path))
	if err != nil {
		t.Fatalf("open journal raw: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestJournalVersionMismatchFailsClosed(t *testing.T) {
	// TP2 round 33, Comment C — F2: a journal written by another package
	// version must fail closed at open ("cannot resume"), never be read
	// as-is (a verified row from the old version would skip the current
	// package's step).
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	j, err := OpenJournal(ctx, path, "0.1.0")
	if err != nil {
		t.Fatalf("OpenJournal 0.1.0: %v", err)
	}
	if _, err := j.Record(ctx, "s1", "do a thing", ""); err != nil {
		t.Fatalf("Record: %v", err)
	}
	j.Close()
	if _, err := OpenJournal(ctx, path, "0.2.0"); err == nil {
		t.Fatalf("re-opening a 0.1.0 journal with version 0.2.0 must fail closed")
	} else if !strings.Contains(err.Error(), "cannot resume") {
		t.Fatalf("version-mismatch error must say 'cannot resume': %v", err)
	} else if !strings.Contains(err.Error(), "package version") {
		t.Fatalf("version-mismatch error must name the package version: %v", err)
	}
	// Same version re-opens fine.
	j2, err := OpenJournal(ctx, path, "0.1.0")
	if err != nil {
		t.Fatalf("re-opening with the same version must succeed: %v", err)
	}
	j2.Close()
}

func TestJournalSchemaVersionMismatchFailsClosed(t *testing.T) {
	// F2, schema half: a journal whose recorded schema version differs
	// from this build's must fail closed at open, even when the package
	// version matches.
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	j, err := OpenJournal(ctx, path, "0.1.0")
	if err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	j.Close()
	db := openJournalRaw(t, path)
	if _, err := db.Exec(`UPDATE meta SET value = '99' WHERE key = 'schema_version'`); err != nil {
		t.Fatalf("tamper schema_version: %v", err)
	}
	db.Close()
	if _, err := OpenJournal(ctx, path, "0.1.0"); err == nil {
		t.Fatalf("re-opening a journal with schema version 99 must fail closed")
	} else if !strings.Contains(err.Error(), "cannot resume") {
		t.Fatalf("schema-mismatch error must say 'cannot resume': %v", err)
	} else if !strings.Contains(err.Error(), "schema version") {
		t.Fatalf("schema-mismatch error must name the schema version: %v", err)
	}
}

func TestJournalMissingVersionFailsClosed(t *testing.T) {
	// F2, pre-version half: a journal with steps but no recorded version
	// predates version tracking — its version is unknowable, so resuming
	// it would be a silent skip. It must fail closed at open.
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	j, err := OpenJournal(ctx, path, "0.1.0")
	if err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	if _, err := j.Record(ctx, "s1", "do a thing", ""); err != nil {
		t.Fatalf("Record: %v", err)
	}
	j.Close()
	db := openJournalRaw(t, path)
	if _, err := db.Exec(`DELETE FROM meta`); err != nil {
		t.Fatalf("delete meta rows: %v", err)
	}
	db.Close()
	if _, err := OpenJournal(ctx, path, "0.1.0"); err == nil {
		t.Fatalf("re-opening a journal with steps but no version must fail closed")
	} else if !strings.Contains(err.Error(), "cannot resume") {
		t.Fatalf("missing-version error must say 'cannot resume': %v", err)
	} else if !strings.Contains(err.Error(), "no recorded version") {
		t.Fatalf("missing-version error must say the journal has no recorded version: %v", err)
	}
}

func TestJournalCompleteUsesLatestRowPerStep(t *testing.T) {
	// Self-audit S3: the journal is append-only, so a retried step has
	// several rows. Completion must be judged on the LATEST row per step —
	// a failed or rolled-back row from an earlier attempt must not veto a
	// later verified attempt, or a resumed run can never report success.
	ctx := context.Background()
	j, err := OpenJournal(ctx, filepath.Join(t.TempDir(), "journal.sqlite"), "0.1.0")
	if err != nil {
		t.Fatalf("OpenJournal: %v", err)
	}
	defer j.Close()

	complete, err := j.Complete(ctx)
	if err != nil || complete {
		t.Fatalf("empty journal must not be complete: complete=%v err=%v", complete, err)
	}
	seq1, _ := j.Record(ctx, "s1", "do a thing", "")
	if err := j.SetState(ctx, seq1, StepVerified, ""); err != nil {
		t.Fatal(err)
	}
	if complete, _ := j.Complete(ctx); !complete {
		t.Fatalf("single verified step must complete")
	}
	// Retry the same step and fail: the latest row is failed, so the
	// journal is NOT complete — even though an older row is verified.
	seq2, _ := j.Record(ctx, "s1", "do a thing", "")
	if err := j.SetState(ctx, seq2, StepFailed, "boom"); err != nil {
		t.Fatal(err)
	}
	if complete, _ := j.Complete(ctx); complete {
		t.Fatalf("failed latest attempt must not complete, even with an older verified row")
	}
	if latest, _ := j.LatestStep(ctx, "s1"); latest == nil || latest.Seq != seq2 || latest.State != StepFailed {
		t.Fatalf("LatestStep must return the failed retry: %+v", latest)
	}
	// The retry succeeds: complete again.
	if err := j.SetState(ctx, seq2, StepVerified, ""); err != nil {
		t.Fatal(err)
	}
	if complete, _ := j.Complete(ctx); !complete {
		t.Fatalf("verified retry must complete")
	}
	// Rollback of that step: latest row rolled_back -> not complete.
	if err := j.SetState(ctx, seq2, StepRolledBack, "rolled back"); err != nil {
		t.Fatal(err)
	}
	if complete, _ := j.Complete(ctx); complete {
		t.Fatalf("rolled-back latest attempt must not complete")
	}
	// A second step that never verifies blocks completion too, and a
	// fresh verified attempt of the first step unblocks only its own row.
	seq3, _ := j.Record(ctx, "s2", "another thing", "")
	if err := j.SetState(ctx, seq3, StepFailed, "boom"); err != nil {
		t.Fatal(err)
	}
	if complete, _ := j.Complete(ctx); complete {
		t.Fatalf("failed second step must block completion")
	}
	seq4, _ := j.Record(ctx, "s1", "do a thing", "")
	if err := j.SetState(ctx, seq4, StepVerified, ""); err != nil {
		t.Fatal(err)
	}
	if complete, _ := j.Complete(ctx); complete {
		t.Fatalf("verifying s1 must not complete while s2 is failed")
	}
	if err := j.SetState(ctx, seq3, StepVerified, ""); err != nil {
		t.Fatal(err)
	}
	if complete, _ := j.Complete(ctx); !complete {
		t.Fatalf("all latest rows verified must complete")
	}
	// LatestSteps returns one row per step, ordered by sequence — the
	// latest attempt's order, which is the order rollback undoes them in
	// (newest first). Here s2's latest row (seq 3) precedes s1's (seq 4).
	latest, err := j.LatestSteps(ctx)
	if err != nil || len(latest) != 2 {
		t.Fatalf("LatestSteps must return one row per step: %+v err=%v", latest, err)
	}
	if latest[0].StepID != "s2" || latest[0].Seq != seq3 || latest[0].State != StepVerified {
		t.Fatalf("LatestSteps[0] must be s2's verified latest row: %+v", latest[0])
	}
	if latest[1].StepID != "s1" || latest[1].Seq != seq4 || latest[1].State != StepVerified {
		t.Fatalf("LatestSteps[1] must be s1's verified latest row: %+v", latest[1])
	}
}

func writeReleaseFiles(t *testing.T, dir string) (pkg, checksums, sig, keyring string) {
	t.Helper()
	pkg = filepath.Join(dir, "tong-panel-dev_0.1.0_amd64.deb")
	if err := os.WriteFile(pkg, []byte("fake-deb-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("fake-deb-payload"))
	checksums = filepath.Join(dir, "SHA256SUMS")
	content := hex.EncodeToString(sum[:]) + "  tong-panel-dev_0.1.0_amd64.deb\n"
	if err := os.WriteFile(checksums, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sig = filepath.Join(dir, "SHA256SUMS.sig")
	keyring = filepath.Join(dir, "keyring.gpg")
	if err := os.WriteFile(sig, []byte("fake-sig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyring, []byte("fake-keyring"), 0o644); err != nil {
		t.Fatal(err)
	}
	return pkg, checksums, sig, keyring
}

func TestVerifyRelease(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pkg, checksums, sig, keyring := writeReleaseFiles(t, dir)
	rel := ReleaseArtifacts{PackagePath: pkg, ChecksumsPath: checksums, SignaturePath: sig, KeyringPath: keyring, Version: "0.1.0"}

	// Happy path: signature OK, checksum OK, version matches.
	if _, err := VerifyRelease(ctx, rel, fakeVerifier{}, false); err != nil {
		t.Fatalf("VerifyRelease happy path: %v", err)
	}
	// Signature failure aborts.
	if _, err := VerifyRelease(ctx, rel, fakeVerifier{err: errFake}, false); err == nil {
		t.Fatalf("VerifyRelease must fail on bad signature")
	}
	// Tampered package: checksum mismatch.
	if err := os.WriteFile(pkg, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRelease(ctx, rel, fakeVerifier{}, false); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("VerifyRelease tampered package: got %v, want checksum mismatch", err)
	}
	// Version mismatch: no silent substitution of "latest".
	pkg2, checksums2, sig2, keyring2 := writeReleaseFiles(t, dir)
	rel2 := ReleaseArtifacts{PackagePath: pkg2, ChecksumsPath: checksums2, SignaturePath: sig2, KeyringPath: keyring2, Version: "9.9.9"}
	if _, err := VerifyRelease(ctx, rel2, fakeVerifier{}, false); err == nil || !strings.Contains(err.Error(), "version mismatch") {
		t.Fatalf("VerifyRelease version mismatch: got %v, want version mismatch", err)
	}
	// Unsigned dev mode skips the signature check (and the caller must
	// refuse it in unattended mode — see Options.validate).
	if _, err := VerifyRelease(ctx, rel, fakeVerifier{err: errFake}, true); err != nil {
		t.Fatalf("VerifyRelease dev-unsigned: %v", err)
	}
	// Missing version is a refusal.
	rel3 := rel
	rel3.Version = ""
	if _, err := VerifyRelease(ctx, rel3, fakeVerifier{}, false); err == nil {
		t.Fatalf("VerifyRelease must fail without a version")
	}
}

func TestProfilePackages(t *testing.T) {
	// PHP-FPM package name differs by distro release; never assumed.
	pkgs, err := ProfilePackages(ProfileMinimal, "debian", "12")
	if err != nil || len(pkgs) != 2 || pkgs[1] != "php8.2-fpm" {
		t.Fatalf("debian 12 minimal: %v err=%v", pkgs, err)
	}
	pkgs, err = ProfilePackages(ProfileMinimal, "ubuntu", "24.04")
	if err != nil || pkgs[1] != "php8.3-fpm" {
		t.Fatalf("ubuntu 24.04 minimal: %v err=%v", pkgs, err)
	}
	if _, err := ProfilePackages(ProfileMinimal, "almalinux", "9"); err == nil {
		t.Fatalf("unknown OS must be a refusal, not a guess")
	}
	pkgs, err = ProfilePackages(ProfileAppDeveloper, "ubuntu", "24.04")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, p := range pkgs {
		found[p] = true
	}
	if !found["nodejs"] || !found["python3"] {
		t.Fatalf("app-developer must include nodejs + python3: %v", pkgs)
	}
}

func TestPreviewRoundTrip(t *testing.T) {
	pv := BuildPreview("0.1.0", ProfileMinimal, "panel.example.com", []string{"nginx", "php8.3-fpm"}, 1<<30, false, false, TLSCertFile, TLSKeyFile)
	if len(pv.SystemUsers) != 0 {
		t.Fatalf("dev package uses DynamicUser: no system users expected, got %v", pv.SystemUsers)
	}
	if len(pv.Services) == 0 || pv.Services[0] != ProductionServiceName {
		t.Fatalf("preview must list the panel service: %v", pv.Services)
	}
	// A production preview (no --lab) names the installer's TLS files
	// as the effective certificate paths only when no operator
	// certificate is supplied — here none is, so the preview shows
	// the installer's paths and LabOnly is false.
	if pv.LabOnly {
		t.Fatalf("production preview must not be lab-only: %+v", pv)
	}
	if pv.TLSCertPath != TLSCertFile || pv.TLSKeyPath != TLSKeyFile {
		t.Fatalf("preview must show the effective certificate paths: %+v", pv)
	}
	// A lab preview shows the same paths (the installer generates
	// them) and is marked lab-only.
	lab := BuildPreview("0.1.0", ProfileMinimal, "panel.example.com", []string{"nginx", "php8.3-fpm"}, 1<<30, false, true, TLSCertFile, TLSKeyFile)
	if !lab.LabOnly {
		t.Fatalf("lab preview must be marked lab-only: %+v", lab)
	}
	// An operator-certificate preview shows the operator's paths.
	op := BuildPreview("0.1.0", ProfileMinimal, "panel.example.com", []string{"nginx", "php8.3-fpm"}, 1<<30, false, false, "/etc/tong-panel/operator/fullchain.pem", "/etc/tong-panel/operator/privkey.pem")
	if op.TLSCertPath != "/etc/tong-panel/operator/fullchain.pem" || op.TLSKeyPath != "/etc/tong-panel/operator/privkey.pem" {
		t.Fatalf("operator preview must show the operator certificate paths: %+v", op)
	}
	path := filepath.Join(t.TempDir(), "preview.json")
	hash, err := WritePreview(path, pv)
	if err != nil {
		t.Fatalf("WritePreview: %v", err)
	}
	got, err := PreviewHash(path)
	if err != nil || got != hash {
		t.Fatalf("PreviewHash: %q err=%v (want %q)", got, err, hash)
	}
	// Unattended mode: a preview file that does not match this run's
	// preview is refused.
	other := filepath.Join(t.TempDir(), "other.json")
	if _, err := WritePreview(other, BuildPreview("0.2.0", ProfileMinimal, "panel.example.com", nil, 0, false, false, TLSCertFile, TLSKeyFile)); err != nil {
		t.Fatal(err)
	}
	if err := CheckUnattendedPreview(other, hash); err == nil {
		t.Fatalf("stale preview file must be refused")
	}
	if err := CheckUnattendedPreview(path, hash); err != nil {
		t.Fatalf("matching preview file must be accepted: %v", err)
	}
	// Consent: exact phrase only.
	if err := RequestConsent(context.Background(), strings.NewReader("install tong-panel 0.1.0\n"), "0.1.0"); err != nil {
		t.Fatalf("exact consent phrase: %v", err)
	}
	if err := RequestConsent(context.Background(), strings.NewReader("\n"), "0.1.0"); err == nil {
		t.Fatalf("bare Enter must not count as consent")
	}
}

func TestRollbackInverses(t *testing.T) {
	ctx := context.Background()
	j, err := OpenJournal(ctx, filepath.Join(t.TempDir(), "journal.sqlite"), "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	exec := newFakeExec()
	exec.script("dpkg", []string{"--remove", "tong-panel-dev"}, "", "", nil)
	root := t.TempDir()
	file := filepath.Join(root, "to-remove")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	seq1, _ := j.Record(ctx, "s1", "install package", "remove-package tong-panel-dev")
	_ = j.SetState(ctx, seq1, StepVerified, "")
	seq2, _ := j.Record(ctx, "s2", "write file", "remove-file "+file)
	_ = j.SetState(ctx, seq2, StepVerified, "")
	// An unapplied step is skipped by rollback.
	seq3, _ := j.Record(ctx, "s3", "planned only", "remove-file "+filepath.Join(root, "never"))
	_ = seq3
	if err := Rollback(ctx, j, exec); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("rollback must remove the file")
	}
	if !exec.called("dpkg", "--remove", "tong-panel-dev") {
		t.Fatalf("rollback must remove the package")
	}
	steps, _ := j.Steps(ctx)
	for _, s := range steps {
		if s.StepID == "s1" || s.StepID == "s2" {
			if s.State != StepRolledBack {
				t.Fatalf("step %s state = %s, want rolled_back", s.StepID, s.State)
			}
		}
		if s.StepID == "s3" && s.State != StepPlanned {
			t.Fatalf("unapplied step must stay planned, got %s", s.State)
		}
	}
	// Unknown inverse is an error, not a silent skip.
	if err := runInverse(ctx, exec, "explode-thing", ""); err == nil {
		t.Fatalf("unknown inverse must fail")
	}
}
