package db

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "waypoint.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if _, err := d.W.ExecContext(ctx, `CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, `INSERT INTO notes(body) VALUES ('hello')`); err != nil {
		t.Fatal(err)
	}
	return d
}

func writeFakeBackup(t *testing.T, dir, name string, size int, modTime time.Time) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func listNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

func TestBackupAtomicAndNoClobber(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)
	dir := filepath.Join(t.TempDir(), "backups")
	out := filepath.Join(dir, "pre-deploy-v1.0.0.db")

	if err := d.Backup(ctx, out); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	fi, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	if names := listNames(t, dir); !slices.Equal(names, []string{"pre-deploy-v1.0.0.db"}) {
		t.Errorf("unexpected leftover files: %v", names)
	}

	// Copy opens as a consistent database with the written row.
	copied, err := OpenExistingForTest(ctx, out)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	var body string
	if err := copied.R.QueryRowContext(ctx, `SELECT body FROM notes WHERE id = 1`).Scan(&body); err != nil || body != "hello" {
		t.Errorf("row in backup = %q, %v; want hello", body, err)
	}
	_ = copied.Close()

	// Second backup to the same path must fail with ErrExist and leave no temp files.
	if err := d.Backup(ctx, out); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second backup err = %v, want os.ErrExist", err)
	}
	if names := listNames(t, dir); !slices.Equal(names, []string{"pre-deploy-v1.0.0.db"}) {
		t.Errorf("temp files left after ErrExist: %v", names)
	}
}

func TestBackupCleansUpOnFailure(t *testing.T) {
	d := openTestDB(t)
	dir := filepath.Join(t.TempDir(), "backups")
	out := filepath.Join(dir, "pre-deploy-v1.0.0.db")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.Backup(ctx, out); err == nil {
		t.Fatal("expected cancelled backup to fail")
	}
	if names := listNames(t, dir); len(names) != 0 {
		t.Errorf("failed backup left partial/temp files behind: %v", names)
	}
}

func TestManagedBackupPrunesNewestAndPreservesDaily(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)
	dir := filepath.Join(t.TempDir(), "backups")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for i, ver := range []string{"v0.1.0", "v0.1.1", "v0.1.2", "v0.1.3", "v0.1.4"} {
		writeFakeBackup(t, dir, "pre-deploy-"+ver+".db", 1024, base.Add(time.Duration(i)*time.Hour))
	}
	writeFakeBackup(t, dir, "waypoint-2026-11-28.db", 2048, base)
	writeFakeBackup(t, dir, "waypoint-2026-11-29.db", 2048, base.Add(24*time.Hour))

	out := filepath.Join(dir, "pre-deploy-v0.1.5.db")
	res, err := d.ManagedBackup(ctx, ManagedBackupOptions{
		Path:        out,
		PrunePrefix: PreDeployBackupPrefix,
		Keep:        3,
	})
	if err != nil {
		t.Fatalf("ManagedBackup: %v", err)
	}
	if res.PruneErr != nil {
		t.Fatalf("PruneErr: %v", res.PruneErr)
	}
	if len(res.Pruned) != 3 {
		t.Errorf("pruned = %v, want 3 oldest pre-deploy files", res.Pruned)
	}
	want := []string{
		"pre-deploy-v0.1.3.db",
		"pre-deploy-v0.1.4.db",
		"pre-deploy-v0.1.5.db",
		"waypoint-2026-11-28.db",
		"waypoint-2026-11-29.db",
	}
	if got := listNames(t, dir); !slices.Equal(got, want) {
		t.Errorf("remaining files = %v, want %v", got, want)
	}
}

