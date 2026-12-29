package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"
	"time"
)

const testFableModel = "claude-fable-5-2"

// inEscalationWindow is a deterministic test clock timestamp.
var inEscalationWindow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func setEscalation(t *testing.T, s *Service, actor *Actor, in JobEscalationSettingsInput) *JobEscalationSettings {
	t.Helper()
	got, err := s.SetJobEscalationSettings(t.Context(), actor, in)
	if err != nil {
		t.Fatalf("SetJobEscalationSettings(%+v): %v", in, err)
	}
	return got
}

func enableFableEscalation(t *testing.T, s *Service, actor *Actor, until *time.Time) {
	t.Helper()
	on := true
	target := claudeCLI + "/" + testFableModel
	in := JobEscalationSettingsInput{Enabled: &on, Target: &target}
	if until != nil {
		u := until.UTC().Format(time.RFC3339)
		in.Until = &u
	}
	setEscalation(t, s, actor, in)
}

func enableNeonEscalation(t *testing.T, s *Service, actor *Actor, until *time.Time) {
	t.Helper()
	on := true
	target := assessorCLI + "/" + assessorModel
	eff := assessorEffort
	in := JobEscalationSettingsInput{Enabled: &on, Target: &target, Effort: &eff}
	if until != nil {
		u := until.UTC().Format(time.RFC3339)
		in.Until = &u
	}
	setEscalation(t, s, actor, in)
}

// escalationBox is a runner with Claude Code and Antigravity whose wp knows of
// raised jobs, online at the clock's now.
func (e *env) escalationBox(name string, features ...string) *Runner {
	e.t.Helper()
	yes := true
	return e.runner(e.admin, name, func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
		r.Features = append([]string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureEscalatedModel}, features...)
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

// escalationBabysit is a babysit whose check failed, so its first round is queued.
func escalationBabysit(t *testing.T, at time.Time, model string) *bsEnv {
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

// By default (no admin setting configured), escalation is off: complex Claude
// runner jobs stay on their requested model and never silently escalate to
// Fable or Neon.
func TestJobEscalationDefaultsOff(t *testing.T) {
	be := escalationBabysit(t, inEscalationWindow, "")
	got, err := be.s.GetJobEscalationSettings(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled || got.Active || got.Source != "default" || got.CLI != "" || got.Model != "" {
		t.Fatalf("default settings = %+v, want disabled default", got)
	}
	be.finish(be.jobs()[0], false)
	_, in := be.claimAs(be.escalationBox("laptop"))
	wantModel(t, "strong round with default off", in, babysitModel, "")
	if in.CLI != claudeCLI {
		t.Fatalf("cli = %q, want %q", in.CLI, claudeCLI)
	}
}

// Admin settings can turn escalation on, switch targets, set or clear an
// expiry, disable, and reset at runtime with zero restart; non-admins and agent
// tokens cannot mutate settings.
func TestJobEscalationSettingsCRUDAndAuthz(t *testing.T) {
	e := newEnv(t)
	e.setClock(inEscalationWindow)

	nonAdmin := e.user("member", false)
	if _, err := e.s.GetJobEscalationSettings(e.ctx, nonAdmin); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin GET = %v, want forbidden", err)
	}
	on := true
	target := assessorCLI + "/" + assessorModel
	if _, err := e.s.SetJobEscalationSettings(e.ctx, nonAdmin, JobEscalationSettingsInput{Enabled: &on, Target: &target}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin PUT = %v, want forbidden", err)
	}
	agentAdmin := &Actor{User: e.admin.User, Agent: "google/antigravity"}
	if _, err := e.s.SetJobEscalationSettings(e.ctx, agentAdmin, JobEscalationSettingsInput{Enabled: &on, Target: &target}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent admin PUT = %v, want forbidden", err)
	}

	// Validation rejects incomplete or unsupported inputs.
	badCases := []struct {
		name string
		in   JobEscalationSettingsInput
	}{
		{"enabled without target", JobEscalationSettingsInput{Enabled: &on}},
		{"bare model without cli", JobEscalationSettingsInput{Enabled: &on, Target: strPtr("gemini-4-neon-high")}},
		{"gateway target", JobEscalationSettingsInput{Enabled: &on, Target: strPtr("gateway/audit")}},
		{"unknown cli", JobEscalationSettingsInput{Enabled: &on, Target: strPtr("bogus/model")}},
		{"direct opencode zen", JobEscalationSettingsInput{Enabled: &on, Target: strPtr("opencode/deepseek-v4.1-flash-free")}},
		{"bad effort", JobEscalationSettingsInput{Enabled: &on, Target: &target, Effort: strPtr("turbo")}},
		{"bad until", JobEscalationSettingsInput{Enabled: &on, Target: &target, Until: strPtr("2026-12-31")}},
		{"target and cli both set", JobEscalationSettingsInput{Enabled: &on, Target: &target, CLI: strPtr("claude")}},
	}
	for _, tc := range badCases {
		if _, err := e.s.SetJobEscalationSettings(e.ctx, e.admin, tc.in); !IsInvalid(err) {
			t.Errorf("%s: err = %v, want invalid", tc.name, err)
		}
	}

	// Enable with target + effort + until.
	until := inEscalationWindow.Add(24 * time.Hour)
	eff := "high"
	untilStr := until.Format(time.RFC3339)
	st := setEscalation(t, e.s, e.admin, JobEscalationSettingsInput{
		Enabled: &on, Target: &target, Effort: &eff, Until: &untilStr,
	})
	if !st.Enabled || !st.Active || st.Expired || st.CLI != assessorCLI || st.Model != assessorModel || st.Effort != "high" || st.Until == nil || !st.Until.Equal(until) || st.Source != "settings" {
		t.Fatalf("enabled settings = %+v", st)
	}

	// Advance past until -> view reports Expired=true, Active=false.
	e.setClock(until)
	expiredView, err := e.s.GetJobEscalationSettings(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if !expiredView.Enabled || expiredView.Active || !expiredView.Expired {
		t.Fatalf("expired settings = %+v, want Enabled=true Active=false Expired=true", expiredView)
	}

	// Clear expiry -> Active=true again.
	st = setEscalation(t, e.s, e.admin, JobEscalationSettingsInput{Until: strPtr("none")})
	if !st.Active || st.Expired || st.Until != nil {
		t.Fatalf("cleared until = %+v, want Active=true Until=nil", st)
	}

	// Disable while keeping target.
	off := false
	st = setEscalation(t, e.s, e.admin, JobEscalationSettingsInput{Enabled: &off})
	if st.Enabled || st.Active || st.CLI != assessorCLI || st.Model != assessorModel || st.Source != "settings" {
		t.Fatalf("disabled settings = %+v", st)
	}

	// Reset clears row back to default off.
	st = setEscalation(t, e.s, e.admin, JobEscalationSettingsInput{Reset: true})
	if st.Enabled || st.Active || st.CLI != "" || st.Model != "" || st.Source != "default" {
		t.Fatalf("reset settings = %+v", st)
	}
}

// A babysit's strong round runs on the configured escalation target when
// active; its first round stays on its own model and its assessor stays on
// Antigravity (WP-2394). The ladder still goes by the model and rung each
// round was asked for, and the round records what it ran on.
func TestJobEscalationRaisesComplexRounds(t *testing.T) {
	be := escalationBabysit(t, inEscalationWindow, "")
	enableFableEscalation(t, be.s, be.admin, nil)
	if _, err := be.s.StartBabysit(be.ctx, be.admin, be.pr(7).ID, BabysitInput{Model: testFableModel}); !IsInvalid(err) {
		t.Fatalf("a babysit asked for on Fable: %v, want invalid", err)
	}
	for i, want := range []struct{ asked, ran, reason string }{
		{babysitModel, babysitModel, ""},
		{babysitModel, testFableModel, complexStrongRound},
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
		j, in := be.claimAs(be.escalationBox("laptop"))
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
	if b.Rounds[0].Ran != "" || !strong.Strong || strong.Model != babysitModel || strong.Ran != testFableModel || strong.EscalatedReason != complexStrongRound ||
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

// Runtime switching takes effect on the very next claimed job with zero restart:
// turning escalation on -> Neon -> switching to another model -> turning off ->
// expiry cutoff all apply immediately at claim time.
func TestJobEscalationRuntimeSwitchAndGuards(t *testing.T) {
	cutoff := inEscalationWindow.Add(2 * time.Hour)
	for name, tc := range map[string]struct {
		claimed time.Time
		setup   func(t *testing.T, be *bsEnv)
		old     bool   // the runner's wp doesn't know of raised jobs
		model   string // the babysit's own
		wantCLI string
		want    string
		wantEff string
		raised  bool
	}{
		"default off": {
			claimed: inEscalationWindow,
			wantCLI: claudeCLI, want: babysitModel,
		},
		"enabled to neon without expiry": {
			claimed: inEscalationWindow,
			setup:   func(t *testing.T, be *bsEnv) { enableNeonEscalation(t, be.s, be.admin, nil) },
			wantCLI: assessorCLI, want: assessorModel, wantEff: assessorEffort, raised: true,
		},
		"enabled to neon a second before expiry": {
			claimed: cutoff.Add(-time.Second),
			setup:   func(t *testing.T, be *bsEnv) { enableNeonEscalation(t, be.s, be.admin, &cutoff) },
			wantCLI: assessorCLI, want: assessorModel, wantEff: assessorEffort, raised: true,
		},
		"queued inside window, claimed at expiry": {
			claimed: cutoff,
			setup:   func(t *testing.T, be *bsEnv) { enableNeonEscalation(t, be.s, be.admin, &cutoff) },
			wantCLI: claudeCLI, want: babysitModel,
		},
		"switched from fable to neon at runtime": {
			claimed: inEscalationWindow,
			setup: func(t *testing.T, be *bsEnv) {
				enableFableEscalation(t, be.s, be.admin, nil)
				enableNeonEscalation(t, be.s, be.admin, nil)
			},
			wantCLI: assessorCLI, want: assessorModel, wantEff: assessorEffort, raised: true,
		},
		"enabled then disabled before claim": {
			claimed: inEscalationWindow,
			setup: func(t *testing.T, be *bsEnv) {
				enableNeonEscalation(t, be.s, be.admin, nil)
				off := false
				setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &off})
			},
			wantCLI: claudeCLI, want: babysitModel,
		},
		"same-cli target with explicit effort override": {
			claimed: inEscalationWindow,
			setup: func(t *testing.T, be *bsEnv) {
				on := true
				target := "claude/opus"
				eff := "medium"
				setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target, Effort: &eff})
			},
			wantCLI: claudeCLI, want: "opus", wantEff: "medium", raised: true,
		},
		"same-cli target matching job model is a no-op": {
			claimed: inEscalationWindow,
			setup: func(t *testing.T, be *bsEnv) {
				on := true
				target := "claude/sonnet"
				setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})
			},
			wantCLI: claudeCLI, want: babysitModel,
		},
		"cross-cli target without effort preserves job effort": {
			claimed: inEscalationWindow,
			setup: func(t *testing.T, be *bsEnv) {
				on := true
				target := assessorCLI + "/" + assessorModel
				setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})
			},
			wantCLI: assessorCLI, want: assessorModel, wantEff: babysitEffort, raised: true,
		},
		"cross-cli target with distinct effort override": {
			claimed: inEscalationWindow,
			setup: func(t *testing.T, be *bsEnv) {
				on := true
				target := assessorCLI + "/" + assessorModel
				eff := "medium"
				setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target, Effort: &eff})
			},
			wantCLI: assessorCLI, want: assessorModel, wantEff: "medium", raised: true,
		},
		"an older runner": {
			claimed: inEscalationWindow,
			setup:   func(t *testing.T, be *bsEnv) { enableNeonEscalation(t, be.s, be.admin, nil) },
			old:     true,
			wantCLI: claudeCLI, want: babysitModel,
		},
		"a babysit on haiku": {
			claimed: inEscalationWindow,
			setup:   func(t *testing.T, be *bsEnv) { enableNeonEscalation(t, be.s, be.admin, nil) },
			model:   "haiku",
			wantCLI: claudeCLI, want: "haiku",
		},
		"a babysit on haiku, by its full id": {
			claimed: inEscalationWindow,
			setup:   func(t *testing.T, be *bsEnv) { enableNeonEscalation(t, be.s, be.admin, nil) },
			model:   "claude-haiku-5-5",
			wantCLI: claudeCLI, want: "claude-haiku-5-5",
		},
		"a babysit on sonnet, by its full id": {
			claimed: inEscalationWindow,
			setup:   func(t *testing.T, be *bsEnv) { enableNeonEscalation(t, be.s, be.admin, nil) },
			model:   "claude-sonnet-5-5",
			wantCLI: assessorCLI, want: assessorModel, wantEff: assessorEffort, raised: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			be := escalationBabysit(t, tc.claimed.Add(-time.Minute*30), tc.model)
			if tc.setup != nil {
				tc.setup(t, be)
			}
			be.finish(be.jobs()[0], false)
			if b := be.babysit(); len(b.Rounds) != 2 || !b.Rounds[1].Strong || b.Rounds[1].Assessor {
				t.Fatalf("not at the strong round: %+v", b.Rounds)
			}
			be.setClock(tc.claimed)
			box := be.escalationBox("laptop")
			if tc.old {
				box = be.runner(be.admin, "laptop", func(r *RunnerRegistration) { r.CLIs = []RunnerCLI{{Name: "claude"}} })
			}
			_, in := be.claimAs(box)
			from := ""
			if tc.raised {
				from = cmp(tc.model, babysitModel)
			}
			wantModel(t, "strong round", in, tc.want, from)
			if in.CLI != tc.wantCLI {
				t.Fatalf("cli = %q, want %q", in.CLI, tc.wantCLI)
			}
			if tc.wantEff != "" && in.Effort != tc.wantEff {
				t.Fatalf("effort = %q, want %q", in.Effort, tc.wantEff)
			}
		})
	}
}

