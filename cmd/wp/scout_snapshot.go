package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"git.jmann.me/claude/waypoint/internal/scout"
)

// scoutSnapshot copies the checkout's own files into a new directory for a
// confined scout to run in, and returns it with a function that removes it.
//
// Claude Code's and opencode's path rules don't look through a link, so a
// confined CLI must not run where a link leaves its directory. The live
// checkout is the user's and can't have its links removed, and any rule about
// which of its links to allow (dependency directories, virtualenvs, package
// manager links) is a guess. So the scout gets what the runner's confined jobs
// get: a directory of its own, with removeEscapingLinks applied.
//
// The snapshot holds the files git lists as the project: tracked files and
// untracked ones it doesn't ignore, as they are on disk now (dirty edits
// included, deleted files left out). Ignored files (node_modules, .venv,
// build output) and submodules aren't copied; --no-confine reads the live
// checkout instead. A tracked path that the checkout has turned into a link,
// or that lies under a directory turned into one, is read through no link:
// neither a file outside the checkout nor an ignored one inside it is copied
// in under a tracked name.
func scoutSnapshot(ctx context.Context, repoRoot string) (dir string, cleanup func(), err error) {
	realRoot, paths, err := listScoutSnapshot(ctx, repoRoot)
	if err != nil {
		return "", nil, err
	}
	dir, err = os.MkdirTemp("", "wp-scout-snapshot-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if err := fillScoutSnapshot(realRoot, dir, paths); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("copy the checkout into the confined snapshot: %w", err)
	}
	if _, err := removeEscapingLinks(dir); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("remove links leaving the confined snapshot: %w", err)
	}
	return dir, cleanup, nil
}

// listScoutSnapshot resolves repoRoot and lists the paths a confined
// snapshot of it copies. wp scout --dry-run calls it alone to check that a snapshot can be
// made.
func listScoutSnapshot(ctx context.Context, repoRoot string) (realRoot string, paths []string, err error) {
	realRoot, err = filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", nil, err
	}
	out, err := exec.CommandContext(ctx, "git", "-C", realRoot, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output() // #nosec G204 -- fixed git argv; the checkout's path is a -C argument, no shell
	if err != nil {
		return "", nil, fmt.Errorf("list the checkout's files for the confined snapshot (pass --no-confine to read %s in place): %w", realRoot, err)
	}
	if len(out) == 0 {
		return realRoot, nil, nil
	}
	return realRoot, strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// fillScoutSnapshot copies paths from realRoot into dir. It reads the
// checkout through an os.Root, which keeps every open inside the checkout, and
// opens each path's directories one at a time through scoutDirs, because the
// Root alone follows links that stay inside the checkout: a tracked directory
// or file swapped for a link to an ignored one (.env, node_modules) would be
// read through. Only a directory or file that is the very one Lstat saw as a
// real directory or regular file under its lexical name is read.
func fillScoutSnapshot(realRoot, dir string, paths []string) error {
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	dirs := &scoutDirs{root: root, refused: map[string]bool{}}
	defer dirs.close()
	for _, rel := range paths {
		if rel == "" {
			continue
		}
		rel = filepath.FromSlash(rel)
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("git listed %q, which isn't a path inside the checkout", rel)
		}
		// A tracked path under a directory replaced by a link is left out:
		// it would otherwise copy in a file from wherever the link points.
		parent, err := dirs.open(filepath.Dir(rel))
		if err != nil {
			return err
		}
		if parent == nil {
			continue
		}
		name := filepath.Base(rel)
		dst := filepath.Join(dir, rel)
		fi, err := parent.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the worktree, or listed twice while unmerged
		}
		if err != nil {
			return err
		}
		if _, err := os.Lstat(dst); err == nil {
			continue // an unmerged path is listed once per stage
		}
		switch {
		case fi.Mode().IsRegular():
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			if err := copyScoutFile(parent, name, dst, fi); err != nil {
				return err
			}
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := parent.Readlink(name)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
		default:
			// Submodules, nested repositories, FIFOs and devices: nothing a
			// read-only scout can read as a file.
		}
	}
	return nil
}

// scoutDirs opens the checkout's directories for fillScoutSnapshot, keeping
// only the last one open: git lists a directory's files together, and a
// large checkout has more directories than a process may hold open.
type scoutDirs struct {
	root    *os.Root
	name    string
	cur     *os.Root
	refused map[string]bool
}

// open returns the directory rel, or nil when some part of it isn't a real
// directory of the checkout (a link, a file, or gone).
func (d *scoutDirs) open(rel string) (*os.Root, error) {
	if rel == "." {
		return d.root, nil
	}
	if d.cur != nil && d.name == rel {
		return d.cur, nil
	}
	if d.refused[rel] {
		return nil, nil
	}
	if d.cur != nil {
		_ = d.cur.Close()
		d.name, d.cur = "", nil
	}
	r, err := openScoutDir(d.root, rel)
	if err != nil || r == nil {
		d.refused[rel] = r == nil && err == nil
		return nil, err
	}
	d.name, d.cur = rel, r
	return r, nil
}

func (d *scoutDirs) close() {
	if d.cur != nil {
		_ = d.cur.Close()
	}
}

// openScoutDir descends from root to rel one name at a time, entering each
// only if Lstat sees a directory there and the directory entered is that one
// (so not a link's target swapped in between). It returns nil, nil when a
// name isn't such a directory.
func openScoutDir(root *os.Root, rel string) (*os.Root, error) {
	cur := root
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		next, err := openScoutSubdir(cur, name)
		if cur != root {
			_ = cur.Close()
		}
		if err != nil || next == nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

func openScoutSubdir(parent *os.Root, name string) (*os.Root, error) {
	fi, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, nil
	}
	sub, err := parent.OpenRoot(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st, err := sub.Stat(".")
	if err != nil {
		_ = sub.Close()
		return nil, err
	}
	if !sameEntry(parent, name, fi, st, fs.FileInfo.IsDir) {
		_ = sub.Close()
		return nil, nil
	}
	return sub, nil
}

// sameEntry reports whether opened, the file or directory an open of name in
// parent reached, is the entry name holds itself rather than one a link there
// leads to. The open follows links, so the opened file must be the one Lstat
// saw before it (pre) or, if name was replaced meanwhile (an editor's
// save-by-rename), the one it holds after; either way name holds it directly.
func sameEntry(parent *os.Root, name string, pre, opened fs.FileInfo, kind func(fs.FileInfo) bool) bool {
	if os.SameFile(pre, opened) {
		return true
	}
	post, err := parent.Lstat(name)
	return err == nil && kind(post) && os.SameFile(post, opened)
}

// copyScoutFile copies the regular file name in parent to dst with fi's
// permissions. The open doesn't wait on a FIFO, and a file that is no longer
// the regular file name holds (swapped for a FIFO, a link, or deleted since
// Lstat) is left out.
func copyScoutFile(parent *os.Root, name, dst string, fi fs.FileInfo) error {
	in, st, err := scout.OpenRegular(func(flag int) (*os.File, error) {
		return parent.OpenFile(name, flag, 0)
	})
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, scout.ErrNotRegular) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if !sameEntry(parent, name, fi, st, func(fi fs.FileInfo) bool { return fi.Mode().IsRegular() }) {
		return nil
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm()&0o700|0o400) // #nosec G304 -- inside our own temp dir
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
