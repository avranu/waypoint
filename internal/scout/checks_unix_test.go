//go:build unix

package scout

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO in the checkout must not hang the worktree hash (git itself does
// not list one today; the hash skips non-regular files in case it does).
func TestScoutWorktreeStateSkipsFIFO(t *testing.T) {
	dir := initTestGitRepo(t)
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan WorktreeState, 1)
	go func() { done <- ComputeWorktreeState(context.Background(), dir, "main") }()
	select {
	case st := <-done:
		if st.Unknown || st.DirtyHash == "" {
			t.Errorf("unexpected state with FIFO: %+v", st)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ComputeWorktreeState blocked on a FIFO")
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
