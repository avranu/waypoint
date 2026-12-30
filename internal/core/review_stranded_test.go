package core

import (
	"testing"
	"time"
)

// strandedEnv is a task shipped and held for its review, then left with no
// autopilot step and its run ended, as a session's end or a person's /clear
// leaves it.
func strandedEnv(t *testing.T) (*apEnv, *shipForge, int64) {
	t.Helper()
	a, g, _ := heldEnv(t)
	a.stopWith("Waiting for the review.")
	id := a.heldRound()
	if _, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE ended_at IS NULL`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	return a, g, id
}

func (a *apEnv) opened(g *shipForge) int {
	created, _, _, _ := g.snapshot()
	return len(created)
}

// WP-2622 / WP-ADR176: stranded pre-PR review rounds NEVER open unarmed
// fallback pull requests; they dispatch bounded recovery audits (or escalate
// when recovery cannot start) while keeping the branch pushed.
func TestStrandedRoundRecoversOrEscalatesNeverOpensUnarmedPR(t *testing.T) {
	for _, state := range []string{RoundPending, RoundSkipped, RoundFailed, RoundInterrupted} {
		t.Run(state, func(t *testing.T) {
			a, g, id := strandedEnv(t)
			if state != RoundPending {
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'the runner went away', ended_at = ? WHERE id = ?`, state, a.clockNow().UnixMilli(), id); err != nil {
					t.Fatal(err)
				}
			}
			a.setClock(a.clockNow().Add(heldStopLost + time.Minute))
			a.s.sweepRounds(a.ctx)
			a.s.sweepRounds(a.ctx)
			if n := a.opened(g); n != 0 {
				t.Fatalf("opened %d unarmed PRs, want 0 (WP-2622)", n)
			}
			bp := roundBeforePR(a.ctx, a.s.db.R, id)
			if bp == nil || (bp.RecoveryAttempts == 0 && bp.ShipStop == "") {
				t.Fatalf("expected recovery dispatch or escalation for stranded %s round, got before_pr=%+v", state, bp)
			}
			firstAttempts := bp.RecoveryAttempts
			a.s.sweepRounds(a.ctx)
			if n := a.opened(g); n != 0 {
				t.Fatalf("opened %d unarmed PRs on repeat sweep, want 0", n)
			}
			if bp2 := roundBeforePR(a.ctx, a.s.db.R, id); bp2 == nil || bp2.RecoveryAttempts != firstAttempts {
				t.Fatalf("repeat sweep double-dispatched recovery: %+v -> %+v", bp, bp2)
			}
			if r := a.round(id); r.state == RoundDone || r.state == RoundRunning {
				t.Errorf("round = %+v", r)
			}
		})
	}
}

