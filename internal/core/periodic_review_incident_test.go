package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

func seedArmedDraftPR(t *testing.T, ae *agentEnv, forgeID int64, repo string, num int, armedAtMS int64, state string) int64 {
	t.Helper()
	var id int64
	if err := ae.s.db.W.QueryRowContext(ae.ctx, `
		INSERT INTO pull_requests(
			forge_id, repo, number, title, state, head_ref, base_ref, head_sha,
			url, ci_state, armed_at, queued_at, opened_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'main', ?, ?, 'pending', ?, ?, ?, ?, ?)
		RETURNING id`,
		forgeID, repo, num, "PR title", state, "feat/pr", "sha1234",
		"https://git.example/"+repo+"/pulls/1", armedAtMS, armedAtMS, armedAtMS, armedAtMS, armedAtMS,
	).Scan(&id); err != nil {
		t.Fatalf("seed pull_request #%d: %v", num, err)
	}
	return id
}

func seedActiveBabysit(t *testing.T, ae *agentEnv, prID int64, ownerID int64, state, wait string, waitAtMS int64, cliLimits string) int64 {
	t.Helper()
	if cliLimits == "" {
		cliLimits = "{}"
	}
	var id int64
	if err := ae.s.db.W.QueryRowContext(ae.ctx, `
		INSERT INTO babysits(
			pr_id, state, owner_id, wait, wait_at, cli_limits, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		prID, state, ownerID, wait, waitAtMS, cliLimits, waitAtMS, waitAtMS,
	).Scan(&id); err != nil {
		t.Fatalf("seed babysit for pr %d: %v", prID, err)
	}
	return id
}

func TestPeriodicReviewArmedDraftStallAndFrozenLineDetection(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	now := ae.clockNow()
	nowMS := now.UnixMilli()
	threeHoursAgo := now.Add(-3 * time.Hour).UnixMilli()

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatalf("read project_repos: %v", err)
	}
	repo := "me/app"

	t.Run("armed_draft_prs_detected_in_stalled_merges_and_merge_lines", func(t *testing.T) {
		pr1 := seedArmedDraftPR(t, ae, forgeID, repo, 822, threeHoursAgo, "draft")
		pr2 := seedArmedDraftPR(t, ae, forgeID, repo, 823, threeHoursAgo+60_000, "draft")
		seedActiveBabysit(t, ae, pr1, ae.admin.ID(), BabysitWatching, "Robin's Claude Code usage limit stopped a round", threeHoursAgo,
			`{"claude":{"until":`+jsonInt64(now.Add(12*time.Hour).UnixMilli())+`,"at":`+jsonInt64(threeHoursAgo)+`}}`)
		seedActiveBabysit(t, ae, pr2, ae.admin.ID(), BabysitWatching, "waiting in merge line", threeHoursAgo+60_000, "{}")

		snap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 1)
		if err != nil {
			t.Fatalf("HealthSnapshot: %v", err)
		}
		if snap.Snapshot.CI.StalledMerges != 2 {
			t.Fatalf("StalledMerges = %d, want 2 (must include armed draft PRs)", snap.Snapshot.CI.StalledMerges)
		}
		if len(snap.Snapshot.CI.MergeLines) != 1 {
			t.Fatalf("MergeLines = %+v, want 1 line", snap.Snapshot.CI.MergeLines)
		}
		ml := snap.Snapshot.CI.MergeLines[0]
		if !ml.Stalled || ml.FrontPR != 822 || !ml.FrontDraft || ml.Armed != 2 || ml.Moving != 2 {
			t.Fatalf("unexpected MergeLineStatus: %+v", ml)
		}
		if snap.Snapshot.Incident == nil || !snap.Snapshot.Incident.Triggered {
			t.Fatalf("expected Incident to be triggered, got %+v", snap.Snapshot.Incident)
		}
		if !strings.Contains(snap.Markdown, "STALLED") || !strings.Contains(snap.Markdown, "#822") {
			t.Errorf("markdown missing merge line stall details:\n%s", snap.Markdown)
		}
	})

	t.Run("all_resting_armed_drafts_detected_as_frozen_line_and_quota_stall", func(t *testing.T) {
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `DELETE FROM babysits; DELETE FROM pull_requests;`); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			prID := seedArmedDraftPR(t, ae, forgeID, repo, 900+i, threeHoursAgo+int64(i)*60_000, "draft")
			seedActiveBabysit(t, ae, prID, ae.admin.ID(), BabysitResting,
				babysitQuotaWaitPrefix+"seven-day Claude quota paused", threeHoursAgo, "{}")
		}

		snap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 1)
		if err != nil {
			t.Fatalf("HealthSnapshot: %v", err)
		}
		if len(snap.Snapshot.CI.MergeLines) != 1 || !snap.Snapshot.CI.MergeLines[0].LineFrozen {
			t.Fatalf("expected frozen merge line, got %+v", snap.Snapshot.CI.MergeLines)
		}
		if snap.Snapshot.Problems.Babysitters.QuotaPaused != 3 || snap.Snapshot.Problems.Babysitters.Resting != 3 {
			t.Fatalf("unexpected Babysitters health: %+v", snap.Snapshot.Problems.Babysitters)
		}
		if snap.Snapshot.Incident == nil || !snap.Snapshot.Incident.Triggered {
			t.Fatalf("expected Incident triggered on frozen line + quota stall, got %+v", snap.Snapshot.Incident)
		}
		hasFrozen, hasQuota := false, false
		for _, sig := range snap.Snapshot.Incident.Signals {
			if sig.Code == "merge_line_frozen" {
				hasFrozen = true
			}
			if sig.Code == "babysitter_quota_stall" {
				hasQuota = true
			}
		}
		if !hasFrozen || !hasQuota {
			t.Fatalf("expected merge_line_frozen and babysitter_quota_stall, got %+v", snap.Snapshot.Incident.Signals)
		}
		_ = nowMS
	})
}

func TestPeriodicReviewIncidentTriggerCooldownAndRecovery(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace

	// Pin clock to 03:00 UTC — well before the 07:00 daily wall-clock schedule!
	base := time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)
	ae.setClock(base)
	agBox := ae.runner(ae.admin, "ag-incident-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "antigravity"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
	})
	touchRunners := func() {
		t.Helper()
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET last_seen_at = ?`, ae.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	touchRunners()

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}

	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.Daily.Enabled = true
	cfg.Daily.At = "07:00"
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	cfg.VerifyCoverage = false
	cfg.IncidentTrigger = periodicreview.IncidentTriggerConfig{
		Enabled:         true,
		CooldownMinutes: 120,
		MinGapMinutes:   30,
		MaxPerDay:       6,
	}
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	// 1. Healthy state: zero runs created, zero LLM/runner jobs, zero incident state rows.
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("expected 0 runs when healthy before daily tick, got %+v", runs)
	}
	var stateRows int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM periodic_review_incident_state`).Scan(&stateRows); err != nil {
		t.Fatal(err)
	}
	if stateRows != 0 {
		t.Fatalf("expected 0 DB writes to incident state when healthy, got %d", stateRows)
	}

	// 2. Introduce stalled armed-draft merge line at 03:05 -> triggers out-of-band incident review!
	ae.setClock(base.Add(5 * time.Minute))
	touchRunners()
	twoHoursAgo := ae.clockNow().Add(-2 * time.Hour).UnixMilli()
	pr1 := seedArmedDraftPR(t, ae, forgeID, "me/app", 822, twoHoursAgo, "draft")
	pr2 := seedArmedDraftPR(t, ae, forgeID, "me/app", 823, twoHoursAgo+60_000, "draft")
	seedActiveBabysit(t, ae, pr1, ae.admin.ID(), BabysitWatching, "waiting on stalled check", twoHoursAgo, "{}")
	seedActiveBabysit(t, ae, pr2, ae.admin.ID(), BabysitWatching, "queued behind #822", twoHoursAgo+60_000, "{}")

	ae.s.CheckPeriodicReviews(ae.ctx)

	runs, err = ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected 1 incident run, got len=%d err=%v runs=%+v", len(runs), err, runs)
	}
	if runs[0].TriggerKind != periodicreview.TriggerIncident || runs[0].Status != periodicreview.StatusRunning {
		t.Fatalf("expected running incident run, got trigger=%q status=%q", runs[0].TriggerKind, runs[0].Status)
	}
	// Verify prompt carries incident diagnostics and never-bypass-merge-gates rule.
	work1 := ae.rpoll(ae.admin, agBox)
	if work1.Job == nil {
		t.Fatal("expected incident review job on runner")
	}
	jobIn := agentJobOf(t, work1.Job)
	if !strings.Contains(jobIn.Prompt, "automatic incident-triggered admin review") ||
		!strings.Contains(jobIn.Prompt, "#822") ||
		!strings.Contains(jobIn.Prompt, "NEVER bypass merge gates") {
		t.Fatalf("incident prompt missing required context/rules:\n%s", jobIn.Prompt)
	}

	// 3. Active-run suppression: another tick 5m later while running creates NO second run.
	ae.setClock(base.Add(10 * time.Minute))
	touchRunners()
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, _ = ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if len(runs) != 1 {
		t.Fatalf("expected active-run suppression to keep 1 run, got %d", len(runs))
	}

	// Complete run #1.
	ae.finish(work1.Job.ID, "done", map[string]any{
		"answer": "Diagnosed #822.",
		"structured": map[string]any{
			"summary":        "Diagnosed stalled front PR #822.",
			"overall_status": "critical",
			"check_results":  []map[string]any{},
			"findings":       []map[string]any{},
		},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)

	// 4. Same-fingerprint cooldown dedup: 60m later (< 120m cooldown), unchanged #822 stall does NOT re-trigger.
	ae.setClock(base.Add(65 * time.Minute))
	touchRunners()
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, _ = ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if len(runs) != 1 {
		t.Fatalf("expected cooldown dedup to prevent duplicate trigger at +60m, got %d runs", len(runs))
	}

	// 5. Cooldown expiry (+125m >= 120m): triggers follow-up #2 (streak becomes 2 -> 4h backoff next).
	ae.setClock(base.Add(130 * time.Minute))
	touchRunners()
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, _ = ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if len(runs) != 2 {
		t.Fatalf("expected second incident run after 120m cooldown, got %d runs", len(runs))
	}
	work2 := ae.rpoll(ae.admin, agBox)
	if work2.Job == nil {
		t.Fatal("expected second incident job")
	}
	ae.finish(work2.Job.ID, "done", map[string]any{
		"answer": "Still stalled.",
		"structured": map[string]any{
			"summary":        "Still stalled on #822.",
			"overall_status": "critical",
			"check_results":  []map[string]any{},
			"findings":       []map[string]any{},
		},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)

	// Turn daily schedule off before advancing past 07:00 so we isolate incident backoff/recovery cleanly.
	cfg.Daily.Enabled = false
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	// 2h15m after run #2 -> suppressed because streak=2 requires 4h backoff!
	ae.setClock(base.Add(265 * time.Minute))
	touchRunners()
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, _ = ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if len(runs) != 2 {
		t.Fatalf("expected exponential backoff (4h for streak=2) to suppress trigger at +2h15m, got %d runs", len(runs))
	}

	// 6. Recovery & re-arming: clear the stall -> tick -> introduce a new stall after min gap -> triggers immediately!
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE pull_requests SET state = 'closed', armed_at = NULL WHERE id IN (?, ?)`, pr1, pr2); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE babysits SET state = 'stopped', ended_at = ?`, ae.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	ae.setClock(base.Add(270 * time.Minute))
	touchRunners()
	ae.s.CheckPeriodicReviews(ae.ctx)

	// Verify state cleared cleanly.
	var activeFP string
	var streak int
	if err := ae.s.db.R.QueryRow(`SELECT active_fingerprint, trigger_streak FROM periodic_review_incident_state WHERE project_id = ?`, ae.p.ID).Scan(&activeFP, &streak); err != nil {
		t.Fatal(err)
	}
	if activeFP != "" || streak != 0 {
		t.Fatalf("expected cleared incident state after recovery, got fp=%q streak=%d", activeFP, streak)
	}

	// Seed a fresh PR #850 right after recovery -> 10m in, it is NOT stalled yet.
	ae.setClock(base.Add(275 * time.Minute))
	touchRunners()
	pr3ArmedAt := ae.clockNow().UnixMilli()
	pr3 := seedArmedDraftPR(t, ae, forgeID, "me/app", 850, pr3ArmedAt, "draft")
	seedActiveBabysit(t, ae, pr3, ae.admin.ID(), BabysitWatching, "new PR #850 waiting", pr3ArmedAt, "{}")
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, _ = ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if len(runs) != 2 {
		t.Fatalf("expected fresh PR #850 not to false-trigger, got %d runs", len(runs))
	}

	// Once #850 holds the front past the 1h stall threshold -> re-armed incident triggers run #3 immediately!
	ae.setClock(base.Add(345 * time.Minute))
	touchRunners()
	ae.s.CheckPeriodicReviews(ae.ctx)

	runs, _ = ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 20)
	if len(runs) != 3 {
		t.Fatalf("expected re-armed incident run #3 after recovery and new stall, got %d runs", len(runs))
	}
}

func TestPeriodicReviewFleetStallAndNonAdminIsolation(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	base := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	ae.setClock(base)
	_ = ae.runner(ae.admin, "ag-fleet-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "antigravity"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
	})
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET last_seen_at = ?`, base.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}

	// Create a second project B with its own repo that stalls, while project A (admin-only) is healthy.
	pB := ae.project(ae.admin, "JobHunt", "")
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, ?)`, pB.ID, forgeID, "Assistant/JobHunt", base.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	fourHoursAgo := base.Add(-4 * time.Hour).UnixMilli()
	prB := seedArmedDraftPR(t, ae, forgeID, "Assistant/JobHunt", 468, fourHoursAgo, "draft")
	seedActiveBabysit(t, ae, prB, ae.admin.ID(), BabysitWatching, "stuck on JobHunt front", fourHoursAgo, "{}")

	// Also seed 3/3 failed audits in last 2h on project B.
	for i := 0; i < 3; i++ {
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `
			INSERT INTO code_audits(project_id, forge_id, repo, target, pr_number, owner_id, status, created_at)
			VALUES (?, ?, 'Assistant/JobHunt', 'pr', 468, ?, 'limited', ?)`,
			pB.ID, forgeID, ae.admin.ID(), base.Add(-30*time.Minute).UnixMilli()+int64(i)*1000,
		); err != nil {
			t.Fatal(err)
		}
	}

	// Enable periodic reviews on admin-only project A (daily at 07:00, not due yet).
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.Daily.At = "07:00"
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	cfg.VerifyCoverage = false
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	// Project A's incident check detects Project B's fleet-wide stall & audit outage!
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 10)
	if err != nil || len(runs) != 1 || runs[0].TriggerKind != periodicreview.TriggerIncident {
		t.Fatalf("expected fleet-triggered incident run on admin project A, got runs=%+v err=%v", runs, err)
	}
	fullRun, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, runs[0].ID)
	if err != nil || fullRun.Snapshot == nil || len(fullRun.Snapshot.CI.FleetMergeLines) != 1 {
		t.Fatalf("expected FleetMergeLines on admin run, got %+v err=%v", fullRun, err)
	}
	if fullRun.Snapshot.Reviews.Adversarial.FleetRecentAuditsFailed != 3 {
		t.Fatalf("FleetRecentAuditsFailed = %d, want 3", fullRun.Snapshot.Reviews.Adversarial.FleetRecentAuditsFailed)
	}

	// Non-admin viewer on Project A must NEVER see Project B's fleet merge lines or fleet audits.
	viewer := ae.user("nonadmin-viewer", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "nonadmin-viewer", "viewer"); err != nil {
		t.Fatal(err)
	}
	vSnap, err := ae.s.HealthSnapshot(ae.ctx, viewer, ae.p.Key, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(vSnap.Snapshot.CI.FleetMergeLines) != 0 || vSnap.Snapshot.Problems.FleetBabysitters != nil || vSnap.Snapshot.Reviews.Adversarial.FleetRecentAuditsTotal != 0 {
		t.Fatalf("non-admin snapshot leaked fleet telemetry: %+v", vSnap.Snapshot)
	}
}

func TestPeriodicReviewClaudeQuotaExhaustedResilience(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ae.setClock(now)

	dualBox := ae.runner(ae.admin, "dual-quota-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}, {Name: "antigravity"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
	})
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET last_seen_at = ?`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Exhaust owner's Claude weekly quota (100%, resets tomorrow).
	resetAt := now.Add(24 * time.Hour).UnixMilli()
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine, session, model)
		VALUES (?, ?, ?, 'seven_day', 100.0, ?, 'box', 'sess', 'opus')`,
		ae.admin.ID(), now.Add(-5*time.Minute).UnixMilli(), QuotaPoolClaude, resetAt,
	); err != nil {
		t.Fatalf("seed exhausted Claude quota: %v", err)
	}

	// Configure legacy Claude-only primary/fallback + default claude/haiku verifier.
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = false
	cfg.Model = periodicreview.ModelChoice{CLI: "claude", Model: "opus", Effort: "high"}
	cfg.FallbackModels = []periodicreview.ModelChoice{{CLI: "claude", Model: "sonnet", Effort: "high"}}
	cfg.VerifyCoverage = true
	cfg.VerifyModel = periodicreview.ModelChoice{CLI: "claude", Model: "haiku"}
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	// Trigger review -> MUST skip exhausted Claude and dispatch directly onto Antigravity!
	run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatalf("TriggerPeriodicReview: %v", err)
	}
	if run.Status != periodicreview.StatusRunning || !strings.HasPrefix(run.Model, "antigravity/") {
		t.Fatalf("expected Antigravity fallback when Claude quota exhausted, got status=%q model=%q err=%q", run.Status, run.Model, run.Error)
	}

	work1 := ae.rpoll(ae.admin, dualBox)
	if work1.Job == nil {
		t.Fatal("expected primary Antigravity job")
	}
	pIn := agentJobOf(t, work1.Job)
	if pIn.CLI != "antigravity" {
		t.Fatalf("primary job CLI = %q, want antigravity", pIn.CLI)
	}

	// Complete primary review -> coverage verifier MUST skip exhausted claude/haiku and dispatch on Antigravity!
	ae.finish(work1.Job.ID, "done", map[string]any{
		"answer": "Checked everything on Antigravity.",
		"structured": map[string]any{
			"summary":        "All checks verified.",
			"overall_status": "healthy",
			"check_results":  []map[string]any{},
			"findings":       []map[string]any{},
		},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)

	mid, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mid.Status != periodicreview.StatusVerifying || mid.VerifyJobID == nil {
		t.Fatalf("expected verifying status with fallback verify job, got status=%q verify_job=%v", mid.Status, mid.VerifyJobID)
	}

	vWork := ae.rpoll(ae.admin, dualBox)
	if vWork.Job == nil || vWork.Job.Kind != JobReview {
		t.Fatalf("expected Antigravity JobReview verifier, got %+v", vWork.Job)
	}
	vIn := agentJobOf(t, vWork.Job)
	if vIn.CLI != "antigravity" || !vIn.ReadOnly || vIn.Permission != AgentRead {
		t.Fatalf("unexpected fallback verifier AgentJob: %+v", vIn)
	}

	// Complete verifier -> run finishes cleanly with coverage_verified=true!
	checks := cfg.EnabledChecks(periodicreview.CadenceDaily)
	vChecks := make([]map[string]any, 0, len(checks))
	for _, ch := range checks {
		vChecks = append(vChecks, map[string]any{"check_id": ch.ID, "status": "verified", "evidence": "checked"})
	}
	ae.finish(vWork.Job.ID, "done", map[string]any{
		"answer":     "All verified.",
		"structured": map[string]any{"summary": "All checks verified.", "checks": vChecks},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)

	done, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != periodicreview.StatusDone || done.CoverageVerified == nil || !*done.CoverageVerified {
		t.Fatalf("expected done + coverage_verified=true, got status=%q cov=%v err=%q", done.Status, done.CoverageVerified, done.Error)
	}

	// Ensure ZERO Claude runner jobs were ever enqueued.
	var claudeJobs int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source IN (?, ?) AND cli = 'claude'`,
		periodicReviewSource, periodicReviewVerifySrc).Scan(&claudeJobs); err != nil {
		t.Fatal(err)
	}
	if claudeJobs != 0 {
		t.Fatalf("expected 0 Claude jobs when Claude quota exhausted, got %d", claudeJobs)
	}
}

