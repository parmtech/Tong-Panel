package installer

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Profile is an install profile (INSTALLER_SPEC §Profiles).
type Profile string

const (
	// ProfileMinimal is panel + Nginx/PHP + DB choice (SQLite embedded).
	ProfileMinimal Profile = "minimal"
	// ProfileStandard adds optional mail/DNS and backups (off unless selected).
	ProfileStandard Profile = "standard"
	// ProfileAppDeveloper adds Node/Python native runtimes.
	ProfileAppDeveloper Profile = "app-developer"
)

// ValidProfile reports whether p is a known profile.
func ValidProfile(p Profile) bool {
	switch p {
	case ProfileMinimal, ProfileStandard, ProfileAppDeveloper:
		return true
	}
	return false
}

// ProfilePackages returns the apt packages a profile installs, for the OS
// given by id/version. PHP-FPM's package name differs by distro release, so
// it is chosen per OS — never assumed. Unknown OS/version is a refusal, not
// a guess.
func ProfilePackages(p Profile, osID, osVersion string) ([]string, error) {
	php, err := phpPackage(osID, osVersion)
	if err != nil {
		return nil, err
	}
	pkgs := []string{"nginx", php}
	switch p {
	case ProfileMinimal:
		// Panel + Nginx/PHP + DB choice (SQLite is the embedded store).
	case ProfileStandard:
		// Mail/DNS and backups are optional and off unless selected; the
		// base standard install is minimal plus the backup tooling.
		pkgs = append(pkgs, "rsync")
	case ProfileAppDeveloper:
		pkgs = append(pkgs, "nodejs", "python3")
	default:
		return nil, fmt.Errorf("unknown profile %q", p)
	}
	return pkgs, nil
}

func phpPackage(osID, osVersion string) (string, error) {
	switch {
	case osID == "debian" && osVersion == "12":
		return "php8.2-fpm", nil
	case osID == "ubuntu" && osVersion == "24.04":
		return "php8.3-fpm", nil
	default:
		return "", fmt.Errorf("unsupported OS %s %s for profile packages (ADR-005 target matrix only)", osID, osVersion)
	}
}

// ProfileDataBytes is the profile's estimated data write (DB, configs,
// logs) used for the disk reserve. Provisional until the smallest-VM
// benchmark confirms it.
func ProfileDataBytes(p Profile) uint64 {
	switch p {
	case ProfileAppDeveloper:
		return 2 << 30 // 2 GiB
	case ProfileStandard:
		return 1 << 30 // 1 GiB
	default:
		return 512 << 20 // 512 MiB
	}
}

// Preview is the exact change preview (design §4.3): every package, system
// user, service, config file, firewall rule, port and the disk space
// required. It is written to a file and hashed; unattended mode requires
// the operator-supplied preview file to hash-match the preview generated
// in this run, so the approval cannot drift from the facts.
type Preview struct {
	Version      string   `json:"version"`
	Profile      Profile  `json:"profile"`
	Hostname     string   `json:"hostname"`
	Packages     []string `json:"packages"`
	SystemUsers  []string `json:"system_users"`
	Services     []string `json:"services_to_start"`
	ConfigFiles  []string `json:"config_files"`
	FirewallRule []string `json:"firewall_rules"`
	Ports        []uint16 `json:"ports"`
	DiskBytes    uint64   `json:"disk_bytes_required"`
	UnsignedDev  bool     `json:"unsigned_dev"`
	// LabOnly is set when the install runs with --lab: the panel will
	// serve a temporary self-signed certificate (TLSCertPath/TLSKeyPath
	// are the installer's TLS files) and the install is marked lab-only.
	LabOnly bool `json:"lab_only"`
	// TLSCertPath/TLSKeyPath are the effective panel certificate + key
	// paths (operator-provided on a production install, the installer's
	// TLS files in lab mode) — the paths the nginx vhost will serve.
	TLSCertPath string `json:"panel_tls_cert"`
	TLSKeyPath  string `json:"panel_tls_key"`
}

// BuildPreview computes the preview for an install. No system users are
// created by the installer (the .deb postinst creates the panel user, TP2
// round 10 Q2); services are started only at Stage 7 (design §4.4) — the
// production service (D-C design §3), never the dev unit; no firewall
// rules are changed by this build (firewall changes are listed in the
// preview, never applied silently — here the list is empty because the
// installer makes none).
func BuildPreview(version string, p Profile, hostname string, packages []string, diskBytes uint64, unsignedDev, lab bool, tlsCertPath, tlsKeyPath string) Preview {
	return Preview{
		Version:      version,
		Profile:      p,
		Hostname:     hostname,
		Packages:     packages,
		SystemUsers:  []string{},
		Services:     []string{ProductionServiceName, "nginx.service"},
		ConfigFiles:  []string{ProductionServiceDropInFile, NginxPanelVhostAvailable},
		FirewallRule: []string{},
		Ports:        []uint16{80, 443},
		DiskBytes:    diskBytes,
		UnsignedDev:  unsignedDev,
		LabOnly:      lab,
		TLSCertPath:  tlsCertPath,
		TLSKeyPath:   tlsKeyPath,
	}
}

// WritePreview writes the preview JSON to path and returns its SHA-256.
func WritePreview(path string, pv Preview) (string, error) {
	data, err := json.MarshalIndent(pv, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode preview: %w", err)
	}
	if err := os.WriteFile(path, data, SecretFileMode); err != nil {
		return "", fmt.Errorf("write preview: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// PreviewHash returns the SHA-256 of a preview file's bytes.
func PreviewHash(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// ConsentPhrase is the exact phrase the operator must type for interactive
// consent (design §4.3): not a bare Enter.
func ConsentPhrase(version string) string {
	return "install tong-panel " + version
}

// RequestConsent reads one line from stdin and requires the exact consent
// phrase. Anything else refuses the install.
func RequestConsent(ctx context.Context, stdin io.Reader, version string) error {
	fmt.Printf("Type the exact phrase to consent: %s\n", ConsentPhrase(version))
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read consent: %w", err)
	}
	if strings.TrimSpace(line) != ConsentPhrase(version) {
		return errors.New("consent refused: exact phrase not typed")
	}
	return nil
}

// CheckUnattendedPreview verifies an operator-supplied preview file hashes
// to the preview generated in this run. Unattended mode never skips
// signature verification or preflight; it only skips the interactive prompt.
func CheckUnattendedPreview(suppliedPath, generatedHash string) error {
	supplied, err := PreviewHash(suppliedPath)
	if err != nil {
		return fmt.Errorf("read supplied preview file: %w", err)
	}
	if supplied != generatedHash {
		return errors.New("supplied preview file does not match the preview generated in this run — regenerate it with --preview-only")
	}
	return nil
}
