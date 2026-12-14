package core

import (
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
