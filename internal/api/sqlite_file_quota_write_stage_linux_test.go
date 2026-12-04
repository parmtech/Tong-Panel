//go:build linux

package api

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/parmtech/tong-panel/internal/files"
)

type quotaReconcileSnapshot struct {
	limitBytes    int64
	usedBytes     int64
	reservedBytes int64
	reconciledAt  int64
}

type quotaReservationSnapshot struct {
	id            string
	reservedBytes int64
	createdAt     int64
}

func readQuotaReconcileSnapshot(t *testing.T, db *sql.DB, tenantID string) quotaReconcileSnapshot {
	t.Helper()
	var snapshot quotaReconcileSnapshot
	if err := db.QueryRow(`SELECT limit_bytes, used_bytes, reserved_bytes, reconciled_at
		FROM tenant_file_quotas WHERE tenant_id=?`, tenantID).Scan(
		&snapshot.limitBytes, &snapshot.usedBytes, &snapshot.reservedBytes, &snapshot.reconciledAt,
	); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func readQuotaReservationSnapshots(t *testing.T, db *sql.DB, tenantID string) []quotaReservationSnapshot {
	t.Helper()
	rows, err := db.Query(`SELECT id, reserved_bytes, created_at
		FROM tenant_file_quota_reservations WHERE tenant_id=? ORDER BY id`, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var snapshots []quotaReservationSnapshot
	for rows.Next() {
		var snapshot quotaReservationSnapshot
		if err := rows.Scan(&snapshot.id, &snapshot.reservedBytes, &snapshot.createdAt); err != nil {
			t.Fatal(err)
		}
		snapshots = append(snapshots, snapshot)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return snapshots
}

func TestQuotaReconcileRejectsRootWriteStageWithoutChangingState(t *testing.T) {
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
	stage := filepath.Join(rootPath, ".tong-stage-0123456789abcdef0123456789abcdef")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	const evidence = "incomplete private write payload"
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

	// The ordinary usage API intentionally keeps its existing behavior and
	// excludes an owned private write stage from the logical usage total.
	if usage, err := roots.MeasureUsageForTenant("tenant-a", 100, 8); err != nil || usage != 4 {
		t.Fatalf("ordinary usage with private stage=%d err=%v, want 4 and nil", usage, err)
	}

	quotaBefore := readQuotaReconcileSnapshot(t, db, "tenant-a")
	reservationsBefore := readQuotaReservationSnapshots(t, db, "tenant-a")
	if quotaBefore != (quotaReconcileSnapshot{limitBytes: 20, usedBytes: 3, reservedBytes: 5, reconciledAt: 100}) {
		t.Fatalf("unexpected initial quota row: %+v", quotaBefore)
	}
	if len(reservationsBefore) != 1 || reservationsBefore[0].reservedBytes != 5 || reservationsBefore[0].createdAt != 100 {
		t.Fatalf("unexpected initial reservation rows: %+v", reservationsBefore)
	}

	// If recovery reaches its upsert, the timestamp would change.
	quota.now = func() time.Time { return time.Unix(200, 0) }
	barrier, _ := newTestLinuxFileMutationBarrier(t)
	quiescer := &testTenantFileQuiescer{}
	err = quota.ReconcileTenantQuotaFromRoots(context.Background(), barrier, quiescer, roots, "tenant-a", 30, 100, 8)
	if !errors.Is(err, files.ErrUsageSnapshotDirty) {
		t.Fatalf("root write stage reconciliation error=%v, want ErrUsageSnapshotDirty", err)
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
	if quiescer.called != 1 || quiescer.resumed != 1 {
		t.Fatalf("quiescer called=%d resumed=%d, want 1 each", quiescer.called, quiescer.resumed)
	}
}

func TestQuotaReconcileUsesOnlySelectedTenantRoot(t *testing.T) {
	db, quota, _ := openFileQuota(t)
	quota.now = func() time.Time { return time.Unix(100, 0) }
	if err := quota.ConfigureTenantQuota("tenant-a", 20, 0); err != nil {
		t.Fatal(err)
	}
	if err := quota.ConfigureTenantQuota("tenant-b", 20, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.Reserve("tenant-b", 5); err != nil {
		t.Fatal(err)
	}

	rootAPath := t.TempDir()
	const usageA = "tenant-a-data"
	if err := os.WriteFile(filepath.Join(rootAPath, "site.bin"), []byte(usageA), 0600); err != nil {
		t.Fatal(err)
	}
	rootA, err := files.OpenRoot(rootAPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rootA.Close()

	rootBPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootBPath, "site.bin"), []byte("bee"), 0600); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(rootBPath, ".tong-stage-0123456789abcdef0123456789abcdef")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	const evidence = "tenant-b private stage"
	if err := os.WriteFile(filepath.Join(stage, "evidence"), []byte(evidence), 0600); err != nil {
		t.Fatal(err)
	}
	rootB, err := files.OpenRoot(rootBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rootB.Close()
	roots, err := files.NewTenantRoots(map[string]*files.Root{"tenant-a": rootA, "tenant-b": rootB})
	if err != nil {
		t.Fatal(err)
	}

	if usage, err := roots.MeasureUsageForQuotaReconciliationForTenant("tenant-a", 100, 8); err != nil || usage != int64(len(usageA)) {
		t.Fatalf("strict tenant A mapping usage=%d err=%v", usage, err)
	}
	if _, err := roots.MeasureUsageForQuotaReconciliationForTenant("tenant-b", 100, 8); !errors.Is(err, files.ErrUsageSnapshotDirty) {
		t.Fatalf("strict tenant B mapping ignored its stage: %v", err)
	}

	bBefore := readQuotaReconcileSnapshot(t, db, "tenant-b")
	bReservationsBefore := readQuotaReservationSnapshots(t, db, "tenant-b")
	if bBefore != (quotaReconcileSnapshot{limitBytes: 20, usedBytes: 3, reservedBytes: 5, reconciledAt: 100}) ||
		len(bReservationsBefore) != 1 || bReservationsBefore[0].reservedBytes != 5 || bReservationsBefore[0].createdAt != 100 {
		t.Fatalf("unexpected initial tenant B state: quota=%+v reservations=%+v", bBefore, bReservationsBefore)
	}

	quota.now = func() time.Time { return time.Unix(200, 0) }
	barrier, _ := newTestLinuxFileMutationBarrier(t)
	quiescer := &testTenantFileQuiescer{}
	if err := quota.ReconcileTenantQuotaFromRoots(context.Background(), barrier, quiescer, roots, "tenant-a", 30, 100, 8); err != nil {
		t.Fatalf("tenant A reconciliation was affected by tenant B's stage: %v", err)
	}
	aAfter := readQuotaReconcileSnapshot(t, db, "tenant-a")
	if aAfter != (quotaReconcileSnapshot{limitBytes: 30, usedBytes: int64(len(usageA)), reservedBytes: 0, reconciledAt: 200}) {
		t.Fatalf("tenant A usage was not reconciled from its root: %+v", aAfter)
	}
	bAfter := readQuotaReconcileSnapshot(t, db, "tenant-b")
	if bAfter != bBefore {
		t.Fatalf("tenant B quota changed during A reconciliation: before=%+v after=%+v", bBefore, bAfter)
	}
	bReservationsAfter := readQuotaReservationSnapshots(t, db, "tenant-b")
	if !reflect.DeepEqual(bReservationsAfter, bReservationsBefore) {
		t.Fatalf("tenant B reservations changed: before=%+v after=%+v", bReservationsBefore, bReservationsAfter)
	}
	if data, err := os.ReadFile(filepath.Join(stage, "evidence")); err != nil || string(data) != evidence {
		t.Fatalf("tenant B stage changed: %q err=%v", data, err)
	}
	if quiescer.called != 1 || quiescer.resumed != 1 {
		t.Fatalf("quiescer called=%d resumed=%d, want 1 each", quiescer.called, quiescer.resumed)
	}
}
