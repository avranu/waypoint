package core

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

// During the 1-month window [2026-12-14T00:00:00Z, 2027-01-14T18:00:00Z),
// complex babysit rounds (rungStrong and Claude rungAssessor) temporarily
// escalate to claude-fable-5-2 while simple first-pass rounds (rungBase),
// explicit downgrades (--model haiku), and non-Claude assessors stay on their
// baseline models. Manual/stored Fable remains refused/sanitized, RoundStats
// counts escalated strong rounds accurately, and at 2027-01-14T18:00:00Z the
// policy automatically reverts.
func TestTempFableBabysitActiveWindowAndAutoRevert(t *testing.T) {
	t.Run("active window escalates complex rungs and keeps round 1 on sonnet", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
		be.runnerOnline()
		pr := be.open()

		// Manual Fable is still refused even during the temporary window.
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Model: tempFableModel}); !IsInvalid(err) {
			t.Fatalf("manual fable StartBabysit = %v, want invalid", err)
		}

		be.start(pr)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)

		// Round 1 (rungBase): stays on sonnet, NOT escalated.
		jobs := be.jobs()
		if len(jobs) != 1 {
			t.Fatalf("round 1 jobs = %v", jobs)
		}
		in1 := be.jobInput(jobs[0])
		b := be.babysit()
		if in1.Model != babysitModel || in1.EscalatedFrom != "" || in1.EscalatedReason != "" || b.Rounds[0].Strong || b.Rounds[0].Assessor {
			t.Fatalf("round 1 should stay on sonnet without escalation: job=%+v round=%+v", in1, b.Rounds[0])
		}

		// Round 1 pushes nothing -> Round 2 (rungStrong): escalates to claude-fable-5-2.
		be.finish(jobs[0], false)
		jobs = be.jobs()
		b = be.babysit()
		if len(jobs) != 2 || !b.Rounds[1].Strong || b.Rounds[1].Model != tempFableModel || b.Rounds[1].EscalatedReason != "babysit strong rung" {
			t.Fatalf("round 2 strong = %+v jobs=%v", b.Rounds, jobs)
		}
		in2 := be.jobInput(jobs[1])
		if in2.CLI != "claude" || in2.Model != tempFableModel || in2.EscalatedFrom != escalateModel || in2.EscalatedReason != "babysit strong rung" {
			t.Fatalf("round 2 job = %+v", in2)
		}

		// Round 2 pushes nothing -> Round 3 (rungAssessor): advances past rungStrong
		// (proving isStrongRound recognized the Fable strong round) and escalates
		// Claude assessor to claude-fable-5-2.
		be.finish(jobs[1], false)
		jobs = be.jobs()
		b = be.babysit()
		if len(jobs) != 3 || !b.Rounds[2].Assessor || b.Rounds[2].Model != tempFableModel || b.Rounds[2].EscalatedReason != "babysit assessor rung" {
			t.Fatalf("round 3 assessor = %+v jobs=%v", b.Rounds, jobs)
		}
		in3 := be.jobInput(jobs[2])
		if in3.CLI != "claude" || in3.Model != tempFableModel || in3.Effort != assessorEffort || in3.EscalatedFrom != escalateModel || in3.EscalatedReason != "babysit assessor rung" {
			t.Fatalf("round 3 job = %+v", in3)
		}

		// RoundStats metrics count the Fable strong round and escalated rounds accurately (4613.21).
		st, err := be.s.GetRoundStats(be.ctx, be.admin, "", 7, false)
		if err != nil {
			t.Fatal(err)
		}
		if st.Rounds != 3 || st.Strong != 1 || st.Assessor != 1 || st.Escalated != 2 {
			t.Fatalf("round stats = %+v, want rounds=3 strong=1 assessor=1 escalated=2", st)
		}
	})

	t.Run("stored fable still runs round 1 on sonnet during active window", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		if _, err := be.s.db.W.Exec(`UPDATE babysits SET model = ? WHERE pr_id = ?`, tempFableModel, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.ci("7777777aaaa", CheckFailed)
		jobs := be.jobs()
		if len(jobs) != 1 {
			t.Fatalf("jobs = %v", jobs)
		}
		if in := be.jobInput(jobs[0]); in.Model != babysitModel || in.EscalatedReason != "" {
			t.Fatalf("stored fable round 1 ran on %q (reason %q), want %q", in.Model, in.EscalatedReason, babysitModel)
		}
	})

	t.Run("explicit haiku downgrade is not overridden on strong or assessor rung", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Model: "haiku"}); err != nil {
			t.Fatal(err)
		}
		be.ci("7777777aaaa", CheckFailed)
		be.finish(be.jobs()[0], false)
		be.finish(be.jobs()[1], false)
		jobs := be.jobs()
		if len(jobs) != 3 {
			t.Fatalf("jobs = %v", jobs)
		}
		for _, idx := range []int{1, 2} {
			if in := be.jobInput(jobs[idx]); in.Model == tempFableModel || in.EscalatedReason != "" {
				t.Fatalf("explicit haiku babysit round %d should not escalate to fable: %+v", idx+1, in)
			}
		}
	})

	t.Run("antigravity assessor is untouched during active window (WP-2394 coordination)", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
		got, esc := be.s.tempFableForBabysit("antigravity", rungAssessor, babysitModel, "gemini-4-neon-high")
		if got != "gemini-4-neon-high" || esc != nil {
			t.Fatalf("antigravity assessor = (%q, %+v), want untouched gemini-4-neon-high", got, esc)
		}
	})

	t.Run("automatically reverts at exact expiry 2027-01-14T18:00:00Z", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(tempFableDefaultUntil) // exact expiry boundary
		be.runnerOnline()
		be.start(be.open())
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		be.finish(be.jobs()[0], false)
		be.finish(be.jobs()[1], false)
		jobs := be.jobs()
		b := be.babysit()
		if len(jobs) != 3 {
			t.Fatalf("jobs = %v", jobs)
		}
		for i, wantModel := range []string{babysitModel, escalateModel, escalateModel} {
			in := be.jobInput(jobs[i])
			if in.Model != wantModel || in.EscalatedFrom != "" || in.EscalatedReason != "" {
				t.Errorf("post-expiry round %d: model=%q escalated=(%q,%q), want %q with no escalation", i+1, in.Model, in.EscalatedFrom, in.EscalatedReason, wantModel)
			}
		}
		if b.Rounds[1].EscalatedReason != "" || b.Rounds[2].EscalatedReason != "" {
			t.Errorf("post-expiry rounds recorded escalation: %+v", b.Rounds)
		}
	})

	t.Run("pre-window, config off, and malformed config fail closed", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(tempFableStart.Add(-time.Second))
		if _, active := be.s.tempFableWindowActive(); active {
			t.Fatal("window active 1s before start")
		}
		be.setClock(tempFableDefaultUntil.Add(-time.Second))
		if _, active := be.s.tempFableWindowActive(); !active {
			t.Fatal("window inactive 1s before expiry")
		}
		for _, off := range []string{"off", "disable", "disabled", "0", "false", "none"} {
			be.s.cfg.FableEscalateUntil = off
			if _, active := be.s.tempFableWindowActive(); active {
				t.Fatalf("window active when config is %q", off)
			}
		}
		// Malformed values fail closed so a typo like "of" or "2027-01-14" never keeps escalation on (4613.13, 4613.27).
		for _, bad := range []string{"of", "2027-01-14", "not-a-date"} {
			be.s.cfg.FableEscalateUntil = bad
			if _, active := be.s.tempFableWindowActive(); active {
				t.Fatalf("malformed FableEscalateUntil %q failed open", bad)
			}
		}
		be.s.cfg.FableEscalateUntil = "2026-12-31T00:00:00Z"
		be.setClock(time.Date(2026, 12, 30, 23, 59, 59, 0, time.UTC))
		if until, active := be.s.tempFableWindowActive(); !active || !until.Equal(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("custom expiry before = (%v, %v)", until, active)
		}
		be.setClock(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))
		if _, active := be.s.tempFableWindowActive(); active {
			t.Fatal("custom expiry did not revert at exact timestamp")
		}
	})
}

