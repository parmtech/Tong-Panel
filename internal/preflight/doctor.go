// Package preflight reports read-only Linux host diagnostics.
// A candidate host is NOT a certified/supported Tong Panel installation target.
package preflight

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
)

type Check struct {
	ID     string `json:"id"`
	Status string `json:"status"` // pass, warn, or block
	Detail string `json:"detail"`
}

type Report struct {
	OS, Version, Arch string
	Candidate         bool
	Warnings          []string
	Checks            []Check `json:"checks"`
}

func ParseOSRelease(raw string) (string, string, error) {
	fields := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || (key != "ID" && key != "VERSION_ID") {
			continue
		}
		value = strings.TrimSpace(value)
		if quoteAt := strings.IndexAny(value, "\"'"); quoteAt >= 0 {
			// A quoted identity must fill the value, with one matching outer pair.
			inside, trailing, closed := strings.Cut(value[quoteAt+1:], string(value[quoteAt]))
			if quoteAt != 0 || !closed || trailing != "" {
				return "", "", errors.New("invalid quoting in ID/VERSION_ID")
			}
			value = inside
		}
		fields[key] = value
	}
	if err := sc.Err(); err != nil {
		return "", "", err
	}
	id, v := strings.ToLower(fields["ID"]), fields["VERSION_ID"]
	if id == "" || v == "" {
		return "", "", errors.New("missing ID/VERSION_ID")
	}
	return id, v, nil
}

// ParseMemAvailableKB extracts the kernel's MemAvailable, not merely MemFree.
// Unknown or malformed readings must not be treated as zero memory.
func ParseMemAvailableKB(raw string) (uint64, error) {
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.Fields(line)
		if len(parts) == 3 && parts[0] == "MemAvailable:" && parts[2] == "kB" {
			v, err := strconv.ParseUint(parts[1], 10, 64)
			if err != nil || v == 0 {
				return 0, errors.New("invalid MemAvailable")
			}
			return v, nil
		}
	}
	return 0, errors.New("MemAvailable not found")
}

// ParseMemTotalKB extracts the kernel's MemTotal (the host's installed RAM).
// The installer's RAM gate compares total RAM against the profile minimum;
// MemAvailable alone cannot do that, because a healthy 1 GiB host reports
// less than 1 GiB available. Unknown or malformed readings must not be
// treated as zero memory.
func ParseMemTotalKB(raw string) (uint64, error) {
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.Fields(line)
		if len(parts) == 3 && parts[0] == "MemTotal:" && parts[2] == "kB" {
			v, err := strconv.ParseUint(parts[1], 10, 64)
			if err != nil || v == 0 {
				return 0, errors.New("invalid MemTotal")
			}
			return v, nil
		}
	}
	return 0, errors.New("MemTotal not found")
}

// ParseListeningTCP reads kernel /proc/net/tcp{,6} snapshots. It does not
// probe or bind host ports. A failed read is a warning, not an empty port list.
func ParseListeningTCP(raw string) (map[uint16]bool, error) {
	return parseListeningTCP(strings.NewReader(raw))
}

func parseListeningTCP(source io.Reader) (map[uint16]bool, error) {
	reader := bufio.NewReader(source)
	var listening map[uint16]bool
	hexOnly := func(s string) bool {
		for _, digit := range s {
			if !strings.ContainsRune("0123456789abcdefABCDEF", digit) {
				return false
			}
		}
		return true
	}
	// ReadString can return the final unterminated record together with EOF.
	var readErr error
	for readErr == nil {
		var line string
		line, readErr = reader.ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, readErr
		}
		parts := strings.Fields(line)
		if len(parts) == 0 {
			continue
		}
		if listening == nil {
			// Linux names this header column rem_address in tcp and remote_address in tcp6.
			if len(parts) < 4 || parts[0] != "sl" || parts[1] != "local_address" ||
				(parts[2] != "rem_address" && parts[2] != "remote_address") || parts[3] != "st" {
				return nil, errors.New("invalid proc tcp header")
			}
			listening = make(map[uint16]bool)
			continue
		}
		if len(parts) < 4 {
			return nil, errors.New("incomplete proc tcp record")
		}
		// Validate every state before filtering: a corrupt state must not be
		// mistaken for evidence that no listener exists.
		state, err := strconv.ParseUint(parts[3], 16, 8)
		if len(parts[3]) != 2 || !hexOnly(parts[3]) || err != nil || state < 1 || state > 12 {
			return nil, errors.New("invalid proc tcp state")
		}
		address, portHex, ok := strings.Cut(parts[1], ":")
		if !ok || (len(address) != 8 && len(address) != 32) || len(portHex) != 4 || !hexOnly(address) || !hexOnly(portHex) {
			return nil, errors.New("invalid local socket")
		}
		p, err := strconv.ParseUint(portHex, 16, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid local port: %w", err)
		}
		if state == 10 { // TCP_LISTEN
			listening[uint16(p)] = true
		}
	}
	if listening == nil {
		return nil, errors.New("invalid proc tcp header")
	}
	return listening, nil
}

