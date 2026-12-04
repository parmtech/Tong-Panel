package installer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallPackageVerifyEffects(t *testing.T) {
	ctx := context.Background()
	exec := newFakeExec()
	// dpkg --install fails, but the package IS verifiably installed at the
	// wanted version (the lab's prerm-fallback case): exit code is NOT
	// proof either way — the verified state is what counts.
	exec.script("dpkg", []string{"--install", "/tmp/pkg.deb"}, "", "dpkg: error", errFake)
	exec.script("dpkg-query", []string{"-W", "-f=${Status} ${Version}", "tong-panel-dev"}, "install ok installed 0.1.0", "", nil)
	if err := InstallPackage(ctx, exec, "/tmp/pkg.deb", "tong-panel-dev", "0.1.0"); err != nil {
		t.Fatalf("InstallPackage with verified state after dpkg failure: %v", err)
	}
	// dpkg fails AND the state is unverifiable (half-configured): recovery
	// is attempted, and if it still cannot verify, the install fails.
	exec2 := newFakeExec()
	exec2.script("dpkg", []string{"--install", "/tmp/pkg.deb"}, "", "dpkg: error", errFake)
	exec2.script("dpkg-query", []string{"-W", "-f=${Status} ${Version}", "tong-panel-dev"}, "install ok half-configured 0.1.0", "", nil)
	exec2.script("dpkg", []string{"--configure", "-a"}, "", "", nil)
	if err := InstallPackage(ctx, exec2, "/tmp/pkg.deb", "tong-panel-dev", "0.1.0"); err == nil {
		t.Fatalf("InstallPackage must fail when the state is unverifiable after recovery")
	}
	// Wrong version installed is a failure, not a success.
	exec3 := newFakeExec()
	exec3.script("dpkg", []string{"--install", "/tmp/pkg.deb"}, "", "", nil)
	exec3.script("dpkg-query", []string{"-W", "-f=${Status} ${Version}", "tong-panel-dev"}, "install ok installed 0.2.0", "", nil)
	if err := InstallPackage(ctx, exec3, "/tmp/pkg.deb", "tong-panel-dev", "0.1.0"); err == nil {
		t.Fatalf("InstallPackage must fail on version mismatch")
	}
}

func TestVerifyAptPackages(t *testing.T) {
	// Self-audit S9: stage4-apt-packages was verified by exit code only.
	// Its verify-effects check must query dpkg for every previewed package.
	ctx := context.Background()
	exec := newFakeExec()
	exec.script("dpkg-query", []string{"-W", "-f=${Status}", "nginx"}, "install ok installed", "", nil)
	exec.script("dpkg-query", []string{"-W", "-f=${Status}", "php8.3-fpm"}, "install ok installed", "", nil)
	if err := VerifyAptPackages(ctx, exec, "nginx", "php8.3-fpm"); err != nil {
		t.Fatalf("VerifyAptPackages on installed packages: %v", err)
	}
	// A half-configured package fails the check.
	exec2 := newFakeExec()
	exec2.script("dpkg-query", []string{"-W", "-f=${Status}", "nginx"}, "install ok installed", "", nil)
	exec2.script("dpkg-query", []string{"-W", "-f=${Status}", "php8.3-fpm"}, "install ok half-configured", "", nil)
	if err := VerifyAptPackages(ctx, exec2, "nginx", "php8.3-fpm"); err == nil {
		t.Fatalf("half-configured package must fail VerifyAptPackages")
	}
	// A missing package fails the check.
	exec3 := newFakeExec()
	exec3.script("dpkg-query", []string{"-W", "-f=${Status}", "nginx"}, "install ok installed", "", nil)
	if err := VerifyAptPackages(ctx, exec3, "nginx", "php8.3-fpm"); err == nil {
		t.Fatalf("missing package must fail VerifyAptPackages")
	}
}

