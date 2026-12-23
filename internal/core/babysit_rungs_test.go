package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// failTwice takes a babysit through round 1 (nothing pushed) and round 2
// (the strong rung, nothing pushed), so the next round is the assessor's.
func failTwice(be *bsEnv) (jobs []int64) {
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	jobs = be.jobs()
	be.finish(jobs[0], false)
	jobs = be.jobs()
	be.finish(jobs[1], false)
	return be.jobs()
}

// The strong rung stays on Claude Code at the babysit's model and the
// assessor runs on Antigravity with Gemini 4 Neon (WP-2394).
func TestBabysitRungModels(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.start(be.open())
	jobs := failTwice(be)
	b := be.babysit()
	if len(jobs) != 3 || !b.Rounds[1].Strong || b.Rounds[1].Model != babysitModel || !b.Rounds[2].Assessor || b.Rounds[2].Model != assessorModel {
		t.Fatalf("rounds %+v jobs %v", b.Rounds, jobs)
	}
	if in := be.jobInput(jobs[1]); in.CLI != "claude" || in.Model != babysitModel {
		t.Errorf("strong job = %s %s", in.CLI, in.Model)
	}
	in := be.jobInput(jobs[2])
	if in.CLI != "antigravity" || in.Model != "gemini-4-neon-high" || in.Effort != assessorEffort || !in.Push || in.Permission != AgentEditRun {
		t.Errorf("assessor job = %+v", in)
	}
}

// A model a person chose is kept on the strong rung.
func TestBabysitStrongKeepsChosenModel(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Model: "haiku"}); err != nil {
		t.Fatal(err)
	}
	jobs := failTwice(be)
	if len(jobs) != 3 {
		t.Fatalf("jobs %v", jobs)
	}
	for _, i := range []int{0, 1} {
		if in := be.jobInput(jobs[i]); in.CLI != "claude" || in.Model != "haiku" {
			t.Errorf("round %d job = %s %s, want claude haiku", i+1, in.CLI, in.Model)
		}
	}
	if !be.babysit().Rounds[1].Strong {
		t.Error("round 2 wasn't the strong rung")
	}
}

// With no Antigravity runner ready the assessor round waits, and says so,
// where a Claude Code runner alone would have taken it before.
func TestBabysitAssessorWaitsForAntigravity(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	be.online = true
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
	})
	be.start(be.open())
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	be.finish(be.jobs()[0], false)
	// Antigravity signs out before the assessor's round.
	no := false
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &no}}
	})
	be.finish(be.jobs()[1], false)
	be.step()
	b := be.babysit()
	if b.State != BabysitWatching || len(be.jobs()) != 2 || !strings.Contains(b.Wait, "Antigravity") || strings.Contains(b.Wait, "Claude") {
		t.Fatalf("state %s wait %q jobs %v", b.State, b.Wait, be.jobs())
	}
}

// An assessor round handed over because the owner has no Antigravity runner
// must not loop on recovery while only Claude Code is online; once an
// Antigravity runner comes online it recovers as an Antigravity assessor round.
func TestBabysitAssessorHandoverDoesNotLoopOnClaudeRunner(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	be.start(be.open())
	failTwice(be)
	b := be.babysit()
	if len(b.Rounds) != 3 || b.Rounds[2].To != "session" || b.Rounds[2].CLI != assessorCLI || !strings.Contains(b.Rounds[2].Why, "Antigravity") {
		t.Fatalf("after handover: rounds=%+v", b.Rounds)
	}
	// End the shipping session so subsequent steps enter dead-session recovery.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, be.clockNow().UnixMilli(), be.agent.Session); err != nil {
		t.Fatal(err)
	}
	// Next steps with no live session and only Claude online must stay in
	// needs_person mentioning Antigravity instead of looping recovery rounds.
	be.step()
	be.step()
	b = be.babysit()
	if b.State != BabysitNeedsPerson || len(b.Rounds) != 3 || len(be.jobs()) != 2 || !strings.Contains(b.Wait, "Antigravity") {
		t.Fatalf("stranded state=%s rounds=%d jobs=%d wait=%q", b.State, len(b.Rounds), len(be.jobs()), b.Wait)
	}
	// Once Antigravity comes online, the stranded round recovers as an assessor
	// round on Antigravity rather than falling back to Claude.
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
	})
	be.step()
	b = be.babysit()
	if b.State != BabysitWorking || len(be.jobs()) != 3 || len(b.Rounds) != 4 || !b.Rounds[3].Assessor || b.Rounds[3].CLI != assessorCLI {
		t.Fatalf("recovered state=%s rounds=%+v jobs=%v", b.State, b.Rounds, be.jobs())
	}
	if in := be.jobInput(be.jobs()[2]); in.CLI != assessorCLI || in.Model != assessorModel {
		t.Fatalf("recovered job = %s %s, want %s %s", in.CLI, in.Model, assessorCLI, assessorModel)
	}
}

