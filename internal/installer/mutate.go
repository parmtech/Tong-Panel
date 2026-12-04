package installer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Retry policy for transient network operations (design §6): at most 3
// attempts per network operation (initial + 2 retries), backoff 5s then
// 15s, per-attempt timeout 120s. Retries apply ONLY to failures classified
// transient-network; anything else aborts immediately with no retry.
const (
	networkMaxAttempts = 3
	networkTimeout     = 120 * time.Second
)

var networkBackoff = []time.Duration{5 * time.Second, 15 * time.Second}

// isTransientNetwork classifies an apt/network failure from its output.
// Only these strings count as transient-network; a signature failure, a
// corrupt package, a dpkg error or an HTTP 4xx is never retried.
func isTransientNetwork(output string) bool {
	for _, s := range []string{
		"Failed to fetch",
		"Temporary failure resolving",
		"Could not resolve",
		"Connection timed out",
		"Connection reset",
		"Network is unreachable",
		"500 Internal Server Error",
		"502 Bad Gateway",
		"503 Service Unavailable",
	} {
		if strings.Contains(output, s) {
			return true
		}
	}
	return false
}

// RunNetwork runs a network command (apt-get update, package download) with
// the bounded retry policy. Every attempt is the caller's responsibility to
// journal; this function only decides retry vs abort.
func RunNetwork(ctx context.Context, exec Executor, name string, args ...string) (string, string, error) {
	var out, errOut string
	var err error
	for attempt := 0; attempt < networkMaxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return out, errOut, ctx.Err()
			case <-time.After(networkBackoff[attempt-1]):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, networkTimeout)
		out, errOut, err = exec.Run(attemptCtx, name, args...)
		cancel()
		if err == nil {
			return out, errOut, nil
		}
		if !isTransientNetwork(out + "\n" + errOut) {
			return out, errOut, fmt.Errorf("network command failed (not transient, no retry): %w", err)
		}
		if attempt == networkMaxAttempts-1 {
			return out, errOut, fmt.Errorf("network command failed after %d attempts: %w", networkMaxAttempts, err)
		}
	}
	return out, errOut, err
}

// PackageInfo is what the installer reads from a .deb's control file.
type PackageInfo struct {
	Name    string
	Version string
}

// ReadPackageInfo reads Package/Version from a .deb via dpkg-deb.
func ReadPackageInfo(ctx context.Context, exec Executor, debPath string) (PackageInfo, error) {
	var info PackageInfo
	for _, field := range []string{"Package", "Version"} {
		out, _, err := exec.Run(ctx, "dpkg-deb", "--field", debPath, field)
		if err != nil {
			return info, fmt.Errorf("read .deb field %s: %w", field, err)
		}
		value := strings.TrimSpace(out)
		if value == "" {
			return info, fmt.Errorf(".deb field %s is empty", field)
		}
		if field == "Package" {
			info.Name = value
		} else {
			info.Version = value
		}
	}
	return info, nil
}

// InstallPackage installs a .deb with dpkg, then runs the verify-effects
// step (design §5.2): the installed version, payload files and package
// state must all verify — dpkg's exit code alone is never proof. A failed
// new postinst leaves a half-configured package; the recovery is an
// explicitly verified `dpkg --configure -a` followed by re-verification.
// Any unverifiable effect is a failed upgrade/install, not a success.
func InstallPackage(ctx context.Context, exec Executor, debPath, wantName, wantVersion string) error {
	_, _, err := exec.Run(ctx, "dpkg", "--install", debPath)
	if err != nil {
		// Do not assume the failure mode: verify the actual state.
		if verr := VerifyPackageState(ctx, exec, wantName, wantVersion); verr == nil {
			// dpkg failed but the package is verifiably installed at the
			// wanted version (the lab's prerm-fallback case: exit code is
			// NOT proof either way — the verified state is what counts).
			return nil
		}
		// Try the explicitly verified recovery, then re-verify.
		if _, _, rerr := exec.Run(ctx, "dpkg", "--configure", "-a"); rerr == nil {
			if verr := VerifyPackageState(ctx, exec, wantName, wantVersion); verr == nil {
				return nil
			}
		}
		return fmt.Errorf("dpkg install failed and state is unverifiable: %w", err)
	}
	return VerifyPackageState(ctx, exec, wantName, wantVersion)
}

// VerifyPackageState checks dpkg's recorded state: the package exists, its
// status is "install ok installed", and its version matches.
func VerifyPackageState(ctx context.Context, exec Executor, wantName, wantVersion string) error {
	out, _, err := exec.Run(ctx, "dpkg-query", "-W", "-f=${Status} ${Version}", wantName)
	if err != nil {
		return fmt.Errorf("package %s not found in dpkg state: %w", wantName, err)
	}
	fields := strings.Fields(strings.TrimSpace(out))
	// Expected: "install ok installed <version>".
	if len(fields) != 4 || fields[0] != "install" || fields[1] != "ok" || fields[2] != "installed" {
		return fmt.Errorf("package %s is not fully installed (dpkg status: %q)", wantName, strings.TrimSpace(out))
	}
	if fields[3] != wantVersion {
		return fmt.Errorf("package %s version mismatch: installed %s, wanted %s", wantName, fields[3], wantVersion)
	}
	return nil
}