// High-stakes Claude reviewers and complex Claude audits (high-stakes bar or
// retries) escalate to claude-fable-5-2 during the active window, record the
// actual escalated model on settleAudit, and revert automatically at expiry;
// routine/normal/elevated audits and reviewers stay on their baseline models.
func TestTempFableReviewerAndAuditEscalation(t *testing.T) {
	e := newEnv(t)
	active := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	e.setClock(active)

	// High-stakes Claude reviewer escalates; normal, elevated, and unknown do not.
	if m, esc := e.s.tempFableForReviewer(roundStakes{tier: StakesHigh}); m.Model != tempFableModel || esc == nil || reviewerNameFor(m) != "Fable review" {
		t.Fatalf("high-stakes reviewer = (%+v, %+v, %q)", m, esc, reviewerNameFor(m))
	}
	for _, st := range []roundStakes{{tier: StakesNormal}, {tier: StakesElevated}, {tier: ""}} {
		if m, esc := e.s.tempFableForReviewer(st); m.Model == tempFableModel || esc != nil {
			t.Errorf("stakes %q should not escalate reviewer: %+v %+v", st.tier, m, esc)
		}
	}
	if got := reviewerLabel(&CodeAudit{ID: 42, Model: "claude/" + tempFableModel}); got != "Fable review #42" {
		t.Errorf("reviewerLabel(fable) = %q, want Fable review #42", got)
	}
	// Fable trust seed is active only inside the temporary window and reverts at expiry (4613.3).
	trust, err := e.s.reviewerTrust(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude-fable-5-2", "claude fable (runner)", "claude claude-fable-5-2 (runner)"} {
		if !trust.trusts(name) {
			t.Errorf("reviewerTrust during window did not trust %q", name)
		}
	}
	e.setClock(tempFableDefaultUntil)
	expiredTrust, err := e.s.reviewerTrust(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude-fable-5-2", "claude fable (runner)", "claude claude-fable-5-2 (runner)"} {
		if expiredTrust.trusts(name) {
			t.Errorf("reviewerTrust after expiry still trusted %q", name)
		}
	}
	e.setClock(active)

	// Complex Claude audits escalate; routine/haiku/auxiliary audits do not.
	sonnet := AgentModel{CLI: "claude", Model: "sonnet"}
	haiku := AgentModel{CLI: "claude", Model: "haiku"}
	if m, esc := e.s.tempFableForAudit(&CodeAudit{Weakest: trustedAuditBar}, sonnet); m.Model != tempFableModel || esc == nil {
		t.Fatalf("high-stakes Claude audit = (%+v, %+v)", m, esc)
	}
	if m, esc := e.s.tempFableForAudit(&CodeAudit{Weakest: reviewFloorBar, Retries: 1}, sonnet); m.Model != tempFableModel || esc == nil {
		t.Fatalf("retried Claude audit = (%+v, %+v)", m, esc)
	}
	for name, a := range map[string]*CodeAudit{
		"routine floor":  {Weakest: reviewFloorBar, Retries: 0},
		"elevated first": {Weakest: elevatedAuditBar, Retries: 0},
		"footprint":      {Purpose: AuditFootprint, Weakest: trustedAuditBar, Retries: 2},
		"check":          {Purpose: AuditCheck, Weakest: trustedAuditBar, Retries: 2},
		"objective":      {Purpose: AuditObjective, Weakest: trustedAuditBar, Retries: 2},
	} {
		if m, esc := e.s.tempFableForAudit(a, sonnet); m.Model != "sonnet" || esc != nil {
			t.Errorf("%s should not escalate: %+v %+v", name, m, esc)
		}
	}
	if m, esc := e.s.tempFableForAudit(&CodeAudit{Weakest: trustedAuditBar, Retries: 2}, haiku); m.Model != "haiku" || esc != nil {
		t.Errorf("haiku audit should not escalate: %+v %+v", m, esc)
	}

	// End-to-end audit job dispatch + settleAudit records claude/claude-fable-5-2.
	ae := newAgentEnv(t)
	ae.setClock(active)
	au, err := ae.s.RequestAudit(ae.ctx, SystemActor(), AuditInput{
		Project: ae.p.Key, Target: "branch", Ref: "feat", Base: "main",
		Via: "system", owner: ae.admin.User.ID, weakest: trustedAuditBar,
		chain: []AgentModel{sonnet},
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	got, err := ae.s.GetAudit(ae.ctx, ae.admin, au.ID)
	if err != nil || got.JobID == nil {
		t.Fatalf("audit = %+v err=%v", got, err)
	}
	var rawIn string
	if err := ae.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&rawIn); err != nil {
		t.Fatal(err)
	}
	var aj AgentJob
	if err := json.Unmarshal([]byte(rawIn), &aj); err != nil {
		t.Fatal(err)
	}
	if aj.Model != tempFableModel || aj.EscalatedFrom != "sonnet" || aj.EscalatedReason != "high-stakes Claude audit" {
		t.Fatalf("audit runner job = %+v", aj)
	}
	// Finish the job even without result.model to prove settleAudit reads the
	// actual job model accurately.
	res, _ := json.Marshal(map[string]any{
		"structured": map[string]any{"summary": "Clean.", "findings": []any{}},
	})
	if _, err := ae.s.db.W.Exec(`UPDATE runner_jobs SET state = 'done', result = ?, finished_at = ? WHERE id = ?`, string(res), ae.s.nowMS(), *got.JobID); err != nil {
		t.Fatal(err)
	}
	ae.s.settleAudit(ae.ctx, au.ID, *got.JobID)
	got, err = ae.s.GetAudit(ae.ctx, ae.admin, au.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "claude/"+tempFableModel || len(got.Attempts) == 0 || got.Attempts[0].Model != "claude/"+tempFableModel {
		t.Fatalf("settled audit model = %q attempts = %+v, want claude/%s", got.Model, got.Attempts, tempFableModel)
	}

	// Post-expiry reverts reviewer, audit, and already-queued Fable reviewer chains to sonnet (4613.5).
	e.setClock(tempFableDefaultUntil)
	if m, esc := e.s.tempFableForReviewer(roundStakes{tier: StakesHigh}); m.Model != "sonnet" || esc != nil {
		t.Errorf("post-expiry reviewer = (%+v, %+v), want sonnet", m, esc)
	}
	if m, esc := e.s.tempFableForAudit(&CodeAudit{Weakest: trustedAuditBar, Retries: 2}, sonnet); m.Model != "sonnet" || esc != nil {
		t.Errorf("post-expiry audit = (%+v, %+v), want sonnet", m, esc)
	}
	fableModel := AgentModel{CLI: "claude", Model: tempFableModel}
	if m, esc := e.s.tempFableForAudit(&CodeAudit{Purpose: AuditReview, requestKey: "review-round:7:sonnet"}, fableModel); m.Model != "sonnet" || esc != nil {
		t.Errorf("post-expiry queued Fable reviewer chain = (%+v, %+v), want reverted sonnet", m, esc)
	}

	// settleAudit also honors explicit result["model"] when present (4613.26).
	ae.setClock(active)
	au2, err := ae.s.RequestAudit(ae.ctx, SystemActor(), AuditInput{
		Project: ae.p.Key, Target: "branch", Ref: "feat2", Base: "main",
		Via: "system", owner: ae.admin.User.ID, weakest: trustedAuditBar,
		chain: []AgentModel{sonnet},
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	got2, err := ae.s.GetAudit(ae.ctx, ae.admin, au2.ID)
	if err != nil || got2.JobID == nil {
		t.Fatalf("audit2 = %+v err=%v", got2, err)
	}
	resWithModel, _ := json.Marshal(map[string]any{
		"model":      tempFableModel,
		"structured": map[string]any{"summary": "Clean.", "findings": []any{}},
	})
	if _, err := ae.s.db.W.Exec(`UPDATE runner_jobs SET state = 'done', result = ?, finished_at = ? WHERE id = ?`, string(resWithModel), ae.s.nowMS(), *got2.JobID); err != nil {
		t.Fatal(err)
	}
	ae.s.settleAudit(ae.ctx, au2.ID, *got2.JobID)
	got2, err = ae.s.GetAudit(ae.ctx, ae.admin, au2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Model != "claude/"+tempFableModel {
		t.Fatalf("settled audit2 model = %q, want claude/%s", got2.Model, tempFableModel)
	}
}

// Non-system callers cannot spoof EscalatedFrom/EscalatedReason on runner jobs.
func TestTempFableEnqueueStripsSpoofedEscalation(t *testing.T) {
	e := newEnv(t)
	yes := true
	e.runner(e.admin, "box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	raw, _ := json.Marshal(AgentJob{
		CLI: "claude", Model: tempFableModel, Prompt: "hi", Repo: "https://git.example.com/a/b.git",
		EscalatedFrom: "sonnet", EscalatedReason: "spoofed",
	})
	userJob, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: JobAgent, Input: raw})
	if err != nil {
		t.Fatal(err)
	}
	var gotRaw string
	if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, userJob.ID).Scan(&gotRaw); err != nil {
		t.Fatal(err)
	}
	var aj AgentJob
	_ = json.Unmarshal([]byte(gotRaw), &aj)
	if aj.EscalatedFrom != "" || aj.EscalatedReason != "" {
		t.Fatalf("user-queued job kept spoofed escalation metadata: %+v", aj)
	}

	sysJob, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: e.admin.User.ID, Input: raw, Source: babysitSource, SourceID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, sysJob.ID).Scan(&gotRaw); err != nil {
		t.Fatal(err)
	}
	aj = AgentJob{}
	_ = json.Unmarshal([]byte(gotRaw), &aj)
	if aj.EscalatedFrom != "sonnet" || aj.EscalatedReason != "spoofed" {
		t.Fatalf("system-queued job lost escalation metadata: %+v", aj)
	}
}

