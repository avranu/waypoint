package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"
	"time"
)

// inFableWindow is a time inside the temporary escalation (WP-2405).
var inFableWindow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// fableBox is a runner with Claude Code and Antigravity whose wp knows of
// raised jobs, online at the clock's now.
func (e *env) fableBox(name string, features ...string) *Runner {
	e.t.Helper()
	yes := true
	return e.runner(e.admin, name, func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
		r.Features = append([]string{FeatureConfine, FeatureAudit, FeatureEscalatedModel}, features...)
	})
}

// claimAs is box taking the next job; it returns what the job runs with.
func (e *env) claimAs(box *Runner) (*RunnerClaim, AgentJob) {
	e.t.Helper()
	w := e.poll(e.admin, box, RunnerPoll{})
	if w.Job == nil {
		e.t.Fatal("no job was queued for the runner")
	}
	return w.Job, agentJobOf(e.t, w.Job)
}

// wantModel fails unless in runs on model, raised from the one given ("" for
// a job left on its own).
func wantModel(t *testing.T, what string, in AgentJob, model, from string) {
	t.Helper()
	if in.Model != model || in.EscalatedFrom != from || (in.EscalatedReason != "") != (from != "") {
		t.Fatalf("%s: runs on %q raised from %q (%q), want %q raised from %q", what, in.Model, in.EscalatedFrom, in.EscalatedReason, model, from)
	}
}

// fableBabysit is a babysit inside the window whose check failed, so its
// first round is queued.
func fableBabysit(t *testing.T, at time.Time, model string) *bsEnv {
	t.Helper()
	be := newBabysitEnv(t)
	be.setClock(at)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	if model != "" {
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Model: model}); err != nil {
			t.Fatal(err)
		}
	}
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	return be
}