// An escalated Claude model's own limit says nothing of the model the round was
// asked for: the round isn't counted, goes again at once on that model, isn't
// taken for the plan's quota running out, and the target is tried again only
// once its limit lifts. Switching escalation to another model is NOT blocked by
// an earlier target's refusal.
func TestEscalationRefusesARoundAndIsolatesTargets(t *testing.T) {
	for name, msg := range map[string]string{
		"its weekly limit": "claude reported an error: You've hit your weekly limit · resets Dec 24, 5pm (UTC)",
		"no such model":    "claude reported an error: There's an issue with the selected model (claude-fable-5-2). It may not exist or you may not have access to it.",
	} {
		t.Run(name, func(t *testing.T) {
			be := escalationBabysit(t, inEscalationWindow, "")
			enableFableEscalation(t, be.s, be.admin, nil)
			be.finish(be.jobs()[0], false)
			j, in := be.claimAs(be.escalationBox("laptop"))
			wantModel(t, "strong round", in, testFableModel, babysitModel)
			be.failWith(j.ID, msg)
			be.step()
			b := be.babysit()
			if b.Round != 2 || len(b.Rounds) != 2 || b.JobID == 0 || b.JobID == j.ID || !b.Rounds[1].Strong || b.Rounds[1].Model != babysitModel || b.Rounds[1].Assessor {
				t.Fatalf("the round doesn't go again at once: round %d, job %d (was %d), until %v, %+v", b.Round, b.JobID, j.ID, msTime(b.limits[claudeCLI].Until), b.Rounds)
			}
			again, in := be.claimAs(be.escalationBox("laptop"))
			wantModel(t, "the round again", in, babysitModel, "")
			var events int
			if err := be.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events`).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if events != 0 {
				t.Errorf("%d quota events recorded for escalated model's limit", events)
			}
			be.finish(again.ID, true)

			be.setClock(be.clockNow().Add(20 * time.Minute))
			owner := be.admin.User.ID
			until, err := be.s.escalationRefusedUntil(be.ctx, be.s.db.R, owner, claudeCLI, testFableModel)
			if err != nil {
				t.Fatal(err)
			}
			want := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
			if name == "no such model" {
				want = msTime(be.ended(j.ID)).Add(limitRetry)
			}
			if !until.Equal(want) {
				t.Fatalf("refused until %v, want %v", until, want)
			}
			// A different Claude escalation target (opus) is NOT blocked by Fable's refusal.
			opusUntil, err := be.s.escalationRefusedUntil(be.ctx, be.s.db.R, owner, claudeCLI, "opus")
			if err != nil {
				t.Fatal(err)
			}
			if !opusUntil.IsZero() {
				t.Fatalf("opus refused until %v due to Fable refusal, want zero", opusUntil)
			}
			// Once the limit lifts, the original target is tried again.
			be.setClock(until)
			be.escalationBox("laptop")
			be.push("8888888bbbb")
			be.sg.setChecks("8888888bbbb", CommitCheck{Name: "ci / lint", State: CheckFailed, URL: "https://ci.example.com/run/2"})
			from := be.clockNow().UnixMilli()
			be.poll()
			if be.flakeRerunSince("8888888bbbb", from) {
				be.rerunFails()
			}
			r3, in3 := be.claimAs(be.escalationBox("laptop"))
			wantModel(t, "base round on new head", in3, babysitModel, "")
			be.finish(r3.ID, false)
			_, in = be.claimAs(be.escalationBox("laptop"))
			wantModel(t, "the strong round once target is back", in, testFableModel, babysitModel)
		})
	}
}

// A raised round an escalated Claude model refused waits for the owner's quota
// only when it hit a limit and their status line reads that quota as full: a
// plan without that model says nothing of the quota, and a limit with room left
// is that model's alone.
func TestEscalationRefusalAtAFullQuota(t *testing.T) {
	const (
		limit = "claude reported an error: Claude AI usage limit reached"
		gone  = "claude reported an error: There's an issue with the selected model (claude-fable-5-2). It may not exist or you may not have access to it."
	)
	for name, c := range map[string]struct {
		msg  string
		pct  float64
		wait bool
	}{
		"a limit at a full quota":       {limit, 99, true},
		"a limit with room left":        {limit, 40, false},
		"missing model at a full quota": {gone, 100, false},
		"missing model with room left":  {gone, 40, false},
	} {
		t.Run(name, func(t *testing.T) {
			be := escalationBabysit(t, inEscalationWindow, "")
			enableFableEscalation(t, be.s, be.admin, nil)
			be.finish(be.jobs()[0], false)
			j, in := be.claimAs(be.escalationBox("laptop"))
			wantModel(t, "strong round", in, testFableModel, babysitModel)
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
func TestJobEscalationIsWaypointsToWrite(t *testing.T) {
	e := newEnv(t)
	e.setClock(inEscalationWindow)
	enableNeonEscalation(t, e.s, e.admin, nil)
	box := e.escalationBox("box")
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

// escalationAudit asks for an audit by chain at the bar given and queues its job.
func (a *agentEnv) escalationAudit(ref, bar string, purpose string, chain ...AgentModel) int64 {
	a.t.Helper()
	au, err := a.s.RequestAudit(a.ctx, SystemActor(), AuditInput{Project: a.p.Key, Target: "branch", Ref: ref, Base: "main",
		Via: "system", owner: a.admin.User.ID, weakest: bar, purpose: purpose, chain: chain})
	if err != nil {
		a.t.Fatal(err)
	}
	a.work()
	return au.ID
}

func newEscalationAuditEnv(t *testing.T) *agentEnv {
	a := newAgentEnv(t)
	a.setClock(inEscalationWindow)
	enableFableEscalation(t, a.s, a.admin, nil)
	a.box = a.escalationBox("box")
	return a
}

// A high-stakes audit by Sonnet runs on the configured escalation target: its
// answer is recorded as the raised model's, while the chain and attempt keep
// the model asked for.
func TestJobEscalationRaisesAHighStakesAudit(t *testing.T) {
	a := newEscalationAuditEnv(t)
	sonnet := AgentModel{CLI: "claude", Model: "sonnet"}
	id := a.escalationAudit("feat", trustedAuditBar, "", sonnet)
	j, in := a.claimAs(a.box)
	wantModel(t, "audit", in, testFableModel, "sonnet")
	if in.EscalatedReason != complexAudit {
		t.Fatalf("reason %q", in.EscalatedReason)
	}
	a.finish(j.ID, "done", map[string]any{"structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	a.work()
	got, err := a.s.GetAudit(a.ctx, a.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	raised := "claude/" + testFableModel
	if got.Status != AuditDone || got.Model != raised || len(got.Models) != 1 || got.Models[0] != "claude/sonnet" ||
		len(got.Attempts) != 1 || got.Attempts[0].Model != "claude/sonnet" || got.Attempts[0].Ran != raised {
		t.Fatalf("audit %s by %q, chain %v, attempts %+v", got.Status, got.Model, got.Models, got.Attempts)
	}
	if l := a.s.reviewerLabel(a.ctx, got); !strings.HasPrefix(l, "Fable review #") {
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

// An audit an escalation target refused runs again on the model its chain
// names, which isn't taken as spent, and the rest of the pass goes on without
// escalation.
func TestEscalationRefusesAnAudit(t *testing.T) {
	a := newEscalationAuditEnv(t)
	id := a.escalationAudit("feat", trustedAuditBar, "", AgentModel{CLI: "claude", Model: "sonnet"})
	j, in := a.claimAs(a.box)
	wantModel(t, "audit", in, testFableModel, "sonnet")
	a.finish(j.ID, "failed", nil, "claude reported an error: You've hit your weekly limit · resets Dec 24, 5pm (UTC)")
	a.work()
	if a.s.auditSpent.active(a.clockNow(), a.admin.User.ID, "claude", "sonnet") {
		t.Error("escalated target's limit marked Sonnet as spent")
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

// A slot of a chain that ran escalated and failed for another reason hands the
// audit to the next slot on its own model.
func TestEscalationLeavesTheChainsSecondModel(t *testing.T) {
	a := newEscalationAuditEnv(t)
	a.escalationAudit("feat", trustedAuditBar, "", AgentModel{CLI: "claude", Model: "sonnet"}, AgentModel{CLI: "claude", Model: "opus"})
	j, in := a.claimAs(a.box)
	wantModel(t, "first slot", in, testFableModel, "sonnet")
	a.finish(j.ID, "failed", nil, "claude reported an error: the agent timed out")
	a.work()
	_, in = a.claimAs(a.box)
	wantModel(t, "second slot", in, "opus", "")
}

// Answers out of form count against the cap whichever model gave them.
func TestEscalationKeepsTheUnreadableCap(t *testing.T) {
	a := newEscalationAuditEnv(t)
	id := a.escalationAudit("feat", trustedAuditBar, "", AgentModel{CLI: "claude", Model: "claude-sonnet-5-5"})
	for i := range 6 {
		w := a.rpoll(a.admin, a.box)
		if w.Job == nil {
			if i != 2 {
				t.Errorf("the audit ended after %d unreadable answers, want 2", i)
			}
			break
		}
		wantModel(t, "audit", agentJobOf(t, w.Job), testFableModel, "claude-sonnet-5-5")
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
// and runs on the configured target; no second one joins it on the same family.
func TestJobEscalationRaisesAHighStakesReviewer(t *testing.T) {
	a, _ := auditAPEnv(t)
	a.setClock(inEscalationWindow)
	enableFableEscalation(t, a.s, a.admin, nil)
	a.escalationBox("auditbox", FeatureGatewayAudit)
	round := a.highStakesRound()
	for range 7 {
		a.tick(10 * time.Minute)
	}
	a.s.Wait()
	rv, err := a.s.roundReviewer(a.ctx, round)
	if err != nil || rv == nil || rv.JobID == nil {
		t.Fatalf("reviewer %+v, %v", rv, err)
	}
	box := a.escalationBox("auditbox", FeatureGatewayAudit)
	j, in := a.claimAs(box)
	for j.ID != *rv.JobID {
		a.tick(siblingPanelDeferWindow)
		j, in = a.claimAs(box)
	}
	wantModel(t, "reviewer", in, testFableModel, "sonnet")
	if in.EscalatedReason != complexReviewer {
		t.Errorf("reason %q", in.EscalatedReason)
	}

	// Another audit of the round keeps its own model: two on the same escalated
	// Claude family would be the same review twice.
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

// Spending under any claim-time Claude escalation counts in the day's check,
// and stays out of the 28-day baseline that later days are judged by.
func TestEscalationStaysOutOfTheBaseline(t *testing.T) {
	for _, escalatedModel := range []string{testFableModel, "claude-opus-5-5"} {
		t.Run(escalatedModel, func(t *testing.T) {
			l := newLiveEnv(t)
			active := inEscalationWindow
			l.setClock(active)

			hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
			sonnetIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "r1", Repo: "https://x.test/a/b.git"})
			raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: escalatedModel, EscalatedFrom: "sonnet", EscalatedReason: "babysit strong rung", Prompt: "r2", Repo: "https://x.test/a/b.git"})
			l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				l.me.User.ID, JobAgent, "round 1", "claude", string(sonnetIn), "done", 600, babysitSource, `{"session_id":"sess-sonnet","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
			l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				l.me.User.ID, JobAgent, "round 2", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-raised","tokens":{"cost_usd":50}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(20*time.Minute).UnixMilli())
			l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				l.me.User.ID, JobAgent, "shared 1", "claude", string(sonnetIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(5*time.Minute).UnixMilli())
			l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				l.me.User.ID, JobAgent, "shared 2", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.Add(10*time.Minute).UnixMilli(), hour.Add(10*time.Minute).UnixMilli(), hour.Add(20*time.Minute).UnixMilli())

			book, _, err := l.s.loadPrices(l.ctx)
			if err != nil {
				t.Fatal(err)
			}
			outTokens := func(model string, usd float64) int64 {
				p, ok := book.find(model)
				if !ok {
					t.Fatalf("no price for %s", model)
				}
				return int64(math.Round(usd / p.Cost(0, 1_000_000, 0, 0, 0) * 1_000_000))
			}
			sonnetOut := outTokens("claude-sonnet-5-5", 10)
			raisedOut := outTokens(escalatedModel, 50)
			l.exec(`INSERT INTO usage_hours(user_id, machine, hour, repo, model, kind, session, messages, input, output, cache_write_5m, cache_write_1h, cache_read) VALUES
				(?, 'box', ?, 'acme/app', 'claude-sonnet-5-5', 'main', 'sess-sonnet', 1, 0, ?, 0, 0, 0),
				(?, 'box', ?, 'acme/app', ?, 'main', 'sess-raised', 1, 0, ?, 0, 0, 0),
				(?, 'box', ?, 'acme/app', 'claude-sonnet-5-5', 'main', 'sess-shared', 1, 0, ?, 0, 0, 0),
				(?, 'box', ?, 'acme/app', ?, 'main', 'sess-shared', 1, 0, ?, 0, 0, 0)`,
				l.me.User.ID, hour.UnixMilli(), sonnetOut,
				l.me.User.ID, hour.UnixMilli(), escalatedModel, raisedOut,
				l.me.User.ID, hour.UnixMilli(), sonnetOut,
				l.me.User.ID, hour.UnixMilli(), escalatedModel, raisedOut)

			chk, err := l.s.quotaGuardCheck(l.ctx, l.me.User.ID, hour, hour.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if chk.AutomationUSD < 119.9 || chk.AutomationUSD > 120.1 {
				t.Fatalf("daily check AutomationUSD = %v, want 120", chk.AutomationUSD)
			}

			bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
			if err != nil {
				t.Fatal(err)
			}
			if bl.HourMax < 19.9 || bl.HourMax > 20.1 {
				t.Fatalf("baseline HourMax = %v, want 20", bl.HourMax)
			}
			if bl.Sessions != 2 {
				t.Fatalf("baseline Sessions = %d, want 2 (bl=%+v)", bl.Sessions, bl)
			}
			if _, polluted := bl.Models[escalatedModel]; polluted {
				t.Fatalf("escalated model %s polluted baseline models: %+v", escalatedModel, bl.Models)
			}
			if share := bl.Models["claude-sonnet-5-5"]; share != 1 {
				t.Fatalf("baseline sonnet share = %v, want 1 (models=%+v)", share, bl.Models)
			}
		})
	}
}

// When a session runs both an escalated job and a non-escalated job of the
// SAME Claude model family in the same hour (e.g. escalated claude-opus-5-5
// plus ordinary claude-opus-5-5), only the escalated job's share is excluded
// from the 28-day baseline; the ordinary same-family spend stays in.
func TestEscalationKeepsSameFamilyOrdinarySpendInBaseline(t *testing.T) {
	const opusModel = "claude-opus-5-5"
	l := newLiveEnv(t)
	active := inEscalationWindow
	l.setClock(active)
	hour := active.Add(-2 * time.Hour).Truncate(time.Hour)

	ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opusModel, Prompt: "ordinary", Repo: "https://x.test/a/b.git"})
	raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opusModel, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "raised", Repo: "https://x.test/a/b.git"})
	l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, JobAgent, "ordinary opus", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
	l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, JobAgent, "raised opus", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.Add(15*time.Minute).UnixMilli(), hour.Add(15*time.Minute).UnixMilli(), hour.Add(30*time.Minute).UnixMilli())

	book, _, err := l.s.loadPrices(l.ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := book.find(opusModel)
	if !ok {
		t.Fatalf("no price for %s", opusModel)
	}
	out60 := int64(math.Round(60 / p.Cost(0, 1_000_000, 0, 0, 0) * 1_000_000))
	l.exec(`INSERT INTO usage_hours(user_id, machine, hour, repo, model, kind, session, messages, input, output, cache_write_5m, cache_write_1h, cache_read) VALUES (?, 'box', ?, 'acme/app', ?, 'main', 'sess-shared', 2, 0, ?, 0, 0, 0)`,
		l.me.User.ID, hour.UnixMilli(), opusModel, out60)

	chk, err := l.s.quotaGuardCheck(l.ctx, l.me.User.ID, hour, hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(chk.AutomationUSD-60) > 0.05 {
		t.Fatalf("daily check AutomationUSD = %v, want 60", chk.AutomationUSD)
	}
	bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(bl.HourMax-10) > 0.05 || bl.Sessions != 1 {
		t.Fatalf("baseline HourMax=%v Sessions=%d, want 10 and 1 (ordinary same-family spend must stay in baseline)", bl.HourMax, bl.Sessions)
	}
	if share := bl.Models[opusModel]; share != 1 {
		t.Fatalf("baseline opus share = %v, want 1 (models=%+v)", share, bl.Models)
	}
}

// Covers PR #883 review / Audit #5774 edge cases on baseline exclusion:
//  1. Helper sessions of an escalated job stay in the baseline even when the
//     helper runs the same model family as the escalated main driver (c11544).
//  2. When only the ordinary job's usage_hours are present alongside an
//     escalated same-family job, ordinary spend stays in the baseline (5774.2).
//  3. When an escalated job reported no cost_usd alongside an ordinary
//     same-family job, ordinary spend is not wiped out (c11547, 5774.2).
//  4. An ordinary Sonnet sibling does NOT cap escalated Fable hours that exceed
//     cost_usd, so escalated Fable spend cannot leak into the baseline (5774.3).
func TestEscalationBaselineEdgeCases(t *testing.T) {
	const (
		opusModel   = "claude-opus-5-5"
		sonnetModel = "claude-sonnet-5-5"
		fableModel  = "claude-fable-5-2"
	)
	insertHour := func(t *testing.T, l *liveEnv, hour time.Time, sess, model string, usd float64) {
		t.Helper()
		book, _, err := l.s.loadPrices(l.ctx)
		if err != nil {
			t.Fatal(err)
		}
		p, ok := book.find(model)
		if !ok {
			t.Fatalf("no price for %s", model)
		}
		out := int64(math.Round(usd / p.Cost(0, 1_000_000, 0, 0, 0) * 1_000_000))
		l.exec(`INSERT INTO usage_hours(user_id, machine, hour, repo, model, kind, session, messages, input, output, cache_write_5m, cache_write_1h, cache_read) VALUES (?, 'box', ?, 'acme/app', ?, 'main', ?, 1, 0, ?, 0, 0, 0)`,
			l.me.User.ID, hour.UnixMilli(), model, sess, out)
	}

	t.Run("same-family helper session stays in baseline", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: sonnetModel, EscalatedFrom: "opus", EscalatedReason: complexAudit, Prompt: "audit", Repo: "https://x.test/a/b.git"})
		res := `{"session_id":"main","session_ids":["h-sonnet","main"],"helper_session_ids":["h-sonnet"],"tokens":{"cost_usd":20},"helpers":[{"check":"a","state":"done","cost_usd":5}]}`
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAudit, "audit", "claude", string(raisedIn), "done", 600, auditSource, res, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		insertHour(t, l, hour, "main", sonnetModel, 20)
		insertHour(t, l, hour, "h-sonnet", sonnetModel, 5)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(bl.HourMax-5) > 0.05 || bl.Models[sonnetModel] != 1 {
			t.Fatalf("helper sonnet spend dropped: HourMax=%v Models=%+v, want 5 and sonnet=1", bl.HourMax, bl.Models)
		}
	})

	t.Run("ordinary-only uploaded hours stay in baseline alongside escalated same-family job", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opusModel, Prompt: "ord", Repo: "https://x.test/a/b.git"})
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opusModel, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "esc", Repo: "https://x.test/a/b.git"})
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "ord", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "esc", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.Add(15*time.Minute).UnixMilli(), hour.Add(15*time.Minute).UnixMilli(), hour.Add(30*time.Minute).UnixMilli())
		insertHour(t, l, hour, "sess-shared", opusModel, 10)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(bl.HourMax-10) > 0.05 || bl.Sessions != 1 || bl.Models[opusModel] != 1 {
			t.Fatalf("ordinary spend dropped: HourMax=%v Sessions=%d Models=%+v, want 10, 1, opus=1", bl.HourMax, bl.Sessions, bl.Models)
		}
	})

	t.Run("escalated job with zero cost_usd does not drop ordinary same-family hours", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opusModel, Prompt: "ord", Repo: "https://x.test/a/b.git"})
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opusModel, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "esc", Repo: "https://x.test/a/b.git"})
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "ord", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "esc", "claude", string(raisedIn), "failed", 600, babysitSource, `{"session_id":"sess-shared"}`, hour.Add(15*time.Minute).UnixMilli(), hour.Add(15*time.Minute).UnixMilli(), hour.Add(20*time.Minute).UnixMilli())
		insertHour(t, l, hour, "sess-shared", opusModel, 10)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(bl.HourMax-10) > 0.05 || bl.Sessions != 1 || bl.Models[opusModel] != 1 {
			t.Fatalf("zero-cost escalated job wiped ordinary spend: HourMax=%v Sessions=%d Models=%+v, want 10, 1, opus=1", bl.HourMax, bl.Sessions, bl.Models)
		}
	})

	t.Run("ordinary sonnet sibling does not leak excess escalated fable hours into baseline", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: fableModel, EscalatedFrom: "sonnet", EscalatedReason: complexAudit, Prompt: "esc", Repo: "https://x.test/a/b.git"})
		ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: sonnetModel, Prompt: "ord", Repo: "https://x.test/a/b.git"})
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAudit, "esc", "claude", string(raisedIn), "done", 600, auditSource, `{"session_id":"main","tokens":{"cost_usd":50}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAudit, "ord", "claude", string(ordinaryIn), "done", 600, auditSource, `{"session_id":"main","tokens":{"cost_usd":10}}`, hour.Add(20*time.Minute).UnixMilli(), hour.Add(20*time.Minute).UnixMilli(), hour.Add(30*time.Minute).UnixMilli())
		insertHour(t, l, hour, "main", fableModel, 55)
		insertHour(t, l, hour, "main", sonnetModel, 10)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if _, leaked := bl.Models[fableModel]; leaked {
			t.Fatalf("escalated fable leaked into baseline models: %+v", bl.Models)
		}
		if math.Abs(bl.HourMax-10) > 0.05 || bl.Models[sonnetModel] != 1 {
			t.Fatalf("baseline HourMax=%v Models=%+v, want 10 and sonnet=1", bl.HourMax, bl.Models)
		}
	})
}

// Non-escalated opencode/openllms attempts record served_model in Ran, which
// must NOT be treated as a claim-time escalation refusal or suppress escalation
// on a following Claude slot (c11541, c11545).
func TestOpenLLMsServedModelNotTreatedAsEscalation(t *testing.T) {
	openllmsAtt := AuditAttempt{
		Round:   0,
		Model:   "opencode/openllms/review",
		Ran:     "opencode/openllms/deepseek-v4.1-flash",
		Outcome: "spent",
	}
	if refusedEscalation(openllmsAtt) {
		t.Fatalf("refusedEscalation = true for non-escalated opencode/openllms attempt %+v, want false", openllmsAtt)
	}
	e := newEnv(t)
	why := e.s.complexAuditJob(e.ctx, &CodeAudit{
		Weakest:  trustedAuditBar,
		Retries:  0,
		Attempts: []AuditAttempt{openllmsAtt},
	}, AgentModel{CLI: "claude", Model: "opus"})
	if why != complexAudit {
		t.Fatalf("complexAuditJob after non-escalated opencode/openllms attempt = %q, want %q", why, complexAudit)
	}
	// An actually escalated attempt targeting opencode/openllms still counts as escalated.
	escAtt := AuditAttempt{
		Round:     0,
		Model:     "claude/sonnet",
		Ran:       "opencode/openllms/deepseek-v4.1-flash",
		Escalated: true,
		Outcome:   "spent",
	}
	if !refusedEscalation(escAtt) {
		t.Fatalf("refusedEscalation = false for escalated opencode/openllms attempt %+v, want true", escAtt)
	}
}

// Escalating to opencode/openllms/<model> requires FeatureOpenLLMs on the
// claiming runner and does not require OpenCode Zen sign-in (c11542).
func TestEscalationToOpenCodeOpenLLMsRequiresFeatureOpenLLMs(t *testing.T) {
	be := escalationBabysit(t, inEscalationWindow, "")
	on := true
	target := "opencode/openllms/code"
	setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})
	be.finish(be.jobs()[0], false)

	yes, no := true, false
	// Runner with opencode signed in to Zen but WITHOUT FeatureOpenLLMs must stay on Claude.
	plainOpencode := be.runner(be.admin, "plain-opencode", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: "claude", Version: "2.1", SignedIn: &yes},
			{Name: "opencode", Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureEscalatedModel}
	})
	j1, in1 := be.claimAs(plainOpencode)
	wantModel(t, "opencode without FeatureOpenLLMs", in1, babysitModel, "")
	if in1.CLI != claudeCLI {
		t.Fatalf("cli = %q, want %q", in1.CLI, claudeCLI)
	}
	be.finish(j1.ID, false)

	// Start a fresh babysit to test a runner WITH FeatureOpenLLMs (even with Zen SignedIn=false).
	be2 := escalationBabysit(t, inEscalationWindow, "")
	setEscalation(t, be2.s, be2.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})
	be2.finish(be2.jobs()[0], false)
	openllmsBox := be2.runner(be2.admin, "openllms-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: "claude", Version: "2.1", SignedIn: &yes},
			{Name: "opencode", Version: "1.0", SignedIn: &no},
		}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureEscalatedModel, FeatureOpenLLMs}
	})
	_, in2 := be2.claimAs(openllmsBox)
	wantModel(t, "opencode with FeatureOpenLLMs", in2, "openllms/code", babysitModel)
	if in2.CLI != "opencode" {
		t.Fatalf("cli = %q, want opencode", in2.CLI)
	}
}

// Of an escalated job only what its main driver spent on the escalated model
// stays out of the baseline: its Haiku helpers' spend is usual.
func TestEscalationKeepsTheHelpersInTheBaseline(t *testing.T) {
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
		"then the usual model in the same session": {jobs: []job{
			{raised: true, result: `{"session_id":"main","tokens":{"cost_usd":50}}`},
			{after: 20 * time.Minute, result: `{"session_id":"main","tokens":{"cost_usd":10}}`},
		}, rows: []row{{"main", fableRow, 50}, {"main", sonnetRow, 10}}, all: 60, usual: 10, sessions: 1, models: map[string]float64{sonnetRow: 1}},
		"Fable before the raised job": {jobs: []job{{raised: true, after: 90 * time.Minute, result: mainOnly}},
			rows: []row{{"main", fableRow, 20}}, all: 20, usual: 20, sessions: 1, models: map[string]float64{fableRow: 1}},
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
			l.setClock(inEscalationWindow)
			hour := inEscalationWindow.Add(-2 * time.Hour).Truncate(time.Hour)
			for _, j := range tc.jobs {
				in := AgentJob{CLI: "claude", Model: "sonnet", Prompt: "r", Repo: "https://x.test/a/b.git"}
				if j.raised {
					in.Model, in.EscalatedFrom, in.EscalatedReason = testFableModel, "sonnet", complexAudit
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
			bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, inEscalationWindow)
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

// Only an agent's own error says an escalated model couldn't be had: a
// runner's failure that names the model, or an agent's overload, doesn't.
func TestEscalationRefusedReadsTheAgentsError(t *testing.T) {
	for msg, want := range map[string]bool{
		"claude reported an error: You've hit your weekly limit · resets Dec 24, 5pm (UTC)":                        true,
		"claude reported an error: There's an issue with the selected model (claude-fable-5-2). It may not exist.": true,
		"claude reported an error: API Error: 529 overloaded (model claude-fable-5-2)":                             false,
		"pushing claude-fable-5-2 work to the branch: push rejected":                                               false,
		"the runner can't run claude --model claude-fable-5-2: You've hit your limit":                              false,
		"claude reported an error: claude --model claude-fable-5-2 exited with status 1":                           false,
	} {
		if got := escalationRefused(msg, claudeCLI, testFableModel); got != want {
			t.Errorf("escalationRefused(%q) = %v, want %v", msg, got, want)
		}
	}
}

// Cross-CLI escalation (e.g. Antigravity Gemini 4 Neon) updates job CLI,
// checks runner readiness, respects per-family sibling deduplication, backs off
// on refusal, and preserves confinement for non-audit jobs.
func TestCrossCLIEscalationToNeon(t *testing.T) {
	now := inEscalationWindow

	t.Run("strong babysit round escalates to Neon and updates job cli", func(t *testing.T) {
		be := escalationBabysit(t, now, "")
		enableNeonEscalation(t, be.s, be.admin, nil)
		be.finish(be.jobs()[0], false)
		box := be.escalationBox("laptop")
		claim, in := be.claimAs(box)
		wantModel(t, "strong round on neon", in, assessorModel, babysitModel)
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

	t.Run("claude-only runner stays on sonnet", func(t *testing.T) {
		be := escalationBabysit(t, now, "")
		enableNeonEscalation(t, be.s, be.admin, nil)
		be.finish(be.jobs()[0], false)
		yes := true
		claudeOnly := be.runner(be.admin, "claude-only", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureEscalatedModel}
		})
		_, in := be.claimAs(claudeOnly)
		wantModel(t, "claude-only runner", in, babysitModel, "")
		if in.CLI != claudeCLI {
			t.Fatalf("cli = %q, want %q", in.CLI, claudeCLI)
		}
	})

	t.Run("neon refusal backs off to sonnet", func(t *testing.T) {
		for name, errMsg := range map[string]string{
			"usage limit":                 "antigravity reported an error: You've hit your usage limit",
			"model gone":                  "antigravity reported an error: model not found: gemini-4-neon-high",
			"model name before not found": "antigravity reported an error: model gemini-4-neon-high not found",
		} {
			t.Run(name, func(t *testing.T) {
				be := escalationBabysit(t, now, "")
				enableNeonEscalation(t, be.s, be.admin, nil)
				be.finish(be.jobs()[0], false)
				box := be.escalationBox("laptop")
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
		be := escalationBabysit(t, now, "")
		enableNeonEscalation(t, be.s, be.admin, nil)
		be.finish(be.jobs()[0], false)
		box := be.escalationBox("laptop")
		later := now.Add(2 * time.Hour).UnixMilli()
		b := be.babysit()
		if _, err := be.s.db.W.Exec(`UPDATE babysits SET cli_limits = ? WHERE id = ?`,
			fmt.Sprintf(`{%q:{"until":%d,"at":%d}}`, assessorCLI, later, now.UnixMilli()), b.ID); err != nil {
			t.Fatal(err)
		}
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
		be2 := escalationBabysit(t, now, "")
		enableNeonEscalation(t, be2.s, be2.admin, nil)
		be2.finish(be2.jobs()[0], false)
		if _, err := be2.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, error, timeout, source, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			be2.admin.User.ID, JobAgent, "assessor", assessorCLI, mustJSON(AgentJob{CLI: assessorCLI, Model: assessorModel, Prompt: "assess", Repo: "https://x.test/a/b.git"}),
			"failed", "antigravity reported an error: You've hit your usage limit", 600, "babysit",
			now.Add(-5*time.Minute).UnixMilli(), now.Add(-5*time.Minute).UnixMilli(), now.Add(-time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		_, in2 := be2.claimAs(be2.escalationBox("laptop"))
		wantModel(t, "after assessor antigravity limit", in2, babysitModel, "")
		if in2.CLI != claudeCLI {
			t.Fatalf("cli after assessor limit = %q, want %q", in2.CLI, claudeCLI)
		}
	})

	t.Run("high-stakes audit keeps confine on Neon and respects model-family sibling rules", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		a.setClock(now)
		enableNeonEscalation(t, a.s, a.admin, nil)
		a.escalationBox("auditbox", FeatureGatewayAudit)
		round := a.highStakesRound()
		for range 7 {
			a.tick(10 * time.Minute)
		}
		a.s.Wait()
		rv, err := a.s.roundReviewer(a.ctx, round)
		if err != nil || rv == nil || rv.JobID == nil {
			t.Fatalf("reviewer %+v, %v", rv, err)
		}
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
		box := a.escalationBox("auditbox", FeatureGatewayAudit)
		j, in := a.claimAs(box)
		for j.ID != *rv.JobID {
			a.tick(siblingPanelDeferWindow)
			j, in = a.claimAs(box)
		}
		wantModel(t, "reviewer on neon", in, assessorModel, "sonnet")
		if in.CLI != assessorCLI {
			t.Fatalf("audit cli = %q, want %q", in.CLI, assessorCLI)
		}
		if !in.Confine {
			t.Fatalf("neon-escalated audit cleared Confine=false, want true (Audit 7213.4)")
		}
		gotName, err := a.s.auditEscalation(a.ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantName := auditModelName(AgentModel{CLI: assessorCLI, Model: assessorModel})
		if gotName != wantName {
			t.Fatalf("auditEscalation = %q, want %q", gotName, wantName)
		}

		// Neon sibling does NOT block Claude-family escalation.
		other := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:claude", round), AuditQueued)
		if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
			taken, err := a.s.roundHasEscalatedOrFamily(a.ctx, tx, other, escalationTarget{cli: claudeCLI, model: testFableModel})
			if err != nil {
				return err
			}
			if taken {
				t.Fatalf("roundHasEscalatedOrFamily(claude, fable) = true for a Neon-escalated sibling, want false")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// 1) A non-escalated non-Gemini sibling (claude) does NOT block Neon escalation.
		freshRound := round + 100
		_, targetKey1, _ := roundAuditKeys(freshRound)
		claudeSib := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:claude", freshRound), AuditRunning)
		a.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			a.admin.User.ID, JobAudit, "claude sib", claudeCLI, mustJSON(AgentJob{CLI: claudeCLI, Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git"}),
			"running", 600, auditSource, claudeSib, now.UnixMilli())
		target := a.copyAudit(rv.ID, targetKey1, AuditQueued)
		raw := mustJSON(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git", Complex: complexAudit, Confine: true})
		var firstJobID int64
		if err := a.s.db.W.QueryRow(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			a.admin.User.ID, JobAudit, "target", claudeCLI, raw, "running", 600, auditSource, target, now.UnixMilli()).Scan(&firstJobID); err != nil {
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
		if gotFirstCLI != assessorCLI || !gotFirst.Confine {
			t.Fatalf("non-gemini sibling cli=%q confine=%v, want %q/true", gotFirstCLI, gotFirst.Confine, assessorCLI)
		}

		// 2) A non-escalated Gemini/Antigravity sibling DOES block Neon escalation.
		freshRound2 := round + 200
		_, targetKey2, _ := roundAuditKeys(freshRound2)
		gemSib := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:gemini", freshRound2), AuditRunning)
		a.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			a.admin.User.ID, JobAudit, "gemini sib", assessorCLI, mustJSON(AgentJob{CLI: assessorCLI, Model: assessorModel, Prompt: "hi", Repo: "https://git.example.com/a/b.git"}),
			"running", 600, auditSource, gemSib, now.UnixMilli())
		target2 := a.copyAudit(rv.ID, targetKey2, AuditQueued)
		var secondJobID int64
		if err := a.s.db.W.QueryRow(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			a.admin.User.ID, JobAudit, "target2", claudeCLI, raw, "running", 600, auditSource, target2, now.UnixMilli()).Scan(&secondJobID); err != nil {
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

		// 3) A gateway sibling identified by code_audits.model or code_audits.target_family blocks Neon escalation.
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
				"done", 600, auditSource, gwSib, now.UnixMilli())
			target3 := a.copyAudit(rv.ID, targetKey3, AuditQueued)
			if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
				taken, err := a.s.roundHasEscalatedOrFamily(a.ctx, tx, target3, escalationTarget{cli: assessorCLI, model: assessorModel})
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
		a.setClock(now)
		enableNeonEscalation(t, a.s, a.admin, nil)
		a.box = a.escalationBox("box")
		sonnet := AgentModel{CLI: "claude", Model: "sonnet"}
		id := a.escalationAudit("feat", trustedAuditBar, "", sonnet)
		j, in := a.claimAs(a.box)
		wantModel(t, "first audit on neon", in, assessorModel, "sonnet")
		if in.CLI != assessorCLI || !in.Confine {
			t.Fatalf("first audit cli=%q confine=%v, want %q/true", in.CLI, in.Confine, assessorCLI)
		}
		a.finish(j.ID, "failed", nil, "antigravity can't run a read-only job here: wp's Antigravity hooks, which keep it from writing, aren't installed or are out of date: run wp hook antigravity")
		a.work()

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

		id2 := a.escalationAudit("feat2", trustedAuditBar, "", sonnet)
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
		e.setClock(now)
		enableNeonEscalation(t, e.s, e.admin, nil)
		box := e.escalationBox("box")
		target := escalationTarget{cli: assessorCLI, model: assessorModel, effort: assessorEffort}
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
					e.admin.User.ID, tc.kind, name, claudeCLI, raw, "running", 600, babysitSource, now.UnixMilli()).Scan(&jobID); err != nil {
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

// Covers the re-architected stateless baseline attribution in guardSpending
// (Audit #5804.4, #5804.5, #5804.6):
//  1. Distinct Claude versions in the same family (claude-opus-5-6 ordinary vs
//     claude-opus-5-5 escalated) match strictly via claudeModelMatches and are
//     independent of SQL row order (5804.5).
//  2. Escalated-only uploaded hours (including list-price > cost_usd) do not
//     leak escalated models into b.Models and keep ordinary cost_usd intact
//     via model-aware sessCost (5804.4).
//  3. Escalated job running before ordinary job on the same session and exact
//     same model does not double-count ordinary spend (ordinary-first sessCost).
//  4. Zero-cost failed escalated job that still uploaded usage_hours excludes
//     its escalated spend above ordinary cost_usd (5804.6).
//  5. Multi-machine usage_hours rows for the same (session, hour, model) are
//     aggregated before raisedExcludedCost so ordCap is applied once.
func TestEscalationBaselineOrderIndependentAndExactModels(t *testing.T) {
	const (
		opus55 = "claude-opus-5-5"
		opus56 = "claude-opus-5-6"
	)
	insertHourMachine := func(t *testing.T, l *liveEnv, hour time.Time, machine, sess, model string, usd float64) {
		t.Helper()
		book, _, err := l.s.loadPrices(l.ctx)
		if err != nil {
			t.Fatal(err)
		}
		p, ok := book.find(model)
		if !ok {
			t.Fatalf("no price for %s", model)
		}
		out := int64(math.Round(usd / p.Cost(0, 1_000_000, 0, 0, 0) * 1_000_000))
		l.exec(`INSERT INTO usage_hours(user_id, machine, hour, repo, model, kind, session, messages, input, output, cache_write_5m, cache_write_1h, cache_read) VALUES (?, ?, ?, 'acme/app', ?, 'main', ?, 1, 0, ?, 0, 0, 0)`,
			l.me.User.ID, machine, hour.UnixMilli(), model, sess, out)
	}

	for _, order := range []string{"escalated-first", "ordinary-first"} {
		t.Run("distinct versions in same family ("+order+")", func(t *testing.T) {
			l := newLiveEnv(t)
			active := inEscalationWindow
			l.setClock(active)
			hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
			ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus56, Prompt: "ord", Repo: "https://x.test/a/b.git"})
			raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "esc", Repo: "https://x.test/a/b.git"})
			l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				l.me.User.ID, JobAgent, "ord", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
			l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				l.me.User.ID, JobAgent, "esc", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.Add(15*time.Minute).UnixMilli(), hour.Add(15*time.Minute).UnixMilli(), hour.Add(30*time.Minute).UnixMilli())
			if order == "escalated-first" {
				insertHourMachine(t, l, hour, "box", "sess-shared", opus55, 50)
				insertHourMachine(t, l, hour, "box", "sess-shared", opus56, 10)
			} else {
				insertHourMachine(t, l, hour, "box", "sess-shared", opus56, 10)
				insertHourMachine(t, l, hour, "box", "sess-shared", opus55, 50)
			}
			bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(bl.HourMax-10) > 0.05 || bl.Sessions != 1 {
				t.Fatalf("HourMax=%v Sessions=%d, want 10 and 1", bl.HourMax, bl.Sessions)
			}
			if _, leaked := bl.Models[opus55]; leaked {
				t.Fatalf("escalated %s leaked into baseline models: %+v", opus55, bl.Models)
			}
			if bl.Models[opus56] != 1 {
				t.Fatalf("ordinary %s share = %v, want 1 (models=%+v)", opus56, bl.Models[opus56], bl.Models)
			}
		})
	}

	t.Run("escalated-only uploaded hours do not leak escalated model or drop ordinary cost", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus56, Prompt: "ord", Repo: "https://x.test/a/b.git"})
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "esc", Repo: "https://x.test/a/b.git"})
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "ord", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "esc", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.Add(15*time.Minute).UnixMilli(), hour.Add(15*time.Minute).UnixMilli(), hour.Add(30*time.Minute).UnixMilli())
		// Only escalated hours uploaded (even exceeding cost_usd by $10).
		insertHourMachine(t, l, hour, "box", "sess-shared", opus55, 60)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if _, leaked := bl.Models[opus55]; leaked {
			t.Fatalf("escalated %s leaked into baseline models: %+v", opus55, bl.Models)
		}
		if math.Abs(bl.HourMax-10) > 0.05 {
			t.Fatalf("HourMax=%v, want 10 (ordinary job cost preserved, escalated hours excluded)", bl.HourMax)
		}
	})

	t.Run("escalated job before ordinary job on same model does not double-count ordinary spend", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "esc", Repo: "https://x.test/a/b.git"})
		ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, Prompt: "ord", Repo: "https://x.test/a/b.git"})
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "esc", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "ord", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.Add(20*time.Minute).UnixMilli(), hour.Add(20*time.Minute).UnixMilli(), hour.Add(30*time.Minute).UnixMilli())
		insertHourMachine(t, l, hour, "box", "sess-shared", opus55, 50)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(bl.HourMax-10) > 0.05 || bl.Sessions != 1 {
			t.Fatalf("HourMax=%v Sessions=%d, want 10 and 1 (no double-counting)", bl.HourMax, bl.Sessions)
		}
	})

	t.Run("zero-cost failed escalated job excludes its uploaded hours above ordinary cost", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, Prompt: "ord", Repo: "https://x.test/a/b.git"})
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "esc", Repo: "https://x.test/a/b.git"})
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "ord", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "esc", "claude", string(raisedIn), "failed", 600, babysitSource, `{"session_id":"sess-shared"}`, hour.Add(15*time.Minute).UnixMilli(), hour.Add(15*time.Minute).UnixMilli(), hour.Add(20*time.Minute).UnixMilli())
		// $10 ordinary + $50 uploaded by the failed zero-cost escalated job.
		insertHourMachine(t, l, hour, "box", "sess-shared", opus55, 60)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(bl.HourMax-10) > 0.05 || bl.Sessions != 1 {
			t.Fatalf("failed zero-cost escalated hours leaked: HourMax=%v Sessions=%d, want 10 and 1", bl.HourMax, bl.Sessions)
		}
	})

	t.Run("multi-machine rows for same session-hour-model apply ordinary cap once", func(t *testing.T) {
		l := newLiveEnv(t)
		active := inEscalationWindow
		l.setClock(active)
		hour := active.Add(-2 * time.Hour).Truncate(time.Hour)
		ordinaryIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, Prompt: "ord", Repo: "https://x.test/a/b.git"})
		raisedIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: opus55, EscalatedFrom: "sonnet", EscalatedReason: complexStrongRound, Prompt: "esc", Repo: "https://x.test/a/b.git"})
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "ord", "claude", string(ordinaryIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":10}}`, hour.UnixMilli(), hour.UnixMilli(), hour.Add(10*time.Minute).UnixMilli())
		l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.me.User.ID, JobAgent, "esc", "claude", string(raisedIn), "done", 600, babysitSource, `{"session_id":"sess-shared","tokens":{"cost_usd":50}}`, hour.Add(15*time.Minute).UnixMilli(), hour.Add(15*time.Minute).UnixMilli(), hour.Add(30*time.Minute).UnixMilli())
		insertHourMachine(t, l, hour, "box-a", "sess-shared", opus55, 30)
		insertHourMachine(t, l, hour, "box-b", "sess-shared", opus55, 30)
		bl, err := l.s.guardBaseline(l.ctx, l.me.User.ID, active)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(bl.HourMax-10) > 0.05 {
			t.Fatalf("multi-machine HourMax=%v, want 10 (ordCap applied once)", bl.HourMax)
		}
	})
}

