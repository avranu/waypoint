package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// seedClaudeOverPace inserts a seven_day Claude quota sample that places the
// user in phase=over (60% used with 4.4 days left ≈ 37% even pace, 23 points
// ahead vs the default 15-point week_ahead limit).
func seedClaudeOverPace(t *testing.T, s *Service, uid int64, now time.Time) {
	t.Helper()
	resetsAt := now.Add(4*24*time.Hour + 10*time.Hour)
	if _, err := s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		uid, now.UnixMilli(), QuotaPoolClaude, "seven_day", 60.0, resetsAt.UnixMilli(), "laptop"); err != nil {
		t.Fatal(err)
	}
}

// seedGuardHold installs an active live quota guard hold for uid until until.
func seedGuardHold(t *testing.T, s *Service, uid int64, now, until time.Time, reason string) {
	t.Helper()
	raw, err := json.Marshal(&guardWatch{
		Hold: &GuardHold{
			Rule:   GuardRuleBurst,
			Reason: reason,
			Since:  now.Add(-5 * time.Minute),
			Until:  until,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.W.Exec(`INSERT INTO quota_guard_state(user_id, state) VALUES (?, ?) ON CONFLICT(user_id) DO UPDATE SET state = excluded.state`,
		uid, string(raw)); err != nil {
		t.Fatal(err)
	}
}

// TestBabysitClaudeQuotaOverPaceHoldsAndResumesOnClear proves that when weekly
// Claude quota is in phase=over (quotaPaused), an automated Claude babysit
// round is NOT dispatched, rests cleanly with human-readable status across
// babysit status / PR readiness notes / CI line, does not count against round
// limits, never leaks quota text to agent sessions (WP-2396), and resumes
// automatically once a fresh quota reading clears the pause.
func TestBabysitClaudeQuotaOverPaceHoldsAndResumesOnClear(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()
	seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	be.ci(pr.HeadSHA, CheckFailed)

	// Must NOT dispatch a Claude runner job while phase=over.
	if jobs := be.jobs(); len(jobs) != 0 {
		t.Fatalf("dispatched %d runner jobs while Claude quota is in phase=over: %v", len(jobs), jobs)
	}
	b := be.babysit()
	if b.State != BabysitResting {
		t.Fatalf("babysit state = %q, want %q (wait=%q)", b.State, BabysitResting, b.Wait)
	}
	if !strings.HasPrefix(b.Wait, babysitQuotaWaitPrefix) || !strings.Contains(b.Wait, "ahead of an even pace") || !strings.Contains(b.Wait, "next check at ") {
		t.Fatalf("babysit wait = %q, want quota hold reason and next check time", b.Wait)
	}
	if b.Round != 0 || len(b.Rounds) != 0 || b.JobID != 0 {
		t.Fatalf("quota hold burned round state: round=%d rounds=%d job=%d", b.Round, len(b.Rounds), b.JobID)
	}
	firstSince := b.WaitSince

	// Surface cleanly in PRReadiness notes (wp pr show) and CILine (wp report ci line).
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rd.Notes, "\n"), babysitQuotaWaitPrefix) {
		t.Fatalf("PRReadiness.Notes = %v, want Claude quota rest note", rd.Notes)
	}
	lineRep, err := be.s.CILine(be.ctx, be.admin, CILineInput{Repo: pr.Repo})
	if err != nil {
		t.Fatal(err)
	}
	foundLine := false
	for _, l := range lineRep.Lines {
		for _, e := range l.Armed {
			if e.Number == pr.Number && e.Babysit == BabysitResting && strings.HasPrefix(e.Wait, babysitQuotaWaitPrefix) {
				foundLine = true
			}
		}
	}
	if !foundLine {
		t.Fatalf("CILine did not surface resting Claude quota wait: %+v", lineRep.Lines)
	}

	// Repeated sweeps while still held must not dispatch or reset WaitSince.
	be.setClock(be.clockNow().Add(5 * time.Minute))
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if jobs := be.jobs(); len(jobs) != 0 {
		t.Fatalf("second sweep dispatched %d jobs while still held", len(jobs))
	}
	b = be.babysit()
	if !b.WaitSince.Equal(firstSince) {
		t.Fatalf("WaitSince drifted from %v to %v while continuously quota-held", firstSince, b.WaitSince)
	}

	// Never send quota/guard messages to the agent session (WP-2396).
	var leaked int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND (lower(body) LIKE '%quota%' OR lower(body) LIKE '%guard%')`, be.agent.Session).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("found %d session messages mentioning quota/guard (WP-2396 violation)", leaked)
	}

	// Fresh quota reading clears the pause -> RecordQuota automatically wakes
	// the resting babysit and dispatches the Claude round.
	be.setClock(be.clockNow().Add(2 * time.Minute))
	cur := be.clockNow()
	if _, err := be.s.db.W.Exec(`UPDATE runners SET last_seen_at = ?`, cur.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "laptop",
		Pool:     QuotaPoolClaude,
		Session:  "cli-1",
		SevenDay: &QuotaWindow{Percent: 20, ResetsAt: cur.Add(6 * 24 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("after quota cleared, dispatched jobs = %d, want 1 (babysit=%+v)", len(jobs), be.babysit())
	}
	b = be.babysit()
	if b.State != BabysitWorking || b.Round != 1 || b.JobID != jobs[0] {
		t.Fatalf("after resume, babysit = state:%q round:%d job:%d, want working round 1 job %d", b.State, b.Round, b.JobID, jobs[0])
	}
	// Verify dispatched round prompt never mentions quota or guard (WP-2396).
	aj := be.jobInput(jobs[0])
	if strings.Contains(strings.ToLower(aj.Prompt), "quota") || strings.Contains(strings.ToLower(aj.Prompt), "quota guard") {
		t.Fatalf("dispatched babysit prompt mentioned quota/guard: %q", excerpt(aj.Prompt, 300))
	}
}

// TestBabysitLiveGuardHoldBlocksAndLiftResumes proves that an active live quota
// guard hold blocks automated Claude babysit rounds even when quotaOffUntil is
// set, and LiftQuotaGuard automatically wakes and dispatches the round.
func TestBabysitLiveGuardHoldBlocksAndLiftResumes(t *testing.T) {
	be := newBabysitEnv(t)
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()
	seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(time.Hour), "automation spent $80 in the last hour, over the guard's $60 line")

	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	be.ci(pr.HeadSHA, CheckFailed)

	if jobs := be.jobs(); len(jobs) != 0 {
		t.Fatalf("dispatched %d jobs during active live quota guard hold", len(jobs))
	}
	b := be.babysit()
	if b.State != BabysitResting || !strings.HasPrefix(b.Wait, babysitQuotaWaitPrefix) || !strings.Contains(b.Wait, "quota guard") {
		t.Fatalf("babysit = (%q, %q), want resting on quota guard hold", b.State, b.Wait)
	}

	// Setting quotaOffUntil does not bypass an active live guard hold.
	offUntil := be.clockNow().Add(2 * time.Hour)
	if _, err := be.s.SetAutopilot(be.ctx, be.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
		t.Fatal(err)
	}
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if jobs := be.jobs(); len(jobs) != 0 {
		t.Fatalf("quotaOffUntil bypassed live guard hold: jobs=%v", jobs)
	}

	// Lifting the guard hold automatically wakes the babysit and dispatches.
	if _, err := be.s.LiftQuotaGuard(be.ctx, be.admin, "2h"); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if jobs := be.jobs(); len(jobs) != 1 {
		t.Fatalf("after LiftQuotaGuard, dispatched jobs = %d, want 1 (babysit=%+v)", len(jobs), be.babysit())
	}
}

// TestBabysitQuotaOffUntilOverridesQuotaPaused proves that turning quota limits
// off (quotaOffUntil) resumes a babysit resting on quotaPaused immediately.
func TestBabysitQuotaOffUntilOverridesQuotaPaused(t *testing.T) {
	be := newBabysitEnv(t)
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()
	seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	be.ci(pr.HeadSHA, CheckFailed)

	if len(be.jobs()) != 0 || be.babysit().State != BabysitResting {
		t.Fatalf("expected resting with 0 jobs, got state=%q jobs=%v", be.babysit().State, be.jobs())
	}

	offUntil := be.clockNow().Add(2 * time.Hour)
	if _, err := be.s.SetAutopilot(be.ctx, be.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if len(be.jobs()) != 1 {
		t.Fatalf("after setting quotaOffUntil, dispatched jobs = %d, want 1 (babysit=%+v)", len(be.jobs()), be.babysit())
	}
}

// The stale babysit watchdog leaves a babysit resting for Claude quota alone,
// and still sends the assessor to a stale needs_person one while the hold is
// on: the assessor runs on Antigravity.
func TestWatchdogUnderQuotaHold(t *testing.T) {
	t.Run("quota-resting babysit is untouched by watchdog", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

		pr := be.open()
		be.start(pr)
		be.ci(pr.HeadSHA, CheckFailed)
		be.rested(8 * time.Hour)
		be.revive()

		if len(be.jobs()) != 0 {
			t.Fatalf("watchdog fired %d job(s) on a quota-resting babysit", len(be.jobs()))
		}
		if b := be.babysit(); b.State != BabysitResting || !strings.HasPrefix(b.Wait, babysitQuotaWaitPrefix) {
			t.Fatalf("watchdog altered quota-resting babysit: state=%q wait=%q", b.State, b.Wait)
		}
	})

	t.Run("stale needs_person gets the Antigravity assessor", func(t *testing.T) {
		be := startRested(t, BabysitNeedsPerson, "a round found nothing it could change", 7*time.Hour)
		now := be.clockNow()
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)
		seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(time.Hour), "burst hold")

		be.revive()
		jobs, b := be.jobs(), be.babysit()
		if len(jobs) != 1 || len(b.Rounds) != 1 || !b.Rounds[0].Assessor {
			t.Fatalf("no assessor round under a Claude hold: jobs=%v babysit=%+v", jobs, b)
		}
		if in := be.jobInput(jobs[0]); in.CLI != assessorCLI || in.Model != assessorModel {
			t.Fatalf("job = %s %s, want the assessor's", in.CLI, in.Model)
		}
	})
}

// TestRunnerClaimHoldsAutomatedClaudeJobsAllowsManualAndNonClaude proves that
// queued automated Claude runner jobs (agent/review/audit, source != "manual")
// are held at claim time while quotaPaused or guardHoldFor is active, without
// head-of-line blocking manual Claude jobs or non-Claude jobs (antigravity),
// and claim cleanly once quota clears or guard is lifted.
func TestRunnerClaimHoldsAutomatedClaudeJobsAllowsManualAndNonClaude(t *testing.T) {
	e := newEnv(t)
	proj := e.project(e.admin, "App", "kanban")
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	e.setClock(now)
	yes := true
	r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:     "box",
		Hostname: "box",
		OS:       "linux",
		Arch:     "amd64",
		MaxJobs:  4,
		Features: []string{FeatureConfine, FeatureAudit},
		CLIs: []RunnerCLI{
			{Name: "claude", Version: "2.1", SignedIn: &yes},
			{Name: "antigravity", Version: "1.0", SignedIn: &yes},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if _, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero}); err != nil {
		t.Fatal(err)
	}

	rawJob := func(cli string, ro bool) json.RawMessage {
		in := AgentJob{CLI: cli, Model: "sonnet", Prompt: "work", Repo: "https://git.example/me/app.git", Base: "main"}
		if ro {
			in.ReadOnly = true
			in.Permission = AgentRead
		} else {
			in.Permission = AgentEditRun
		}
		b, _ := json.Marshal(in)
		return b
	}

	autoAgent, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: e.admin.User.ID, Input: rawJob("claude", false), Source: babysitSource, SourceID: 1, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	autoAudit, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawJob("claude", true), Source: auditSource, SourceID: 1, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	autoAG, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: e.admin.User.ID, Input: rawJob("antigravity", false), Source: babysitSource, SourceID: 2, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	manualClaude, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{
		Kind: JobAgent, OwnerID: e.admin.User.ID, Input: rawJob("claude", false), Source: "manual", ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Put owner's Claude quota into phase=over.
	seedClaudeOverPace(t, e.s, e.admin.User.ID, now)

	// Queued automated Claude job clearly explains it is held for Claude quota.
	info, err := e.s.GetRunnerJob(e.ctx, e.admin, autoAgent.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(info.Waiting, "Held for Claude quota:") {
		t.Fatalf("autoAgent.Waiting = %q, want Claude quota hold reason", info.Waiting)
	}

	// Polling must claim ONLY the Antigravity job and the manual Claude job;
	// both automated Claude jobs must remain queued and unclaimed.
	claimed := map[int64]bool{}
	for range 3 {
		work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work.Job != nil {
			claimed[work.Job.ID] = true
		}
	}
	if !claimed[autoAG.ID] || !claimed[manualClaude.ID] {
		t.Fatalf("expected antigravity (%d) and manual claude (%d) to claim; got %v", autoAG.ID, manualClaude.ID, claimed)
	}
	if claimed[autoAgent.ID] || claimed[autoAudit.ID] {
		t.Fatalf("automated Claude jobs claimed while phase=over: %v (agent=%d audit=%d)", claimed, autoAgent.ID, autoAudit.ID)
	}

	// Activate live guard hold and turn quotaOffUntil on -> guard still holds automated Claude jobs.
	seedGuardHold(t, e.s, e.admin.User.ID, now, now.Add(time.Hour), "burst hold")
	offUntil := now.Add(2 * time.Hour)
	if _, err := e.s.SetAutopilot(e.ctx, e.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
		t.Fatal(err)
	}
	work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if work.Job != nil {
		t.Fatalf("automated Claude job #%d claimed during active live guard hold", work.Job.ID)
	}

	// Lifting guard hold (with quotaOffUntil still active) immediately unblocks both automated Claude jobs.
	if _, err := e.s.LiftQuotaGuard(e.ctx, e.admin, "2h"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work.Job == nil {
			t.Fatalf("expected automated Claude job to claim after guard lifted; claimed=%v", claimed)
		}
		claimed[work.Job.ID] = true
	}
	if !claimed[autoAgent.ID] || !claimed[autoAudit.ID] {
		t.Fatalf("after guard lift, missing automated Claude claims: %v", claimed)
	}
}

// TestLocalAuditFallbackBlockedUnderClaudeQuotaHold proves that when gateway
// audits fail, localAuditFallbackAllowed refuses to fall back to claude/sonnet
// while Claude quota is in phase=over or under a live guard hold (with a
// healthy-quota control asserting the same fixture IS allowed).
func TestLocalAuditFallbackBlockedUnderClaudeQuotaHold(t *testing.T) {
	se := newShipEnv(t, "github")
	taskGateway(t, se.s)
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	se.setClock(now)
	yes := true
	se.runner(se.admin, "box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	repo := &stepRepo{Forge: se.f, Repo: "me/app"}
	chain := se.s.resolvedAuditChain(se.ctx)
	a := &CodeAudit{
		ID:        1,
		projectID: se.p.ID,
		forgeID:   se.f.ID,
		ownerID:   se.admin.User.ID,
		Repo:      "me/app",
		Models:    auditModelNames(chain),
		chain:     chain,
	}

	// Control: with healthy Claude quota, local fallback IS allowed.
	if !se.s.localAuditFallbackAllowed(se.ctx, a, repo, "") {
		t.Fatal("control failed: localAuditFallbackAllowed = false with healthy Claude quota")
	}

	// With Claude quota in phase=over, local fallback to claude/sonnet is refused.
	seedClaudeOverPace(t, se.s, se.admin.User.ID, now)
	if se.s.localAuditFallbackAllowed(se.ctx, a, repo, "") {
		t.Fatal("localAuditFallbackAllowed = true while Claude quota is in phase=over")
	}

	// With quotaOffUntil set, fallback is allowed again unless guard hold is active.
	offUntil := now.Add(2 * time.Hour)
	if _, err := se.s.SetAutopilot(se.ctx, se.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
		t.Fatal(err)
	}
	if !se.s.localAuditFallbackAllowed(se.ctx, a, repo, "") {
		t.Fatal("localAuditFallbackAllowed = false after quotaOffUntil override")
	}

	seedGuardHold(t, se.s, se.admin.User.ID, now, now.Add(time.Hour), "burst hold")
	if se.s.localAuditFallbackAllowed(se.ctx, a, repo, "") {
		t.Fatal("localAuditFallbackAllowed = true during active live quota guard hold")
	}
}

// TestQuotaReviewAuditFindingsTDD covers all confirmed findings from Audit #4727:
//   - 4727.4: projectID == 0 honors owner's saved default limits (not only built-ins)
//   - 4727.5: babysitQuotaHold and dispatchRound resolve the same project on multi-project repos
//   - 4727.6: planFirstHeadPRAudits skips held Claude models when picking firstFam/secondChain
//   - 4727.8: CheckRunners does not expire queued automated Claude jobs while held by Claude quota
//   - 4727.9: early-round Claude quota hold surfaces in PRReadiness.Notes and wakes on RecordQuota
//   - 4727.12–4727.20 & 4727.23: JobReview hold, expiry boundaries, in-tx claim race, frontRoundsWithQuota,
//     runnerAttempt hold, advanceAuditNow skip, babysitHasIt WP-2396 guard, jobsAhead skip,
//     SetQuotaGuard(Off) wake, BabysitStatus, non-Claude no-runner handover, and doctor headline.
func TestQuotaReviewAuditFindingsTDD(t *testing.T) {
	t.Run("4727.4 projectless jobs honor owner saved defaults", func(t *testing.T) {
		e := newEnv(t)
		now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
		e.setClock(now)
		// Owner raises week_ahead default to 30 points (over built-in 15).
		if _, err := e.s.SetAutopilot(e.ctx, e.admin, "", AutopilotSettingInput{
			Merge:  true,
			Limits: AutopilotLimits{WeekAhead: ptrOf(30.0)},
		}); err != nil {
			t.Fatal(err)
		}
		// 60% vs ~37% even pace = ~23 points ahead: over built-in 15, under owner's 30!
		seedClaudeOverPace(t, e.s, e.admin.User.ID, now)
		h, err := e.s.claudeQuotaHoldFor(e.ctx, e.s.db.R, e.admin.User.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if h != nil {
			t.Fatalf("projectID=0 ignored owner's saved week_ahead=30 default and returned hold: %+v", h)
		}

		// Owner tightens week_ahead default to 5 points -> 23 ahead MUST hold.
		if _, err := e.s.SetAutopilot(e.ctx, e.admin, "", AutopilotSettingInput{
			Merge:  true,
			Limits: AutopilotLimits{WeekAhead: ptrOf(5.0)},
		}); err != nil {
			t.Fatal(err)
		}
		h, err = e.s.claudeQuotaHoldFor(e.ctx, e.s.db.R, e.admin.User.ID, 0)
		if err != nil || h == nil {
			t.Fatalf("projectID=0 did not hold under owner's saved week_ahead=5 default: hold=%+v err=%v", h, err)
		}
	})

	t.Run("4727.5 multi-project repo resolves quota project consistently", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 15, 16, 30, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		// Attach me/app to a second project B with a higher ID.
		projB := be.project(be.admin, "Beta", "kanban")
		if _, err := be.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, ?)`, projB.ID, be.f.ID, "me/app", now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		// Attached project (lower ID = be.p) allows week_ahead=30 (NOT held at 23 ahead),
		// while projB keeps week_ahead=5 (HELD at 23 ahead).
		if _, err := be.s.SetAutopilot(be.ctx, be.admin, be.p.Key, AutopilotSettingInput{
			Merge:  true,
			Limits: AutopilotLimits{WeekAhead: ptrOf(30.0)},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.SetAutopilot(be.ctx, be.admin, projB.Key, AutopilotSettingInput{
			Merge:  true,
			Limits: AutopilotLimits{WeekAhead: ptrOf(5.0)},
		}); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)
		pr := be.open()
		b := &Babysit{ID: 1, PRID: pr.ID, ownerID: be.admin.User.ID, ownerProject: projB.ID}
		h, err := be.s.babysitQuotaHold(be.ctx, b, pr)
		if err != nil {
			t.Fatal(err)
		}
		// attachedProject (be.p, matching EnqueueRunnerJob) allows week_ahead=30, so
		// babysitQuotaHold MUST agree with dispatchRound and return nil.
		if h != nil {
			t.Fatalf("babysitQuotaHold disagreed with attachedProject (dispatchRound/EnqueueRunnerJob): got hold=%+v", h)
		}
	})

	t.Run("4727.8 CheckRunners does not expire quota-held automated Claude jobs after 24h", func(t *testing.T) {
		e := newEnv(t)
		proj := e.project(e.admin, "Exp", "kanban")
		now := time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)
		e.setClock(now)
		yes := true
		r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
			Name: "box", Hostname: "box", OS: "linux", Arch: "amd64", MaxJobs: 2,
			Features: []string{FeatureConfine, FeatureAudit},
			CLIs:     []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "audit", Repo: "https://git.example/me/app.git", Base: "main", ReadOnly: true, Permission: AgentRead})
		autoJob, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: e.admin.User.ID, Input: raw, Source: auditSource, SourceID: 99, ProjectID: proj.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		// The audit that waits for the job: one nothing waits for does expire
		// (TestQuotaHeldJobExpiry).
		forge, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("github"), Name: str("GH"), BaseURL: str("https://git.example")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.db.W.Exec(`INSERT INTO code_audits(id, project_id, forge_id, repo, target, status, job_id, owner_id, created_at) VALUES (99, ?, ?, 'me/app', 'repo', 'running', ?, ?, ?)`,
			proj.ID, forge.ID, autoJob.ID, e.admin.User.ID, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		manualJob, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{
			Kind: JobAgent, OwnerID: e.admin.User.ID, Input: raw, Source: "manual", ProjectID: proj.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = r
		// Advance 25h (> runnerQueuedFor) while Claude quota is still held.
		later := now.Add(25 * time.Hour)
		e.setClock(later)
		seedClaudeOverPace(t, e.s, e.admin.User.ID, later)
		e.s.CheckRunners(e.ctx)

		gotAuto, err := e.s.GetRunnerJob(e.ctx, e.admin, autoJob.ID, -1)
		if err != nil {
			t.Fatal(err)
		}
		if gotAuto.State != "queued" {
			t.Fatalf("quota-held automated Claude job expired prematurely: state=%q err=%q", gotAuto.State, gotAuto.Error)
		}
		gotManual, err := e.s.GetRunnerJob(e.ctx, e.admin, manualJob.ID, -1)
		if err != nil {
			t.Fatal(err)
		}
		if gotManual.State != "expired" {
			t.Fatalf("non-held manual job state = %q, want expired after 25h", gotManual.State)
		}
	})

	t.Run("4727.9 early-round quota hold surfaces in readiness notes and wakes on RecordQuota", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

		pr := be.open()
		be.start(pr)
		// Add a review comment while CI is still pending so earlyRound fires and holds for Claude quota.
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckPending})
		be.sg.setNotes(PRNote{Kind: "comment", ID: "c1", Author: "alice", Body: "Please handle nil", At: now})
		be.poll()
		be.s.Wait()
		be.s.babysitStep(be.ctx, pr.ID, true)
		be.s.Wait()

		b := be.babysit()
		if b.State != BabysitWatching || !isBabysitQuotaWait(b.Wait) {
			t.Fatalf("early-round quota hold = (%q, %q), want watching with quota hold text", b.State, b.Wait)
		}
		if len(be.jobs()) != 0 {
			t.Fatalf("early round dispatched %d jobs while held", len(be.jobs()))
		}
		rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(rd.Notes, "\n"), babysitQuotaWaitPrefix) {
			t.Fatalf("PRReadiness.Notes = %v, want early-round Claude quota hold note", rd.Notes)
		}

		// RecordQuota clearing Claude quota must immediately wake the Watching early-round babysit.
		be.setClock(be.clockNow().Add(time.Minute))
		cur := be.clockNow()
		if _, err := be.s.db.W.Exec(`UPDATE runners SET last_seen_at = ?`, cur.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
			Machine: "laptop", Pool: QuotaPoolClaude, Session: "cli-1",
			SevenDay: &QuotaWindow{Percent: 10, ResetsAt: cur.Add(6 * 24 * time.Hour).UnixMilli()},
		}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if len(be.jobs()) != 1 {
			t.Fatalf("after RecordQuota cleared, early-round babysit did not wake and dispatch: jobs=%d state=%q wait=%q", len(be.jobs()), be.babysit().State, be.babysit().Wait)
		}
	})

	t.Run("4727.6 planFirstHeadPRAudits skips held Claude model when choosing firstFam", func(t *testing.T) {
		se := newShipEnv(t, "github")
		now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC)
		se.setClock(now)
		yes := true
		se.runner(se.admin, "box", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureConfine}
			r.CLIs = []RunnerCLI{
				{Name: "claude", Version: "2.1", SignedIn: &yes},
				{Name: "cursor", Version: "1.0", SignedIn: &yes},
				{Name: "codex", Version: "1.0", SignedIn: &yes},
			}
		})
		// Configure chain starting with claude/sonnet followed by cursor/grok and codex/gpt-5.
		models := []string{"claude/sonnet", "cursor/grok-4.7-high", "codex/gpt-5"}
		if _, err := se.s.SetAuditModelSettings(se.ctx, se.admin, AuditModelSettingsInput{
			Models: &models,
		}); err != nil {
			t.Fatal(err)
		}
		// Put Claude quota into phase=over: planner must skip claude/sonnet so
		// firstFam is grok (not claude), preventing secondChain from picking
		// cursor/grok-4.7-high (which would duplicate Audit 1's effective family).
		seedClaudeOverPace(t, se.s, se.admin.User.ID, now)
		pr := &PullRequest{ID: 7, ForgeID: se.f.ID, Repo: "me/app", Number: 7, HeadSHA: "abcdef123456"}
		firstIn := AuditInput{Project: se.p.Key, Repo: "me/app", Target: "pr", Ref: "7"}
		_, sec := se.s.planFirstHeadPRAudits(se.ctx, pr, se.admin.User.ID, firstIn, pipeline.MultiModelConfig{}, false)
		if sec == nil {
			t.Fatal("expected second audit (codex/gpt-5) to be planned alongside cursor/grok")
		}
		for _, m := range sec.chain {
			if strings.EqualFold(m.CLI, "claude") {
				t.Fatalf("second audit chain included held claude model: %+v", sec.chain)
			}
			if modelFamilyOf(auditModelName(m)) == "grok" {
				t.Fatalf("second audit chain duplicated Audit 1's effective grok family after held claude skip: %+v", sec.chain)
			}
		}
	})

	t.Run("4727.23 doctorBottleneck attributes quota-held queued round to Claude quota", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
		d := &CIDoctor{
			Lines: []CILine{{
				Repo: "me/app", Base: "main", Moving: 2,
				Front: &CILinePR{
					Number: 7,
					Queued: &CIQueuedRound{
						Since: now.Add(-2 * time.Hour),
						For:   int64((2 * time.Hour).Seconds()),
						Why:   "Held for Claude quota: the week's quota is at 60%, 23 points ahead of an even pace; next check at 23:00 UTC.",
					},
				},
			}},
		}
		doctorBottleneck(d)
		if d.Bottleneck.Kind != "quota" || !strings.HasPrefix(d.Bottleneck.Summary, "Claude quota:") {
			t.Fatalf("doctorBottleneck = (%q, %q), want kind=quota and 'Claude quota:' headline", d.Bottleneck.Kind, d.Bottleneck.Summary)
		}
	})

	t.Run("4727.12-4727.20 coverage: JobReview, expiry, in-tx race, frontRounds, runnerAttempt, advanceAuditNow, babysitHasIt, jobsAhead, guard Off, BabysitStatus, held no-runner", func(t *testing.T) {
		// 1. JobReview + jobsAhead skip + expiry boundaries + in-tx claim race.
		e := newEnv(t)
		proj := e.project(e.admin, "Cov", "kanban")
		now := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
		e.setClock(now)
		yes := true
		r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
			Name: "box", Hostname: "box", OS: "linux", Arch: "amd64", MaxJobs: 4,
			Features: []string{FeatureConfine, FeatureAudit},
			CLIs: []RunnerCLI{
				{Name: "claude", Version: "2.1", SignedIn: &yes},
				{Name: "antigravity", Version: "1.0", SignedIn: &yes},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		zero := 0.0
		if _, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero}); err != nil {
			t.Fatal(err)
		}
		rawReview, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "rev", Repo: "https://git.example/me/app.git", Base: "main", ReadOnly: true, Permission: AgentRead})
		rawManual, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "man", Repo: "https://git.example/me/app.git", Base: "main", Permission: AgentEditRun})
		revJob, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
			Kind: JobReview, OwnerID: e.admin.User.ID, Input: rawReview, Source: "bot_run", SourceID: 1, ProjectID: proj.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		manJob, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{
			Kind: JobAgent, OwnerID: e.admin.User.ID, Input: rawManual, Source: "manual", ProjectID: proj.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Seed guard hold expiring in 1h.
		seedGuardHold(t, e.s, e.admin.User.ID, now, now.Add(time.Hour), "burst hold")
		// jobsAhead for manual job must skip the held automated JobReview ahead of it (4727.18).
		manInfo, err := e.s.GetRunnerJob(e.ctx, e.admin, manJob.ID, -1)
		if err != nil {
			t.Fatal(err)
		}
		if ahead := e.s.aheadOf(e.ctx, manInfo); ahead != 0 {
			t.Fatalf("aheadOf(manual) with held Claude JobReview ahead = %d, want 0", ahead)
		}
		// Claim skips held JobReview and takes manual job; next poll returns nil (4727.13).
		w1, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w1.Job == nil || w1.Job.ID != manJob.ID {
			t.Fatalf("first claim = %+v, %v; want manual job %d", w1, err, manJob.ID)
		}
		w2, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w2.Job != nil {
			t.Fatalf("held JobReview claimed during guard hold: %+v, %v", w2, err)
		}
		// Advance clock past guard hold Until -> expiry boundary clears hold; now inject a fresh
		// quota hold in claimBeforeWrite to test the in-tx jobQuotaHeldQ race recheck (4727.14).
		expired := now.Add(61 * time.Minute)
		e.setClock(expired)
		if _, err := e.s.db.W.Exec(`UPDATE runners SET last_seen_at = ?`, expired.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		firedRace := false
		e.s.runners.claimBeforeWrite = func(attempt int) {
			if attempt == 0 {
				firedRace = true
				seedGuardHold(t, e.s, e.admin.User.ID, expired, expired.Add(time.Hour), "race hold")
			}
		}
		wRace, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		e.s.runners.claimBeforeWrite = nil
		if err != nil || !firedRace || wRace.Job != nil {
			t.Fatalf("in-tx quota hold race failed: fired=%v job=%+v err=%v", firedRace, wRace, err)
		}
		// Advance past race hold Until -> JobReview claims cleanly (expiry boundary, 4727.13).
		afterRace := expired.Add(61 * time.Minute)
		e.setClock(afterRace)
		if _, err := e.s.db.W.Exec(`UPDATE runners SET last_seen_at = ?`, afterRace.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		w3, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w3.Job == nil || w3.Job.ID != revJob.ID {
			t.Fatalf("after guard expiry, JobReview not claimed: %+v, %v", w3, err)
		}

		// 2. runnerAttempt returns unavailable under Claude quota hold (4727.15).
		seedClaudeOverPace(t, e.s, e.admin.User.ID, afterRace)
		sc := &runnerScope{owner: e.admin.User.ID, projectID: proj.ID, repo: "https://git.example/me/app.git", base: "main", runID: 1, attempt: 1}
		_, att, rerr := e.s.runnerAttempt(withRunnerScope(e.ctx, sc), ChainModel{CLI: "claude", Model: "sonnet"}, "sys", "prompt", nil, nil, time.Minute)
		if rerr == nil || att.Outcome != "unavailable" || !strings.Contains(att.Error, "Claude quota is held") {
			t.Fatalf("runnerAttempt under quota hold = (%+v, %v), want unavailable Claude quota is held", att, rerr)
		}

		// 3. quotaOffUntil expiry boundary (4727.13).
		offUntil := afterRace.Add(10 * time.Minute)
		if _, err := e.s.SetAutopilot(e.ctx, e.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
			t.Fatal(err)
		}
		if h, _ := e.s.claudeQuotaHoldFor(e.ctx, e.s.db.R, e.admin.User.ID, proj.ID); h != nil {
			t.Fatalf("before quotaOffUntil expiry, got hold=%+v", h)
		}
		e.setClock(offUntil.Add(time.Minute))
		if h, _ := e.s.claudeQuotaHoldFor(e.ctx, e.s.db.R, e.admin.User.ID, proj.ID); h == nil {
			t.Fatal("after quotaOffUntil expired, expected quota hold to resume")
		}

		// 4. BabysitStatus, babysitHasIt (WP-2396), SetQuotaGuard(Off) wake, and frontRoundsWithQuota (4727.14, 4727.17, 4727.19, 4727.20).
		be := newBabysitEnv(t)
		bNow := time.Date(2026, 12, 15, 22, 0, 0, 0, time.UTC)
		be.setClock(bNow)
		be.runnerOnline()
		seedGuardHold(t, be.s, be.admin.User.ID, bNow, bNow.Add(time.Hour), "burst hold")
		pr := be.open()
		be.start(pr)
		be.ci(pr.HeadSHA, CheckFailed)

		// BabysitStatus exposes the quota wait text (4727.20).
		view, err := be.s.BabysitStatus(be.ctx, be.admin, pr.ID)
		if err != nil || view.Babysit == nil || view.Babysit.State != BabysitResting || !isBabysitQuotaWait(view.Babysit.Wait) {
			t.Fatalf("BabysitStatus = %+v, %v; want resting quota wait", view, err)
		}
		// babysitHasIt returns a quota-free neutral message (WP-2396, 4727.17).
		hasIt := be.s.babysitHasIt(be.ctx, pr.ID, pr.HeadSHA)
		if !strings.Contains(hasIt, "deferred the next round") || strings.Contains(strings.ToLower(hasIt), "quota") || strings.Contains(strings.ToLower(hasIt), "guard") {
			t.Fatalf("babysitHasIt = %q, want neutral deferred message without quota/guard (WP-2396)", hasIt)
		}
		// Turning quota guard Off via SetQuotaGuard wakes the held babysit (4727.19).
		off := false
		if _, err := be.s.SetQuotaGuard(be.ctx, be.admin, QuotaGuardSettingsInput{On: &off, Merge: true}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if jobs := be.jobs(); len(jobs) != 1 {
			t.Fatalf("SetQuotaGuard(Off) did not wake held babysit: jobs=%d", len(jobs))
		}
		// frontRoundsWithQuota skips queued front-of-line Claude round while held (4727.14).
		be.arm(pr.Number)
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET queued_at = ? WHERE id = ?`, bNow.UnixMilli(), pr.ID); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverPace(t, be.s, be.admin.User.ID, bNow)
		runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
		if err != nil || len(runners) == 0 {
			t.Fatalf("ownerRunners = %v, %v", runners, err)
		}
		if ids, _, err := be.s.frontRounds(be.ctx, runners[0], nil); err != nil || len(ids) != 0 {
			t.Fatalf("frontRounds returned held Claude job %v (err=%v)", ids, err)
		}

		// 5. A held round isn't handed over for want of a runner with Claude
		// Code: it waits for the quota.
		beNC := newBabysitEnv(t)
		beNC.setClock(bNow)
		beNC.runner(beNC.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "antigravity", Version: "1.0", SignedIn: &yes}}
		})
		seedClaudeOverPace(t, beNC.s, beNC.admin.User.ID, bNow)
		prNC := beNC.open()
		beNC.start(prNC)
		beNC.ci(prNC.HeadSHA, CheckFailed)
		if b := beNC.babysit(); len(beNC.jobs()) != 0 || len(b.Rounds) != 0 || b.State != BabysitResting || !isBabysitQuotaWait(b.Wait) {
			t.Fatalf("held round with no Claude Code runner: jobs=%v babysit=%+v", beNC.jobs(), b)
		}

		// 6. advanceAuditNow skips held Claude slot to next runnable CLI (4727.16).
		seA := newShipEnv(t, "github")
		aNow := time.Date(2026, 12, 15, 23, 0, 0, 0, time.UTC)
		seA.setClock(aNow)
		seA.runner(seA.admin, "box", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureConfine}
			r.CLIs = []RunnerCLI{
				{Name: "claude", Version: "2.1", SignedIn: &yes},
				{Name: "cursor", Version: "1.0", SignedIn: &yes},
			}
		})
		auditModels := []string{"claude/sonnet", "cursor/gpt-5"}
		if _, err := seA.s.SetAuditModelSettings(seA.ctx, seA.admin, AuditModelSettingsInput{
			Models: &auditModels,
		}); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverPace(t, seA.s, seA.admin.User.ID, aNow)
		au, err := seA.s.RequestAudit(seA.ctx, seA.admin, AuditInput{Project: seA.p.Key, Repo: "me/app", Target: "branch", Ref: "main"})
		if err != nil {
			t.Fatal(err)
		}
		seA.s.Wait()
		gotAu, err := seA.s.auditRow(seA.ctx, au.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotAu.Slot != 1 || len(gotAu.Attempts) == 0 || gotAu.Attempts[0].Outcome != "skipped" || !strings.Contains(gotAu.Attempts[0].Error, "Claude quota held") {
			t.Fatalf("advanceAuditNow did not skip held claude slot to cursor: slot=%d attempts=%+v", gotAu.Slot, gotAu.Attempts)
		}
	})
}

// heldAudit is a branch audit whose only model is Claude, its job queued at
// now and held by the quota guard until until.
func heldAudit(t *testing.T, now, until time.Time) (se *shipEnv, auditID, jobID int64) {
	t.Helper()
	se = newShipEnv(t, "github")
	se.setClock(now)
	yes := true
	se.runner(se.admin, "box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureConfine}
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	models := []string{"claude/sonnet"}
	if _, err := se.s.SetAuditModelSettings(se.ctx, se.admin, AuditModelSettingsInput{Models: &models}); err != nil {
		t.Fatal(err)
	}
	seedGuardHold(t, se.s, se.admin.User.ID, now, until, "burst hold")
	au, err := se.s.RequestAudit(se.ctx, se.admin, AuditInput{Project: se.p.Key, Repo: "me/app", Target: "branch", Ref: "main"})
	if err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	a, err := se.s.auditRow(se.ctx, au.ID)
	if err != nil || a.JobID == nil {
		t.Fatalf("audit = %+v, %v; want its job queued", a, err)
	}
	return se, a.ID, *a.JobID
}

// TestQuotaHeldJobExpiry: a job Claude quota holds outlasts the day a queued
// job gets, but only while something waits for it and not for ever, and it has
// a day to be taken once the hold clears (WP-2460, audit 4752.2).
func TestQuotaHeldJobExpiry(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	exec := func(q string) func(*testing.T, *shipEnv, int64, int64) {
		return func(t *testing.T, se *shipEnv, auditID, _ int64) {
			t.Helper()
			if _, err := se.s.db.W.Exec(q, auditID); err != nil {
				t.Fatal(err)
			}
		}
	}
	prIn := func(state string) func(*testing.T, *shipEnv, int64, int64) {
		return func(t *testing.T, se *shipEnv, auditID, _ int64) {
			t.Helper()
			se.pullHook("opened", bsPR)
			se.s.Wait()
			if _, err := se.s.db.W.Exec(`UPDATE code_audits SET pr_id = ? WHERE id = ?`, se.pr(7).ID, auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := se.s.db.W.Exec(`UPDATE pull_requests SET state = ? WHERE id = ?`, state, se.pr(7).ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	asSource := func(source string) func(*testing.T, *shipEnv, int64, int64) {
		return func(t *testing.T, se *shipEnv, _, jobID int64) {
			t.Helper()
			if _, err := se.s.db.W.Exec(`UPDATE runner_jobs SET source = ?, source_id = 4242 WHERE id = ?`, source, jobID); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		hold   time.Duration // the hold clears after this
		setup  func(t *testing.T, se *shipEnv, auditID, jobID int64)
		sweeps []time.Duration // CheckRunners runs at each
		state  string
		err    string
	}{
		{name: "held, its audit waits", hold: 30 * day, sweeps: []time.Duration{25 * time.Hour, 7 * day}, state: "queued"},
		{name: "held, its pull request is open", hold: 30 * day, setup: prIn("open"), sweeps: []time.Duration{25 * time.Hour}, state: "queued"},
		{name: "held past the longest window", hold: 30 * day, sweeps: []time.Duration{25 * time.Hour, 8*day + time.Minute}, state: "expired", err: jobHeldTooLongError},
		{name: "held, its audit ended", hold: 30 * day, setup: exec(`UPDATE code_audits SET status = 'cancelled' WHERE id = ?`),
			sweeps: []time.Duration{25 * time.Hour}, state: "expired", err: jobHeldUnwantedError},
		{name: "held, its audit has another job", hold: 30 * day, setup: exec(`UPDATE code_audits SET job_id = NULL WHERE id = ?`),
			sweeps: []time.Duration{25 * time.Hour}, state: "expired", err: jobHeldUnwantedError},
		{name: "held, its pull request closed", hold: 30 * day, setup: prIn("closed"), sweeps: []time.Duration{25 * time.Hour}, state: "expired", err: jobHeldUnwantedError},
		{name: "held, its pull request merged", hold: 30 * day, setup: prIn("merged"), sweeps: []time.Duration{25 * time.Hour}, state: "expired", err: jobHeldUnwantedError},
		{name: "held, its babysit is gone", hold: 30 * day, setup: asSource(babysitSource), sweeps: []time.Duration{25 * time.Hour}, state: "expired", err: jobHeldUnwantedError},
		{name: "held, its automation run is gone", hold: 30 * day, setup: asSource("automation_step"), sweeps: []time.Duration{25 * time.Hour}, state: "expired", err: jobHeldUnwantedError},
		{name: "held, left by a bot's run", hold: 30 * day, setup: asSource("bot_run"), sweeps: []time.Duration{25 * time.Hour}, state: "expired", err: jobHeldUnwantedError},
		{name: "a hold that cleared after a day", hold: 30 * time.Hour, sweeps: []time.Duration{25 * time.Hour, 29*time.Hour + 59*time.Minute, 30*time.Hour + time.Minute}, state: "queued"},
		{name: "a hold that cleared within the day", hold: 23 * time.Hour, sweeps: []time.Duration{time.Hour, 22 * time.Hour, 25 * time.Hour}, state: "queued"},
		{name: "untaken for a day after the hold", hold: 30 * time.Hour, sweeps: []time.Duration{29 * time.Hour, 54 * time.Hour}, state: "expired", err: "No runner took this job within a day."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			se, auditID, jobID := heldAudit(t, t0, t0.Add(tc.hold))
			if tc.setup != nil {
				tc.setup(t, se, auditID, jobID)
			}
			for _, at := range tc.sweeps {
				se.setClock(t0.Add(at))
				se.s.CheckRunners(se.ctx)
			}
			j, err := se.s.GetRunnerJob(se.ctx, se.admin, jobID, -1)
			if err != nil {
				t.Fatal(err)
			}
			if j.State != tc.state || j.Error != tc.err {
				t.Fatalf("job is %s (%q), want %s (%q)", j.State, j.Error, tc.state, tc.err)
			}
		})
	}

	// What an expired hold is told as: the quota's doing, not a runner's.
	for _, unread := range []bool{false, true} {
		t.Run(fmt.Sprintf("the audit's attempt names the hold, unreadable %t", unread), func(t *testing.T) {
			t.Parallel()
			se, auditID, _ := heldAudit(t, t0, t0.Add(30*day))
			se.setClock(t0.Add(8*day + time.Minute))
			if unread {
				if _, err := se.s.db.W.Exec(`ALTER TABLE quota_guard_state RENAME TO quota_guard_state_away`); err != nil {
					t.Fatal(err)
				}
			}
			se.s.CheckRunners(se.ctx)
			se.s.Wait()
			a, err := se.s.auditRow(se.ctx, auditID)
			if err != nil {
				t.Fatal(err)
			}
			if len(a.Attempts) == 0 || a.Attempts[0].Outcome != "unavailable" || a.Attempts[0].Error != auditHeldError {
				t.Fatalf("attempts = %+v, want the first unavailable: %s", a.Attempts, auditHeldError)
			}
		})
	}
}

// TestHeldAuditPassedOverNamesTheHold: an audit whose queued Claude job a hold
// caught goes on to its next model after auditRunnerWait, and its attempt says
// quota held the job, not that no runner took it (WP-2460, audit 4810.1).
func TestHeldAuditPassedOverNamesTheHold(t *testing.T) {
	t.Parallel()
	se := newShipEnv(t, "github")
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	se.setClock(now)
	yes := true
	box := func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureConfine}
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "cursor", Version: "1.0", SignedIn: &yes}}
	}
	se.runner(se.admin, "box", box)
	models := []string{"claude/sonnet", "cursor/gpt-5"}
	if _, err := se.s.SetAuditModelSettings(se.ctx, se.admin, AuditModelSettingsInput{Models: &models}); err != nil {
		t.Fatal(err)
	}
	au, err := se.s.RequestAudit(se.ctx, se.admin, AuditInput{Project: se.p.Key, Repo: "me/app", Target: "branch", Ref: "main"})
	if err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	seedGuardHold(t, se.s, se.admin.User.ID, now, now.Add(24*time.Hour), "burst hold")
	se.setClock(now.Add(auditRunnerWait + time.Minute))
	se.s.CheckAudits(se.ctx)
	se.s.Wait()
	a, err := se.s.auditRow(se.ctx, au.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Attempts) == 0 || a.Attempts[0].Outcome != "unavailable" || !strings.Contains(a.Attempts[0].Error, "Claude quota held it back") {
		t.Fatalf("attempts = %+v, want the first passed over for the quota hold", a.Attempts)
	}
}

// TestQuotaReadFaultNeverExpiresAJob: expiry is final, so a sweep that can't
// read Claude quota leaves a job past its day for one that can, whatever was
// last noted of its hold (WP-2460, audit 4789.1). A job quota can't hold
// expires all the same, and so does one past the longest hold, which isn't
// told as a runner's fault (audit 4810.1).
func TestQuotaReadFaultNeverExpiresAJob(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name  string
		noted bool // a sweep saw the hold while it could be read
		other bool // the job isn't a Claude job
		at    time.Duration
		state string // after the sweep that can't read quota
		next  string // after the next, which can
	}{
		{name: "hold never noted", at: 25 * time.Hour, state: "queued", next: "queued"},
		{name: "hold noted over a day ago", noted: true, at: 30 * time.Hour, state: "queued", next: "queued"},
		{name: "past the longest hold", at: 8*day + time.Minute, state: "expired " + jobHoldUnreadError, next: "expired"},
		{name: "past the longest hold, noted over a day ago", noted: true, at: 8*day + time.Minute, state: "expired " + jobHoldUnreadError, next: "expired"},
		{name: "not a Claude job", other: true, at: 25 * time.Hour, state: "expired " + jobUntakenError, next: "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			se, _, jobID := heldAudit(t, t0, t0.Add(30*day))
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := se.s.db.W.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			state := func() string {
				t.Helper()
				j, err := se.s.GetRunnerJob(se.ctx, se.admin, jobID, -1)
				if err != nil {
					t.Fatal(err)
				}
				return j.State + " " + j.Error
			}
			if tc.noted {
				se.setClock(t0.Add(time.Hour))
				se.s.CheckRunners(se.ctx)
			}
			if tc.other {
				exec(`UPDATE runner_jobs SET cli = 'codex' WHERE id = ?`, jobID)
			}
			se.setClock(t0.Add(tc.at))
			exec(`ALTER TABLE quota_guard_state RENAME TO quota_guard_state_away`)
			se.s.CheckRunners(se.ctx)
			if got := state(); !strings.HasPrefix(got, tc.state) {
				t.Fatalf("after a sweep that couldn't read quota the job is %s, want %s", got, tc.state)
			}
			exec(`ALTER TABLE quota_guard_state_away RENAME TO quota_guard_state`)
			se.s.CheckRunners(se.ctx)
			if got := state(); !strings.HasPrefix(got, tc.next) {
				t.Fatalf("after the next sweep the job is %s, want %s", got, tc.next)
			}
		})
	}
}

// TestClaimFailsOpenOnAQuotaReadFault: claiming, unlike expiry, takes a job
// when Claude quota can't be read, so a fault that lasts doesn't freeze the
// runners; a hold that can be read keeps it (WP-2460, audit 4752.1).
func TestClaimFailsOpenOnAQuotaReadFault(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	se, _, jobID := heldAudit(t, t0, t0.Add(24*time.Hour))
	rs, err := se.s.ownerRunners(se.ctx, se.admin.User.ID)
	if err != nil || len(rs) != 1 {
		t.Fatalf("runners = %v, %v", rs, err)
	}
	if c, err := se.s.claimRunnerJob(se.ctx, se.admin, rs[0], nil); err != nil || c != nil {
		t.Fatalf("claim = %+v, %v; want none while quota holds the job", c, err)
	}
	if _, err := se.s.db.W.Exec(`ALTER TABLE quota_guard_state RENAME TO quota_guard_state_away`); err != nil {
		t.Fatal(err)
	}
	if c, err := se.s.claimRunnerJob(se.ctx, se.admin, rs[0], nil); err != nil || c == nil || c.ID != jobID {
		t.Fatalf("claim = %+v, %v; want job %d while quota can't be read", c, err, jobID)
	}
}

// TestHeldRoundExpiryRestsTheBabysit: a round whose job expired under a Claude
// quota hold is taken back, not counted and not a runner fault: no backoff and
// no notice to the admins. The babysit rests for quota, nothing queued, and
// goes again when the hold clears (WP-2460, audit 4789.2). So is one that
// expired at a sweep that couldn't read quota (audit 4810.1).
func TestHeldRoundExpiryRestsTheBabysit(t *testing.T) {
	t.Parallel()
	t.Run("hold read", func(t *testing.T) { t.Parallel(); heldRoundExpiry(t, false) })
	t.Run("hold unreadable", func(t *testing.T) { t.Parallel(); heldRoundExpiry(t, true) })
}

func heldRoundExpiry(t *testing.T, unread bool) {
	t.Helper()
	const day = 24 * time.Hour
	be := newBabysitEnv(t)
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.ci(pr.HeadSHA, CheckFailed)
	if jobs := be.jobs(); len(jobs) != 1 {
		t.Fatalf("jobs = %v, want one round queued", jobs)
	}
	now = be.clockNow() // the job was queued by then
	seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(9*day), "burst hold")
	be.setClock(now.Add(8*day + time.Minute))
	want := jobHeldTooLongError
	if unread {
		// The sweep can't read quota; the babysit's next step can.
		want = jobHoldUnreadError
		if _, err := be.s.db.W.Exec(`ALTER TABLE quota_guard_state RENAME TO quota_guard_state_away`); err != nil {
			t.Fatal(err)
		}
	}
	be.s.CheckRunners(be.ctx)
	if unread {
		if _, err := be.s.db.W.Exec(`ALTER TABLE quota_guard_state_away RENAME TO quota_guard_state`); err != nil {
			t.Fatal(err)
		}
	}
	be.s.Wait()
	be.step()

	if j, err := be.s.GetRunnerJob(be.ctx, be.admin, be.jobs()[0], -1); err != nil || j.Error != want {
		t.Fatalf("job = %+v, %v; want it expired: %s", j, err, want)
	}
	b := be.babysit()
	if b.State != BabysitResting || !isBabysitQuotaWait(b.Wait) {
		t.Errorf("babysit is %s (%q), want resting for Claude quota", b.State, b.Wait)
	}
	if len(b.Rounds) != 0 || b.Round != 0 {
		t.Errorf("round %d, rounds %+v; want the held round taken back", b.Round, b.Rounds)
	}
	var tries int
	if err := be.s.db.R.QueryRow(`SELECT fault_tries FROM babysits WHERE id = ?`, b.ID).Scan(&tries); err != nil || tries != 0 {
		t.Errorf("fault_tries = %d, %v; want 0: no runner is to blame", tries, err)
	}
	if jobs := be.jobs(); len(jobs) != 1 {
		t.Errorf("jobs = %v, want none queued while quota is held", jobs)
	}

	be.setClock(now.Add(9*day + time.Minute))
	be.runnerOnline()
	be.step()
	if jobs := be.jobs(); len(jobs) != 2 {
		b := be.babysit()
		t.Errorf("jobs = %v, want a new round once the hold cleared; babysit is %s (%q)", jobs, b.State, b.Wait)
	}
}

// TestBabysitEndCancelsItsHeldRound: a round queued before Claude quota was
// held doesn't outlive its babysit, to run stale once the hold clears (WP-2460,
// audit 4752.2). One a runner is on is cancelled too, so its agent stops at
// once and posts nothing stale (WP-2620).
func TestBabysitEndCancelsItsHeldRound(t *testing.T) {
	for _, tc := range []struct {
		name, pr, state string
		running         bool
	}{
		{name: "merged", pr: "merged", state: "cancelled"},
		{name: "closed", pr: "closed", state: "cancelled"},
		{name: "merged, a runner is on it", pr: "merged", running: true, state: "cancelled"},
		{name: "closed, a runner is on it", pr: "closed", running: true, state: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			be := newBabysitEnv(t)
			now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
			be.setClock(now)
			be.runnerOnline()
			pr := be.open()
			be.start(pr)
			be.ci(pr.HeadSHA, CheckFailed)
			jobs := be.jobs()
			if len(jobs) != 1 {
				t.Fatalf("jobs = %v, want one round queued", jobs)
			}
			if tc.running {
				if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state = 'running', started_at = ? WHERE id = ?`, be.clockNow().UnixMilli(), jobs[0]); err != nil {
					t.Fatal(err)
				}
			}
			seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(30*24*time.Hour), "burst hold")
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = ? WHERE id = ?`, tc.pr, pr.ID); err != nil {
				t.Fatal(err)
			}
			wake := be.s.runnerWake()
			be.step()
			if b := be.babysit(); b.Active {
				t.Fatalf("babysit still %s on a %s pull request", b.State, tc.pr)
			}
			select {
			case <-wake:
			default:
				t.Error("runners weren't kicked to stop the cancelled round")
			}
			j, err := be.s.GetRunnerJob(be.ctx, be.admin, jobs[0], -1)
			if err != nil {
				t.Fatal(err)
			}
			if j.State != tc.state {
				t.Fatalf("round's job is %s (%q), want %s", j.State, j.Error, tc.state)
			}
		})
	}
}

// TestGatewayAuditHelpersRouteOffClaudeDuringPaceHold proves that when Claude
// Code weekly quota is held for even pace (phase=over, <99% exhausted, no live
// guard hold), non-Claude audit jobs (e.g. gateway/audit) route their Haiku
// helpers off Claude onto GatewayCLI or opencode/openllms at claim time, defer
// away from Claude-only runners when an OpenLLMs/gateway-helper runner is
// online, and honor project-scoped pace overrides.
func TestGatewayAuditHelpersRouteOffClaudeDuringPaceHold(t *testing.T) {
	t.Run("server gateway proxy runner routes helpers to GatewayCLI under Claude pace hold", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
		}))
		defer gw.Close()
		setupHelperGateway(t, be.s, gw.URL, "olm_secret", GatewayExtensions)

		yes := true
		r, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "gw-helper-box",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayHelpers},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Claude weekly quota at 38% with ~5.75d left (~18% even, +20 ahead > +15 limit):
		// pace-held, NOT exhausted (<99%) and NO live guard hold.
		resetsAt := now.Add(5*24*time.Hour + 18*time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 38.0, resetsAt.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check goals"}}}}, "PR")
		raw, _ := json.Marshal(AgentJob{
			CLI:        GatewayCLI,
			Model:      gatewayAuditModel,
			Prompt:     "Audit change",
			Repo:       "https://git.example.com/me/app.git",
			Base:       "main",
			ReadOnly:   true,
			Permission: AgentRead,
			Helpers:    helpers,
		})
		job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind:      JobAudit,
			OwnerID:   be.admin.User.ID,
			ProjectID: be.p.ID,
			Input:     raw,
			Source:    auditSource,
			Timeout:   600,
		})
		if err != nil {
			t.Fatal(err)
		}

		zero := 0.0
		w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if w.Job == nil || w.Job.ID != job.ID {
			t.Fatalf("poll = %+v, want job #%d", w.Job, job.ID)
		}
		claimed := agentJobOf(t, w.Job)
		if claimed.Helpers == nil || claimed.Helpers.CLI != GatewayCLI || claimed.Helpers.Model != opencode.OpenLLMsVerify {
			t.Fatalf("claimed helpers under Claude pace hold = %+v, want CLI=%q Model=%q (must not spend Claude Haiku)",
				claimed.Helpers, GatewayCLI, opencode.OpenLLMsVerify)
		}
	})

	t.Run("claude-only runner defers gateway audit to OpenLLMs runner under Claude pace hold", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		yes := true
		claudeOnly, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-only-box",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayAudit},
		})
		if err != nil {
			t.Fatal(err)
		}
		openLLMsBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")

		resetsAt := now.Add(5*24*time.Hour + 18*time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 38.0, resetsAt.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
		raw, _ := json.Marshal(AgentJob{
			CLI:        GatewayCLI,
			Model:      gatewayAuditModel,
			Prompt:     "Audit change",
			Repo:       "https://git.example.com/me/app.git",
			Base:       "main",
			ReadOnly:   true,
			Permission: AgentRead,
			Helpers:    helpers,
		})
		job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind:      JobAudit,
			OwnerID:   be.admin.User.ID,
			ProjectID: be.p.ID,
			Input:     raw,
			Source:    auditSource,
			Timeout:   600,
		})
		if err != nil {
			t.Fatal(err)
		}

		zero := 0.0
		wClaude, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeOnly.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if wClaude.Job != nil {
			t.Fatalf("claude-only runner claimed gateway audit #%d during Claude pace hold instead of deferring to OpenLLMs runner", wClaude.Job.ID)
		}

		wOpen, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if wOpen.Job == nil || wOpen.Job.ID != job.ID {
			t.Fatalf("openLLMsBox poll = %+v, want job #%d", wOpen.Job, job.ID)
		}
		claimed := agentJobOf(t, wOpen.Job)
		if claimed.Helpers == nil || claimed.Helpers.CLI != helperFallbackCLI {
			t.Fatalf("openLLMsBox claimed helpers = %+v, want CLI=%q", claimed.Helpers, helperFallbackCLI)
		}
	})

	t.Run("project-scoped pace limit routes helpers off Claude while healthy project keeps Claude", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
		}))
		defer gw.Close()
		setupHelperGateway(t, be.s, gw.URL, "olm_secret", GatewayExtensions)

		strictProj := be.project(be.admin, "Strict", "")
		// Strict project has week_ahead=5; default project has week_ahead=15.
		if _, err := be.s.db.W.Exec(`INSERT INTO autopilot_settings(user_id, project_id, enabled, limits, updated_at) VALUES (?,?,1,?,?)`,
			be.admin.User.ID, strictProj.ID, `{"week_ahead":5}`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}

		yes := true
		r, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "gw-proj-box",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayHelpers},
		})
		if err != nil {
			t.Fatal(err)
		}

		// 28% used at ~18% even (+10 ahead): over strictProj (+5) but under default (+15).
		resetsAt := now.Add(5*24*time.Hour + 18*time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 28.0, resetsAt.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
		raw, _ := json.Marshal(AgentJob{
			CLI:        GatewayCLI,
			Model:      gatewayAuditModel,
			Prompt:     "Audit change",
			Repo:       "https://git.example.com/me/app.git",
			Base:       "main",
			ReadOnly:   true,
			Permission: AgentRead,
			Helpers:    helpers,
		})
		jStrict, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: strictProj.ID, Input: raw, Source: auditSource, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		jDefault, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		zero := 0.0
		w1, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w1.Job == nil || w1.Job.ID != jStrict.ID {
			t.Fatalf("first poll = %+v, %v; want strict job #%d", w1, err, jStrict.ID)
		}
		if h := agentJobOf(t, w1.Job).Helpers; h == nil || h.CLI != GatewayCLI {
			t.Fatalf("strict project helpers = %+v, want GatewayCLI", h)
		}
		w2, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w2.Job == nil || w2.Job.ID != jDefault.ID {
			t.Fatalf("second poll = %+v, %v; want default job #%d", w2, err, jDefault.ID)
		}
		if h := agentJobOf(t, w2.Job).Helpers; h == nil || h.CLI != claudeCLI {
			t.Fatalf("default project helpers = %+v, want claude", h)
		}
	})

	t.Run("RequestAudit propagates project_id so strict project pace hold routes helpers off Claude", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
		}))
		defer gw.Close()
		setupHelperGateway(t, be.s, gw.URL, "olm_secret", GatewayExtensions)

		strictProj := be.project(be.admin, "StrictReq", "")
		if _, err := be.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, ?)`,
			strictProj.ID, be.f.ID, "me/strict", now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.Exec(`INSERT INTO autopilot_settings(user_id, project_id, enabled, limits, updated_at) VALUES (?,?,1,?,?)`,
			be.admin.User.ID, strictProj.ID, `{"week_ahead":5}`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}

		yes := true
		r, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "gw-req-box",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}, {Name: "cursor", SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayHelpers},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Even pace ≈ 17.86%; week = 28% (+10.14 pts ahead): held under strictProj (5), healthy under default (15).
		resetsAt := now.Add(5*24*time.Hour + 18*time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 28.0, resetsAt.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		aStrict, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			Project: strictProj.Key, Repo: "me/strict", Target: "branch", Ref: "feat-strict", Base: "main",
			Instructions: "Audit change", purpose: AuditReview,
			chain:   []AgentModel{{CLI: "cursor", Model: "grok-4.7"}},
			owner:   be.admin.User.ID,
			helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check"}}},
		})
		if err != nil {
			t.Fatalf("RequestAudit strict: %v", err)
		}
		aDefault, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			Project: be.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-default", Base: "main",
			Instructions: "Audit change", purpose: AuditReview,
			chain:   []AgentModel{{CLI: "cursor", Model: "grok-4.7"}},
			owner:   be.admin.User.ID,
			helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check"}}},
		})
		if err != nil {
			t.Fatalf("RequestAudit default: %v", err)
		}
		be.s.Wait()

		gotStrict, err := be.s.GetAudit(be.ctx, be.admin, aStrict.ID)
		if err != nil || gotStrict.JobID == nil {
			t.Fatalf("GetAudit strict = %+v, %v", gotStrict, err)
		}
		var storedProjID int64
		if err := be.s.db.R.QueryRow(`SELECT coalesce(project_id, 0) FROM runner_jobs WHERE id = ?`, *gotStrict.JobID).Scan(&storedProjID); err != nil {
			t.Fatal(err)
		}
		if storedProjID != strictProj.ID {
			t.Fatalf("runner_jobs.project_id = %d, want %d", storedProjID, strictProj.ID)
		}

		zero := 0.0
		gotDefault, err := be.s.GetAudit(be.ctx, be.admin, aDefault.ID)
		if err != nil || gotDefault.JobID == nil {
			t.Fatalf("GetAudit default = %+v, %v", gotDefault, err)
		}
		seen := map[int64]*AuditHelpers{}
		for range 2 {
			w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
			if err != nil || w.Job == nil {
				t.Fatalf("poll = %+v, %v", w, err)
			}
			seen[w.Job.ID] = agentJobOf(t, w.Job).Helpers
		}
		if h := seen[*gotStrict.JobID]; h == nil || h.CLI != GatewayCLI {
			t.Fatalf("RequestAudit strict project helpers = %+v, want GatewayCLI", h)
		}
		if h := seen[*gotDefault.JobID]; h == nil || h.CLI != claudeCLI {
			t.Fatalf("RequestAudit default project helpers = %+v, want claude", h)
		}
	})

	t.Run("Claude-only runner omits Claude helpers under pace hold at dispatch and claim time", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		yes := true
		claudeOnly, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-only-omit",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}, {Name: "cursor", SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayAudit},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Pace-held (week=38% vs even≈17.86%, week_ahead=15), NOT exhausted (<99%).
		resetsAt := now.Add(5*24*time.Hour + 18*time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 38.0, resetsAt.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		// 1. Dispatch-time omission when no OpenLLMs/gateway-helper runner is online.
		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			Project: be.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-omit", Base: "main",
			Instructions: "Audit change", purpose: AuditReview,
			chain:   []AgentModel{{CLI: "cursor", Model: "grok-4.7"}},
			owner:   be.admin.User.ID,
			helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check"}}},
		})
		if err != nil {
			t.Fatalf("RequestAudit: %v", err)
		}
		be.s.Wait()
		got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
		if err != nil || got.JobID == nil {
			t.Fatalf("GetAudit = %+v, %v", got, err)
		}
		stored := agentJobForID(t, be.s, *got.JobID)
		if stored.Helpers != nil || stored.HelpersOmitted != "quota" {
			t.Fatalf("dispatch-time under pace hold: helpers=%+v omitted=%q, want nil and \"quota\"", stored.Helpers, stored.HelpersOmitted)
		}
		if stripped, err := be.s.ranWithoutPanel(be.ctx, got); err != nil || !stripped {
			t.Fatalf("ranWithoutPanel = %v, %v; want true, nil", stripped, err)
		}

		// 2. Claim-time omission when a job with Claude helpers (e.g. pinned to
		//    claudeOnly or OpenLLMs peer went offline after dispatch) is claimed
		//    by claudeOnly during an active Claude pace hold.
		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check"}}}}, "PR")
		rawPinned, _ := json.Marshal(AgentJob{
			CLI: "cursor", Model: "grok-4.7", Prompt: "Audit", Repo: "https://git.example.com/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
		})
		pinned, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, RunnerID: claudeOnly.ID,
			Input: rawPinned, Source: auditSource, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		zero := 0.0
		var claimedPinned *AgentJob
		for range 2 {
			w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeOnly.ID, Wait: &zero})
			if err != nil || w.Job == nil {
				t.Fatalf("poll = %+v, %v", w, err)
			}
			if w.Job.ID == pinned.ID {
				aj := agentJobOf(t, w.Job)
				claimedPinned = &aj
			}
		}
		if claimedPinned == nil {
			t.Fatalf("claudeOnly did not claim pinned job #%d", pinned.ID)
		}
		if claimedPinned.Helpers != nil || claimedPinned.HelpersOmitted != "quota" {
			t.Fatalf("claim-time under pace hold: helpers=%+v omitted=%q, want nil and \"quota\"", claimedPinned.Helpers, claimedPinned.HelpersOmitted)
		}
		persisted := agentJobForID(t, be.s, pinned.ID)
		if persisted.Helpers != nil || persisted.HelpersOmitted != "quota" {
			t.Fatalf("persisted input under pace hold: helpers=%+v omitted=%q, want nil and \"quota\"", persisted.Helpers, persisted.HelpersOmitted)
		}
	})
}

