// Package db opens Waypoint's SQLite database and applies its migrations.
//
// SQLite allows one writer at a time, so the database is opened twice: a
// single-connection pool for writes (transactions never wait on each other's
// locks, they queue in Go instead) and a wider pool for reads, which WAL mode
// lets run concurrently with the writer.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

var (
	// checkpointInterval is how often the background checkpointer runs
	// PRAGMA wal_checkpoint(PASSIVE) on a production DB's dedicated connection.
	checkpointInterval = 5 * time.Second
	// checkpointDrainDelay is the pause between retries when a PASSIVE
	// checkpoint leaves frames uncheckpointed past the drain threshold.
	checkpointDrainDelay = 100 * time.Millisecond
	// checkpointWarnPages is the WAL page high-watermark (~32 MiB at 4 KiB
	// pages) above which a reader-blocked PASSIVE checkpoint triggers a warning.
	checkpointWarnPages = 8000
	// checkpointWarnEvery rate-limits repeated checkpoint error/starvation alerts.
	checkpointWarnEvery = time.Minute
)

// CheckpointIssue reports a WAL checkpoint error or high-watermark starvation
// when an active reader prevents PASSIVE checkpoints from draining the WAL.
type CheckpointIssue struct {
	Busy         int
	LogPages     int
	Checkpointed int
	Err          error
}

const (
	checkpointDrainPages    = 2000
	checkpointDrainMaxRetry = 5
)

// DB holds the write, read, and checkpoint pools for one database file.
type DB struct {
	W           *sql.DB // single connection, all writes
	R           *sql.DB // concurrent reads
	ckpt        *sql.DB // dedicated connection for PASSIVE WAL checkpoints (nil in testMode)
	ckptCancel  context.CancelFunc
	ckptDone    chan struct{}
	ckptHandler atomic.Pointer[func(CheckpointIssue)]
	path        string
	mon         *monitor
}

func escapeURIPath(path string) string {
	return strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
}

func dsn(path string, readOnly bool) string {
	return dsnMode(path, readOnly, false)
}

func dsnMode(path string, readOnly, testMode bool) string {
	q := url.Values{}
	var pragmas []string
	if !readOnly {
		pragmas = append(pragmas, "journal_mode(WAL)", "foreign_keys(1)")
	}
	pragmas = append(pragmas, "busy_timeout(10000)", "temp_store(MEMORY)")
	if testMode {
		// Temp-dir test databases need no crash durability and open thousands
		// of times per CI run; smaller cache and no mmap keep RSS bounded.
		if !readOnly {
			pragmas = append(pragmas, "synchronous(OFF)")
		}
		pragmas = append(pragmas, "cache_size(-4000)")
	} else {
		if !readOnly {
			// WP-2377: disable synchronous auto-checkpoints on the single writer
			// connection W; a dedicated connection runs PASSIVE checkpoints in
			// the background so writers never stall behind a WAL flush + fsync.
			pragmas = append(pragmas, walWriterPragmas...)
		}
		pragmas = append(pragmas, "cache_size(-32000)", "mmap_size(268435456)")
	}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	return "file:" + escapeURIPath(path) + "?" + q.Encode()
}

// walWriterPragmas are the WAL settings the writer W and the background
// checkpointer must agree on: no auto-checkpoint on commit, and the WAL file
// truncated back to 64 MiB after a checkpoint.
var walWriterPragmas = []string{
	"synchronous(NORMAL)",
	"wal_autocheckpoint(0)",
	fmt.Sprintf("journal_size_limit(%d)", 64<<20),
}

func checkpointDSN(path string) string {
	q := url.Values{}
	for _, p := range append([]string{
		"busy_timeout(5000)",
		"temp_store(MEMORY)",
		"cache_size(-8000)",
	}, walWriterPragmas...) {
		q.Add("_pragma", p)
	}
	return "file:" + escapeURIPath(path) + "?" + q.Encode()
}

