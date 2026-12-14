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
// checkout instead. A tracked path under a directory the checkout has turned
// into a link is skipped, so nothing outside the checkout is copied in.
func scoutSnapshot(ctx context.Context, repoRoot string) (dir string, cleanup func(), err error) {
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", nil, err
	}
	out, err := exec.CommandContext(ctx, "git", "-C", realRoot, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output() // #nosec G204 -- fixed git argv; the checkout's path is a -C argument, no shell
	if err != nil {
		return "", nil, fmt.Errorf("list the checkout's files for the confined snapshot (pass --no-confine to read %s in place): %w", realRoot, err)
	}
	dir, err = os.MkdirTemp("", "wp-scout-snapshot-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if err := fillScoutSnapshot(realRoot, dir, strings.Split(string(out), "\x00")); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("copy the checkout into the confined snapshot: %w", err)
	}
	if _, err := removeEscapingLinks(dir); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("remove links leaving the confined snapshot: %w", err)
	}
	return dir, cleanup, nil
}

// fillScoutSnapshot reads the checkout through an os.Root, so a file or
// directory swapped for a link between the checks below and the copy can't
// pull in a file from outside it: the Root refuses to resolve the link.
func fillScoutSnapshot(realRoot, dir string, paths []string) error {
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	parentOK := map[string]bool{".": true}
	for _, rel := range paths {
		if rel == "" {
			continue
		}
		rel = filepath.FromSlash(rel)
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("git listed %q, which isn't a path inside the checkout", rel)
		}
		parent := filepath.Dir(rel)
		ok, seen := parentOK[parent]
		if !seen {
			// The parent must resolve to itself: a tracked path under a
			// directory replaced by a link would otherwise copy in a file
			// from wherever the link points.
			real, perr := filepath.EvalSymlinks(filepath.Join(realRoot, parent))
			ok = perr == nil && real == filepath.Join(realRoot, parent)
			parentOK[parent] = ok
		}
		if !ok {
			continue
		}
		dst := filepath.Join(dir, rel)
		fi, err := root.Lstat(rel)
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
			if err := copyScoutFile(root, rel, dst, fi); err != nil {
				return err
			}
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(rel)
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

// copyScoutFile copies the regular file rel from root to dst with fi's
// permissions. The Root keeps the open inside the checkout; if rel was
// replaced by something other than a regular file since Lstat, it is left out.
func copyScoutFile(root *os.Root, rel, dst string, fi fs.FileInfo) error {
	in, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if st, err := in.Stat(); err != nil {
		return err
	} else if !st.Mode().IsRegular() {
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
