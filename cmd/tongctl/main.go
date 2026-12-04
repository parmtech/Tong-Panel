// tongctl doctor is a read-only developer diagnostic, NOT a safe installation command.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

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
	if len(os.Args) > 1 && os.Args[1] == "reissue-bootstrap-secret" {
		if err := localBootstrapSecretReissue(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "local bootstrap re-issue:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		if err := localPanelSetup(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "panel setup:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "reset-mfa" {
		if err := localResetMFA(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "local MFA reset:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "replace-panel-cert" {
		if err := localReplacePanelCert(os.Args[2:], os.Stdout, nil); err != nil {
			fmt.Fprintln(os.Stderr, "panel certificate replacement:", err)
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
	if len(os.Args) != 2 || os.Args[1] != "doctor" {
		fmt.Fprintln(os.Stderr, "usage: tongctl doctor | tongctl support-bundle | tongctl preflight --min-disk-bytes BYTES --required-tcp-ports PORT[,PORT...] [--min-memory-kb KB] | tongctl bootstrap-owner --db PATH --username NAME --tenant NAME --password-stdin | tongctl reissue-bootstrap-secret --db PATH | tongctl setup --origin URL [--config PATH] [--secrets PATH] [--user NAME] [--db PATH] [--listen ADDR] [--trusted-proxies IP[,IP...]] | tongctl reset-mfa --db PATH --tenant NAME --username NAME --confirm-total-loss | tongctl replace-panel-cert --cert PATH --key PATH [--config PATH] [--journal PATH] [--vhost PATH]")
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
