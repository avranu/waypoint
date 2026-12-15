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

// os.Root follows links that stay inside the checkout, so a tracked file
// swapped after Lstat for a link to an ignored file (.env) must be left out
// rather than have the ignored file's contents copied under its name.
func TestCopyScoutFileRefusesFileSwappedForLinkInside(t *testing.T) {
	repo, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(repo, "f.txt"), "inside\n")
	writeFile(t, filepath.Join(repo, ".env"), "TOKEN=secret\n")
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
	if err := os.Symlink(".env", filepath.Join(repo, "f.txt")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dst, "f.txt")
	if err := copyScoutFile(root, "f.txt", out, fi); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(out); err == nil {
		t.Errorf("copied the ignored file through an in-checkout link: %q", b)
	}
}

// A file replaced by a new one between Lstat and the copy (an editor saving by
// rename) is still a regular file under its own name, and is copied.
func TestCopyScoutFileCopiesFileReplacedByRename(t *testing.T) {
	repo, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(repo, "f.txt"), "old\n")
	root, err := os.OpenRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Lstat("f.txt")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "f.txt.tmp"), "new\n")
	if err := os.Rename(filepath.Join(repo, "f.txt.tmp"), filepath.Join(repo, "f.txt")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dst, "f.txt")
	if err := copyScoutFile(root, "f.txt", out, fi); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "new\n" {
		t.Errorf("snapshot of a file saved by rename = %q, %v; want the new contents", b, err)
	}
}

// A tracked directory the checkout has replaced with a link to an ignored
// directory inside it must not have the ignored files copied in under the
// tracked names.
func TestScoutSnapshotSkipsPathsUnderLinksInsideCheckout(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "d", "f.txt"), "tracked\n")
	writeFile(t, filepath.Join(repo, ".gitignore"), "ignored/\n")
	gitOut(t, repo, "add", "-A")
	gitOut(t, repo, "commit", "-q", "-m", "files")
	writeFile(t, filepath.Join(repo, "ignored", "f.txt"), "TOKEN=secret\n")
	if err := os.RemoveAll(filepath.Join(repo, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ignored", filepath.Join(repo, "d")); err != nil {
		t.Fatal(err)
	}
	dir, cleanup, err := scoutSnapshot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if b, err := os.ReadFile(filepath.Join(dir, "d", "f.txt")); err == nil {
		t.Errorf("snapshot copied an ignored file through an in-checkout link: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "ignored")); err == nil {
		t.Error("snapshot copied the ignored directory")
	}
}

// Files in nested directories, listed in git's order (where a directory's
// files can be split by a sibling sorting between them), are all copied.
func TestScoutSnapshotCopiesNestedDirectories(t *testing.T) {
	repo := newGitRepo(t)
	for _, p := range []string{"a/b.txt", "a/b/x.txt", "a/b/c/y.txt", "a/z.txt", "top.txt"} {
		writeFile(t, filepath.Join(repo, filepath.FromSlash(p)), p+"\n")
	}
	gitOut(t, repo, "add", "-A")
	gitOut(t, repo, "commit", "-q", "-m", "files")
	dir, cleanup, err := scoutSnapshot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, p := range []string{"a/b.txt", "a/b/x.txt", "a/b/c/y.txt", "a/z.txt", "top.txt"} {
		if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p))); err != nil || string(b) != p+"\n" {
			t.Errorf("%s = %q, %v", p, b, err)
		}
	}
}