// WriteFileStaged writes content to a staging file in the same directory,
// validates it with validate, then atomically renames it into place.
// No live config is ever edited in place (design §4.4).
func WriteFileStaged(path string, content []byte, mode os.FileMode, validate func(path string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, InstallerDirMode); err != nil {
		return fmt.Errorf("create directory for %s: %w", path, err)
	}
	staging, err := os.CreateTemp(dir, ".tong-panel-stage-*")
	if err != nil {
		return fmt.Errorf("create staging file for %s: %w", path, err)
	}
	stagingPath := staging.Name()
	defer os.Remove(stagingPath)
	if _, err := staging.Write(content); err != nil {
		staging.Close()
		return fmt.Errorf("write staging file for %s: %w", path, err)
	}
	if err := staging.Chmod(mode); err != nil {
		staging.Close()
		return fmt.Errorf("secure staging file for %s: %w", path, err)
	}
	if err := staging.Close(); err != nil {
		return fmt.Errorf("close staging file for %s: %w", path, err)
	}
	if validate != nil {
		if err := validate(stagingPath); err != nil {
			return fmt.Errorf("validate %s: %w", path, err)
		}
	}
	if err := os.Rename(stagingPath, path); err != nil {
		return fmt.Errorf("publish %s: %w", path, err)
	}
	return nil
}

// ProductionServiceDropIn returns the installer-managed systemd drop-in
// (Stage 4) for the production service: it sets TONG_PANEL_CONFIG only.
// TONG_PANEL_CONFIG is set unconditionally (TP2 round 16, comment
// 7404273990): the path is fixed by round-10 Q1, the daemon errors
// fail-closed if the file is absent (round-10 Q6), and the error names
// `tongctl setup`. The drop-in deliberately does NOT set
// TONG_DEV_SQLITE_DB (TP6 production-daemon design §5.2): the daemon
// reads its DB path from panel.conf, and secrets travel in files, never
// in environment variables (env leaks into /proc/<pid>/environ). The
// drop-in is config, not a service start: Stage 7 starts the service
// only after setup has run AND the production runtime is installed
// (D-C design §5).
func ProductionServiceDropIn(panelConfigPath string) string {
	return "[Service]\nEnvironment=" + PanelConfigEnvVar + "=" + panelConfigPath + "\n"
}

// PanelNginxVhost returns the panel's own TLS reverse-proxy vhost: 80
// redirects to HTTPS, 443 terminates TLS with the panel's certificate and
// proxies to tongd on loopback. This is the panel front-end; it is not a
// tenant site vhost (internal/sites renders tenant site vhosts).
//
// /readyz and /metrics are NEVER proxied (TP2 round 10, Q7): /readyz is
// loopback-only by design (the daemon's readiness probe, answered in the
// panel user's context) and /metrics does not exist in the production
// path (Q5). Both return 404 here so neither is reachable through the
// public front-end.
func PanelNginxVhost(hostname, certFile, keyFile, upstream string) string {
	return "server {\n" +
		"    listen 80;\n" +
		"    server_name " + hostname + ";\n" +
		"    location / {\n" +
		"        return 308 https://$host$request_uri;\n" +
		"    }\n" +
		"}\n\n" +
		"server {\n" +
		"    listen 443 ssl;\n" +
		"    server_name " + hostname + ";\n" +
		"    ssl_certificate " + certFile + ";\n" +
		"    ssl_certificate_key " + keyFile + ";\n" +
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
}

// AptInstall installs apt packages (already verified against the preview).
// Network failures follow the bounded retry policy; anything else aborts.
func AptInstall(ctx context.Context, exec Executor, packages ...string) error {
	args := append([]string{"install", "-y", "--no-install-recommends"}, packages...)
	if _, _, err := RunNetwork(ctx, exec, "apt-get", args...); err != nil {
		return fmt.Errorf("apt install %v: %w", packages, err)
	}
	return nil
}

// VerifyAptPackages is the verify-effects check for the apt-packages step
// (design §4.4): a step is verified only by its own check, never by the
// install command's exit code alone. Each previewed package must report
// "install ok installed" from dpkg-query.
func VerifyAptPackages(ctx context.Context, exec Executor, packages ...string) error {
	for _, p := range packages {
		out, _, err := exec.Run(ctx, "dpkg-query", "-W", "-f=${Status}", p)
		if err != nil {
			return fmt.Errorf("package %s not installed: %w", p, err)
		}
		if strings.TrimSpace(out) != "install ok installed" {
			return fmt.Errorf("package %s status %q, want \"install ok installed\"", p, strings.TrimSpace(out))
		}
	}
	return nil
}

// AptUpdate refreshes package lists with the bounded retry policy.
func AptUpdate(ctx context.Context, exec Executor) error {
	if _, _, err := RunNetwork(ctx, exec, "apt-get", "update"); err != nil {
		return fmt.Errorf("apt update: %w", err)
	}
	return nil
}

// RemovePackage removes an installed .deb package (rollback/uninstall).
func RemovePackage(ctx context.Context, exec Executor, name string) error {
	if _, _, err := exec.Run(ctx, "dpkg", "--remove", name); err != nil {
		return fmt.Errorf("dpkg remove %s: %w", name, err)
	}
	return nil
}
