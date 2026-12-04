package auth

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writePanelFixture writes a config + secrets pair into dir, both 0600
// and owned by the test user, and returns their paths. The secrets are
// 32 bytes each of a fixed pattern so the test can assert exact values.
func writePanelFixture(t *testing.T, dir string, configBody, secretsBody string) (string, string) {
	t.Helper()
	configPath := filepath.Join(dir, "panel.conf")
	secretsPath := filepath.Join(dir, "auth-secrets")
	if err := os.WriteFile(configPath, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte(secretsBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, secretsPath
}

func panelSecretsBody(t *testing.T) string {
	t.Helper()
	encode := func(b byte) string {
		raw := make([]byte, 32)
		for i := range raw {
			raw[i] = b
		}
		return base64.StdEncoding.EncodeToString(raw)
	}
	return "limiter_secret = " + encode(0x11) + "\n" +
		"totp_key = " + encode(0x22) + "\n" +
		"recovery_pepper = " + encode(0x33) + "\n"
}

func panelConfigBody(secretsPath string) string {
	return "public_origin = https://panel.example.com\n" +
		"trusted_proxies = 127.0.0.1\n" +
		"database_path = /var/lib/tong-panel/panel.db\n" +
		"listen_address = 127.0.0.1:8090\n" +
		"secrets_file = " + secretsPath + "\n"
}

func TestLoadPanelConfigHappyPath(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "auth-secrets")
	configPath, _ := writePanelFixture(t, dir, panelConfigBody(secretsPath), panelSecretsBody(t))
	cfg, err := LoadPanelConfig(configPath, os.Geteuid())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.PublicOrigin != "https://panel.example.com" {
		t.Fatalf("origin = %q", cfg.Auth.PublicOrigin)
	}
	if len(cfg.Auth.TrustedProxies) != 1 || cfg.Auth.TrustedProxies[0] != "127.0.0.1" {
		t.Fatalf("proxies = %v", cfg.Auth.TrustedProxies)
	}
	if cfg.DatabasePath != "/var/lib/tong-panel/panel.db" || cfg.ListenAddress != "127.0.0.1:8090" || cfg.SecretsFile != secretsPath {
		t.Fatalf("paths = %+v", cfg)
	}
	if cfg.Auth.LimiterSecret[0] != 0x11 || cfg.Auth.TOTPKey[0] != 0x22 || cfg.Auth.RecoveryPepper[0] != 0x33 {
		t.Fatal("loaded secrets do not match the fixture")
	}
	if len(cfg.Auth.LimiterSecret) != 32 || len(cfg.Auth.TOTPKey) != 32 || len(cfg.Auth.RecoveryPepper) != 32 {
		t.Fatal("loaded secrets are not 32 bytes")
	}
	if cfg.Auth.DevTokensAllowed {
		t.Fatal("dev tokens must never be enabled by a loaded config")
	}
}

func TestLoadPanelConfigTLSCertKeys(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "auth-secrets")
	certPath := filepath.Join(dir, "panel.crt")
	keyPath := filepath.Join(dir, "panel.key")
	// Both keys present (absolute paths): they load into the config.
	configPath, _ := writePanelFixture(t, dir,
		panelConfigBody(secretsPath)+
			"panel_tls_cert = "+certPath+"\n"+
			"panel_tls_key = "+keyPath+"\n",
		panelSecretsBody(t))
	cfg, err := LoadPanelConfig(configPath, os.Geteuid())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSCertPath != certPath || cfg.TLSKeyPath != keyPath {
		t.Fatalf("TLS paths = %q %q, want %q %q", cfg.TLSCertPath, cfg.TLSKeyPath, certPath, keyPath)
	}
	// Neither key present: the config loads with empty TLS paths (the
	// daemon fails closed at startup if they are absent on a
	// production install — that decision is the daemon's, not the
	// loader's).
	configPath2, _ := writePanelFixture(t, t.TempDir(), panelConfigBody(secretsPath), panelSecretsBody(t))
	cfg, err = LoadPanelConfig(configPath2, os.Geteuid())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSCertPath != "" || cfg.TLSKeyPath != "" {
		t.Fatalf("TLS paths = %q %q, want empty", cfg.TLSCertPath, cfg.TLSKeyPath)
	}
}

func replaceSecretLine(body, key, value string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, key+" = ") {
			lines[i] = key + " = " + value
		}
	}
	return strings.Join(lines, "\n")
}

