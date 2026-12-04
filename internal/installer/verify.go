package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Verifier checks a release's detached signature against a trusted keyring.
// The production implementation shells out to gpgv (the same verifier the
// clean-VM harness uses); tests inject a fake. A signature is verified
// before any checksum is trusted: a tampered package plus a tampered
// checksum file would pass a checksum-only check.
type Verifier interface {
	// VerifySignature verifies that sig is a valid detached signature of
	// dataFile made by a key in keyringFile. It returns nil only on a valid
	// signature from a trusted key.
	VerifySignature(ctx context.Context, dataFile, sigFile, keyringFile string) error
}

// GPGVVerifier verifies OpenPGP detached signatures with gpgv, using an
// empty homedir so no stray key from the operator's default keyring can
// count — only keys in the keyring file. Assumption (to revisit when
// ADR-008 custody is decided): OpenPGP detached signatures, gpgv.
type GPGVVerifier struct {
	Exec Executor
}

func (v GPGVVerifier) VerifySignature(ctx context.Context, dataFile, sigFile, keyringFile string) error {
	if v.Exec == nil {
		return errors.New("gpgv verifier needs an executor")
	}
	homedir, err := os.MkdirTemp("", "tong-installer-gnupg-*")
	if err != nil {
		return fmt.Errorf("create gpgv homedir: %w", err)
	}
	defer os.RemoveAll(homedir)
	if err := os.Chmod(homedir, 0o700); err != nil {
		return fmt.Errorf("secure gpgv homedir: %w", err)
	}
	_, _, err = v.Exec.Run(ctx, "gpgv",
		"--homedir", homedir, "--keyring", keyringFile, sigFile, dataFile)
	if err != nil {
		return fmt.Errorf("release signature verification failed: %w", err)
	}
	return nil
}

// ReleaseArtifacts are the files Stage 1 verifies.
type ReleaseArtifacts struct {
	PackagePath   string // the .deb
	ChecksumsPath string // signed checksum file listing the package
	SignaturePath string // detached signature of the checksum file
	KeyringPath   string // trusted signing keyring
	Version       string // the version the operator asked for (tag)
}

// sha256File returns the hex SHA-256 of a file.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyRelease is Stage 1 (design §4.1). Before any elevated execution and
// before any file is written outside a disposable staging directory, it
// verifies, in order: (a) the release signature against the trusted signing
// keyring, (b) the checksum of every artifact against the signed checksum
// file, (c) that the version matches the tag the operator asked for (no
// silent substitution of "latest"). Any verification failure aborts with
// the exact artifact, expected vs actual hash/signature status and the key
// involved — never a generic "verification failed".
//
// When DevUnsigned is set, the signature check is skipped — but only for an
// interactive development install: the caller must refuse it in unattended
// mode, print the unsigned warning, and journal it. Signing comes later
// under ADR-008 custody; until then there is no signed release to verify.
func VerifyRelease(ctx context.Context, rel ReleaseArtifacts, v Verifier, devUnsigned bool) (packageName string, err error) {
	for _, p := range []string{rel.PackagePath, rel.ChecksumsPath} {
		if _, statErr := os.Stat(p); statErr != nil {
			return "", fmt.Errorf("release artifact missing: %s: %w", p, statErr)
		}
	}
	if strings.TrimSpace(rel.Version) == "" {
		return "", errors.New("release version is required (no silent substitution of \"latest\")")
	}
	if !devUnsigned {
		if v == nil {
			return "", errors.New("release signature verification requires a verifier")
		}
		if _, statErr := os.Stat(rel.SignaturePath); statErr != nil {
			return "", fmt.Errorf("release signature missing: %s: %w", rel.SignaturePath, statErr)
		}
		if _, statErr := os.Stat(rel.KeyringPath); statErr != nil {
			return "", fmt.Errorf("signing keyring missing: %s: %w", rel.KeyringPath, statErr)
		}
		if err := v.VerifySignature(ctx, rel.ChecksumsPath, rel.SignaturePath, rel.KeyringPath); err != nil {
			return "", err
		}
	}
	// (b) checksums: every line "hex  filename" in the signed checksum file
	// must match the file it names. The package entry must be present.
	checksums, err := os.ReadFile(rel.ChecksumsPath)
	if err != nil {
		return "", fmt.Errorf("read checksum file: %w", err)
	}
	packageSeen := false
	for _, line := range strings.Split(string(checksums), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", fmt.Errorf("malformed checksum line: %q", line)
		}
		want, name := fields[0], fields[1]
		name = strings.TrimPrefix(name, "*")
		// Entries are resolved relative to the checksum file's directory
		// (the harness guarantees package and checksum file are together).
		actual, hashErr := sha256File(checksumEntryPath(rel.ChecksumsPath, name))
		if hashErr != nil {
			return "", fmt.Errorf("checksum for %s: %w", name, hashErr)
		}
		if actual != want {
			return "", fmt.Errorf("checksum mismatch for %s: expected %s, actual %s", name, want, actual)
		}
		if sameFile(name, rel.PackagePath) {
			packageSeen = true
		}
	}
	if !packageSeen {
		return "", fmt.Errorf("checksum file does not list the package %s", rel.PackagePath)
	}
	// (c) version: the package file name must carry the requested version.
	// (The .deb control Version is checked again at install time via dpkg.)
	if !strings.Contains(packageBase(rel.PackagePath), rel.Version) {
		return "", fmt.Errorf("version mismatch: package %s does not carry requested version %s",
			packageBase(rel.PackagePath), rel.Version)
	}
	return packageBase(rel.PackagePath), nil
}

func checksumEntryPath(checksumsPath, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(filepath.Dir(checksumsPath), name)
}

func packageBase(path string) string { return filepath.Base(path) }

func sameFile(name, path string) bool {
	return name == filepath.Base(path) || name == path
}
