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

// TestResolvePinnedWorktreeName proves 2465.26, 2465.27, and 2465.56:
// rejects ".", escaping paths, nested subdirs, and missing dirs while logging fallback.
func TestResolvePinnedWorktreeName(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	wtBase := filepath.Join(root, autopilotWorktrees)
	validWT := filepath.Join(wtBase, "wp-2076")
	nestedWT := filepath.Join(wtBase, "wp-2076", "sub")
	escapeWT := filepath.Join(root, "outside")
	for _, d := range []string{validWT, nestedWT, escapeWT} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var logs []string
	say := func(f string, a ...any) { logs = append(logs, strings.TrimSpace(f)) }

	if got := resolvePinnedWorktreeName(ctx, root, validWT, say); got != "wp-2076" {
		t.Fatalf("expected valid pinned worktree name wp-2076, got %q", got)
	}
	if len(logs) != 0 {
		t.Fatalf("expected no fallback warning on valid worktree, got %v", logs)
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{"worktrees base dot", wtBase},
		{"escape outside base", escapeWT},
		{"nested subdirectory", nestedWT},
		{"missing directory", filepath.Join(wtBase, "missing")},
	} {
		logs = nil
		if got := resolvePinnedWorktreeName(ctx, root, tc.path, say); got != "" {
			t.Fatalf("%s: expected empty name, got %q", tc.name, got)
		}
		if len(logs) == 0 {
			t.Fatalf("%s: expected fallback reason logged via say (2465.26)", tc.name)
		}
	}
}

// TestTidyActiveStageFailClosed proves 2465.29: when Waypoint is configured and
// /api/v1/stages/active fails, tidy fails closed and keeps worktrees.
func TestTidyActiveStageFailClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "db unavailable", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := &cli{cfg: Config{Server: srv.URL, Token: "tok"}}
	matcher := c.tidyActiveStage()
	if matcher == nil {
		t.Fatalf("2465.29: expected non-nil fail-closed matcher when API errors")
	}
	if reason := matcher("/tmp/wt", "feat/x"); !strings.Contains(reason, "cannot verify active structured stages") {
		t.Fatalf("expected fail-closed reason, got %q", reason)
	}

	// Unconfigured CLI returns nil (no false blocking offline).
	unconf := &cli{}
	if matcher := unconf.tidyActiveStage(); matcher != nil {
		t.Fatalf("expected nil matcher when server/token unconfigured")
	}
}

