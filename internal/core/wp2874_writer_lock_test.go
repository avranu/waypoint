package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestWP2874RoundFamilyQueryPlans verifies that every roundFamilyRange caller
// seeks code_audits via code_audits_request_key (never falling back to a full
// table SCAN of code_audits or scanning historical runner_jobs /
// audit_helper_runs), both before and after ANALYZE on populated tables.
func TestWP2874RoundFamilyQueryPlans(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "P", "kanban")
	now := e.s.nowMS()

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	res, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO forges (name, kind, base_url, token, created_at) VALUES ('f1', 'forgejo', 'https://git.example', 'tok', ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	forgeID, _ := res.LastInsertId()

	k1, k2, k3 := roundAuditKeys(42)
	famLo, famHi := roundFamilyRange(42)

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex []string
		forbid    []string
	}{
		{
			name:      "roundRunsQ",
			query:     roundRunsSQL,
			args:      []any{k1, k2, k3, famLo, famHi},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN a", "SCAN code_audits"},
		},
		{
			name:      "hasRoundPanelRunsQ",
			query:     hasRoundPanelRunsSQL,
			args:      []any{k1, k2, k3, famLo, famHi, helperVerify, helperCombine},
			wantIndex: []string{"code_audits_request_key", "audit_helper_runs_audit"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN h", "audit_helper_runs_check"},
		},
		{
			name:      "jobPanelDeferredQ",
			query:     jobPanelDeferredSQL,
			args:      []any{k1, k2, k3, famLo, famHi, int64(999), now - 1000},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN j", "runner_jobs_state"},
		},
		{
			name:      "roundPanelAuditsQ",
			query:     roundPanelAuditsSQL,
			args:      []any{AuditQueued, k1, k2, k3, famLo, famHi, int64(999)},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN j"},
		},
		{
			name:      "settleRoundSiblings",
			query:     settleRoundSiblingsSQL,
			args:      []any{k1, k2, k3, famLo, famHi, int64(999), AuditRunning},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN j", "runner_jobs_state"},
		},
		{
			name:      "roundHasActiveModelSibling",
			query:     roundHasActiveModelSiblingSQL,
			args:      []any{int64(999), k1, k2, k3, famLo, famHi},
			wantIndex: []string{"code_audits_open"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "launchedCouncilFamilies",
			query:     launchedCouncilFamiliesSQL,
			args:      []any{famLo, famHi, AuditCancelled, AuditFailed},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "promoteFinishedCouncilSibling",
			query:     promoteFinishedCouncilSiblingSQL,
			args:      []any{famLo, famHi},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "settleCouncilSiblings",
			query:     settleCouncilSiblingsSQL,
			args:      []any{famLo, famHi},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "panelFindingFinder",
			query:     panelFindingFinderRoundSQL,
			args:      []any{int64(1), k1, k2, k3, famLo, famHi},
			wantIndex: []string{"code_audits_request_key", "audit_helper_runs_audit"},
			forbid:    []string{"SCAN code_audits", "SCAN h"},
		},
		{
			name:      "transcriptReviewRanInRound",
			query:     transcriptReviewRanInRoundSQL,
			args:      []any{k1, k2, k3, famLo, famHi, transcriptQualityCheckName},
			wantIndex: []string{"code_audits_request_key", "audit_helper_runs_audit"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN h", "audit_helper_runs_check"},
		},
		{
			name:      "transcriptReviewRanInRun",
			query:     transcriptReviewRanInRunSQL,
			args:      []any{int64(1), int64(50), transcriptQualityCheckName},
			wantIndex: []string{"code_audits_request_key", "audit_helper_runs_audit"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN h", "audit_helper_runs_check"},
		},
		{
			name:      "roundHasEscalatedOrFamily",
			query:     roundHasEscalatedOrFamilySQL,
			args:      []any{auditSource, int64(999), k1, k2, k3, famLo, famHi},
			wantIndex: []string{"code_audits_request_key", "runner_jobs_source"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN j"},
		},
		{
			name:      "roundHasFinishedAudit",
			query:     roundHasFinishedAuditSQL,
			args:      []any{k1, k2, k3, famLo, famHi, AuditDone},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "roundHasSiblingModelAudit",
			query:     roundHasSiblingModelAuditSQL,
			args:      []any{int64(999), k1, k2, k3, famLo, famHi},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "roundAuditEnded",
			query:     roundAuditEndedSQL,
			args:      []any{k2, famLo, famHi, int64(42)},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN f", "SCAN r", "SCAN code_audits"},
		},
		{
			name:      "roundCoverageAudits",
			query:     roundCoverageAuditsSQL,
			args:      []any{int64(1), k1, k3, k2, k1 + ":own", famLo, famHi},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "onceHelpersRanInRun",
			query:     onceHelpersRanInRunSQL,
			args:      []any{int64(1), int64(50), `["goals"]`},
			wantIndex: []string{"code_audits_request_key", "audit_helper_runs_audit"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN h", "audit_helper_runs_check"},
		},
		{
			name:      "onceHelpersRanInLoop",
			query:     onceHelpersRanInLoopPrefixSQL + "(1, 2)" + onceHelpersRanInLoopSuffixSQL,
			args:      []any{`["goals"]`},
			wantIndex: []string{"code_audits_request_key", "audit_helper_runs_audit"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN h", "audit_helper_runs_check"},
		},
		{
			name:      "cancelRoundAudits",
			query:     cancelRoundAuditsSQL,
			args:      []any{AuditReview, k1, k2, k3, famLo, famHi, int64(42)},
			wantIndex: []string{"code_audits_open"},
			forbid:    []string{"SCAN a", "SCAN code_audits"},
		},
		{
			name:      "floorBarCouncilSiblings",
			query:     floorBarCouncilSiblingsSQL,
			args:      []any{famLo, famHi},
			wantIndex: []string{"code_audits_open"},
			forbid:    []string{"SCAN a", "SCAN code_audits", "SCAN j"},
		},
	}

	explain := func(t *testing.T, query string, args ...any) []string {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN failed: %v\nquery: %s", err, query)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			lines = append(lines, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("plan rows: %v", err)
		}
		return lines
	}

	hasForbidden := func(lines []string, bad string) bool {
		for _, line := range lines {
			if strings.HasPrefix(bad, "SCAN ") {
				if line == bad || strings.HasPrefix(line, bad+" ") {
					return true
				}
			} else if strings.Contains(line, bad) {
				return true
			}
		}
		return false
	}

	checkAll := func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lines := explain(t, tc.query, tc.args...)
				plan := strings.Join(lines, "\n")
				for _, want := range tc.wantIndex {
					if !strings.Contains(plan, want) {
						t.Errorf("plan missing expected index %q:\n%s", want, plan)
					}
				}
				for _, bad := range tc.forbid {
					if hasForbidden(lines, bad) {
						t.Errorf("plan contains forbidden %q:\n%s", bad, plan)
					}
				}
			})
		}
	}

	t.Run("without_analyze", checkAll)

	iss := e.issue(e.admin, IssueInput{Project: p.Key, Title: "seed"})
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO code_audits (project_id, forge_id, repo, target, owner_id, request_key, status, created_at)
		SELECT ?, ?, 'a/b', 'pr', ?, CASE
		       WHEN i % 4 = 0 THEN 'review-round:' || i || ':family:gemini'
		       WHEN i % 3 = 0 THEN 'review-round:' || i || ':sonnet'
		       WHEN i % 2 = 0 THEN 'review-round:' || i
		       ELSE 'pr-audit:' || i || ':abc' END,
		       CASE WHEN i <= 5 THEN 'running' ELSE 'done' END, ? FROM n`,
		p.ID, forgeID, e.admin.User.ID, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO runner_jobs (owner_id, kind, state, source, source_id, timeout, created_at, started_at, finished_at)
		SELECT ?, 'audit', CASE WHEN i <= 5 THEN 'running' ELSE 'done' END, 'audit', i, 60, ?, ?, ? FROM n`,
		e.admin.User.ID, now, now, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO audit_helper_runs (audit_id, check_name, state, from_sha, to_sha, created_at)
		SELECT i, CASE WHEN i % 5 = 0 THEN 'transcript_quality' ELSE 'goals' END, 'done', 'aaa', 'bbb', ? FROM n`, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 100)
		INSERT INTO work_log (issue_id, kind, state, created_at, updated_at)
		SELECT ?, 'review', 'done', ?, ? FROM n`, iss.ID, now, now)
	exec(`ANALYZE`)

	t.Run("with_analyze", checkAll)
}

