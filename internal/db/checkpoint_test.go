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

func TestCheckpointHandlerReportsStarvationAndRateLimits(t *testing.T) {
	ctx := context.Background()
	origPages := checkpointWarnPages
	origEvery := checkpointWarnEvery
	origDelay := checkpointDrainDelay
	t.Cleanup(func() {
		checkpointWarnPages = origPages
		checkpointWarnEvery = origEvery
		checkpointDrainDelay = origDelay
	})
	checkpointWarnPages = 50
	checkpointWarnEvery = 150 * time.Millisecond
	checkpointDrainDelay = 5 * time.Millisecond

	d := openProdForTest(t, 15*time.Millisecond)

	if _, err := d.W.ExecContext(ctx, `CREATE TABLE wal_starve (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		t.Fatal(err)
	}

	var (
		mu      sync.Mutex
		issues  []CheckpointIssue
		issueAt []time.Time
	)
	d.SetCheckpointHandler(func(ev CheckpointIssue) {
		mu.Lock()
		issues = append(issues, ev)
		issueAt = append(issueAt, time.Now())
		mu.Unlock()
	})
	countIssues := func() (int, []CheckpointIssue) {
		mu.Lock()
		defer mu.Unlock()
		cp := append([]CheckpointIssue(nil), issues...)
		return len(cp), cp
	}

	// Hold an active read snapshot so PASSIVE checkpoints cannot advance past it.
	rtx, err := d.R.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Rollback() }()
	var n int
	if err := rtx.QueryRowContext(ctx, `SELECT count(*) FROM wal_starve`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	// Write > checkpointWarnPages (50 pages) while the reader holds its snapshot.
	blob := bytes.Repeat([]byte("s"), 4000)
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 80; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO wal_starve(payload) VALUES (?)`, blob); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Expect first starvation alert.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, _ := countIssues(); c >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c, got := countIssues()
	if c == 0 {
		busy, logPages, checkpointed, cerr := d.Checkpoint(ctx)
		t.Fatalf("expected starvation CheckpointIssue from background checkpointer, got none (Checkpoint returned busy=%d log=%d checkpointed=%d err=%v)", busy, logPages, checkpointed, cerr)
	}
	first := got[0]
	if first.Err != nil {
		t.Fatalf("first issue had unexpected Err: %v", first.Err)
	}
	if first.LogPages < checkpointWarnPages || (first.Busy == 0 && first.Checkpointed >= first.LogPages) {
		t.Fatalf("first issue = %+v, want LogPages >= %d and blocked (Busy != 0 or Checkpointed < LogPages)", first, checkpointWarnPages)
	}

	// After checkpointWarnEvery elapses, starvation still persists so a second alert fires.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c3, _ := countIssues(); c3 > c {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if c3, _ := countIssues(); c3 <= c {
		t.Fatalf("expected second alert after %v cooldown, still have %d", checkpointWarnEvery, c3)
	}
	// Rate limit: lastWarn is set just before the handler runs, so alerts
	// come about checkpointWarnEvery apart however late the scheduler runs
	// the test; half of it is slack for the handler's own timestamp, and an
	// unlimited checkpointer would alert every 15ms tick.
	mu.Lock()
	gap := issueAt[c].Sub(issueAt[c-1])
	mu.Unlock()
	if gap < checkpointWarnEvery/2 {
		t.Fatalf("rate limit failed: alerts %d and %d came %v apart, want about %v", c, c+1, gap, checkpointWarnEvery)
	}
}