// TestRunnerClaimPreventsClaudePaceBoundaryStampede proves that when Claude
// weekly usage sits right at the even-pace boundary (remaining headroom < 1 pt),
// runners serialize automated Claude jobs instead of claiming a whole backlog
// simultaneously before fresh quota readings arrive, while preserving full
// concurrency when ample headroom exists and never holding manual jobs.
func TestRunnerClaimPreventsClaudePaceBoundaryStampede(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 28, 9, 14, 15, 0, time.UTC)
	e.setClock(now)
	proj := e.project(e.admin, "App", "")

	yes := true
	r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:     "box",
		Hostname: "box",
		OS:       "linux",
		Arch:     "amd64",
		MaxJobs:  6,
		Features: []string{FeatureConfine, FeatureAudit},
		CLIs:     []RunnerCLI{{Name: claudeCLI, Version: "2.1", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if _, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero}); err != nil {
		t.Fatal(err)
	}

	rawAudit := func() json.RawMessage {
		b, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Model: "sonnet", Prompt: "audit", Repo: "https://git.example/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead,
		})
		return b
	}

	// Place week=39% with even≈24.05% (week_ahead=15 -> 0.05 pts of headroom).
	// Week reset is 168h*(1-0.2405) ≈ 127.596h from now.
	resetsAt := now.Add(time.Duration((1 - 0.2405) * float64(quotaWeek)))
	sampleAt := now.Add(-2 * time.Minute)
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, sampleAt.UnixMilli(), QuotaPoolClaude, "seven_day", 39.0, resetsAt.UnixMilli(), "eshu"); err != nil {
		t.Fatal(err)
	}

	j1, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawAudit(), Source: auditSource, SourceID: 1, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	j2, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawAudit(), Source: auditSource, SourceID: 2, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	j3, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawAudit(), Source: auditSource, SourceID: 3, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	jManual, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawAudit(), Source: "manual", SourceID: 4, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: admits exactly ONE automated Claude job (j1).
	w1, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w1.Job == nil || w1.Job.ID != j1.ID {
		t.Fatalf("poll 1 = %+v, %v; want j1 (#%d)", w1, err, j1.ID)
	}

	// Poll 2: manual Claude job still claims immediately (never held by pace).
	wManual, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || wManual.Job == nil || wManual.Job.ID != jManual.ID {
		t.Fatalf("poll 2 = %+v, %v; want manual job #%d", wManual, err, jManual.ID)
	}

	// Poll 3: j2 and j3 MUST NOT stampede while j1 is in flight at 0.05 pts headroom.
	w3, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w3.Job != nil {
		t.Fatalf("poll 3 stampeded automated Claude job #%d while j1 is running at pace edge", w3.Job.ID)
	}

	// Finish j1 at now+1m; before a fresh quota sample arrives, j2 STILL waits
	// briefly so it cannot race postClaudeRunnerQuota.
	e.setClock(now.Add(time.Minute))
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j1.ID, RunnerFinish{State: "done", Result: json.RawMessage(`{"tokens":{"cost_usd":1.10}}`)}); err != nil {
		t.Fatal(err)
	}
	wLag, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wLag.Job != nil {
		t.Fatalf("poll right after j1 finished stampeded job #%d before fresh quota sample arrived", wLag.Job.ID)
	}

	// A fresh quota sample arrives reporting 39% (j1 didn't cross into 40%):
	// j2 is admitted cleanly, while j3 waits for j2.
	sample2 := e.clockNow().Add(5 * time.Second)
	e.setClock(sample2)
	if err := e.s.RecordQuota(e.ctx, e.admin, UsageQuotaInput{
		Machine:  "eshu",
		Pool:     QuotaPoolClaude,
		Session:  "job-1",
		SevenDay: &QuotaWindow{Percent: 39, ResetsAt: resetsAt.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	w4, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w4.Job == nil || w4.Job.ID != j2.ID {
		t.Fatalf("poll after fresh 39%% sample = %+v, %v; want j2 (#%d)", w4, err, j2.ID)
	}
	w5, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w5.Job != nil {
		t.Fatalf("poll while j2 is running stampeded j3 (#%d)", w5.Job.ID)
	}

	// Once even pace advances far enough to give > 1 pt of headroom (e.g. +3h ->
	// even ≈ 25.8%, ceiling ≈ 40.8% vs 39% + 1 pt in-flight = 40.0%), j3 claims
	// alongside running j2 without throttling.
	e.setClock(e.clockNow().Add(3 * time.Hour))
	if _, err := e.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE id = ?`, e.clockNow().UnixMilli(), r.ID); err != nil {
		t.Fatal(err)
	}
	w6, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w6.Job == nil || w6.Job.ID != j3.ID {
		t.Fatalf("poll with ample headroom = %+v, %v; want j3 (#%d)", w6, err, j3.ID)
	}
}

// TestClaudeInFlightPaceHoldFiveHourLagAndExclusions covers the five-hour
// ceiling reservation branch, the 3-minute unmeasured-job lag expiry without a
// fresh quota sample, and exclusion of running non-Claude jobs from Claude's
// in-flight reservation count.
func TestClaudeInFlightPaceHoldFiveHourLagAndExclusions(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	e.setClock(now)
	proj := e.project(e.admin, "App", "")

	yes := true
	r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:     "box",
		Hostname: "box",
		OS:       "linux",
		Arch:     "amd64",
		MaxJobs:  6,
		Features: []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit},
		CLIs:     []RunnerCLI{{Name: claudeCLI, Version: "2.1", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if _, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero}); err != nil {
		t.Fatal(err)
	}

	rawClaude := func() json.RawMessage {
		b, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Model: "sonnet", Prompt: "audit", Repo: "https://git.example/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead,
		})
		return b
	}
	rawGateway := func() json.RawMessage {
		b, _ := json.Marshal(AgentJob{
			CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "audit", Repo: "https://git.example/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead,
		})
		return b
	}

	// Default FiveHourMax is 90%. Seed five_hour=89.5% (0.5 pts of headroom)
	// and a healthy seven_day so only the five-hour branch can hold.
	fiveReset := now.Add(3 * time.Hour)
	weekReset := now.Add(4 * 24 * time.Hour)
	sampleAt := now.Add(-time.Minute)
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?), (?,?,?,?,?,?,?)`,
		e.admin.User.ID, sampleAt.UnixMilli(), QuotaPoolClaude, "five_hour", 89.5, fiveReset.UnixMilli(), "eshu",
		e.admin.User.ID, sampleAt.UnixMilli(), QuotaPoolClaude, "seven_day", 10.0, weekReset.UnixMilli(), "eshu"); err != nil {
		t.Fatal(err)
	}

	// Enqueue and claim a non-Claude (GatewayCLI) audit job first; leaving it
	// running MUST NOT reserve Claude headroom.
	jGW, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawGateway(), Source: auditSource, SourceID: 10, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	wGW, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || wGW.Job == nil || wGW.Job.ID != jGW.ID {
		t.Fatalf("gateway poll = %+v, %v; want jGW (#%d)", wGW, err, jGW.ID)
	}

	j1, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawClaude(), Source: auditSource, SourceID: 11, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	j2, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Input: rawClaude(), Source: auditSource, SourceID: 12, ProjectID: proj.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll admits j1 despite running GatewayCLI job (non-Claude excluded).
	w1, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w1.Job == nil || w1.Job.ID != j1.ID {
		t.Fatalf("poll 1 with running gateway job = %+v, %v; want j1 (#%d)", w1, err, j1.ID)
	}
	// Poll 2 holds j2 because 89.5 + 1.0 (in-flight j1) >= 90% FiveHourMax.
	w2, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w2.Job != nil {
		t.Fatalf("poll 2 stampeded j2 (#%d) against 5h ceiling while j1 is running", w2.Job.ID)
	}

	// Finish j1 at now+1m; at now+2m (1m after finish, < 3m lag) with no new
	// quota sample, j2 still waits.
	finishAt := now.Add(time.Minute)
	e.setClock(finishAt)
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j1.ID, RunnerFinish{State: "done", Result: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	e.setClock(finishAt.Add(time.Minute))
	wStillLag, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wStillLag.Job != nil {
		t.Fatalf("poll within 3m lag stampeded j2 (#%d) before lag expiry", wStillLag.Job.ID)
	}

	// Mid-period weekly quota reset (WP-2998): while j1 is still inside the
	// 3-minute lag window and newer than QuotaSampled, a WeekReset after j1
	// finished MUST exclude j1 from unmeasured weekly spend so the reset isn't
	// immediately re-held.
	resetNow := finishAt.Add(time.Minute)
	preResetSample := finishAt.Add(-30 * time.Second)
	midPeriodReset := finishAt.Add(15 * time.Second)
	weekEven := 24.05
	weekPct := 39.0
	lim := AutopilotLimits{WeekAhead: ptrOf(15.0)}
	mNoReset := &AutopilotMeter{
		MeasuredAt:   resetNow,
		ActivePool:   QuotaPoolClaude,
		WeekPercent:  &weekPct,
		WeekEven:     &weekEven,
		QuotaSampled: &preResetSample,
	}
	if hold, err := e.s.claudeInFlightPaceHoldQ(e.ctx, e.s.db.R, e.admin.User.ID, mNoReset, lim, resetNow, 0); err != nil || hold == nil {
		t.Fatalf("without WeekReset, recent finished job j1 should hold: hold=%+v, err=%v", hold, err)
	}
	mWithReset := *mNoReset
	mWithReset.WeekReset = &midPeriodReset
	if hold, err := e.s.claudeInFlightPaceHoldQ(e.ctx, e.s.db.R, e.admin.User.ID, &mWithReset, lim, resetNow, 0); err != nil || hold != nil {
		t.Fatalf("with WeekReset after j1 finished, pre-reset job should not hold: hold=%+v, err=%v", hold, err)
	}

	// Once now passes finishAt + claudeInFlightLag (3m) with no new sample, the
	// unmeasured reservation expires and j2 is admitted cleanly.
	e.setClock(finishAt.Add(claudeInFlightLag + time.Second))
	if _, err := e.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE id = ?`, e.clockNow().UnixMilli(), r.ID); err != nil {
		t.Fatal(err)
	}
	wExpired, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || wExpired.Job == nil || wExpired.Job.ID != j2.ID {
		t.Fatalf("poll after 3m lag expiry = %+v, %v; want j2 (#%d)", wExpired, err, j2.ID)
	}
}

// TestInFlightReservationIsolatedToClaimPath proves Audit #7230 findings
// 7230.1, 7230.2, 7230.3, 7230.5, 7230.7, 7230.8, 7230.9, 7230.10, and 7230.16:
// the momentary in-flight Claude reservation serializes runner claims only and
// never leaks into shared claudeQuotaHoldFor/poolQuotaHoldFor decisions (audit
// chain advancement, dispatch-time helper omission, warm-session resume, bot
// attempts, or babysitter OpenLLMs diversion), never causes a just-claimed
// Claude audit to count itself as in flight, and leaves Until zero rather than
// a sliding timestamp.
func TestInFlightReservationIsolatedToClaimPath(t *testing.T) {
	t.Run("in-flight Claude job does not skip Claude slot or omit helpers at dispatch", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		be.setClock(now)

		yes := true
		r, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-cursor-box",
			Version:  "test",
			MaxJobs:  6,
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}, {Name: "cursor", SignedIn: &yes}},
			Features: []string{FeatureConfine, FeatureAudit},
		})
		if err != nil {
			t.Fatal(err)
		}

		// 89.5% of 90% FiveHourMax -> real quota has 0.5 pts headroom (NOT held),
		// while 1 running Claude job triggers the 1-pt in-flight claim guard.
		fiveReset := now.Add(3 * time.Hour)
		weekReset := now.Add(4 * 24 * time.Hour)
		sampleAt := now.Add(-time.Minute)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?), (?,?,?,?,?,?,?)`,
			be.admin.User.ID, sampleAt.UnixMilli(), QuotaPoolClaude, "five_hour", 89.5, fiveReset.UnixMilli(), "eshu",
			be.admin.User.ID, sampleAt.UnixMilli(), QuotaPoolClaude, "seven_day", 10.0, weekReset.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		rawRunning, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Model: "sonnet", Prompt: "work", Repo: "https://git.example/me/app.git",
			Base: "main", Permission: AgentEditRun,
		})
		jRun, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: rawRunning, Source: babysitSource, SourceID: 1, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		zero := 0.0
		wRun, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || wRun.Job == nil || wRun.Job.ID != jRun.ID {
			t.Fatalf("claim running claude job = %+v, %v; want #%d", wRun, err, jRun.ID)
		}

		// 7230.3 / 7230.5 / 7230.7 / 7230.9 / 7230.10: shared claudeQuotaHoldFor
		// must report nil when real quota is under the ceiling (only in-flight).
		if hold, err := be.s.claudeQuotaHoldFor(be.ctx, be.s.db.R, be.admin.User.ID, be.p.ID); err != nil || hold != nil {
			t.Fatalf("claudeQuotaHoldFor under momentary in-flight wait = %+v, %v; want nil, nil", hold, err)
		}

		// 7230.1: audit chain [claude, cursor] must keep slot 0 (claude) queued
		// instead of permanently skipping claude to cursor.
		aClaude, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			Project: be.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-chain", Base: "main",
			Instructions: "Audit change", purpose: AuditReview,
			chain: []AgentModel{{CLI: claudeCLI, Model: "sonnet"}, {CLI: "cursor", Model: "grok-4.7"}},
			owner: be.admin.User.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		gotClaude, err := be.s.GetAudit(be.ctx, be.admin, aClaude.ID)
		if err != nil || gotClaude.JobID == nil {
			t.Fatalf("GetAudit claude chain = %+v, %v", gotClaude, err)
		}
		if gotClaude.Slot != 0 || agentJobForID(t, be.s, *gotClaude.JobID).CLI != claudeCLI {
			t.Fatalf("audit chain skipped Claude on momentary in-flight wait: slot=%d cli=%q attempts=%+v",
				gotClaude.Slot, agentJobForID(t, be.s, *gotClaude.JobID).CLI, gotClaude.Attempts)
		}

		// 7230.16: queued Claude job's hold explains the in-flight wait without a
		// misleading sliding "next check at" timestamp.
		info, err := be.s.GetRunnerJob(be.ctx, be.admin, *gotClaude.JobID, -1)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(info.Waiting, "in-flight Claude job") || strings.Contains(info.Waiting, "next check at ") {
			t.Fatalf("queued job Waiting = %q, want in-flight reason without sliding next check time", info.Waiting)
		}

		// 7230.2: cursor audit with Claude helpers dispatched while one Claude job
		// is running must NOT permanently strip helpers at dispatch time.
		aCursor, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			Project: be.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-helpers", Base: "main",
			Instructions: "Audit change", purpose: AuditReview,
			chain:   []AgentModel{{CLI: "cursor", Model: "grok-4.7"}},
			owner:   be.admin.User.ID,
			helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		gotCursor, err := be.s.GetAudit(be.ctx, be.admin, aCursor.ID)
		if err != nil || gotCursor.JobID == nil {
			t.Fatalf("GetAudit cursor = %+v, %v", gotCursor, err)
		}
		storedCursor := agentJobForID(t, be.s, *gotCursor.JobID)
		if storedCursor.Helpers == nil || storedCursor.HelpersOmitted != "" {
			t.Fatalf("cursor audit helpers stripped at dispatch on momentary in-flight wait: helpers=%+v omitted=%q",
				storedCursor.Helpers, storedCursor.HelpersOmitted)
		}
	})

	t.Run("just-claimed Claude audit does not count itself as in flight (7230.8)", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		be.setClock(now)

		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
		}))
		defer gw.Close()
		setupHelperGateway(t, be.s, gw.URL, "olm_secret", GatewayExtensions)

		yes := true
		r, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "gw-self-box",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayHelpers},
		})
		if err != nil {
			t.Fatal(err)
		}

		// 89.5% of 90% FiveHourMax, 0 other Claude jobs in flight.
		fiveReset := now.Add(3 * time.Hour)
		weekReset := now.Add(4 * 24 * time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?), (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 89.5, fiveReset.UnixMilli(), "eshu",
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 10.0, weekReset.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
		raw, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Model: "sonnet", Prompt: "Audit", Repo: "https://git.example/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
		})
		job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		zero := 0.0
		w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w.Job == nil || w.Job.ID != job.ID {
			t.Fatalf("poll = %+v, %v; want #%d", w, err, job.ID)
		}
		if h := agentJobOf(t, w.Job).Helpers; h == nil || h.CLI != claudeCLI {
			t.Fatalf("just-claimed Claude audit helpers = %+v, want CLI=%q (must not count itself as in flight)", h, claudeCLI)
		}
	})
}

