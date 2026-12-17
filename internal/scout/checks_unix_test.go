//go:build unix

package scout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A FIFO among the untracked paths must not hang the worktree hash. git
// doesn't list one today, so this hands the path to the per-entry hash
// directly, as ComputeWorktreeState would if it did.
func TestScoutWorktreeStateSkipsFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		hashUntrackedEntry(&b, dir, "pipe")
		done <- b.String()
	}()
	select {
	case got := <-done:
		if !strings.Contains(got, "untracked:pipe") || !strings.Contains(got, "mode:") || strings.Contains(got, "bytes:") || strings.Contains(got, "unreadable:") {
			t.Errorf("FIFO should be hashed by name and mode only, got %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worktree hash blocked opening a FIFO")
	}
}

func TestScoutVerifyEvidenceRejectsFIFO(t *testing.T) {
	dir := initTestGitRepo(t)
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan QuoteCheck, 1)
	go func() {
		done <- VerifyEvidence(dir, Evidence{Path: "pipe", StartLine: 1, EndLine: 1, Quote: "x"})
	}()
	select {
	case qc := <-done:
		if qc.Status != QuoteMissingFile {
			t.Errorf("status = %v, want missing_file", qc.Status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("VerifyEvidence blocked on a FIFO")
	}
}

// A path Lstat saw as a regular file and that became a FIFO before it was
// read must not hang the worktree hash on the open.
func TestScoutHashUntrackedFileSwappedForFIFO(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "f")
	if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(full)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(full, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		hashUntrackedFile(&b, full, fi)
		done <- b.String()
	}()
	select {
	case got := <-done:
		if !strings.HasPrefix(got, "unreadable:") {
			t.Errorf("a file swapped for a FIFO should hash as unreadable, got %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worktree hash blocked opening a FIFO swapped in after Lstat")
	}
}

// A cited file that is now a FIFO is reported missing by wp scout check
// rather than hanging it.
func TestScoutCheckBundleDoesNotWaitOnFIFO(t *testing.T) {
	dir := initTestGitRepo(t)
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	b := &Bundle{Meta: BundleMeta{ID: "b1", RepoRoot: dir, CitedFileHashes: map[string]string{"pipe": "00"}}}
	done := make(chan *StalenessReport, 1)
	go func() {
		rep, err := CheckBundle(context.Background(), b)
		if err != nil {
			t.Error(err)
		}
		done <- rep
	}()
	select {
	case rep := <-done:
		if rep == nil || len(rep.ChangedFiles) != 1 || rep.ChangedFiles[0].Status != "missing" {
			t.Errorf("a cited FIFO should be reported missing, got %+v", rep)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CheckBundle blocked reading a FIFO")
	}
}
