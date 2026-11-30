package stages

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/db"
)

func openTestStore(t *testing.T) (*Store, *kernel.Kernel, int64, int64) {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenFresh(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	k := kernel.New(d, nil)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	k.SetClock(func() time.Time { return now })

	var userID, projID, statusID, issueID int64
	if err := k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		if err := t.QueryRowContext(ctx, `INSERT INTO users(username, email, display_name, password_hash, is_admin, created_at, updated_at)
			VALUES ('alice', 'alice@example.com', 'Alice', 'x', 1, ?, ?) RETURNING id`, now.UnixMilli(), now.UnixMilli()).Scan(&userID); err != nil {
			return err
		}
		if err := t.QueryRowContext(ctx, `INSERT INTO projects(key, name, created_at, updated_at) VALUES ('WP', 'Waypoint', ?, ?) RETURNING id`, now.UnixMilli(), now.UnixMilli()).Scan(&projID); err != nil {
			return err
		}
		if err := t.QueryRowContext(ctx, `INSERT INTO statuses(project_id, name, category, position) VALUES (?, 'To Do', 'todo', 0) RETURNING id`, projID).Scan(&statusID); err != nil {
			return err
		}
		return t.QueryRowContext(ctx, `INSERT INTO issues(project_id, number, title, status_id, priority, type, reporter_id, created_at, updated_at)
			VALUES (?, 1, 'Test issue', ?, 3, 'task', ?, ?, ?) RETURNING id`, projID, statusID, userID, now.UnixMilli(), now.UnixMilli()).Scan(&issueID)
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	return NewStore(k), k, projID, issueID
}

func TestDetectSensitiveAreaWordBoundaries(t *testing.T) {
	// H9: "auth" must NOT match words like "Author", "authenticity", or "authority".
	nonSensitive := []struct {
		cat, title, desc string
		paths            []string
	}{
		{"feature", "Update Author profile card", "Display the author name and authenticity badge", []string{"web/src/components/AuthorCard.tsx"}},
		{"chore", "Format README", "Explain authority hierarchy in docs", []string{"docs/guide.md"}},
	}
	for _, tc := range nonSensitive {
		if DetectSensitiveArea(tc.cat, tc.title, tc.desc, tc.paths) {
			t.Errorf("false positive sensitive area for %q / %q / %v", tc.title, tc.desc, tc.paths)
		}
	}

	sensitive := []struct {
		cat, title, desc string
		paths            []string
	}{
		{"security", "Harden handler", "", nil},
		{"feature", "Add OAuth callback", "Verify JWT signing key", nil},
		{"bugfix", "Fix middleware", "Check request flow", []string{"internal/auth/middleware.go"}},
		{"chore", "Add index", "Update schema", []string{"internal/db/migrations/0231_structured.sql"}},
		{"feature", "Fix RBAC permissions check", "Reject unauthorized viewers", nil},
	}
	for _, tc := range sensitive {
		if !DetectSensitiveArea(tc.cat, tc.title, tc.desc, tc.paths) {
			t.Errorf("expected sensitive area for %q / %q / %v", tc.title, tc.desc, tc.paths)
		}
	}
}

func TestEvaluateStrategyAdaptiveOverridesAndAllDisabled(t *testing.T) {
	cfg := DefaultConfig()

	// Routine low-risk task stays one-shot.
	low := EvaluateStrategy(StrategySignals{
		IssueKey:       "WP-10",
		IssueType:      "task",
		Priority:       "medium",
		ProvenanceRisk: "low",
	}, cfg)
	if low.Strategy != StrategyOneshot {
		t.Fatalf("expected oneshot for routine task, got %s (score=%.1f reasons=%v)", low.Strategy, low.RiskScore, low.Reasons)
	}

	// Prior failure escalates to structured.
	failed := EvaluateStrategy(StrategySignals{
		IssueKey:        "WP-11",
		PriorFailedRuns: 1,
	}, cfg)
	if failed.Strategy != StrategyStructured || len(failed.Stages) != 5 {
		t.Fatalf("expected structured with 5 stages on prior failure, got %s (%d stages)", failed.Strategy, len(failed.Stages))
	}

	// Explicit override records the real OverrideSource (not hardcoded "person").
	agentOv := EvaluateStrategy(StrategySignals{
		IssueKey:         "WP-12",
		ExplicitOverride: StrategyStructured,
		OverrideSource:   "agent:claude-sonnet",
	}, cfg)
	if agentOv.OverrideBy != "agent:claude-sonnet" {
		t.Fatalf("expected override_by=agent:claude-sonnet, got %q", agentOv.OverrideBy)
	}

	// H8: when all stages are disabled, never select structured (even on explicit override or fixed mode).
	allOff := DefaultConfig()
	allOff.Mode = StrategyStructured
	for i := range allOff.Stages {
		allOff.Stages[i].Enabled = false
	}
	res := EvaluateStrategy(StrategySignals{
		IssueKey:         "WP-13",
		ExplicitOverride: StrategyStructured,
		OverrideSource:   "person:alice",
	}, allOff)
	if res.Strategy != StrategyOneshot || len(res.Stages) != 0 {
		t.Fatalf("expected fallback to oneshot when all stages disabled, got %s (%d stages)", res.Strategy, len(res.Stages))
	}
}

func TestBuildStagePromptBlindAndReflexion(t *testing.T) {
	st := StageRun{
		StageIndex:    0,
		StageID:       "plan",
		StageName:     "Plan",
		State:         StateRevising,
		Blind:         true,
		Instructions:  "Write a concrete plan.",
		DoneCondition: "All files and risks verified.",
		Reflexion: []ReflexionEntry{
			{
				Round:    1,
				Model:    "cursor/grok-4.7-high",
				Findings: 1,
				Notes:    []string{"[high] internal/core/foo.go:42 — missing project scope check"},
			},
		},
	}

	prompt := BuildStagePrompt(st, "WP-99", 5)
	if strings.Contains(prompt, "1/5") || strings.Contains(strings.ToLower(prompt), "next stage") || strings.Contains(strings.ToLower(prompt), "adversarial review") {
		t.Fatalf("blind prompt leaked workflow/review structure:\n%s", prompt)
	}
	if !strings.Contains(prompt, "missing project scope check") {
		t.Fatalf("expected Reflexion finding in revision prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "wp stage done WP-99") {
		t.Fatalf("expected wp stage done instruction:\n%s", prompt)
	}

	// Non-blind shows stage position.
	st.Blind = false
	nonBlind := BuildStagePrompt(st, "WP-99", 5)
	if !strings.Contains(nonBlind, "Stage 1/5: Plan") {
		t.Fatalf("expected Stage 1/5 in non-blind prompt:\n%s", nonBlind)
	}
}

func TestStoreConcurrentInitStagesCASAndOutcomes(t *testing.T) {
	st, _, projID, issueID := openTestStore(t)
	ctx := context.Background()
	actor := kernel.SystemActor()

	// All-disabled stages are refused cleanly (H8).
	allOff := DefaultConfig().Stages
	for i := range allOff {
		allOff[i].Enabled = false
	}
	if _, _, err := st.InitStages(ctx, actor, projID, issueID, nil, "", allOff, "feat/x", "/tmp/wt", nil); err == nil {
		t.Fatalf("expected error when initializing all-disabled stages")
	}

	// CAS conflict on SaveConfig & repo override resolution.
	cfg := DefaultConfig()
	cfg.Mode = StrategyStructured
	saved, err := st.SaveConfig(ctx, actor, projID, "", SaveConfigInput{Config: cfg})
	if err != nil || saved.Version != 1 || saved.Source != SourceProject {
		t.Fatalf("save project config: %+v err=%v", saved, err)
	}
	wrongVer := 99
	if _, err := st.SaveConfig(ctx, actor, projID, "", SaveConfigInput{ExpectedVersion: &wrongVer, Config: cfg}); !errors.Is(err, kernel.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale version, got %v", err)
	}
	repoCfg := DefaultConfig()
	repoCfg.Mode = StrategyOneshot
	if _, err := st.SaveConfig(ctx, actor, projID, "Jess/Waypoint", SaveConfigInput{Config: repoCfg}); err != nil {
		t.Fatalf("save repo config: %v", err)
	}
	resRepo, err := st.ResolveConfig(ctx, projID, "jess/waypoint")
	if err != nil || resRepo.Source != SourceRepo || resRepo.Config.Mode != StrategyOneshot {
		t.Fatalf("expected normalized repo override, got %+v err=%v", resRepo, err)
	}

	// Concurrent InitStages never duplicates stage rows (H8).
	decID, err := st.RecordDecision(ctx, actor, StrategyDecision{
		ProjectID: projID,
		IssueID:   issueID,
		IssueKey:  "WP-1",
		Repo:      "jess/waypoint",
		Strategy:  StrategyStructured,
		RiskScore: 6.5,
		Reasons:   []string{"high risk"},
	})
	if err != nil {
		t.Fatalf("record decision: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := st.InitStages(ctx, actor, projID, issueID, &decID, "jess/waypoint", DefaultConfig().Stages, "wp-1", "/tmp/wt-wp-1", nil)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent InitStages error: %v", err)
	}
	runs, err := st.ListStages(ctx, issueID)
	if err != nil {
		t.Fatalf("list stages: %v", err)
	}
	if len(runs) != 5 {
		t.Fatalf("expected exactly 5 stages after 8 concurrent starts, got %d", len(runs))
	}

	// ActiveWorktrees reports the active stage worktree.
	wts, err := st.ActiveWorktrees(ctx, projID)
	if err != nil || len(wts) != 1 || wts[0].Worktree != "/tmp/wt-wp-1" {
		t.Fatalf("expected 1 active worktree, got %+v err=%v", wts, err)
	}

	// AbortStages marks stages aborted and records OutcomeAborted.
	n, _, err := st.AbortStages(ctx, actor, projID, issueID, "test abort")
	if err != nil || n != 5 {
		t.Fatalf("expected 5 aborted stages, got %d err=%v", n, err)
	}
	rep, err := st.OutcomeStats(ctx, projID, "", 30)
	if err != nil || rep.Total != 1 || len(rep.Buckets) != 1 || rep.Buckets[0].Aborted != 1 {
		t.Fatalf("expected 1 aborted outcome in stats, got %+v err=%v", rep, err)
	}
}