func TestManagedBackupSpaceCheckPrePrunesAndFailsWhenShort(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)
	dbSize := d.diskFootprint()
	headroom := int64(10 << 10) // 10 KiB for deterministic math
	need := dbSize + headroom

	// Case 1: tight space, recoverable by pruning excess beyond Keep-1.
	t.Run("prunes excess before copying", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "backups")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		chunk := int(need)
		for i, ver := range []string{"v1.0.0", "v1.0.1", "v1.0.2", "v1.0.3"} {
			writeFakeBackup(t, dir, "pre-deploy-"+ver+".db", chunk, base.Add(time.Duration(i)*time.Hour))
		}
		totalCap := int64(4*chunk) + need/2
		diskFree := func(d string) (int64, int64, error) {
			st, err := BackupDirStats(d)
			if err != nil {
				return 0, 0, err
			}
			used := st.PreDeploy.Bytes + st.Daily.Bytes + st.Other.Bytes
			return totalCap - used, totalCap, nil
		}
		out := filepath.Join(dir, "pre-deploy-v1.0.4.db")
		res, err := d.ManagedBackup(ctx, ManagedBackupOptions{
			Path:          out,
			PrunePrefix:   PreDeployBackupPrefix,
			Keep:          3,
			CheckSpace:    true,
			HeadroomBytes: headroom,
			DiskFree:      diskFree,
		})
		if err != nil {
			t.Fatalf("expected pre-prune to recover space, got: %v", err)
		}
		if len(res.Pruned) != 2 {
			t.Errorf("pruned = %v, want 2 oldest files", res.Pruned)
		}
		want := []string{"pre-deploy-v1.0.2.db", "pre-deploy-v1.0.3.db", "pre-deploy-v1.0.4.db"}
		if got := listNames(t, dir); !slices.Equal(got, want) {
			t.Errorf("files = %v, want %v", got, want)
		}
	})

	// Case 2: very tight space, recoverable only by dropping below Keep-1.
	t.Run("drops below keep-1 when reclaimable suffices", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "backups")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		chunk := int(need)
		writeFakeBackup(t, dir, "pre-deploy-v2.0.0.db", chunk, base)
		writeFakeBackup(t, dir, "pre-deploy-v2.0.1.db", chunk, base.Add(time.Hour))
		totalCap := int64(2*chunk) + 1024 // only 1 KiB free initially
		diskFree := func(d string) (int64, int64, error) {
			st, err := BackupDirStats(d)
			if err != nil {
				return 0, 0, err
			}
			return totalCap - st.PreDeploy.Bytes, totalCap, nil
		}
		out := filepath.Join(dir, "pre-deploy-v2.0.2.db")
		res, err := d.ManagedBackup(ctx, ManagedBackupOptions{
			Path:          out,
			PrunePrefix:   PreDeployBackupPrefix,
			Keep:          3,
			CheckSpace:    true,
			HeadroomBytes: headroom,
			DiskFree:      diskFree,
		})
		if err != nil {
			t.Fatalf("expected dropping oldest retained backup to recover space: %v", err)
		}
		if !slices.Equal(res.Pruned, []string{"pre-deploy-v2.0.0.db"}) {
			t.Errorf("pruned = %v, want [pre-deploy-v2.0.0.db]", res.Pruned)
		}
		want := []string{"pre-deploy-v2.0.1.db", "pre-deploy-v2.0.2.db"}
		if got := listNames(t, dir); !slices.Equal(got, want) {
			t.Errorf("files = %v, want %v", got, want)
		}
	})

	t.Run("keep 1 does not delete the only backup when still short", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "backups")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		writeFakeBackup(t, dir, "pre-deploy-v4.0.0.db", 2048, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
		_, err := d.ManagedBackup(ctx, ManagedBackupOptions{
			Path:          filepath.Join(dir, "pre-deploy-v4.0.1.db"),
			PrunePrefix:   PreDeployBackupPrefix,
			Keep:          1,
			CheckSpace:    true,
			HeadroomBytes: headroom,
			DiskFree:      func(string) (int64, int64, error) { return 1024, need * 4, nil },
		})
		if err == nil || !strings.Contains(err.Error(), "not enough free space") {
			t.Fatalf("err = %v, want not enough free space error", err)
		}
		if got := listNames(t, dir); !slices.Equal(got, []string{"pre-deploy-v4.0.0.db"}) {
			t.Errorf("files = %v, want the only pre-deploy backup kept", got)
		}
	})

	// Case 3: unrecoverable disk full must fail without deleting remaining backups for nothing.
	t.Run("fails without destroying last backup when still short", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "backups")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		// More than Keep-1 old copies: a refused backup still deletes none.
		old := []string{"pre-deploy-v2.9.7.db", "pre-deploy-v2.9.8.db", "pre-deploy-v2.9.9.db", "pre-deploy-v3.0.0.db"}
		for _, name := range old {
			writeFakeBackup(t, dir, name, 16, base)
		}
		writeFakeBackup(t, dir, "waypoint-2026-11-29.db", int(need*2), base)
		diskFree := func(string) (int64, int64, error) { return 1024, need * 4, nil }

		out := filepath.Join(dir, "pre-deploy-v3.0.1.db")
		_, err := d.ManagedBackup(ctx, ManagedBackupOptions{
			Path:          out,
			PrunePrefix:   PreDeployBackupPrefix,
			Keep:          3,
			CheckSpace:    true,
			HeadroomBytes: headroom,
			DiskFree:      diskFree,
		})
		if err == nil || !strings.Contains(err.Error(), "not enough free space") {
			t.Fatalf("err = %v, want not enough free space error", err)
		}
		want := append(slices.Clone(old), "waypoint-2026-11-29.db")
		if got := listNames(t, dir); !slices.Equal(got, want) {
			t.Errorf("files = %v, want %v (nothing deleted)", got, want)
		}
	})
}

