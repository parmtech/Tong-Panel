package installer

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/parmtech/tong-panel/internal/preflight"
)

func TestEvaluatePreflight(t *testing.T) {
	snap := preflight.Snapshot{
		OSRelease:          "NAME=\"Ubuntu\"\nVERSION_ID=\"24.04\"\nID=ubuntu\n",
		GOOS:               "linux",
		Arch:               "amd64",
		MemAvailableKB:     2 * 1024 * 1024,
		MemoryKnown:        true,
		DiskAvailableBytes: 20 << 30,
		DiskKnown:          true,
		TCPListening:       map[uint16]bool{},
		PortsKnown:         true,
	}
	req := PreflightRequirements{
		MinimumFreeDiskBytes: 8 << 30,
		MinimumRAMBytes:      1 << 30,
		RequiredTCPPorts:     []uint16{80, 443},
		Hostname:             "localhost",
	}
	report := EvaluatePreflight(snap, req)
	if !report.Gate.Allowed {
		t.Fatalf("gate must allow a clean supported host: %v", report.Gate.Blockers)
	}
	for _, c := range report.Checks {
		if c.ID == "gate" && c.Status != "pass" {
			t.Fatalf("gate check: %+v", c)
		}
	}
	// Occupied 443 refuses.
	snap.TCPListening = map[uint16]bool{443: true}
	report = EvaluatePreflight(snap, req)
	if report.Gate.Allowed {
		t.Fatalf("gate must refuse occupied port 443")
	}
	found := false
	for _, b := range report.Gate.Blockers {
		if b == "tcp_port_in_use:443" {
			found = true
		}
	}
	if !found {
		t.Fatalf("blockers must name tcp_port_in_use:443: %v", report.Gate.Blockers)
	}
	// Unsupported OS refuses.
	snap.TCPListening = map[uint16]bool{}
	snap.OSRelease = "NAME=\"AlmaLinux\"\nVERSION_ID=\"9\"\nID=almalinux\n"
	report = EvaluatePreflight(snap, req)
	if report.Gate.Allowed {
		t.Fatalf("gate must refuse an unsupported OS")
	}
}

func TestEvaluatePreflightMemory(t *testing.T) {
	// Self-audit B1: MinimumRAMBytes was dead input. The gate compares
	// TOTAL RAM against the profile minimum (MemAvailable alone cannot:
	// a healthy 1 GiB host reports less than 1 GiB available).
	base := preflight.Snapshot{
		OSRelease:          "NAME=\"Ubuntu\"\nVERSION_ID=\"24.04\"\nID=ubuntu\n",
		GOOS:               "linux",
		Arch:               "amd64",
		MemAvailableKB:     2 * 1024 * 1024,
		MemoryKnown:        true,
		MemTotalKB:         2 * 1024 * 1024,
		MemTotalKnown:      true,
		DiskAvailableBytes: 20 << 30,
		DiskKnown:          true,
		TCPListening:       map[uint16]bool{},
		PortsKnown:         true,
	}
	req := PreflightRequirements{
		MinimumFreeDiskBytes: 8 << 30,
		MinimumRAMBytes:      1 << 30,
		RequiredTCPPorts:     []uint16{80, 443},
		Hostname:             "localhost",
	}
	memoryCheck := func(r PreflightReport) PreflightCheck {
		for _, c := range r.Checks {
			if c.ID == "memory" {
				return c
			}
		}
		t.Fatalf("no memory check in report: %+v", r.Checks)
		return PreflightCheck{}
	}
	// 2 GiB total: pass.
	if got := memoryCheck(EvaluatePreflight(base, req)); got.Status != "pass" {
		t.Fatalf("2 GiB host must pass the memory check: %+v", got)
	}
	// 512 MiB total: fail (the audit's case — a 512 MiB host passed before).
	snap := base
	snap.MemTotalKB = 512 * 1024
	snap.MemAvailableKB = 400 * 1024
	if got := memoryCheck(EvaluatePreflight(snap, req)); got.Status != "fail" {
		t.Fatalf("512 MiB host must fail the memory check: %+v", got)
	}
	// 1016 MiB total (1024 minus 8): pass — inside the 64 MiB tolerance
	// for kernel-reserved memory, so the smallest tier is not refused
	// for reporting a MemTotal slightly under 1024 MiB.
	snap = base
	snap.MemTotalKB = 1016 * 1024
	if got := memoryCheck(EvaluatePreflight(snap, req)); got.Status != "pass" {
		t.Fatalf("1016 MiB host must pass inside the tolerance: %+v", got)
	}
	// Total unknown, available known and sufficient: pass via the
	// conservative fallback (available <= total).
	snap = base
	snap.MemTotalKnown = false
	if got := memoryCheck(EvaluatePreflight(snap, req)); got.Status != "pass" {
		t.Fatalf("available-RAM fallback must pass a 2 GiB host: %+v", got)
	}
	// Neither known: fail closed.
	snap = base
	snap.MemTotalKnown = false
	snap.MemoryKnown = false
	if got := memoryCheck(EvaluatePreflight(snap, req)); got.Status != "fail" {
		t.Fatalf("unknown memory must fail closed: %+v", got)
	}
}