// Antigravity Sonnet (a cross-CLI Claude-family target) must NOT be skipped
// merely because an ordinary Claude CLI sibling is already running in the same
// review round, while a second Antigravity Sonnet in the same round IS blocked
// (Audit #5804.1 / #5763.2).
func TestAntigravitySonnetEscalatesBesideClaudeSibling(t *testing.T) {
	a, _ := auditAPEnv(t)
	now := inEscalationWindow
	a.setClock(now)
	on := true
	target := "antigravity/claude-sonnet-5-5-high"
	eff := "high"
	setEscalation(t, a.s, a.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target, Effort: &eff})
	box := a.escalationBox("agy-box", FeatureGatewayAudit)

	round := a.highStakesRound()
	for range 7 {
		a.tick(10 * time.Minute)
	}
	a.s.Wait()
	rv, err := a.s.roundReviewer(a.ctx, round)
	if err != nil || rv == nil {
		t.Fatalf("reviewer = %v, %v", rv, err)
	}

	const testRound = int64(777)
	_, revKey, _ := roundAuditKeys(testRound)

	// Running ordinary Claude reviewer sibling in the same round.
	claudeRev := a.copyAudit(rv.ID, revKey, AuditRunning)
	a.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		a.admin.User.ID, JobAudit, "claude rev", claudeCLI, mustJSON(AgentJob{CLI: claudeCLI, Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git"}),
		"running", 600, auditSource, claudeRev, now.UnixMilli())

	// Claim a sibling complex Claude audit in the same round -> must escalate to Antigravity Sonnet.
	sib1 := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:family:claude", testRound), AuditQueued)
	raw := mustJSON(AgentJob{CLI: claudeCLI, Model: "sonnet", Prompt: "hi", Repo: "https://git.example.com/a/b.git", Complex: complexAudit, Confine: true})
	var job1ID int64
	if err := a.s.db.W.QueryRow(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		a.admin.User.ID, JobAudit, "sib1", claudeCLI, raw, "running", 600, auditSource, sib1, now.UnixMilli()).Scan(&job1ID); err != nil {
		t.Fatal(err)
	}
	var got1 AgentJob
	var got1CLI string
	if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
		out, cli, err := a.s.escalateClaim(a.ctx, tx, box, &claimedJob{id: job1ID, kind: JobAudit, sourceID: sib1, cli: claudeCLI, source: auditSource, input: raw})
		if err != nil {
			return err
		}
		got1CLI = cli
		return json.Unmarshal([]byte(out), &got1)
	}); err != nil {
		t.Fatal(err)
	}
	wantModel(t, "antigravity sonnet beside ordinary claude sibling", got1, "claude-sonnet-5-5-high", "sonnet")
	if got1CLI != assessorCLI {
		t.Fatalf("cli = %q, want %q", got1CLI, assessorCLI)
	}

	// A second sibling in the same round while Antigravity Sonnet is already running must stay on Claude.
	sib2 := a.copyAudit(rv.ID, fmt.Sprintf("review-round:%d:other", testRound), AuditQueued)
	var job2ID int64
	if err := a.s.db.W.QueryRow(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at) VALUES (?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		a.admin.User.ID, JobAudit, "sib2", claudeCLI, raw, "running", 600, auditSource, sib2, now.UnixMilli()).Scan(&job2ID); err != nil {
		t.Fatal(err)
	}
	var got2 AgentJob
	var got2CLI string
	if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
		out, cli, err := a.s.escalateClaim(a.ctx, tx, box, &claimedJob{id: job2ID, kind: JobAudit, sourceID: sib2, cli: claudeCLI, source: auditSource, input: raw})
		if err != nil {
			return err
		}
		got2CLI = cli
		return json.Unmarshal([]byte(out), &got2)
	}); err != nil {
		t.Fatal(err)
	}
	wantModel(t, "second sibling blocked by running antigravity sonnet", got2, "sonnet", "")
	if got2CLI != claudeCLI {
		t.Fatalf("second sibling cli = %q, want %q", got2CLI, claudeCLI)
	}
}