func TestManagedBackupExistingTargetPrunesNothing(t *testing.T) {
	d := openTestDB(t)
	dir := t.TempDir()
	base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	names := []string{"pre-deploy-v1.0.0.db", "pre-deploy-v1.0.1.db"}
	for i, name := range names {
		writeFakeBackup(t, dir, name, 2048, base.Add(time.Duration(i)*time.Hour))
	}
	_, err := d.ManagedBackup(context.Background(), ManagedBackupOptions{
		Path:        filepath.Join(dir, names[1]),
		PrunePrefix: PreDeployBackupPrefix,
		Keep:        1,
		CheckSpace:  true,
		DiskFree: func(string) (int64, int64, error) {
			t.Error("space checked for a target that already exists")
			return 0, 0, nil
		},
	})
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("err = %v, want os.ErrExist", err)
	}
	if got := listNames(t, dir); !slices.Equal(got, names) {
		t.Errorf("files = %v, want %v", got, names)
	}
}

func TestRemoveStaleBackupTemps(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	old := now.Add(-staleBackupTempAge - time.Minute)
	stale := []string{
		".pre-deploy-v1.0.0.db.tmp-0123456789abcdef",
		".pre-deploy-v1.0.0.db.tmp-0123456789abcdef-journal",
		".waypoint-2026-11-19.db.tmp-fedcba9876543210",
	}
	for _, name := range stale {
		writeFakeBackup(t, dir, name, 8, old)
	}
	running, err := backupTempPath(filepath.Join(dir, "pre-deploy-v1.0.1.db"))
	if err != nil {
		t.Fatal(err)
	}
	writeFakeBackup(t, dir, filepath.Base(running), 8, now.Add(-time.Minute))
	// A copy the operator named, written to the backup directory.
	for _, name := range []string{".copy.sqlite.tmp-0123456789abcdef", ".copy.sqlite.tmp-0123456789abcdef-wal"} {
		writeFakeBackup(t, dir, name, 8, old)
		stale = append(stale, name)
	}
	slices.Sort(stale)
	// Old files that aren't a backup's temporary file.
	notTemps := []string{"pre-deploy-v0.9.0.db", "notes.tmp-0123456789abcdef", ".manual.db.tmp-xyz"}
	for _, name := range notTemps {
		writeFakeBackup(t, dir, name, 8, old)
	}
	kept := append([]string{filepath.Base(running)}, notTemps...)
	slices.Sort(kept)

	removed, err := RemoveStaleBackupTemps(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(removed)
	if !slices.Equal(removed, stale) {
		t.Errorf("removed = %v, want %v", removed, stale)
	}
	if got := listNames(t, dir); !slices.Equal(got, kept) {
		t.Errorf("files = %v, want %v", got, kept)
	}
	if removed, err := RemoveStaleBackupTemps(filepath.Join(dir, "missing"), now); err != nil || removed != nil {
		t.Errorf("missing dir = %v, %v; want nil, nil", removed, err)
	}
}

func TestManagedBackupUniqueSuffix(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t)
	dir := filepath.Join(t.TempDir(), "backups")
	out := filepath.Join(dir, "pre-deploy-v1.2.3.db")

	now := time.Date(2026, 11, 29, 19, 45, 0, 0, time.UTC)
	if _, err := d.ManagedBackup(ctx, ManagedBackupOptions{Path: out, UniqueSuffix: true, Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	res, err := d.ManagedBackup(ctx, ManagedBackupOptions{
		Path:         out,
		UniqueSuffix: true,
		PrunePrefix:  PreDeployBackupPrefix,
		Keep:         3,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("second unique backup: %v", err)
	}
	wantPath := filepath.Join(dir, "pre-deploy-v1.2.3-20261129T194500Z.db")
	if res.Path != wantPath {
		t.Errorf("path = %q, want %q", res.Path, wantPath)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Errorf("unique backup missing: %v", err)
	}
}

func TestBackupDirStats(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	st, err := BackupDirStats(missing)
	if err != nil || st != (BackupStats{}) {
		t.Fatalf("missing dir stats = %+v, %v; want zero, nil", st, err)
	}

	dir := t.TempDir()
	now := time.Now()
	writeFakeBackup(t, dir, "waypoint-2026-11-28.db", 100, now)
	writeFakeBackup(t, dir, "waypoint-2026-11-29.db", 250, now)
	writeFakeBackup(t, dir, "pre-deploy-v0.1.0.db", 400, now)
	writeFakeBackup(t, dir, "pre-deploy-v0.1.1.db", 500, now)
	writeFakeBackup(t, dir, "pre-deploy-v0.1.2.db", 600, now)
	writeFakeBackup(t, dir, "manual-copy.db", 77, now)
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o750); err != nil {
		t.Fatal(err)
	}

	st, err = BackupDirStats(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := BackupStats{
		Daily:     BackupKindStats{Files: 2, Bytes: 350},
		PreDeploy: BackupKindStats{Files: 3, Bytes: 1500},
		Other:     BackupKindStats{Files: 1, Bytes: 77},
	}
	if st != want {
		t.Errorf("stats = %+v, want %+v", st, want)
	}
}

// Copies deleted to make room can't come back if the backup then fails, so
// the newest stays until the new copy is in place.
func TestManagedBackupSpaceKeepsNewestWhenBackupFails(t *testing.T) {
	d := openTestDB(t)
	headroom := int64(10 << 10)
	need := d.diskFootprint() + headroom
	base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	free := func(totalCap int64) func(string) (int64, int64, error) {
		return func(dir string) (int64, int64, error) {
			st, err := BackupDirStats(dir)
			if err != nil {
				return 0, 0, err
			}
			return totalCap - st.PreDeploy.Bytes, totalCap, nil
		}
	}

	t.Run("refuses when only the newest would make room", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeBackup(t, dir, "pre-deploy-v2.0.0.db", 16, base)
		writeFakeBackup(t, dir, "pre-deploy-v2.0.1.db", int(need), base.Add(time.Hour))
		_, err := d.ManagedBackup(context.Background(), ManagedBackupOptions{
			Path: filepath.Join(dir, "pre-deploy-v2.0.2.db"), PrunePrefix: PreDeployBackupPrefix, Keep: 3,
			CheckSpace: true, HeadroomBytes: headroom, DiskFree: free(need + 16 + 1024),
		})
		if err == nil || !strings.Contains(err.Error(), "not enough free space") {
			t.Fatalf("err = %v, want not enough free space", err)
		}
		if got, want := listNames(t, dir), []string{"pre-deploy-v2.0.0.db", "pre-deploy-v2.0.1.db"}; !slices.Equal(got, want) {
			t.Errorf("files = %v, want %v", got, want)
		}
	})

	t.Run("cancelled backup leaves the newest", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeBackup(t, dir, "pre-deploy-v2.0.0.db", int(need), base)
		writeFakeBackup(t, dir, "pre-deploy-v2.0.1.db", int(need), base.Add(time.Hour))
		calls := 0
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		diskFree := free(2*need + 1024)
		_, err := d.ManagedBackup(ctx, ManagedBackupOptions{
			Path: filepath.Join(dir, "pre-deploy-v2.0.2.db"), PrunePrefix: PreDeployBackupPrefix, Keep: 3,
			CheckSpace: true, HeadroomBytes: headroom,
			DiskFree: func(dir string) (int64, int64, error) {
				// Cancel once room has been made, so the copy itself fails.
				if calls++; calls > 1 {
					cancel()
				}
				return diskFree(dir)
			},
		})
		if err == nil {
			t.Fatal("expected the cancelled backup to fail")
		}
		if got, want := listNames(t, dir), []string{"pre-deploy-v2.0.1.db"}; !slices.Equal(got, want) {
			t.Errorf("files = %v, want %v", got, want)
		}
	})

	t.Run("cancelled before making room deletes nothing", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeBackup(t, dir, "pre-deploy-v2.0.0.db", int(need), base)
		writeFakeBackup(t, dir, "pre-deploy-v2.0.1.db", int(need), base.Add(time.Hour))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := d.ManagedBackup(ctx, ManagedBackupOptions{
			Path: filepath.Join(dir, "pre-deploy-v2.0.2.db"), PrunePrefix: PreDeployBackupPrefix, Keep: 3,
			CheckSpace: true, HeadroomBytes: headroom, DiskFree: free(2*need + 1024),
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if got, want := listNames(t, dir), []string{"pre-deploy-v2.0.0.db", "pre-deploy-v2.0.1.db"}; !slices.Equal(got, want) {
			t.Errorf("files = %v, want %v", got, want)
		}
	})
}

func TestManagedBackupSweepsStaleTempsBesideIt(t *testing.T) {
	d := openTestDB(t)
	dir := t.TempDir()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	writeFakeBackup(t, dir, ".copy.sqlite.tmp-0123456789abcdef", 8, now.Add(-staleBackupTempAge-time.Minute))
	if _, err := d.ManagedBackup(context.Background(), ManagedBackupOptions{
		Path: filepath.Join(dir, "copy2.sqlite"), Now: func() time.Time { return now },
	}); err != nil {
		t.Fatal(err)
	}
	if got := listNames(t, dir); !slices.Equal(got, []string{"copy2.sqlite"}) {
		t.Errorf("files = %v, want [copy2.sqlite]", got)
	}
}
