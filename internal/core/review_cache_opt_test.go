package core

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// WP-2404: a PR diff containing only binary files or pure file-mode changes
// carries zero reviewable code lines and is deterministically skipped without
// calling any LLM, while real hunks/deletions/new files are still reviewed.
func TestReviewPRSkipsTrivialBinaryAndModeOnlyDiffs(t *testing.T) {
	binaryDiff := "diff --git a/assets/logo.png b/assets/logo.png\nindex 1111111..2222222 100644\nBinary files a/assets/logo.png and b/assets/logo.png differ\n"
	modeOnlyDiff := "diff --git a/scripts/run.sh b/scripts/run.sh\nold mode 100644\nnew mode 100755\n"
	mixedDiff := binaryDiff + "\n" + sampleDiff

	for name, tc := range map[string]struct {
		diff     string
		wantSkip bool
	}{
		"binary only":   {binaryDiff, true},
		"mode only":     {modeOnlyDiff, true},
		"binary + mode": {binaryDiff + "\n" + modeOnlyDiff, true},
		"binary + code": {mixedDiff, false},
	} {
		t.Run(name, func(t *testing.T) {
			pe := newPREnv(t, "github")
			pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
			pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
			pe.diffs = map[string]string{"1111111aaaa": tc.diff}
			pr := ForgePR{Number: 9, Title: "Asset update", Author: "sam", HeadRef: "assets", HeadSHA: "1111111aaaa", State: "open"}
			pe.pullHook("opened", pr)
			got := pe.drain()
			if len(got) != 1 {
				t.Fatalf("runs = %+v", got)
			}
			if tc.wantSkip {
				if got[0].Status != "skipped" || !strings.Contains(got[0].Summary, "nothing reviewable") {
					t.Errorf("status=%q summary=%q, want skipped nothing reviewable", got[0].Status, got[0].Summary)
				}
				if len(pe.llm.calls) != 0 {
					t.Errorf("trivial diff called LLM %d times", len(pe.llm.calls))
				}
			} else {
				if got[0].Status != "done" || len(pe.llm.calls) == 0 {
					t.Errorf("code diff was not reviewed: %+v calls=%d", got[0], len(pe.llm.calls))
				}
			}
		})
	}
}

// WP-2404: multi-chunk review prompts place all PR-wide static sections
// (title, body, rules, focus, intent, history, instructions) before chunk-
// specific sections (conversation, churn, part number, diff) so consecutive
// chunks share a byte-identical cacheable prefix.
func TestReviewPromptStaticPrefixIdenticalAcrossChunks(t *testing.T) {
	pr := &ForgePR{Title: "Fix race in cache", Body: "Adds mutex around map access."}
	ch1 := reviewChunk{text: "diff --git a/a.go b/a.go\n+ 1| a\n"}
	ch2 := reviewChunk{text: "diff --git a/b.go b/b.go\n+ 1| b\n", cut: true}

	p1 := reviewPrompt(pr, "No global state.", "security", "Earlier comment on a.go", "WP-1: Fix cache", "a.go changed 5x", "churn on a.go", ch1, 1, 2, strategyDiff, nil, 0)
	p2 := reviewPrompt(pr, "No global state.", "security", "Different comment on b.go", "WP-1: Fix cache", "a.go changed 5x", "", ch2, 2, 2, strategyDiff, nil, 0)

	pre1, _, ok1 := strings.Cut(p1, "\nThe conversation so far")
	pre2, _, ok2 := strings.Cut(p2, "\nThe conversation so far")
	if !ok1 || !ok2 {
		t.Fatalf("missing conversation delimiter in prompts")
	}
	if pre1 != pre2 {
		t.Errorf("static prefix differs across chunks:\n--- chunk 1 ---\n%s\n--- chunk 2 ---\n%s", pre1, pre2)
	}
	for _, want := range []string{"Fix race in cache", "No global state.", "security", "WP-1: Fix cache", "a.go changed 5x"} {
		if !strings.Contains(pre1, want) {
			t.Errorf("static prefix missing PR-wide section %q", want)
		}
	}
}

// WP-2404: when a PR moves to a newer head (or closes/merges) while a review
// bot_run is already running, skipStaleRuns immediately skips the stale running
// run, cancels its in-flight context, and cancels its queued/running runner
// jobs instead of burning tokens on a dead head.
func TestSkipStaleRunsCancelsRunningReviewAndJobs(t *testing.T) {
	pe := newPREnv(t, "github")
	pr := ForgePR{Number: 12, Title: "Big refactor", Author: "sam", HeadRef: "refactor", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	row, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 12)
	if err != nil {
		t.Fatal(err)
	}
	run, err := pe.s.claimRun(pe.ctx)
	if err != nil || run == nil {
		t.Fatalf("claimRun = %+v, %v", run, err)
	}
	var cancelled atomic.Bool
	pe.s.botMu.Lock()
	pe.s.botCancels[run.ID] = func() { cancelled.Store(true) }
	pe.s.botMu.Unlock()
	t.Cleanup(func() {
		pe.s.botMu.Lock()
		delete(pe.s.botCancels, run.ID)
		pe.s.botMu.Unlock()
	})

	// Seed an active runner_job attached to this running bot_run.
	now := pe.s.nowMS()
	res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO runner_jobs(owner_id, project_id, kind, input, source, source_id, step_key, state, timeout, created_at)
		VALUES (?, ?, 'review', '{}', 'bot_run', ?, 'botrun#test#1', 'running', 900, ?)`, pe.admin.User.ID, pe.p.ID, run.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := res.LastInsertId()

	// An abbreviated or differently cased head SHA on the run still refers to
	// the same commit and must NOT be skipped as stale.
	if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE bot_runs SET head_sha = '1111111' WHERE id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	pe.s.skipStaleRuns(pe.ctx)
	if still, err := pe.s.botRun(pe.ctx, run.ID); err != nil || still.Status != "running" || cancelled.Load() {
		t.Fatalf("short SHA matching PR head was wrongly skipped: status=%v cancelled=%v err=%v", still, cancelled.Load(), err)
	}

	// Move the PR to a newer head SHA and invoke skipStaleRuns.
	if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE pull_requests SET head_sha = '2222222bbbb' WHERE id = ?`, row.ID); err != nil {
		t.Fatal(err)
	}
	pe.s.skipStaleRuns(pe.ctx)

	got, err := pe.s.botRun(pe.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "skipped" || !strings.Contains(got.Summary, "2222222") {
		t.Errorf("running stale bot_run = status %q summary %q, want skipped for newer push", got.Status, got.Summary)
	}
	if !cancelled.Load() {
		t.Errorf("active botCancel callback was not invoked for stale running bot_run")
	}
	var jState string
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&jState); err != nil {
		t.Fatal(err)
	}
	if jState != "cancelled" {
		t.Errorf("runner_job state = %q, want cancelled", jState)
	}
}