// Snapshot holds observable host facts. Separating collection from evaluation
// makes unsupported machines, collisions and low resources testable without
// mutating a VPS or needing root. These are *advisory* development thresholds.
type Snapshot struct {
	OSRelease          string
	GOOS, Arch         string
	MemAvailableKB     uint64
	MemoryKnown        bool
	MemTotalKB         uint64
	MemTotalKnown      bool
	DiskAvailableBytes uint64
	DiskKnown          bool
	TCPListening       map[uint16]bool
	PortsKnown         bool
}

func Evaluate(s Snapshot) (Report, error) {
	id, version, err := ParseOSRelease(s.OSRelease)
	if err != nil {
		return Report{}, err
	}
	r := Report{OS: id, Version: version, Arch: s.Arch, Warnings: []string{"Development-only diagnostic; no OS is certified for Tong Panel installation"}}
	r.Candidate = s.GOOS == "linux" && s.Arch == "amd64" && ((id == "ubuntu" && version == "24.04") || (id == "debian" && version == "12"))
	add := func(id, status, detail string) {
		r.Checks = append(r.Checks, Check{ID: id, Status: status, Detail: detail})
		if status != "pass" {
			r.Warnings = append(r.Warnings, detail)
		}
	}
	if r.Candidate {
		add("os", "pass", "OS is a planned lab candidate, not certified")
	} else {
		add("os", "block", fmt.Sprintf("OS %s %s / %s is outside initial lab targets", id, version, s.Arch))
	}
	if !s.MemoryKnown {
		add("memory", "warn", "Available RAM could not be determined")
	} else if s.MemAvailableKB < 1024*1024 {
		add("memory", "warn", "Available RAM is below the preliminary 1 GiB web-only development guideline")
	} else {
		add("memory", "pass", "Available RAM meets preliminary web-only development guideline")
	}
	if !s.DiskKnown {
		add("disk", "warn", "Available root filesystem space could not be determined")
	} else if s.DiskAvailableBytes < 8*1024*1024*1024 {
		add("disk", "warn", "Free root filesystem space is below the preliminary 8 GiB development guideline")
	} else {
		add("disk", "pass", "Available root filesystem space meets preliminary development guideline")
	}
	if !s.PortsKnown {
		add("ports", "warn", "Listening TCP ports could not be inspected; web-service conflicts unknown")
	} else if s.TCPListening[80] || s.TCPListening[443] {
		add("ports", "warn", "TCP 80 or 443 already has a listener; inspect web stack before installation")
	} else {
		add("ports", "pass", "No TCP listeners on 80/443 seen in /proc snapshot (not proof ports are accessible externally)")
	}
	return r, nil
}

// MutationRequirements makes installation-specific blocking thresholds explicit.
// Callers must use an owner-reviewed policy; this package does not certify OS support.
type MutationRequirements struct {
	// MinimumMemAvailableKB is optional; zero means no caller-selected RAM threshold.
	MinimumMemAvailableKB uint64
	MinimumDiskBytes      uint64
	RequiredTCPPorts      []uint16
}

// MutationGate is a fail-closed decision over a read-only Snapshot. Allowed only
// means the supplied facts meet the supplied policy; it does not perform or
// authorize a host mutation.
type MutationGate struct {
	Allowed  bool     `json:"allowed"`
	Blockers []string `json:"blockers"`
}

