package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// endSession ends the session as its hook would.
func (e *loopEnv) endSession() {
	e.t.Helper()
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, e.clockNow().UnixMilli(), e.session); err != nil {
		e.t.Fatal(err)
	}
}

// notices is every autopilot notice the person got, newest last.
func (e *loopEnv) notices() []string {
	e.t.Helper()
	rows, err := e.s.db.R.Query(`SELECT title, body FROM notifications WHERE kind = ? ORDER BY id`, NotifyAutopilot)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var t, b string
		if err := rows.Scan(&t, &b); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, t+": "+b)
	}
	return out
}

// noticeWith is the person's notice that says all of subs, or "".
func (e *loopEnv) noticeWith(subs ...string) string {
	e.t.Helper()
next:
	for _, n := range e.notices() {
		for _, s := range subs {
			if !strings.Contains(n, s) {
				continue next
			}
		}
		return n
	}
	return ""
}

// prBodies is the bodies of the pull requests Waypoint opened.
func (e *loopEnv) prBodies() string {
	var b strings.Builder
	for _, p := range e.g.created {
		b.WriteString(p.Body + "\n")
	}
	return b.String()
}

// shippedChecked: marks rejected, ships, the check settles with these
// findings; the session has been told when the round is running in a live one.
func (e *loopEnv) shipChecked1(round int64, found ...string) {
	e.t.Helper()
	e.mark(round, "rejected")
	if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !strings.Contains(res.Held, "checking your marks") {
		e.t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for the check of my marks.")
	e.endCheck(e.box, "done", found...)
	e.s.Wait()
}

// 2a. The session ships, the check settles with findings, the session Stops
// without shipping: its Stop ends the round Done. The sweep must not ship it
// as clean, and must not open an unarmed fallback PR: when the session had its
// time, Waypoint dispatches a pre-PR review fixer on the pushed branch (WP-2378).
func TestDoneRoundWithADisagreeingCheckIsNeverShippedClean(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.shipChecked1(r1, "[x.1] Merge loses an update")
	if n := e.told("check:"); n != 1 {
		t.Fatalf("the session was told %d times", n)
	}
	e.stopWith("I will look at it later.")
	if r := e.round(r1); r.state != RoundDone {
		t.Fatalf("the Stop left the round %s", r.state)
	}
	e.tickAll(10 * time.Minute)
	e.tickAll(10 * time.Minute)
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d pull requests inside the session's time: %s", len(e.g.created), e.prBodies())
	}
	e.tickAll(heldScreenWait)
	e.tickAll(10 * time.Minute)
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d unarmed fallback pull requests after disagreeing check, want 0: %s", len(e.g.created), e.prBodies())
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 {
		t.Fatalf("expected pre-PR fixer dispatched after disagreeing check timeout; before_pr = %+v", bp)
	}
}

// 2b. The check settles after the session ended: the round isn't interrupted
// by the session's end and, the check agreeing, Waypoint opens the pull
// request with nobody to tell but the person.
func TestCheckAgreesAfterTheSessionEnded(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.mark(r1, "rejected")
	if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for the check of my marks.")
	e.endSession()
	e.tickAll(2 * time.Minute)
	if r := e.round(r1); r.state != RoundRunning {
		t.Fatalf("session end interrupted a round whose check is in flight: %s (%s)", r.state, e.roundReason(r1))
	}
	e.endCheck(e.box, "done")
	e.s.Wait()
	e.tickAll(2 * time.Minute)
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d; round %s (%s)", len(e.g.created), e.round(r1).state, e.roundReason(r1))
	}
}

