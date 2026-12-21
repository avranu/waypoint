package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	// Symlink inside .claude/worktrees/ escaping to outside directory must be rejected.
	symEscape := filepath.Join(wtBase, "sym-escape")
	if err := os.Symlink(escapeWT, symEscape); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	logs = nil
	if got := resolvePinnedWorktreeName(ctx, root, symEscape, say); got != "" {
		t.Fatalf("symlink escaping wtBase must be rejected, got %q", got)
	}
	if len(logs) == 0 {
		t.Fatalf("expected fallback reason logged for escaping symlink")
	}

	// pickRestartWorktree clearly distinguishes reusing a pinned stage worktree
	// (reusedPinned=true) from picking/creating a fresh worktree (reusedPinned=false).
	if name, reused := pickRestartWorktree(ctx, root, "WP-2076", validWT, say); name != "wp-2076" || !reused {
		t.Fatalf("expected pickRestartWorktree on valid pinned worktree -> (wp-2076, true), got (%q, %v)", name, reused)
	}
	if got := resolvePinnedWorktreeNameWith(ctx, root, validWT, func(context.Context, string, string) bool { return true }, say); got != "" {
		t.Fatalf("expected locked pinned worktree to be rejected by lock predicate, got %q", got)
	}
	// Fresh fallback on a real git repo returns reusedPinned=false.
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if _, err := tidyGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tidyGit(ctx, repo, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := tidyGit(ctx, repo, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	if name, reused := pickRestartWorktree(ctx, repo, "WP-2076", "", say); name != "wp-2076" || reused {
		t.Fatalf("expected pickRestartWorktree without pinned worktree -> (wp-2076, false), got (%q, %v)", name, reused)
	}
	if name, reused := pickRestartWorktree(ctx, repo, "WP-2076", filepath.Join(repo, autopilotWorktrees, "missing"), say); name != "wp-2076" || reused {
		t.Fatalf("expected pickRestartWorktree fallback on missing pinned -> (wp-2076, false), got (%q, %v)", name, reused)
	}
	// Stray unregistered directory inside .claude/worktrees/ of a real git repo must be rejected (Finding D).
	strayDir := filepath.Join(repo, autopilotWorktrees, "stray-dir")
	if err := os.MkdirAll(strayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if name, reused := pickRestartWorktree(ctx, repo, "WP-2076", strayDir, say); reused || name != "wp-2076" {
		t.Fatalf("stray unregistered dir under .claude/worktrees/ must be rejected and fall back to fresh worktree, got (%q, %v)", name, reused)
	}
	// Registered git worktree inside .claude/worktrees/ is accepted (reusedPinned=true),
	// even with a dead-owner lock that freeStaleLocks lifts cleanly (Findings A, B, D).
	regWT := filepath.Join(repo, autopilotWorktrees, "wp-2076")
	if _, err := tidyGit(ctx, repo, "worktree", "add", "-b", "worktree-wp-2076", regWT, "main"); err != nil {
		t.Fatalf("git worktree add: %v", err)
	}
	if _, err := tidyGit(ctx, repo, "worktree", "lock", "--reason", "claude session s1 (pid 999999999 host "+lockHost()+")", regWT); err != nil {
		t.Fatalf("git worktree lock dead pid: %v", err)
	}
	if name, reused := pickRestartWorktreeWith(ctx, repo, "WP-2076", regWT, lockedByOther, worktreeName, say); name != "wp-2076" || !reused {
		t.Fatalf("registered pinned worktree with dead-owner lock must be accepted as reusedPinned=true, got (%q, %v)", name, reused)
	}
	freeStaleLocks(ctx, repo, "WP-2076", say)
	wr, err := worktreeRepoAt(ctx, repo)
	if err != nil {
		t.Fatalf("worktreeRepoAt: %v", err)
	}
	if w := wr.find(regWT); w == nil || w.locked {
		t.Fatalf("Finding A: freeStaleLocks must lift dead-owner lock on reused pinned worktree, got %+v", w)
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

// TestStageCLISubcommands exercises done (--plan, --red-tests), abort,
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

	// `wp stage done --red-tests` says the tests were seen red.
	if err := cmdStageDone(c, []string{"WP-1", "-m", "TDD", "--red-tests", "--worktree", t.TempDir()}); err != nil {
		t.Fatalf("cmdStageDone --red-tests: %v", err)
	}
	if ok, _ := lastBody["red_tests_ok"].(bool); !ok {
		t.Fatalf("expected red_tests_ok=true, got %+v", lastBody)
	}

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

	// 2525.3: --no-code-change sends no_code_change=true.
	if err := cmdStageDone(c, []string{"WP-1", "-m", "Already covered", "--no-code-change", "--branch", "feat/x", "--worktree", t.TempDir()}); err != nil {
		t.Fatalf("cmdStageDone --no-code-change: %v", err)
	}
	if ok, _ := lastBody["no_code_change"].(bool); !ok {
		t.Fatalf("2525.3: expected no_code_change=true, got %+v", lastBody)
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

	// 2542.2: Even when local refs/remotes/origin/HEAD is completely unset (git init + remote add),
	// originDefaultBranch queries `git ls-remote --symref origin HEAD`, recognizes `develop`, and
	// defaultStageGitPush refuses to push unreviewed commits to `develop`!
	bare := t.TempDir()
	if _, err := tidyGit(ctx, bare, "init", "--bare", "-b", "develop"); err != nil {
		t.Fatalf("init bare develop: %v", err)
	}
	// Seed bare remote with one commit on its default branch `develop`.
	if _, err := tidyGit(ctx, repo, "push", bare, "develop:develop"); err != nil {
		t.Fatalf("seed bare develop: %v", err)
	}
	beforeHead, err := tidyGit(ctx, bare, "rev-parse", "refs/heads/develop")
	if err != nil {
		t.Fatalf("rev-parse bare develop: %v", err)
	}
	noSymref := t.TempDir()
	runNoSym := func(args ...string) {
		t.Helper()
		if _, err := tidyGit(ctx, noSymref, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	runNoSym("init", "-b", "develop")
	runNoSym("config", "user.name", "Test")
	runNoSym("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(noSymref, "b.txt"), []byte("unreviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runNoSym("add", ".")
	runNoSym("commit", "-m", "local commit on develop")
	runNoSym("remote", "add", "origin", bare)
	if !isDefaultStageBranch(noSymref, "develop") {
		t.Fatalf("2542.2: expected isDefaultStageBranch to detect remote default branch 'develop' via ls-remote when local origin/HEAD is unset")
	}
	if err := defaultStageGitPush(noSymref, "develop"); err != nil {
		t.Fatalf("defaultStageGitPush(develop): %v", err)
	}
	// Verify bare remote's develop head was NOT moved (not pushed!).
	afterHead, err := tidyGit(ctx, bare, "rev-parse", "refs/heads/develop")
	if err != nil || strings.TrimSpace(afterHead) != strings.TrimSpace(beforeHead) {
		t.Fatalf("2542.2: defaultStageGitPush must NEVER push custom default branch 'develop' (before=%q after=%q err=%v)", beforeHead, afterHead, err)
	}

	// Also verify fail-closed when origin HEAD is completely unknown (empty bare repo):
	// defaultStageGitPush must NOT push an unverified branch.
	emptyBare := t.TempDir()
	if _, err := tidyGit(ctx, emptyBare, "init", "--bare", "-b", "develop"); err != nil {
		t.Fatalf("init empty bare: %v", err)
	}
	runNoSym("remote", "set-url", "origin", emptyBare)
	if err := defaultStageGitPush(noSymref, "develop"); err != nil {
		t.Fatalf("defaultStageGitPush(unknown origin HEAD): %v", err)
	}
	if out, err := tidyGit(ctx, emptyBare, "branch", "--list"); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("2542.2: defaultStageGitPush must fail closed when origin HEAD cannot be determined, branches=%q err=%v", out, err)
	}
}

// `wp stage done` pushes the checked-out feature branch and names its head,
// and pushes nothing for --no-push, a stage with no diff, another branch or
// the default branch (2546.28, 2546.37).
func TestStageDonePush(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"message":"Stage finished"}`))
	}))
	defer srv.Close()
	repo := newTidyFixture(t).repo
	tgit(t, repo, "checkout", "-q", "-b", "feat/other")
	other := tcommit(t, repo, "other.txt")
	tgit(t, repo, "checkout", "-q", "-b", "feat/x", "main")
	head := tcommit(t, repo, "x.txt")
	t.Chdir(repo)
	plan := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(plan, []byte("plan"), 0o600); err != nil {
		t.Fatal(err)
	}
	var pushed []string
	origPush := stageGitPush
	stageGitPush = func(_, branch string) error {
		pushed = append(pushed, branch)
		return nil
	}
	t.Cleanup(func() { stageGitPush = origPush })

	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb, cfg: Config{Server: srv.URL, Token: "tok"}}
	for _, tc := range []struct {
		name, push, head string
		args             []string
	}{
		{"checked-out branch", "feat/x", head, []string{"--artifact", "PL3"}},
		{"--no-push", "", head, []string{"--no-push"}},
		{"--no-code-change", "", "", []string{"--no-code-change"}},
		{"--plan", "", "", []string{"--plan", plan}},
		{"another branch", "", other, []string{"--branch", "feat/other"}},
		{"default branch", "", "", []string{"--branch", "main"}},
	} {
		pushed = nil
		if err := cmdStageDone(c, append([]string{"WP-1", "-m", "done"}, tc.args...)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := strings.Join(pushed, " "); got != tc.push {
			t.Errorf("%s: pushed %q, want %q", tc.name, got, tc.push)
		}
		if got, _ := body["head_sha"].(string); got != tc.head {
			t.Errorf("%s: head_sha %q, want %q", tc.name, got, tc.head)
		}
		if tc.name == "checked-out branch" && body["artifact_ref"] != "PL3" {
			t.Errorf("--artifact wasn't sent: %+v", body)
		}
	}

	// A push that fails stops the submission.
	body = nil
	stageGitPush = func(string, string) error { return errors.New("push refused") }
	if err := cmdStageDone(c, []string{"WP-1"}); err == nil || body != nil {
		t.Errorf("failed push: err=%v body=%+v", err, body)
	}
}

// `wp stage config set` sends expected_version only for a record at the scope
// it writes, and --clear-match-query clears the rule; --repo scopes both the
// show and the write (2546.37).
func TestStageConfigScopeAndMatchQuery(t *testing.T) {
	source := "project"
	var queries []string
	var put struct {
		ExpectedVersion *int `json:"expected_version"`
		Config          struct {
			MatchQuery string `json:"match_query"`
		} `json:"config"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.Method+" "+r.URL.Query().Get("repo"))
		if r.Method == http.MethodPut {
			put.ExpectedVersion, put.Config.MatchQuery = nil, ""
			_ = json.NewDecoder(r.Body).Decode(&put)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"source": source, "version": 2,
			"config": map[string]any{"mode": "adaptive", "match_query": "label:risky"}})
	}))
	defer srv.Close()
	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb, cfg: Config{Server: srv.URL, Token: "tok"}}
	for _, tc := range []struct {
		source  string
		args    []string
		version bool
		match   string
	}{
		{"project", []string{"WP"}, true, "label:risky"},
		{"project", []string{"WP", "--clear-match-query"}, true, ""},
		{"project", []string{"WP", "--match-query", "label:new"}, true, "label:new"},
		{"project", []string{"WP", "--repo", "robin/app"}, false, "label:risky"},
		{"repo", []string{"WP", "--repo", "robin/app"}, true, "label:risky"},
		{"system", []string{"WP"}, false, "label:risky"},
	} {
		source = tc.source
		if err := cmdStageConfig(c, append([]string{"set"}, tc.args...)); err != nil {
			t.Fatalf("%s %v: %v", tc.source, tc.args, err)
		}
		if got := put.ExpectedVersion != nil && *put.ExpectedVersion == 2; got != tc.version || (!tc.version && put.ExpectedVersion != nil) {
			t.Errorf("%s %v: expected_version %v", tc.source, tc.args, put.ExpectedVersion)
		}
		if put.Config.MatchQuery != tc.match {
			t.Errorf("%s %v: match_query %q, want %q", tc.source, tc.args, put.Config.MatchQuery, tc.match)
		}
	}
	queries = nil
	if err := cmdStageConfig(c, []string{"WP", "--repo", "robin/app"}); err != nil {
		t.Fatalf("show --repo: %v", err)
	}
	if err := cmdStageConfig(c, []string{"set", "WP", "--repo", "robin/app"}); err != nil {
		t.Fatalf("set --repo: %v", err)
	}
	if got := strings.Join(queries, ", "); got != "GET robin/app, GET robin/app, PUT robin/app" {
		t.Errorf("--repo requests: %s", got)
	}
}