// A babysit's strong round runs on Fable inside the window; its first round
// stays on its own model and its assessor stays on Antigravity (WP-2394).
// The ladder still goes by the model and rung each round was asked for, and
// the round records what it ran on.
func TestFableEscalationRaisesComplexRounds(t *testing.T) {
	be := fableBabysit(t, inFableWindow, "")
	if _, err := be.s.StartBabysit(be.ctx, be.admin, be.pr(7).ID, BabysitInput{Model: tempFableModel}); !IsInvalid(err) {
		t.Fatalf("a babysit asked for on Fable: %v, want invalid", err)
	}
	for i, want := range []struct{ asked, ran, reason string }{
		{babysitModel, babysitModel, ""},
		{babysitModel, tempFableModel, complexStrongRound},
		{assessorModel, assessorModel, ""},
	} {
		jobs := be.jobs()
		if len(jobs) != i+1 {
			t.Fatalf("round %d: jobs %v", i+1, jobs)
		}
		wantModel(t, "queued round", be.jobInput(jobs[i]), want.asked, "")
		from := ""
		if want.reason != "" {
			from = want.asked
		}
		j, in := be.claimAs(be.fableBox("laptop"))
		if j.ID != jobs[i] {
			t.Fatalf("round %d: claimed job %d, want %d", i+1, j.ID, jobs[i])
		}
		wantModel(t, "claimed round", in, want.ran, from)
		if in.EscalatedReason != want.reason {
			t.Fatalf("round %d: reason %q, want %q", i+1, in.EscalatedReason, want.reason)
		}
		wantModel(t, "stored input", be.jobInput(j.ID), want.ran, from)
		be.finish(j.ID, false)
	}
	b := be.babysit()
	if len(b.Rounds) != 3 {
		t.Fatalf("rounds %+v", b.Rounds)
	}
	strong, assessor := b.Rounds[1], b.Rounds[2]
	if b.Rounds[0].Ran != "" || !strong.Strong || strong.Model != babysitModel || strong.Ran != tempFableModel || strong.EscalatedReason != complexStrongRound ||
		!assessor.Assessor || assessor.CLI != assessorCLI || assessor.Model != assessorModel || assessor.Ran != "" || assessor.EscalatedReason != "" {
		t.Fatalf("rounds %+v", b.Rounds)
	}
	st, err := be.s.GetRoundStats(be.ctx, be.admin, "", 7, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rounds != 3 || st.Strong != 1 || st.Assessor != 1 || st.Escalated != 1 {
		t.Fatalf("round stats %+v, want 3 rounds, 1 strong, 1 assessor, 1 escalated", st)
	}
}

// What leaves a complex round on the model it was asked for.
func TestFableEscalationLeavesTheJobAlone(t *testing.T) {
	last := tempFableDefaultUntil.Add(-time.Second)
	earlyNeonCutoff := tempNeonStart.Add(12 * time.Hour)
	for name, tc := range map[string]struct {
		claimed   time.Time
		neonUntil *time.Time // nil = default tempFableStart; zero = off
		until     time.Time  // the Fable window's end; zero = off
		old       bool       // the runner's wp doesn't know of raised jobs
		model     string     // the babysit's own
		want      string     // what the strong round runs on
		raised    bool
	}{
		"inside the window":                    {claimed: inFableWindow, until: tempFableDefaultUntil, want: tempFableModel, raised: true},
		"a second before it ends":              {claimed: last, until: tempFableDefaultUntil, want: tempFableModel, raised: true},
		"queued inside it, claimed as it ends": {claimed: tempFableDefaultUntil, until: tempFableDefaultUntil, want: babysitModel},
		"long after it":                        {claimed: tempFableDefaultUntil.AddDate(0, 2, 0), until: tempFableDefaultUntil, want: babysitModel},
		"before it starts":                     {claimed: tempNeonStart.Add(-time.Second), until: tempFableDefaultUntil, want: babysitModel},
		"at neon start boundary":               {claimed: tempNeonStart, until: tempFableDefaultUntil, want: assessorModel, raised: true},
		"pre-reset window escalates to neon":   {claimed: tempFableStart.Add(-time.Second), until: tempFableDefaultUntil, want: assessorModel, raised: true},
		"pre-reset with fable turned off":      {claimed: tempFableStart.Add(-time.Second), want: assessorModel, raised: true},
		"pre-reset with neon turned off":       {claimed: tempFableStart.Add(-time.Second), neonUntil: new(time.Time), until: tempFableDefaultUntil, want: babysitModel},
		"pre-reset with neon cut short":        {claimed: earlyNeonCutoff, neonUntil: &earlyNeonCutoff, until: tempFableDefaultUntil, want: babysitModel},
		"at fable start boundary":              {claimed: tempFableStart, until: tempFableDefaultUntil, want: tempFableModel, raised: true},
		"turned off":                           {claimed: inFableWindow, want: babysitModel},
		"an older runner":                      {claimed: inFableWindow, until: tempFableDefaultUntil, old: true, want: babysitModel},
		"a babysit on haiku":                   {claimed: inFableWindow, until: tempFableDefaultUntil, model: "haiku", want: "haiku"},
		"a babysit on haiku, by its full id":   {claimed: inFableWindow, until: tempFableDefaultUntil, model: "claude-haiku-5-5", want: "claude-haiku-5-5"},
		"a babysit on sonnet, by its full id":  {claimed: inFableWindow, until: tempFableDefaultUntil, model: "claude-sonnet-5-5", want: tempFableModel, raised: true},
	} {
		t.Run(name, func(t *testing.T) {
			be := fableBabysit(t, tc.claimed.Add(-time.Minute*30), tc.model)
			if tc.neonUntil != nil {
				be.s.neonUntil = *tc.neonUntil
			}
			be.s.fableUntil = tc.until
			be.finish(be.jobs()[0], false)
			if b := be.babysit(); len(b.Rounds) != 2 || !b.Rounds[1].Strong || b.Rounds[1].Assessor {
				t.Fatalf("not at the strong round: %+v", b.Rounds)
			}
			be.setClock(tc.claimed)
			box := be.fableBox("laptop")
			if tc.old {
				box = be.runner(be.admin, "laptop", func(r *RunnerRegistration) { r.CLIs = []RunnerCLI{{Name: "claude"}} })
			}
			_, in := be.claimAs(box)
			from := ""
			if tc.raised {
				from = cmp(tc.model, babysitModel)
			}
			wantModel(t, "strong round", in, tc.want, from)
		})
	}
}

// Fable's own limit says nothing of the model the round was asked for: the
// round isn't counted, goes again at once on that model, isn't taken for the
// plan's quota running out, and Fable is tried again only once its limit
// lifts.
func TestFableRefusesARound(t *testing.T) {
	for name, msg := range map[string]string{
		"its weekly limit": "claude reported an error: You've hit your weekly limit · resets Dec 24, 5pm (UTC)",
		"no such model":    "claude reported an error: There's an issue with the selected model (claude-fable-5-2). It may not exist or you may not have access to it.",
	} {
		t.Run(name, func(t *testing.T) {
			be := fableBabysit(t, inFableWindow, "")
			be.finish(be.jobs()[0], false)
			j, in := be.claimAs(be.fableBox("laptop"))
			wantModel(t, "strong round", in, tempFableModel, babysitModel)
			be.failWith(j.ID, msg)
			be.step()
			b := be.babysit()
			if b.Round != 2 || len(b.Rounds) != 2 || b.JobID == 0 || b.JobID == j.ID || !b.Rounds[1].Strong || b.Rounds[1].Model != babysitModel || b.Rounds[1].Assessor {
				t.Fatalf("the round doesn't go again at once: round %d, job %d (was %d), until %v, %+v", b.Round, b.JobID, j.ID, msTime(b.limits[claudeCLI].Until), b.Rounds)
			}
			again, in := be.claimAs(be.fableBox("laptop"))
			wantModel(t, "the round again", in, babysitModel, "")
			var events int
			if err := be.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events`).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if events != 0 {
				t.Errorf("%d quota events recorded for Fable's limit", events)
			}
			be.finish(again.ID, true)

			be.setClock(be.clockNow().Add(20 * time.Minute))
			owner := be.admin.User.ID
			until, err := be.s.fableRefusedUntil(be.ctx, be.s.db.R, owner)
			if err != nil {
				t.Fatal(err)
			}
			want := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
			if name == "no such model" {
				want = msTime(be.ended(j.ID)).Add(limitRetry)
			}
			if !until.Equal(want) {
				t.Fatalf("Fable is left out until %v, want %v", until, want)
			}
			// A new head with a fresh failing check reaches a strong round again;
			// once Fable's limit lifts, it is raised to Fable again.
			be.setClock(until)
			be.fableBox("laptop")
			be.push("8888888bbbb")
			be.sg.setChecks("8888888bbbb", CommitCheck{Name: "ci / lint", State: CheckFailed, URL: "https://ci.example.com/run/2"})
			from := be.clockNow().UnixMilli()
			be.poll()
			if be.flakeRerunSince("8888888bbbb", from) {
				be.rerunFails()
			}
			r3, in3 := be.claimAs(be.fableBox("laptop"))
			wantModel(t, "base round on new head", in3, babysitModel, "")
			be.finish(r3.ID, false)
			_, in = be.claimAs(be.fableBox("laptop"))
			wantModel(t, "the strong round once Fable is back", in, tempFableModel, babysitModel)
		})
	}
}

// A raised round Fable refused waits for the owner's quota only when it hit a
// limit and their status line reads that quota as full: a plan with no Fable
// says nothing of the quota, and a limit with room left is Fable's alone.
func TestFableRefusalAtAFullQuota(t *testing.T) {
	const (
		limit = "claude reported an error: Claude AI usage limit reached"
		gone  = "claude reported an error: There's an issue with the selected model (claude-fable-5-2). It may not exist or you may not have access to it."
	)
	for name, c := range map[string]struct {
		msg  string
		pct  float64
		wait bool
	}{
		"a limit at a full quota":  {limit, 99, true},
		"a limit with room left":   {limit, 40, false},
		"no Fable at a full quota": {gone, 100, false},
		"no Fable with room left":  {gone, 40, false},
	} {
		t.Run(name, func(t *testing.T) {
			be := fableBabysit(t, inFableWindow, "")
			be.finish(be.jobs()[0], false)
			j, in := be.claimAs(be.fableBox("laptop"))
			wantModel(t, "strong round", in, tempFableModel, babysitModel)
			// Keep the runner Claude-only so WP-2514 Antigravity fallback
			// does not preempt the Claude-quota wait under test.
			yes := true
			claudeBox := func() *Runner {
				return be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
					r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
					r.Features = []string{FeatureConfine, FeatureAudit, FeatureEscalatedModel}
				})
			}
			claudeBox()
			reset := be.clockNow().Add(30 * time.Hour).Truncate(time.Millisecond)
			if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'five_hour', ?, ?, 's')`,
				be.admin.User.ID, be.clockNow().UnixMilli(), c.pct, reset.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			be.failWith(j.ID, c.msg)
			be.step()
			b := be.babysit()
			var events int
			if err := be.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events`).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if c.wait {
				if b.JobID != 0 || !msTime(b.limits[claudeCLI].Until).Equal(reset) || events != 1 {
					t.Fatalf("the round doesn't wait for the quota: job %d, until %v (want %v), %d quota events", b.JobID, msTime(b.limits[claudeCLI].Until), reset, events)
				}
				return
			}
			if c.pct == 100 {
				// Fable being gone records no limit, but a full quota holds
				// every Claude round (WP-2460).
				if b.JobID != 0 || !isBabysitQuotaWait(b.Wait) || msTime(b.limits[claudeCLI].Until).After(be.clockNow()) || events != 0 {
					t.Fatalf("the round doesn't rest for the full quota alone: job %d, wait %q, until %v, %d quota events", b.JobID, b.Wait, msTime(b.limits[claudeCLI].Until), events)
				}
				return
			}
			if b.JobID == 0 || b.JobID == j.ID || msTime(b.limits[claudeCLI].Until).After(be.clockNow()) || events != 0 {
				t.Fatalf("the round doesn't go again at once: job %d (was %d), until %v, %d quota events", b.JobID, j.ID, msTime(b.limits[claudeCLI].Until), events)
			}
			_, in = be.claimAs(claudeBox())
			wantModel(t, "the round again", in, babysitModel, "")
		})
	}
}

func (be *bsEnv) ended(job int64) (at int64) {
	be.t.Helper()
	if err := be.s.db.R.QueryRow(`SELECT finished_at FROM runner_jobs WHERE id = ?`, job).Scan(&at); err != nil {
		be.t.Fatal(err)
	}
	return at
}

// Only Waypoint says a job is complex or raised: what a caller puts in the
// input for either is dropped, whoever the caller is.
func TestFableEscalationIsWaypointsToWrite(t *testing.T) {
	e := newEnv(t)
	e.setClock(inFableWindow)
	box := e.fableBox("box")
	raw, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git",
		Complex: "spoofed", EscalatedFrom: "sonnet", EscalatedReason: "spoofed"})
	for name, in := range map[string]struct {
		a  *Actor
		in RunnerJobInput
	}{
		"a person": {e.admin, RunnerJobInput{Kind: JobAgent, Input: raw}},
		"waypoint": {SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: e.admin.User.ID, Input: raw, Source: babysitSource, SourceID: 1}},
	} {
		e.enqueue(in.a, in.in)
		j, got := e.claimAs(box)
		wantModel(t, name, got, "sonnet", "")
		if got.Complex != "" {
			t.Errorf("%s: complex %q kept", name, got.Complex)
		}
		if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "done", Result: []byte("{}")}); err != nil {
			t.Fatal(err)
		}
	}
}

// The window's end as configured. A value that can't be read turns it off.
func TestFableEscalationUntil(t *testing.T) {
	e := newEnv(t)
	for raw, want := range map[string]time.Time{
		"": tempFableDefaultUntil, "  ": tempFableDefaultUntil,
		"off": {}, "OFF": {}, "disable": {}, "disabled": {}, "0": {}, "false": {}, "none": {},
		"of": {}, "2027-01-14": {}, "not-a-date": {},
		"2026-12-31T00:00:00Z":      time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
		"2026-12-31T00:00:00-05:00": time.Date(2026, 12, 31, 5, 0, 0, 0, time.UTC),
	} {
		if got := e.s.fableEscalationUntil(raw); !got.Equal(want) {
			t.Errorf("%q: until %v, want %v", raw, got, want)
		}
	}
	for raw, want := range map[string]time.Time{
		"": tempFableStart, "  ": tempFableStart,
		"off": {}, "OFF": {}, "disable": {}, "disabled": {}, "0": {}, "false": {}, "none": {},
		"of": {}, "2026-12-18": {}, "not-a-date": {},
		"2026-12-18T12:00:00Z":      time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
		"2026-12-18T12:00:00+01:00": time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC),
	} {
		if got := e.s.neonEscalationUntil(raw); !got.Equal(want) {
			t.Errorf("neon %q: until %v, want %v", raw, got, want)
		}
	}
}

// fableAudit asks for an audit by chain at the bar given and queues its job.
func (a *agentEnv) fableAudit(ref, bar string, purpose string, chain ...AgentModel) int64 {
	a.t.Helper()
	au, err := a.s.RequestAudit(a.ctx, SystemActor(), AuditInput{Project: a.p.Key, Target: "branch", Ref: ref, Base: "main",
		Via: "system", owner: a.admin.User.ID, weakest: bar, purpose: purpose, chain: chain})
	if err != nil {
		a.t.Fatal(err)
	}
	a.work()
	return au.ID
}

func newFableAuditEnv(t *testing.T) *agentEnv {
	a := newAgentEnv(t)
	a.setClock(inFableWindow)
	a.box = a.fableBox("box")
	return a
}

// A high-stakes audit by Sonnet runs on Fable: its answer is recorded as
// Fable's, while the chain and the attempt keep the model asked for.
func TestFableEscalationRaisesAHighStakesAudit(t *testing.T) {
	a := newFableAuditEnv(t)
	sonnet := AgentModel{CLI: "claude", Model: "sonnet"}
	id := a.fableAudit("feat", trustedAuditBar, "", sonnet)
	j, in := a.claimAs(a.box)
	wantModel(t, "audit", in, tempFableModel, "sonnet")
	if in.EscalatedReason != complexAudit {
		t.Fatalf("reason %q", in.EscalatedReason)
	}
	a.finish(j.ID, "done", map[string]any{"structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	a.work()
	got, err := a.s.GetAudit(a.ctx, a.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	raised := "claude/" + tempFableModel
	if got.Status != AuditDone || got.Model != raised || len(got.Models) != 1 || got.Models[0] != "claude/sonnet" ||
		len(got.Attempts) != 1 || got.Attempts[0].Model != "claude/sonnet" || got.Attempts[0].Ran != raised {
		t.Fatalf("audit %s by %q, chain %v, attempts %+v", got.Status, got.Model, got.Models, got.Attempts)
	}
	if l := reviewerLabel(got); !strings.HasPrefix(l, "Fable review #") {
		t.Errorf("label %q", l)
	}

	// The rest stay on their own model.
	for name, tc := range map[string]struct {
		bar, purpose, model string
	}{
		"routine":          {reviewFloorBar, "", "sonnet"},
		"elevated":         {elevatedAuditBar, "", "sonnet"},
		"haiku":            {trustedAuditBar, "", "haiku"},
		"haiku's full id":  {trustedAuditBar, "", "claude-haiku-5-5"},
		"a check":          {trustedAuditBar, AuditCheck, "sonnet"},
		"a footprint":      {trustedAuditBar, AuditFootprint, "sonnet"},
		"an objective one": {trustedAuditBar, AuditObjective, "sonnet"},
	} {
		why := a.s.complexAuditJob(a.ctx, &CodeAudit{Weakest: tc.bar, Purpose: tc.purpose}, AgentModel{CLI: "claude", Model: tc.model})
		if strings.HasPrefix(tc.model, "haiku") || strings.Contains(tc.model, "-haiku-") {
			// Complex, but Haiku is never raised: escalateClaim reads the family.
			raw, _ := json.Marshal(AgentJob{CLI: "claude", Model: tc.model, Prompt: "hi", Repo: "https://git.example.com/a/b.git"})
			a.enqueue(SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: a.admin.User.ID, Input: raw, Source: babysitSource, SourceID: 1, Complex: why})
			j, in := a.claimAs(a.box)
			wantModel(t, name, in, tc.model, "")
			a.finish(j.ID, "done", map[string]any{}, "")
			continue
		}
		if why != "" {
			t.Errorf("%s: complex (%s)", name, why)
		}
	}
	if why := a.s.complexAuditJob(a.ctx, &CodeAudit{Weakest: trustedAuditBar}, AgentModel{CLI: "cursor", Model: "grok-4.7"}); why != "" {
		t.Errorf("another CLI's audit is complex (%s)", why)
	}
}

// An audit Fable refused runs again on the model its chain names, which isn't
// taken as spent, and the rest of the pass goes on without Fable.
func TestFableRefusesAnAudit(t *testing.T) {
	a := newFableAuditEnv(t)
	id := a.fableAudit("feat", trustedAuditBar, "", AgentModel{CLI: "claude", Model: "sonnet"})
	j, in := a.claimAs(a.box)
	wantModel(t, "audit", in, tempFableModel, "sonnet")
	a.finish(j.ID, "failed", nil, "claude reported an error: You've hit your weekly limit · resets Dec 24, 5pm (UTC)")
	a.work()
	if a.s.auditSpent.active(a.clockNow(), a.admin.User.ID, "claude", "sonnet") {
		t.Error("Fable's limit marked Sonnet as spent")
	}
	again, in := a.claimAs(a.box)
	wantModel(t, "the audit again", in, "sonnet", "")
	a.finish(again.ID, "done", map[string]any{"structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	a.work()
	got, err := a.s.GetAudit(a.ctx, a.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditDone || got.Model != "claude/sonnet" || len(got.Attempts) != 2 || got.Attempts[0].Ran == "" || got.Attempts[1].Ran != "" {
		t.Fatalf("audit %s by %q, attempts %+v", got.Status, got.Model, got.Attempts)
	}
}

// A slot of a chain that ran on Fable and failed for another reason hands the
// audit to the next slot on its own model: the chain exists to give a second
// model's view.
func TestFableLeavesTheChainsSecondModel(t *testing.T) {
	a := newFableAuditEnv(t)
	a.fableAudit("feat", trustedAuditBar, "", AgentModel{CLI: "claude", Model: "sonnet"}, AgentModel{CLI: "claude", Model: "opus"})
	j, in := a.claimAs(a.box)
	wantModel(t, "first slot", in, tempFableModel, "sonnet")
	a.finish(j.ID, "failed", nil, "claude reported an error: the agent timed out")
	a.work()
	_, in = a.claimAs(a.box)
	wantModel(t, "second slot", in, "opus", "")
}

// Answers out of form count against the cap whichever model gave them, so a
// raised audit, here one asked for by its full model id, ends as any other does.
func TestFableEscalationKeepsTheUnreadableCap(t *testing.T) {
	a := newFableAuditEnv(t)
	id := a.fableAudit("feat", trustedAuditBar, "", AgentModel{CLI: "claude", Model: "claude-sonnet-5-5"})
	for i := range 6 {
		w := a.rpoll(a.admin, a.box)
		if w.Job == nil {
			if i != 2 {
				t.Errorf("the audit ended after %d unreadable answers, want 2", i)
			}
			break
		}
		wantModel(t, "audit", agentJobOf(t, w.Job), tempFableModel, "claude-sonnet-5-5")
		a.finish(w.Job.ID, "done", map[string]any{"answer": "Looks fine to me."}, "")
		a.work()
	}
	if got, err := a.s.GetAudit(a.ctx, a.admin, id); err != nil || got.Status != AuditFailed {
		t.Fatalf("audit %+v, %v: want failed", got, err)
	}
}

// highStakesRound ships a change to the sign-in code by an Opus session and
// returns its review round, a minute in.
func (a *apEnv) highStakesRound() int64 {
	a.t.Helper()
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Auth change", Agent: "claude", Priority: "urgent"})
	a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "aaa")
	a.stopWith("Shipped as #7.")
	st := a.step()
	a.sql(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, st.sessionID)
	a.sql(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
		VALUES (?, ?, ?, 'acme/app', 'aaa', 'floor:sensitive_path', 'review', '{"files":1,"added":10,"sensitive":["internal/auth/login.go"]}', ?)`,
		st.reviewID.Int64, first.ID, a.p.ID, a.clockNow().UnixMilli())
	a.tick(61 * time.Second)
	a.s.Wait()
	return st.reviewID.Int64
}

// The Claude reviewer of a high-stakes round is chosen and queued as Sonnet
// and runs on Fable; no second one joins it.
func TestFableEscalationRaisesAHighStakesReviewer(t *testing.T) {
	a, _ := auditAPEnv(t)
	a.setClock(inFableWindow)
	a.fableBox("auditbox", FeatureGatewayAudit)
	round := a.highStakesRound()
	for range 7 {
		a.tick(10 * time.Minute)
	}
	a.s.Wait()
	rv, err := a.s.roundReviewer(a.ctx, round)
	if err != nil || rv == nil || rv.JobID == nil {
		t.Fatalf("reviewer %+v, %v", rv, err)
	}
	box := a.fableBox("auditbox", FeatureGatewayAudit)
	j, in := a.claimAs(box)
	for j.ID != *rv.JobID {
		// The round's own audit holds its panel while it runs, and the
		// reviewer's audit waits for it for a quarter hour (WP-2398).
		a.tick(siblingPanelDeferWindow)
		j, in = a.claimAs(box)
	}
	wantModel(t, "reviewer", in, tempFableModel, "sonnet")
	if in.EscalatedReason != complexReviewer {
		t.Errorf("reason %q", in.EscalatedReason)
	}

	// Another audit of the round keeps its own model: two by Fable would be
	// the same review twice.
	other := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:claude", round), AuditQueued)
	raw := mustJSON(AgentJob{CLI: "claude", Model: "opus", Prompt: "hi", Repo: "https://git.example.com/a/b.git", Complex: complexAudit})
	claim := func() (in AgentJob) {
		t.Helper()
		if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
			got, _, err := a.s.escalateClaim(a.ctx, tx, box, &claimedJob{id: j.ID, sourceID: other, cli: "claude", source: auditSource, input: raw})
			if err != nil {
				return err
			}
			return json.Unmarshal([]byte(got), &in)
		}); err != nil {
			t.Fatal(err)
		}
		return in
	}
	wantModel(t, "a second audit of the round", claim(), "opus", "")
	a.sql(`UPDATE code_audits SET request_key = 'review-round:999999' WHERE id = ?`, other)
	if in := claim(); in.EscalatedFrom == "" {
		t.Fatalf("another round's audit wasn't raised: %+v", in)
	}
}

// Fable's spending under the escalation counts in the day's check, and stays
// out of the 28-day baseline that later days are judged by.
func TestFableEscalationStaysOutOfTheBaseline(t *testing.T) {
	l := newLiveEnv(t)
	active := inFableWindow
	l.setClock(active)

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
}

// Of an escalated job only what its main driver spent on Fable stays out of the
// baseline: its Haiku helpers' spend is usual, whether the sessions' hours
// carry it or only the job's reported cost does, and so is what the hours
// leave over of it.
func TestFableEscalationKeepsTheHelpersInTheBaseline(t *testing.T) {
	const (
		fableRow  = "claude-fable-5-2"
		haikuRow  = "claude-haiku-5-5"
		sonnetRow = "claude-sonnet-5-5"
	)
	type row struct {
		session, model string
		usd            float64
	}
	type job struct {
		raised bool
		after  time.Duration
		result string
	}
	audit := job{raised: true, result: `{"session_id":"main","session_ids":["h1","main"],"helper_session_ids":["h1"],"tokens":{"cost_usd":50},"helpers":[{"check":"a","state":"done","cost_usd":4},{"check":"b","state":"done","cost_usd":2}]}`}
	const mainOnly = `{"session_id":"main","tokens":{"cost_usd":20}}`
	for name, tc := range map[string]struct {
		jobs       []job
		rows       []row
		all, usual float64
		sessions   int
		models     map[string]float64
	}{
		"no hours":                    {jobs: []job{audit}, all: 56, usual: 6},
		"the main session's hours":    {jobs: []job{audit}, rows: []row{{"main", fableRow, 50}}, all: 56, usual: 6, sessions: 1},
		"part of the main's hours":    {jobs: []job{audit}, rows: []row{{"main", fableRow, 20}}, all: 56, usual: 6, sessions: 1},
		"the helpers' hours":          {jobs: []job{audit}, rows: []row{{"h1", haikuRow, 6}}, all: 56, usual: 6, sessions: 1, models: map[string]float64{haikuRow: 1}},
		"part of the helpers'":        {jobs: []job{audit}, rows: []row{{"main", fableRow, 50}, {"h1", haikuRow, 4}}, all: 56, usual: 6, sessions: 1, models: map[string]float64{haikuRow: 1}},
		"all the hours":               {jobs: []job{audit}, rows: []row{{"main", fableRow, 50}, {"h1", haikuRow, 6}}, all: 56, usual: 6, sessions: 1, models: map[string]float64{haikuRow: 1}},
		"an audit that wasn't raised": {jobs: []job{{result: audit.result}}, all: 56, usual: 56},
		// The hour counts under the later job; its Fable rows are the raised one's.
		"then the usual model in the same session": {jobs: []job{
			{raised: true, result: `{"session_id":"main","tokens":{"cost_usd":50}}`},
			{after: 20 * time.Minute, result: `{"session_id":"main","tokens":{"cost_usd":10}}`},
		}, rows: []row{{"main", fableRow, 50}, {"main", sonnetRow, 10}}, all: 60, usual: 10, sessions: 1, models: map[string]float64{sonnetRow: 1}},
		// Fable in an hour no raised job of the session ran in is the person's
		// own choice, whichever side of the raised job it falls on.
		"Fable before the raised job": {jobs: []job{{raised: true, after: 90 * time.Minute, result: mainOnly}},
			rows: []row{{"main", fableRow, 20}}, all: 20, usual: 20, sessions: 1, models: map[string]float64{fableRow: 1}},
		// The hour's own check reads no job that ended before it, so it doesn't
		// take the session for a job's at all.
		"Fable after the raised job": {jobs: []job{{raised: true, after: -90 * time.Minute, result: mainOnly}},
			rows: []row{{"main", fableRow, 20}}, all: 0, usual: 20, sessions: 1, models: map[string]float64{fableRow: 1}},
		"Fable after a raised job that ended on the hour": {jobs: []job{{raised: true, after: -10 * time.Minute, result: mainOnly}},
			rows: []row{{"main", fableRow, 20}}, all: 20, usual: 20, sessions: 1, models: map[string]float64{fableRow: 1}},
		"a raised job that ran into the hour": {jobs: []job{{raised: true, after: -5 * time.Minute, result: mainOnly}},
			rows: []row{{"main", fableRow, 20}}, all: 20, usual: 0, sessions: 0},
		"Fable between a usual job and a raised one": {jobs: []job{{result: mainOnly}, {raised: true, after: 90 * time.Minute, result: `{"session_id":"main"}`}},
			rows: []row{{"main", fableRow, 20}}, all: 20, usual: 20, sessions: 1, models: map[string]float64{fableRow: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLiveEnv(t)
			l.setClock(inFableWindow)
			hour := inFableWindow.Add(-2 * time.Hour).Truncate(time.Hour)
			for _, j := range tc.jobs {
				in := AgentJob{CLI: "claude", Model: "sonnet", Prompt: "r", Repo: "https://x.test/a/b.git"}
				if j.raised {
					in.Model, in.EscalatedFrom, in.EscalatedReason = tempFableModel, "sonnet", complexAudit
				}
				at := hour.Add(j.after)
				l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
					l.me.User.ID, JobAudit, "audit", "claude", mustJSON(in), "done", 600, auditSource, j.result, at.UnixMilli(), at.UnixMilli(), at.Add(10*time.Minute).UnixMilli())
			}
			book, _, err := l.s.loadPrices(l.ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range tc.rows {
				p, ok := book.find(r.model)
				if !ok {
					t.Fatalf("no price for %s", r.model)
				}
				out := int64(math.Round(r.usd / p.Cost(0, 1_000_000, 0, 0, 0) * 1_000_000))
				l.exec(`INSERT INTO usage_hours(user_id, machine, hour, repo, model, kind, session, messages, input, output, cache_write_5m, cache_write_1h, cache_read) VALUES (?, 'box', ?, 'acme/app', ?, 'main', ?, 1, 0, ?, 0, 0, 0)`,
					l.me.User.ID, hour.UnixMilli(), r.model, r.session, out)
			}
			chk, err := l.s.quotaGuardCheck(l.ctx, l.me.User.ID, hour, hour.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(chk.AutomationUSD-tc.all) > 0.02 {
				t.Errorf("the day's check counts $%v, want $%v", chk.AutomationUSD, tc.all)
			}
			bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, inFableWindow)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(bl.HourMax-tc.usual) > 0.02 || bl.Sessions != tc.sessions {
				t.Errorf("baseline hour $%v over %d sessions, want $%v over %d", bl.HourMax, bl.Sessions, tc.usual, tc.sessions)
			}
			if tc.sessions == 1 && math.Abs(bl.SessionP90-tc.usual) > 0.02 {
				t.Errorf("baseline session $%v, want $%v", bl.SessionP90, tc.usual)
			}
			if !maps.Equal(bl.Models, tc.models) {
				t.Errorf("baseline models %v, want %v", bl.Models, tc.models)
			}
		})
	}
}

// Only an agent's own error says Fable couldn't be had: a runner's failure
// that names the model, or an agent's overload, doesn't.
func TestFableRefusedReadsTheAgentsError(t *testing.T) {
	for msg, want := range map[string]bool{
		"claude reported an error: You've hit your weekly limit · resets Dec 24, 5pm (UTC)":                        true,
		"claude reported an error: There's an issue with the selected model (claude-fable-5-2). It may not exist.": true,
		"claude reported an error: API Error: 529 overloaded (model claude-fable-5-2)":                             false,
		"pushing claude-fable-5-2 work to the branch: push rejected":                                               false,
		"the runner can't run claude --model claude-fable-5-2: You've hit your limit":                              false,
		"claude reported an error: claude --model claude-fable-5-2 exited with status 1":                           false,
	} {
		if got := fableRefused(msg); got != want {
			t.Errorf("fableRefused(%q) = %v, want %v", msg, got, want)
		}
	}
}

// Before Saturday 18:00 Europe/Madrid (2026-12-19T17:00:00Z, WP-2500),
// complex Claude runner jobs must never escalate to Fable: they escalate to
// Antigravity Gemini 4 Neon when the claiming runner has Antigravity ready,
// and stay on Sonnet otherwise (or after a Neon refusal / sibling Gemini audit).
func TestPreResetEscalatesToNeonNeverFable(t *testing.T) {
	preReset := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("strong babysit round escalates to Neon and updates job cli", func(t *testing.T) {
		be := fableBabysit(t, preReset, "")
		be.finish(be.jobs()[0], false)
		box := be.fableBox("laptop")
		claim, in := be.claimAs(box)
		wantModel(t, "strong round pre-reset", in, assessorModel, babysitModel)
		if in.CLI != assessorCLI || in.Effort != assessorEffort {
			t.Fatalf("strong round cli/effort = %q/%q, want %q/%q", in.CLI, in.Effort, assessorCLI, assessorEffort)
		}
		var dbCLI string
		if err := be.s.db.R.QueryRow(`SELECT cli FROM runner_jobs WHERE id = ?`, claim.ID).Scan(&dbCLI); err != nil {
			t.Fatal(err)
		}
		if dbCLI != assessorCLI {
			t.Fatalf("runner_jobs.cli = %q, want %q", dbCLI, assessorCLI)
		}
		be.finish(claim.ID, false)
		b := be.babysit()
		if b.Rounds[1].Ran != assessorModel || b.Rounds[1].CLI != assessorCLI {
			t.Fatalf("round 2 recorded ran=%q cli=%q, want %q/%q", b.Rounds[1].Ran, b.Rounds[1].CLI, assessorModel, assessorCLI)
		}
	})

	t.Run("claude-only runner stays on sonnet never fable", func(t *testing.T) {
		be := fableBabysit(t, preReset, "")
		be.finish(be.jobs()[0], false)
		yes := true
		claudeOnly := be.runner(be.admin, "claude-only", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureEscalatedModel}
		})
		_, in := be.claimAs(claudeOnly)
		wantModel(t, "claude-only pre-reset", in, babysitModel, "")
		if in.CLI != claudeCLI {
			t.Fatalf("cli = %q, want %q", in.CLI, claudeCLI)
		}
	})

	t.Run("neon refusal backs off to sonnet never fable", func(t *testing.T) {
		for name, errMsg := range map[string]string{
			"usage limit":                 "antigravity reported an error: You've hit your usage limit",
			"model gone":                  "antigravity reported an error: model not found: gemini-4-neon-high",
			"model name before not found": "antigravity reported an error: model gemini-4-neon-high not found",
		} {
			t.Run(name, func(t *testing.T) {
				be := fableBabysit(t, preReset, "")
				be.finish(be.jobs()[0], false)
				box := be.fableBox("laptop")
				claim, in := be.claimAs(box)
				wantModel(t, "first attempt", in, assessorModel, babysitModel)
				if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, claim.ID, RunnerFinish{
					State: "failed",
					Error: errMsg,
				}); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()
				_, retryIn := be.claimAs(box)
				wantModel(t, "retry after neon refusal", retryIn, babysitModel, "")
				if retryIn.CLI != claudeCLI {
					t.Fatalf("retry cli = %q, want %q", retryIn.CLI, claudeCLI)
				}
			})
		}
	})

	t.Run("assessor antigravity limit suppresses neon and preserves later limit", func(t *testing.T) {
		be := fableBabysit(t, preReset, "")
		be.finish(be.jobs()[0], false)
		box := be.fableBox("laptop")
		// Record an active future Antigravity limit on the babysit (e.g. from an assessor round).
		later := preReset.Add(2 * time.Hour).UnixMilli()
		b := be.babysit()
		if _, err := be.s.db.W.Exec(`UPDATE babysits SET cli_limits = ? WHERE id = ?`,
			fmt.Sprintf(`{%q:{"until":%d,"at":%d}}`, assessorCLI, later, preReset.UnixMilli()), b.ID); err != nil {
			t.Fatal(err)
		}
		// Claim strong round (escalates to Neon because no failed antigravity job exists yet),
		// then fail it with a Neon model-gone error: uncountLimitedRound must NOT clobber the
		// existing later antigravity limit back to now.
		claim, in := be.claimAs(box)
		wantModel(t, "strong round on neon", in, assessorModel, babysitModel)
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, claim.ID, RunnerFinish{
			State: "failed",
			Error: "antigravity reported an error: model not found: gemini-4-neon-high",
		}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		var limitsRaw string
		if err := be.s.db.R.QueryRow(`SELECT cli_limits FROM babysits WHERE id = ?`, b.ID).Scan(&limitsRaw); err != nil {
			t.Fatal(err)
		}
		var limits map[string]cliLimit
		if err := json.Unmarshal([]byte(limitsRaw), &limits); err != nil {
			t.Fatal(err)
		}
		if limits[assessorCLI].Until != later {
			t.Fatalf("antigravity cli_limits.Until = %d, want preserved %d", limits[assessorCLI].Until, later)
		}
		// Separately, a non-escalated failed antigravity assessor job hitting a usage limit
		// must also suppress Neon escalation for that owner.
		be2 := fableBabysit(t, preReset, "")
		be2.finish(be2.jobs()[0], false)
		if _, err := be2.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, error, timeout, source, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			be2.admin.User.ID, JobAgent, "assessor", assessorCLI, mustJSON(AgentJob{CLI: assessorCLI, Model: assessorModel, Prompt: "assess", Repo: "https://x.test/a/b.git"}),
			"failed", "antigravity reported an error: You've hit your usage limit", 600, "babysit",
			preReset.Add(-5*time.Minute).UnixMilli(), preReset.Add(-5*time.Minute).UnixMilli(), preReset.Add(-time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		_, in2 := be2.claimAs(be2.fableBox("laptop"))
		wantModel(t, "after assessor antigravity limit", in2, babysitModel, "")
		if in2.CLI != claudeCLI {
			t.Fatalf("cli after assessor limit = %q, want %q", in2.CLI, claudeCLI)
		}
	})

	t.Run("high-stakes audit clears confine on Neon and respects model-family sibling rules", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		a.setClock(preReset)
		a.fableBox("auditbox", FeatureGatewayAudit)
		round := a.highStakesRound()
		for range 7 {
			a.tick(10 * time.Minute)
		}
		a.s.Wait()
		rv, err := a.s.roundReviewer(a.ctx, round)
		if err != nil || rv == nil || rv.JobID == nil {
			t.Fatalf("reviewer %+v, %v", rv, err)
		}
		// Verify the queued Claude audit originally had Confine=true before Neon escalation.
		var queuedRaw string
		if err := a.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *rv.JobID).Scan(&queuedRaw); err != nil {
			t.Fatal(err)
		}
		var queued AgentJob
		if err := json.Unmarshal([]byte(queuedRaw), &queued); err != nil {
			t.Fatal(err)
		}
		if !queued.Confine {
			t.Fatalf("queued claude audit Confine = false, want true")
		}
		box := a.fableBox("auditbox", FeatureGatewayAudit)
		j, in := a.claimAs(box)
		for j.ID != *rv.JobID {
			a.tick(siblingPanelDeferWindow)
			j, in = a.claimAs(box)
		}
		wantModel(t, "pre-reset reviewer", in, assessorModel, "sonnet")
		if in.CLI != assessorCLI {
			t.Fatalf("audit cli = %q, want %q", in.CLI, assessorCLI)
		}
		if in.Confine {
			t.Fatalf("neon-escalated audit left Confine=true, which antigravity rejects")
		}
		gotName, err := a.s.auditEscalation(a.ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantName := auditModelName(AgentModel{CLI: assessorCLI, Model: assessorModel})
		if gotName != wantName {
			t.Fatalf("auditEscalation = %q, want %q", gotName, wantName)
		}

		// Pre-reset Neon sibling does NOT block post-reset Fable escalation (roundHasFable).
		other := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:claude", round), AuditQueued)
		if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
			taken, err := a.s.roundHasFable(a.ctx, tx, other)
			if err != nil {
				return err
			}
			if taken {
				t.Fatalf("roundHasFable = true for a Neon-escalated sibling, want false")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Isolate roundHasEscalatedOrFamily("gemini") without any escalated_from sibling:
		// 1) A non-escalated non-Gemini sibling (claude) does NOT block Neon escalation.
		freshRound := round + 100
		_, targetKey1, _ := roundAuditKeys(freshRound)
		claudeSib := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:claude", freshRound), AuditRunning)
		a.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			a.admin.User.ID, JobAudit, "claude sib", claudeCLI, mustJSON(AgentJob{CLI: claudeCLI, Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git"}),
			"running", 600, auditSource, claudeSib, preReset.UnixMilli())
		target := a.copyAudit(rv.ID, targetKey1, AuditQueued)
		raw := mustJSON(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git", Complex: complexAudit, Confine: true})
		var firstJobID int64
		if err := a.s.db.W.QueryRow(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			a.admin.User.ID, JobAudit, "target", claudeCLI, raw, "running", 600, auditSource, target, preReset.UnixMilli()).Scan(&firstJobID); err != nil {
			t.Fatal(err)
		}
		var gotFirst AgentJob
		var gotFirstCLI string
		if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
			got, cli, err := a.s.escalateClaim(a.ctx, tx, box, &claimedJob{id: firstJobID, kind: JobAudit, sourceID: target, cli: "claude", source: auditSource, input: raw})
			if err != nil {
				return err
			}
			gotFirstCLI = cli
			return json.Unmarshal([]byte(got), &gotFirst)
		}); err != nil {
			t.Fatal(err)
		}
		wantModel(t, "non-gemini sibling allows neon", gotFirst, assessorModel, "sonnet")
		if gotFirstCLI != assessorCLI || gotFirst.Confine {
			t.Fatalf("non-gemini sibling cli=%q confine=%v, want %q/false", gotFirstCLI, gotFirst.Confine, assessorCLI)
		}

		// 2) A non-escalated Gemini/Antigravity sibling DOES block Neon escalation via the family='gemini' clause.
		freshRound2 := round + 200
		_, targetKey2, _ := roundAuditKeys(freshRound2)
		gemSib := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:gemini", freshRound2), AuditRunning)
		a.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			a.admin.User.ID, JobAudit, "gemini sib", assessorCLI, mustJSON(AgentJob{CLI: assessorCLI, Model: assessorModel, Prompt: "hi", Repo: "https://git.example.com/a/b.git"}),
			"running", 600, auditSource, gemSib, preReset.UnixMilli())
		target2 := a.copyAudit(rv.ID, targetKey2, AuditQueued)
		var secondJobID int64
		if err := a.s.db.W.QueryRow(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			a.admin.User.ID, JobAudit, "target2", claudeCLI, raw, "running", 600, auditSource, target2, preReset.UnixMilli()).Scan(&secondJobID); err != nil {
			t.Fatal(err)
		}
		var gotSecond AgentJob
		var gotSecondCLI string
		if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
			got, cli, err := a.s.escalateClaim(a.ctx, tx, box, &claimedJob{id: secondJobID, kind: JobAudit, sourceID: target2, cli: "claude", source: auditSource, input: raw})
			if err != nil {
				return err
			}
			gotSecondCLI = cli
			return json.Unmarshal([]byte(got), &gotSecond)
		}); err != nil {
			t.Fatal(err)
		}
		wantModel(t, "non-escalated gemini sibling blocks neon", gotSecond, "sonnet", "")
		if gotSecondCLI != claudeCLI {
			t.Fatalf("non-escalated gemini sibling cli = %q, want %q", gotSecondCLI, claudeCLI)
		}

		// 3) A gateway sibling identified only by code_audits.model or code_audits.target_family
		//    also blocks Neon escalation (confirming a.model and a.target_family in the join).
		for name, upd := range map[string]string{
			"code_audits.model":         `UPDATE code_audits SET model = 'gateway/gemini-4-flash', target_family = '' WHERE id = ?`,
			"code_audits.target_family": `UPDATE code_audits SET model = '', target_family = 'gemini' WHERE id = ?`,
		} {
			freshRound3 := round + 300
			if name == "code_audits.target_family" {
				freshRound3 = round + 400
			}
			_, targetKey3, _ := roundAuditKeys(freshRound3)
			gwSib := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:gemini", freshRound3), AuditDone)
			a.exec(upd, gwSib)
			a.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
				a.admin.User.ID, JobAudit, "gw sib", GatewayCLI, mustJSON(AgentJob{CLI: GatewayCLI, Model: "audit", Prompt: "hi", Repo: "https://git.example.com/a/b.git"}),
				"done", 600, auditSource, gwSib, preReset.UnixMilli())
			target3 := a.copyAudit(rv.ID, targetKey3, AuditQueued)
			if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
				taken, err := a.s.roundHasEscalatedOrFamily(a.ctx, tx, target3, "gemini")
				if err != nil {
					return err
				}
				if !taken {
					t.Fatalf("roundHasEscalatedOrFamily(gemini) = false for sibling matched via %s, want true", name)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("antigravity read-only guard refusal falls back to sonnet and backs off neon", func(t *testing.T) {
		a := newAgentEnv(t)
		a.setClock(preReset)
		a.box = a.fableBox("box")
		sonnet := AgentModel{CLI: "claude", Model: "sonnet"}
		id := a.fableAudit("feat", trustedAuditBar, "", sonnet)
		j, in := a.claimAs(a.box)
		wantModel(t, "first audit on neon", in, assessorModel, "sonnet")
		if in.CLI != assessorCLI || in.Confine {
			t.Fatalf("first audit cli=%q confine=%v, want %q/false", in.CLI, in.Confine, assessorCLI)
		}
		a.finish(j.ID, "failed", nil, "antigravity can't run a read-only job here: wp's Antigravity hooks, which keep it from writing, aren't installed or are out of date: run wp hook antigravity")
		a.work()

		// The audit must retry immediately on Sonnet rather than failing.
		again, retryIn := a.claimAs(a.box)
		wantModel(t, "audit retried on sonnet", retryIn, "sonnet", "")
		if retryIn.CLI != claudeCLI {
			t.Fatalf("retried audit cli = %q, want %q", retryIn.CLI, claudeCLI)
		}
		a.finish(again.ID, "done", map[string]any{"structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		a.work()
		got, err := a.s.GetAudit(a.ctx, a.admin, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditDone || got.Model != "claude/sonnet" || len(got.Attempts) != 2 || got.Attempts[0].Outcome != "model" {
			t.Fatalf("audit %s by %q, attempts %+v", got.Status, got.Model, got.Attempts)
		}

		// Subsequent high-stakes audit for the same owner stays on Sonnet while
		// the runner-side read-guard refusal backoff holds.
		id2 := a.fableAudit("feat2", trustedAuditBar, "", sonnet)
		j2, in2 := a.claimAs(a.box)
		wantModel(t, "subsequent audit during neon backoff", in2, "sonnet", "")
		if in2.CLI != claudeCLI {
			t.Fatalf("subsequent audit cli = %q, want %q", in2.CLI, claudeCLI)
		}
		a.finish(j2.ID, "done", map[string]any{"structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		a.work()
		if got2, err := a.s.GetAudit(a.ctx, a.admin, id2); err != nil || got2.Status != AuditDone {
			t.Fatalf("second audit %+v, %v", got2, err)
		}
	})

	t.Run("non-audit confined job stays on claude", func(t *testing.T) {
		e := newEnv(t)
		e.setClock(preReset)
		box := e.fableBox("box")
		target := escalationTarget{name: "neon", cli: assessorCLI, model: assessorModel, effort: assessorEffort, family: "gemini", until: tempFableStart}
		for name, tc := range map[string]struct {
			kind    string
			confine bool
		}{
			"review with confine true":  {kind: JobReview, confine: true},
			"review with confine false": {kind: JobReview, confine: false},
			"agent with confine true":   {kind: JobAgent, confine: true},
		} {
			t.Run(name, func(t *testing.T) {
				raw := mustJSON(AgentJob{CLI: claudeCLI, Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git", Complex: complexStrongRound, Confine: tc.confine})
				var jobID int64
				if err := e.s.db.W.QueryRow(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, created_at) VALUES (?,?,?,?,?,?,?,?,?) RETURNING id`,
					e.admin.User.ID, tc.kind, name, claudeCLI, raw, "running", 600, babysitSource, preReset.UnixMilli()).Scan(&jobID); err != nil {
					t.Fatal(err)
				}
				var got AgentJob
				var gotCLI string
				if err := e.s.write(e.ctx, SystemActor(), func(tx *tx) error {
					out, cli, err := e.s.escalateClaim(e.ctx, tx, box, &claimedJob{id: jobID, kind: tc.kind, cli: claudeCLI, input: raw})
					if err != nil {
						return err
					}
					gotCLI = cli
					return json.Unmarshal([]byte(out), &got)
				}); err != nil {
					t.Fatal(err)
				}
				wantModel(t, name+" via escalateClaim", got, "sonnet", "")
				if gotCLI != claudeCLI || got.Confine != tc.confine {
					t.Fatalf("%s escalateClaim cli=%q confine=%v, want %q/%v", name, gotCLI, got.Confine, claudeCLI, tc.confine)
				}
				// applyEscalation itself also enforces confinement derived from reviewCLIs
				// so a direct call cannot set a non-confined CLI on a confined non-audit job.
				var direct AgentJob
				var directCLI string
				if err := e.s.write(e.ctx, SystemActor(), func(tx *tx) error {
					out, cli, err := e.s.applyEscalation(e.ctx, tx, &claimedJob{id: jobID, kind: tc.kind, cli: claudeCLI, input: raw}, target, jobEscalation{
						CLI: claudeCLI, Model: "sonnet", Complex: complexStrongRound, Confine: tc.confine,
					})
					if err != nil {
						return err
					}
					directCLI = cli
					return json.Unmarshal([]byte(out), &direct)
				}); err != nil {
					t.Fatal(err)
				}
				wantModel(t, name+" via applyEscalation", direct, "sonnet", "")
				if directCLI != claudeCLI || direct.Confine != tc.confine {
					t.Fatalf("%s applyEscalation cli=%q confine=%v, want %q/%v", name, directCLI, direct.Confine, claudeCLI, tc.confine)
				}
			})
		}
	})
}
