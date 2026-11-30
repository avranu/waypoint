package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTidyProtectsActiveStructuredStageWorktree proves H8: `wp tidy` keeps a
// clean, merged/pushed worktree owned by an active structured stage even when
// no live process is inside it (between clean sessions).
func TestTidyProtectsActiveStructuredStageWorktree(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		if _, err := tidyGit(ctx, dir, args...); err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
	}
	runGit(repo, "init", "-b", "main")
	runGit(repo, "config", "user.name", "Test")
	runGit(repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "init")

	wt := filepath.Join(t.TempDir(), "wp-stage-wt")
	runGit(repo, "worktree", "add", "-b", "feat/stage-1", wt, "main")

	// Backdate time so the 2-hour recent-touch guard does not mask the active-stage guard.
	future := time.Now().Add(4 * time.Hour)

	// Without activeStage: merged clean worktree is removable.
	repNoStage, err := tidyScan(ctx, repo, nil, tidyOpts{worktrees: true, branches: true, now: future})
	if err != nil {
		t.Fatalf("tidyScan without activeStage: %v", err)
	}
	foundRemovable := false
	for _, r := range repNoStage.Rows {
		if r.Kind == "worktree" && r.Branch == "feat/stage-1" && r.Verdict == tidyRemovable {
			foundRemovable = true
		}
	}
	if !foundRemovable {
		t.Fatalf("precondition failed: expected clean merged worktree to be removable without activeStage, got %+v", repNoStage.Rows)
	}

	// With activeStage matching the worktree: MUST NOT be removable!
	repWithStage, err := tidyScan(ctx, repo, nil, tidyOpts{
		worktrees: true,
		branches:  true,
		now:       future,
		activeStage: func(path, branch string) string {
			if tidyReal(path) == tidyReal(wt) || branch == "feat/stage-1" {
				return "active structured stage plan (reviewing) for WP-2076"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("tidyScan with activeStage: %v", err)
	}
	for _, r := range repWithStage.Rows {
		if r.Kind == "worktree" && r.Branch == "feat/stage-1" {
			if r.Verdict == tidyRemovable {
				t.Fatalf("H8: active structured stage worktree must NOT be removable: %+v", r)
			}
			if !strings.Contains(r.Reason, "active structured stage") {
				t.Fatalf("expected active structured stage reason, got %q", r.Reason)
			}
			return
		}
	}
	t.Fatalf("worktree row for feat/stage-1 not found in %+v", repWithStage.Rows)
}

// TestStageCLIEmptyStagesNoPanic proves H8: `wp stage start` and `wp stage status`
// handle empty stage arrays cleanly without panicking.
func TestStageCLIEmptyStagesNoPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"stages": []any{}})
	}))
	defer srv.Close()

	var out, errb bytes.Buffer
	c := &cli{
		out: &out,
		err: &errb,
		cfg: Config{Server: srv.URL, Token: "test-tok"},
	}
	if err := cmdStageStart(c, []string{"WP-2076"}); err != nil {
		t.Fatalf("cmdStageStart empty stages returned error: %v", err)
	}
	if !strings.Contains(out.String(), "No structured stages") {
		t.Fatalf("expected clean empty-stages message, got %q", out.String())
	}
	out.Reset()
	if err := cmdStageStatus(c, []string{"WP-2076"}); err != nil {
		t.Fatalf("cmdStageStatus empty stages returned error: %v", err)
	}
	if !strings.Contains(out.String(), "no structured workflow stages active") {
		t.Fatalf("expected clean empty-status message, got %q", out.String())
	}
}
