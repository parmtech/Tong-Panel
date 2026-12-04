package installer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestGPGVVerifierLive exercises the real signature path end to end: a
// fresh key signs the checksum file, gpgv verifies it against the exported
// keyring, and a tampered checksum file fails verification. Skipped when
// gpg/gpgv are not installed.
func TestGPGVVerifierLive(t *testing.T) {
	if _, err := exec.LookPath("gpg"); err != nil {
		t.Skip("gpg not installed")
	}
	if _, err := exec.LookPath("gpgv"); err != nil {
		t.Skip("gpgv not installed")
	}
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "gnupg")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("gpg", args...)
		cmd.Env = append(os.Environ(), "GNUPGHOME="+home)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("gpg %v: %v\n%s", args, err, out)
		}
	}
	run("--batch", "--pinentry-mode", "loopback", "--passphrase", "",
		"--quick-gen-key", "Tong Test <test@example.invalid>", "ed25519", "sign", "0")
	dir := t.TempDir()
	pkg, checksums, _, _ := writeReleaseFiles(t, dir)
	sig := filepath.Join(dir, "SHA256SUMS.sig")
	keyring := filepath.Join(dir, "keyring.gpg")
	run("--batch", "--yes", "--output", keyring, "--export")
	run("--batch", "--yes", "--pinentry-mode", "loopback", "--passphrase", "",
		"--detach-sign", "--output", sig, checksums)
	v := GPGVVerifier{Exec: RealExecutor{}}
	if err := v.VerifySignature(ctx, checksums, sig, keyring); err != nil {
		t.Fatalf("live gpgv verification: %v", err)
	}
	// Tamper the checksum file: the same signature must now fail.
	if err := os.WriteFile(checksums, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.VerifySignature(ctx, checksums, sig, keyring); err == nil {
		t.Fatalf("gpgv must fail on a tampered checksum file")
	}
	_ = pkg
}
