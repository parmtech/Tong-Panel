package installer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/parmtech/tong-panel/internal/preflight"
)

// PreflightRequirements are the installer's Stage 2 thresholds. They come
// from the selected profile and the release metadata, not from fixed numbers
// in this package.
type PreflightRequirements struct {
	// MinimumFreeDiskBytes is the provisional profile minimum (8 GiB for the
	// smallest profile until the smallest-VM benchmark confirms it).
	MinimumFreeDiskBytes uint64
	// MinimumRAMBytes is the provisional profile minimum (1 GiB).
	MinimumRAMBytes uint64
	// RequiredTCPPorts must be free (80, 443, panel port).
	RequiredTCPPorts []uint16
	// Hostname is the panel hostname (DNS must resolve for ACME).
	Hostname string
	// MailProfile requests the outbound port-25 probe (warn, not fail).
	MailProfile bool
	// ProfileDataBytes is the profile's estimated data write (DB, configs,
	// logs) used to size the disk reserve.
	ProfileDataBytes uint64
}

// PreflightReport is the Stage 2 output (design §4.2): one line per check,
// pass/warn/fail, with the evidence and, for every fail, the exact
// remediation. It is a standalone file, not the journal.
type PreflightReport struct {
	Host     preflight.Report       `json:"host"`
	Gate     preflight.MutationGate `json:"gate"`
	Checks   []PreflightCheck       `json:"checks"`
	Reserved []ReserveTarget        `json:"reserved"`
}

// PreflightCheck is one Stage 2 check result.
type PreflightCheck struct {
	ID     string `json:"id"`
	Status string `json:"status"` // pass | warn | fail
	Detail string `json:"detail"`
	Remedy string `json:"remedy,omitempty"`
}

// ReserveTarget is one disk-reserve placeholder: the filesystem it protects
// (by the path the install writes to on it) and its size. The placeholder
// lives ON that filesystem (a hidden file at the target path), so a reserve
// on /var never pretends to protect /usr when they are separate mounts
// (TP3 round-4 observation O2).
type ReserveTarget struct {
	Path  string `json:"path"`
	Bytes uint64 `json:"bytes"`
}

// EvaluatePreflight runs the pure Stage 2 checks over a snapshot: the
// existing preflight evaluation and mutation gate, plus the installer's own
// checks (existing panel, hostname DNS, dpkg lock, SSH survivability,
// mail probe). It never mutates the host.
func EvaluatePreflight(snapshot preflight.Snapshot, req PreflightRequirements) PreflightReport {
	report := PreflightReport{
		Host: mustEvaluate(snapshot),
		Gate: preflight.EvaluateMutationGate(snapshot, preflight.MutationRequirements{
			MinimumDiskBytes: req.MinimumFreeDiskBytes,
			RequiredTCPPorts: req.RequiredTCPPorts,
		}),
	}
	add := func(id, status, detail, remedy string) {
		report.Checks = append(report.Checks, PreflightCheck{ID: id, Status: status, Detail: detail, Remedy: remedy})
	}
	if report.Gate.Allowed {
		add("gate", "pass", "all mutation-gate thresholds met", "")
	} else {
		add("gate", "fail", "mutation gate refused: "+strings.Join(report.Gate.Blockers, ", "),
			"resolve every blocker before installing")
	}
	// Memory (self-audit B1): MinimumRAMBytes was dead input — the gate
	// never read it, so a 512 MiB host passed Stage 2. The gate compares
	// TOTAL RAM against the profile minimum: MemAvailable alone cannot do
	// that, because a healthy 1 GiB host reports less than 1 GiB
	// available. A 64 MiB tolerance covers kernel-reserved memory (a
	// 1024 MiB guest reports a MemTotal slightly under 1024 MiB); the
	// tolerance is provisional, to be confirmed by the smallest-VM
	// benchmark (design D-F). When total RAM is unknown, MemAvailable is
	// used as a conservative proxy (available <= total, so a host that
	// passes on available RAM certainly has enough total); when neither
	// is known, the check fails closed.
	const memToleranceBytes = 64 << 20
	minRAM := req.MinimumRAMBytes
	if minRAM > memToleranceBytes {
		minRAM -= memToleranceBytes
	} else {
		minRAM = 0
	}
	var totalKB uint64
	var totalKnown bool
	var totalSource string
	switch {
	case snapshot.MemTotalKnown:
		totalKB, totalKnown, totalSource = snapshot.MemTotalKB, true, "total"
	case snapshot.MemoryKnown:
		totalKB, totalKnown, totalSource = snapshot.MemAvailableKB, true, "available (total unknown)"
	}
	switch {
	case !totalKnown:
		add("memory", "fail", "total RAM could not be determined", "run on a host where /proc/meminfo is readable")
	case totalKB<<10 < minRAM:
		add("memory", "fail", fmt.Sprintf("%s RAM is %d MiB, below the %d MiB profile minimum", totalSource, totalKB>>10, req.MinimumRAMBytes>>20),
			"install on a host with at least the profile minimum RAM")
	default:
		add("memory", "pass", fmt.Sprintf("%s RAM is %d MiB (minimum %d MiB)", totalSource, totalKB>>10, req.MinimumRAMBytes>>20), "")
	}
	// Hostname + DNS: the panel hostname must resolve (ACME needs it).
	if strings.TrimSpace(req.Hostname) == "" {
		add("hostname", "fail", "panel hostname is required", "pass --hostname")
	} else if _, err := net.LookupHost(req.Hostname); err != nil {
		add("hostname", "warn", "panel hostname "+req.Hostname+" does not resolve yet: "+err.Error(),
			"fix DNS for the panel hostname before relying on ACME")
	} else {
		add("hostname", "pass", "panel hostname "+req.Hostname+" resolves", "")
	}
	// SSH survivability: record the operator's session so no step closes it.
	if conn := os.Getenv("SSH_CONNECTION"); conn != "" {
		add("ssh", "pass", "active SSH session recorded ("+conn+"); installer refuses any step that would close it", "")
	} else {
		add("ssh", "warn", "no SSH session detected in this environment", "")
	}
	// Outbound mail probe: warn, never fail (design §4.2).
	if req.MailProfile {
		d := net.Dialer{Timeout: 5 * time.Second}
		if c, err := d.Dial("tcp", "smtp.gmail.com:25"); err != nil {
			add("mail", "warn", "outbound port 25 probe failed: "+err.Error(), "mail may be blocked; check before mail setup")
		} else {
			c.Close()
			add("mail", "pass", "outbound port 25 reachable", "")
		}
	}
	return report
}