// 2b, disagreeing: no live session can take it, so Waypoint never opens an
// unarmed PR; it dispatches the bounded pre-PR fixer on the pushed branch and,
// once bounded attempts exhaust, halts cleanly and tells the person (WP-2378).
func TestCheckDisagreesAfterTheSessionEnded(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.mark(r1, "rejected")
	if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
		t.Fatal(err)
	}
	e.stopWith("Waiting for the check of my marks.")
	e.endSession()
	e.endCheck(e.box, "done", "[x.1] Merge loses an update")
	e.s.Wait()
	e.tickAll(2 * time.Minute)
	if len(e.g.created) != 0 {
		t.Fatalf("disagreeing check after session ended opened %d unarmed PRs, want 0", len(e.g.created))
	}
	if n := e.told("check:"); n != 0 {
		t.Errorf("an ended session was told %d times", n)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 {
		t.Fatalf("expected pre-PR fixer dispatched on disagreeing check after session end; before_pr = %+v", bp)
	}
	// Exhaust bounded fixer attempts -> clean escalation with 0 PRs opened and person told.
	for attempt := 1; attempt <= prePRFixMaxAttempts; attempt++ {
		cur := roundBeforePR(e.ctx, e.s.db.R, r1)
		if cur == nil || cur.FixJobID == 0 {
			t.Fatalf("attempt %d: expected active FixJobID, got %+v", attempt, cur)
		}
		finishPrePRFixJob(t, e, cur.FixJobID, "failed", nil, "fixer failed")
	}
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d unarmed PRs after fixer exhaustion, want 0", len(e.g.created))
	}
	if bp = roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || bp.ShipStop == "" {
		t.Fatalf("expected ShipStop after fixer exhaustion; before_pr = %+v", bp)
	}
	if e.noticeWith(e.task.Key, "disagreed") == "" {
		t.Errorf("the person wasn't told: %q", e.notices())
	}
	var reqCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", prePRRequestKey, r1)).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Errorf("human escalation requests = %d (err=%v), want 1", reqCount, err)
	}
}

// 2c. A round no longer running (a person's prompt interrupted it) is never
// told a check's news.
func TestCheckNewsNotSentToAnInterruptedRound(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.mark(r1, "rejected")
	if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
		t.Fatal(err)
	}
	e.stopWith("Waiting for the check of my marks.")
	if _, err := e.s.db.W.Exec(`UPDATE work_log SET state = 'interrupted', reason = 'a person prompted' WHERE id = ?`, r1); err != nil {
		t.Fatal(err)
	}
	e.endCheck(e.box, "done", "[x.1] Merge loses an update")
	e.s.Wait()
	if n := e.told("check:"); n != 0 {
		t.Errorf("a round a person took back was told %d times", n)
	}
}

// 2d. A round whose report the model couldn't read (readGiveUp) escalates
// truthfully with no unarmed pull request opened and a human request filed (WP-2378).
func TestReadGiveUpIsReleasedTruthfully(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update", "The comment is out of date")
	e.stopWith("Round over.")
	if r := e.round(r1); r.state != RoundDone {
		t.Fatalf("round %s", r.state)
	}
	if err := e.s.readGiveUp(e.ctx, r1, e.task.ID, "the model couldn't count it: unavailable"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.tickAll(10 * time.Minute)
	}
	e.tickAll(heldScreenWait + time.Minute)
	e.tickAll(10 * time.Minute)
	if len(e.g.created) != 0 {
		t.Fatalf("readGiveUp opened %d unarmed PRs, want 0", len(e.g.created))
	}
	if bp := roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || bp.ShipStop == "" {
		t.Fatalf("a round whose report couldn't be read is stranded: before_pr = %+v", bp)
	}
	if e.noticeWith(e.task.Key, "couldn't read the review's report") == "" {
		t.Errorf("the person wasn't told truthfully: %q", e.notices())
	}
	var reqCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", prePRRequestKey, r1)).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Errorf("human escalation requests = %d (err=%v), want 1", reqCount, err)
	}
}

// 2d. A round counted by the model rather than the rules is picked up as
// any other: all its findings decided, nothing is left for the session.
func TestModelCountedDoneRoundIsShipped(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.mark(r1, "rejected")
	e.stopWith("Fixed it.")
	if _, err := e.s.db.W.Exec(`UPDATE work_log SET state = 'done', read_state = 'done', read_by = 'claude-haiku-5-5' WHERE id = ?`, r1); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.tickAll(5 * time.Minute)
	}
	e.endCheck(e.box, "done")
	e.s.Wait()
	for range 3 {
		e.tickAll(5 * time.Minute)
	}
	if len(e.g.created) != 1 {
		t.Fatalf("a model-counted round with every finding decided opened %d", len(e.g.created))
	}
}

// 2e. A round whose check runs is not failed for "no report came back"
// whatever the hours since it started.
func TestRunningCheckIsNotAFailedRound(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.mark(r1, "rejected")
	if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
		t.Fatal(err)
	}
	e.stopWith("Waiting for the check of my marks.")
	if _, err := e.s.db.W.Exec(`UPDATE work_log SET started_at = ? WHERE id = ?`, e.clockNow().Add(-5*time.Hour).UnixMilli(), r1); err != nil {
		t.Fatal(err)
	}
	e.s.RunWorkLog(e.ctx)
	e.s.Wait()
	if r := e.round(r1); r.state != RoundRunning {
		t.Fatalf("a round whose check runs was ended %s (%s)", r.state, e.roundReason(r1))
	}
}