// TestNonClaudeAuditWithClaudeHelpersReservesHeadroom proves Audit #7230.4:
// non-Claude audit jobs running Claude Haiku helpers reserve in-flight Claude
// headroom near the limit so a queued burst cannot stampede Claude Haiku. On a
// Claude-only runner, additional non-Claude audits defer in queue with helpers
// intact; on a gateway-helper runner, additional non-Claude audits claim with
// helpers diverted to GatewayCLI (persisted in runner_jobs.input).
func TestNonClaudeAuditWithClaudeHelpersReservesHeadroom(t *testing.T) {
	t.Run("claude-only runner serializes cursor audits with Claude helpers without stripping them", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		be.setClock(now)

		yes := true
		r, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "cursor-claude-only",
			Version:  "test",
			MaxJobs:  4,
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}, {Name: "cursor", SignedIn: &yes}},
			Features: []string{FeatureAudit},
		})
		if err != nil {
			t.Fatal(err)
		}
		fiveReset := now.Add(3 * time.Hour)
		weekReset := now.Add(4 * 24 * time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?), (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.Add(-time.Minute).UnixMilli(), QuotaPoolClaude, "five_hour", 89.5, fiveReset.UnixMilli(), "eshu",
			be.admin.User.ID, now.Add(-time.Minute).UnixMilli(), QuotaPoolClaude, "seven_day", 10.0, weekReset.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
		raw, _ := json.Marshal(AgentJob{
			CLI: "cursor", Model: "grok-4.7", Prompt: "Audit", Repo: "https://git.example/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
		})
		j1, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, SourceID: 1, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, SourceID: 2, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		zero := 0.0
		w1, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w1.Job == nil || w1.Job.ID != j1.ID {
			t.Fatalf("poll 1 = %+v, %v; want j1 (#%d)", w1, err, j1.ID)
		}
		if h := agentJobOf(t, w1.Job).Helpers; h == nil || h.CLI != claudeCLI {
			t.Fatalf("j1 helpers = %+v, want claude intact", h)
		}
		// Poll 2 must NOT stampede j2 while j1 is running Claude helpers at 0.5 pts headroom.
		w2, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if w2.Job != nil {
			t.Fatalf("poll 2 stampeded cursor audit #%d with Claude helpers while j1 is in flight", w2.Job.ID)
		}
		if stored2 := agentJobForID(t, be.s, j2.ID); stored2.Helpers == nil || stored2.Helpers.CLI != claudeCLI {
			t.Fatalf("deferred j2 helpers mutated = %+v, want claude preserved", stored2.Helpers)
		}
	})

	t.Run("gateway-helper runner diverts 2nd cursor audit helpers to GatewayCLI while 1st runs Claude helpers", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		be.setClock(now)

		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
		}))
		defer gw.Close()
		setupHelperGateway(t, be.s, gw.URL, "olm_secret", GatewayExtensions)

		yes := true
		r, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "cursor-gw-helpers",
			Version:  "test",
			MaxJobs:  4,
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}, {Name: "cursor", SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayHelpers},
		})
		if err != nil {
			t.Fatal(err)
		}
		fiveReset := now.Add(3 * time.Hour)
		weekReset := now.Add(4 * 24 * time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?), (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.Add(-time.Minute).UnixMilli(), QuotaPoolClaude, "five_hour", 89.5, fiveReset.UnixMilli(), "eshu",
			be.admin.User.ID, now.Add(-time.Minute).UnixMilli(), QuotaPoolClaude, "seven_day", 10.0, weekReset.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
		raw, _ := json.Marshal(AgentJob{
			CLI: "cursor", Model: "grok-4.7", Prompt: "Audit", Repo: "https://git.example/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
		})
		j1, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, SourceID: 1, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, SourceID: 2, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		zero := 0.0
		w1, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w1.Job == nil || w1.Job.ID != j1.ID {
			t.Fatalf("poll 1 = %+v, %v; want j1 (#%d)", w1, err, j1.ID)
		}
		if h := agentJobOf(t, w1.Job).Helpers; h == nil || h.CLI != claudeCLI {
			t.Fatalf("j1 helpers = %+v, want claude", h)
		}
		w2, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w2.Job == nil || w2.Job.ID != j2.ID {
			t.Fatalf("poll 2 = %+v, %v; want j2 (#%d)", w2, err, j2.ID)
		}
		if h := agentJobOf(t, w2.Job).Helpers; h == nil || h.CLI != GatewayCLI {
			t.Fatalf("j2 helpers = %+v, want GatewayCLI diverted while j1 runs Claude helpers", h)
		}
		if persisted2 := agentJobForID(t, be.s, j2.ID); persisted2.Helpers == nil || persisted2.Helpers.CLI != GatewayCLI {
			t.Fatalf("persisted j2 helpers = %+v, want GatewayCLI", persisted2.Helpers)
		}
	})
}