// When raiseForLedger promotes a round to the assessor, dispatchRound waits
// for Antigravity if an Antigravity runner is signed out; if the assessor is
// already blocked for that item, it parks immediately instead of waiting.
func TestBabysitLedgerPromotedAssessorWaitsOrParks(t *testing.T) {
	be := newBabysitEnv(t)
	yes, no := true, false
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
	})
	pr := be.open()
	be.start(pr)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET max_repeats = 5 WHERE id = ?`, be.babysit().ID); err != nil {
		t.Fatal(err)
	}
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	// Round 1 (base) pushes a fix; check still fails on the new head -> Round 2 (strong) pushes another fix.
	be.ci("7777777aaaa", CheckFailed)
	be.finish(be.jobs()[0], true)
	be.push("8888888bbbb")
	be.sg.setChecks("8888888bbbb", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	if b := be.babysit(); len(b.Rounds) != 2 || !b.Rounds[1].Strong {
		t.Fatalf("expected strong round 2, got %+v", b.Rounds)
	}
	// Round 2 (strong) pushes a fix, then Antigravity signs out while Claude stays signed in.
	be.finish(be.jobs()[1], true)
	be.push("9999999cccc")
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &no}}
	})
	// With MaxRepeats=5, planRound picks rungBase (Claude passes roundRunnerWait),
	// and raiseForLedger inside dispatchRound promotes round 3 to rungAssessor.
	be.sg.setChecks("9999999cccc", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	b := be.babysit()
	if b.State != BabysitWatching || len(be.jobs()) != 2 || !strings.Contains(b.Wait, "Antigravity") || strings.Contains(b.Wait, "Claude") {
		t.Fatalf("promoted assessor should wait for Antigravity: state=%s wait=%q jobs=%v", b.State, b.Wait, be.jobs())
	}

	// When the assessor is blocked for the repeated item, a ledger-promoted
	// round parks immediately even while Antigravity is signed out.
	be2 := newBabysitEnv(t)
	be2.runner(be2.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &no}}
	})
	pr2 := be2.open()
	be2.push("9999999cccc")
	be2.sg.setChecks("9999999cccc", CommitCheck{Name: "ci / test", State: CheckFailed})
	be2.sg.sm.Lock()
	be2.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be2.sg.sm.Unlock()
	be2.poll()
	be2.start(pr2)
	pr2 = be2.pr(pr2.Number)
	b2 := be2.babysit()
	b2.Round = 2
	b2.RoundSHA = "8888888bbbb"
	b2.Rounds = []BabysitRound{
		{N: 1, SHA: "7777777aaaa", Pushed: false, Assessor: true, Model: assessorModel, CLI: assessorCLI, Checks: []string{"ci / test"}},
		{N: 2, SHA: "8888888bbbb", Pushed: true, PushSHA: "9999999cccc", Strong: true, Checks: []string{"ci / test"}},
	}
	round := BabysitRound{N: 3, SHA: pr2.HeadSHA, Checks: []string{"ci / test"}}
	plan := roundPlan{rung: rungBase}
	d := be2.s.dispatchRound(be2.ctx, b2, pr2, &round, &plan, nil)
	if d.park == "" || d.wait != "" {
		t.Fatalf("blocked ledger-promoted assessor should park immediately, got %+v", d)
	}
}

// verifyHeld for an assessor round (Gemini via Antigravity) excludes Gemini
// from the verifier family and accepts a Claude verifier answer (WP-2394).
func TestHeldEditAssessorExcludesGemini(t *testing.T) {
	for served, want := range map[string]string{
		"google/gemini-4-neon-high":   heldUnchecked,
		"anthropic/claude-sonnet-5-5": heldAllow,
	} {
		g := &fakeGateway{answer: heldSays(heldAllow, false, true, true, "fine"), served: served}
		e, _ := floorEnv(t, g)
		pr := &PullRequest{ID: 9, Repo: "acme/app", Number: 9}
		v := e.s.verifyHeld(e.ctx, pr, &BabysitRound{N: 3, Assessor: true, Model: assessorModel, CLI: assessorCLI}, &HeldEdit{Files: []string{".forgejo/workflows/ci.yml"}, Patch: heldCIPatch}, true)
		if v.decision != want {
			t.Errorf("served by %s: %+v, want %s", served, v, want)
		}
		g.mu.Lock()
		if len(g.bodies) == 0 {
			t.Errorf("served by %s: no gateway request sent", served)
		}
		for i, body := range g.bodies {
			if fmt.Sprint(body["exclude"]) != "[*gemini* *antigravity* *google*]" {
				t.Errorf("served by %s request %d: exclude = %v, want [*gemini* *antigravity* *google*]", served, i, body["exclude"])
			}
		}
		g.mu.Unlock()
	}
}

// verifyHeld rejects a held edit when the review chain has only models of its
// maker's family, naming the family (4755.16, 4755.21, 4754.20).
func TestHeldEditEmptyChain(t *testing.T) {
	for _, c := range []struct {
		family, model, fallbacks string
		round                    BabysitRound
	}{
		{"Gemini", "google/gemini-4-neon-high", `[{"model":"antigravity/neon"}]`, BabysitRound{N: 3, Assessor: true, Model: assessorModel, CLI: assessorCLI}},
		{"Claude", "anthropic/claude-sonnet-5-5", `[{"model":"claude-opus-5-5"}]`, BabysitRound{N: 1, CLI: claudeCLI}},
	} {
		g := &fakeGateway{answer: heldSays(heldAllow, false, true, true, "fine"), served: c.model}
		e, _ := floorEnv(t, g)
		if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE ai_tasks SET model = ?, fallbacks = ? WHERE task = 'review'`, c.model, c.fallbacks); err != nil {
			t.Fatal(err)
		}
		pr := &PullRequest{ID: 9, Repo: "acme/app", Number: 9}
		v := e.s.verifyHeld(e.ctx, pr, &c.round, &HeldEdit{Files: []string{".forgejo/workflows/ci.yml"}, Patch: heldCIPatch}, true)
		g.mu.Lock()
		sent := len(g.bodies)
		g.mu.Unlock()
		if v.decision != heldReject || !strings.Contains(v.why, c.family) || sent != 0 {
			t.Errorf("chain of only %s = %+v (sent %d), want a reject naming it with no gateway request", c.family, v, sent)
		}
	}
}