// 2f. No session to tell (its row gone, or the audit has none): Waypoint
// dispatches the bounded pre-PR fixer on the pushed branch (never opening an
// unarmed PR) and tells a person once bounded attempts exhaust; never silence (WP-2378).
func TestCheckWithNoSessionTellsAPerson(t *testing.T) {
	for _, how := range []string{"no session", "session row gone"} {
		t.Run(how, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
			r1 := e.review("Merge loses an update")
			e.mark(r1, "rejected")
			if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
				t.Fatal(err)
			}
			e.stopWith("Waiting for the check of my marks.")
			if how == "no session" {
				if _, err := e.s.db.W.Exec(`UPDATE code_audits SET session_id = NULL WHERE request_key LIKE '%:check'`); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := e.s.db.W.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
					t.Fatal(err)
				}
				if _, err := e.s.db.W.Exec(`UPDATE code_audits SET session_id = 99999 WHERE request_key LIKE '%:check'`); err != nil {
					t.Fatal(err)
				}
			}
			e.endCheck(e.box, "done", "[x.1] Merge loses an update")
			e.s.Wait()
			e.tickAll(2 * time.Minute)
			if len(e.g.created) != 0 {
				t.Fatalf("opened %d unarmed PRs, want 0", len(e.g.created))
			}
			bp := roundBeforePR(e.ctx, e.s.db.R, r1)
			if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 {
				t.Fatalf("silent: expected pre-PR fixer dispatched, before_pr = %+v, round %s", bp, e.round(r1).state)
			}
			for attempt := 1; attempt <= prePRFixMaxAttempts; attempt++ {
				cur := roundBeforePR(e.ctx, e.s.db.R, r1)
				if cur == nil || cur.FixJobID == 0 {
					t.Fatalf("attempt %d: expected active FixJobID, got %+v", attempt, cur)
				}
				finishPrePRFixJob(t, e, cur.FixJobID, "failed", nil, "fixer failed")
			}
			if len(e.g.created) != 0 {
				t.Fatalf("opened %d unarmed PRs after fixer exhaustion, want 0", len(e.g.created))
			}
			if bp = roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || bp.ShipStop == "" {
				t.Fatalf("expected ShipStop after fixer exhaustion; before_pr = %+v", bp)
			}
			if e.noticeWith("disagreed") == "" {
				t.Errorf("the person wasn't told: %q", e.notices())
			}
			var reqCount int
			if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", prePRRequestKey, r1)).Scan(&reqCount); err != nil || reqCount != 1 {
				t.Errorf("human escalation requests = %d (err=%v), want 1", reqCount, err)
			}
		})
	}
}

