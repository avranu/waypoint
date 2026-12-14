//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A file Lstat saw as regular and that became a FIFO before the copy opened
// it is left out, without the open waiting for a writer that never comes.
func TestCopyScoutFileSkipsFileSwappedForFIFO(t *testing.T) {
	repo, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(repo, "f.txt"), "inside\n")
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
	if err := syscall.Mkfifo(filepath.Join(repo, "f.txt"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	out := filepath.Join(dst, "f.txt")
	done := make(chan error, 1)
	go func() { done <- copyScoutFile(root, "f.txt", out, fi) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a FIFO swapped in should be left out, not fail the snapshot: %v", err)
		}
		if _, err := os.Lstat(out); err == nil {
			t.Error("the snapshot holds the swapped-in FIFO's path")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("copyScoutFile blocked opening a FIFO")
	}
}
