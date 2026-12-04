package main

import (
	"context"
	"encoding/base64"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeGateFixture writes a valid panel.conf + auth-secrets pair (0600,
// owned by the test user) and returns the config path.
func writeGateFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "auth-secrets")
	encode := func(b byte) string {
		raw := make([]byte, 32)
		for i := range raw {
			raw[i] = b
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	secrets := "limiter_secret = " + encode(0x11) + "\n" +
		"totp_key = " + encode(0x22) + "\n" +
		"recovery_pepper = " + encode(0x33) + "\n"
	if err := os.WriteFile(secretsPath, []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "panel.conf")
	config := "public_origin = https://panel.example.com\n" +
		"database_path = /var/lib/tong-panel/panel.db\n" +
		"listen_address = 127.0.0.1:8090\n" +
		"secrets_file = " + secretsPath + "\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestPanelConfigMissingNamesSetup(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "must-not-create-journal")
	t.Setenv("TONG_DATA_DIR", dataDir)
	t.Setenv("TONG_PANEL_CONFIG", filepath.Join(root, "no-such-panel.conf"))
	t.Setenv("TONG_DEV_LISTEN_ADDR", "")
	t.Setenv("TONG_DEV_TOKEN", "")
	t.Setenv("TONG_DEV_SQLITE_DB", "")
	t.Setenv("TONG_DEV_RUN_NOOP_WORKER", "")
	err := runDevelopmentDaemon(context.Background(), log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("daemon started without a panel config")
	}
	if !strings.Contains(err.Error(), "tongctl setup") {
		t.Fatalf("missing-config error does not name tongctl setup: %v", err)
	}
	if _, statErr := os.Stat(dataDir); !os.IsNotExist(statErr) {
		t.Fatal("missing-config gate created state before failing")
	}
}

func TestPanelConfigInvalidFailsClosed(t *testing.T) {
	configPath := writeGateFixture(t)
	// Corrupt the config: a non-HTTPS origin must fail the loader.
	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(content), "https://panel.example.com", "http://panel.example.com", 1)
	if err := os.WriteFile(configPath, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TONG_PANEL_CONFIG", configPath)
	t.Setenv("TONG_DEV_LISTEN_ADDR", "")
	t.Setenv("TONG_DEV_TOKEN", "")
	t.Setenv("TONG_DEV_SQLITE_DB", "")
	t.Setenv("TONG_DEV_RUN_NOOP_WORKER", "")
	err = runDevelopmentDaemon(context.Background(), log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("daemon started with an invalid panel config")
	}
	if strings.Contains(err.Error(), "not yet implemented") {
		t.Fatalf("invalid config was reported as the unwired path instead of the validation failure: %v", err)
	}
}