// TestWP2874RoundFamilyRangeBoundaries verifies the half-open BINARY range
// ("review-round:<id>:family:" .. "review-round:<id>:family;") matches only
// council sibling keys of the exact round and excludes neighboring round IDs
// and adjacent ASCII boundary keys.
func TestWP2874RoundFamilyRangeBoundaries(t *testing.T) {
	fx := newHelperFixture(t)
	insertAudit := func(key, status string) int64 {
		t.Helper()
		return fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status)
			VALUES (0, 0, '', 'repo', 0, 1, ?, ?)`, key, status)
	}
	insertRun := func(auditID int64, check string) {
		t.Helper()
		fx.exec(`INSERT INTO audit_helper_runs(audit_id, check_name, state, from_sha, to_sha, created_at)
			VALUES (?, ?, 'done', 'aaa', 'bbb', 1)`, auditID, check)
	}

	// Keys that MUST match round 42.
	aPrimary := insertAudit("review-round:42", AuditRunning)
	aSonnet := insertAudit("review-round:42:sonnet", AuditRunning)
	aOther := insertAudit("review-round:42:other", AuditRunning)
	aFamGemini := insertAudit("review-round:42:family:gemini", AuditDone)
	aFamGrokFloor := insertAudit("review-round:42:family:grok:floor", AuditRunning)
	insertRun(aPrimary, "goals")
	insertRun(aSonnet, "security")
	insertRun(aOther, "tests")
	insertRun(aFamGemini, "errors")
	insertRun(aFamGrokFloor, "regressions")

	// Boundary / neighboring keys that MUST NOT match round 42.
	excluded := []string{
		"review-round:420",
		"review-round:420:family:deepseek",
		"review-round:42:check",
		"review-round:42:check:abc123",
		"review-round:42:family",
		"review-round:42:family;x",
		"review-round:42:family_x",
		"review-round:42:family-x",
		"review-round:42:family0",
	}
	for i, key := range excluded {
		id := insertAudit(key, AuditDone)
		insertRun(id, fmt.Sprintf("excluded_%d", i))
	}

	fams := fx.s.launchedCouncilFamilies(fx.ctx, 42)
	slices.Sort(fams)
	if !slices.Equal(fams, []string{"gemini", "grok"}) {
		t.Fatalf("launchedCouncilFamilies(42) = %v, want [gemini grok]", fams)
	}

	runs, _, _ := fx.s.roundRuns(fx.ctx, 42)
	var gotChecks []string
	for _, r := range runs {
		gotChecks = append(gotChecks, r.Check)
	}
	slices.Sort(gotChecks)
	wantChecks := []string{"errors", "goals", "regressions", "security", "tests"}
	if !slices.Equal(gotChecks, wantChecks) {
		t.Fatalf("roundRuns(42) checks = %v, want %v", gotChecks, wantChecks)
	}

	if !fx.s.roundHasFinishedAudit(fx.ctx, 42) {
		t.Fatal("roundHasFinishedAudit(42) = false, want true (done family sibling)")
	}
	// Round 43 has no audits; ensure excluded keys don't leak into it either.
	if fx.s.roundHasFinishedAudit(fx.ctx, 43) {
		t.Fatal("roundHasFinishedAudit(43) = true, want false")
	}
}

// TestWP2874ClaimRunnerJobPanelDeferralAndPriorReuse verifies the refactored
// claimRunnerJob path (per-round jobPanelDeferredQ + minimal in-tx strip check
// + post-tx attachPriorPanel on s.db.R) preserves concurrency deferral, panel
// stripping, and prior-panel reuse semantics.
func TestWP2874ClaimRunnerJobPanelDeferralAndPriorReuse(t *testing.T) {
	panelInput := func(t *testing.T, stalePrior bool) json.RawMessage {
		t.Helper()
		h := &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}
		if stalePrior {
			h.Prior = []AuditHelperRun{{Check: "stale", State: "done", From: "old1", To: "old2"}}
		}
		b, err := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git", Helpers: h})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("council sibling running panel defers racing primary in write tx", func(t *testing.T) {
		fx := newHelperFixture(t)
		r1 := fx.runner(fx.admin, "host1", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		r2 := fx.runner(fx.admin, "host2", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		prID := fx.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, head_sha, base_ref, url, created_at, updated_at) VALUES (0, 'me/app', 1, 'PR', 'open', 'feat', 'aaa', 'main', 'https://x.test/1', 1, 1)`)
		famAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', ?, 0, 1, 'review-round:71:family:gemini', 'running')`, prID)
		primAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', ?, 0, 1, 'review-round:71', 'running')`, prID)
		otherAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:72', 'running')`)
		in := panelInput(t, false)
		j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: famAudit})
		j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: primAudit})
		jOther := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: otherAudit})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, famAudit)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, primAudit)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jOther.ID, otherAudit)

		reached := make(chan struct{}, 2)
		release := make(chan struct{})
		fx.s.runners.claimBeforeWrite = func(attempt int) {
			if attempt == 0 {
				reached <- struct{}{}
				<-release
			}
		}
		defer func() { fx.s.runners.claimBeforeWrite = nil }()

		zero := 0.0
		resCh := make(chan *RunnerClaim, 2)
		for _, r := range []*Runner{r1, r2} {
			go func(runner *Runner) {
				resCh <- fx.poll(fx.admin, runner, RunnerPoll{Wait: &zero}).Job
			}(r)
		}
		<-reached
		<-reached
		close(release)

		got := map[int64]*RunnerClaim{}
		for range 2 {
			c := <-resCh
			if c == nil {
				t.Fatal("expected both runners to claim work (winning sibling + fallback jOther), got nil")
			}
			got[c.ID] = c
		}
		if _, claimedDeferred := got[j2.ID]; claimedDeferred {
			t.Fatalf("second runner claimed deferred primary j2 (%d) despite running council sibling", j2.ID)
		}
		if _, ok := got[j1.ID]; !ok {
			t.Fatalf("expected council sibling j1 (%d) to be claimed, got %+v", j1.ID, got)
		}
		if _, ok := got[jOther.ID]; !ok {
			t.Fatalf("expected fallback jOther (%d) to be claimed on attempt 1, got %+v", jOther.ID, got)
		}
	})

	t.Run("finished council panel run stops deferral and attaches helpers.prior outside write tx", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		famAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:73:family:gemini', 'running')`)
		primAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:73', 'running')`)
		in := panelInput(t, false)
		jFam := fx.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, state, input, timeout, source, source_id, created_at, started_at)
			VALUES (?, ?, 'fam', 'cursor', 'running', ?, 600, ?, ?, ?, ?)`,
			fx.admin.User.ID, JobAudit, string(in), auditSource, famAudit, fx.s.nowMS(), fx.s.nowMS())
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jFam, famAudit)
		fx.exec(`INSERT INTO audit_helper_runs(audit_id, check_name, state, answered, from_sha, to_sha, created_at)
			VALUES (?, 'goals', 'done', 0, 'aaaaaaa', 'bbbbbbb', ?)`, famAudit, fx.s.nowMS())
		jPrim := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: primAudit})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jPrim.ID, primAudit)

		zero := 0.0
		w := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w.Job == nil || w.Job.ID != jPrim.ID {
			t.Fatalf("poll = %+v, want job %d (not deferred once council panel run exists)", w.Job, jPrim.ID)
		}
		var got AgentJob
		if err := json.Unmarshal(w.Job.Input, &got); err != nil {
			t.Fatal(err)
		}
		if got.Helpers == nil || len(got.Helpers.Prior) != 1 || got.Helpers.Prior[0].Check != "goals" {
			t.Fatalf("claimed job helpers.prior = %+v, want reused council goals run", got.Helpers)
		}
	})

	t.Run("strips panel atomically when reviewer holds it and drops stale prior when none exists", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		primAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:74', 'queued')`)
		sonnetAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:74:sonnet', 'queued')`)
		inStale := panelInput(t, true)
		jPrim := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: inStale, Source: auditSource, SourceID: primAudit})
		jSonnet := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: inStale, Source: auditSource, SourceID: sonnetAudit})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jPrim.ID, primAudit)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jSonnet.ID, sonnetAudit)

		// First poll claims primary: queued :sonnet holds the panel -> panel stripped in both claim & DB.
		zero := 0.0
		w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w1.Job == nil || w1.Job.ID != jPrim.ID {
			t.Fatalf("first poll = %+v, want jPrim %d", w1.Job, jPrim.ID)
		}
		var got1 AgentJob
		if err := json.Unmarshal(w1.Job.Input, &got1); err != nil {
			t.Fatal(err)
		}
		if got1.Helpers != nil && (len(got1.Helpers.Panel) != 0 || len(got1.Helpers.Prior) != 0) {
			t.Fatalf("expected stripped panel/prior on primary, got %+v", got1.Helpers)
		}
		var dbInput string
		if err := fx.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, jPrim.ID).Scan(&dbInput); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(dbInput, `"panel"`) {
			t.Fatalf("expected persisted runner_jobs.input to strip panel, got %s", dbInput)
		}

		// Second poll claims :sonnet: keeps panel, drops stale helpers.prior.
		w2 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w2.Job == nil || w2.Job.ID != jSonnet.ID {
			t.Fatalf("second poll = %+v, want jSonnet %d", w2.Job, jSonnet.ID)
		}
		var got2 AgentJob
		if err := json.Unmarshal(w2.Job.Input, &got2); err != nil {
			t.Fatal(err)
		}
		if got2.Helpers == nil || len(got2.Helpers.Panel) != 1 || len(got2.Helpers.Prior) != 0 {
			t.Fatalf("expected panel kept and stale prior dropped on :sonnet, got %+v", got2.Helpers)
		}
	})

	t.Run("does not strip primary panel when round already has reusable prior panel runs", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		primAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:75', 'queued')`)
		sonnetAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:75:sonnet', 'queued')`)
		famAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:75:family:grok', 'failed')`)
		fx.exec(`INSERT INTO audit_helper_runs(audit_id, check_name, state, answered, from_sha, to_sha, created_at)
			VALUES (?, 'goals', 'done', 0, 'aaaaaaa', 'bbbbbbb', ?)`, famAudit, fx.s.nowMS())
		in := panelInput(t, false)
		jPrim := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: primAudit})
		jSonnet := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: sonnetAudit})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jPrim.ID, primAudit)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jSonnet.ID, sonnetAudit)

		zero := 0.0
		w := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w.Job == nil || w.Job.ID != jPrim.ID {
			t.Fatalf("poll = %+v, want jPrim %d", w.Job, jPrim.ID)
		}
		var got AgentJob
		if err := json.Unmarshal(w.Job.Input, &got); err != nil {
			t.Fatal(err)
		}
		if got.Helpers == nil || len(got.Helpers.Panel) != 1 || len(got.Helpers.Prior) != 1 || got.Helpers.Prior[0].Check != "goals" {
			t.Fatalf("expected panel kept and prior attached when prior runs exist, got %+v", got.Helpers)
		}
	})
}