func TestComputeReserveAndRoundTrip(t *testing.T) {
	targets := ComputeReserve(100<<20, 512<<20)
	if len(targets) != 2 {
		t.Fatalf("ComputeReserve must return one target per filesystem: %v", targets)
	}
	// Total reserve = payloads + profile data + 1 GiB headroom.
	var total uint64
	for _, tg := range targets {
		total += tg.Bytes
	}
	want := uint64(100<<20) + uint64(512<<20) + (1 << 30)
	if total != want {
		t.Fatalf("reserve total = %d, want %d", total, want)
	}
	// The reserve allocates ~1.6 GiB: use a root on the home filesystem,
	// not /tmp (a 512M tmpfs here).
	root := testRoot(t)
	created, err := ReserveDisk(root, targets)
	if err != nil {
		t.Fatalf("ReserveDisk: %v", err)
	}
	if len(created) != 2 {
		t.Fatalf("ReserveDisk created %d placeholders, want 2", len(created))
	}
	for _, p := range created {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("reserve placeholder missing: %s: %v", p, err)
		}
		if fi.Size() == 0 {
			t.Fatalf("reserve placeholder is empty: %s", p)
		}
	}
	ReleaseReserve(created)
	for _, p := range created {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("ReleaseReserve must delete %s", p)
		}
	}
}

func TestDpkgLocked(t *testing.T) {
	root := t.TempDir()
	if DpkgLocked(root) {
		t.Fatalf("no lock file means not locked")
	}
	lockDir := filepath.Join(root, "var/lib/dpkg")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(lockDir, "lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Hold the lock in this test, then the installer must see it locked.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("test could not lock: %v", err)
	}
	if !DpkgLocked(root) {
		t.Fatalf("held dpkg lock must be reported locked")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if DpkgLocked(root) {
		t.Fatalf("released dpkg lock must be reported unlocked")
	}
}

func TestExistingPanel(t *testing.T) {
	root := t.TempDir()
	if exists, _ := ExistingPanel(root); exists {
		t.Fatalf("clean root must not report an existing panel")
	}
	if err := os.MkdirAll(filepath.Join(root, "var/lib/tong-panel/installer"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, JournalPath), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if exists, why := ExistingPanel(root); !exists || why == "" {
		t.Fatalf("journal present must report an existing panel: exists=%v why=%q", exists, why)
	}
}

func TestVerifyPanelTree(t *testing.T) {
	// TP2 round 10, Q3: the .deb owns the panel data tree. Missing means
	// a packaging failure, not a directory the installer should create.
	root := t.TempDir()
	if err := VerifyPanelTree(root); err == nil {
		t.Fatalf("missing panel data tree must fail")
	} else if !strings.Contains(err.Error(), "panel data tree missing") {
		t.Fatalf("missing-tree error must name the tree: %v", err)
	}
	// A file where the tree should be fails too.
	if err := os.WriteFile(filepath.Join(root, "tong-panel"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "var/lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "tong-panel"), filepath.Join(root, PanelDataTree)); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPanelTree(root); err == nil {
		t.Fatalf("a file in place of the tree must fail")
	}
	if err := os.Remove(filepath.Join(root, PanelDataTree)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, PanelDataTree), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPanelTree(root); err != nil {
		t.Fatalf("an existing tree must pass: %v", err)
	}
}

func TestVerifyPanelConfigDir(t *testing.T) {
	// TP2 round 16: the .deb owns /etc/tong-panel. Missing means a
	// packaging failure, not a directory the installer should create.
	root := t.TempDir()
	if err := VerifyPanelConfigDir(root); err == nil {
		t.Fatalf("missing panel config directory must fail")
	} else if !strings.Contains(err.Error(), "panel config directory missing") {
		t.Fatalf("missing-config-dir error must name the directory: %v", err)
	}
	// A file where the directory should be fails too.
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, PanelConfigDir), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPanelConfigDir(root); err == nil {
		t.Fatalf("a file in place of the config directory must fail")
	}
	if err := os.Remove(filepath.Join(root, PanelConfigDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, PanelConfigDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPanelConfigDir(root); err != nil {
		t.Fatalf("an existing config directory must pass: %v", err)
	}
}