// Escalating a Claude audit to opencode/openllms/* must attach the audit's
// OpenLLMs capability-bar and family-exclusion routing fields so the runner
// starts openLLMsRoutingProxy just like a native OpenLLMs audit slot (Audit #5804.2).
func TestEscalationToOpenCodeOpenLLMsPreservesAuditBarAndExcludes(t *testing.T) {
	a := newAgentEnv(t)
	a.setClock(inEscalationWindow)
	on := true
	target := "opencode/openllms/code"
	setEscalation(t, a.s, a.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})

	no := false
	box := a.runner(a.admin, "openllms-box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureEscalatedModel, FeatureConfine, FeatureAudit, FeatureOpenLLMs}
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI},
			{Name: "opencode", SignedIn: &no},
		}
	})

	// 1) Trusted-bar audit gets gateway_weakest = trustedAuditBar and gateway_paid = "fallback".
	a.escalationAudit("feat", trustedAuditBar, "", AgentModel{CLI: claudeCLI, Model: "sonnet"})
	_, in := a.claimAs(box)
	wantModel(t, "openllms trusted-bar audit", in, "openllms/code", "sonnet")
	if in.CLI != "opencode" {
		t.Fatalf("cli = %q, want opencode", in.CLI)
	}
	if in.GatewayWeakest != trustedAuditBar || in.GatewayPaid != "fallback" {
		t.Fatalf("openllms routing weakest=%q paid=%q, want %q / %q", in.GatewayWeakest, in.GatewayPaid, trustedAuditBar, "fallback")
	}

	// 2) Council target_family audit also gets gateway_exclude matching openLLMsAuditRouting.
	id2 := a.escalationAudit("feat2", trustedAuditBar, "", AgentModel{CLI: claudeCLI, Model: "sonnet"})
	a.exec(`UPDATE code_audits SET target_family = 'claude' WHERE id = ?`, id2)
	_, in2 := a.claimAs(box)
	wantModel(t, "openllms target-family audit", in2, "openllms/code", "sonnet")
	if in2.GatewayWeakest != trustedAuditBar || len(in2.GatewayExclude) == 0 {
		t.Fatalf("target_family audit weakest=%q exclude=%v, want bar and non-empty excludes", in2.GatewayWeakest, in2.GatewayExclude)
	}

	// 3) Escalating a babysit strong rung to opencode/openllms/code enforces
	// gateway_paid="never" and gateway_weakest=babysitStrongBar (WP-2870).
	bsRaw, _ := json.Marshal(AgentJob{
		CLI:        claudeCLI,
		Model:      babysitModel,
		Prompt:     "fix pr",
		Repo:       "https://git.example.com/me/app.git",
		Base:       "feat",
		Branch:     "feat",
		Push:       true,
		Permission: AgentEditRun,
	})
	if _, err := a.s.EnqueueRunnerJob(a.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: a.admin.User.ID,
		Input:   bsRaw,
		Source:  babysitSource,
		Timeout: 600,
		Complex: complexStrongRound,
	}); err != nil {
		t.Fatalf("EnqueueRunnerJob(babysit strong): %v", err)
	}
	_, in3 := a.claimAs(box)
	wantModel(t, "openllms babysit strong round", in3, "openllms/code", babysitModel)
	if in3.CLI != "opencode" || in3.GatewayPaid != "never" || in3.GatewayWeakest != babysitStrongBar {
		t.Fatalf("babysit escalated routing = cli:%q weakest:%q paid:%q, want opencode/%q/never",
			in3.CLI, in3.GatewayWeakest, in3.GatewayPaid, babysitStrongBar)
	}
}

