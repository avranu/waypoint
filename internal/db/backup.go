package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// DailyBackupPrefix is the filename prefix for scheduled daily backups.
	DailyBackupPrefix = "waypoint-"
	// PreDeployBackupPrefix is the filename prefix for pre-deploy backups.
	PreDeployBackupPrefix = "pre-deploy-"
	// DefaultPreDeployBackupKeep is how many pre-deploy backups are kept.
	DefaultPreDeployBackupKeep = 3

	defaultBackupHeadroomBytes = int64(64 << 20)
	// staleBackupTempAge is how long a temporary copy goes unwritten before it
	// is taken to be left over from a killed backup.
	staleBackupTempAge = 6 * time.Hour
)

// backupTempName matches the files Backup writes any copy through (see
// backupTempPath), whatever the destination's name, with SQLite's side files.
var backupTempName = regexp.MustCompile(`^\..+\.tmp-[0-9a-f]{16}(-journal|-wal|-shm)?$`)

// Backup writes a consistent copy of the database to path (which must not
// exist) without blocking readers or writers for long.
//
// It writes to a temporary file in the same directory, created with mode 0600,
// and moves it into place atomically without overwriting an existing file (see
// linkNoClobber for filesystems without hard links). A failed or cancelled copy
// removes its temporary file rather than leaving a partial copy behind.
func (d *DB) Backup(ctx context.Context, path string) error {
	path = filepath.Clean(path)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("backup target %s already exists: %w", path, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil { // #nosec G703 -- backup destination is operator-chosen
		return err
	}
	tmp, err := backupTempPath(path)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp) // #nosec G703 -- temp file created in backup dir
			_ = os.Remove(tmp + "-wal")
			_ = os.Remove(tmp + "-shm")
		}
	}()

	// VACUUM INTO accepts an existing empty file. Creating it first keeps the
	// copy private while it is written, whatever the umask.
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 G703 -- temp file in backup dir
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	c, err := sql.Open("sqlite", dsn(d.path, false))
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	c.SetMaxOpenConns(1)
	if _, err := c.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil { // #nosec G703 -- private backup copy
		return err
	}
	if err := linkNoClobber(tmp, path); err != nil {
		return err
	}
	committed = true
	return nil
}

func backupTempPath(dest string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dest), "."+filepath.Base(dest)+".tmp-"+hex.EncodeToString(b[:])), nil
}