// Open opens (creating if needed) the database at path and migrates it.
// path ":memory:" is not supported because the two pools would see different
// databases; tests use a temp file.
func Open(ctx context.Context, path string) (*DB, error) {
	return open(ctx, path, true, false)
}

// OpenExistingForTest opens an already-migrated database file (such as a test
// snapshot copied from VACUUM INTO) without re-running migrations, using the
// test pool settings. For tests.
func OpenExistingForTest(ctx context.Context, path string) (*DB, error) {
	return open(ctx, path, false, true)
}

func open(ctx context.Context, path string, runMigrate, testMode bool) (*DB, error) {
	mon := &monitor{threshold: slowThreshold(), floor: totalsFloor, callers: map[string]*CallerTotal{}}
	w := openPool(dsnMode(path, false, testMode), "write", mon)
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	if err := w.PingContext(ctx); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if runMigrate {
		if err := migrate(ctx, w); err != nil {
			_ = w.Close()
			return nil, err
		}
	}
	r := openPool(dsnMode(path, true, testMode), "read", mon)
	if testMode {
		// Nested readers (e.g. usageSessionMetaN, scanAssistant) hold two read
		// connections at once; keep 4 open and idle so concurrent nested readers
		// never deadlock while staying smaller than NumCPU pools.
		r.SetMaxOpenConns(4)
		r.SetMaxIdleConns(4)
	} else {
		n := max(4, runtime.NumCPU())
		r.SetMaxOpenConns(n)
		r.SetMaxIdleConns(n)
	}
	d := &DB{W: w, R: r, path: path, mon: mon}
	if !testMode {
		ckpt, err := sql.Open("sqlite", checkpointDSN(path))
		if err != nil {
			_ = r.Close()
			_ = w.Close()
			return nil, fmt.Errorf("open checkpoint pool %s: %w", path, err)
		}
		ckpt.SetMaxOpenConns(1)
		ckpt.SetMaxIdleConns(1)
		ckpt.SetConnMaxLifetime(0)
		if err := ckpt.PingContext(ctx); err != nil {
			_ = ckpt.Close()
			_ = r.Close()
			_ = w.Close()
			return nil, fmt.Errorf("ping checkpoint pool %s: %w", path, err)
		}
		ckptCtx, ckptCancel := context.WithCancel(context.Background())
		d.ckpt = ckpt
		d.ckptCancel = ckptCancel
		d.ckptDone = make(chan struct{})
		interval := checkpointInterval
		go d.runCheckpointer(ckptCtx, interval)
	}
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		_ = os.Chmod(f, 0o600)
	}
	return d, nil
}

// Path is the database file.
func (d *DB) Path() string { return d.path }

// Checkpoint runs a PASSIVE WAL checkpoint on the dedicated checkpoint
// connection (or on W if the database was opened in test mode).
func (d *DB) Checkpoint(ctx context.Context) (busy, log, checkpointed int, err error) {
	pool := d.ckpt
	if pool == nil {
		pool = d.W
	}
	err = pool.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &log, &checkpointed)
	return busy, log, checkpointed, err
}

// SetCheckpointHandler sets what receives WAL checkpoint errors and
// high-watermark starvation events from the background checkpointer.
func (d *DB) SetCheckpointHandler(f func(CheckpointIssue)) {
	if f == nil {
		d.ckptHandler.Store(nil)
		return
	}
	d.ckptHandler.Store(&f)
}

func (d *DB) runCheckpointer(ctx context.Context, interval time.Duration) {
	defer close(d.ckptDone)
	if interval <= 0 {
		interval = 5 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	var lastWarn time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.checkpointTick(ctx, &lastWarn)
		}
	}
}

