package db

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// openProdForTest initializes a migrated DB file quickly via OpenFresh, then
// reopens it via Open (non-test mode) so production pragmas and the dedicated
// checkpointer are active.
func openProdForTest(t *testing.T, interval time.Duration) *DB {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prod.db")
	fresh, err := OpenFresh(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	orig := checkpointInterval
	checkpointInterval = interval
	d, err := Open(ctx, path)
	checkpointInterval = orig
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return d
}

func TestOpenProdDisablesAutoCheckpointAndOffloadsToCkpt(t *testing.T) {
	ctx := context.Background()
	// Use a long interval so only explicit Checkpoint calls flush the WAL here.
	d := openProdForTest(t, time.Hour)

	var autoCkpt, journalLimit int64
	if err := d.W.QueryRowContext(ctx, `PRAGMA wal_autocheckpoint`).Scan(&autoCkpt); err != nil {
		t.Fatal(err)
	}
	if autoCkpt != 0 {
		t.Fatalf("W wal_autocheckpoint = %d, want 0", autoCkpt)
	}
	if err := d.W.QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&journalLimit); err != nil {
		t.Fatal(err)
	}
	if journalLimit != 67108864 {
		t.Fatalf("W journal_size_limit = %d, want 67108864", journalLimit)
	}
	if d.ckpt == nil {
		t.Fatal("production DB has nil ckpt pool")
	}

	if _, err := d.W.ExecContext(ctx, `CREATE TABLE wal_test (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		t.Fatal(err)
	}

	// Write > 1,000 pages across multiple commits with NO reader blocking
	// checkpoints. With SQLite's default wal_autocheckpoint=1000, W would have
	// synchronously checkpointed and reset the WAL mid-way; with
	// wal_autocheckpoint(0), all frames stay in the WAL until Checkpoint runs.
	blob := bytes.Repeat([]byte("x"), 4000)
	for batch := 0; batch < 12; batch++ {
		tx, err := d.W.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 100; i++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO wal_test(payload) VALUES (?)`, blob); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	fi, err := os.Stat(d.path + "-wal")
	if err != nil {
		t.Fatalf("stat wal: %v", err)
	}
	if fi.Size() < 1000*4096 {
		t.Fatalf("WAL size = %d bytes, expected >= %d (auto-checkpoint should be disabled on W)", fi.Size(), 1000*4096)
	}

	// Hold a read snapshot on R, write another batch on W, and verify PASSIVE
	// checkpoint cannot advance past the active reader's mark until the reader
	// finishes, then checkpoints cleanly once released.
	rtx, err := d.R.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var beforeCount int
	if err := rtx.QueryRowContext(ctx, `SELECT count(*) FROM wal_test`).Scan(&beforeCount); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}
	if beforeCount != 1200 {
		_ = rtx.Rollback()
		t.Fatalf("count = %d, want 1200", beforeCount)
	}

	// Write more frames after the reader's snapshot.
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO wal_test(payload) VALUES (?)`, blob); err != nil {
			_ = tx.Rollback()
			_ = rtx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}

	// While the reader holds its snapshot, PASSIVE checkpoint leaves the
	// post-snapshot frames uncheckpointed (busy=1 or checkpointed < log).
	busy, logPages, checkpointed, err := d.Checkpoint(ctx)
	if err != nil {
		_ = rtx.Rollback()
		t.Fatalf("Checkpoint while reader active: %v", err)
	}
	if logPages < 1200 {
		_ = rtx.Rollback()
		t.Fatalf("logPages = %d, want >= 1200 (proving W did not auto-checkpoint)", logPages)
	}
	if busy == 0 && checkpointed >= logPages {
		_ = rtx.Rollback()
		t.Fatalf("expected active reader to prevent full checkpoint: busy=%d log=%d checkpointed=%d", busy, logPages, checkpointed)
	}

	if err := rtx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Once the reader releases its snapshot, Checkpoint finishes all frames.
	busy, logPages, checkpointed, err = d.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint after reader released: %v", err)
	}
	if busy != 0 || logPages == 0 || checkpointed != logPages {
		t.Fatalf("after reader release: busy=%d log=%d checkpointed=%d, want busy=0 and checkpointed==log>0", busy, logPages, checkpointed)
	}
}

func TestCheckpointConcurrentWithWrites(t *testing.T) {
	ctx := context.Background()
	d := openProdForTest(t, 15*time.Millisecond)

	if _, err := d.W.ExecContext(ctx, `CREATE TABLE conc_test (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		t.Fatal(err)
	}

	blob := bytes.Repeat([]byte("w"), 4000)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Writer goroutine writing continuously on d.W.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 80; i++ {
			tx, err := d.W.BeginTx(ctx, nil)
			if err != nil {
				errCh <- err
				return
			}
			for j := 0; j < 5; j++ {
				if _, err := tx.ExecContext(ctx, `INSERT INTO conc_test(payload) VALUES (?)`, blob); err != nil {
					_ = tx.Rollback()
					errCh <- err
					return
				}
			}
			if err := tx.Commit(); err != nil {
				errCh <- err
				return
			}
		}
		close(stop)
	}()

	// Explicit Checkpoint caller running concurrently on d.ckpt.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, _, _, err := d.Checkpoint(ctx); err != nil {
				errCh <- err
				return
			}
		}
	}()

	// Concurrent reader on d.R.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			var n int
			if err := d.R.QueryRowContext(ctx, `SELECT count(*) FROM conc_test`).Scan(&n); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent write/checkpoint/read failed: %v", err)
	}

	var total int
	if err := d.R.QueryRowContext(ctx, `SELECT count(*) FROM conc_test`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 400 {
		t.Fatalf("total rows = %d, want 400", total)
	}
}

