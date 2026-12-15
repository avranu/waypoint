package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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

// TestBabysitNonClaudeNotBlockedByClaudeQuotaHold proves that non-Claude rounds
// (e.g. cli == "antigravity") are NOT blocked when Claude quota is paused or
// under a live guard hold.
func TestBabysitNonClaudeNotBlockedByClaudeQuotaHold(t *testing.T) {
	be := newBabysitEnv(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	be.setClock(now)
	yes := true
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: "claude", Version: "2.1", SignedIn: &yes},
			{Name: "antigravity", Version: "1.0", SignedIn: &yes},
		}
	})
	seedClaudeOverPace(t, be.s, be.admin.User.ID, now)
	seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(time.Hour), "burst hold")

	pr := be.open()
	if _, err := be.s.StartBabysit(be.ctx, be.agent, pr.ID, BabysitInput{Via: "ship", Model: "antigravity/gemini-4-neon"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci(pr.HeadSHA, CheckFailed)

	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("antigravity babysit blocked by Claude quota hold: jobs=%d babysit=%+v", len(jobs), be.babysit())
	}
	aj := be.jobInput(jobs[0])
	if aj.CLI != "antigravity" || aj.Model != "gemini-4-neon" {
		t.Fatalf("dispatched job CLI/Model = %s/%s, want antigravity/gemini-4-neon", aj.CLI, aj.Model)
	}
}

// TestWatchdogDoesNotFireClaudeAssessorUnderQuotaHold proves that the stale
// babysit watchdog neither disturbs a quota-resting babysit nor fires an
// Opus/Claude assessor on a stale needs_person babysit while Claude quota is
// held, and resumes once quota clears.
func TestWatchdogDoesNotFireClaudeAssessorUnderQuotaHold(t *testing.T) {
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

	t.Run("stale needs_person does not fire Claude assessor while quota held", func(t *testing.T) {
		be := startRested(t, BabysitNeedsPerson, "a round found nothing it could change", 7*time.Hour)
		now := be.clockNow()
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

		be.revive()
		if len(be.jobs()) != 0 {
			t.Fatalf("watchdog fired Claude assessor during phase=over: jobs=%v", be.jobs())
		}
		if b := be.babysit(); b.State != BabysitNeedsPerson || len(b.Rounds) != 0 {
			t.Fatalf("babysit changed during quota-deferred watchdog: state=%q rounds=%d", b.State, len(b.Rounds))
		}

		// Once quota clears, watchdog fires the assessor normally.
		be.setClock(now.Add(2 * time.Minute))
		cur := be.clockNow()
		if _, err := be.s.db.W.Exec(`UPDATE runners SET last_seen_at = ?`, cur.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
			Machine:  "laptop",
			Pool:     QuotaPoolClaude,
			Session:  "cli-1",
			SevenDay: &QuotaWindow{Percent: 15, ResetsAt: cur.Add(6 * 24 * time.Hour).UnixMilli()},
		}); err != nil {
			t.Fatal(err)
		}
		be.revive()
		if len(be.jobs()) != 1 || len(be.babysit().Rounds) != 1 || !be.babysit().Rounds[0].Assessor {
			t.Fatalf("after quota cleared, watchdog did not dispatch assessor: jobs=%v rounds=%+v", be.jobs(), be.babysit().Rounds)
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
		Name:     "chiron",
		Hostname: "chiron",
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