func mustEvaluate(s preflight.Snapshot) preflight.Report {
	r, err := preflight.Evaluate(s)
	if err != nil {
		return preflight.Report{Warnings: []string{"Host facts could not be evaluated"}}
	}
	return r
}

// ExistingPanel reports whether a panel (or installer state) already exists
// under root: a panel database, a journal, or an enabled service marker.
// A dirty host is a preflight refusal, not a silent overwrite.
func ExistingPanel(root string) (bool, string) {
	for _, p := range []string{
		join(root, PanelDBPath),
		join(root, JournalPath),
		join(root, ProductionServiceDropInFile),
	} {
		if _, err := os.Stat(p); err == nil {
			return true, "existing panel state at " + p
		}
	}
	return false, ""
}

// DpkgLocked reports whether dpkg/apt holds its lock (non-blocking flock on
// the dpkg lock file). A locked package manager is a preflight refusal.
// The lock file is opened O_RDWR for the flock probe and never created
// (no O_CREATE): preflight is read-only and must not mutate system state.
func DpkgLocked(root string) bool {
	lockPath := join(root, "var/lib/dpkg/lock")
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
}

// VerifyPanelTree checks the panel data tree exists and is a directory
// (TP2 round 10, Q3). The .deb owns the tree and its postinst creates it;
// the installer writes into it as root and chowns files to the panel UID.
// A missing tree is a packaging failure: fail closed with a named error
// instead of creating it silently. It is called as part of the
// stage4-package-install verification (TP2 round 33, Comment C — F4),
// AFTER the package install — the checks moved from Stage 2, so a fresh
// host where the package is not yet installed is no longer refused
// before Stage 4 can install it. Consequence of the move, recorded
// honestly: the Stage 2 disk reserve and the Stage 3 journal open create
// /var/lib/tong-panel/ as a side effect before Stage 4 runs, so this
// check can no longer prove the postinst created the data tree — it
// verifies existence + kind after the package install. (The config
// directory check below still proves postinst authorship, and a postinst
// failure makes dpkg --install fail first, so the package-install step
// fails before this check runs.) It checks existence and kind only, not
// the tree's owner/mode: those are the package's responsibility, and the
// installer verifies the files it creates, not the package's directories.
func VerifyPanelTree(root string) error {
	tree := join(root, PanelDataTree)
	fi, err := os.Stat(tree)
	if err != nil {
		return fmt.Errorf("panel data tree missing: %s — the .deb owns this tree and its postinst creates it (TP2 round 10, Q3); reinstall the package: %w", PanelDataTree, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("panel data tree %s is not a directory", PanelDataTree)
	}
	return nil
}

// VerifyPanelConfigDir checks the panel configuration directory exists
// and is a directory (TP2 round 16, comment 7404273990). The .deb
// postinst creates /etc/tong-panel (0700, panel UID) alongside the data
// tree; `tongctl setup` writes panel.conf + auth-secrets into it after
// the installer run. A missing directory is a packaging failure: fail
// closed with a named error instead of creating it silently. Same scope
// as VerifyPanelTree (existence + kind only — owner/mode are the
// package's responsibility), and called at the same point — as part of
// the stage4-package-install verification, after the package install
// (TP2 round 33, Comment C — F4). Nothing before Stage 4 creates
// /etc/tong-panel/, so a missing directory here still proves the
// postinst did not create it (unlike the data tree, which the Stage 2
// reserve and the Stage 3 journal open create as a side effect).
func VerifyPanelConfigDir(root string) error {
	dir := join(root, PanelConfigDir)
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("panel config directory missing: %s — the .deb owns this directory and its postinst creates it (TP2 round 16); reinstall the package: %w", PanelConfigDir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("panel config directory %s is not a directory", PanelConfigDir)
	}
	return nil
}

// ComputeReserve sizes the disk reserve (design §6): package payloads +
// profile data estimate + 1 GiB headroom, split per filesystem the install
// writes to. The root filesystem takes the package payload plus half the
// headroom; the data filesystem takes the profile data estimate plus half
// the headroom. The caller passes the package byte size (the .deb file size).
func ComputeReserve(packageBytes, profileDataBytes uint64) []ReserveTarget {
	const headroom = 1 << 30 // 1 GiB
	return []ReserveTarget{
		{Path: "usr", Bytes: packageBytes + headroom/2},
		{Path: "var/lib/tong-panel", Bytes: profileDataBytes + headroom/2},
	}
}

// ReserveDisk creates the fallocate placeholders for targets under root.
// Each placeholder is a hidden file directly on the target filesystem, so
// it protects the filesystem the install actually writes to. A placeholder
// is held for the whole install and released (deleted) on success or
// rollback. If fallocate is unsupported or fails, this returns an error and
// the install must not proceed unreserved.
func ReserveDisk(root string, targets []ReserveTarget) ([]string, error) {
	var created []string
	for _, t := range targets {
		placeholder := filepath.Join(root, t.Path, ".tong-panel-install-reserve")
		if err := os.MkdirAll(filepath.Dir(placeholder), InstallerDirMode); err != nil {
			ReleaseReserve(created)
			return nil, fmt.Errorf("create reserve dir for %s: %w", t.Path, err)
		}
		f, err := os.OpenFile(placeholder, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, SecretFileMode)
		if err != nil {
			ReleaseReserve(created)
			return nil, fmt.Errorf("create reserve file for %s: %w", t.Path, err)
		}
		if err := unix.Fallocate(int(f.Fd()), 0, 0, int64(t.Bytes)); err != nil {
			f.Close()
			ReleaseReserve(created)
			return nil, fmt.Errorf("fallocate reserve for %s (%d bytes): %w", t.Path, t.Bytes, err)
		}
		if err := f.Close(); err != nil {
			ReleaseReserve(created)
			return nil, fmt.Errorf("close reserve file for %s: %w", t.Path, err)
		}
		created = append(created, placeholder)
	}
	return created, nil
}

// ReleaseReserve deletes reserve placeholders (success or rollback).
func ReleaseReserve(paths []string) {
	for _, p := range paths {
		_ = os.Remove(p)
	}
}

// CheckReservePlaceholders verifies every reserve placeholder still
// exists. It is the verify-effects check for the stage4-reserve-held
// step (TP3 round-10 re-review, low finding): the step's verify used to
// be a no-op returning nil, so a resume after an applied-but-unverified
// reserve step trusted the reserve without checking the placeholders
// were still held. Placeholders are removed only by ReleaseReserve /
// rollback, neither of which runs mid-resume — but a missing placeholder
// must fail the resume closed instead of being trusted.
func CheckReservePlaceholders(paths []string) error {
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("reserve placeholder missing: %s: %w", p, err)
		}
	}
	return nil
}

// FreeBytes returns the free bytes on the filesystem containing path.
func FreeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bfree * uint64(st.Bsize), nil
}

// WritePreflightReport writes the Stage 2 report to the fixed path
// (design §4.2) and returns its SHA-256, which Stage 3 journals.
func WritePreflightReport(root string, report PreflightReport) (string, error) {
	path := join(root, PreflightReportPath)
	if err := os.MkdirAll(filepath.Dir(path), InstallerDirMode); err != nil {
		return "", fmt.Errorf("create preflight report directory: %w", err)
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode preflight report: %w", err)
	}
	if err := os.WriteFile(path, data, SecretFileMode); err != nil {
		return "", fmt.Errorf("write preflight report: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// DetectSnapshotForRoot collects the read-only host snapshot for an install
// rooted at root (the os-release path is root-joined; /proc is host state).
func DetectSnapshotForRoot(root string) (preflight.Snapshot, error) {
	return preflight.DetectSnapshot(join(root, "etc/os-release"))
}
