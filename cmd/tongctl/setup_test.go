//go:build linux

package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/auth"
)

// setupPanelDir builds the panel directory the installer (.deb postinst)
// creates: 0700, owned by the given UID. Returns the directory path.
// t.TempDir() itself is group-accessible in this environment, so the
// panel directory is always nested.
func setupPanelDir(t *testing.T, uid int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "panel")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, uid, -1); err != nil {
		t.Fatal(err)
	}
	return dir
}

// setupArgs builds the flag list for a setup run against dir.
func setupArgs(dir, username string) []string {
	return []string{
		"--origin", "https://panel.example.com",
		"--config", filepath.Join(dir, "panel.conf"),
		"--secrets", filepath.Join(dir, "auth-secrets"),
		"--user", username,
		"--db", filepath.Join(dir, "panel.db"),
		"--listen", "127.0.0.1:8090",
	}
}

// printedSecrets extracts the three printed base64 secrets from setup
// output and decodes them.
func printedSecrets(t *testing.T, output string) map[string][]byte {
	t.Helper()
	found := make(map[string][]byte)
	for _, line := range strings.Split(output, "\n") {
		for _, key := range []string{"limiter_secret", "totp_key", "recovery_pepper"} {
			if strings.HasPrefix(line, key+" = ") {
				raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(line, key+" = ")))
				if err != nil {
					t.Fatalf("printed %s is not base64: %v", key, err)
				}
				found[key] = raw
			}
		}
	}
	if len(found) != 3 {
		t.Fatalf("setup output printed %d secrets, want 3", len(found))
	}
	return found
}

func TestLocalPanelSetupHappyPath(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := setupPanelDir(t, os.Geteuid())
	var output bytes.Buffer
	if err := localPanelSetup(setupArgs(dir, current.Username), &output); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "panel.conf")
	secretsPath := filepath.Join(dir, "auth-secrets")
	for _, path := range []string{configPath, secretsPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", path, info.Mode().Perm())
		}
	}
	if !strings.Contains(output.String(), "Record these three secrets offline NOW") {
		t.Fatal("setup output does not carry the offline-copy instruction")
	}
	// The printed secrets must be exactly the ones in the files.
	printed := printedSecrets(t, output.String())
	loaded, err := auth.LoadPanelConfig(configPath, os.Geteuid())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(loaded.Auth.LimiterSecret, printed["limiter_secret"]) ||
		!bytes.Equal(loaded.Auth.TOTPKey, printed["totp_key"]) ||
		!bytes.Equal(loaded.Auth.RecoveryPepper, printed["recovery_pepper"]) {
		t.Fatal("printed secrets do not match the loaded secrets")
	}
	if loaded.Auth.PublicOrigin != "https://panel.example.com" || loaded.DatabasePath != filepath.Join(dir, "panel.db") || loaded.ListenAddress != "127.0.0.1:8090" {
		t.Fatalf("loaded config = %+v", loaded)
	}
	// A second run refuses: both files already exist.
	var second bytes.Buffer
	if err := localPanelSetup(setupArgs(dir, current.Username), &second); err == nil {
		t.Fatal("second setup run was accepted")
	}
	if strings.Contains(second.String(), "limiter_secret = ") {
		t.Fatal("refused setup run printed a secret")
	}
}

// TestLocalPanelSetupChownsToPanelUser exercises the production path:
// root creates the files and chowns them to a different panel user.
// (nobody is the conventional unprivileged UID on Debian.)
func TestLocalPanelSetupChownsToPanelUser(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no nobody user on this host")
	}
	uid, err := strconv.Atoi(nobody.Uid)
	if err != nil {
		t.Fatal(err)
	}
	dir := setupPanelDir(t, uid)
	var output bytes.Buffer
	if err := localPanelSetup(setupArgs(dir, "nobody"), &output); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "panel.conf"), filepath.Join(dir, "auth-secrets")} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := fileOwnerUID(info)
		if err != nil {
			t.Fatal(err)
		}
		if owner != uid {
			t.Fatalf("%s owned by UID %d, want %d", path, owner, uid)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", path, info.Mode().Perm())
		}
	}
	// The loader accepts the files as the panel user.
	if _, err := auth.LoadPanelConfig(filepath.Join(dir, "panel.conf"), uid); err != nil {
		t.Fatal(err)
	}
}