// A legacy pre-WP-2394 assessor round (Assessor:true, Model:"opus", CLI:"")
// was made by Claude, so verifyHeld must exclude Claude rather than Gemini
// (c10444, 4754.8).
func TestHeldEditLegacyOpusAssessorExcludesClaude(t *testing.T) {
	g := &fakeGateway{answer: heldSays(heldAllow, false, true, true, "fine"), served: "anthropic/claude-sonnet-5-5"}
	e, _ := floorEnv(t, g)
	pr := &PullRequest{ID: 9, Repo: "acme/app", Number: 9}
	v := e.s.verifyHeld(e.ctx, pr, &BabysitRound{N: 3, Assessor: true, Model: "opus"}, &HeldEdit{Files: []string{".forgejo/workflows/ci.yml"}, Patch: heldCIPatch}, true)
	if v.decision != heldUnchecked {
		t.Fatalf("legacy opus assessor verified by Claude = %+v, want heldUnchecked", v)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, body := range g.bodies {
		if fmt.Sprint(body["exclude"]) != "[*claude* *anthropic*]" {
			t.Errorf("request %d: exclude = %v, want [*claude* *anthropic*]", i, body["exclude"])
		}
	}
}

// When no project owner has an Antigravity runner yet, maybeRecoverBabysitOwner
// for an assessor round leaves the 0-runner owner unpinned rather than pinning
// the babysit to a Claude-only owner (c10446), and offline wait text names
// Antigravity (c10448).
func TestBabysitOwnerFallbackDoesNotPinAssessorToClaudeOnly(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	claudeOnly := be.user("claude-only", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, claudeOnly.User.Username, "owner"); err != nil {
		t.Fatal(err)
	}
	be.runner(claudeOnly, "box-c", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	pr := be.open()
	be.start(pr)
	b := be.babysit()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET owner_id = ? WHERE id = ?`, be.admin.User.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	b = be.babysit()
	if be.s.maybeRecoverBabysitOwner(be.ctx, b, pr, assessorCLI) {
		t.Fatalf("should not pin assessor round to Claude-only owner, got owner=%d", b.ownerID)
	}
	if b.ownerID != be.admin.User.ID {
		t.Fatalf("owner changed to %d, want %d", b.ownerID, be.admin.User.ID)
	}
	// Offline wait text must name Antigravity when all runners are offline (c10448).
	if got := runnerWaitText(assessorCLI, "robin", []*Runner{{Online: false, CLIs: []RunnerCLI{{Name: assessorCLI}}}}); !strings.Contains(got, "Antigravity") {
		t.Errorf("offline assessor wait text = %q, want Antigravity named", got)
	}
}

// Pre-WP-2394 stored rounds with Model=="opus" and Strong==false must still be
// recognized as strong rounds across planRound, strongerTried, raiseForLedger,
// and parkStats (4755.1, 4755.26).
func TestBabysitLegacyOpusStrongRound(t *testing.T) {
	b := &Babysit{
		Round:      2,
		MaxRounds:  15,
		MaxRepeats: 5,
		Model:      babysitModel,
		Rounds: []BabysitRound{
			{N: 1, SHA: "7777777aaaa", To: "runner", Pushed: false, Checks: []string{"ci / test"}},
			{N: 2, SHA: "7777777aaaa", To: "runner", Pushed: true, Model: "opus", Checks: []string{"ci / test"}},
		},
	}
	if !strongerTried(b, "ci / test") {
		t.Error("strongerTried missed legacy Model==opus strong round")
	}
	if plan := planRound(b, "7777777aaaa", true, "ci / test", 2, "failing ci / test"); plan.rung != rungAssessor {
		t.Errorf("stuck after legacy opus strong round: rung=%v, want rungAssessor", plan.rung)
	}
	round := &BabysitRound{N: 3, Ledger: []LedgerEntry{{ID: "ci / test", Class: RoundRepeat, Round: 2}}}
	if plan := raiseForLedger(b, roundPlan{rung: rungBase}, round); plan.rung != rungAssessor {
		t.Errorf("raiseForLedger after legacy opus strong round: rung=%v, want rungAssessor", plan.rung)
	}
	strong, assessor, _, _ := parkStats(b.Rounds)
	if strong != 1 || assessor != 0 {
		t.Errorf("parkStats legacy opus round: strong=%d assessor=%d, want 1, 0", strong, assessor)
	}
}

// If runner_jobs.cli is empty or unreadable in uncountLimitedRound, a Claude
// round still uses the owner's Claude quota reset instead of falling back to
// the 30-minute unknown retry (4755.4).
func TestBabysitUncountLimitedRoundFallbackCLI(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	b := be.babysit()
	jobID := b.JobID
	if jobID == 0 {
		t.Fatal("expected round 1 job")
	}
	week := be.clockNow().Add(24 * time.Hour).Truncate(time.Millisecond)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Clear runner_jobs.cli to simulate missing/unreadable CLI.
	if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET cli = '' WHERE id = ?`, jobID); err != nil {
		t.Fatal(err)
	}
	be.failWith(jobID, "claude reported an error: You've hit your usage limit")
	b = be.babysit()
	if b.limits[claudeCLI].Until != week.UnixMilli() || b.limits[claudeCLI].Tries != 0 {
		t.Fatalf("fallback CLI failed to read Claude quota reset: until=%v (want %v) tries=%d", msTime(b.limits[claudeCLI].Until), week, b.limits[claudeCLI].Tries)
	}
}

// Usage limits are scoped per CLI: an Antigravity limit does not read Claude
// quota, does not end on a Claude quota reset, and does not hold Claude rounds;
// a Claude limit does not hold an Antigravity assessor round (4755.7, 4755.8,
// 4755.10, 4755.13).
func TestBabysitLimitPerCLIIsolation(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	now := be.clockNow()
	week := now.Add(30 * time.Hour).Truncate(time.Millisecond)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, now.UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// The full quota would hold the Claude rounds before the assessor's
	// (WP-2460): the owner has quota limits off.
	off := now.Add(24 * time.Hour)
	if _, err := be.s.SetAutopilot(be.ctx, be.admin, "", AutopilotSettingInput{QuotaOffUntil: &off}); err != nil {
		t.Fatal(err)
	}
	// 4755.13: limitLifts with claude=false must ignore full Claude quota windows.
	if got, known := be.s.limitLifts(be.ctx, be.admin.User.ID, "usage limit", false); known || !got.Equal(now.Add(limitRetry)) {
		t.Fatalf("limitLifts(claude=false) = (%v, %v), want (%v, false)", got, known, now.Add(limitRetry))
	}

	// Drive to assessor round (Antigravity) and hit a limit without reset text.
	b := be.toAssessor()
	limitNow := be.clockNow()
	be.failWith(b.JobID, "antigravity reported an error: You've hit your usage limit")
	b = be.babysit()
	wantRetry := limitNow.Add(limitRetry).UnixMilli()
	if b.limits[assessorCLI].Until != wantRetry {
		t.Fatalf("antigravity limit until=%v, want %v (not Claude weekly %v)", msTime(b.limits[assessorCLI].Until), msTime(wantRetry), week)
	}
	// 4755.7: Antigravity limit must NOT hold a Claude round.
	if wait := be.s.roundRunnerWait(be.ctx, b, pr, "claude"); wait != "" {
		t.Errorf("antigravity limit held claude round: %q", wait)
	}
	// 4755.8: Claude quota reset (100% -> 2% knot transition matching wantRetry)
	// must NOT clear an Antigravity limit wait.
	be.setClock(be.clockNow().Add(time.Minute))
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), wantRetry); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(time.Minute))
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 2, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), wantRetry); err != nil {
		t.Fatal(err)
	}
	if wait := be.s.roundRunnerWait(be.ctx, b, pr, assessorCLI); wait == "" {
		t.Errorf("Claude quota reset cleared Antigravity limit wait")
	}

	// 4755.10: Conversely, a Claude limit must NOT hold an Antigravity assessor round.
	be2 := newBabysitEnv(t)
	be2.runnerOnline()
	pr2 := be2.open()
	be2.start(pr2)
	be2.sg.sm.Lock()
	be2.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be2.sg.sm.Unlock()
	be2.ci("7777777aaaa", CheckFailed)
	b2 := be2.babysit()
	be2.failWith(b2.JobID, "claude reported an error: You've hit your weekly limit · resets 5pm (UTC)")
	b2 = be2.babysit()
	if wait := be2.s.roundRunnerWait(be2.ctx, b2, pr2, "claude"); wait == "" {
		t.Fatalf("expected Claude limit to hold Claude round")
	}
	if wait := be2.s.roundRunnerWait(be2.ctx, b2, pr2, assessorCLI); wait != "" {
		t.Errorf("Claude limit held Antigravity assessor round: %q", wait)
	}
}