// Escalating a babysit strong round or audit to free-only opencode/openllms/code
// that hits no_model_at_bar must uncount/requeue the round on the asked-for
// Claude model and put opencode/openllms/code into escalation refusal backoff,
// without cross-suppressing distinct OpenLLMs virtual routes (WP-2870).
func TestEscalationOpenLLMsNoModelAtBarUncountsAndBacksOff(t *testing.T) {
	for name, errMsg := range map[string]string{
		"reported_error": "opencode reported an error: no_model_at_bar: nothing at the quality bar",
		"model_refused":  "opencode's model refused: no_model_at_bar: nothing at the quality bar",
	} {
		t.Run(name, func(t *testing.T) {
			be := escalationBabysit(t, inEscalationWindow, "")
			on := true
			target := "opencode/openllms/code"
			setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})

			no := false
			box := be.runner(be.admin, "openllms-box", func(r *RunnerRegistration) {
				r.Features = []string{FeatureEscalatedModel, FeatureConfine, FeatureAudit, FeatureOpenLLMs}
				r.CLIs = []RunnerCLI{
					{Name: claudeCLI},
					{Name: "opencode", SignedIn: &no},
				}
			})

			// Base round fails -> strong round enqueued.
			be.finish(be.jobs()[0], false)
			j, in := be.claimAs(box)
			wantModel(t, "escalated strong round", in, "openllms/code", babysitModel)
			if in.CLI != "opencode" || in.GatewayPaid != "never" || in.GatewayWeakest != babysitStrongBar {
				t.Fatalf("escalated strong round = cli:%q paid:%q weakest:%q, want opencode/never/%q",
					in.CLI, in.GatewayPaid, in.GatewayWeakest, babysitStrongBar)
			}

			// Fail with no_model_at_bar -> roundLimited must be true so the round
			// is uncounted and retried immediately on claude/sonnet, never counted
			// as a failed strong round or pushed to the assessor.
			be.failWith(j.ID, errMsg)
			be.step()
			b := be.babysit()
			if b.Round != 2 || len(b.Rounds) != 2 || b.JobID == 0 || b.JobID == j.ID || !b.Rounds[1].Strong || b.Rounds[1].Model != babysitModel || b.Rounds[1].Assessor {
				t.Fatalf("babysit did not uncount and retry strong round: round=%d job=%d (was %d) rounds=%+v",
					b.Round, b.JobID, j.ID, b.Rounds)
			}

			// escalationRefusedUntil must back off opencode/openllms/code for limitRetry.
			owner := be.admin.User.ID
			until, err := be.s.escalationRefusedUntil(be.ctx, be.s.db.R, owner, "opencode", "openllms/code")
			if err != nil {
				t.Fatal(err)
			}
			wantUntil := msTime(be.ended(j.ID)).Add(limitRetry)
			if !until.Equal(wantUntil) {
				t.Fatalf("escalationRefusedUntil(opencode/openllms/code) = %v, want %v", until, wantUntil)
			}
			// A distinct OpenLLMs virtual route must not be cross-suppressed.
			otherUntil, err := be.s.escalationRefusedUntil(be.ctx, be.s.db.R, owner, "opencode", "openllms/review-verify")
			if err != nil {
				t.Fatal(err)
			}
			if !otherUntil.IsZero() {
				t.Fatalf("escalationRefusedUntil(opencode/openllms/review-verify) = %v, want zero", otherUntil)
			}

			// Next claim of the retried strong round must stay on claude/sonnet.
			again, inAgain := be.claimAs(box)
			wantModel(t, "retried strong round during backoff", inAgain, babysitModel, "")
			if inAgain.CLI != claudeCLI {
				t.Fatalf("retried strong round cli = %q, want %q", inAgain.CLI, claudeCLI)
			}
			be.finish(again.ID, true)
		})
	}

	// Escalated Claude audit hitting "opencode's model refused: no_model_at_bar: ..."
	// must classify as Outcome="model" so refusedEscalation requeues on Claude and
	// backs off opencode/openllms/code escalation.
	t.Run("escalated_audit_model_refused_requeues_on_claude", func(t *testing.T) {
		a := newAgentEnv(t)
		a.setClock(inEscalationWindow)
		on := true
		target := "opencode/openllms/code"
		setEscalation(t, a.s, a.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})

		no := false
		box := a.runner(a.admin, "openllms-audit-box", func(r *RunnerRegistration) {
			r.Features = []string{FeatureEscalatedModel, FeatureConfine, FeatureAudit, FeatureOpenLLMs}
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI},
				{Name: "opencode", SignedIn: &no},
			}
		})
		aid := a.escalationAudit("feat-nobar", trustedAuditBar, "", AgentModel{CLI: claudeCLI, Model: "sonnet"})
		j1, in1 := a.claimAs(box)
		wantModel(t, "escalated audit", in1, "openllms/code", "sonnet")
		a.finish(j1.ID, "failed", nil, "opencode's model refused: no_model_at_bar: nothing at the quality bar")
		a.work()

		got, err := a.s.GetAudit(a.ctx, a.admin, aid)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditRunning || got.JobID == nil || *got.JobID == j1.ID || len(got.Attempts) != 1 || got.Attempts[0].Outcome != "model" || !refusedEscalation(got.Attempts[0]) {
			t.Fatalf("audit after opencode no_model_at_bar = status:%q job:%v (was %d) attempts:%+v, want running new job with refusedEscalation Outcome=model",
				got.Status, got.JobID, j1.ID, got.Attempts)
		}
		_, in2 := a.claimAs(box)
		wantModel(t, "requeued audit on claude", in2, "sonnet", "")
		if in2.CLI != claudeCLI {
			t.Fatalf("requeued audit cli = %q, want %q", in2.CLI, claudeCLI)
		}
	})
}

