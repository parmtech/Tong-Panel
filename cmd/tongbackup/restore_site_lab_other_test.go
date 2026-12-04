//go:build !linux

package main

import (
	"bytes"
	"io"
	"testing"
)

type restoreSiteLabCountingReader struct {
	reads int
}

func (r *restoreSiteLabCountingReader) Read([]byte) (int, error) {
	r.reads++
	return 0, io.EOF
}

func TestRestoreSiteLabRejectsUnsupportedPlatformBeforeIO(t *testing.T) {
	input := &restoreSiteLabCountingReader{}
	var stdout, stderr bytes.Buffer
	err := run(
		[]string{
			"restore-site-lab",
			"--tenant=tenant-a",
			"--key-file=unused-key",
			"--root=unused-root",
			"--destination=site",
			"--disposable-only",
		},
		input,
		&stdout,
		&stderr,
	)
	if err == nil || err.Error() != "restore-site-lab is supported only on Linux" {
		t.Fatalf("run() error = %v, want unsupported-platform error", err)
	}
	if input.reads != 0 {
		t.Fatalf("restore command read stdin %d times before refusing platform", input.reads)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("restore command wrote output before refusing platform: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}