func TestPeriodicReviewNoFalsePositiveQuotaStallOnWorkingFallbackOrRateLimit(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	ae.setClock(now)

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}

	// Seed 3 PRs that have an old future Claude cli_limits entry, but are actively
	// working on Antigravity fallback or awaiting a human (needs_person) — NOT paused!
	twoHoursAgo := now.Add(-2 * time.Hour).UnixMilli()
	futureLimit := `{"claude":{"until":` + jsonInt64(now.Add(24*time.Hour).UnixMilli()) + `,"at":` + jsonInt64(twoHoursAgo) + `}}`
	pr1 := seedArmedDraftPR(t, ae, forgeID, "me/app", 701, now.Add(-15*time.Minute).UnixMilli(), "draft")
	pr2 := seedArmedDraftPR(t, ae, forgeID, "me/app", 702, now.Add(-15*time.Minute).UnixMilli(), "draft")
	pr3 := seedArmedDraftPR(t, ae, forgeID, "me/app", 703, twoHoursAgo, "draft")
	seedActiveBabysit(t, ae, pr1, ae.admin.ID(), BabysitWorking, "round 1 running on Antigravity", now.Add(-10*time.Minute).UnixMilli(), futureLimit)
	seedActiveBabysit(t, ae, pr2, ae.admin.ID(), BabysitWatching, "waiting on CI checks", now.Add(-10*time.Minute).UnixMilli(), futureLimit)
	seedActiveBabysit(t, ae, pr3, ae.admin.ID(), BabysitNeedsPerson, "needs product decision from human", twoHoursAgo, futureLimit)

	bh, err := ae.s.collectBabysitterHealth(ae.ctx, ae.p.ID, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if bh.QuotaPaused != 0 {
		t.Fatalf("expected 0 QuotaPaused for working/watching-CI/needs_person babysits, got %+v", bh)
	}

	// Verify transient HTTP 429 rate-limit error on a periodic review job does NOT poison s.auditSpent.
	ae.s.notePeriodicJobLimit(ae.ctx, ae.admin.ID(), &stepJob{
		State: "failed",
		Error: "claude reported an error: HTTP 429 rate limit exceeded",
	}, "claude/opus")
	if ae.s.auditSpent.untilCLI(now, ae.admin.ID(), claudeCLI).After(now) {
		t.Fatal("transient rate limit must not poison instance-wide auditSpent")
	}
}