func TestLocalPanelSetupRefusals(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string) []string
	}{
		{
			name: "no opt-in",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "")
				return setupArgs(dir, current.Username)
			},
		},
		{
			name: "missing origin",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "yes")
				args := setupArgs(dir, current.Username)
				return append(args[:0], args[2:]...)
			},
		},
		{
			name: "http origin",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "yes")
				args := setupArgs(dir, current.Username)
				args[1] = "http://panel.example.com"
				return args
			},
		},
		{
			name: "origin with path",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "yes")
				args := setupArgs(dir, current.Username)
				args[1] = "https://panel.example.com/app"
				return args
			},
		},
		{
			name: "wildcard listen",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "yes")
				args := setupArgs(dir, current.Username)
				args[11] = "0.0.0.0:8090"
				return args
			},
		},
		{
			name: "unknown panel user",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "yes")
				return setupArgs(dir, "no-such-panel-user-xyz")
			},
		},
		{
			name: "config already exists",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "yes")
				if err := os.WriteFile(filepath.Join(dir, "panel.conf"), []byte("existing\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return setupArgs(dir, current.Username)
			},
		},
		{
			name: "secrets already exist",
			setup: func(t *testing.T, dir string) []string {
				t.Setenv(setupOptInEnv, "yes")
				if err := os.WriteFile(filepath.Join(dir, "auth-secrets"), []byte("existing\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return setupArgs(dir, current.Username)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupPanelDir(t, os.Geteuid())
			var output bytes.Buffer
			if err := localPanelSetup(tc.setup(t, dir), &output); err == nil {
				t.Fatalf("setup accepted %s", tc.name)
			}
			if strings.Contains(output.String(), "limiter_secret = ") {
				t.Fatalf("refused setup (%s) printed a secret", tc.name)
			}
			// A refused run writes nothing (the pre-existing file in
			// the already-exists cases is the only file present).
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() == "panel.conf" || entry.Name() == "auth-secrets" {
					content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
					if err != nil {
						t.Fatal(err)
					}
					if string(content) != "existing\n" {
						t.Fatalf("refused setup (%s) overwrote %s", tc.name, entry.Name())
					}
				}
			}
		})
	}
}

func TestLocalPanelSetupRefusesMissingOrUnsafeParent(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("missing parent", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "no-such-dir")
		var output bytes.Buffer
		if err := localPanelSetup(setupArgs(dir, current.Username), &output); err == nil {
			t.Fatal("setup accepted a missing parent directory")
		}
	})
	t.Run("group-accessible parent", func(t *testing.T) {
		dir := setupPanelDir(t, os.Geteuid())
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		if err := localPanelSetup(setupArgs(dir, current.Username), &output); err == nil {
			t.Fatal("setup accepted a group-accessible parent directory")
		}
	})
	t.Run("parent owned by another user", func(t *testing.T) {
		nobody, err := user.Lookup("nobody")
		if err != nil {
			t.Skip("no nobody user on this host")
		}
		uid, err := strconv.Atoi(nobody.Uid)
		if err != nil {
			t.Fatal(err)
		}
		dir := setupPanelDir(t, uid)
		var output bytes.Buffer
		if err := localPanelSetup(setupArgs(dir, current.Username), &output); err == nil {
			t.Fatal("setup accepted a parent directory owned by another user")
		}
	})
}

func TestWritePanelSetupFileRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "panel.conf")
	if err := writePanelSetupFile(path, []byte("public_origin = https://panel.example.com\n"), os.Geteuid()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("written file mode = %v, err = %v", info.Mode(), err)
	}
	if err := writePanelSetupFile(path, []byte("public_origin = https://other.example.com\n"), os.Geteuid()); err == nil {
		t.Fatal("second write to the same path was accepted")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "panel.example.com") {
		t.Fatal("refused write overwrote the file")
	}
}

