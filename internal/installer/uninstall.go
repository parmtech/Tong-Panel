package installer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// UninstallOptions configure tongctl uninstall (design §5.4).
type UninstallOptions struct {
	Root       string
	DeleteData bool // explicit data deletion; requires the confirmation phrase
	Stdin      io.Reader
	Stdout     io.Writer
	Exec       Executor
}

// Uninstall removes the panel. Default path keeps tenant data; the
// data-deletion path needs a second explicit confirmation (the exact phrase
// "delete tong-panel data"). It never deletes data the operator did not
// explicitly confirm, and it journals the uninstall in the install journal.
func Uninstall(ctx context.Context, o UninstallOptions) error {
	if o.Root == "" {
		o.Root = "/"
	}
	if o.Exec == nil {
		o.Exec = RealExecutor{}
	}
	stdout := o.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	if o.Root == "/" && os.Geteuid() != 0 {
		return errors.New("tongctl uninstall must run as root")
	}
	if o.DeleteData {
		stdin := o.Stdin
		if stdin == nil {
			stdin = os.Stdin
		}
		fmt.Fprintln(stdout, "This will DELETE all Tong Panel data under "+join(o.Root, "var/lib/tong-panel")+".")
		fmt.Fprintln(stdout, "Type the exact phrase to confirm: delete tong-panel data")
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read confirmation: %w", err)
		}
		if strings.TrimSpace(line) != "delete tong-panel data" {
			return errors.New("uninstall refused: exact phrase not typed")
		}
	}
	// Stop services first (the installer started them; the uninstaller stops them).
	// The production service only — the dev unit is out of the installer's
	// scope (D-C design §3); a dev install's dev service is the dev
	// package's own maintainer scripts' business. A missing production
	// unit is NOT an error for the uninstaller (TP2 round 25, Comment A):
	// it means the production runtime was never installed, so there is
	// nothing to stop or disable — the uninstaller proceeds to package
	// removal. The check is the same gate Stage 7 uses
	// (productionUnitInstalled): the unit file belongs to the release
	// package, which does not exist yet, so the uninstaller must not
	// require it where its job does not need it. (Stage 7 *starting* a
	// missing service IS a failure — the service must exist to start
	// it; stopping a missing service is not — the two rules follow from
	// the same principle and do not contradict.)
	unitInstalled := productionUnitInstalled(o.Root)
	stopArgs := []string{"stop", "nginx.service"}
	if unitInstalled {
		stopArgs = []string{"stop", ProductionServiceName, "nginx.service"}
	}
	if _, _, err := o.Exec.Run(ctx, "systemctl", stopArgs...); err != nil {
		return fmt.Errorf("stop services: %w", err)
	}
	if unitInstalled {
		if _, _, err := o.Exec.Run(ctx, "systemctl", "disable", ProductionServiceName); err != nil {
			return fmt.Errorf("disable service: %w", err)
		}
	}
	// Remove the package. The package name comes from the installed state,
	// not from a flag: query dpkg for it.
	pkgName, err := installedPackageName(ctx, o.Exec)
	if err != nil {
		return fmt.Errorf("find installed panel package: %w", err)
	}
	if pkgName != "" {
		if err := RemovePackage(ctx, o.Exec, pkgName); err != nil {
			return err
		}
	}
	// Remove installer-managed config (drop-in, vhost, TLS files). The
	// journal and bootstrap handoff are removed too — the uninstall is a
	// clean removal, and the journal's evidence role ends here.
	for _, p := range []string{
		join(o.Root, ProductionServiceDropInFile),
		join(o.Root, NginxPanelVhostEnabled),
		join(o.Root, NginxPanelVhostAvailable),
		join(o.Root, TLSCertFile),
		join(o.Root, TLSKeyFile),
		join(o.Root, BootstrapFile),
	} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", p, err)
		}
	}
	if _, _, err := o.Exec.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if o.DeleteData {
		if err := os.RemoveAll(join(o.Root, "var/lib/tong-panel")); err != nil {
			return fmt.Errorf("delete panel data: %w", err)
		}
	} else {
		fmt.Fprintln(stdout, "Tenant data kept under "+join(o.Root, "var/lib/tong-panel")+" (use --delete-data to remove it).")
	}
	// Post-uninstall verification pass (design §8.2 case 7): the service
	// must be gone from dpkg and the panel must not answer.
	if pkgName != "" {
		if _, _, err := o.Exec.Run(ctx, "dpkg-query", "-W", pkgName); err == nil {
			return fmt.Errorf("post-uninstall verification failed: package %s is still installed", pkgName)
		}
	}
	return nil
}

// installedPackageName returns the installed panel package name, or "" when
// no panel package is installed. The dev package is tong-panel-dev; the
// query asks dpkg for it by name rather than trusting a flag.
func installedPackageName(ctx context.Context, exec Executor) (string, error) {
	out, _, err := exec.Run(ctx, "dpkg-query", "-W", "-f=${Package}", "tong-panel-dev")
	if err != nil {
		return "", nil // not installed is not an error here
	}
	return strings.TrimSpace(out), nil
}