func TestPeriodicReviewUrgentPRStallOutsideMergeLine(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	ae.setClock(now)

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultPeriodicReviewConfig()
	cfg.Enabled = true
	cfg.Daily.Enabled = true
	cfg.Daily.At = "07:00" // 05:00 UTC is before daily schedule
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	cfg.IncidentTrigger.Enabled = true
	cfg.IncidentTrigger.CooldownMinutes = 120
	cfg.IncidentTrigger.MinGapMinutes = 30
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	thirtyMinAgo := now.Add(-30 * time.Minute).UnixMilli()
	fiveMinAgo := now.Add(-5 * time.Minute).UnixMilli()

	// 1. Actively working ci-urgent PR must NOT false-alarm.
	prWorking := seedArmedDraftPR(t, ae, forgeID, "me/app", 840, thirtyMinAgo, "draft")
	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'pending', head_sha = 'sha840' WHERE id = ?`, prWorking); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prWorking, ae.admin.ID(), BabysitWorking, "round 1 running", fiveMinAgo, "{}")

	stalls, _, projErr, _ := ae.s.collectUrgentPRStalls(ae.ctx, ae.p.ID, now, false)
	if projErr != nil {
		t.Fatal(projErr)
	}
	if len(stalls) != 0 {
		t.Fatalf("expected 0 urgent stalls for actively working ci-urgent PR, got %+v", stalls)
	}

	// 2. Armed draft ci-urgent PRs stalled outside merge-line front across all 4 modes:
	//    (a) usage_limit_wait (>20m), (b) audit_retry_loop (2 failed audits on head),
	//    (c) unaddressed_comment (gate_open > 0 with no active round >20m),
	//    (d) failed_check (ci_state='failed' with no active round >20m).
	prQuota := seedArmedDraftPR(t, ae, forgeID, "me/app", 843, thirtyMinAgo, "draft")
	prAudit := seedArmedDraftPR(t, ae, forgeID, "me/app", 844, thirtyMinAgo, "draft")
	prComment := seedArmedDraftPR(t, ae, forgeID, "me/app", 845, thirtyMinAgo, "draft")
	prFailed := seedArmedDraftPR(t, ae, forgeID, "me/app", 846, thirtyMinAgo, "draft")

	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'pending', head_sha = 'sha843' WHERE id = ?`, prQuota); err != nil {
		t.Fatal(err)
	}
	futureLimit := `{"claude":{"until":` + jsonInt64(now.Add(12*time.Hour).UnixMilli()) + `,"at":` + jsonInt64(now.Add(-2*time.Hour).UnixMilli()) + `}}`
	seedActiveBabysit(t, ae, prQuota, ae.admin.ID(), BabysitResting, "claude usage limit reached", fiveMinAgo, futureLimit)

	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'passed', head_sha = 'sha844', head_at = ? WHERE id = ?`, thirtyMinAgo, prAudit); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prAudit, ae.admin.ID(), BabysitWatching, "waiting on review audit", fiveMinAgo, "{}")
	// Failed audits normally keep to_sha='' with the audited commit SHA in ref.
	for i := range 2 {
		if _, err := ae.s.db.W.Exec(`
			INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, ref, to_sha, owner_id, status, created_at)
			VALUES (?, ?, 'me/app', 'pr', ?, 844, 'sha844', '', ?, 'failed', ?)`,
			ae.p.ID, forgeID, prAudit, ae.admin.ID(), now.Add(-time.Duration(25-i*5)*time.Minute).UnixMilli(),
		); err != nil {
			t.Fatal(err)
		}
	}

	// Unaddressed inline review_comments row with gate_open=0 (the common case when review_gate is off).
	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'passed', gate_open = 0, head_sha = 'sha845' WHERE id = ?`, prComment); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.Exec(`
		INSERT INTO review_comments(pr_id, kind, ext_id, author, bot, path, sha, body, verdict, created_at, updated_at, seen_at)
		VALUES (?, 'inline', 'rc-845-1', 'coderabbitai', 1, 'internal/core/foo.go', 'sha845', 'Nil pointer dereference', 'new', ?, ?, ?)`,
		prComment, thirtyMinAgo, thirtyMinAgo, thirtyMinAgo,
	); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prComment, ae.admin.ID(), BabysitWatching, "waiting for review comment fix", thirtyMinAgo, "{}")

	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'failed', ci_sha = 'sha846', head_sha = 'sha846' WHERE id = ?`, prFailed); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prFailed, ae.admin.ID(), BabysitWatching, "required check failed", thirtyMinAgo, "{}")

	stalls, _, projErr, _ = ae.s.collectUrgentPRStalls(ae.ctx, ae.p.ID, now, false)
	if projErr != nil {
		t.Fatal(projErr)
	}
	reasons := map[int]string{}
	for _, st := range stalls {
		reasons[st.Number] = st.Reason
	}
	for num, want := range map[int]string{
		843: "usage_limit_wait",
		844: "audit_retry_loop",
		845: "unaddressed_comment",
		846: "failed_check",
	} {
		if reasons[num] != want {
			t.Errorf("PR #%d reason = %q, want %q (all stalls: %+v)", num, reasons[num], want, stalls)
		}
	}

	// 3. Running CheckPeriodicReviews triggers an out-of-band incident admin
	//    review carrying urgent_pr_stalled signals, and creates ZERO human requests.
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].TriggerKind != PeriodicTriggerIncident {
		t.Fatalf("expected 1 incident run for stalled ci-urgent PRs, got %+v", runs)
	}
	detail, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, runs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Snapshot == nil || detail.Snapshot.Incident == nil {
		t.Fatalf("expected snapshot incident assessment on triggered run, got %+v", detail)
	}
	urgentSignals := 0
	for _, sig := range detail.Snapshot.Incident.Signals {
		if sig.Code == "urgent_pr_stalled" {
			urgentSignals++
		}
	}
	if urgentSignals != 4 {
		t.Fatalf("expected 4 urgent_pr_stalled incident signals, got %d (%+v)", urgentSignals, detail.Snapshot.Incident.Signals)
	}
	var reqCount int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE project_id = ?`, ae.p.ID).Scan(&reqCount); err != nil {
		t.Fatal(err)
	}
	if reqCount != 0 {
		t.Fatalf("stalled ci-urgent detection must not escalate/park human requests, got %d requests", reqCount)
	}
}