// setupVhostFixture renders the installer's PanelNginxVhost shape for
// panel.example.com with the given upstream, in the fixture dir. The
// certificate paths are text only (setup's re-render never reads
// them); the file is 0644, root-owned, like the installer's Stage 4
// output.
func setupVhostFixture(t *testing.T, dir, upstream string) string {
	t.Helper()
	path := filepath.Join(dir, "tong-panel")
	content := "server {\n" +
		"    listen 80;\n" +
		"    server_name panel.example.com;\n" +
		"    location / {\n" +
		"        return 308 https://$host$request_uri;\n" +
		"    }\n" +
		"}\n\n" +
		"server {\n" +
		"    listen 443 ssl;\n" +
		"    server_name panel.example.com;\n" +
		"    ssl_certificate " + filepath.Join(dir, "panel.crt") + ";\n" +
		"    ssl_certificate_key " + filepath.Join(dir, "panel.key") + ";\n" +
		"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
		"    ssl_session_tickets off;\n" +
		"    location = /readyz {\n" +
		"        return 404;\n" +
		"    }\n" +
		"    location = /metrics {\n" +
		"        return 404;\n" +
		"    }\n" +
		"    location / {\n" +
		"        proxy_pass http://" + upstream + ";\n" +
		"        proxy_set_header Host $host;\n" +
		"        proxy_set_header X-Forwarded-Proto https;\n" +
		"    }\n" +
		"}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// setupArgsVhost builds setup flags with an explicit vhost + listen
// address (setupArgs fixes --listen at index 11).
func setupArgsVhost(dir, username, vhostPath, listen string) []string {
	args := setupArgs(dir, username)
	args[11] = listen
	return append(args, "--vhost", vhostPath)
}

// TestLocalPanelSetupRerendersVhostUpstream covers Q8 Q5 (TP2 round 43,
// Comment C): the vhost upstream follows the listen_address setup
// writes into panel.conf.
func TestLocalPanelSetupRerendersVhostUpstream(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("non-default listen rewrites the upstream", func(t *testing.T) {
		dir := setupPanelDir(t, os.Geteuid())
		vhostPath := setupVhostFixture(t, dir, "127.0.0.1:8090")
		origVhost, err := os.ReadFile(vhostPath)
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		if err := localPanelSetup(setupArgsVhost(dir, current.Username, vhostPath, "127.0.0.1:9090"), &output); err != nil {
			t.Fatal(err)
		}
		// panel.conf records the new address...
		loaded, err := auth.LoadPanelConfig(filepath.Join(dir, "panel.conf"), os.Geteuid())
		if err != nil {
			t.Fatal(err)
		}
		if loaded.ListenAddress != "127.0.0.1:9090" {
			t.Fatalf("listen_address = %s, want 127.0.0.1:9090", loaded.ListenAddress)
		}
		// ...and the vhost upstream follows it, and nothing else changed.
		after, err := os.ReadFile(vhostPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(after), "proxy_pass http://127.0.0.1:9090;") {
			t.Fatalf("vhost upstream was not re-rendered:\n%s", after)
		}
		if strings.Contains(string(after), "proxy_pass http://127.0.0.1:8090;") {
			t.Fatal("vhost still carries the old upstream")
		}
		before := strings.Split(string(origVhost), "\n")
		afterLines := strings.Split(string(after), "\n")
		if len(before) != len(afterLines) {
			t.Fatalf("vhost line count changed: %d -> %d", len(before), len(afterLines))
		}
		changed := 0
		for i := range before {
			if before[i] != afterLines[i] {
				changed++
				if !strings.Contains(afterLines[i], "proxy_pass http://127.0.0.1:9090;") {
					t.Fatalf("vhost line %d changed unexpectedly: %q", i, afterLines[i])
				}
			}
		}
		if changed != 1 {
			t.Fatalf("vhost changed %d lines, want exactly 1", changed)
		}
		if !strings.Contains(output.String(), "re-rendered to http://127.0.0.1:9090") {
			t.Fatalf("setup output does not name the re-render:\n%s", output.String())
		}
	})
	t.Run("default listen leaves the vhost unchanged", func(t *testing.T) {
		dir := setupPanelDir(t, os.Geteuid())
		vhostPath := setupVhostFixture(t, dir, "127.0.0.1:8090")
		origVhost, err := os.ReadFile(vhostPath)
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		if err := localPanelSetup(setupArgsVhost(dir, current.Username, vhostPath, "127.0.0.1:8090"), &output); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(vhostPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(origVhost, after) {
			t.Fatal("default listen rewrote the vhost")
		}
		if !strings.Contains(output.String(), "already http://127.0.0.1:8090 — unchanged") {
			t.Fatalf("setup output does not name the unchanged upstream:\n%s", output.String())
		}
	})
	t.Run("missing vhost is a note, not a refusal", func(t *testing.T) {
		dir := setupPanelDir(t, os.Geteuid())
		vhostPath := filepath.Join(dir, "no-such-vhost")
		var output bytes.Buffer
		if err := localPanelSetup(setupArgsVhost(dir, current.Username, vhostPath, "127.0.0.1:9090"), &output); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), "Vhost not found") {
			t.Fatalf("setup output does not name the missing vhost:\n%s", output.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "panel.conf")); err != nil {
			t.Fatal("setup with a missing vhost did not write panel.conf")
		}
	})
	t.Run("non-loopback upstream fails closed and cleans up", func(t *testing.T) {
		dir := setupPanelDir(t, os.Geteuid())
		vhostPath := setupVhostFixture(t, dir, "203.0.113.7:8090")
		var output bytes.Buffer
		err := localPanelSetup(setupArgsVhost(dir, current.Username, vhostPath, "127.0.0.1:9090"), &output)
		if err == nil {
			t.Fatal("setup accepted a vhost with a non-loopback upstream")
		}
		if !strings.Contains(err.Error(), "not a loopback") {
			t.Fatalf("setup error does not name the upstream problem: %v", err)
		}
		// The failed run leaves nothing behind, so it is re-runnable.
		for _, name := range []string{"panel.conf", "auth-secrets"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("failed setup left %s behind", name)
			}
		}
		if strings.Contains(output.String(), "limiter_secret = ") {
			t.Fatal("refused setup printed a secret")
		}
	})
}