func TestBackgroundCheckpointerAndCleanClose(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bg.db")
	fresh, err := OpenFresh(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}

	openCtx, openCancel := context.WithCancel(ctx)
	orig := checkpointInterval
	checkpointInterval = 20 * time.Millisecond
	d, err := Open(openCtx, path)
	checkpointInterval = orig
	openCancel() // Open's ctx must not control the background checkpointer lifecycle.
	if err != nil {
		t.Fatal(err)
	}

	if _, err := d.W.ExecContext(ctx, `CREATE TABLE bg_test (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		_ = d.Close()
		t.Fatal(err)
	}
	// Flush initial schema creation so baseline db size is stable.
	if _, _, _, err := d.Checkpoint(ctx); err != nil {
		_ = d.Close()
		t.Fatal(err)
	}
	baseInfo, err := os.Stat(path)
	if err != nil {
		_ = d.Close()
		t.Fatal(err)
	}

	// Write ~800 KiB; without background checkpointing, the main DB file size
	// stays at baseInfo.Size() because wal_autocheckpoint is 0.
	blob := bytes.Repeat([]byte("b"), 4000)
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		_ = d.Close()
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO bg_test(payload) VALUES (?)`, blob); err != nil {
			_ = tx.Rollback()
			_ = d.Close()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = d.Close()
		t.Fatal(err)
	}

	// Wait for the background checkpointer to flush frames into the main DB file.
	deadline := time.Now().Add(3 * time.Second)
	var grew bool
	for time.Now().Before(deadline) {
		fi, err := os.Stat(path)
		if err == nil && fi.Size() >= baseInfo.Size()+400*1024 {
			grew = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !grew {
		_ = d.Close()
		t.Fatalf("background checkpointer did not flush WAL frames into main DB file")
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-d.ckptDone:
	default:
		t.Fatal("background checkpointer goroutine did not exit before Close returned")
	}
	// Closing again must remain safe.
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestCheckpointFallbackInTestMode(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "testmode.db"))
	if err != nil {
		t.Fatal(err)
	}
	if d.ckpt != nil {
		_ = d.Close()
		t.Fatal("testMode DB should have nil ckpt pool")
	}
	if _, _, _, err := d.Checkpoint(ctx); err != nil {
		_ = d.Close()
		t.Fatalf("Checkpoint in testMode: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close in testMode: %v", err)
	}
}