// TestPeriodicReviewUrgentPRStallCountsOnlyWhatHolds: a ci-urgent pull
// request whose babysitter watches with nothing owed is no stall. What the
// babysitter leaves undealt on purpose (a waived nitpick, a late minor bot
// finding, a copied finding outside the diff) and what an earlier head left
// behind (a failed CI result, the review gate's count) start no round and
// hold no merge, so they raise no unaddressed_comment or failed_check
// (audit 5351.1).
func TestPeriodicReviewUrgentPRStallCountsOnlyWhatHolds(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	ae.setClock(now)

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := ae.s.db.W.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	hourAgo := now.Add(-time.Hour).UnixMilli()
	thirtyMinAgo := now.Add(-30 * time.Minute).UnixMilli()

	// seed is an armed ci-urgent pull request, green on its head, whose
	// babysitter has watched for 30 minutes.
	seed := func(num int) (prID, babysitID int64) {
		t.Helper()
		sha := fmt.Sprintf("sha%d", num)
		prID = seedArmedDraftPR(t, ae, forgeID, "me/app", num, hourAgo, "open")
		exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'passed', ci_sha = ?, head_sha = ? WHERE id = ?`, sha, sha, prID)
		return prID, seedActiveBabysit(t, ae, prID, ae.admin.ID(), BabysitWatching, "waiting for checks", thirtyMinAgo, "{}")
	}
	comment := func(prID int64, kind, ext, path, body string, atMS int64) int64 {
		t.Helper()
		var id int64
		if err := ae.s.db.W.QueryRow(`
			INSERT INTO review_comments(pr_id, kind, ext_id, author, bot, path, sha, body, verdict, created_at, updated_at, seen_at)
			VALUES (?, ?, ?, 'coderabbitai', 1, ?, 'sha', ?, 'seen', ?, ?, ?) RETURNING id`,
			prID, kind, ext, path, body, atMS, atMS, atMS).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	waive := func(prID, commentID int64, body string) {
		t.Helper()
		exec(`INSERT INTO review_comment_scores(comment_id, pr_id, score, body_hash, waived_at, scored_at) VALUES (?, ?, 2, ?, ?, ?)`,
			commentID, prID, bodyHash(body), thirtyMinAgo, thirtyMinAgo)
	}

	// 901: a waived nitpick.
	prWaived, _ := seed(901)
	waive(prWaived, comment(prWaived, "inline", "rc-901", "a.go", "Nitpick: rename this", hourAgo), "Nitpick: rename this")

	// 902: a minor bot finding that came after the first comment round.
	prLate, bLate := seed(902)
	rounds, err := json.Marshal([]BabysitRound{{N: 1, SHA: "sha902", At: now.Add(-50 * time.Minute), Comments: []string{"c1"}, To: "runner"}})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE babysits SET rounds = ?, round = 1 WHERE id = ?`, string(rounds), bLate)
	comment(prLate, "inline", "rc-902", "a.go", "🟡 Minor: this could be simpler", now.Add(-40*time.Minute).UnixMilli())

	// 903: a copied finding on a file the pull request doesn't change, its
	// files kept for the head. 904: the same before the files are known,
	// which holds the merge (and is never asked of the forge here).
	files, err := json.Marshal(prFiles{Paths: []string{"internal/core/foo.go"}})
	if err != nil {
		t.Fatal(err)
	}
	prElsewhere, _ := seed(903)
	exec(`UPDATE pull_requests SET files = ?, files_sha = 'sha903' WHERE id = ?`, string(files), prElsewhere)
	comment(prElsewhere, "relayed", "rc-903", "vendor/other.go", "Possible nil dereference", hourAgo)
	prUnknown, _ := seed(904)
	exec(`UPDATE pull_requests SET files = ?, files_sha = 'older' WHERE id = ?`, string(files), prUnknown)
	comment(prUnknown, "relayed", "rc-904", "vendor/other.go", "Possible nil dereference", hourAgo)

	// 905: CI failed on an earlier head. 906: on this one.
	prStaleCI, _ := seed(905)
	exec(`UPDATE pull_requests SET ci_state = 'failed', ci_sha = 'older' WHERE id = ?`, prStaleCI)
	prFailedCI, _ := seed(906)
	exec(`UPDATE pull_requests SET ci_state = 'failed' WHERE id = ?`, prFailedCI)

	// 907: the review gate's count from an earlier head. 908: this head's.
	prStaleGate, _ := seed(907)
	exec(`UPDATE pull_requests SET gate_open = 2, gate_sha = 'older' WHERE id = ?`, prStaleGate)
	prGate, _ := seed(908)
	exec(`UPDATE pull_requests SET gate_open = 2, gate_sha = 'sha908' WHERE id = ?`, prGate)

	// 909: a waived nitpick beside a comment still owed an answer: one counts.
	prMixed, _ := seed(909)
	waive(prMixed, comment(prMixed, "inline", "rc-909a", "a.go", "Nitpick: rename this", hourAgo), "Nitpick: rename this")
	comment(prMixed, "inline", "rc-909b", "a.go", "Nil pointer dereference", hourAgo)

	// The stall check and the merge agree on what is still owed.
	for num, want := range map[int]int{901: 0, 902: 0, 903: 0, 909: 1} {
		pr, err := ae.s.prByID(ae.ctx, ae.s.db.R, map[int]int64{901: prWaived, 902: prLate, 903: prElsewhere, 909: prMixed}[num])
		if err != nil {
			t.Fatal(err)
		}
		undealt, err := ae.s.undealtComments(ae.ctx, pr)
		if err != nil {
			t.Fatal(err)
		}
		if len(undealt) != want {
			t.Errorf("PR #%d: %d comments hold its merge, want %d (%+v)", num, len(undealt), want, undealt)
		}
	}

	stalls, _, projErr, _ := ae.s.collectUrgentPRStalls(ae.ctx, ae.p.ID, now, false)
	if projErr != nil {
		t.Fatal(projErr)
	}
	got := map[int]periodicreview.UrgentPRStall{}
	for _, st := range stalls {
		got[st.Number] = st
	}
	for _, num := range []int{901, 902, 903, 905, 907} {
		if st, ok := got[num]; ok {
			t.Errorf("PR #%d owes nothing, but is a stall: %s (%s)", num, st.Reason, st.Detail)
		}
	}
	for num, want := range map[int]string{904: "unaddressed_comment", 906: "failed_check", 908: "unaddressed_comment", 909: "unaddressed_comment"} {
		if got[num].Reason != want {
			t.Errorf("PR #%d reason = %q, want %q (%+v)", num, got[num].Reason, want, got[num])
		}
	}
	if d := got[909].Detail; !strings.HasPrefix(d, "1 unaddressed review comment(s) ") {
		t.Errorf("PR #909 detail = %q, want the one comment still owed, not the waived nitpick", d)
	}
	if st := got[909]; st.GateOpen != 1 {
		t.Errorf("PR #909 gate_open = %d, want 1", st.GateOpen)
	}
}

