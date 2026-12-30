package core

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// WP-2758: Antigravity Stop hook sends an empty LastMessage even on an
// audit-backed RoundRunning pre-PR review round. roundAtStopByID must NEVER
// mark the round read_state='failed' ("the session stopped without a report");
// it populates structured counts from the completed audit and keeps undecided
// findings enforced via undecidedAnswer (never opening an unarmed PR or
// blindly re-running the audit).
func TestWP2758AntigravityEmptyStopOnAuditBackedRoundDoesNotMarkReadFailed(t *testing.T) {
	a, g, ag, sid, task, roundID, auditID := cliPolledRunningEnv(t, "wp-2758-agy-stop", true)
	now := a.s.nowMS()
	// Add a second undecided finding on the completed runner audit.
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 2, 'Leaked handle', 'b.go', 12, 'high', 'Close never called.')`, auditID); err != nil {
		t.Fatal(err)
	}

	// First Antigravity Stop hook delivers the queued review:1 findings prompt
	// (keeping the round running so the session can address them).
	if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
		Event:       "Stop",
		SessionID:   "antigravity-thr-wp-2758-agy-stop",
		Machine:     "laptop",
		CLI:         "antigravity",
		Cwd:         "/work/app",
		LastMessage: "",
	}}); err != nil {
		t.Fatalf("SessionHook Stop (deliver): %v", err)
	}
	// Second Antigravity Stop hook ends the turn with empty LastMessage while
	// findings are still undecided — invoking roundAtStopByID.
	if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
		Event:       "Stop",
		SessionID:   "antigravity-thr-wp-2758-agy-stop",
		Machine:     "laptop",
		CLI:         "antigravity",
		Cwd:         "/work/app",
		LastMessage: "",
	}}); err != nil {
		t.Fatalf("SessionHook Stop (end turn): %v", err)
	}
	a.s.Wait()

	var state, readState, reason string
	var found, fixed, rejected sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT state, read_state, reason, found, fixed, rejected FROM work_log WHERE id = ?`, roundID).
		Scan(&state, &readState, &reason, &found, &fixed, &rejected); err != nil {
		t.Fatal(err)
	}
	if state != RoundDone {
		t.Fatalf("round state = %q, want %q", state, RoundDone)
	}
	if readState != readDone {
		t.Fatalf("read_state = %q, want %q (must never flip to readFailed on audit-backed Stop)", readState, readDone)
	}
	if reason != "" {
		t.Fatalf("reason = %q, want empty (must not say 'the session stopped without a report')", reason)
	}
	if !found.Valid || found.Int64 != 2 || !fixed.Valid || fixed.Int64 != 0 || !rejected.Valid || rejected.Int64 != 0 {
		t.Fatalf("counts = (found=%v fixed=%v rejected=%v), want (2, 0, 0)", found, fixed, rejected)
	}

	// Sweep immediately after Stop: must wait on undecided findings (doTell),
	// open 0 PRs, and NOT dispatch a duplicate recovery audit.
	in, err := a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if out := decideRound(in); out.Do != doTell {
		t.Fatalf("decideRound after empty Antigravity Stop = %+v, want doTell", out)
	}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("shipSettledRounds opened %d unarmed PRs, want 0", len(created))
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.RecoveryAuditID != 0 || bp.RecoveryAttempts != 0 {
		t.Fatalf("unexpected recovery audit dispatched for already-completed audit: %+v", bp)
	}

	// Even if a legacy pre-fix row already had read_state='failed' in the DB,
	// decideRound still prioritizes undecided findings over prose readFailed,
	// and ships cleanly once all findings are decided.
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET read_state = ? WHERE id = ?`, readFailed, roundID); err != nil {
		t.Fatal(err)
	}
	in, err = a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if out := decideRound(in); out.Do != doTell {
		t.Fatalf("legacy readFailed on audit-backed round with undecided findings = %+v, want doTell", out)
	}

	// Agent decides both findings and mark check agrees -> ships and ARMS cleanly.
	markCheckAgreed(t, a, sid, roundID, auditID, "wp-2758-agy-stop")
	in, err = a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if out := decideRound(in); out.Do != doShip {
		t.Fatalf("audit-backed round after all findings decided = %+v, want doShip", out)
	}
	a.setClock(time.UnixMilli(now).Add(2 * time.Minute))
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 1 || created[0].Head != "wp-2758-agy-stop" {
		t.Fatalf("after deciding findings, opened %+v, want 1 PR for wp-2758-agy-stop", created)
	}
	var armedAt sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'wp-2758-agy-stop' ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if !armedAt.Valid {
		t.Fatalf("PR for %s was not armed after clean audit settlement", task.Key)
	}
}

// WP-2622: When a pre-PR review fails to produce a completed audit, Waypoint
// keeps the branch pushed with NO PR opened, automatically dispatches bounded
// recovery audits (retrying on attempt 1 failure), and opens + arms the PR once
// a recovery audit completes cleanly.
func TestWP2622PrePRReviewFailureRecoversAutomaticallyAndArmsPR(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-1-first"] = shippedHead
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude"})
	if _, err := a.s.AgentTake(a.ctx, a.ag, first.Key, ""); err != nil {
		t.Fatal(err)
	}
	if res, err := a.ship(first.Key, ShipAuto, func(in *OpenPRInput) {
		in.Body = "Fixes the bug."
		in.HeadSHA = shippedHead
		in.HeadTime = shippedHeadTime
	}); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	roundID := a.heldRound()
	// Simulate review failure before any audit completed (e.g. runner dropped).
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'the runner went away', updated_at = ? WHERE id = ?`,
		RoundFailed, a.s.nowMS(), roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ? WHERE review_id = ?`, StepStopped, roundID); err != nil {
		t.Fatal(err)
	}

	// Attempt 1: advanceRound dispatches recovery audit #1 and opens 0 PRs.
	out, err := a.s.advanceRound(a.ctx, roundID)
	if err != nil {
		t.Fatalf("advanceRound recovery 1: %v", err)
	}
	if out.Do != doRecover {
		t.Fatalf("advanceRound = %+v, want doRecover", out)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs during recovery 1, want 0", len(created))
	}
	bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
	if bp == nil || bp.RecoveryAuditID == 0 || bp.RecoveryAttempts != 1 {
		t.Fatalf("before_pr after recovery 1 = %+v, want RecoveryAuditID>0, RecoveryAttempts=1", bp)
	}
	rec1ID := bp.RecoveryAuditID

	// While recovery audit #1 is running, decideRound waits (never opens PR or double-dispatches).
	in, err := a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if waitOut := decideRound(in); waitOut.Do != doWait {
		t.Fatalf("while recovery audit #1 running, decideRound = %+v, want doWait", waitOut)
	}

	// Attempt 1 fails -> continueAfterRecoveryAudit automatically triggers attempt 2.
	a.endAudit(box, "failed")
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs after failed recovery 1, want 0", len(created))
	}
	bp = roundBeforePR(a.ctx, a.s.db.R, roundID)
	if bp == nil || bp.RecoveryAuditID == 0 || bp.RecoveryAuditID == rec1ID || bp.RecoveryAttempts != 2 {
		t.Fatalf("before_pr after recovery 2 dispatch = %+v, want new RecoveryAuditID and RecoveryAttempts=2", bp)
	}
	rec2ID := bp.RecoveryAuditID

	// Attempt 2 completes cleanly with 0 findings at shippedHead -> opens and ARMS the PR!
	res2 := a.poll(a.admin, box, RunnerPoll{})
	if res2.Job == nil {
		t.Fatal("expected recovery audit #2 runner job")
	}
	resMap := auditResult("Clean.")
	resMap["base"] = shippedHead
	outJSON, _ := json.Marshal(resMap)
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, res2.Job.ID, RunnerFinish{
		State:  "done",
		Result: outJSON,
	}); err != nil {
		t.Fatalf("FinishRunnerJob recovery 2: %v", err)
	}
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 || created[0].Head != "wp-1-first" {
		t.Fatalf("after clean recovery audit #%d, opened %+v, want 1 PR for wp-1-first", rec2ID, created)
	}
	var armedAt sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'wp-1-first' ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if !armedAt.Valid {
		t.Fatal("recovered PR was not armed")
	}
}

// WP-2622: When all bounded recovery audit attempts fail, Waypoint escalates
// cleanly without opening an unarmed PR, files a deduplicated human request
// (returning both ID and Ref on dedupe), and holds the issue on that request.
func TestWP2622PrePRReviewRecoveryExhaustedEscalatesWithoutUnarmedPR(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-1-first"] = shippedHead
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude"})
	if _, err := a.s.AgentTake(a.ctx, a.ag, first.Key, ""); err != nil {
		t.Fatal(err)
	}
	if res, err := a.ship(first.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = shippedHead
		in.HeadTime = shippedHeadTime
	}); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	roundID := a.heldRound()
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'review timed out', updated_at = ? WHERE id = ?`,
		RoundFailed, a.s.nowMS(), roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ? WHERE review_id = ?`, StepStopped, roundID); err != nil {
		t.Fatal(err)
	}

	// Attempt 1 -> fail -> Attempt 2 -> fail -> escalate.
	if _, err := a.s.advanceRound(a.ctx, roundID); err != nil {
		t.Fatal(err)
	}
	a.endAudit(box, "failed")
	a.s.Wait()
	a.endAudit(box, "failed")
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d unarmed PRs after exhausted recovery, want 0", len(created))
	}
	bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
	if bp == nil || bp.ShipStop == "" || bp.RecoveryAttempts != prePRRecoveryMaxAttempts {
		t.Fatalf("before_pr after exhaustion = %+v, want ShipStop set and RecoveryAttempts=%d", bp, prePRRecoveryMaxAttempts)
	}
	// Verify deduplicated request has a valid Ref and the issue is held on it.
	r, err := roundByID(a.ctx, a.s.db.R, roundID)
	if err != nil || r == nil {
		t.Fatal(err)
	}
	reqID, reqRef := a.s.createPrePRRequest(a.ctx, a.admin.User.ID, bp, r, 0, "review timed out", "")
	if reqID == 0 || !strings.HasPrefix(reqRef, a.p.Key+":R-") {
		t.Fatalf("deduplicated createPrePRRequest = (%d, %q), want non-zero ID and %s:R-N ref", reqID, reqRef, a.p.Key)
	}
	iss, err := a.s.GetIssue(a.ctx, a.admin, first.Key)
	if err != nil {
		t.Fatal(err)
	}
	if iss.Hold == nil || iss.Hold.When == nil || len(iss.Hold.When.Requests) != 1 || iss.Hold.When.Requests[0].Ref != reqRef {
		t.Fatalf("issue hold = %+v, want held on request %q", iss.Hold, reqRef)
	}
}

// WP-2622: When a session ends with undecided audit findings, Waypoint
// dispatches the bounded pre-PR runner fixer on the pushed branch (never
// opening an unarmed PR), waits while the fixer runs, verifies marks once the
// fixer marks & pushes, and opens an ARMED PR once the mark check agrees.
func TestWP2622PrePRFixerFixesEndedSessionFindingsAndArmsPR(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1 := e.review("Null pointer dereference on empty payload")
	// Use low severity so reviewAgain opens and arms directly once the pre-PR
	// fixer fixes the finding and the mark check agrees (no second round needed).
	e.exec(`UPDATE code_audit_findings SET severity = 'low'`)
	e.doneRound(r1)
	e.endSession()
	e.expireRun(r1)
	e.setClock(e.clockNow().Add(time.Minute))

	// Step 1: advanceRound dispatches pre-PR fixer attempt 1 (Sonnet), opens 0 PRs.
	out, err := e.s.advanceRound(e.ctx, r1)
	if err != nil {
		t.Fatalf("advanceRound fixer 1: %v", err)
	}
	if out.Do != doFix {
		t.Fatalf("advanceRound = %+v, want doFix", out)
	}
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d unarmed PRs, want 0", len(e.g.created))
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 || bp.FixModel != babysitModel {
		t.Fatalf("before_pr after fixer 1 = %+v, want FixJobID>0, FixAttempts=1, model=%q", bp, babysitModel)
	}
	job1ID := bp.FixJobID

	// While job 1 is queued/running, decideRound returns doWait and calling
	// dispatchPrePRFixer again does not enqueue a duplicate fixer.
	in, err := e.s.roundInOf(e.ctx, r1)
	if err != nil {
		t.Fatal(err)
	}
	if waitOut := decideRound(in); waitOut.Do != doWait {
		t.Fatalf("while fixer running, decideRound = %+v, want doWait", waitOut)
	}
	if err := e.s.dispatchPrePRFixer(e.ctx, r1, "duplicate check"); err != nil {
		t.Fatalf("duplicate dispatchPrePRFixer: %v", err)
	}
	if bp2 := roundBeforePR(e.ctx, e.s.db.R, r1); bp2 == nil || bp2.FixJobID != job1ID || bp2.FixAttempts != 1 {
		t.Fatalf("duplicate dispatch mutated before_pr: %+v", bp2)
	}

	// Runner claims job 1, marks the finding fixed, pushes a fix commit, and finishes.
	fixClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if fixClaim.Job == nil || fixClaim.Job.ID != job1ID {
		t.Fatalf("expected runner to claim pre-PR fixer job #%d, got %+v", job1ID, fixClaim.Job)
	}
	const fixSHA = "f1xedf1xedf1xedf1xedf1xedf1xedf1xedf1xed"
	e.mark(r1, "fixed")
	e.g.tips = map[string]string{"wp-1-first": fixSHA}
	e.g.heads = map[string]string{"wp-1-first": fixSHA}
	resJSON, _ := json.Marshal(map[string]any{"pushed": true, "commit": fixSHA})
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, job1ID, RunnerFinish{State: "done", Result: resJSON}); err != nil {
		t.Fatalf("FinishRunnerJob fixer 1: %v", err)
	}
	e.s.Wait()

	// handlePrePRFixJobFinished queued a mark check; finish it clean -> opens & arms PR!
	chk := e.poll(e.admin, e.box, RunnerPoll{})
	if chk.Job == nil {
		t.Fatal("expected mark check job after pre-PR fixer finished")
	}
	chkMap := auditResult("All marks verified.")
	chkMap["base"] = fixSHA
	chkJSON, _ := json.Marshal(chkMap)
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, chk.Job.ID, RunnerFinish{State: "done", Result: chkJSON}); err != nil {
		t.Fatalf("FinishRunnerJob mark check: %v", err)
	}
	e.s.Wait()

	if len(e.g.created) != 1 || e.g.created[0].Head != "wp-1-first" {
		t.Fatalf("after fixer + agreeing mark check, opened %+v, want 1 PR", e.g.created)
	}
	var armedAt sql.NullInt64
	if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'wp-1-first' ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if !armedAt.Valid {
		t.Fatal("PR opened after pre-PR fixer + clean check was not armed")
	}
}

// WP-2622: When pre-PR fixer attempts are exhausted (attempt 1 Sonnet ->
// attempt 2 Opus), Waypoint escalates cleanly without opening an unarmed PR.
func TestWP2622PrePRFixerExhaustedEscalatesWithoutUnarmedPR(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("SQL injection in search filter")
	e.doneRound(r1)
	e.endSession()
	e.expireRun(r1)
	e.setClock(e.clockNow().Add(time.Minute))

	// Attempt 1 (Sonnet) fails without marking findings -> dispatches attempt 2 (Opus).
	if _, err := e.s.advanceRound(e.ctx, r1); err != nil {
		t.Fatal(err)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 || bp.FixModel != babysitModel {
		t.Fatalf("attempt 1 before_pr = %+v", bp)
	}
	c1 := e.poll(e.admin, e.box, RunnerPoll{})
	if c1.Job == nil || c1.Job.ID != bp.FixJobID {
		t.Fatalf("expected runner to claim attempt 1 job #%d, got %+v", bp.FixJobID, c1.Job)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, bp.FixJobID, RunnerFinish{State: "failed", Error: "tests failed"}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	bp = roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 2 || bp.FixModel != prePRFixEscalateModel {
		t.Fatalf("attempt 2 before_pr = %+v, want FixAttempts=2, model=%q", bp, prePRFixEscalateModel)
	}
	// Attempt 2 (Opus) also fails -> escalates with 0 PRs opened and human request filed.
	c2 := e.poll(e.admin, e.box, RunnerPoll{})
	if c2.Job == nil || c2.Job.ID != bp.FixJobID {
		t.Fatalf("expected runner to claim attempt 2 job #%d, got %+v", bp.FixJobID, c2.Job)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, bp.FixJobID, RunnerFinish{State: "failed", Error: "still failing"}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	if len(e.g.created) != 0 {
		t.Fatalf("opened %d unarmed PRs after fixer exhaustion, want 0", len(e.g.created))
	}
	bp = roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.ShipStop == "" {
		t.Fatalf("expected ShipStop set after fixer exhaustion, got %+v", bp)
	}
	var reqCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", prePRRequestKey, r1)).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Fatalf("escalation requests = %d (%v), want 1", reqCount, err)
	}
}

// WP-2622: lookupPrePRFixJob DB errors must fail closed (never fall through to
// enqueue a second concurrent fixer on the same branch).
func TestWP2622PrePRFixerFailsClosedOnLookupError(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Data race on map write")
	e.doneRound(r1)
	e.endSession()
	e.expireRun(r1)
	e.setClock(e.clockNow().Add(time.Minute))

	if _, err := e.s.advanceRound(e.ctx, r1); err != nil {
		t.Fatal(err)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 {
		t.Fatalf("before_pr = %+v", bp)
	}
	// Corrupt runner_jobs table so lookupPrePRFixJob returns a real SQL error.
	e.exec(`DROP TABLE runner_jobs`)
	if err := e.s.dispatchPrePRFixer(e.ctx, r1, "retry during DB fault"); err == nil {
		t.Fatal("dispatchPrePRFixer returned nil on lookupPrePRFixJob DB error; must fail closed")
	}
	if bp2 := roundBeforePR(e.ctx, e.s.db.R, r1); bp2 == nil || bp2.FixAttempts != 1 {
		t.Fatalf("FixAttempts mutated on DB lookup error: %+v", bp2)
	}
}

// WP-2622: Explicit opt-outs (--draft / --no-arm / --skip-review) continue to
// work as requested even though automatic unarmed fallback PRs are gone.
func TestWP2622ExplicitOptOutsStillWork(t *testing.T) {
	a, _, g := firstEnv(t)
	g.heads["wp-1-draft"] = shippedHead
	g.heads["wp-2-skip"] = shippedHead
	t1 := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Draft task", Agent: "claude"})
	t2 := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Skip task", Agent: "claude"})

	// Explicit --draft + --skip-review opens an unarmed draft immediately.
	res1, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-1-draft", Title: t1.Title, Body: "WIP.",
		Issue: t1.Key, For: t1.Key, Draft: true, Review: ShipSkip, Reason: "WIP draft",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res1.Pull == nil {
		t.Fatalf("explicit draft+skip = %+v, %v; want draft PR", res1, err)
	}
	var state1 string
	var armed1 sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT state, armed_at FROM pull_requests WHERE id = ?`, res1.Pull.ID).Scan(&state1, &armed1); err != nil {
		t.Fatal(err)
	}
	if state1 != "draft" || armed1.Valid {
		t.Fatalf("explicit draft+skip: state=%q armed_at=%v, want state='draft' unarmed", state1, armed1)
	}

	// Explicit --skip-review (without --draft) opens immediately with
	// arm_declined=0 so it can be armed cleanly.
	res2, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-2-skip", Title: t2.Title, Body: "Hotfix.",
		Issue: t2.Key, For: t2.Key, Ready: true, Review: ShipSkip, Reason: "urgent hotfix",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res2.Pull == nil || res2.Held != "" {
		t.Fatalf("explicit skip-review = %+v, %v; want immediate PR", res2, err)
	}
	var state2 string
	var declined2 int
	if err := a.s.db.R.QueryRow(`SELECT state, arm_declined FROM pull_requests WHERE id = ?`, res2.Pull.ID).Scan(&state2, &declined2); err != nil {
		t.Fatal(err)
	}
	if state2 == "draft" || declined2 != 0 {
		t.Fatalf("explicit skip-review: state=%q arm_declined=%d, want non-draft with arm_declined=0", state2, declined2)
	}
	if mres, err := a.s.MergePR(a.ctx, a.admin, res2.Pull.ID, MergeInput{WhenReady: true}); err != nil || (!mres.Armed && !mres.Merged) {
		t.Fatalf("MergePR(WhenReady) on explicit skip-review PR = %+v, %v", mres, err)
	}
}