// One CLI's usage limit outlives whatever a round on the other comes to: a
// fault, a limit of its own, or a round that counts (4772.1).
func TestBabysitLimitOutlivesOtherCLIsRound(t *testing.T) {
	ends := map[string]string{
		"fault": "antigravity isn't signed in on this machine",
		"limit": "agent reported an error: You've hit your usage limit",
		"done":  "",
	}
	for name, msg := range ends {
		for held, ran := range map[string]string{claudeCLI: assessorCLI, assessorCLI: claudeCLI} {
			t.Run(held+" limited, "+ran+" "+name, func(t *testing.T) {
				be := newBabysitEnv(t)
				be.runnerOnline()
				pr := be.open()
				be.start(pr)
				if ran == assessorCLI {
					be.toAssessor()
				} else {
					be.failedCheck()
				}
				b := be.babysit()
				if in := be.jobInput(b.JobID); in.CLI != ran {
					t.Fatalf("the running round is on %s, want %s", in.CLI, ran)
				}
				until := be.clockNow().Add(72 * time.Hour)
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET cli_limits = json_object(?, json_object('until', ?, 'at', ?, 'tries', 2)) WHERE id = ?`,
					held, until.UnixMilli(), be.clockNow().UnixMilli(), b.ID); err != nil {
					t.Fatal(err)
				}
				if msg == "" {
					be.finish(b.JobID, false)
				} else {
					be.failWith(b.JobID, msg)
				}
				// Past the fault's wait and the other CLI's own retry.
				be.setClock(be.clockNow().Add(2 * limitRetry))
				be.runnerOnline()
				b = be.babysit()
				if wait := be.s.roundRunnerWait(be.ctx, b, pr, held); !strings.Contains(wait, cliLabel(held)+" usage limit") {
					t.Errorf("the %s limit was forgotten: wait %q", held, wait)
				}
				if wait := be.s.roundRunnerWait(be.ctx, b, pr, ran); wait != "" {
					t.Errorf("a round on %s waits: %q", ran, wait)
				}
				if l := b.limits[held]; l.Until != until.UnixMilli() || l.Tries != 2 {
					t.Errorf("the %s limit = %+v", held, l)
				}
			})
		}
	}
}

// A round the ledger raises to the assessor was let through by Claude Code's
// wait: it waits out Antigravity's own limit, and once it has waited the
// grace for a signed-out Antigravity runner it is handed over (4754.18).
func TestBabysitLedgerPromotedAssessorLimitAndGrace(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.push("9999999cccc")
	be.sg.setChecks("9999999cccc", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.poll()
	be.start(pr)
	pr = be.pr(pr.Number)
	dispatch := func(change func(b *Babysit)) dispatched {
		b := be.babysit()
		b.Round, b.RoundSHA, b.JobID = 2, "8888888bbbb", 0
		b.Rounds = []BabysitRound{
			{N: 1, SHA: "7777777aaaa", Pushed: true, PushSHA: "8888888bbbb", Checks: []string{"ci / test"}},
			{N: 2, SHA: "8888888bbbb", Pushed: true, PushSHA: "9999999cccc", Strong: true, Checks: []string{"ci / test"}},
		}
		change(b)
		round := BabysitRound{N: 3, SHA: pr.HeadSHA, Checks: []string{"ci / test"}}
		plan := roundPlan{rung: rungBase}
		return be.s.dispatchRound(be.ctx, b, pr, &round, &plan, nil)
	}
	d := dispatch(func(b *Babysit) {
		b.limits[assessorCLI] = cliLimit{Until: be.clockNow().Add(time.Hour).UnixMilli()}
	})
	if d.job != 0 || d.recoverable || !strings.Contains(d.wait, "Antigravity usage limit") {
		t.Fatalf("dispatched into Antigravity's limit: %+v", d)
	}
	yes, no := true, false
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &no}}
	})
	d = dispatch(func(b *Babysit) {
		b.State, b.Wait, b.WaitSince = BabysitWatching, runnerWaitPrefix+"robin", be.clockNow().Add(-babysitRunnerGrace)
	})
	if d.job != 0 || d.wait != "" || !d.recoverable || d.cli != assessorCLI || !strings.Contains(d.why, "Antigravity") {
		t.Fatalf("after the grace: %+v, want a recoverable handover for %s", d, assessorCLI)
	}
}

// A check the assessor's round already dealt with isn't sent back to the
// strong rung (4754.17).
func TestBabysitRepeatAfterAssessorSkipsStrong(t *testing.T) {
	rounds := func(assessor bool) *Babysit {
		return &Babysit{Round: 2, MaxRounds: 15, MaxRepeats: 5, Model: babysitModel, Rounds: []BabysitRound{
			{N: 1, SHA: "7777777aaaa", To: "runner", Pushed: true, Checks: []string{"ci / test"}},
			{N: 2, SHA: "8888888bbbb", To: "runner", Pushed: true, Assessor: assessor, Checks: []string{"ci / test"}},
		}}
	}
	for assessor, want := range map[bool]rung{false: rungStrong, true: rungBase} {
		if plan := planRound(rounds(assessor), "9999999cccc", false, "ci / test", 2, "failing ci / test"); plan.rung != want {
			t.Errorf("assessor %v: rung %v, want %v", assessor, plan.rung, want)
		}
	}
}

// When a 0-runner babysit recovers its owner for an assessor round, fallback
// selects a project owner with an Antigravity runner rather than a Claude-only
// owner (4755.5).
func TestBabysitOwnerFallbackPicksAntigravityForAssessor(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	claudeOnly := be.user("claude-only", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, claudeOnly.User.Username, "owner"); err != nil {
		t.Fatal(err)
	}
	agyOwner := be.user("agy-owner", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, agyOwner.User.Username, "owner"); err != nil {
		t.Fatal(err)
	}
	be.runner(claudeOnly, "box-c", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	be.runner(agyOwner, "box-a", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
	})
	pr := be.open()
	be.start(pr)
	// Put the babysit on round 2 (strong already tried on head) owned by 0-runner be.admin,
	// so the next step plans rungAssessor and runs maybeRecoverBabysitOwner before dispatch.
	b := be.babysit()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET owner_id = ?, round = 2, round_sha = '7777777aaaa', rounds = '[{"n":1,"sha":"7777777aaaa","to":"runner","checks":["ci / test"]},{"n":2,"sha":"7777777aaaa","to":"runner","strong":true,"checks":["ci / test"]}]' WHERE id = ?`, be.admin.User.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	b = be.babysit()
	if b.ownerID != agyOwner.User.ID || b.State != BabysitWorking || len(be.jobs()) != 1 {
		t.Fatalf("recovered owner=%d (%s) state=%s jobs=%d, want agy-owner %d working with 1 job", b.ownerID, b.Owner.Username, b.State, len(be.jobs()), agyOwner.User.ID)
	}
	if in := be.jobInput(be.jobs()[0]); in.CLI != assessorCLI {
		t.Fatalf("job cli = %q, want %q", in.CLI, assessorCLI)
	}
}

// Early dispatchRound returns on an assessor round (such as a transient gate
// error or ledger-promoted handover with no Antigravity runner) must record
// assessorCLI so recovery checks Antigravity (4755.6, 4755.15).
func TestBabysitAssessorEarlyAndLedgerHandoverCLI(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
	})
	pr := be.open()
	be.push("9999999cccc")
	be.sg.setChecks("9999999cccc", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.poll()
	be.start(pr)
	pr = be.pr(pr.Number)
	b := be.babysit()
	b.Round = 2
	b.RoundSHA = "8888888bbbb"
	b.Rounds = []BabysitRound{
		{N: 1, SHA: "7777777aaaa", Pushed: true, PushSHA: "8888888bbbb", Checks: []string{"ci / test"}},
		{N: 2, SHA: "8888888bbbb", Pushed: true, PushSHA: "9999999cccc", Strong: true, Checks: []string{"ci / test"}},
	}
	// 4755.15: ledger promotes to assessor when owner has only Claude -> recoverable handover with assessorCLI.
	round := BabysitRound{N: 3, SHA: pr.HeadSHA, Checks: []string{"ci / test"}}
	plan := roundPlan{rung: rungBase}
	d := be.s.dispatchRound(be.ctx, b, pr, &round, &plan, nil)
	if !d.recoverable || d.cli != assessorCLI || d.wait != "" || d.job != 0 {
		t.Fatalf("ledger-promoted assessor handover = %+v, want recoverable with cli=%q", d, assessorCLI)
	}
	// 4755.6: early gate return on assessor plan also preserves assessorCLI.
	prFork := *pr
	prFork.Outside = true
	round2 := BabysitRound{N: 3, SHA: pr.HeadSHA}
	plan2 := roundPlan{rung: rungAssessor, why: "stuck"}
	d2 := be.s.dispatchRound(be.ctx, b, &prFork, &round2, &plan2, nil)
	if d2.cli != assessorCLI {
		t.Fatalf("early gate return on assessor plan: cli=%q, want %q", d2.cli, assessorCLI)
	}
}

// strongFixBack brings a babysit to a new head where the check its strong
// round 2 pushed a fix for fails again, so the ladder plans a base round and
// the ledger raises it to the assessor. held runs before Waypoint reads that
// head's checks.
func strongFixBack(t *testing.T, be *bsEnv, held func(b *Babysit)) *Babysit {
	t.Helper()
	be.runnerOnline()
	be.start(be.open())
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET max_repeats = 5 WHERE id = ?`, be.babysit().ID); err != nil {
		t.Fatal(err)
	}
	be.ci("7777777aaaa", CheckFailed)
	be.finish(be.jobs()[0], true)
	be.push("8888888bbbb")
	be.sg.setChecks("8888888bbbb", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	b := be.babysit()
	if len(b.Rounds) != 2 || !b.Rounds[1].Strong || b.JobID == 0 {
		t.Fatalf("no strong round 2: %+v", b.Rounds)
	}
	be.finish(b.JobID, true)
	be.push("9999999cccc")
	be.runnerOnline() // its heartbeat, at the clock the rounds moved on
	held(be.babysit())
	be.sg.setChecks("9999999cccc", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	return be.babysit()
}

// A round the ledger sends to the assessor doesn't wait for Claude Code
// first, whatever keeps Claude Code from it: its usage limit, a quota hold
// (WP-2460), a runner signed out of it, or an owner with no runner, whose replacement is then picked for
// Antigravity (4800.1).
func TestBabysitLedgerAssessorDoesNotWaitForClaude(t *testing.T) {
	yes, no := true, false
	for name, held := range map[string]func(t *testing.T, be *bsEnv, b *Babysit) (owner int64){
		"claude limited": func(t *testing.T, be *bsEnv, b *Babysit) int64 {
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET cli_limits = json_object('claude', json_object('until', ?, 'at', ?)) WHERE id = ?`,
				be.clockNow().Add(72*time.Hour).UnixMilli(), be.clockNow().UnixMilli(), b.ID); err != nil {
				t.Fatal(err)
			}
			return be.admin.User.ID
		},
		"claude quota over pace": func(t *testing.T, be *bsEnv, _ *Babysit) int64 {
			seedClaudeOverPace(t, be.s, be.admin.User.ID, be.clockNow())
			return be.admin.User.ID
		},
		"claude under a guard hold": func(t *testing.T, be *bsEnv, _ *Babysit) int64 {
			now := be.clockNow()
			seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(72*time.Hour), "burst hold")
			return be.admin.User.ID
		},
		"claude signed out": func(_ *testing.T, be *bsEnv, _ *Babysit) int64 {
			be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &no}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
			})
			return be.admin.User.ID
		},
		"owner without runners": func(t *testing.T, be *bsEnv, b *Babysit) int64 {
			gone, claudeOnly, agy := be.user("gone", false), be.user("claude-only", false), be.user("agy-owner", false)
			if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM runners`); err != nil {
				t.Fatal(err)
			}
			for _, u := range []*Actor{claudeOnly, agy} {
				if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, u.User.Username, "owner"); err != nil {
					t.Fatal(err)
				}
			}
			be.runner(claudeOnly, "box-c", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			})
			be.runner(agy, "box-a", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "antigravity", Version: "1.0", SignedIn: &yes}}
			})
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET owner_id = ? WHERE id = ?`, gone.User.ID, b.ID); err != nil {
				t.Fatal(err)
			}
			return agy.User.ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			be := newBabysitEnv(t)
			var owner int64
			b := strongFixBack(t, be, func(b *Babysit) { owner = held(t, be, b) })
			if b.State != BabysitWorking || len(b.Rounds) != 3 || !b.Rounds[2].Assessor || b.ownerID != owner {
				t.Fatalf("state %s wait %q owner %d (want %d) rounds %+v", b.State, b.Wait, b.ownerID, owner, b.Rounds)
			}
			if in := be.jobInput(b.JobID); in.CLI != assessorCLI || in.Model != assessorModel {
				t.Errorf("job = %s %s, want the assessor's", in.CLI, in.Model)
			}
		})
	}
}