// TestCancelledStartedClaudeJobReservedAndKickVerified proves Audit #7230.11,
// #7230.13, #7230.14, and #7230.25:
//   - a Claude job cancelled mid-run (started_at IS NOT NULL) stays reserved
//     during the unmeasured lag window until a fresh quota sample arrives;
//   - a Claude-only runner defers a strict-project gateway audit to an OpenLLMs
//     peer while still claiming a healthy default-project audit itself;
//   - finishing a Claude JobAgent wakes runners via kickRunners;
//   - the finished-job and running-job in-flight SQL queries use indexes.
func TestCancelledStartedClaudeJobReservedAndKickVerified(t *testing.T) {
	t.Run("mid-run cancelled Claude job stays reserved in lag window (7230.11) and finish kicks runners (7230.14)", func(t *testing.T) {
		e := newEnv(t)
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		e.setClock(now)
		proj := e.project(e.admin, "App", "")

		yes := true
		r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
			Name:     "box",
			Version:  "test",
			MaxJobs:  4,
			Features: []string{FeatureConfine, FeatureAudit},
			CLIs:     []RunnerCLI{{Name: claudeCLI, Version: "2.1", SignedIn: &yes}},
		})
		if err != nil {
			t.Fatal(err)
		}
		fiveReset := now.Add(3 * time.Hour)
		weekReset := now.Add(4 * 24 * time.Hour)
		if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?), (?,?,?,?,?,?,?)`,
			e.admin.User.ID, now.Add(-time.Minute).UnixMilli(), QuotaPoolClaude, "five_hour", 89.5, fiveReset.UnixMilli(), "eshu",
			e.admin.User.ID, now.Add(-time.Minute).UnixMilli(), QuotaPoolClaude, "seven_day", 10.0, weekReset.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		rawAgent, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Model: "sonnet", Prompt: "fix", Repo: "https://git.example/me/app.git",
			Base: "main", Permission: AgentEditRun,
		})
		j1, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: e.admin.User.ID, ProjectID: proj.ID, Input: rawAgent, Source: babysitSource, SourceID: 1, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: e.admin.User.ID, ProjectID: proj.ID, Input: rawAgent, Source: babysitSource, SourceID: 2, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		zero := 0.0
		w1, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w1.Job == nil || w1.Job.ID != j1.ID {
			t.Fatalf("poll 1 = %+v, %v; want j1 (#%d)", w1, err, j1.ID)
		}

		// Cancel j1 mid-run via FinishRunnerJob(state="cancelled"): must kick runners (7230.14)
		// AND keep j1 reserved during the lag window because started_at IS NOT NULL (7230.11).
		e.setClock(now.Add(time.Minute))
		wake := e.s.runnerWake()
		if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j1.ID, RunnerFinish{State: "cancelled", Error: "stopped mid-run"}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-wake:
		default:
			t.Fatal("FinishRunnerJob for Claude JobAgent did not kick runners")
		}
		wLag, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if wLag.Job != nil {
			t.Fatalf("mid-run cancelled Claude job dropped reservation immediately; stampeded j2 (#%d)", wLag.Job.ID)
		}

		// Fresh sample clears the lag reservation cleanly.
		e.setClock(e.clockNow().Add(5 * time.Second))
		if err := e.s.RecordQuota(e.ctx, e.admin, UsageQuotaInput{
			Machine:  "eshu",
			Pool:     QuotaPoolClaude,
			Session:  "after-cancel",
			FiveHour: &QuotaWindow{Percent: 89.5, ResetsAt: fiveReset.UnixMilli()},
		}); err != nil {
			t.Fatal(err)
		}
		w2, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w2.Job == nil || w2.Job.ID != j2.ID {
			t.Fatalf("poll after fresh sample = %+v, %v; want j2 (#%d)", w2, err, j2.ID)
		}
	})

	t.Run("project-scoped deferral on claude-only runner defers strict project only (7230.13)", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		strictProj := be.project(be.admin, "StrictDefer", "")
		if _, err := be.s.db.W.Exec(`INSERT INTO autopilot_settings(user_id, project_id, enabled, limits, updated_at) VALUES (?,?,1,?,?)`,
			be.admin.User.ID, strictProj.ID, `{"week_ahead":5}`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		yes := true
		claudeOnly, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-only-proj",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureGatewayAudit},
		})
		if err != nil {
			t.Fatal(err)
		}
		openLLMsBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-proj-peer")

		// 28% at ~18% even (+10 ahead): over strictProj (+5) but under owner default (+15).
		resetsAt := now.Add(5*24*time.Hour + 18*time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 28.0, resetsAt.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
		raw, _ := json.Marshal(AgentJob{
			CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "Audit", Repo: "https://git.example/me/app.git",
			Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
		})
		jStrict, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: strictProj.ID, Input: raw, Source: auditSource, SourceID: 1, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		jDefault, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, SourceID: 2, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		// claudeOnly MUST skip jStrict (strictProj over pace) and claim jDefault (healthy)!
		zero := 0.0
		wClaude, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeOnly.ID, Wait: &zero})
		if err != nil || wClaude.Job == nil || wClaude.Job.ID != jDefault.ID {
			t.Fatalf("claudeOnly poll = %+v, %v; want jDefault (#%d), must defer jStrict (#%d)", wClaude, err, jDefault.ID, jStrict.ID)
		}
		wClaude2, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeOnly.ID, Wait: &zero})
		if err != nil || wClaude2.Job != nil {
			t.Fatalf("claudeOnly second poll = %+v, %v; want nil (jStrict deferred)", wClaude2, err)
		}
		wOpen, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
		if err != nil || wOpen.Job == nil || wOpen.Job.ID != jStrict.ID {
			t.Fatalf("openLLMsBox poll = %+v, %v; want jStrict (#%d)", wOpen, err, jStrict.ID)
		}
		if h := agentJobOf(t, wOpen.Job).Helpers; h == nil || h.CLI != helperFallbackCLI {
			t.Fatalf("openLLMsBox helpers = %+v, want %q", h, helperFallbackCLI)
		}
	})

	t.Run("in-flight SQL queries use indexes (7230.25)", func(t *testing.T) {
		e := newEnv(t)
		planOf := func(query string, args ...any) string {
			rows, err := e.s.db.R.Query("EXPLAIN QUERY PLAN "+query, args...)
			if err != nil {
				t.Fatalf("EXPLAIN %s: %v", query, err)
			}
			defer rows.Close()
			var lines []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				lines = append(lines, detail)
			}
			return strings.Join(lines, "\n")
		}
		runPlan := planOf(sqlClaudeInFlightRunning, e.admin.User.ID, int64(0), JobAgent, JobReview, JobAudit)
		if !strings.Contains(runPlan, "USING INDEX runner_jobs_queue") {
			t.Fatalf("running in-flight query plan missing runner_jobs_queue index:\n%s", runPlan)
		}
		finPlan := planOf(sqlClaudeInFlightFinished, int64(1000), e.admin.User.ID, int64(0), JobAgent, JobReview, JobAudit)
		if !strings.Contains(finPlan, "USING INDEX runner_jobs_prune") {
			t.Fatalf("finished in-flight query plan missing runner_jobs_prune index:\n%s", finPlan)
		}
	})

	t.Run("last-slot Claude audit dispatched during pace hold keeps helpers when hold lifts", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		yes := true
		claudeOnly, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-only-keep-helpers",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
			Features: []string{FeatureAudit},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Seed Claude over pace (not exhausted): 60% vs ~18% even.
		resetsAt := now.Add(5*24*time.Hour + 18*time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 60.0, resetsAt.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		// Queue a single-slot Claude audit with Claude helpers while Claude is pace-held.
		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			Project:      be.p.Key,
			Repo:         "me/app",
			Target:       "branch",
			Ref:          "feat-keep-helpers",
			Base:         "main",
			Instructions: "Audit this change",
			purpose:      AuditReview,
			chain:        []AgentModel{{CLI: claudeCLI, Model: "sonnet"}},
			owner:        be.admin.User.ID,
			helpers:      &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		_ = a

		// While pace-held, claudeOnly cannot claim the queued Claude audit job.
		zero := 0.0
		wHeld, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeOnly.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if wHeld.Job != nil {
			t.Fatalf("expected queued Claude audit to stay held while over pace, got job #%d", wHeld.Job.ID)
		}

		// Lift the pace hold by recording a fresh healthy sample after weekly reset.
		later := now.Add(2 * time.Minute)
		be.setClock(later)
		resetsAt2 := resetsAt.Add(7 * 24 * time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			be.admin.User.ID, later.UnixMilli(), QuotaPoolClaude, "seven_day", 10.0, resetsAt2.UnixMilli(), "eshu"); err != nil {
			t.Fatal(err)
		}

		wClaim, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeOnly.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if wClaim.Job == nil {
			t.Fatalf("expected claudeOnly to claim audit job after pace hold cleared")
		}
		got := agentJobOf(t, wClaim.Job)
		if got.Helpers == nil || got.Helpers.CLI != claudeCLI {
			t.Fatalf("expected Claude audit helpers to be preserved after hold lifted, got Helpers=%+v HelpersOmitted=%q", got.Helpers, got.HelpersOmitted)
		}
	})

	t.Run("live quota guard hold reports PauseGuard kind not exhausted", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		// Activate a live quota guard hold without hitting 99% exhaustion.
		seedGuardHold(t, be.s, be.admin.User.ID, now.Add(-time.Minute), now.Add(30*time.Minute), GuardRuleBurst)

		cache := be.s.newClaudeQuotaCache(be.s.db.R, be.admin.User.ID)
		kind, err := be.s.claudeHelpersQuotaHoldKindCachedQ(be.ctx, be.s.db.R, cache, be.admin.User.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if kind != PauseGuard {
			t.Fatalf("cached helper hold kind under live guard = %q, want %q", kind, PauseGuard)
		}
		kindUncached, err := be.s.claudeHelpersQuotaHoldKindCachedQ(be.ctx, be.s.db.R, nil, be.admin.User.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if kindUncached != PauseGuard {
			t.Fatalf("uncached helper hold kind under live guard = %q, want %q", kindUncached, PauseGuard)
		}
	})

	t.Run("in-flight hold reports triggering window count only", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 27, 23, 10, 0, 0, time.UTC)
		be.setClock(now)

		yes := true
		if _, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-inflight-window",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
			Features: []string{FeatureAudit},
		}); err != nil {
			t.Fatal(err)
		}

		// Enqueue and finish 3 Claude jobs 90s ago (within claudeInFlightLag).
		for i := range 3 {
			raw, _ := json.Marshal(AgentJob{CLI: claudeCLI, Model: "sonnet", Prompt: "work", Repo: "https://git.example/me/app.git", Base: "main"})
			j, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
				Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: raw, Source: auditSource, SourceID: int64(100 + i), Timeout: 600,
			})
			if err != nil {
				t.Fatal(err)
			}
			fin := now.Add(-90 * time.Second).UnixMilli()
			if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state='done', started_at=?, finished_at=? WHERE id=?`, fin-10000, fin, j.ID); err != nil {
				t.Fatal(err)
			}
		}
		// 1 currently running Claude job.
		rawRun, _ := json.Marshal(AgentJob{CLI: claudeCLI, Model: "sonnet", Prompt: "running", Repo: "https://git.example/me/app.git", Base: "main"})
		jRun, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAudit, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: rawRun, Source: auditSource, SourceID: 200, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state='running', started_at=? WHERE id=?`, now.Add(-30*time.Second).UnixMilli(), jRun.ID); err != nil {
			t.Fatal(err)
		}

		// Week reading is old (3m ago -> sees all 3 finished + 1 running = 4),
		// well under cap (20% vs 50% even). Five-hour reading is fresh (10s ago ->
		// sees ONLY the 1 running job, NOT the 3 finished jobs) and at 89% (cap 90%).
		// Five-hour triggers the hold, so InFlightCount must be 1, not 4!
		weekPct, weekEven, fivePct := 20.0, 50.0, 89.0
		weekSampled := now.Add(-3 * time.Minute)
		fiveSampled := now.Add(-10 * time.Second)
		resets := now.Add(3 * 24 * time.Hour)
		fiveResets := now.Add(2 * time.Hour)
		m := &AutopilotMeter{
			MeasuredAt:   now,
			ActivePool:   QuotaPoolClaude,
			WeekPercent:  &weekPct,
			WeekEven:     &weekEven,
			WeekResetsAt: &resets,
			FiveHour:     &fivePct,
			FiveResetsAt: &fiveResets,
			QuotaSampled: &weekSampled,
			FiveSampled:  &fiveSampled,
		}
		lim := waypointAutopilotDefaults()
		hold, err := be.s.claudeInFlightPaceHoldQ(be.ctx, be.s.db.R, be.admin.User.ID, m, lim, now, 0)
		if err != nil {
			t.Fatal(err)
		}
		if hold == nil || !hold.InFlight || hold.Kind != PauseFiveHour {
			t.Fatalf("hold = %+v, want InFlight PauseFiveHour", hold)
		}
		if hold.InFlightCount != 1 {
			t.Fatalf("InFlightCount = %d, want 1 (only five-hour window's running job, not week's 4)", hold.InFlightCount)
		}
	})
}
