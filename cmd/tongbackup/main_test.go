package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/backups"
)

func TestRunEncryptDecryptAndRotateFromExternalKeyFiles(t *testing.T) {
	requireLinux(t)
	dir := t.TempDir()
	keyA := writeKeyFile(t, dir, "key-a", bytes.Repeat([]byte{0x31}, 32), 0o600)
	keyB := writeKeyFile(t, dir, "key-b", bytes.Repeat([]byte{0x93}, 32), 0o400)
	plain := bytes.Repeat([]byte("mariadb tenant dump fixture\n"), 3000)
	backupPath := filepath.Join(dir, "tenant-a.tpbk")
	if err := run([]string{"encrypt", "--tenant", "tenant-a", "--key-file", keyA, "--output", backupPath}, bytes.NewReader(plain), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("encrypt command error = %v", err)
	}
	sealed, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, plain) || bytes.Contains(sealed, []byte("tenant-a")) {
		t.Fatal("backup artifact exposed input or tenant identifier")
	}
	rotatedPath := filepath.Join(dir, "tenant-a-rotated.tpbk")
	if err := run([]string{"rotate", "--tenant", "tenant-a", "--old-key-file", keyA, "--key-file", keyB, "--output", rotatedPath}, bytes.NewReader(sealed), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("rotate command error = %v", err)
	}
	rotated, err := os.ReadFile(rotatedPath)
	if err != nil {
		t.Fatal(err)
	}
	restoredPath := filepath.Join(dir, "restored.sql")
	if err := run([]string{"decrypt", "--tenant", "tenant-a", "--key-file", keyB, "--output", restoredPath}, bytes.NewReader(rotated), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("decrypt command error = %v", err)
	}
	restored, err := os.ReadFile(restoredPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, plain) {
		t.Fatal("decrypt command changed backup contents")
	}
}

func TestRunRejectsInsecureOrMalformedKeyFilesWithoutPublishing(t *testing.T) {
	requireLinux(t)
	dir := t.TempDir()
	unsafeKey := writeKeyFile(t, dir, "world-readable.key", bytes.Repeat([]byte{0x41}, 32), 0o644)
	destination := filepath.Join(dir, "must-not-exist.tpbk")
	var stderr bytes.Buffer
	err := run([]string{"encrypt", "--tenant", "tenant-a", "--key-file", unsafeKey, "--output", destination}, strings.NewReader("secret"), &bytes.Buffer{}, &stderr)
	if err == nil || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("run() error = %v, want insecure key permission denial", err)
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("insecure key created output (Lstat error = %v)", err)
	}
	if strings.Contains(stderr.String(), string(bytes.Repeat([]byte{0x41}, 32))) {
		t.Fatal("stderr exposed key material")
	}
	unreadableKey := writeKeyFile(t, dir, "owner-write-only.key", bytes.Repeat([]byte{0x42}, 32), 0o200)
	err = run([]string{"encrypt", "--tenant", "tenant-a", "--key-file", unreadableKey, "--output", destination}, strings.NewReader("secret"), &bytes.Buffer{}, &stderr)
	if err == nil || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("run() error = %v, want owner-read permission denial", err)
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("owner-write-only key created output (Lstat error = %v)", err)
	}
	shortKey := writeKeyFile(t, dir, "short.key", []byte("too short"), 0o600)
	err = run([]string{"encrypt", "--tenant", "tenant-a", "--key-file", shortKey, "--output", destination}, strings.NewReader("secret"), &bytes.Buffer{}, &stderr)
	if err == nil || !strings.Contains(err.Error(), "exactly 32 bytes") {
		t.Fatalf("run() error = %v, want key length denial", err)
	}
}

func TestRunDoesNotOverwriteAndDoesNotPublishTamperedRestore(t *testing.T) {
	requireLinux(t)
	dir := t.TempDir()
	key := writeKeyFile(t, dir, "key", bytes.Repeat([]byte{0x55}, 32), 0o600)
	path := filepath.Join(dir, "existing.backup")
	if err := os.WriteFile(path, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"encrypt", "--tenant", "tenant-a", "--key-file", key, "--output", path}, strings.NewReader("replacement"), &bytes.Buffer{}, &bytes.Buffer{})
	if !os.IsExist(err) {
		t.Fatalf("encrypt overwrite error = %v, want existing-target denial", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != "preserve" {
		t.Fatalf("existing target changed; content=%q err=%v", contents, err)
	}

	bad := filepath.Join(dir, "bad.tpbk")
	if err := run([]string{"encrypt", "--tenant", "tenant-a", "--key-file", key, "--output", bad}, strings.NewReader("contents"), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	sealed, err := os.ReadFile(bad)
	if err != nil {
		t.Fatal(err)
	}
	sealed[len(sealed)-1] ^= 1
	restored := filepath.Join(dir, "must-not-appear.sql")
	err = run([]string{"decrypt", "--tenant", "tenant-a", "--key-file", key, "--output", restored}, bytes.NewReader(sealed), &bytes.Buffer{}, &bytes.Buffer{})
	if !errors.Is(err, backups.ErrInvalidBackup) {
		t.Fatalf("tampered restore error = %v, want ErrInvalidBackup", err)
	}
	if _, err := os.Lstat(restored); !os.IsNotExist(err) {
		t.Fatalf("tampered restore published plaintext (Lstat error = %v)", err)
	}
}

func requireLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("tongbackup key-file permission checks are Linux-only")
	}
}