func TestIsTransientNetwork(t *testing.T) {
	for _, out := range []string{
		"Failed to fetch http://deb.debian.org 404",
		"Temporary failure resolving 'deb.debian.org'",
		"Connection timed out",
		"503 Service Unavailable",
	} {
		if !isTransientNetwork(out) {
			t.Fatalf("must classify as transient: %q", out)
		}
	}
	for _, out := range []string{
		"dpkg: error processing package",
		"404 Not Found",
		"GPG error: signatures couldn't be verified",
		"corrupt package",
	} {
		if isTransientNetwork(out) {
			t.Fatalf("must NOT classify as transient: %q", out)
		}
	}
}

func TestWriteFileStaged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "config.conf")
	if err := WriteFileStaged(path, []byte("hello\n"), 0o644, nil); err != nil {
		t.Fatalf("WriteFileStaged: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "hello\n" {
		t.Fatalf("staged file content: %q err=%v", data, err)
	}
	// A failing validator must leave the live file untouched.
	if err := WriteFileStaged(path, []byte("bad\n"), 0o644, func(string) error { return errFake }); err == nil {
		t.Fatalf("failing validation must fail the write")
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != "hello\n" {
		t.Fatalf("failed validation must not touch the live file: %q err=%v", data, err)
	}
	// No staging residue is left behind.
	entries, err := os.ReadDir(filepath.Join(dir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tong-panel-stage-") {
			t.Fatalf("staging residue left behind: %s", e.Name())
		}
	}
}

func TestPanelNginxVhost(t *testing.T) {
	vhost := PanelNginxVhost("panel.example.com", "/etc/tong-panel/tls/fullchain.pem", "/etc/tong-panel/tls/privkey.pem", "127.0.0.1:8090")
	for _, want := range []string{
		"listen 80;", "listen 443 ssl;", "server_name panel.example.com;",
		"ssl_certificate /etc/tong-panel/tls/fullchain.pem;",
		"proxy_pass http://127.0.0.1:8090;",
		"return 308 https://$host$request_uri;",
	} {
		if !strings.Contains(vhost, want) {
			t.Fatalf("vhost missing %q:\n%s", want, vhost)
		}
	}
	// TP2 round 10, Q7: nginx must not proxy /readyz or /metrics
	// publicly — both are loopback-only / absent in the production path.
	// They return 404 in the vhost, before the proxy location.
	for _, want := range []string{
		"location = /readyz {", "location = /metrics {", "return 404;",
	} {
		if !strings.Contains(vhost, want) {
			t.Fatalf("vhost must block the loopback-only paths: missing %q:\n%s", want, vhost)
		}
	}
	if strings.Index(vhost, "location = /readyz") > strings.Index(vhost, "proxy_pass") {
		t.Fatalf("the /readyz block must come before the proxy location:\n%s", vhost)
	}
	// D-C design §3: the production drop-in sets TONG_PANEL_CONFIG
	// only — no TONG_DEV_SQLITE_DB (TP6 §5.2: the daemon reads its DB
	// path from panel.conf; secrets travel in files, never in env).
	if got := ProductionServiceDropIn("/etc/tong-panel/panel.conf"); !strings.Contains(got, "TONG_PANEL_CONFIG=/etc/tong-panel/panel.conf") {
		t.Fatalf("drop-in must point the service at its config file (TP2 round 16): %q", got)
	} else if strings.Contains(got, "TONG_DEV_SQLITE_DB") {
		t.Fatalf("drop-in must NOT set TONG_DEV_SQLITE_DB (TP6 §5.2): %q", got)
	}
}

func TestUninstallKeepsDataByDefault(t *testing.T) {
	// The production unit IS installed on this host: create the unit
	// file so the uninstaller stops/disables the production service.
	// (The missing-unit case is TestUninstallToleratesMissingUnit.)
	ctx := context.Background()
	root := t.TempDir()
	writeProductionUnit(t, root)
	exec := newFakeExec()
	exec.script("systemctl", []string{"stop", "tong-panel.service", "nginx.service"}, "", "", nil)
	exec.script("systemctl", []string{"disable", "tong-panel.service"}, "", "", nil)
	exec.script("dpkg-query", []string{"-W", "-f=${Package}", "tong-panel-dev"}, "", "", errFake) // not installed
	exec.script("systemctl", []string{"daemon-reload"}, "", "", nil)
	dataDir := filepath.Join(root, "var/lib/tong-panel")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "panel.db"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(ctx, UninstallOptions{Root: root, Exec: exec}); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	// Default path keeps tenant data.
	if _, err := os.Stat(filepath.Join(dataDir, "panel.db")); err != nil {
		t.Fatalf("default uninstall must keep tenant data: %v", err)
	}
	// Explicit data deletion requires the exact phrase.
	exec2 := newFakeExec()
	exec2.script("systemctl", []string{"stop", "tong-panel.service", "nginx.service"}, "", "", nil)
	exec2.script("systemctl", []string{"disable", "tong-panel.service"}, "", "", nil)
	exec2.script("dpkg-query", []string{"-W", "-f=${Package}", "tong-panel-dev"}, "", "", errFake)
	exec2.script("systemctl", []string{"daemon-reload"}, "", "", nil)
	stdin := strings.NewReader("delete tong-panel data\n")
	if err := Uninstall(ctx, UninstallOptions{Root: root, DeleteData: true, Stdin: stdin, Exec: exec2}); err != nil {
		t.Fatalf("Uninstall --delete-data: %v", err)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("--delete-data must remove the data directory")
	}
	// Wrong phrase refuses.
	if err := Uninstall(ctx, UninstallOptions{Root: root, DeleteData: true, Stdin: strings.NewReader("yes\n"), Exec: newFakeExec()}); err == nil {
		t.Fatalf("wrong confirmation phrase must refuse data deletion")
	}
}

func TestUninstallToleratesMissingUnit(t *testing.T) {
	// TP2 round 25, Comment A (issue #1 comment 7406275651): the
	// uninstaller MUST tolerate a missing production unit on
	// stop/disable — there is nothing to stop, so it proceeds to
	// package removal. The production unit does not exist on any host
	// today (the release package does not exist; the dev package
	// ships only tong-panel-dev.service), so this is the common case,
	// not an edge case. The test proves the uninstall reaches package
	// removal (dpkg-query) and never calls stop/disable for the
	// production service — the previous tests masked this by scripting
	// the stop/disable to succeed on a root with no unit file.
	ctx := context.Background()
	root := t.TempDir()
	dataDir := filepath.Join(root, "var/lib/tong-panel")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "panel.db"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ProductionServiceUnitFile)); !os.IsNotExist(err) {
		t.Fatalf("test root must have no production unit file")
	}
	exec := newFakeExec()
	// nginx is still stopped (it is installed by the .deb); only the
	// production service is skipped.
	exec.script("systemctl", []string{"stop", "nginx.service"}, "", "", nil)
	exec.script("dpkg-query", []string{"-W", "-f=${Package}", "tong-panel-dev"}, "", "", errFake) // not installed
	exec.script("systemctl", []string{"daemon-reload"}, "", "", nil)
	if err := Uninstall(ctx, UninstallOptions{Root: root, Exec: exec}); err != nil {
		t.Fatalf("uninstall with no production unit must succeed: %v", err)
	}
	if exec.called("systemctl", "stop", "tong-panel.service", "nginx.service") {
		t.Fatalf("the uninstaller must not stop a missing production unit")
	}
	if exec.called("systemctl", "disable", "tong-panel.service") {
		t.Fatalf("the uninstaller must not disable a missing production unit")
	}
	if !exec.called("systemctl", "stop", "nginx.service") {
		t.Fatalf("the uninstaller must still stop nginx")
	}
	if !exec.called("dpkg-query", "-W", "-f=${Package}", "tong-panel-dev") {
		t.Fatalf("the uninstaller must reach package removal after the missing unit")
	}
	// Tenant data is still kept by default.
	if _, err := os.Stat(filepath.Join(dataDir, "panel.db")); err != nil {
		t.Fatalf("missing-unit uninstall must keep tenant data by default: %v", err)
	}
}