// raiseWhileHeld reads the ledger of a held round only: it parks one whose
// ledger says the assessor's fix didn't hold even while Antigravity is
// limited, leaves a round that can go now or that a fault holds to the
// dispatch, and doesn't classify the same held work again each sweep, whether
// the ledger leaves the round or raises it (4800.1, 4816.1).
func TestRaiseWhileHeld(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.push("9999999cccc")
	be.sg.setChecks("9999999cccc", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.poll()
	be.start(pr)
	pr = be.pr(pr.Number)
	held := func(fixer BabysitRound, limited ...string) (*Babysit, *BabysitRound) {
		fixer.N, fixer.SHA, fixer.PushSHA = 1, "8888888bbbb", "9999999cccc"
		b := be.babysit()
		b.Round, b.RoundSHA, b.JobID, b.Rounds = 1, fixer.SHA, 0, []BabysitRound{fixer}
		b.limits = map[string]cliLimit{}
		for _, cli := range limited {
			b.limits[cli] = cliLimit{Until: be.clockNow().Add(72 * time.Hour).UnixMilli()}
		}
		return b, &BabysitRound{N: 2, SHA: pr.HeadSHA, At: be.clockNow(), Checks: []string{"ci / test"}}
	}
	try := func(planned rung, fixer BabysitRound, limited ...string) (rung, bool) {
		b, round := held(fixer, limited...)
		return be.s.raiseWhileHeld(be.ctx, b, pr, round, roundPlan{rung: planned}).rung, round.Ledger != nil
	}
	check := []string{"ci / test"}
	strong := BabysitRound{Pushed: true, Strong: true, Checks: check}
	assessor := BabysitRound{Pushed: true, Assessor: true, Checks: check}
	for _, c := range []struct {
		name    string
		planned rung
		fixer   BabysitRound
		limited string
		want    rung
		read    bool
	}{
		{"strong fix back, claude limited", rungBase, strong, claudeCLI, rungAssessor, true},
		{"strong fix back, claude free", rungBase, strong, assessorCLI, rungBase, false},
		{"assessor fix back, claude limited", rungBase, assessor, claudeCLI, rungPark, true},
		{"assessor fix back, antigravity limited", rungAssessor, assessor, assessorCLI, rungPark, true},
		{"base fix back, claude limited", rungBase, BabysitRound{Pushed: true, Checks: check}, claudeCLI, rungBase, false},
	} {
		be.s.heldLooked.Clear()
		if got, read := try(c.planned, c.fixer, c.limited); got != c.want || read != c.read {
			t.Errorf("%s: rung %v, ledger read %v; want %v, %v", c.name, got, read, c.want, c.read)
		}
	}
	// A strong round that fixed something else leaves the round on Claude
	// Code, and one whose own fix came back raises it to an assessor that
	// Antigravity's limit holds: either ledger is read again only after
	// heldLookFor.
	other := BabysitRound{Pushed: true, Strong: true, Checks: []string{"ci / lint"}}
	for _, c := range []struct {
		fixer BabysitRound
		want  rung
	}{{other, rungBase}, {strong, rungAssessor}} {
		be.s.heldLooked.Clear()
		for i, want := range []bool{true, false, true} {
			if i == 2 {
				be.setClock(be.clockNow().Add(heldLookFor))
				be.runnerOnline()
			}
			if got, read := try(rungBase, c.fixer, claudeCLI, assessorCLI); got != c.want || read != want {
				t.Errorf("to rung %v, look %d: rung %v, ledger read %v, want %v", c.want, i+1, got, read, want)
			}
		}
	}
	// With Claude Code free it is dispatchRound that reads the ledger and
	// waits for Antigravity; the next sweep doesn't read it again.
	be.s.heldLooked.Clear()
	b, round := held(strong, assessorCLI)
	if d := be.s.dispatchRound(be.ctx, b, pr, round, &roundPlan{rung: rungBase}, nil); d.job != 0 || !strings.Contains(d.wait, "Antigravity usage limit") {
		t.Fatalf("dispatched into Antigravity's limit: %+v", d)
	}
	if got, read := try(rungBase, strong, assessorCLI); got != rungAssessor || read {
		t.Errorf("after a dispatch that waits: rung %v, ledger read %v", got, read)
	}
	// A fault holds every CLI's rounds.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET fault_until = ?, fault_tries = 1, fault_text = 'clone failed' WHERE id = ?`,
		be.clockNow().Add(time.Hour).UnixMilli(), be.babysit().ID); err != nil {
		t.Fatal(err)
	}
	if got, read := try(rungBase, strong, claudeCLI); got != rungBase || read {
		t.Errorf("held by a fault: rung %v, ledger read %v", got, read)
	}
}