// Review wait text and reviewerLabel must report the actual escalated runtime
// (e.g. "Neon review #N" / "an Antigravity session") while the reviewer job is
// running and after settlement, not "a new Claude Code session" (Audit #5804.7 / #5763.4).
func TestNeonEscalatedReviewerWaitText(t *testing.T) {
	a, _ := auditAPEnv(t)
	now := inEscalationWindow
	a.setClock(now)
	enableNeonEscalation(t, a.s, a.admin, nil)
	box := a.escalationBox("auditbox", FeatureGatewayAudit)
	round := a.highStakesRound()
	for range 7 {
		a.tick(10 * time.Minute)
	}
	a.s.Wait()

	rv, err := a.s.roundReviewer(a.ctx, round)
	if err != nil || rv == nil || rv.JobID == nil {
		t.Fatalf("reviewer = %v, %v", rv, err)
	}
	// Before claim: queued on Claude -> still describes Claude Code session.
	labelBefore, sessBefore := a.s.reviewerWaitDesc(a.ctx, rv)
	if !strings.HasPrefix(labelBefore, "Sonnet review #") || sessBefore != "a new Claude Code session" {
		t.Fatalf("before claim: label=%q session=%q", labelBefore, sessBefore)
	}

	// Claim onto Antigravity Neon -> while running, wait text and reviewProgress must describe Antigravity Neon.
	j, in := a.claimAs(box)
	for j.ID != *rv.JobID {
		a.tick(siblingPanelDeferWindow)
		j, in = a.claimAs(box)
	}
	wantModel(t, "reviewer claimed on neon", in, assessorModel, "sonnet")
	rvRunning, err := a.s.roundReviewer(a.ctx, round)
	if err != nil || rvRunning == nil {
		t.Fatalf("running reviewer = %v, %v", rvRunning, err)
	}
	labelRun, sessRun := a.s.reviewerWaitDesc(a.ctx, rvRunning)
	if !strings.HasPrefix(labelRun, "Neon review #") || sessRun != "an Antigravity session" {
		t.Fatalf("while running on neon: label=%q session=%q, want Neon review #... / an Antigravity session", labelRun, sessRun)
	}
	var roundSessID int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM work_log WHERE id = ?`, round).Scan(&roundSessID); err != nil {
		t.Fatal(err)
	}
	prog := a.s.reviewProgress(a.ctx, &reviewAsk{session: &AgentSession{ID: roundSessID, userID: a.admin.User.ID}})
	if !strings.Contains(prog, "Neon review #") || !strings.Contains(prog, "an Antigravity session") {
		t.Fatalf("reviewProgress while Neon reviewer running = %q, want Neon review #... and an Antigravity session", prog)
	}
	if strings.Contains(prog, "a new Claude Code session, reviews the change too") {
		t.Fatalf("reviewProgress still calls Neon reviewer a Claude Code session: %q", prog)
	}

	// The wait the round's plan gives names the runtime that has the reviewer
	// too, not a Claude Code session.
	plan, err := a.s.planReview(a.ctx, a.step(), a.round(round), a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.wait, "Neon review #") || !strings.Contains(plan.wait, "(an Antigravity session)") || strings.Contains(plan.wait, "Claude Code session") {
		t.Fatalf("plan wait while Neon reviewer running = %q, want Neon review #... (an Antigravity session)", plan.wait)
	}

	// After settlement: the reviewer's label also reports Neon, not Claude.
	res := map[string]any{"structured": map[string]any{"summary": "Clean.", "findings": []any{}}}
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, j.ID, RunnerFinish{State: "done", Result: []byte(mustJSON(res))}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	rvDone, err := a.s.roundReviewer(a.ctx, round)
	if err != nil || rvDone == nil {
		t.Fatalf("done reviewer = %v, %v", rvDone, err)
	}
	if gotLabel := a.s.reviewerLabel(a.ctx, rvDone); !strings.HasPrefix(gotLabel, "Neon review #") {
		t.Fatalf("settled reviewerLabel = %q, want Neon review #...", gotLabel)
	}
}

// Corrupt JSON in server_settings.job_escalation must surface an error on Get
// and partial Set (never silently pretending default-off or overwriting), while
// Reset recovers cleanly and escalateClaim degrades safely (Audit #5804.8 / #5763.3).
func TestCorruptJobEscalationSettingsErrorsAndRecoversOnReset(t *testing.T) {
	e := newEnv(t)
	e.exec(`INSERT INTO server_settings(key, value) VALUES (?, ?)`, jobEscalationSettingKey, "{corrupt-json")

	if _, err := e.s.GetJobEscalationSettings(e.ctx, e.admin); err == nil {
		t.Fatal("GetJobEscalationSettings returned nil error on corrupt JSON, want decode error")
	}
	eff := "high"
	if _, err := e.s.SetJobEscalationSettings(e.ctx, e.admin, JobEscalationSettingsInput{Effort: &eff}); err == nil {
		t.Fatal("partial SetJobEscalationSettings succeeded on corrupt JSON, want error to prevent silent overwrite")
	}
	// Reset must recover cleanly from the corrupt row.
	got, err := e.s.SetJobEscalationSettings(e.ctx, e.admin, JobEscalationSettingsInput{Reset: true})
	if err != nil {
		t.Fatalf("Reset on corrupt job_escalation failed: %v", err)
	}
	if got.Enabled || got.Active || got.Source != "default" {
		t.Fatalf("after reset: %+v, want default off", got)
	}
}

// End-to-end settlement test for #11668 / #11672: a failed non-escalated
// opencode/openllms audit attempt that reported served_model (setting Ran) must
// NOT trigger refusedEscalation requeue of slot 0; it must advance to the next
// slot (claude/sonnet) and still allow escalation on that Claude slot.
func TestOpenLLMsFailedAttemptWithServedModelAdvancesChain(t *testing.T) {
	a := newAgentEnv(t)
	a.setClock(inEscalationWindow)
	enableFableEscalation(t, a.s, a.admin, nil)

	no := false
	a.box = a.runner(a.admin, "openllms-claude-box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureEscalatedModel, FeatureConfine, FeatureAudit, FeatureOpenLLMs}
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI},
			{Name: "opencode", SignedIn: &no},
		}
	})

	id := a.escalationAudit("feat", trustedAuditBar, "",
		AgentModel{CLI: "opencode", Model: "openllms/review"},
		AgentModel{CLI: claudeCLI, Model: "sonnet"},
	)
	j0, in0 := a.claimAs(a.box)
	if in0.CLI != "opencode" || in0.Model != "openllms/review" {
		t.Fatalf("slot 0 claimed %s/%s, want opencode/openllms/review", in0.CLI, in0.Model)
	}
	// Fail slot 0 as spent while reporting served_model (which populates att.Ran).
	a.finish(j0.ID, "failed", map[string]any{"served_model": "deepseek-v4.1-flash"}, "opencode reported an error: You've hit your usage limit")
	a.work()

	// Slot 0 must NOT be requeued; audit must advance to slot 1 (claude/sonnet),
	// which is still marked complex and escalated to Fable.
	j1, in1 := a.claimAs(a.box)
	wantModel(t, "slot 1 escalated after non-escalated openllms failure", in1, testFableModel, "sonnet")
	a.finish(j1.ID, "done", map[string]any{"structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	a.work()

	got, err := a.s.GetAudit(a.ctx, a.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditDone || len(got.Attempts) != 2 {
		t.Fatalf("audit status=%s attempts=%+v, want done with 2 attempts", got.Status, got.Attempts)
	}
	if got.Attempts[0].Escalated || got.Attempts[0].Ran != "opencode/openllms/deepseek-v4.1-flash" {
		t.Fatalf("slot 0 attempt = %+v, want non-escalated with served_model in Ran", got.Attempts[0])
	}
	if !got.Attempts[1].Escalated || got.Attempts[1].Ran != "claude/"+testFableModel {
		t.Fatalf("slot 1 attempt = %+v, want escalated to Fable", got.Attempts[1])
	}
}

// Configuring claude/fable resolves dynamically at claim time to the latest
// Fable version tracked by model_alias_history (WP-2677 + WP-2723), while
// native Claude CLI aliases ("sonnet", "opus", "haiku") stay bare.
func TestJobEscalationResolvesRegistryAliasAtClaimTime(t *testing.T) {
	be := escalationBabysit(t, inEscalationWindow, "")
	on := true
	target := claudeCLI + "/fable"
	setEscalation(t, be.s, be.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})

	// Before any newer Fable is observed, claude/fable resolves to default fallback claude-fable-5-2.
	be.finish(be.jobs()[0], false)
	j1, in1 := be.claimAs(be.escalationBox("laptop"))
	wantModel(t, "strong round resolves bare fable alias to fallback", in1, testFableModel, babysitModel)
	if in1.CLI != claudeCLI {
		t.Fatalf("cli = %q, want %q", in1.CLI, claudeCLI)
	}
	be.finish(j1.ID, false)

	// Once an admin observes claude-fable-5-3, the next complex job automatically
	// resolves claude/fable to claude-fable-5-3 with zero setting or code changes.
	be.s.observeModel(be.ctx, "claude-fable-5-3", "job", inEscalationWindow)
	ae := newAgentEnv(t)
	ae.setClock(inEscalationWindow)
	ae.s.observeModel(ae.ctx, "claude-fable-5-3", "job", inEscalationWindow)
	setEscalation(t, ae.s, ae.admin, JobEscalationSettingsInput{Enabled: &on, Target: &target})
	ae.box = ae.escalationBox("laptop")
	_ = ae.escalationAudit("feat", trustedAuditBar, "", AgentModel{CLI: claudeCLI, Model: "sonnet"})
	_, in2 := ae.claimAs(ae.box)
	wantModel(t, "audit resolves bare fable alias to observed 5-3", in2, "claude-fable-5-3", "sonnet")

	// Native Claude CLI aliases (opus/sonnet/haiku) remain bare rather than
	// rewriting to pinned version IDs.
	opusTarget := claudeCLI + "/opus"
	setEscalation(t, ae.s, ae.admin, JobEscalationSettingsInput{Enabled: &on, Target: &opusTarget})
	ae.s.observeModel(ae.ctx, "claude-opus-5-7", "job", inEscalationWindow)
	_ = ae.escalationAudit("feat2", trustedAuditBar, "", AgentModel{CLI: claudeCLI, Model: "sonnet"})
	_, in3 := ae.claimAs(ae.box)
	wantModel(t, "native opus alias stays bare", in3, "opus", "sonnet")
}

// claudeModelMatches matches bare Claude family aliases (including fable and
// future families beyond fanoutFamilies) against concrete usage_hours IDs
// without colliding across pinned versions.
func TestClaudeModelMatchesBareFamilyAliases(t *testing.T) {
	for _, tc := range []struct {
		usage, job string
		want       bool
	}{
		{"claude-fable-5-3", "fable", true},
		{"anthropic/claude-fable-5-3", "fable[1m]", true},
		{"claude-mythos-5-2", "mythos", true},
		{"claude-aurora-6-0", "aurora", true},
		{"anthropic/claude-aurora-6-0-20261224", "aurora", true},
		{"claude-opus-5-6", "claude-opus-5-5", false},
		{"claude-opus-5-5-20260501", "claude-opus-5-5", true},
		{"claude-sonnet-5-6", "aurora", false},
	} {
		if got := claudeModelMatches(tc.usage, tc.job); got != tc.want {
			t.Errorf("claudeModelMatches(%q, %q) = %v, want %v", tc.usage, tc.job, got, tc.want)
		}
	}
}

// The Admin form's quick fills name what an online Antigravity runner reports:
// not an offline runner's newer model (audit 5982.3), nor Claude Code's newest
// Sonnet (audit 5982.2).
func TestJobEscalationPresetsReadOnlineAntigravityRunners(t *testing.T) {
	e := newEnv(t)
	presets := func() map[string]string {
		t.Helper()
		got, err := e.s.GetJobEscalationSettings(e.ctx, e.admin)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, p := range got.Presets {
			out[p.Label] = p.Target
		}
		return out
	}
	register := func(name string, ids ...string) {
		t.Helper()
		yes := true
		var models []RunnerModel
		for _, id := range ids {
			models = append(models, RunnerModel{ID: id})
		}
		if _, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{Name: name, CLIs: []RunnerCLI{{Name: assessorCLI, SignedIn: &yes, Models: models}}}); err != nil {
			t.Fatal(err)
		}
	}
	e.s.observeModel(e.ctx, "claude-sonnet-9-9", "job", e.s.now())
	static := map[string]string{
		"Antigravity Neon":   auditModelName(antigravityAuditModel),
		"Antigravity Sonnet": auditModelName(antigravitySonnetAuditModel),
		"Claude Sonnet":      "claude/sonnet",
	}
	if got := presets(); !maps.Equal(got, static) {
		t.Fatalf("with no runner: presets = %v, want %v", got, static)
	}

	register("current", "gemini-4-neon-low", "claude-sonnet-5-6-medium")
	register("stale", "gemini-5-neon-high", "claude-sonnet-6-0-high")
	e.exec(`UPDATE runners SET online = 0 WHERE name = 'stale'`)
	want := map[string]string{
		"Antigravity Neon":   "antigravity/gemini-4-neon-high",
		"Antigravity Sonnet": "antigravity/claude-sonnet-5-6-high",
		"Claude Sonnet":      "claude/sonnet",
	}
	if got := presets(); !maps.Equal(got, want) {
		t.Fatalf("presets = %v, want %v", got, want)
	}
}