// Audit 6964.19: Waypoint's ship of a cleanly finished round of an ended run
// opens and arms the pull request without opening a run for a session that is
// gone. (The move to In Review still records its closed, sessionless "done"
// run.)
func TestWP2622EndedSessionShipOpensNoPhantomRun(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.mark(r1, "rejected")
	if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !e.heldForCheck(res) {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for the check of my marks.")
	e.endSession()
	e.expireRun(r1)
	runs := func() (n int) {
		t.Helper()
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE ended_at IS NULL OR session_id IS NOT NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := runs()
	e.endCheck(e.box, "done")
	e.s.Wait()
	// The check's end closed the round as done; this ships it.
	if _, err := e.s.advanceRound(e.ctx, r1); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs, want 1", len(e.g.created))
	}
	var armed sql.NullInt64
	if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'wp-1-first' ORDER BY id DESC LIMIT 1`).Scan(&armed); err != nil || !armed.Valid {
		t.Fatalf("PR not armed (%v)", err)
	}
	if after := runs(); after != before {
		t.Fatalf("shipping opened %d runs for the ended session, want 0", after-before)
	}
}

// Audit 6964.24: a fixer job that can't be recorded on its round is cancelled,
// so it never pushes unseen beside a second one.
func TestWP2622PrePRFixerCancelsUnrecordedJob(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Data race on map write")
	e.doneRound(r1)
	e.endSession()
	e.expireRun(r1)
	e.setClock(e.clockNow().Add(time.Minute))
	e.exec(`CREATE TRIGGER nofixid BEFORE UPDATE ON work_log
		WHEN NEW.before_pr != '' AND json_extract(NEW.before_pr, '$.fix_job_id') > 0
		BEGIN SELECT RAISE(ABORT, 'database is busy'); END`)
	if err := e.s.dispatchPrePRFixer(e.ctx, r1, "test"); err == nil {
		t.Fatal("dispatchPrePRFixer returned nil when its job couldn't be recorded")
	}
	var state string
	if err := e.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE source = 'review_fix' ORDER BY id LIMIT 1`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" {
		t.Fatalf("unrecorded fixer job = %q, want cancelled", state)
	}
	e.s.Wait()
}