func TestCheckpointHandlerReportsErrorAndRateLimits(t *testing.T) {
	ctx := context.Background()
	origEvery := checkpointWarnEvery
	t.Cleanup(func() {
		checkpointWarnEvery = origEvery
	})
	checkpointWarnEvery = 150 * time.Millisecond

	d := openProdForTest(t, 15*time.Millisecond)

	var (
		mu      sync.Mutex
		issues  []CheckpointIssue
		issueAt []time.Time
	)
	d.SetCheckpointHandler(func(ev CheckpointIssue) {
		mu.Lock()
		issues = append(issues, ev)
		issueAt = append(issueAt, time.Now())
		mu.Unlock()
	})
	countIssues := func() (int, []CheckpointIssue) {
		mu.Lock()
		defer mu.Unlock()
		cp := append([]CheckpointIssue(nil), issues...)
		return len(cp), cp
	}

	// Cancelled context must return quietly without firing the handler.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var lastWarn time.Time
	d.checkpointTick(canceledCtx, &lastWarn)
	if c, got := countIssues(); c != 0 {
		t.Fatalf("canceled context triggered handler: %+v", got)
	}

	// Force d.Checkpoint to fail on the background checkpointer by closing d.ckpt.
	if err := d.ckpt.Close(); err != nil {
		t.Fatalf("close ckpt pool: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, _ := countIssues(); c >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c, got := countIssues()
	if c == 0 {
		t.Fatal("expected error CheckpointIssue from background checkpointer, got none")
	}
	if got[0].Err == nil {
		t.Fatalf("expected non-nil Err in CheckpointIssue, got %+v", got[0])
	}

	// After checkpointWarnEvery, a follow-up error alert is emitted.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c3, _ := countIssues(); c3 > c {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if c3, _ := countIssues(); c3 <= c {
		t.Fatalf("expected second error alert after %v cooldown, still have %d", checkpointWarnEvery, c3)
	}
	// Rate limit: lastWarn is set just before the handler runs, so alerts
	// come about checkpointWarnEvery apart however late the scheduler runs
	// the test; half of it is slack for the handler's own timestamp, and an
	// unlimited checkpointer would alert every 15ms tick.
	mu.Lock()
	gap := issueAt[c].Sub(issueAt[c-1])
	mu.Unlock()
	if gap < checkpointWarnEvery/2 {
		t.Fatalf("rate limit failed: alerts %d and %d came %v apart, want about %v", c, c+1, gap, checkpointWarnEvery)
	}
}

func TestCheckpointTickDoesNotWarnOnTinyTrailingReaderOverlap(t *testing.T) {
	ctx := context.Background()
	origPages := checkpointWarnPages
	origDelay := checkpointDrainDelay
	t.Cleanup(func() {
		checkpointWarnPages = origPages
		checkpointDrainDelay = origDelay
	})
	checkpointWarnPages = 50
	checkpointDrainDelay = 2 * time.Millisecond

	// Long background interval so only our explicit checkpointTick calls run.
	d := openProdForTest(t, time.Hour)
	if _, err := d.W.ExecContext(ctx, `CREATE TABLE wal_overlap (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		t.Fatal(err)
	}

	var (
		mu     sync.Mutex
		issues []CheckpointIssue
	)
	d.SetCheckpointHandler(func(ev CheckpointIssue) {
		mu.Lock()
		issues = append(issues, ev)
		mu.Unlock()
	})

	// Write > checkpointWarnPages (60 pages) BEFORE starting a reader, then
	// hold a reader at that frame and write just 2 more pages. PASSIVE
	// checkpoints all 60 prior pages and stops only 2 frames short of logPages
	// (the production #29186 pattern: busy=0 log_pages=15543 checkpointed=15541).
	blob := bytes.Repeat([]byte("o"), 4000)
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 65; i++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO wal_overlap(payload) VALUES (?)`, blob); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	rtx, err := d.R.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Rollback() }()
	var n int
	if err := rtx.QueryRowContext(ctx, `SELECT count(*) FROM wal_overlap`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	if _, err := d.W.ExecContext(ctx, `INSERT INTO wal_overlap(payload) VALUES (?)`, blob); err != nil {
		t.Fatal(err)
	}

	var lastWarn time.Time
	d.checkpointTick(ctx, &lastWarn)

	mu.Lock()
	got := append([]CheckpointIssue(nil), issues...)
	mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("tiny trailing overlap fired false-positive starvation warning: %+v", got)
	}
}

func TestCheckpointTickRetriesToDrainLargeWALWithShortReader(t *testing.T) {
	ctx := context.Background()
	origPages := checkpointWarnPages
	origDelay := checkpointDrainDelay
	t.Cleanup(func() {
		checkpointWarnPages = origPages
		checkpointDrainDelay = origDelay
	})
	// Match production proportions: logPages >= checkpointDrainPages (2000),
	// well below checkpointWarnPages*4, with only a few uncheckpointed trailing
	// frames held by a short reader that exits during the drain retry window.
	checkpointWarnPages = 8000
	checkpointDrainDelay = 25 * time.Millisecond

	d := openProdForTest(t, time.Hour)
	if _, err := d.W.ExecContext(ctx, `CREATE TABLE wal_drain (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		t.Fatal(err)
	}

	blob := bytes.Repeat([]byte("d"), 4000)
	for b := 0; b < 21; b++ {
		tx, err := d.W.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 100; i++ {
			if _, err := tx.ExecContext(ctx, `INSERT INTO wal_drain(payload) VALUES (?)`, blob); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	// Start a short reader before committing 2 trailing pages so PASSIVE stops
	// with uncheckpointed == 2 while logPages > checkpointDrainPages.
	rtx, err := d.R.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := rtx.QueryRowContext(ctx, `SELECT count(*) FROM wal_drain`).Scan(&n); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, `INSERT INTO wal_drain(payload) VALUES (?)`, blob); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}

	// Release the short reader halfway through the first drain retry delay.
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(checkpointDrainDelay / 2)
		_ = rtx.Rollback()
	}()

	var lastWarn time.Time
	d.checkpointTick(ctx, &lastWarn)
	<-done

	// If checkpointTick retried and fully drained the WAL (checkpointed == logPages)
	// before returning, the next write wraps the WAL back to frame 1 so logPages
	// drops from >2000 to just a handful of pages. If checkpointTick bailed out
	// on i == 0, the WAL could not wrap and logPages stays >2000.
	if _, err := d.W.ExecContext(ctx, `INSERT INTO wal_drain(payload) VALUES (?)`, blob); err != nil {
		t.Fatal(err)
	}
	_, logPages, _, err := d.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if logPages >= checkpointDrainPages {
		t.Fatalf("WAL did not wrap after checkpointTick (logPages=%d >= %d): drain retry loop failed to drain short reader overlap", logPages, checkpointDrainPages)
	}
}