// During the temporary Fable window, GuardPolicy advertises TempAllowedModels
// and TempAllowedUntil (and omits both on expiry), while guardBaseline counts
// escalated runner job spend without polluting Baseline.Models with Fable.
func TestTempFableQuotaGuardPolicyAndBaselineIsolation(t *testing.T) {
	l := newLiveEnv(t)
	active := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	l.setClock(active)

	res := l.pulse(nil)
	if res.Guard == nil || res.Guard.Policy == nil {
		t.Fatalf("missing guard policy: %+v", res.Guard)
	}
	if !slices.Equal(res.Guard.Policy.TempAllowedModels, []string{tempFableModel}) ||
		res.Guard.Policy.TempAllowedUntil == nil || !res.Guard.Policy.TempAllowedUntil.Equal(tempFableDefaultUntil) {
		t.Fatalf("active window guard policy = %+v", res.Guard.Policy)
	}
	live, err := l.s.QuotaGuardLiveState(l.ctx, l.me, "", 7)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(live.Policy.TempAllowedModels, []string{tempFableModel}) || live.Policy.TempAllowedUntil == nil {
		t.Fatalf("live state missing temp allowed models: %+v", live.Policy)
	}

	// Insert one normal sonnet runner job, one temporarily escalated fable
	// runner job, and a shared-session hour with both sonnet and escalated fable
	// usage to verify:
	// 1. Daily QuotaGuardCheck counts all automation spend accurately.
	// 2. 28-day guardBaseline excludes temporary escalated Fable spend from
	//    Sessions, HourMax/HourP95, SessionP50/P90, and Models (4613.2).
	// 3. Usual-model (sonnet) spend in the same session-hour as an escalated
	//    Fable job is NOT dropped from Baseline.Models (4613.8).
	hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
	sonnetIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "r1", Repo: "https://x.test/a/b.git"})
	fableIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: tempFableModel, EscalatedFrom: "opus", EscalatedReason: "babysit strong rung", Prompt: "r2", Repo: "https://x.test/a/b.git"})
	l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, JobAgent, "round 1", "claude", string(sonnetIn), "done", 600, babysitSource, `{"session_id":"sess-sonnet","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
	l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, JobAgent, "round 2", "claude", string(fableIn), "done", 600, babysitSource, `{"session_id":"sess-fable","tokens":{"cost_usd":50}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(20*time.Minute).UnixMilli())
	// Same session ("sess-shared") runs sonnet then escalated fable in the same hour.
	l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, JobAgent, "shared 1", "claude", string(sonnetIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(5*time.Minute).UnixMilli())
	l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, JobAgent, "shared 2", "claude", string(fableIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.Add(10*time.Minute).UnixMilli(), hour.Add(10*time.Minute).UnixMilli(), hour.Add(20*time.Minute).UnixMilli())
	// usage_hours: 1M output on sonnet ($10) + 1M output on fable ($50) + shared ($10 sonnet + $50 fable).
	l.exec(`INSERT INTO usage_hours(user_id, machine, hour, repo, model, kind, session, messages, input, output, cache_write_5m, cache_write_1h, cache_read) VALUES
		(?, 'box', ?, 'acme/app', 'claude-sonnet-5-5', 'main', 'sess-sonnet', 1, 0, 1000000, 0, 0, 0),
		(?, 'box', ?, 'acme/app', 'claude-fable-5-2', 'main', 'sess-fable', 1, 0, 1000000, 0, 0, 0),
		(?, 'box', ?, 'acme/app', 'claude-sonnet-5-5', 'main', 'sess-shared', 1, 0, 1000000, 0, 0, 0),
		(?, 'box', ?, 'acme/app', 'claude-fable-5-2', 'main', 'sess-shared', 1, 0, 1000000, 0, 0, 0)`,
		l.me.User.ID, hour.UnixMilli(), l.me.User.ID, hour.UnixMilli(), l.me.User.ID, hour.UnixMilli(), l.me.User.ID, hour.UnixMilli())

	// Daily check still records total spend ($120 = $20 sonnet + $100 fable).
	chk, err := l.s.quotaGuardCheck(l.ctx, l.me.User.ID, hour, hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if chk.AutomationUSD < 119.9 || chk.AutomationUSD > 120.1 {
		t.Fatalf("daily check AutomationUSD = %v, want 120", chk.AutomationUSD)
	}

	// 28-day guardBaseline excludes escalated Fable spend ($100) while keeping both Sonnet runs ($20).
	bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
	if err != nil {
		t.Fatal(err)
	}
	if bl.HourMax < 19.9 || bl.HourMax > 20.1 {
		t.Fatalf("baseline HourMax = %v, want 20 (escalated fable spend must not inflate baseline)", bl.HourMax)
	}
	if bl.Sessions != 2 {
		t.Fatalf("baseline Sessions = %d, want 2 non-escalated sonnet sessions (bl=%+v)", bl.Sessions, bl)
	}
	if _, polluted := bl.Models[tempFableModel]; polluted {
		t.Fatalf("temporarily escalated fable job polluted baseline models: %+v", bl.Models)
	}
	if share := bl.Models["claude-sonnet-5-5"]; share != 1 {
		t.Fatalf("baseline sonnet share = %v, want 1 (models=%+v)", share, bl.Models)
	}

	// At exact expiry 2027-01-14T18:00:00Z, TempAllowedModels and TempAllowedUntil vanish.
	l.setClock(tempFableDefaultUntil)
	res = l.pulse(nil)
	if len(res.Guard.Policy.TempAllowedModels) != 0 || res.Guard.Policy.TempAllowedUntil != nil {
		t.Fatalf("expired guard policy still allowed temp models: %+v", res.Guard.Policy)
	}
	if strings.Contains(strings.Join(res.Guard.Policy.Models, ","), "fable") {
		t.Fatalf("expired guard policy usual models polluted with fable: %+v", res.Guard.Policy.Models)
	}
}