// 4. A round whose report/findings did not settle past heldScreenWait never
// opens an unarmed PR (WP-2378): it escalates cleanly with ShipStop, a human
// request, and preserves the 2 open findings on the round's audit.
func TestReleasedRoundsFindingsHoldThePullRequest(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update", "Retry never backs off")
	e.stopWith("I will look at it later.")
	e.tickAll(10 * time.Minute)
	e.tickAll(heldScreenWait + time.Minute)
	e.tickAll(10 * time.Minute)
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d unarmed PRs, want 0 (round %s, %s)", len(e.g.created), e.round(r1).state, e.roundReason(r1))
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.ShipStop == "" {
		t.Fatalf("expected ShipStop after unsettled round timeout; before_pr = %+v", bp)
	}
	var openFindings int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM code_audit_findings WHERE state = 'open'`).Scan(&openFindings); err != nil || openFindings != 2 {
		t.Fatalf("open findings = %d (err=%v), want 2 preserved on audit", openFindings, err)
	}
	var reqCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", prePRRequestKey, r1)).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Fatalf("human escalation requests = %d (err=%v), want 1", reqCount, err)
	}
}

// 4. Marks the session made and nothing checked (the check didn't run) are
// claims, not decisions: when Waypoint opens the pull request around them
// they are open again and hold its merge like its own audit's findings.
func TestUncheckedRejectionsHoldTheReleasedPullRequest(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1 := e.review("Merge loses an update", "Retry never backs off")
	e.mark(r1, "rejected", "rejected")
	if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
		t.Fatal(err)
	}
	e.stopWith("Waiting for the check of my marks.")
	e.endCheck(e.box, "cancelled")
	e.s.Wait()
	// Round 2 was scheduled because the unchecked rejections met the floor;
	// let Round 2 finish clean so the PR opens and carries Round 1's unchecked
	// rejections onto the PR's merge gate.
	e.tick(61 * time.Second)
	e.endAudit(e.box, "done")
	e.tick(time.Second)
	e.s.Wait()
	var prID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	var handed int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE pr_id = ? AND request_key = ?`, prID, fmt.Sprintf("review-round:%d", r1)).Scan(&handed)
	if handed != 1 {
		t.Fatalf("the release left the round's audit with %d pull request links, want 1", handed)
	}
	if todo := e.s.todoFindings(e.ctx, prID); len(todo) != 2 {
		t.Fatalf("the pull request's packet lists %d findings, want the 2 nobody checked", len(todo))
	}
	if reasons, _, _ := e.s.auditHolds(e.ctx, prID, 0); len(reasons) == 0 {
		t.Fatalf("unchecked rejections don't hold the merge")
	}
	if _, err := e.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected' WHERE state = 'open'`); err != nil {
		t.Fatal(err)
	}
	if reasons, _, _ := e.s.auditHolds(e.ctx, prID, 0); len(reasons) != 0 {
		t.Fatalf("decided findings still hold the merge: %v", reasons)
	}
}

// failedCheckThenRound2 is a loop: round 1's check of the session's marks
// failed, and the session shipped again, so round 2's audit is done.
func failedCheckThenRound2(e *loopEnv, r1 int64) {
	e.t.Helper()
	e.mark(r1, "rejected")
	if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
		e.t.Fatal(err)
	}
	e.stopWith("Waiting for the check of my marks.")
	e.endCheck(e.box, "failed")
	e.s.Wait()
	e.setClock(e.clockNow().Add(time.Minute))
	if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
		e.t.Fatal(err)
	}
	e.stopWith("Pushed; the review comes first.")
	e.tick(61 * time.Second)
	e.endAudit(e.box, "done")
	e.s.Wait()
}

// round2Of is the loop's newest round after round 1.
func round2Of(e *loopEnv, r1 int64) int64 {
	e.t.Helper()
	var id int64
	if err := e.s.db.R.QueryRow(`SELECT max(id) FROM work_log WHERE kind = 'review' AND id > ?`, r1).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// copyCheckAudit gives round to a check of its own that failed with why, a
// copy of from's check.
func copyCheckAudit(e *loopEnv, from, round int64, why string) {
	e.t.Helper()
	rows, err := e.s.db.R.Query(`SELECT name FROM pragma_table_info('code_audits') WHERE name NOT IN ('id', 'request_key')`)
	if err != nil {
		e.t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			e.t.Fatal(err)
		}
		cols = append(cols, `"`+c+`"`)
	}
	_ = rows.Close()
	list := strings.Join(cols, ", ")
	e.exec(`INSERT INTO code_audits (`+list+`, request_key) SELECT `+list+`, ? FROM code_audits WHERE request_key = ?`,
		fmt.Sprintf(checkAuditKey, round), fmt.Sprintf(checkAuditKey, from))
	e.exec(`UPDATE code_audits SET error = ?, status = 'failed' WHERE request_key = ?`, why, fmt.Sprintf(checkAuditKey, round))
}

