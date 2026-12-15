package core

import (
	"fmt"
	"strings"
	"testing"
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
	if b.State != BabysitNeedsPerson || len(b.Rounds) != 3 || len(be.jobs()) != 2 || !strings.Contains(b.Wait, "no live session") || !strings.Contains(b.Wait, "Antigravity") {
		t.Fatalf("stranded state=%s rounds=%d jobs=%d wait=%q", b.State, len(b.Rounds), len(be.jobs()), b.Wait)
	}
	// Once Antigravity comes online, the stranded round recovers as an assessor
	// round on Antigravity rather than falling back to Claude.
	be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}, {Name: "antigravity", Version: "1.0", SignedIn: &yes}}
	})
	be.step()
	b = be.babysit()
	if b.State != BabysitWorking || len(be.jobs()) != 3 || !b.Rounds[3].Assessor || b.Rounds[3].CLI != assessorCLI {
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
			if fmt.Sprint(body["exclude"]) != "[*gemini* *google*]" {
				t.Errorf("served by %s request %d: exclude = %v, want [*gemini* *google*]", served, i, body["exclude"])
			}
		}
		g.mu.Unlock()
	}
}
