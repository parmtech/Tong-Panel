//go:build linux

package files

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestMeasureUsageForQuotaReconciliationRejectsPrivateWriteStages(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withPayload bool
		aged        bool
	}{
		{name: "empty private stage"},
		{name: "aged unlocked stage with payload", withPayload: true, aged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, rootPath := newTestRoot(t)
			const visible = "visible"
			if err := os.WriteFile(filepath.Join(rootPath, "visible.bin"), []byte(visible), 0600); err != nil {
				t.Fatal(err)
			}

			stagePath := filepath.Join(rootPath, writeStagePrefix+strings.Repeat("a", 32))
			if err := os.Mkdir(stagePath, 0700); err != nil {
				t.Fatal(err)
			}
			const payload = "incomplete write"
			if tc.withPayload {
				if err := os.WriteFile(filepath.Join(stagePath, "payload"), []byte(payload), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.aged {
				stale := time.Now().Add(-48 * time.Hour)
				if err := os.Chtimes(stagePath, stale, stale); err != nil {
					t.Fatal(err)
				}
			}

			stageInfo, err := os.Stat(stagePath)
			if err != nil {
				t.Fatal(err)
			}
			stageModTime := stageInfo.ModTime()
			if tc.aged && !stageModTime.Before(time.Now().Add(-time.Hour)) {
				t.Fatalf("stage was not aged: mtime=%v", stageModTime)
			}

			// The stage is deliberately left unlocked. Confirm it is available
			// for a nonblocking exclusive lock, then release it before scanning.
			stageFD, err := unix.Open(stagePath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.Flock(stageFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
				_ = unix.Close(stageFD)
				t.Fatalf("private stage unexpectedly locked: %v", err)
			}
			if err := unix.Flock(stageFD, unix.LOCK_UN); err != nil {
				_ = unix.Close(stageFD)
				t.Fatal(err)
			}
			if err := unix.Close(stageFD); err != nil {
				t.Fatal(err)
			}

			checkStageUnchanged := func() {
				t.Helper()
				info, err := os.Stat(stagePath)
				if err != nil {
					t.Fatalf("stage disappeared: %v", err)
				}
				if !info.IsDir() || info.Mode().Perm() != 0700 || !info.ModTime().Equal(stageModTime) {
					t.Fatalf("stage metadata changed: mode=%v mtime=%v", info.Mode(), info.ModTime())
				}
				entries, err := os.ReadDir(stagePath)
				if err != nil {
					t.Fatalf("read stage contents: %v", err)
				}
				if tc.withPayload {
					if len(entries) != 1 || entries[0].Name() != "payload" {
						t.Fatalf("stage entries changed: %v", entries)
					}
					data, err := os.ReadFile(filepath.Join(stagePath, "payload"))
					if err != nil || string(data) != payload {
						t.Fatalf("stage payload changed: %q err=%v", data, err)
					}
					return
				}
				if len(entries) != 0 {
					t.Fatalf("empty stage gained contents: %v", entries)
				}
			}

			usage, err := root.MeasureUsage(100, 8)
			if err != nil || usage != int64(len(visible)) {
				t.Fatalf("ordinary usage=%d err=%v, want %d and nil", usage, err, len(visible))
			}
			checkStageUnchanged()

			usage, err = root.MeasureUsageForQuotaReconciliation(100, 8)
			if !errors.Is(err, ErrUsageSnapshotDirty) || usage != 0 {
				t.Fatalf("strict usage=%d err=%v, want zero and ErrUsageSnapshotDirty", usage, err)
			}
			checkStageUnchanged()
		})
	}
}