// `wp tidy` keeps an active stage's worktree by its path or its branch
// (2546.36).
func TestTidyActiveStageMatches(t *testing.T) {
	wt := t.TempDir()
	rows := []map[string]any{{"issue_key": "WP-1", "stage_id": "plan", "state": "working", "worktree": wt, "branch": "feat/x"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"worktrees": rows})
	}))
	defer srv.Close()
	c := &cli{cfg: Config{Server: srv.URL, Token: "tok"}}
	match := c.tidyActiveStage()
	if match == nil {
		t.Fatal("expected a matcher")
	}
	const want = "active structured stage plan (working) for WP-1"
	if got := match(wt, ""); got != want {
		t.Errorf("by path: %q", got)
	}
	if got := match("", "feat/x"); got != want {
		t.Errorf("by branch: %q", got)
	}
	if got := match(t.TempDir(), "feat/y"); got != "" {
		t.Errorf("another worktree: %q", got)
	}
	rows = nil
	if c.tidyActiveStage() != nil {
		t.Error("expected no matcher with no active stage")
	}
}

// WP-2521: `wp stage status` prints exact actionable recovery guidance for every
// stage state (reproducing R-672 and R-675) and never emits generic empty asks.
func TestStageStatusRecoveryGuidanceWP2521(t *testing.T) {
	cases := []struct {
		name      string
		stages    []map[string]any
		wantSub   []string
		forbidSub []string
	}{
		{
			name: "blind_sanitized_plan_working_suggests_plan_done_not_ship",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "plan", "stage_name": "Plan",
				"state": "working", "blind": true, "non_diff_review": true, "review_enabled": false,
			}},
			wantSub:   []string{"Plan", "[working]", "Next:", "wp stage done WP-2521 --plan"},
			forbidSub: []string{"wp ship"},
		},
		{
			name: "blind_plan_failed_shows_agent_ship_review_recovery",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "plan", "stage_name": "Plan",
				"state": "failed", "blind": true, "action_hint": "ship_review",
			}},
			wantSub:   []string{"Plan", "[failed]", "Next:", "wp ship --review WP-2521"},
			forbidSub: []string{"Unblock the stage", "Verify & Ship", "wp request ask", "wp stage abort"},
		},
		{
			name: "blind_plan_person_failed_shows_concrete_escalation_guidance",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "plan", "stage_name": "Plan",
				"state": "failed", "blind": true, "action_hint": "person_stop",
			}},
			wantSub:   []string{"Plan", "[failed]", "Next:", "wp request ask", "concrete options"},
			forbidSub: []string{"Unblock the stage", "Verify & Ship"},
		},
		{
			name: "non_blind_plan_failed_shows_abort_and_restart",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "plan", "stage_name": "Plan",
				"state": "failed", "blind": false, "last_summary": "failed after 3/3 rounds",
			}},
			wantSub: []string{"Plan", "[failed]", "wp stage abort WP-2521", "wp stage start WP-2521"},
		},
		{
			name: "fallback_with_ship_working_requires_ship_review",
			stages: []map[string]any{
				{"stage_index": 0, "stage_id": "plan", "stage_name": "Plan", "state": "fallback", "blind": false},
				{"stage_index": 1, "stage_id": "ship", "stage_name": "Verify & Ship", "state": "working", "blind": false},
			},
			wantSub: []string{"Verify & Ship", "[working]", "wp ship --review WP-2521"},
		},
		{
			name: "skipped_terminal_without_failure_directs_to_ship",
			stages: []map[string]any{
				{"stage_index": 0, "stage_id": "plan", "stage_name": "Plan", "state": "done", "blind": false},
				{"stage_index": 1, "stage_id": "ship", "stage_name": "Verify & Ship", "state": "skipped", "blind": false},
			},
			wantSub: []string{"Verify & Ship", "[skipped]", "Next:", "wp ship WP-2521"},
		},
		{
			name: "blind_reviewing_instructs_wait",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "plan", "stage_name": "Plan",
				"state": "reviewing", "blind": true,
			}},
			wantSub:   []string{"Plan", "[reviewing]", "end your turn and wait"},
			forbidSub: []string{"arbiter", "settle"},
		},
		{
			name: "blind_custom_final_stage_action_hint_ship",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "verify_ship", "stage_name": "Verify & Ship",
				"state": "working", "blind": true, "action_hint": "ship",
			}},
			wantSub:   []string{"Verify & Ship", "[working]", "wp ship WP-2521"},
			forbidSub: []string{"wp stage done"},
		},
		{
			name: "blind_reviewed_ship_stage_action_hint_stage_done",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "ship", "stage_name": "Ship",
				"state": "working", "blind": true, "action_hint": "stage_done",
			}},
			wantSub:   []string{"Ship", "[working]", "wp stage done WP-2521"},
			forbidSub: []string{"wp ship"},
		},
		{
			name: "blind_fallback_ship_action_hint_ship_review",
			stages: []map[string]any{{
				"stage_index": 0, "stage_id": "ship", "stage_name": "Verify & Ship",
				"state": "working", "blind": true, "action_hint": "ship_review",
			}},
			wantSub: []string{"Verify & Ship", "[working]", "wp ship --review WP-2521"},
		},
		{
			name: "post_ship_fallback_reports_complete",
			stages: []map[string]any{
				{"stage_index": 0, "stage_id": "plan", "stage_name": "Plan", "state": "fallback", "blind": false},
				{"stage_index": 1, "stage_id": "ship", "stage_name": "Verify & Ship", "state": "done", "blind": false},
			},
			wantSub:   []string{"Verify & Ship", "[done]", "all structured stages are complete"},
			forbidSub: []string{"wp ship --review"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"stages": tc.stages})
			}))
			defer srv.Close()

			var out, errb bytes.Buffer
			c := &cli{out: &out, err: &errb, cfg: Config{Server: srv.URL, Token: "tok"}}
			if err := cmdStageStatus(c, []string{"WP-2521"}); err != nil {
				t.Fatalf("cmdStageStatus: %v", err)
			}
			got := out.String()
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("expected %q in output:\n%s", sub, got)
				}
			}
			for _, bad := range tc.forbidSub {
				if strings.Contains(got, bad) {
					t.Errorf("did not expect %q in output:\n%s", bad, got)
				}
			}
		})
	}
}

// WP-2521: `wp stage done` surfaces server stage-gate recovery guidance verbatim
// and appends actionable recovery advice when git push fails.
func TestStageDoneErrorRecoveryGuidanceWP2521(t *testing.T) {
	const serverRefusal = `issue WP-2521 has no active deliverable stage remaining; complete verification and ship via ` + "`wp ship --review WP-2521 -m \"what you did\" --summary \"your reply\"`"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": serverRefusal})
	}))
	defer srv.Close()

	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb, cfg: Config{Server: srv.URL, Token: "tok"}}
	err := cmdStageDone(c, []string{"WP-2521", "-m", "done", "--no-push", "--no-code-change"})
	if err == nil || !strings.Contains(err.Error(), "wp ship --review WP-2521") {
		t.Fatalf("expected server recovery guidance in cmdStageDone error, got %v", err)
	}
}
