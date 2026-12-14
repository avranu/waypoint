package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A tracked directory the checkout has replaced with a link out must not
// bring the outside files into the snapshot, and the snapshot goes away.
func TestScoutSnapshotSkipsPathsUnderLinkedDirectories(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "d", "f.txt"), "inside\n")
	writeFile(t, filepath.Join(repo, "keep.txt"), "keep\n")
	gitOut(t, repo, "add", "-A")
	gitOut(t, repo, "commit", "-q", "-m", "files")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "f.txt"), "top secret\n")
	if err := os.RemoveAll(filepath.Join(repo, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "d")); err != nil {
		t.Fatal(err)
	}
	dir, cleanup, err := scoutSnapshot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "d", "f.txt")); err == nil {
		t.Errorf("snapshot copied a file through a linked directory: %q", b)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "keep.txt")); err != nil || string(b) != "keep\n" {
		t.Errorf("snapshot lost keep.txt: %q %v", b, err)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("cleanup left %s: %v", dir, err)
	}
}

// A regular file swapped for a link out after Lstat saw it (the race between
// the type check and the copy) must not have the outside file copied in.
func TestCopyScoutFileRefusesFileSwappedForLinkOut(t *testing.T) {
	repo, outside, dst := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(repo, "f.txt"), "inside\n")
	writeFile(t, filepath.Join(outside, "secret.txt"), "top secret\n")
	root, err := os.OpenRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Lstat("f.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "f.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(repo, "f.txt")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dst, "f.txt")
	if err := copyScoutFile(root, "f.txt", out, fi); err == nil {
		t.Error("copy through a link out of the checkout should fail")
	}
	if b, err := os.ReadFile(out); err == nil {
		t.Errorf("copied the outside file into the snapshot: %q", b)
	}
}

// Outside a git checkout there is nothing to list, so a confined scout
// fails closed rather than running somewhere unconfined.
func TestScoutSnapshotFailsClosedOutsideGit(t *testing.T) {
	if _, _, err := scoutSnapshot(context.Background(), t.TempDir()); err == nil {
		t.Fatal("snapshot of a non-git directory should fail")
	}
}