func (d *DB) checkpointTick(ctx context.Context, lastWarn *time.Time) {
	for i := 0; i <= checkpointDrainMaxRetry; i++ {
		busy, logPages, checkpointed, err := d.Checkpoint(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d.reportCheckpointIssue(lastWarn, CheckpointIssue{Err: err})
			return
		}
		if busy != 0 {
			if logPages >= checkpointWarnPages {
				d.reportCheckpointIssue(lastWarn, CheckpointIssue{Busy: busy, LogPages: logPages, Checkpointed: checkpointed})
			}
			return
		}
		uncheckpointed := logPages - checkpointed
		// Only treat a PASSIVE checkpoint as starved when either a substantial
		// backlog remains uncheckpointed (>= checkpointWarnPages) or the WAL
		// file itself has grown past 4x the warn watermark without wrapping.
		// A handful of trailing frames committed concurrently with an active
		// reader (e.g. 15541/15543 checkpointed) is normal WAL overlap, not
		// reader starvation.
		starved := uncheckpointed >= checkpointWarnPages || (uncheckpointed > 0 && logPages >= checkpointWarnPages*4)
		// Keep retrying while logPages >= checkpointDrainPages so a large WAL
		// blocked by a brief reader overlap can finish draining and wrap to
		// frame 0; only emit a starvation warning when starved is true.
		if uncheckpointed <= 0 || (logPages < checkpointDrainPages && !starved) {
			return
		}
		if i == checkpointDrainMaxRetry {
			if starved {
				d.reportCheckpointIssue(lastWarn, CheckpointIssue{Busy: busy, LogPages: logPages, Checkpointed: checkpointed})
			}
			return
		}
		timer := time.NewTimer(checkpointDrainDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (d *DB) reportCheckpointIssue(lastWarn *time.Time, ev CheckpointIssue) {
	if lastWarn != nil && !lastWarn.IsZero() && time.Since(*lastWarn) < checkpointWarnEvery {
		return
	}
	if lastWarn != nil {
		*lastWarn = time.Now()
	}
	if hp := d.ckptHandler.Load(); hp != nil && *hp != nil {
		(*hp)(ev)
		return
	}
	if ev.Err != nil {
		slog.Warn("sqlite: WAL checkpoint failed", "err", ev.Err)
		return
	}
	slog.Warn("sqlite: WAL checkpoint blocked by active reader", "busy", ev.Busy, "log_pages", ev.LogPages, "checkpointed", ev.Checkpointed)
}

func (d *DB) Close() error {
	if d.ckptCancel != nil {
		d.ckptCancel()
	}
	if d.ckptDone != nil {
		<-d.ckptDone
	}
	var errs []error
	if d.ckpt != nil {
		errs = append(errs, d.ckpt.Close())
	}
	if d.R != nil {
		errs = append(errs, d.R.Close())
	}
	if d.W != nil {
		errs = append(errs, d.W.Close())
	}
	return errors.Join(errs...)
}

func migrate(ctx context.Context, w *sql.DB) error {
	if _, err := w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL DEFAULT (unixepoch()))`); err != nil {
		return err
	}
	applied := map[string]bool{}
	rows, err := w.QueryContext(ctx, `SELECT name FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		applied[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		base := strings.TrimPrefix(name, "migrations/")
		if applied[base] {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		if err := apply(ctx, w, base, string(body)); err != nil {
			return err
		}
	}
	return nil
}

// noForeignKeys marks a migration that rebuilds a table other tables point
// at. SQLite can only switch foreign keys off outside a transaction, and with
// them on, dropping the old table would cascade-delete its dependants.
const noForeignKeys = "-- waypoint:no-foreign-keys"

// apply runs one migration in a transaction (the write pool has a single
// connection, so the pragmas below affect exactly this work).
func apply(ctx context.Context, w *sql.DB, name, body string) error {
	rebuild := strings.HasPrefix(body, noForeignKeys)
	if rebuild {
		if _, err := w.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
			return err
		}
		defer func() { _, _ = w.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`) }()
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, body); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("migration %s: %w", name, err)
	}
	if rebuild {
		rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		bad := rows.Next()
		rows.Close()
		if bad {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s: leaves broken foreign keys", name)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(name) VALUES (?)`, name); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
