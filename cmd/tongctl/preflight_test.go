package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/parmtech/tong-panel/internal/preflight"
)

func preflightSnapshot() preflight.Snapshot {
	return preflight.Snapshot{
		OSRelease: "ID=ubuntu\nVERSION_ID=\"24.04\"\n", GOOS: "linux", Arch: "amd64",
		DiskAvailableBytes: 12 * 1024 * 1024 * 1024, DiskKnown: true,
		TCPListening: map[uint16]bool{}, PortsKnown: true,
	}
}

func expectOnePreflightCollection(t *testing.T, snapshot preflight.Snapshot, err error) func(string) (preflight.Snapshot, error) {
	t.Helper()
	calls := 0
	t.Cleanup(func() {
		if calls != 1 {
			t.Errorf("snapshot collector called %d times, want 1", calls)
		}
	})
	return func(path string) (preflight.Snapshot, error) {
		calls++
		if path != "/etc/os-release" {
			t.Errorf("snapshot path = %q, want /etc/os-release", path)
		}
		return snapshot, err
	}
}

func TestDoctorWritesNewlineTerminatedReport(t *testing.T) {
	report := preflight.Report{
		OS: "debian", Version: "12", Arch: "amd64", Candidate: true,
		Warnings: []string{}, Checks: []preflight.Check{{ID: "os", Status: "pass", Detail: "fixture"}},
	}
	var output bytes.Buffer
	if err := runDoctor(&output, func(string) (preflight.Report, error) { return report, nil }); err != nil {
		t.Fatal(err)
	}
	const want = `{"OS":"debian","Version":"12","Arch":"amd64","Candidate":true,"Warnings":[],"checks":[{"id":"os","status":"pass","detail":"fixture"}]}` + "\n"
	if output.String() != want {
		t.Fatalf("doctor output = %q, want %q", output.String(), want)
	}
}

func TestDiagnosticCommandsReportWriterFailures(t *testing.T) {
	snapshot := preflightSnapshot()
	detect := func(string) (preflight.Report, error) { return preflight.Evaluate(snapshot) }
	args := []string{"--min-disk-bytes", "8", "--required-tcp-ports", "80,443"}
	reader, writer := io.Pipe()
	reader.Close()
	defer writer.Close()
	for _, tc := range []struct {
		name   string
		writer io.Writer
		want   error
	}{
		{"closed pipe", writer, io.ErrClosedPipe},
		{"short write without error", supportShortWriter{}, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := runDoctor(tc.writer, detect); !errors.Is(err, tc.want) {
				t.Errorf("doctor error = %v, want %v", err, tc.want)
			}
			code, err := runInstallPreflight(args, tc.writer, expectOnePreflightCollection(t, snapshot, nil))
			if code != 2 || !errors.Is(err, tc.want) {
				t.Errorf("preflight exit=%d, error=%v, want 2 and %v", code, err, tc.want)
			}
		})
	}
}

func TestInstallPreflightReportsReadOnlyThresholdMatch(t *testing.T) {
	var output bytes.Buffer
	snapshot := preflightSnapshot()
	snapshot.DiskAvailableBytes = 8589934592
	snapshot.TCPListening[443] = true
	args := []string{"--min-disk-bytes", "8589934592", "--required-tcp-ports", "8080,8443"}
	code, err := runInstallPreflight(args, &output, expectOnePreflightCollection(t, snapshot, nil))
	if err != nil || code != 0 {
		t.Fatalf("preflight exit=%d error=%v output=%s", code, err, output.String())
	}
	if !bytes.HasSuffix(output.Bytes(), []byte("}\n")) {
		t.Fatalf("preflight report must end with a newline: %q", output.Bytes())
	}
	var result installPreflightResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Gate.Allowed || len(result.Gate.Blockers) != 0 || !strings.Contains(result.Notice, "not installation authorization") {
		t.Fatalf("preflight result %#v", result)
	}
}

func TestInstallPreflightOptionalMemoryThreshold(t *testing.T) {
	const minimumMemoryKB = 1024
	baseArgs := []string{"--min-disk-bytes", "8", "--required-tcp-ports", "80,443"}
	withMemoryThreshold := func() []string {
		args := append([]string{}, baseArgs...)
		return append(args, "--min-memory-kb", "1024")
	}
	tests := []struct {
		name        string
		args        []string
		memoryKnown bool
		availableKB uint64
		wantCode    int
		wantBlocker string
	}{
		{
			name:        "at threshold",
			args:        withMemoryThreshold(),
			memoryKnown: true,
			availableKB: minimumMemoryKB,
			wantCode:    0,
		},
		{
			name:        "below threshold",
			args:        withMemoryThreshold(),
			memoryKnown: true,
			availableKB: minimumMemoryKB - 1,
			wantCode:    3,
			wantBlocker: "memory_below_minimum",
		},
		{
			name:        "unknown reading with threshold",
			args:        withMemoryThreshold(),
			memoryKnown: false,
			wantCode:    3,
			wantBlocker: "memory_unknown",
		},
		{
			name:        "unknown reading without threshold",
			args:        baseArgs,
			memoryKnown: false,
			wantCode:    0,
		},
		{
			name:        "zero threshold with unknown reading",
			args:        append(append([]string{}, baseArgs...), "--min-memory-kb", "0"),
			memoryKnown: false,
			wantCode:    0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := preflightSnapshot()
			snapshot.MemoryKnown = test.memoryKnown
			snapshot.MemAvailableKB = test.availableKB
			var output bytes.Buffer
			code, err := runInstallPreflight(test.args, &output, expectOnePreflightCollection(t, snapshot, nil))
			if err != nil || code != test.wantCode {
				t.Fatalf("preflight exit=%d error=%v output=%s, want exit=%d", code, err, output.String(), test.wantCode)
			}
			var result installPreflightResult
			if err := json.Unmarshal(output.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if test.wantCode == 0 && !result.Gate.Allowed {
				t.Fatalf("preflight gate = %#v, want allowed", result.Gate)
			}
			if test.wantBlocker != "" {
				for _, blocker := range result.Gate.Blockers {
					if blocker == test.wantBlocker {
						return
					}
				}
				t.Fatalf("preflight blockers %#v do not include %q", result.Gate.Blockers, test.wantBlocker)
			}
			for _, blocker := range result.Gate.Blockers {
				if strings.HasPrefix(blocker, "memory_") {
					t.Fatalf("preflight blocked on unrequested memory threshold: %#v", result.Gate)
				}
			}
		})
	}
}