func TestLoadPanelConfigRejects(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "auth-secrets")
	goodConfig := panelConfigBody(secretsPath)
	goodSecrets := panelSecretsBody(t)
	cases := map[string]struct {
		config  string
		secrets string
	}{
		"unknown key":            {strings.Replace(goodConfig, "listen_address", "bogus_key", 1), goodSecrets},
		"duplicate key":          {goodConfig + "listen_address = 127.0.0.1:8091\n", goodSecrets},
		"missing required key":   {strings.Replace(goodConfig, "database_path = /var/lib/tong-panel/panel.db\n", "", 1), goodSecrets},
		"missing equals":         {goodConfig + "notakeyvalue\n", goodSecrets},
		"empty value":            {strings.Replace(goodConfig, "trusted_proxies = 127.0.0.1", "trusted_proxies =", 1), goodSecrets},
		"CRLF line endings":      {strings.ReplaceAll(goodConfig, "\n", "\r\n"), goodSecrets},
		"http origin":            {strings.Replace(goodConfig, "https://panel.example.com", "http://panel.example.com", 1), goodSecrets},
		"origin with path":       {strings.Replace(goodConfig, "https://panel.example.com", "https://panel.example.com/app", 1), goodSecrets},
		"bad proxy entry":        {strings.Replace(goodConfig, "127.0.0.1", "not-an-ip", 1), goodSecrets},
		"empty proxy entry":      {strings.Replace(goodConfig, "127.0.0.1", "127.0.0.1,,10.0.0.1", 1), goodSecrets},
		"relative database path": {strings.Replace(goodConfig, "/var/lib/tong-panel/panel.db", "var/lib/tong-panel/panel.db", 1), goodSecrets},
		"relative secrets path":  {strings.Replace(goodConfig, secretsPath, "auth-secrets", 1), goodSecrets},
		"relative tls cert path": {goodConfig + "panel_tls_cert = panel.crt\n", goodSecrets},
		"relative tls key path":  {goodConfig + "panel_tls_key = panel.key\n", goodSecrets},
		"wildcard listen":        {strings.Replace(goodConfig, "127.0.0.1:8090", "0.0.0.0:8090", 1), goodSecrets},
		"hostname listen":        {strings.Replace(goodConfig, "127.0.0.1:8090", "localhost:8090", 1), goodSecrets},
		"port zero listen":       {strings.Replace(goodConfig, "127.0.0.1:8090", "127.0.0.1:0", 1), goodSecrets},
		"missing secret key":     {goodConfig, strings.Replace(goodSecrets, "totp_key = ", "# totp_key = ", 1)},
		"extra secret key":       {goodConfig, goodSecrets + "extra_secret = aGVsbG8=\n"},
		"bad base64 secret":      {goodConfig, strings.Replace(goodSecrets, "totp_key = ", "totp_key = !!!not-base64!!! ", 1)},
		"short secret":           {goodConfig, replaceSecretLine(goodSecrets, "totp_key", base64.StdEncoding.EncodeToString(make([]byte, 31)))},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sub := t.TempDir()
			configPath, _ := writePanelFixture(t, sub, tc.config, tc.secrets)
			if _, err := LoadPanelConfig(configPath, os.Geteuid()); err == nil {
				t.Fatalf("LoadPanelConfig accepted %s", name)
			}
		})
	}
}

func TestLoadPanelConfigRefusesGroupReadableFile(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "auth-secrets")
	configPath, _ := writePanelFixture(t, dir, panelConfigBody(secretsPath), panelSecretsBody(t))
	if err := os.Chmod(configPath, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPanelConfig(configPath, os.Geteuid()); err == nil {
		t.Fatal("group-readable config was accepted")
	}
}

func TestLoadPanelConfigRefusesWrongOwner(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "auth-secrets")
	configPath, _ := writePanelFixture(t, dir, panelConfigBody(secretsPath), panelSecretsBody(t))
	if _, err := LoadPanelConfig(configPath, os.Geteuid()+1); err == nil {
		t.Fatal("config owned by another UID was accepted")
	}
}

func TestLoadPanelConfigMissingFile(t *testing.T) {
	if _, err := LoadPanelConfig(filepath.Join(t.TempDir(), "no-such.conf"), os.Geteuid()); err == nil {
		t.Fatal("missing config was accepted")
	}
}

func TestLoadPanelSecretsAlone(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "auth-secrets")
	if err := os.WriteFile(secretsPath, []byte(panelSecretsBody(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	secrets, err := LoadPanelSecrets(secretsPath, os.Geteuid())
	if err != nil {
		t.Fatal(err)
	}
	if secrets.LimiterSecret[0] != 0x11 || secrets.TOTPKey[0] != 0x22 || secrets.RecoveryPepper[0] != 0x33 {
		t.Fatal("loaded secrets do not match the fixture")
	}
}

func TestParseLoopbackListenAddress(t *testing.T) {
	if got, err := ParseLoopbackListenAddress("127.0.0.1:8090"); err != nil || got != "127.0.0.1:8090" {
		t.Fatalf("valid loopback rejected: %q %v", got, err)
	}
	for _, bad := range []string{"", "0.0.0.0:8090", "localhost:8090", "127.0.0.1:0", "127.0.0.1", "[::1]:8090", "127.0.0.1:8090:1"} {
		if _, err := ParseLoopbackListenAddress(bad); err == nil {
			t.Fatalf("listen address %q was accepted", bad)
		}
	}
}