// WP-2404: AuditHelperRun persists and round-trips token/cache breakdown,
// LLMCalls, DetSkipped, and Claude session IDs, and accumulates them cleanly
// when a reused run performs additional second reads on unread leads.
func TestAuditHelperRunMetricsRoundTripAndReuseAccumulation(t *testing.T) {
	fx := newHelperFixture(t)
	first := fx.audit("review-round:77")
	second := fx.audit("review-round:77:sonnet")
	now := time.Now().UnixMilli()

	initial := AuditHelperRun{
		Check:              "goals",
		State:              "done",
		From:               "aaaaaaaa",
		To:                 "bbbbbbbb",
		Model:              "haiku",
		CostUSD:            0.015,
		MS:                 4200,
		InputTokens:        2400,
		OutputTokens:       310,
		CacheReadTokens:    18500,
		CacheWrite5mTokens: 4200,
		CacheWrite1hTokens: 0,
		LLMCalls:           3,
		DetSkipped:         4,
		Sessions:           []string{"sess-1", "sess-2", "sess-1"}, // duplicate should be cleaned
		Leads:              []PanelLead{{ID: "goals.1", Title: "Real bug", Severity: "high", Confirmed: true, Problem: "p"}},
		Cut:                []PanelLead{{ID: "goals.2", Title: "Unread", Severity: "medium", Problem: "p", Why: "not checked: ran out of time"}},
		Dropped:            1,
	}
	if err := fx.s.write(fx.ctx, SystemActor(), func(t *tx) error {
		return fx.s.insertHelperRuns(fx.ctx, t, first, helperRunsOf(map[string]any{"helpers": []AuditHelperRun{initial}}), false, now)
	}); err != nil {
		t.Fatal(err)
	}

	got, err := fx.s.helperRuns(fx.ctx, first)
	if err != nil || len(got) != 1 {
		t.Fatalf("helperRuns = %+v, %v", got, err)
	}
	r := got[0]
	if r.InputTokens != 2400 || r.OutputTokens != 310 || r.CacheReadTokens != 18500 || r.CacheWrite5mTokens != 4200 || r.CacheWrite1hTokens != 0 || r.LLMCalls != 3 || r.DetSkipped != 4 {
		t.Errorf("metrics mismatch: %+v", r)
	}
	if len(r.Sessions) != 2 || r.Sessions[0] != "sess-1" || r.Sessions[1] != "sess-2" {
		t.Errorf("sessions = %v, want [sess-1 sess-2]", r.Sessions)
	}

	// Reused run reads the unread lead and accumulates metrics + merges sessions.
	reused := AuditHelperRun{
		Check:              "goals",
		State:              "done",
		Reused:             true,
		Row:                r.Row,
		CostUSD:            0.004,
		InputTokens:        600,
		OutputTokens:       90,
		CacheReadTokens:    5500,
		CacheWrite5mTokens: 800,
		LLMCalls:           1,
		DetSkipped:         1,
		Sessions:           []string{"sess-2", "sess-3"},
		Leads:              []PanelLead{{ID: "goals.1", Title: "Real bug", Severity: "high", Confirmed: true, Problem: "p"}, {ID: "goals.2", Title: "Unread", Severity: "medium", Confirmed: true, Problem: "p"}},
	}
	if err := fx.s.write(fx.ctx, SystemActor(), func(t *tx) error {
		return fx.s.insertHelperRuns(fx.ctx, t, second, []AuditHelperRun{reused}, true, now+1000)
	}); err != nil {
		t.Fatal(err)
	}
	after, err := fx.s.helperRuns(fx.ctx, first)
	if err != nil || len(after) != 1 {
		t.Fatalf("after reuse = %+v, %v", after, err)
	}
	a := after[0]
	if a.InputTokens != 3000 || a.OutputTokens != 400 || a.CacheReadTokens != 24000 || a.CacheWrite5mTokens != 5000 || a.LLMCalls != 4 || a.DetSkipped != 5 {
		t.Errorf("accumulated metrics = %+v", a)
	}
	if len(a.Sessions) != 3 || a.Sessions[2] != "sess-3" {
		t.Errorf("merged sessions = %v, want [sess-1 sess-2 sess-3]", a.Sessions)
	}
}