func TestStrandedRoundLeftAlone(t *testing.T) {
	for name, reason := range map[string]string{"cancelled by a person": "Cancelled by Robin.", "replaced": roundReplaced} {
		t.Run(name, func(t *testing.T) {
			a, g, id := strandedEnv(t)
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = ?, ended_at = ? WHERE id = ?`, RoundFailed, reason, a.clockNow().UnixMilli(), id); err != nil {
				t.Fatal(err)
			}
			a.s.sweepRounds(a.ctx)
			if n := a.opened(g); n != 0 {
				t.Fatalf("opened %d", n)
			}
		})
	}
	t.Run("the session shipped it", func(t *testing.T) {
		a, g, id := strandedEnv(t)
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'no report came back', ended_at = ? WHERE id = ?`, RoundFailed, a.clockNow().UnixMilli(), id); err != nil {
			t.Fatal(err)
		}
		var issue int64
		_ = a.s.db.R.QueryRow(`SELECT issue_id FROM work_log WHERE id = ?`, id).Scan(&issue)
		a.linkPR(issue, 7, "abc")
		a.s.sweepRounds(a.ctx)
		if n := a.opened(g); n != 0 {
			t.Fatalf("opened %d", n)
		}
	})
	for name, change := range map[string]string{
		"the task is resolved": `UPDATE issues SET resolved_at = ?2 WHERE id = (SELECT issue_id FROM work_log WHERE id = ?1)`,
		"a newer round of the task": `INSERT INTO work_log(kind, session_id, run_id, issue_id, state, prompt, created_at, updated_at)
			SELECT 'review', session_id, run_id, issue_id, 'pending', '', ?2, ?2 FROM work_log WHERE id = ?1`,
	} {
		t.Run(name, func(t *testing.T) {
			a, g, id := strandedEnv(t)
			now := a.clockNow().UnixMilli()
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'no report came back', ended_at = ? WHERE id = ?`, RoundFailed, now, id); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(change, id, now); err != nil {
				t.Fatal(err)
			}
			a.s.sweepRounds(a.ctx)
			if n := a.opened(g); n != 0 {
				t.Fatalf("opened %d", n)
			}
		})
	}
}

// Another session took the task since: its run isn't ended with the old
// branch's pull request opened under it (WP-1325).
func TestStrandedRoundLeavesATaskAnotherSessionTook(t *testing.T) {
	a, g, id := strandedEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'no report came back', ended_at = ? WHERE id = ?`, RoundFailed, a.clockNow().UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	other := a.otherSession()
	if _, err := a.s.AgentTake(a.ctx, &other, "APP-1", ""); err != nil {
		t.Fatal(err)
	}
	a.s.sweepRounds(a.ctx)
	if n := a.opened(g); n != 0 {
		t.Fatalf("opened %d under the other session's run", n)
	}
}

// A round with no reason recorded is a round like any other (the column is
// NOT NULL, so the coalesce in the sweep's query is only a guard): the sweep
// picks it up for bounded recovery or escalation without opening an unarmed PR.
func TestStrandedRoundWithNoReason(t *testing.T) {
	a, g, id := strandedEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = '', ended_at = ? WHERE id = ?`, RoundFailed, a.clockNow().UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	a.s.sweepRounds(a.ctx)
	if n := a.opened(g); n != 0 {
		t.Fatalf("opened %d unarmed PRs, want 0", n)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, id); bp == nil || (bp.RecoveryAttempts == 0 && bp.ShipStop == "") {
		t.Fatalf("expected recovery or escalation for stranded round with empty reason, got %+v", bp)
	}
}

// A stranded round whose repo can't be recovered escalates cleanly without
// blocking a later stranded round from being recovered (WP-2622).
func TestStrandedRoundEscalationDoesNotBlockLaterRound(t *testing.T) {
	a, g, first := strandedEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'no report came back', ended_at = ?, before_pr = ? WHERE id = ?`,
		RoundFailed, a.clockNow().UnixMilli(), `{"project":"APP","repo":"acme/missing","branch":"gone"}`, first); err != nil {
		t.Fatal(err)
	}
	second := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
	if _, err := a.s.AgentTake(a.ctx, a.ag, second.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ship(second.Key, ShipAuto, func(in *OpenPRInput) { in.Head = "wp-2-second"; in.Title = "Second" }); err != nil {
		t.Fatal(err)
	}
	secondRound := a.heldRound()
	if _, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE ended_at IS NULL`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	a.lapse(heldStopLost + time.Minute)

	a.s.sweepRounds(a.ctx)
	a.s.sweepRounds(a.ctx)
	if n := a.opened(g); n != 0 {
		t.Fatalf("opened %d unarmed PRs, want 0", n)
	}
	bp1 := roundBeforePR(a.ctx, a.s.db.R, first)
	if bp1 == nil || bp1.ShipStop == "" {
		t.Fatalf("first round (missing repo) = %+v, want ShipStop set", bp1)
	}
	bp2 := roundBeforePR(a.ctx, a.s.db.R, secondRound)
	if bp2 == nil || (bp2.RecoveryAttempts == 0 && bp2.ShipStop == "") {
		t.Fatalf("second round was blocked by first: %+v", bp2)
	}
}

// The session moved on to another task: once that is older than
// heldStopLost its round is ended and recovered/escalated (never opened
// unarmed); before that the round is left to the session's own Stop.
func TestStrandedRoundOfASessionThatMovedOn(t *testing.T) {
	a, g, _ := heldEnv(t)
	a.stopWith("Waiting for the review.")
	id := a.heldRound()
	if _, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps`); err != nil {
		t.Fatal(err)
	}
	second := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
	if _, err := a.s.AgentTake(a.ctx, a.ag, second.Key, ""); err != nil {
		t.Fatal(err)
	}
	a.s.sweepRounds(a.ctx)
	if r := a.round(id); r.state != RoundPending || a.opened(g) != 0 {
		t.Fatalf("round = %+v, opened %d", r, a.opened(g))
	}
	a.lapse(heldStopLost + time.Minute)
	a.s.sweepRounds(a.ctx)
	a.s.sweepRounds(a.ctx)
	if n := a.opened(g); n != 0 {
		t.Fatalf("opened %d unarmed PRs, want 0", n)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, id); bp == nil || (bp.RecoveryAttempts == 0 && bp.ShipStop == "") {
		t.Fatalf("expected recovery or escalation after heldStopLost, got %+v", bp)
	}
}

// The window runs from the latest of the round's end and its session's: a
// round that ended long ago whose session only just ended is still recovered
// or escalated; when both are over the window it is left (WP-1325, WP-2622).
func TestStrandedRoundWindow(t *testing.T) {
	for name, tc := range map[string]struct {
		roundAgo, runAgo time.Duration
		wantActed        bool
	}{
		"round old, session just ended": {30 * time.Hour, time.Hour, true},
		"both over the window":          {30 * time.Hour, 26 * time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, g, id := strandedEnv(t)
			now := a.clockNow()
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'no report came back', started_at = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
				RoundFailed, now.Add(-tc.roundAgo).UnixMilli(), now.Add(-tc.roundAgo).UnixMilli(), now.Add(-tc.roundAgo).UnixMilli(), id); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?`, now.Add(-tc.runAgo).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			a.s.sweepRounds(a.ctx)
			if n := a.opened(g); n != 0 {
				t.Fatalf("opened %d unarmed PRs, want 0", n)
			}
			bp := roundBeforePR(a.ctx, a.s.db.R, id)
			acted := bp != nil && (bp.RecoveryAttempts > 0 || bp.ShipStop != "")
			if acted != tc.wantActed {
				t.Fatalf("acted = %v, want %v (before_pr=%+v)", acted, tc.wantActed, bp)
			}
		})
	}
}

// A round that was restarted for more commits, like one that was replaced,
// has a newer round that carries the review on: it is left alone (WP-1325).
func TestStrandedRoundLeftAloneWhenRestarted(t *testing.T) {
	a, g, id := strandedEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = ?, ended_at = ? WHERE id = ?`, RoundInterrupted, roundRestarted, a.clockNow().UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	a.lapse(heldStopLost + time.Minute)
	a.s.sweepRounds(a.ctx)
	if n := a.opened(g); n != 0 {
		t.Fatalf("opened %d", n)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, id); bp != nil && (bp.RecoveryAttempts > 0 || bp.ShipStop != "") {
		t.Fatalf("restarted round should be left alone, got %+v", bp)
	}
}

// A round that ended failed or interrupted, whose session moved on to another
// task (its run not ended), is picked up immediately for recovery/escalation
// (never opened unarmed): a round in an end state has nothing left to wait for.
func TestStrandedEndedRoundOfASessionThatMovedOn(t *testing.T) {
	for _, state := range []string{RoundFailed, RoundInterrupted} {
		t.Run(state, func(t *testing.T) {
			a, g, _ := heldEnv(t)
			a.stopWith("Waiting for the review.")
			id := a.heldRound()
			if _, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps`); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'the runner went away', ended_at = ? WHERE id = ?`, state, a.clockNow().UnixMilli(), id); err != nil {
				t.Fatal(err)
			}
			second := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
			if _, err := a.s.AgentTake(a.ctx, a.ag, second.Key, ""); err != nil {
				t.Fatal(err)
			}
			a.s.sweepRounds(a.ctx)
			if n := a.opened(g); n != 0 {
				t.Fatalf("opened %d unarmed PRs, want 0", n)
			}
			if bp := roundBeforePR(a.ctx, a.s.db.R, id); bp == nil || (bp.RecoveryAttempts == 0 && bp.ShipStop == "") {
				t.Fatalf("expected immediate recovery/escalation, got %+v", bp)
			}
		})
	}
}

// Rounds the agent replaced, or that started over for a newer head, don't
// count towards reviewInterruptsMax; others interrupted do.
func TestAskAgainAfterInterruptSkipsReplacedAndRestarted(t *testing.T) {
	a, _, _ := heldEnv(t)
	var session, issue int64
	if err := a.s.db.R.QueryRow(`SELECT session_id, issue_id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&session, &issue); err != nil {
		t.Fatal(err)
	}
	add := func(reason string, n int) {
		t.Helper()
		for range n {
			if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, body, reason, created_at, updated_at, session_id) VALUES (?, 'review', 'interrupted', '', ?, 1, 1, ?)`, issue, reason, session); err != nil {
				t.Fatal(err)
			}
		}
	}
	again := func() bool {
		t.Helper()
		ok, err := askAgainAfterInterrupt(a.ctx, a.s.db.R, session, issue)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	add(roundReplaced, reviewInterruptsMax)
	add(roundRestarted, reviewInterruptsMax)
	if !again() {
		t.Fatal("replaced and restarted rounds counted as interruptions")
	}
	add("a person's prompt", reviewInterruptsMax)
	if again() {
		t.Fatal("interruptions past the max didn't stop asking")
	}
}