// TestRerenderVhostUpstreamFailsClosedOnBadConfig covers the Q8 Q5
// fail-closed rule: a missing or unreadable panel.conf must fail
// closed and leave the vhost untouched — never written with a stale
// upstream.
func TestRerenderVhostUpstreamFailsClosedOnBadConfig(t *testing.T) {
	t.Setenv(setupOptInEnv, "yes")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// A valid setup first, so there is a real config + vhost to work from.
	dir := setupPanelDir(t, os.Geteuid())
	vhostPath := setupVhostFixture(t, dir, "127.0.0.1:8090")
	var output bytes.Buffer
	if err := localPanelSetup(setupArgsVhost(dir, current.Username, vhostPath, "127.0.0.1:8090"), &output); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "panel.conf")
	origVhost, err := os.ReadFile(vhostPath)
	if err != nil {
		t.Fatal(err)
	}
	checkUntouched := func(t *testing.T) {
		t.Helper()
		after, err := os.ReadFile(vhostPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(origVhost, after) {
			t.Fatal("failed re-render changed the vhost")
		}
	}
	t.Run("missing panel.conf", func(t *testing.T) {
		if _, err := rerenderVhostUpstream(filepath.Join(dir, "no-such.conf"), os.Geteuid(), vhostPath); err == nil {
			t.Fatal("re-render accepted a missing panel.conf")
		}
		checkUntouched(t)
	})
	t.Run("malformed panel.conf", func(t *testing.T) {
		badPath := filepath.Join(dir, "bad.conf")
		if err := os.WriteFile(badPath, []byte("not_a_key = x\nlisten_address = 127.0.0.1:9090\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := rerenderVhostUpstream(badPath, os.Geteuid(), vhostPath); err == nil {
			t.Fatal("re-render accepted a malformed panel.conf")
		}
		checkUntouched(t)
	})
	t.Run("vhost with no proxy_pass line", func(t *testing.T) {
		emptyVhost := filepath.Join(dir, "empty-vhost")
		if err := os.WriteFile(emptyVhost, []byte("server {\n    listen 443 ssl;\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := rerenderVhostUpstream(configPath, os.Geteuid(), emptyVhost); err == nil {
			t.Fatal("re-render accepted a vhost with no proxy_pass line")
		}
	})
	t.Run("vhost with two proxy_pass lines", func(t *testing.T) {
		twoVhost := filepath.Join(dir, "two-vhost")
		if err := os.WriteFile(twoVhost, []byte("server {\n    location / {\n        proxy_pass http://127.0.0.1:8090;\n    }\n    location /x {\n        proxy_pass http://127.0.0.1:8091;\n    }\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := rerenderVhostUpstream(configPath, os.Geteuid(), twoVhost); err == nil {
			t.Fatal("re-render accepted a vhost with two proxy_pass lines")
		}
	})
}
