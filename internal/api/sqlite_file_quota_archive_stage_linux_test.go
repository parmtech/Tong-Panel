//go:build linux

package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/files"
)

func TestQuotaConfigureRetainsStateForArchiveStage(t *testing.T) {
	db, quota, _ := openFileQuota(t)
	quota.now = func() time.Time { return time.Unix(100, 0) }
	if err := quota.ConfigureTenantQuota("tenant-a", 20, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.Reserve("tenant-a", 5); err != nil {
		t.Fatal(err)
	}

	rootPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootPath, "site.bin"), []byte("four"), 0600); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(rootPath, ".tong-archive-stage-0123456789abcdef0123456789abcdef")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	const evidence = "candidate"
	if err := os.WriteFile(filepath.Join(stage, "evidence"), []byte(evidence), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := files.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	roots, err := files.NewTenantRoots(map[string]*files.Root{"tenant-a": root})
	if err != nil {
		t.Fatal(err)
	}

	quotaBefore := readQuotaReconcileSnapshot(t, db, "tenant-a")
	reservationsBefore := readQuotaReservationSnapshots(t, db, "tenant-a")
	quota.now = func() time.Time { return time.Unix(200, 0) }
	err = quota.ConfigureTenantQuotaFromRoots(roots, "tenant-a", 30, 100, 8)
	if !errors.Is(err, files.ErrUsageSnapshotDirty) {
		t.Fatalf("unresolved archive stage configuration error=%v, want ErrUsageSnapshotDirty", err)
	}
	if got := readQuotaReconcileSnapshot(t, db, "tenant-a"); got != quotaBefore {
		t.Fatalf("quota row changed: before=%+v after=%+v", quotaBefore, got)
	}
	if got := readQuotaReservationSnapshots(t, db, "tenant-a"); !reflect.DeepEqual(got, reservationsBefore) {
		t.Fatalf("reservation rows changed: before=%+v after=%+v", reservationsBefore, got)
	}
	if data, err := os.ReadFile(filepath.Join(stage, "evidence")); err != nil || string(data) != evidence {
		t.Fatalf("stage evidence changed: %q err=%v", data, err)
	}
	if entries, err := os.ReadDir(stage); err != nil || len(entries) != 1 || entries[0].Name() != "evidence" {
		t.Fatalf("stage contents changed: entries=%v err=%v", entries, err)
	}
}

// Synthetic private stage in a test-owned temporary root models unresolved
// archive evidence; no real stage or production reservation is removed.
func TestQuotaReconcileRetainsReservationsForArchiveStage(t *testing.T) {
	db, quota, _ := openFileQuota(t)
	quota.now = func() time.Time { return time.Unix(300, 0) }
	if err := quota.ConfigureTenantQuota("tenant-a", 20, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.Reserve("tenant-a", 5); err != nil {
		t.Fatal(err)
	}
	rootPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootPath, "site.bin"), []byte("four"), 0600); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(rootPath, ".tong-archive-stage-0123456789abcdef0123456789abcdef")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "evidence"), []byte("candidate"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := files.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	roots, err := files.NewTenantRoots(map[string]*files.Root{"tenant-a": root})
	if err != nil {
		t.Fatal(err)
	}
	barrier, _ := newTestLinuxFileMutationBarrier(t)
	quiescer := &testTenantFileQuiescer{}
	quotaBefore := readQuotaReconcileSnapshot(t, db, "tenant-a")
	reservationsBefore := readQuotaReservationSnapshots(t, db, "tenant-a")
	quota.now = func() time.Time { return time.Unix(400, 0) }
	err = quota.ReconcileTenantQuotaFromRoots(context.Background(), barrier, quiescer, roots, "tenant-a", 20, 100, 8)
	if !errors.Is(err, files.ErrUsageSnapshotDirty) {
		t.Fatalf("unresolved archive stage accepted: %v", err)
	}
	if got := readQuotaReconcileSnapshot(t, db, "tenant-a"); got != quotaBefore {
		t.Fatalf("quota row changed: before=%+v after=%+v", quotaBefore, got)
	}
	if got := readQuotaReservationSnapshots(t, db, "tenant-a"); !reflect.DeepEqual(got, reservationsBefore) {
		t.Fatalf("reservation rows changed: before=%+v after=%+v", reservationsBefore, got)
	}
	if used, reserved := quotaCounts(t, db, "tenant-a"); used != 0 || reserved != 5 {
		t.Fatalf("quota changed: used=%d reserved=%d", used, reserved)
	}
	var remaining int
	if err := db.QueryRow(`SELECT count(*) FROM tenant_file_quota_reservations WHERE tenant_id='tenant-a'`).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("reservation rows=%d err=%v", remaining, err)
	}
	if data, err := os.ReadFile(filepath.Join(stage, "evidence")); err != nil || string(data) != "candidate" {
		t.Fatalf("stage changed: %q %v", data, err)
	}
	if quiescer.called != 1 || quiescer.resumed != 1 {
		t.Fatalf("quiescer called=%d resumed=%d", quiescer.called, quiescer.resumed)
	}
	// Only the synthetic test fixture is removed here; real unresolved stages
	// require supervised reconciliation, which this test does not implement.
	if err := os.RemoveAll(stage); err != nil {
		t.Fatal(err)
	}
	if err := quota.ReconcileTenantQuotaFromRoots(context.Background(), barrier, quiescer, roots, "tenant-a", 20, 100, 8); err != nil {
		t.Fatal(err)
	}
	if used, reserved := quotaCounts(t, db, "tenant-a"); used != 4 || reserved != 0 {
		t.Fatalf("recovery after test cleanup: used=%d reserved=%d", used, reserved)
	}
}
