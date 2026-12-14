//go:build unix

package scout

import (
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