func TestPeriodicReviewQuotaAndAuditHeadEdgeCases(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	ae.setClock(now)

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}

	twoHoursAgo := now.Add(-2 * time.Hour).UnixMilli()
	fortyMinAgo := now.Add(-40 * time.Minute).UnixMilli()
	fiveMinAgo := now.Add(-5 * time.Minute).UnixMilli()
	retainedLimit := `{"claude":{"until":` + jsonInt64(now.Add(24*time.Hour).UnixMilli()) + `,"at":` + jsonInt64(twoHoursAgo) + `}}`

	// 1. BabysitWatching dual-provider "quotas are full" with empty cli_limits -> detected as QuotaPaused + usage_limit_wait.
	prDual := seedArmedDraftPR(t, ae, forgeID, "me/app", 901, fortyMinAgo, "draft")
	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', head_sha = 'sha901' WHERE id = ?`, prDual); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prDual, ae.admin.ID(), BabysitWatching,
		"Robin's Claude Code and Antigravity quotas are full; the next round goes after 2h", fortyMinAgo, "{}")

	// 2. BabysitWorking queued round "held for Claude quota" -> detected as QuotaPaused + usage_limit_wait.
	prHeldWorking := seedArmedDraftPR(t, ae, forgeID, "me/app", 902, fortyMinAgo, "draft")
	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', head_sha = 'sha902' WHERE id = ?`, prHeldWorking); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prHeldWorking, ae.admin.ID(), BabysitWorking,
		"round 2: held for Claude quota (weekly guard; job #99)", fortyMinAgo, "{}")

	// 3. Non-quota BabysitResting (5m old) with retained 2h-old claude cli_limits -> NOT QuotaPaused, NOT usage_limit_wait.
	prNonQuotaRest := seedArmedDraftPR(t, ae, forgeID, "me/app", 903, fortyMinAgo, "draft")
	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'pending', head_sha = 'sha903' WHERE id = ?`, prNonQuotaRest); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prNonQuotaRest, ae.admin.ID(), BabysitResting,
		"resting after round 2", fiveMinAgo, retainedLimit)

	// 4. Stale earlier-head audits (to_sha='', ref='oldsha904') on a PR at head_sha='newsha904' -> NO false-positive audit_retry_loop.
	prNewHead := seedArmedDraftPR(t, ae, forgeID, "me/app", 904, fortyMinAgo, "draft")
	if _, err := ae.s.db.W.Exec(`UPDATE pull_requests SET labels = '["ci-urgent"]', ci_state = 'pending', head_sha = 'newsha904' WHERE id = ?`, prNewHead); err != nil {
		t.Fatal(err)
	}
	seedActiveBabysit(t, ae, prNewHead, ae.admin.ID(), BabysitWorking, "round 3 running on Antigravity", fiveMinAgo, retainedLimit)
	if _, err := ae.s.db.W.Exec(`
		INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, ref, to_sha, owner_id, status, retries, created_at)
		VALUES (?, ?, 'me/app', 'pr', ?, 904, 'oldsha904', '', ?, 'queued', 3, ?)`,
		ae.p.ID, forgeID, prNewHead, ae.admin.ID(), fortyMinAgo,
	); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := ae.s.db.W.Exec(`
			INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, ref, to_sha, owner_id, status, created_at)
			VALUES (?, ?, 'me/app', 'pr', ?, 904, 'oldsha904', '', ?, 'failed', ?)`,
			ae.p.ID, forgeID, prNewHead, ae.admin.ID(), fortyMinAgo,
		); err != nil {
			t.Fatal(err)
		}
	}

	bh, err := ae.s.collectBabysitterHealth(ae.ctx, ae.p.ID, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if bh.QuotaPaused != 2 {
		t.Fatalf("expected exactly 2 QuotaPaused (dual-provider watching + held working), got %+v", bh)
	}
	if !slices.Contains(bh.PausedCLIs, claudeCLI) || !slices.Contains(bh.PausedCLIs, assessorCLI) {
		t.Fatalf("expected both claude and antigravity in PausedCLIs, got %v", bh.PausedCLIs)
	}

	stalls, _, projErr, _ := ae.s.collectUrgentPRStalls(ae.ctx, ae.p.ID, now, false)
	if projErr != nil {
		t.Fatal(projErr)
	}
	reasons := map[int]string{}
	for _, st := range stalls {
		reasons[st.Number] = st.Reason
	}
	if reasons[901] != "usage_limit_wait" || reasons[902] != "usage_limit_wait" {
		t.Fatalf("expected #901 and #902 as usage_limit_wait, got %+v", stalls)
	}
	if _, bad := reasons[903]; bad {
		t.Fatalf("non-quota 5m resting PR #903 with retained cli_limits must not stall, got %+v", stalls)
	}
	if _, bad := reasons[904]; bad {
		t.Fatalf("PR #904 with stale earlier-head audits must not false-alarm, got %+v", stalls)
	}
}

func jsonInt64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// A focused incident run is never a delta baseline, including for the
// project-wide baseline (no cadence) that `wp report health` uses (WP-2568).
func TestLatestPeriodicSnapshotSkipsIncidentRunsWithoutCadence(t *testing.T) {
	ae := newAgentEnv(t)
	insert := func(kind string, startedAt int64, key string) {
		t.Helper()
		snap := fmt.Sprintf(`{"project_key":%q,"captured_at":%q}`, ae.p.Key, time.UnixMilli(startedAt).UTC().Format(time.RFC3339))
		if _, err := ae.s.db.W.Exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, snapshot_json, started_at)
			VALUES (?, 'daily', ?, ?, 'done', 0, ?, ?)`, ae.p.ID, key, kind, snap, startedAt); err != nil {
			t.Fatal(err)
		}
	}
	at := func(day int) int64 { return time.Date(2026, 10, day, 7, 0, 0, 0, time.UTC).UnixMilli() }
	insert("scheduled", at(1), "2026-10-01")
	insert(periodicreview.TriggerIncident, at(2), "incident-1")
	snap := ae.s.latestPeriodicSnapshot(ae.ctx, ae.p.ID, "", false)
	if snap == nil || snap.CapturedAt.UnixMilli() != at(1) {
		t.Fatalf("project-wide baseline = %+v, want the scheduled run, not the incident run", snap)
	}
}