func writeKeyFile(t *testing.T, dir, name string, key []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, key, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVerifyCommandDoesNotPublishOrPrintPlaintext(t *testing.T) {
	requireLinux(t)
	dir := t.TempDir()
	key := writeKeyFile(t, dir, "verify.key", bytes.Repeat([]byte{0x43}, 32), 0600)
	var sealed bytes.Buffer
	if err := backups.Encrypt(&sealed, strings.NewReader("sensitive restore fixture"), "tenant-a", bytes.Repeat([]byte{0x43}, 32), backups.Options{}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"verify", "--tenant", "tenant-a", "--key-file", key}
	if err := run(args, bytes.NewReader(sealed.Bytes()), &stdout, &stderr); err != nil {
		t.Fatalf("valid verify: %v", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatal("verify emitted output")
	}
	if err := run([]string{"verify", "--tenant", "tenant-b", "--key-file", key}, bytes.NewReader(sealed.Bytes()), &stdout, &stderr); !errors.Is(err, backups.ErrInvalidBackup) {
		t.Fatalf("wrong tenant: %v", err)
	}
	wrongKey := writeKeyFile(t, dir, "wrong.key", bytes.Repeat([]byte{0x44}, 32), 0600)
	if err := run([]string{"verify", "--tenant", "tenant-a", "--key-file", wrongKey}, bytes.NewReader(sealed.Bytes()), &stdout, &stderr); !errors.Is(err, backups.ErrInvalidBackup) {
		t.Fatalf("wrong key: %v", err)
	}
	tampered := bytes.Clone(sealed.Bytes())
	tampered[len(tampered)-1] ^= 1
	if err := run(args, bytes.NewReader(tampered), &stdout, &stderr); !errors.Is(err, backups.ErrInvalidBackup) {
		t.Fatalf("tampered: %v", err)
	}
	if err := run(args, bytes.NewReader(sealed.Bytes()[:sealed.Len()-1]), &stdout, &stderr); !errors.Is(err, backups.ErrInvalidBackup) {
		t.Fatalf("truncated: %v", err)
	}
	for _, extra := range [][]string{{"--output", filepath.Join(dir, "must-not-exist")}, {"--output="}, {"--old-key-file="}} {
		command := append(append([]string{}, args...), extra...)
		if err := run(command, bytes.NewReader(sealed.Bytes()), &stdout, &stderr); err == nil {
			t.Fatalf("accepted %v", extra)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "must-not-exist")); !os.IsNotExist(err) {
		t.Fatalf("created output: %v", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatal("verify emitted plaintext or diagnostics")
	}
}

func TestVerifyArgumentShapeIsStrictBeforeIO(t *testing.T) {
	for _, args := range [][]string{{}, {"--tenant", "t"}, {"--tenant", "t", "--key-file", "k", "--tenant", "other"}, {"--tenant=t", "--key-file=k", "--output="}, {"--tenant=t", "--key-file=k", "extra"}, {"--tenant=t", "--key-file="}} {
		if err := run(append([]string{"verify"}, args...), nil, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "exactly one") {
			t.Fatalf("args %v: %v", args, err)
		}
	}
	if !validVerifyFlags([]string{"--tenant=t", "-key-file=k"}) {
		t.Fatal("valid explicit flags rejected")
	}
}

type observedBackupStdin struct {
	read bool
}

func (r *observedBackupStdin) Read([]byte) (int, error) {
	r.read = true
	return 0, errors.New("unexpected backup input read")
}

func TestBackupRejectsInvalidOutputBeforeKeyIO(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "reports", "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	previousDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previousDir); err != nil {
			t.Error(err)
		}
	})
	validKey := filepath.Join(dir, "valid.key")
	if err := os.WriteFile(validKey, bytes.Repeat([]byte{0x43}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	badKey := filepath.Join(dir, "short.key")
	if err := os.WriteFile(badKey, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingKey := filepath.Join(dir, "missing.key")
	for _, operation := range []string{"encrypt", "decrypt", "rotate"} {
		for _, keys := range []struct {
			name   string
			newKey string
			oldKey string
		}{
			{"missing new key", missingKey, validKey},
			{"bad new key", badKey, validKey},
			{"missing old key", validKey, missingKey},
			{"bad old key", validKey, badKey},
		} {
			t.Run(operation+"/"+keys.name, func(t *testing.T) {
				for _, output := range []string{"..", "reports/subdir/..", "dest/.", "dest/", "bad\x00name", "bad\x00dir/backup"} {
					args := []string{operation, "--tenant=tenant-a", "--output=" + output, "--key-file", keys.newKey}
					if operation == "rotate" {
						args = append(args, "--old-key-file", keys.oldKey)
					}
					var stdin observedBackupStdin
					err := run(args, &stdin, &bytes.Buffer{}, &bytes.Buffer{})
					if !errors.Is(err, backups.ErrInvalidBackup) {
						t.Errorf("output %q: error = %v, want ErrInvalidBackup before accessing either key", output, err)
					}
					if stdin.read {
						t.Errorf("output %q: command read stdin", output)
					}
				}
			})
		}
		t.Run(operation+"/valid relative output", func(t *testing.T) {
			args := []string{operation, "--tenant=tenant-a", "--output=../backup.tpbk", "--key-file", missingKey}
			if operation == "rotate" {
				args = append(args, "--old-key-file", missingKey)
			}
			var stdin observedBackupStdin
			err := run(args, &stdin, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || errors.Is(err, backups.ErrInvalidBackup) {
				t.Errorf("valid relative output error = %v, want key-file error", err)
			}
			if stdin.read {
				t.Error("command read stdin before key-file error")
			}
		})
	}
	if _, err := os.Lstat("dest"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory-only output created a destination: %v", err)
	}
}

func TestBackupRejectsInvalidTenantBeforeIO(t *testing.T) {
	for _, operation := range []string{"encrypt", "decrypt", "rotate", "verify", "verify-site"} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			args := []string{operation, "--key-file", filepath.Join(dir, "missing.key")}
			if operation != "verify" && operation != "verify-site" {
				args = append(args, "--output", filepath.Join(dir, "output"))
			}
			if operation == "rotate" {
				args = append(args, "--old-key-file", filepath.Join(dir, "missing-old.key"))
			}
			for _, tenant := range []string{"", " ", "tenant/a", strings.Repeat("a", 129)} {
				var stdin observedBackupStdin
				var stdout, stderr bytes.Buffer
				err := run(append(args, "--tenant="+tenant), &stdin, &stdout, &stderr)
				if !errors.Is(err, backups.ErrInvalidTenant) {
					t.Errorf("tenant %q: run() error = %v, want ErrInvalidTenant", tenant, err)
				}
				if stdin.read {
					t.Errorf("tenant %q: command read stdin", tenant)
				}
				if stdout.Len() != 0 || stderr.Len() != 0 {
					t.Errorf("tenant %q: command wrote to stdout or stderr", tenant)
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Errorf("tenant %q left files in the output directory: %v", tenant, entries)
				}
			}
		})
	}
}

func TestBackupArgumentErrorsBeforeIO(t *testing.T) {
	const oldKeyOnlyForRotate = "old-key-file is only valid for rotate"
	for _, tc := range []struct {
		name      string
		operation string
		extraArgs []string
		wantError string
	}{
		{"unknown operation", "unknown", nil, "operation must be encrypt, decrypt, rotate, verify, verify-site, export-site, restore-site-lab, or inspect-restore-lab"},
		{"encrypt with old key", "encrypt", []string{"--old-key-file", "old.key"}, oldKeyOnlyForRotate},
		{"decrypt with old key", "decrypt", []string{"--old-key-file", "old.key"}, oldKeyOnlyForRotate},
		{"encrypt with empty old key flag", "encrypt", []string{"--old-key-file="}, oldKeyOnlyForRotate},
		{"decrypt with empty old key flag", "decrypt", []string{"--old-key-file="}, oldKeyOnlyForRotate},
		{"rotate without old key", "rotate", nil, "old-key-file is required for rotate"},
		{"rotate with empty old key", "rotate", []string{"--old-key-file="}, "old-key-file is required for rotate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "output")
			args := []string{tc.operation, "--tenant", "tenant-a", "--key-file", filepath.Join(dir, "missing.key"), "--output", output}
			var stdin observedBackupStdin
			var stdout, stderr bytes.Buffer
			err := run(append(args, tc.extraArgs...), &stdin, &stdout, &stderr)
			if err == nil || err.Error() != tc.wantError {
				t.Errorf("run() error = %v, want %q", err, tc.wantError)
			}
			if stdin.read {
				t.Error("invalid arguments read stdin")
			}
			if stdout.Len() != 0 || stderr.Len() != 0 {
				t.Error("invalid arguments wrote to stdout or stderr")
			}
			if _, err := os.Lstat(output); !os.IsNotExist(err) {
				t.Errorf("output Lstat error = %v, want absent output", err)
			}
		})
	}
}