// End-to-end review-round dispatch during the active window (4613.7, 4613.22,
// 4613.25, 4613.28):
//  1. A slow high-stakes gateway audit spawns a Fable Claude reviewer with
//     escalated_from/escalated_reason set and logs "temporary fable escalation"
//     once (not twice) with structured attributes.
//  2. A running high-stakes claude/sonnet primary audit is recognized by
//     sameAsReviewer so no duplicate Fable reviewer spawns beside it.
func TestTempFableReviewRoundDispatchAndServerLogs(t *testing.T) {
	active := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	t.Run("high-stakes slow audit spawns Fable reviewer and logs once", func(t *testing.T) {
		a, box := auditAPEnv(t)
		var logs bytes.Buffer
		a.s.log = slog.New(slog.NewTextHandler(&logs, nil))
		a.setClock(active)
		// Refresh runner heartbeat at the active-window timestamp so the runner stays online.
		a.poll(a.admin, box, RunnerPoll{})

		first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Auth change", Agent: "claude", Priority: "urgent"})
		a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
		a.finish(first.Key)
		a.grokPR(first.ID, 7, "aaa")
		a.stopWith("Shipped as #7.")
		st := a.step()
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, st.sessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
			VALUES (?, ?, ?, 'acme/app', 'aaa', 'floor:sensitive_path', 'review', '{"files":1,"added":10,"sensitive":["internal/auth/login.go"]}', ?)`,
			st.reviewID.Int64, first.ID, a.p.ID, active.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		a.tick(61 * time.Second)
		if d := a.step().detail; !strings.Contains(d, "a Fable review in a new session starts beside it") {
			t.Fatalf("wait detail = %q, want Fable review", d)
		}
		for range 7 {
			a.tick(10 * time.Minute)
		}
		a.s.Wait()
		rv, err := a.s.roundReviewer(a.ctx, st.reviewID.Int64)
		if err != nil || rv == nil || rv.JobID == nil {
			t.Fatalf("roundReviewer = %+v err=%v", rv, err)
		}
		var rawIn string
		if err := a.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *rv.JobID).Scan(&rawIn); err != nil {
			t.Fatal(err)
		}
		var aj AgentJob
		if err := json.Unmarshal([]byte(rawIn), &aj); err != nil {
			t.Fatal(err)
		}
		if aj.CLI != "claude" || aj.Model != tempFableModel || aj.EscalatedFrom != "sonnet" || aj.EscalatedReason != fableReasonHighStakesReviewer {
			t.Fatalf("reviewer runner job = %+v", aj)
		}
		logOut := logs.String()
		if n := strings.Count(logOut, `msg="temporary fable escalation"`); n != 1 {
			t.Fatalf("expected 1 temporary fable escalation server log, got %d:\n%s", n, logOut)
		}
		for _, want := range []string{`from=sonnet`, `to=claude-fable-5-2`, `reason="high-stakes Claude reviewer"`, `until=2027-01-14T18:00:00Z`} {
			if !strings.Contains(logOut, want) {
				t.Errorf("server log missing %s:\n%s", want, logOut)
			}
		}
	})

	t.Run("running high-stakes sonnet primary audit matches sameAsReviewer", func(t *testing.T) {
		a, box := auditAPEnv(t)
		a.setClock(active)
		a.poll(a.admin, box, RunnerPoll{})
		if _, err := a.s.SetAuditModelSettings(a.ctx, a.admin, AuditModelSettingsInput{Models: &[]string{"claude/sonnet"}}); err != nil {
			t.Fatal(err)
		}
		first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Auth change", Agent: "claude", Priority: "urgent"})
		a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
		a.finish(first.Key)
		a.grokPR(first.ID, 8, "bbb")
		a.stopWith("Shipped as #8.")
		st := a.step()
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, st.sessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
			VALUES (?, ?, ?, 'acme/app', 'bbb', 'floor:sensitive_path', 'review', '{"files":1,"added":10,"sensitive":["internal/auth/login.go"]}', ?)`,
			st.reviewID.Int64, first.ID, a.p.ID, active.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		a.tick(61 * time.Second)
		_, primary := a.roundAuditRow(st.reviewID.Int64)
		if primary == nil || primary.JobID == nil {
			t.Fatalf("expected running primary audit, got %+v", primary)
		}
		// Past patience: the running primary claude/sonnet audit was escalated to Fable,
		// so sameAsReviewer must match and NOT spawn a duplicate Fable reviewer.
		for range 7 {
			a.tick(10 * time.Minute)
		}
		if rv, _ := a.s.roundReviewer(a.ctx, st.reviewID.Int64); rv != nil {
			t.Fatalf("duplicate Fable reviewer spawned beside running high-stakes sonnet audit: %+v", rv)
		}
	})
}
