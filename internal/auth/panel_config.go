// Panel configuration loader — strict key=value config + secrets files
// (TP2 round 10 Q1/Q6, round 16 Comment D; design draft §3).
//
// The daemon reads /etc/tong-panel/panel.conf (via TONG_PANEL_CONFIG) and
// the secrets file it names, and refuses to start on any problem. `tongctl
// setup` writes both files and verifies them through this same loader, so
// the writer and the reader can never drift apart.
//
// Strictness is the point: one `key = value` per line, `#` comments, no
// includes, no environment interpolation, unknown keys rejected, duplicate
// keys rejected, values length-bounded, LF line endings only. Both files
// must be regular files owned by the expected UID and not accessible by
// group or others. No secret value ever appears in an error.
package auth

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

// maxPanelConfigValueLength bounds every config/secrets value. Origins,
// paths and base64 secrets are all far shorter; the bound exists so a
// hostile or corrupted file cannot smuggle an unbounded value past the
// parser.
const maxPanelConfigValueLength = 4096

// PanelSecrets are the three 32-byte secrets the operator holds (C5): the
// limiter HMAC secret, the TOTP encryption key and the recovery-code
// pepper. They live only in the secrets file, never in panel.conf, SQLite
// or backups.
type PanelSecrets struct {
	LimiterSecret  [32]byte
	TOTPKey        [32]byte
	RecoveryPepper [32]byte
}

// PanelConfig is a validated panel configuration: the production auth
// config plus the daemon's own paths. Auth is never nil-validated on its
// own here — LoadPanelConfig calls ProductionAuthConfig.Validate, so a
// returned config is ready to serve from. TLSCertPath/TLSKeyPath are
// empty when the panel has no TLS certificate configured (setup
// writes them from the install journal's stage5-tls record or from
// verified flags; the daemon fails closed at startup if they are
// absent on a production install — that decision is the daemon's,
// not the loader's, so the loader only checks they are absolute
// paths when present, never their existence or content).
type PanelConfig struct {
	Auth          ProductionAuthConfig
	DatabasePath  string
	ListenAddress string
	SecretsFile   string
	TLSCertPath   string
	TLSKeyPath    string
}

// panelConfigKeys is the exact key set panel.conf may contain.
var panelConfigKeys = map[string]bool{
	"public_origin":   true,
	"trusted_proxies": true,
	"database_path":   true,
	"listen_address":  true,
	"secrets_file":    true,
	"panel_tls_cert":  true,
	"panel_tls_key":   true,
}

// panelSecretKeys is the exact key set the secrets file may contain.
var panelSecretKeys = map[string]bool{
	"limiter_secret":  true,
	"totp_key":        true,
	"recovery_pepper": true,
}

// LoadPanelConfig reads, strictly parses and validates a panel.conf file
// plus the secrets file it names. expectedUID is the UID that must own
// both files (the panel UID; the daemon passes its own euid, `tongctl
// setup` passes the resolved panel UID). Any failure is fail-closed and
// names the gate, never a secret value.
func LoadPanelConfig(path string, expectedUID int) (*PanelConfig, error) {
	values, err := readPanelFile(path, expectedUID, panelConfigKeys)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"public_origin", "database_path", "listen_address", "secrets_file"} {
		if _, ok := values[key]; !ok {
			return nil, fmt.Errorf("panel config %s: missing required key %q", path, key)
		}
	}
	origin, err := ParseConfiguredOrigin(values["public_origin"])
	if err != nil {
		return nil, fmt.Errorf("panel config %s: public origin: %w", path, err)
	}
	var proxies []string
	if raw, ok := values["trusted_proxies"]; ok {
		for _, entry := range strings.Split(raw, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				return nil, fmt.Errorf("panel config %s: trusted_proxies must not contain an empty entry", path)
			}
			proxies = append(proxies, entry)
		}
	}
	if !filepath.IsAbs(values["database_path"]) {
		return nil, fmt.Errorf("panel config %s: database_path must be an absolute path", path)
	}
	listen, err := ParseLoopbackListenAddress(values["listen_address"])
	if err != nil {
		return nil, fmt.Errorf("panel config %s: listen_address: %w", path, err)
	}
	if !filepath.IsAbs(values["secrets_file"]) {
		return nil, fmt.Errorf("panel config %s: secrets_file must be an absolute path", path)
	}
	// The TLS certificate paths are optional (a panel without them
	// has no TLS configured); when present they must be absolute.
	// Their existence and content are the daemon's startup check,
	// not the loader's — the operator-held key is not panel-owned,
	// so no ownership check applies here either.
	for _, key := range []string{"panel_tls_cert", "panel_tls_key"} {
		if raw, ok := values[key]; ok && !filepath.IsAbs(raw) {
			return nil, fmt.Errorf("panel config %s: %s must be an absolute path", path, key)
		}
	}
	secrets, err := LoadPanelSecrets(values["secrets_file"], expectedUID)
	if err != nil {
		return nil, err
	}
	cfg := &PanelConfig{
		Auth: ProductionAuthConfig{
			PublicOrigin:     origin,
			TrustedProxies:   proxies,
			LimiterSecret:    secrets.LimiterSecret[:],
			TOTPKey:          secrets.TOTPKey[:],
			RecoveryPepper:   secrets.RecoveryPepper[:],
			DevTokensAllowed: false,
		},
		DatabasePath:  values["database_path"],
		ListenAddress: listen,
		SecretsFile:   values["secrets_file"],
		TLSCertPath:   values["panel_tls_cert"],
		TLSKeyPath:    values["panel_tls_key"],
	}
	if err := cfg.Auth.Validate(); err != nil {
		return nil, fmt.Errorf("panel config %s: %w", path, err)
	}
	return cfg, nil
}

