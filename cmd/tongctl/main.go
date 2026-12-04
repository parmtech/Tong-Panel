// tongctl doctor is a read-only developer diagnostic, NOT a safe installation command.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/parmtech/tong-panel/internal/installer"
	"github.com/parmtech/tong-panel/internal/preflight"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "support-bundle" {
		if err := runSupportBundle(os.Args[2:], os.Stdout, collectSupportSnapshot); err != nil {
			fmt.Fprintln(os.Stderr, err)
			if errors.Is(err, errSupportBundleUsage) {
				os.Exit(2)
			}
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "bootstrap-owner" {
		if err := localOwnerBootstrap(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "local bootstrap:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "preflight" {
		code, err := runInstallPreflight(os.Args[2:], os.Stdout, preflight.DetectSnapshot)
		if err != nil {
			fmt.Fprintln(os.Stderr, "preflight:", err)
		}
		if code != 0 {
			os.Exit(code)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "install" {
		if err := runTongctlInstall(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "install:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "uninstall" {
		if err := runTongctlUninstall(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "uninstall:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 2 || os.Args[1] != "doctor" {
		fmt.Fprintln(os.Stderr, "usage: tongctl doctor | tongctl support-bundle | tongctl preflight --min-disk-bytes BYTES --required-tcp-ports PORT[,PORT...] [--min-memory-kb KB] | tongctl bootstrap-owner --db PATH --username NAME --tenant NAME --password-stdin | tongctl install --package DEB --checksums FILE --signature FILE --keyring FILE --version VERSION --profile PROFILE --hostname HOST [--preview-only] [--preview-file FILE] [--unattended] [--resume] [--dev-unsigned] [--panel-tls-cert FILE --panel-tls-key FILE | --lab] | tongctl uninstall [--delete-data]")
		os.Exit(2)
	}
	if err := runDoctor(os.Stdout, preflight.Detect); err != nil {
		fmt.Fprintln(os.Stderr, "preflight:", err)
		os.Exit(1)
	}
}

func runDoctor(output io.Writer, detect func(string) (preflight.Report, error)) error {
	report, err := detect("/etc/os-release")
	if err != nil {
		return err
	}
	return writeDiagnosticJSON(output, report)
}

type installPreflightResult struct {
	Notice string                 `json:"notice"`
	Host   preflight.Report       `json:"host"`
	Gate   preflight.MutationGate `json:"gate"`
}

// runInstallPreflight evaluates caller-supplied thresholds against a read-only
// snapshot. An allowed result is only a facts/policy match; it never authorizes
// or performs installation or any other host mutation.
func runInstallPreflight(args []string, output io.Writer, detect func(string) (preflight.Snapshot, error)) (int, error) {
	flags := flag.NewFlagSet("preflight", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	minimumMemory := flags.Uint64("min-memory-kb", 0, "operator-selected minimum available memory in kB; optional")
	minimumDisk := flags.Uint64("min-disk-bytes", 0, "operator-selected minimum free disk bytes")
	ports := flags.String("required-tcp-ports", "", "comma-separated TCP ports that must be unused")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 || *minimumDisk == 0 || strings.TrimSpace(*ports) == "" {
		return 2, errors.New("usage: tongctl preflight --min-disk-bytes BYTES --required-tcp-ports PORT[,PORT...] [--min-memory-kb KB]")
	}
	var requiredPorts []uint16
	seen := make(map[uint16]bool)
	for _, raw := range strings.Split(*ports, ",") {
		value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 16)
		if err != nil || value == 0 || seen[uint16(value)] {
			return 2, errors.New("required TCP ports must be unique integers from 1 through 65535")
		}
		seen[uint16(value)] = true
		requiredPorts = append(requiredPorts, uint16(value))
	}
	snapshot, err := detect("/etc/os-release")
	if err != nil {
		return 1, err
	}
	report, err := preflight.Evaluate(snapshot)
	if err != nil {
		report = preflight.Report{Warnings: []string{"Host facts could not be evaluated"}}
	}
	gate := preflight.EvaluateMutationGate(snapshot, preflight.MutationRequirements{
		MinimumMemAvailableKB: *minimumMemory, MinimumDiskBytes: *minimumDisk, RequiredTCPPorts: requiredPorts,
	})
	result := installPreflightResult{
		Notice: "Read-only development gate. Allowed means only that detected facts match supplied thresholds; it is not installation authorization or support certification.",
		Host:   report, Gate: gate,
	}
	if err := writeDiagnosticJSON(output, result); err != nil {
		return 2, err
	}
	if !gate.Allowed {
		return 3, nil
	}
	return 0, nil
}

// runTongctlInstall is the `tongctl install` entry point: the 7-stage
// installer (internal/installer). The bootstrap secret is printed once,
// on its own lines, and never written to any file, the journal or a log.
func runTongctlInstall(args []string) error {
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	pkg := flags.String("package", "", "signed release .deb")
	checksums := flags.String("checksums", "", "signed checksum file for the release")
	signature := flags.String("signature", "", "detached signature of the checksum file")
	keyring := flags.String("keyring", "", "trusted signing keyring")
	version := flags.String("version", "", "release version (tag) to install")
	profile := flags.String("profile", "minimal", "install profile: minimal, standard, app-developer")
	hostname := flags.String("hostname", "", "panel hostname")
	adminUser := flags.String("admin-user", "admin", "first admin username")
	tenant := flags.String("tenant", "Default", "first tenant name")
	previewOnly := flags.Bool("preview-only", false, "run Stages 1-3 only and exit before any mutation")
	previewFile := flags.String("preview-file", "", "preview file path (written by --preview-only, read by --unattended)")
	unattended := flags.Bool("unattended", false, "skip the interactive consent prompt (requires --preview-file)")
	resume := flags.Bool("resume", false, "resume an interrupted install from its journal")
	devUnsigned := flags.Bool("dev-unsigned", false, "install an unsigned development release (interactive only, journaled, never for production)")
	panelTLSCert := flags.String("panel-tls-cert", "", "operator-provided panel-origin certificate (PEM, publicly-trusted); requires --panel-tls-key; production default — without it Stage 5 fails closed unless --lab is given")
	panelTLSKey := flags.String("panel-tls-key", "", "operator-provided panel-origin private key (PEM, mode 0600); requires --panel-tls-cert")
	lab := flags.Bool("lab", false, "lab/dev install: Stage 5 generates a temporary self-signed panel certificate and the install is marked lab-only (never production)")
	minDisk := flags.Uint64("min-disk-bytes", 0, "minimum free disk bytes for the preflight gate (default: provisional 8 GiB profile minimum)")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 {
		return errors.New("usage: tongctl install --package DEB --checksums FILE --signature FILE --keyring FILE --version VERSION --profile PROFILE --hostname HOST [--preview-only] [--preview-file FILE] [--unattended] [--resume] [--dev-unsigned] [--panel-tls-cert FILE --panel-tls-key FILE | --lab]")
	}
	report, secret, err := installer.Install(context.Background(), installer.Options{
		Root: "/", Profile: installer.Profile(*profile),
		PackagePath: *pkg, ChecksumsPath: *checksums,
		SignaturePath: *signature, KeyringPath: *keyring,
		Version: *version, Hostname: *hostname,
		AdminUser: *adminUser, TenantName: *tenant,
		MinDiskBytes:     *minDisk,
		PanelTLSCertPath: *panelTLSCert, PanelTLSKeyPath: *panelTLSKey, Lab: *lab,
		PreviewOnly: *previewOnly, PreviewFile: *previewFile,
		Unattended: *unattended, Resume: *resume, DevUnsigned: *devUnsigned,
	})
	if err != nil {
		return err
	}
	for _, s := range report.Stages {
		fmt.Printf("stage %s: %s\n", s.Stage, s.Status)
	}
	if report.LabOnly {
		fmt.Println("LAB-ONLY install: the panel serves a temporary self-signed certificate — replace it before production use.")
	}
	if report.TLSCert != "" {
		fmt.Println("panel certificate: " + report.TLSCert)
	}
	if len(report.Deferred) > 0 {
		fmt.Println("NOT VERIFIED (deferred, not passes):")
		for _, d := range report.Deferred {
			fmt.Println("  - " + d)
		}
	}
	for _, t := range report.PostInstall {
		fmt.Println("post-install: " + t)
	}
	if secret != "" {
		fmt.Println()
		fmt.Println("Bootstrap secret (shown once — store it now, it will not be shown again):")
		fmt.Println(secret)
		fmt.Println()
	}
	if !report.Success {
		return errors.New("install did not complete")
	}
	return nil
}

// runTongctlUninstall is the `tongctl uninstall` entry point.
func runTongctlUninstall(args []string) error {
	flags := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	deleteData := flags.Bool("delete-data", false, "also delete all panel data (requires typing the confirmation phrase)")
	if err := flags.Parse(args); err != nil || len(flags.Args()) != 0 {
		return errors.New("usage: tongctl uninstall [--delete-data]")
	}
	return installer.Uninstall(context.Background(), installer.UninstallOptions{
		Root: "/", DeleteData: *deleteData,
	})
}
