package core

import (
	"strings"
	"testing"
	"time"
)

// prCount is how many pull requests the forge was asked to open.
func prsOpened(g *shipForge) int { return len(g.created) }

// A round before its pull request, in a session that always reads as
// working (a person's prompt that never ends), has a deadline: Waypoint fails
// the round and routes through recovery or escalation without opening an
// unarmed pull request (WP-1370, WP-2622).
func TestRoundBeforePRHasADeadlineWhileSessionWorks(t *testing.T) {
	a, g, _ := heldEnv(t)
	a.stopWith("Waiting for the review.")
	a.prompt(HarnessPromptMarks[0] + " a task finished")
	answered := 0
	for range int(heldScreenWait/(5*time.Minute)) + 3 {
		a.tickAll(5 * time.Minute)
		for ; answered < len(a.jobs); answered++ {
			a.jobDone(answered+1, AutopilotJobResult{Outcome: "held", Reason: WaitScreen, Detail: "the session is working"})
		}
		a.s.Wait()
	}
	a.s.Wait()
	if prsOpened(g) != 0 {
		t.Fatalf("after the deadline opened %d unarmed pull requests, want 0; step %+v", prsOpened(g), a.step())
	}
	id := a.heldRound()
	if r := a.round(id); r.state != RoundFailed || !strings.Contains(a.roundReason(id), "hours") {
		t.Errorf("round = %s: %q", r.state, a.roundReason(id))
	}
	bp := roundBeforePR(a.ctx, a.s.db.R, id)
	if bp == nil || (bp.RecoveryAttempts == 0 && bp.ShipStop == "") {
		t.Fatalf("expected recovery or escalation after deadline, got before_pr=%+v", bp)
	}
	if bp.ShipStop != "" {
		if n := a.lastNotice(); !strings.Contains(n, "review") {
			t.Errorf("notice doesn't say what was not reviewed: %s", n)
		}
	}
}

// The same with a person's prompt never ending after the Stop's own wait:
// past heldScreenWait with 2 undecided findings, Waypoint dispatches the
// bounded pre-PR fixer instead of opening an unarmed pull request (WP-2622).
func TestRoundBeforePRDeadlineWithFindings(t *testing.T) {
	a, box, g, _ := shippedWithBox(t)
	a.stopWith("Waiting for the review.")
	round := a.heldRound()
	a.tickAll(61 * time.Second)
	a.endAudit(box, "done", "Off by one", "Missing test")
	a.prompt("one more thing")
	a.tickAll(heldScreenWait + 10*time.Minute)
	a.s.Wait()
	a.s.sweepRounds(a.ctx)
	a.s.Wait()
	if prsOpened(g) != 0 {
		t.Fatalf("opened %d unarmed pull requests, want 0; step %+v round %s", prsOpened(g), a.step(), a.roundReason(round))
	}
	bp := roundBeforePR(a.ctx, a.s.db.R, round)
	if bp == nil || (bp.FixJobID == 0 && bp.ShipStop == "") {
		t.Fatalf("expected pre-PR fixer dispatch or escalation, got before_pr=%+v", bp)
	}
	ra, au := a.roundAuditRow(round)
	if au == nil || ra.id == 0 {
		t.Fatalf("round audit = %+v %+v", ra, au)
	}
}

// After the pull request, a round with no runner online ends too.
func TestRoundAfterPRNoRunnerEnds(t *testing.T) {
	a, box := auditAPEnv(t)
	round, _, _ := handoffStart(t, a)
	a.endAudit(box, "done")
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	a.tickAll(heldNoRunnerWait + 2*time.Minute)
	if r := a.round(round); r.state != RoundFailed || !strings.Contains(a.roundReason(round), "no runner") {
		t.Fatalf("round = %s: %q; step %+v", r.state, a.roundReason(round), a.step())
	}
}

// A runner that reports the screen held, again and again, ends a round after the
// pull request, too.
func TestRoundAfterPRHeldScreenEnds(t *testing.T) {
	a, box := auditAPEnv(t)
	round, _, _ := handoffStart(t, a)
	a.endAudit(box, "done", "Off by one")
	a.tickAll(time.Minute)
	if len(a.jobs) == 0 {
		t.Fatalf("no review job: %+v", a.step())
	}
	a.s.Wait()
	a.setClock(a.clockNow().Add(heldScreenWait + time.Minute))
	if r := a.round(round); r.state == RoundFailed {
		t.Fatalf("the round ended before the runner answered: %q", a.roundReason(round))
	}
	a.jobDone(len(a.jobs), AutopilotJobResult{Outcome: "held", Reason: WaitScreen, Detail: "a dialog is open"})
	a.s.Wait()
	if r := a.round(round); r.state != RoundFailed {
		t.Fatalf("round = %s: %q", r.state, a.roundReason(round))
	}
}