// linkNoClobber atomically places tmp at path without overwriting an existing
// file. On filesystems without hard links it falls back to Lstat+Rename, which
// can replace a file created at path between the two calls. Reserving path with
// an empty file instead could leave that file behind after a crash, where it
// would pass for a finished backup.
func linkNoClobber(tmp, path string) error {
	err := os.Link(tmp, path)
	if err == nil {
		_ = os.Remove(tmp) // #nosec G703 -- removing temp link after hardlink succeeded
		return nil
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("backup target %s already exists: %w", path, os.ErrExist)
	}
	if _, statErr := os.Lstat(path); statErr == nil {
		return fmt.Errorf("backup target %s already exists: %w", path, os.ErrExist)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return os.Rename(tmp, path) // #nosec G703 -- fallback when hard links are unsupported
}

// ManagedBackupOptions configures DB.ManagedBackup.
type ManagedBackupOptions struct {
	// Path is the desired backup output path.
	Path string
	// UniqueSuffix, when true and Path already exists, appends a UTC timestamp
	// before the extension instead of failing with os.ErrExist.
	UniqueSuffix bool
	// PrunePrefix selects <PrunePrefix>*.db files in filepath.Dir(Path) to prune
	// when Keep > 0. Must not contain path separators.
	PrunePrefix string
	// Keep is how many matching backups to retain (including the newly written
	// one). Zero disables pruning.
	Keep int
	// CheckSpace checks available disk space before copying, pruning old
	// matching backups first when that makes enough room (never the newest,
	// which a failed copy would otherwise take with it), and stops if space is
	// still short.
	CheckSpace bool
	// HeadroomBytes overrides the free-space headroom above the database size
	// when positive. When zero or negative, max(64 MiB, dbSize/4) is used.
	HeadroomBytes int64
	// DiskFree overrides DiskSpace in tests.
	DiskFree func(dir string) (free, total int64, err error)
	// Now overrides time.Now in tests.
	Now func() time.Time
}

// ManagedBackupResult reports what DB.ManagedBackup wrote and pruned.
type ManagedBackupResult struct {
	Path     string
	Pruned   []string
	PruneErr error
}

// ManagedBackup checks space (optionally pruning to make room), writes a
// consistent backup, and prunes old backups matching PrunePrefix down to Keep.
func (d *DB) ManagedBackup(ctx context.Context, opts ManagedBackupOptions) (ManagedBackupResult, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return ManagedBackupResult{}, errors.New("backup path is empty")
	}
	if opts.Keep < 0 {
		return ManagedBackupResult{}, fmt.Errorf("backup keep count must be non-negative (got %d)", opts.Keep)
	}
	if opts.Keep > 0 && opts.PrunePrefix == "" {
		return ManagedBackupResult{}, errors.New("backup --keep requires --prune-prefix")
	}
	if strings.ContainsAny(opts.PrunePrefix, `/\`) {
		return ManagedBackupResult{}, fmt.Errorf("invalid prune prefix %q", opts.PrunePrefix)
	}

	dest := filepath.Clean(opts.Path)
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o750); err != nil { // #nosec G703 -- backup destination is operator-chosen
		return ManagedBackupResult{}, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	// The server sweeps only its own backup directory; a copy written
	// elsewhere clears what an earlier killed copy left beside it.
	if _, err := RemoveStaleBackupTemps(dir, nowFn()); err != nil {
		return ManagedBackupResult{}, fmt.Errorf("remove stale backup temp files in %s: %w", dir, err)
	}
	if opts.UniqueSuffix {
		var err error
		dest, err = uniqueBackupPath(dest, nowFn())
		if err != nil {
			return ManagedBackupResult{}, err
		}
	} else if _, err := os.Lstat(dest); err == nil {
		// Refuse before making room: Backup would only fail after the pruning.
		return ManagedBackupResult{}, fmt.Errorf("backup target %s already exists: %w", dest, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ManagedBackupResult{}, err
	}

	var res ManagedBackupResult
	res.Path = dest

	if opts.CheckSpace {
		diskFree := opts.DiskFree
		if diskFree == nil {
			diskFree = DiskSpace
		}
		pruned, err := d.ensureBackupSpace(ctx, dir, opts, diskFree)
		res.Pruned = append(res.Pruned, pruned...)
		if err != nil {
			return res, err
		}
	}

	if err := d.Backup(ctx, dest); err != nil {
		return res, err
	}

	if opts.Keep > 0 {
		pruned, err := pruneBackupsExcluding(dir, opts.PrunePrefix, opts.Keep, filepath.Base(dest))
		res.Pruned = append(res.Pruned, pruned...)
		res.PruneErr = err
	}
	return res, nil
}

func (d *DB) diskFootprint() int64 {
	var total int64
	for _, p := range []string{d.path, d.path + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			total += fi.Size()
		}
	}
	return total
}

func (d *DB) ensureBackupSpace(ctx context.Context, dir string, opts ManagedBackupOptions, diskFree func(string) (int64, int64, error)) ([]string, error) {
	dbBytes := d.diskFootprint()
	headroom := opts.HeadroomBytes
	if headroom <= 0 {
		headroom = max(defaultBackupHeadroomBytes, dbBytes/4)
	}
	need := dbBytes + headroom
	free, _, err := diskFree(dir)
	if err != nil {
		return nil, fmt.Errorf("check free space in %s: %w", dir, err)
	}
	var pruned []string
	if free < need && opts.Keep > 0 && opts.PrunePrefix != "" {
		files, err := listMatchingBackups(dir, opts.PrunePrefix)
		if err != nil {
			return nil, fmt.Errorf("list old backups in %s: %w", dir, err)
		}
		// Deleted copies can't be put back if the backup then fails (a
		// cancelled context, an I/O error), so the newest one stays until the
		// new copy is in place and only the older ones can make room.
		if len(files) > 0 {
			files = files[:len(files)-1]
		}
		var reclaimable int64
		for _, f := range files {
			reclaimable += f.size
		}
		// A refused backup must leave the old copies alone, so delete only if
		// that can make enough room: oldest first, and no more than it takes.
		if free+reclaimable >= need && len(files) > 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, f := range files {
				if err := os.Remove(filepath.Join(dir, f.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					continue
				}
				pruned = append(pruned, f.name)
				if free, _, err = diskFree(dir); err != nil {
					return pruned, fmt.Errorf("check free space in %s: %w", dir, err)
				}
				if free >= need {
					break
				}
			}
		}
	}
	if free < need {
		return pruned, fmt.Errorf("not enough free space in %s for backup: %s free, need at least %s (database %s + %s headroom)",
			dir, formatBytes(free), formatBytes(need), formatBytes(dbBytes), formatBytes(headroom))
	}
	return pruned, nil
}

func uniqueBackupPath(path string, now time.Time) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return path, nil
	} else if err != nil {
		return "", err
	}
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	stamp := now.UTC().Format("20060102T150405Z")
	cand := stem + "-" + stamp + ext
	if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
		return cand, nil
	} else if err != nil {
		return "", err
	}
	for i := 1; i <= 1000; i++ {
		cand = fmt.Sprintf("%s-%s-%d%s", stem, stamp, i, ext)
		if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
			return cand, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("backup target %s already exists: %w", path, os.ErrExist)
}

type backupEntry struct {
	name    string
	size    int64
	modTime time.Time
}

func listMatchingBackups(dir, prefix string) ([]backupEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []backupEntry
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".db") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, backupEntry{name: name, size: fi.Size(), modTime: fi.ModTime()})
	}
	// Oldest first; tie-break by name so same-timestamp files prune
	// deterministically (and YYYY-MM-DD names sort chronologically).
	sort.Slice(out, func(i, j int) bool {
		if !out[i].modTime.Equal(out[j].modTime) {
			return out[i].modTime.Before(out[j].modTime)
		}
		return out[i].name < out[j].name
	})
	return out, nil
}

// PruneBackups removes the oldest <prefix>*.db files in dir so at most keep
// remain, returning the names of files removed.
func PruneBackups(dir, prefix string, keep int) ([]string, error) {
	return pruneBackupsExcluding(dir, prefix, keep, "")
}

func pruneBackupsExcluding(dir, prefix string, keep int, excludeBase string) ([]string, error) {
	if prefix == "" || strings.ContainsAny(prefix, `/\`) {
		return nil, fmt.Errorf("invalid prune prefix %q", prefix)
	}
	if keep < 0 {
		return nil, fmt.Errorf("keep must be non-negative (got %d)", keep)
	}
	files, err := listMatchingBackups(dir, prefix)
	if err != nil {
		return nil, err
	}
	if len(files) <= keep {
		return nil, nil
	}
	excess := len(files) - keep
	var removed []string
	var errs []error
	for _, f := range files {
		if excess <= 0 {
			break
		}
		if excludeBase != "" && f.name == excludeBase {
			continue
		}
		if err := os.Remove(filepath.Join(dir, f.name)); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", f.name, err))
			}
		} else {
			removed = append(removed, f.name)
		}
		excess--
	}
	return removed, errors.Join(errs...)
}

// RemoveStaleBackupTemps removes the temporary files that killed backups
// (daily, pre-deploy, or any other copy written to dir) left in dir (a backup that fails removes its own),
// returning their names. Files written recently may belong to a running backup
// and stay.
func RemoveStaleBackupTemps(dir string, now time.Time) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var removed []string
	var errs []error
	for _, e := range entries {
		if e.IsDir() || !backupTempName.MatchString(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) < staleBackupTempAge {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", e.Name(), err))
			}
			continue
		}
		removed = append(removed, e.Name())
	}
	return removed, errors.Join(errs...)
}

// BackupKindStats holds the file count and byte size for one kind of backup.
type BackupKindStats struct {
	Files int
	Bytes int64
}

// BackupStats summarizes the files in a backup directory by kind.
type BackupStats struct {
	Daily     BackupKindStats
	PreDeploy BackupKindStats
	Other     BackupKindStats
}

// BackupDirStats scans dir and totals files and bytes for daily
// (waypoint-*.db), pre-deploy (pre-deploy-*.db), and any other files.
func BackupDirStats(dir string) (BackupStats, error) {
	var stats BackupStats
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return stats, nil
		}
		return stats, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasPrefix(name, DailyBackupPrefix) && strings.HasSuffix(name, ".db"):
			stats.Daily.Files++
			stats.Daily.Bytes += fi.Size()
		case strings.HasPrefix(name, PreDeployBackupPrefix) && strings.HasSuffix(name, ".db"):
			stats.PreDeploy.Files++
			stats.PreDeploy.Bytes += fi.Size()
		default:
			stats.Other.Files++
			stats.Other.Bytes += fi.Size()
		}
	}
	return stats, nil
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