func TestInstallPreflightReportsCollectionFailure(t *testing.T) {
	want := errors.New("snapshot unavailable")
	var output bytes.Buffer
	args := []string{"--min-disk-bytes", "1", "--required-tcp-ports", "80"}
	code, err := runInstallPreflight(args, &output, expectOnePreflightCollection(t, preflightSnapshot(), want))
	if code != 1 || !errors.Is(err, want) || output.Len() != 0 {
		t.Fatalf("preflight exit=%d error=%v output=%q", code, err, output.String())
	}
}

func TestInstallPreflightFailsClosedOnUnsupportedOrUnknownFacts(t *testing.T) {
	tests := []struct {
		name     string
		snapshot preflight.Snapshot
		want     string
	}{
		{name: "unsupported OS", snapshot: func() preflight.Snapshot {
			s := preflightSnapshot()
			s.OSRelease = "ID=debian\nVERSION_ID=13\n"
			return s
		}(), want: "unsupported_os"},
		{name: "low disk", snapshot: func() preflight.Snapshot { s := preflightSnapshot(); s.DiskAvailableBytes = 1; return s }(), want: "disk_below_minimum"},
		{name: "unknown disk", snapshot: func() preflight.Snapshot { s := preflightSnapshot(); s.DiskKnown = false; return s }(), want: "disk_unknown"},
		{name: "unknown listeners", snapshot: func() preflight.Snapshot { s := preflightSnapshot(); s.PortsKnown = false; return s }(), want: "ports_unknown"},
		{name: "occupied port", snapshot: func() preflight.Snapshot { s := preflightSnapshot(); s.TCPListening[443] = true; return s }(), want: "tcp_port_in_use:443"},
		{name: "malformed OS", snapshot: func() preflight.Snapshot { s := preflightSnapshot(); s.OSRelease = "invalid"; return s }(), want: "invalid_os_facts"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			args := []string{"--min-disk-bytes", "8", "--required-tcp-ports", "80,443"}
			code, err := runInstallPreflight(args, &output, expectOnePreflightCollection(t, test.snapshot, nil))
			if err != nil || code != 3 {
				t.Fatalf("preflight exit=%d error=%v output=%s", code, err, output.String())
			}
			var result installPreflightResult
			if err := json.Unmarshal(output.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			for _, blocker := range result.Gate.Blockers {
				if blocker == test.want {
					return
				}
			}
			t.Fatalf("blockers %#v do not include %q", result.Gate.Blockers, test.want)
		})
	}
}

func TestInstallPreflightRejectsIncompleteAndAmbiguousPolicy(t *testing.T) {
	const usage = "usage: tongctl preflight --min-disk-bytes BYTES --required-tcp-ports PORT[,PORT...] [--min-memory-kb KB]"
	const invalidPorts = "required TCP ports must be unique integers from 1 through 65535"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, usage},
		{[]string{"--unknown"}, usage},
		{[]string{"--required-tcp-ports", "80"}, usage},
		{[]string{"--min-disk-bytes", "1"}, usage},
		{[]string{"--min-disk-bytes", "0", "--required-tcp-ports", "80"}, usage},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "0"}, invalidPorts},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "80,80"}, invalidPorts},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "80,65536"}, invalidPorts},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "bad"}, invalidPorts},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "80", "extra"}, usage},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "80", "--min-memory-kb"}, usage},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "80", "--min-memory-kb", "not-a-number"}, usage},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "80", "--min-memory-kb", "-1"}, usage},
		{[]string{"--min-disk-bytes", "1", "--required-tcp-ports", "80", "--min-memory-kb", "18446744073709551616"}, usage},
	} {
		var output bytes.Buffer
		code, err := runInstallPreflight(tc.args, &output, func(string) (preflight.Snapshot, error) {
			t.Fatalf("invalid arguments %q called the snapshot collector", tc.args)
			return preflight.Snapshot{}, nil
		})
		if code != 2 || err == nil || err.Error() != tc.want || output.Len() != 0 {
			t.Fatalf("args %q: exit=%d error=%v output=%q, want exit 2 and %q", tc.args, code, err, output.String(), tc.want)
		}
	}
}