// LoadPanelSecrets reads, strictly parses and validates a secrets file:
// exactly the three 32-byte secrets, each base64 (standard encoding) on
// its own keyed line, no other content.
func LoadPanelSecrets(path string, expectedUID int) (PanelSecrets, error) {
	var secrets PanelSecrets
	values, err := readPanelFile(path, expectedUID, panelSecretKeys)
	if err != nil {
		return secrets, err
	}
	fields := map[string]*[32]byte{
		"limiter_secret":  &secrets.LimiterSecret,
		"totp_key":        &secrets.TOTPKey,
		"recovery_pepper": &secrets.RecoveryPepper,
	}
	for key, dst := range fields {
		raw, ok := values[key]
		if !ok {
			return secrets, fmt.Errorf("secrets file %s: missing required key %q", path, key)
		}
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return secrets, fmt.Errorf("secrets file %s: key %q is not valid base64", path, key)
		}
		if len(decoded) != 32 {
			return secrets, fmt.Errorf("secrets file %s: key %q must decode to exactly 32 bytes", path, key)
		}
		copy(dst[:], decoded)
	}
	return secrets, nil
}

// ParseLoopbackListenAddress validates a listen address with the same
// policy the development daemon uses: a literal IPv4 loopback address
// only. It never resolves a hostname, selects a wildcard, or accepts
// port 0. The returned value is the canonical form.
func ParseLoopbackListenAddress(value string) (string, error) {
	address, err := netip.ParseAddrPort(value)
	if err != nil || !address.Addr().Is4() || !address.Addr().IsLoopback() || address.Port() == 0 {
		return "", errors.New("listen address must be a loopback IPv4 address with a non-zero port")
	}
	return address.String(), nil
}

// readPanelFile opens a config-family file, checks it is a regular file
// owned by expectedUID and not accessible by group or others, then
// strictly parses its contents. The file is opened once and fstat'd on
// the open descriptor, so the safety check and the read cannot be split
// by a path swap.
func readPanelFile(path string, expectedUID int, allowed map[string]bool) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("panel file %s: %w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("panel file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("panel file %s: must be a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("panel file %s: must not be accessible by group or others", path)
	}
	owner, err := fileOwnerUID(info)
	if err != nil {
		return nil, fmt.Errorf("panel file %s: %w", path, err)
	}
	if owner != expectedUID {
		return nil, fmt.Errorf("panel file %s: must be owned by UID %d", path, expectedUID)
	}
	data, err := readAllPanelFile(file)
	if err != nil {
		return nil, fmt.Errorf("panel file %s: %w", path, err)
	}
	return parseStrictKeyValue(data, allowed)
}

// readAllPanelFile reads the whole file from the already-open descriptor.
func readAllPanelFile(file *os.File) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(file); err != nil {
		return nil, err
	}
	if buf.Len() > 1<<20 {
		return nil, errors.New("file exceeds the 1 MiB panel config limit")
	}
	return buf.Bytes(), nil
}

// parseStrictKeyValue parses one `key = value` per line. `#` starts a
// full-line comment; empty lines are skipped. Unknown keys, duplicate
// keys, missing `=`, empty keys or values, over-long values and CRLF line
// endings are all rejected.
func parseStrictKeyValue(data []byte, allowed map[string]bool) (map[string]string, error) {
	if bytes.ContainsRune(data, '\r') {
		return nil, errors.New("config must use LF line endings")
	}
	values := make(map[string]string)
	for i, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		equals := strings.Index(line, "=")
		if equals < 0 {
			return nil, fmt.Errorf("line %d: expected key = value", i+1)
		}
		key := strings.TrimSpace(line[:equals])
		value := strings.TrimSpace(line[equals+1:])
		if key == "" {
			return nil, fmt.Errorf("line %d: key must not be empty", i+1)
		}
		if value == "" {
			return nil, fmt.Errorf("line %d: value for key %q must not be empty", i+1, key)
		}
		if len(value) > maxPanelConfigValueLength {
			return nil, fmt.Errorf("line %d: value for key %q exceeds the length limit", i+1, key)
		}
		if !allowed[key] {
			return nil, fmt.Errorf("line %d: unknown key %q", i+1, key)
		}
		if _, ok := values[key]; ok {
			return nil, fmt.Errorf("line %d: duplicate key %q", i+1, key)
		}
		values[key] = value
	}
	return values, nil
}