// EvaluateMutationGate reports blockers that must be resolved before a future
// installer or host mutator acts. Missing facts and incomplete policies fail
// closed. The function is pure and never changes host state.
func EvaluateMutationGate(s Snapshot, requirements MutationRequirements) MutationGate {
	gate := MutationGate{Blockers: []string{}}
	report, err := Evaluate(s)
	if err != nil {
		gate.Blockers = append(gate.Blockers, "invalid_os_facts")
	} else if !report.Candidate {
		gate.Blockers = append(gate.Blockers, "unsupported_os")
	}

	if requirements.MinimumMemAvailableKB > 0 {
		if !s.MemoryKnown {
			gate.Blockers = append(gate.Blockers, "memory_unknown")
		} else if s.MemAvailableKB < requirements.MinimumMemAvailableKB {
			gate.Blockers = append(gate.Blockers, "memory_below_minimum")
		}
	}

	if requirements.MinimumDiskBytes == 0 {
		gate.Blockers = append(gate.Blockers, "disk_requirement_missing")
	} else if !s.DiskKnown {
		gate.Blockers = append(gate.Blockers, "disk_unknown")
	} else if s.DiskAvailableBytes < requirements.MinimumDiskBytes {
		gate.Blockers = append(gate.Blockers, "disk_below_minimum")
	}

	if len(requirements.RequiredTCPPorts) == 0 {
		gate.Blockers = append(gate.Blockers, "port_requirements_missing")
	} else if !s.PortsKnown {
		gate.Blockers = append(gate.Blockers, "ports_unknown")
	} else {
		for _, port := range requirements.RequiredTCPPorts {
			if port == 0 {
				gate.Blockers = append(gate.Blockers, "invalid_required_port")
				continue
			}
			if s.TCPListening[port] {
				gate.Blockers = append(gate.Blockers, fmt.Sprintf("tcp_port_in_use:%d", port))
			}
		}
	}

	gate.Allowed = len(gate.Blockers) == 0
	return gate
}

func readOSRelease(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return readOSReleaseFrom(file)
}

func readOSReleaseFrom(reader io.Reader) (string, error) {
	const maxBytes = 64 * 1024
	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if len(data) > maxBytes {
		return "", errors.New("os-release exceeds 64 KiB")
	}
	if err != nil {
		// An unread tail may contain duplicate or invalid identity fields.
		return "", err
	}
	return string(data), nil
}

// DetectSnapshot collects best-effort, READ-ONLY host facts. It never binds
// ports, changes packages, writes files, modifies firewall rules or probes
// credentials. Unknown resource readings remain unknown so a future gate can
// fail closed instead of interpreting an unreadable resource as available.
func DetectSnapshot(path string) (Snapshot, error) {
	osRelease, osErr := readOSRelease(path)
	s := Snapshot{OSRelease: osRelease, GOOS: runtime.GOOS, Arch: runtime.GOARCH}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		if kb, err := ParseMemAvailableKB(string(data)); err == nil {
			s.MemAvailableKB, s.MemoryKnown = kb, true
		}
		if kb, err := ParseMemTotalKB(string(data)); err == nil {
			s.MemTotalKB, s.MemTotalKnown = kb, true
		}
	}
	if runtime.GOOS == "linux" {
		s.DiskAvailableBytes, s.DiskKnown = detectRootDiskAvailable()
	}
	listeners := map[uint16]bool{}
	seen := 0
	for _, proc := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		table, err := os.Open(proc)
		if err != nil {
			continue
		}
		ports, err := parseListeningTCP(table)
		table.Close()
		if err != nil {
			continue
		}
		for port := range ports {
			listeners[port] = true
		}
		seen++
	}
	s.TCPListening, s.PortsKnown = listeners, seen == 2
	return s, osErr
}

// Detect returns the existing best-effort, READ-ONLY developer doctor report.
func Detect(path string) (Report, error) {
	s, err := DetectSnapshot(path)
	if err != nil {
		return Report{}, err
	}
	return Evaluate(s)
}