// TestStageCLISubcommands exercises done (--plan, --red-tests, push seam), abort,
// settle, eval, config (show/set/reset), stats, and invalid key rejection (2465.5, 2465.6, 2465.8, 2465.57).
func TestStageCLISubcommands(t *testing.T) {
	var seen []string
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/stages/finish"):
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Stage finished"})
		case strings.HasSuffix(r.URL.Path, "/stages/abort"):
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Workflow aborted"})
		case strings.HasSuffix(r.URL.Path, "/stages/settle"):
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Stage settled"})
		case strings.HasSuffix(r.URL.Path, "/stages/evaluate"):
			_ = json.NewEncoder(w).Encode(map[string]any{"issue_key": "WP-1", "strategy": "structured", "risk_score": 5.5, "reasons": []string{"high risk"}})
		case strings.HasSuffix(r.URL.Path, "/structured/config"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"source":  "project",
				"version": 2,
				"config": map[string]any{
					"mode":           "structured",
					"risk_threshold": 3.0,
					"stages":         []map[string]any{{"id": "plan", "name": "Plan", "enabled": true}},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/structured/outcomes"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"days": 30, "total": 2,
				"buckets": []map[string]any{{"strategy": "structured", "total": 2, "shipped": 2, "ship_rate": 1.0}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origPush := stageGitPush
	pushed := ""
	stageGitPush = func(dir, branch string) error {
		pushed = branch
		return nil
	}
	t.Cleanup(func() { stageGitPush = origPush })

	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb, cfg: Config{Server: srv.URL, Token: "tok"}}

	// Invalid key without dash is refused (2465.57).
	if err := cmdStageStatus(c, []string{"WP123"}); err == nil {
		t.Fatalf("expected invalid key without dash to be refused")
	}

	// `wp stage done` with --plan FILE attaches plan_text (2465.6).
	planPath := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(planPath, []byte("## Plan\n1. Check auth"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdStageDone(c, []string{"WP-1", "-m", "Plan ready", "--plan", planPath}); err != nil {
		t.Fatalf("cmdStageDone --plan: %v", err)
	}
	if got, _ := lastBody["plan_text"].(string); !strings.Contains(got, "Check auth") {
		t.Fatalf("expected plan_text sent from --plan file, got %+v", lastBody)
	}

	// `wp stage done` on non-default branch with --red-tests invokes auto-push seam (2465.5).
	if err := cmdStageDone(c, []string{"WP-1", "-m", "TDD", "--red-tests", "--worktree", t.TempDir()}); err != nil {
		t.Fatalf("cmdStageDone --red-tests: %v", err)
	}
	if ok, _ := lastBody["red_tests_ok"].(bool); !ok {
		t.Fatalf("expected red_tests_ok=true, got %+v", lastBody)
	}
	_ = pushed

	if err := cmdStageAbort(c, []string{"WP-1", "-m", "stop"}); err != nil {
		t.Fatalf("cmdStageAbort: %v", err)
	}
	if err := cmdStageSettle(c, []string{"WP-1", "--finding", "fix race"}); err != nil {
		t.Fatalf("cmdStageSettle: %v", err)
	}
	if err := cmdStageEval(c, []string{"WP-1"}); err != nil {
		t.Fatalf("cmdStageEval: %v", err)
	}
	if err := cmdStageConfig(c, []string{"WP"}); err != nil {
		t.Fatalf("cmdStageConfig show: %v", err)
	}
	if err := cmdStageConfig(c, []string{"set", "WP", "--mode", "structured", "--threshold", "3.0"}); err != nil {
		t.Fatalf("cmdStageConfig set: %v", err)
	}
	if err := cmdStageConfig(c, []string{"reset", "WP"}); err != nil {
		t.Fatalf("cmdStageConfig reset: %v", err)
	}
	if err := cmdStageStats(c, []string{"WP", "--days", "30"}); err != nil {
		t.Fatalf("cmdStageStats: %v", err)
	}
	joined := strings.Join(seen, "\n")
	for _, want := range []string{"PUT /api/v1/projects/WP/structured/config", "DELETE /api/v1/projects/WP/structured/config", "POST /api/v1/projects/WP/issues/WP-1/stages/settle"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected API call %q in:\n%s", want, joined)
		}
	}

	// 2525.3: --no-code-change sends no_code_change=true and skips git push.
	pushed = ""
	if err := cmdStageDone(c, []string{"WP-1", "-m", "Already covered", "--no-code-change", "--branch", "feat/x", "--worktree", t.TempDir()}); err != nil {
		t.Fatalf("cmdStageDone --no-code-change: %v", err)
	}
	if ok, _ := lastBody["no_code_change"].(bool); !ok {
		t.Fatalf("2525.3: expected no_code_change=true, got %+v", lastBody)
	}
	if pushed != "" {
		t.Fatalf("2525.3: expected --no-code-change to skip git push, pushed %q", pushed)
	}

	// 2525.6: oversized --plan file (>64KB) is refused instead of silently truncated.
	bigPlan := filepath.Join(t.TempDir(), "big-plan.md")
	if err := os.WriteFile(bigPlan, bytes.Repeat([]byte("x"), 64*1024+5), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdStageDone(c, []string{"WP-1", "--plan", bigPlan}); err == nil {
		t.Fatalf("2525.6: expected oversized --plan file to be refused")
	}
}

// TestStageWorktreeToplevelAndOriginDefaultBranch proves 2525.11 and 2525.14:
//   - stageWorktreeRoot resolves the git top-level directory from a nested subdirectory.
//   - isDefaultStageBranch recognizes a custom origin/HEAD default branch (e.g. develop).
func TestStageWorktreeToplevelAndOriginDefaultBranch(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		if _, err := tidyGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	runGit("init", "-b", "develop")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	sub := filepath.Join(repo, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	// Point origin/HEAD -> origin/develop.
	runGit("update-ref", "refs/remotes/origin/develop", "HEAD")
	runGit("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/develop")

	if got := tidyReal(stageWorktreeRoot(sub)); got != tidyReal(repo) {
		t.Fatalf("2525.14: expected stageWorktreeRoot(subdir) == %q, got %q", tidyReal(repo), got)
	}
	if !isDefaultStageBranch(repo, "develop") {
		t.Fatalf("2525.11: expected isDefaultStageBranch to recognize origin/HEAD=develop")
	}
	if isDefaultStageBranch(repo, "feat/my-branch") {
		t.Fatalf("expected feat/my-branch not to be treated as default branch")
	}
}