// 3. A release's three texts (the pull request's body, and the person's
// notice) say what ran, and never a phrase the facts contradict.
func TestReleaseTextsAreTrue(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(e *loopEnv, r1 int64)
		want   []string
		absent []string
		round  func(e *loopEnv, r1 int64) int64
	}{
		{"audit ran, no check", func(e *loopEnv, r1 int64) {},
			[]string{"did not settle", "did not open an unarmed pull request", "its audit found 1 thing"},
			[]string{"without an adversarial review", "nothing for you to do", "isn't open"}, nil},
		{"audit failed", func(e *loopEnv, r1 int64) {
			if _, err := e.s.db.W.Exec(`UPDATE code_audits SET status = 'failed'`); err != nil {
				t.Fatal(err)
			}
		}, []string{"did not settle", "did not open an unarmed pull request"}, []string{"before its adversarial review was settled", "nothing for you to do"}, nil},
		{"check agreed", func(e *loopEnv, r1 int64) {
			e.mark(r1, "rejected")
			if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
				t.Fatal(err)
			}
			e.stopWith("Waiting.")
			e.endCheck(e.box, "done")
			e.s.Wait()
		}, []string{"agreed"}, []string{"without an adversarial review", "disagreed", "didn't run"}, nil},
		{"check disagreed", func(e *loopEnv, r1 int64) {
			e.mark(r1, "rejected")
			if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
				t.Fatal(err)
			}
			e.stopWith("Waiting.")
			e.endCheck(e.box, "done", "[x.1] Merge loses an update")
			e.s.Wait()
		}, []string{"disagreed with 1 mark"}, []string{"without an adversarial review", "nothing for you to do"}, nil},
		{"check didn't run", func(e *loopEnv, r1 int64) {
			e.mark(r1, "rejected")
			if _, err := e.ship(e.task.Key, ShipAuto); err != nil {
				t.Fatal(err)
			}
			e.stopWith("Waiting.")
			e.endCheck(e.box, "cancelled")
			e.s.Wait()
		}, []string{"didn't run"}, []string{"without an adversarial review", "nothing for you to do", "agreed"}, nil},
		{"round 2 after a check that didn't run", failedCheckThenRound2, []string{"didn't run: plan spent"},
			[]string{"without an adversarial review", "nothing for you to do", "agreed"}, round2Of},
		{"loop: round 2's check didn't run either", func(e *loopEnv, r1 int64) {
			failedCheckThenRound2(e, r1)
			r2 := round2Of(e, r1)
			copyCheckAudit(e, r1, r2, "disk full")
		}, []string{"plan spent", "disk full"}, []string{"without an adversarial review", "nothing for you to do", "agreed"}, round2Of},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
			r1 := e.review("Merge loses an update")
			c.setup(e, r1)
			if len(e.g.created) > 0 {
				e.g.created = nil
			}
			round := r1
			if c.round != nil {
				round = c.round(e, r1)
			}
			e.exec(`UPDATE work_log SET state = 'running', ended_at = NULL, read_state = 'pending', before_pr = json_remove(before_pr, '$.ship_done') WHERE id = ? AND json_extract(before_pr, '$.ship_done')`, round)
			if err := e.s.shipRound(e.ctx, shipRoundIn{round: round, why: "the session never took it up"}); err != nil {
				t.Fatal(err)
			}
			text := e.prBodies() + "\n" + strings.Join(e.notices(), "\n")
			for _, w := range c.want {
				if !strings.Contains(text, w) {
					t.Errorf("missing %q in:\n%s", w, text)
				}
			}
			for _, w := range c.absent {
				if strings.Contains(text, w) {
					t.Errorf("false phrase %q in:\n%s", w, text)
				}
			}
		})
	}
}

// 5(b). A round held on a runaway usage pause (max_hourly_usd) opens no pull
// request around it, and a person is told once that it has waited longer than a
// screen would hold it. (Long non-runaway quota ceilings release the hold
// instead; see WP-1380.)
func TestRoundWaitingOnAUsagePauseTellsAPersonOnce(t *testing.T) {
	a, g, _ := heldEnv(t)
	a.stopWith("Waiting for the review.")
	hour := a.clockNow().UnixMilli() - a.clockNow().UnixMilli()%3_600_000
	for i := range int64(4) {
		if _, err := a.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, hour+i*3_600_000, "box", "s", "", "claude-opus-5-5", 5_000_000); err != nil {
			t.Fatal(err)
		}
	}
	for range int(heldScreenWait/(5*time.Minute)) + 6 {
		a.tickAll(5 * time.Minute)
	}
	a.s.Wait()
	if prsOpened(g) != 0 {
		t.Fatalf("opened %d pull requests around a usage pause", prsOpened(g))
	}
	var n int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE kind = ? AND title = ?`, NotifyAutopilot, "A review is waiting on a usage limit").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		var titles []string
		rows, _ := a.s.db.R.Query(`SELECT title FROM notifications`)
		for rows.Next() {
			var t string
			_ = rows.Scan(&t)
			titles = append(titles, t)
		}
		_ = rows.Close()
		t.Fatalf("told %d times, want once; step %+v; notices %q", n, a.step(), titles)
	}
}
