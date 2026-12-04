package preflight

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/parmtech/tong-panel/internal/supportbundle"
)

type osReleaseReadError struct {
	data string
	err  error
}

func (r *osReleaseReadError) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestReadOSReleaseDiscardsPartialIdentityOnReadError(t *testing.T) {
	readErr := errors.New("injected OS-release read failure")
	for _, tc := range []struct {
		name   string
		reader io.Reader
	}{
		{"error before any bytes", iotest.ErrReader(readErr)},
		{"prefix and error together", &osReleaseReadError{data: ubuntu, err: readErr}},
		{"error after prefix", io.MultiReader(strings.NewReader(ubuntu), iotest.ErrReader(readErr))},
		{"error at size limit", io.MultiReader(strings.NewReader(ubuntu+strings.Repeat("#", 64*1024-len(ubuntu))), iotest.ErrReader(readErr))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := readOSReleaseFrom(tc.reader)
			if !errors.Is(err, readErr) || raw != "" {
				t.Fatalf("failed read retained %d OS-release bytes, error %v", len(raw), err)
			}
			if report, err := Evaluate(Snapshot{OSRelease: raw, GOOS: "linux", Arch: "amd64"}); err == nil || report.Candidate {
				t.Fatalf("partial identity accepted by doctor: report %+v, error %v", report, err)
			}
			bundle := supportbundle.Build(supportbundle.Facts{
				OSRelease: raw, GOOS: "linux", Arch: "amd64", CollectionFailed: true,
			})
			if bundle.Diagnostics.OS != "unknown" || bundle.Platform.Distribution != "unknown" || bundle.Collection.Status != "partial" {
				t.Fatalf("partial identity accepted by support bundle: %+v", bundle)
			}
		})
	}
}

func TestReadOSReleaseSizeErrorTakesPrecedenceOverReadError(t *testing.T) {
	reader := &osReleaseReadError{data: ubuntu + strings.Repeat("#", 64*1024+1-len(ubuntu)), err: errors.New("injected read failure")}
	raw, err := readOSReleaseFrom(reader)
	if raw != "" || err == nil || err.Error() != "os-release exceeds 64 KiB" {
		t.Fatalf("oversized read returned %d bytes, error %v", len(raw), err)
	}
}

func TestDetectSnapshotOSReleaseSizeLimit(t *testing.T) {
	const prefix = "ID=ubuntu\nVERSION_ID=24.04\n#"
	atLimit := prefix + strings.Repeat("x", 64*1024-len(prefix))
	path := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(path, []byte(atLimit), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := DetectSnapshot(path)
	if err != nil || snapshot.OSRelease != atLimit {
		t.Fatalf("at 64 KiB: got %d OS-release bytes, error %v", len(snapshot.OSRelease), err)
	}
	if report, err := Detect(path); err != nil || report.OS != "ubuntu" || report.Version != "24.04" {
		t.Fatalf("doctor at 64 KiB: OS %q, version %q, error %v", report.OS, report.Version, err)
	}

	if err := os.WriteFile(path, []byte(atLimit+"x"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err = DetectSnapshot(path)
	if err == nil || snapshot.OSRelease != "" {
		t.Fatalf("over 64 KiB: got %d OS-release bytes, error %v", len(snapshot.OSRelease), err)
	}
	if snapshot.GOOS != runtime.GOOS || snapshot.Arch != runtime.GOARCH {
		t.Fatalf("oversized OS release discarded runtime facts: GOOS %q, arch %q", snapshot.GOOS, snapshot.Arch)
	}
	if _, err := Detect(path); err == nil {
		t.Fatal("doctor accepted an oversized OS release")
	}
}

func TestDetectSnapshotRetainsPartialFactsWhenOSReleaseUnavailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-os-release")
	snapshot, err := DetectSnapshot(path)
	if !os.IsNotExist(err) {
		t.Fatal("OS-release read failure must be preserved")
	}
	if snapshot.OSRelease != "" || snapshot.GOOS != runtime.GOOS || snapshot.Arch != runtime.GOARCH {
		t.Fatal("OS-release failure discarded known runtime facts")
	}
	if _, err := Detect(path); !os.IsNotExist(err) {
		t.Fatal("doctor must retain its existing OS-release error behaviour")
	}
}
