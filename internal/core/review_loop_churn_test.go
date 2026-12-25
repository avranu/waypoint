package core

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestPrePRFailsafeCapIs25AndNeverOpensUnarmedPR proves WP-2392's failsafe cap
// invariants:
//   - Hardcoded round/check caps are raised to 25 (emergency failsafe only).
//   - Round 10 (the old cap) continues cleanly to round 11 instead of stopping.
//   - Hitting the 25-round emergency failsafe with standing critical/high
//     defects NEVER opens an unarmed PR: the branch stays pushed, wp ship stays
//     held, and an idempotent human wp request is created (including across
//     retries when in.Decisions > 0).
//   - Hitting the 25-round failsafe with NO standing critical/high defects
//     (capBlocking == 0) still opens cleanly with zero cap escalation request.
func TestPrePRFailsafeCapIs25AndNeverOpensUnarmedPR(t *testing.T) {
	if reviewRoundsCap != 25 {
		t.Fatalf("reviewRoundsCap = %d, want 25", reviewRoundsCap)
	}
	if maxRoundChecks != 25 {
		t.Fatalf("maxRoundChecks = %d, want 25", maxRoundChecks)
	}
	if babysitMaxRounds != 25 {
		t.Fatalf("babysitMaxRounds = %d, want 25", babysitMaxRounds)
	}
	if pipeline.DefaultLoopMaxRounds != 25 {
		t.Fatalf("pipeline.DefaultLoopMaxRounds = %d, want 25", pipeline.DefaultLoopMaxRounds)
	}

	t.Run("round 10 no longer stops at old cap", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r := e.review("Race on state transition")
		e.mark(r, "fixed")
		// Seed 9 earlier rounds so r is round 10 (the old reviewRoundsCap).
		for i := 1; i < 10; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r)
		}
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatalf("ship at round 10: %v", err)
		}
		if res.Pull != nil {
			t.Fatalf("round 10 opened PR prematurely instead of scheduling round 11: %+v", res)
		}
		arm, _, _, _, next := e.decision(r)
		if arm != AgainReview || next == 0 {
			t.Fatalf("round 10 decision arm=%q next=%d, want %q with next round", arm, next, AgainReview)
		}
	})

	t.Run("cap 25 with standing blocking defect keeps branch pushed, opens no PR, escalates once via wp request", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r := e.review("Auth check bypassed on empty token")
		e.mark(r, "fixed")
		for i := 1; i < reviewRoundsCap; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r)
		}
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatalf("ship at failsafe cap: %v", err)
		}
		if res.Pull != nil || len(e.g.created) != 0 {
			t.Fatalf("failsafe cap with standing high defect MUST NOT open an unarmed PR: pull=%+v created=%d", res.Pull, len(e.g.created))
		}
		if !strings.Contains(res.Held, "25-round pre-PR review failsafe cap") || !strings.Contains(res.Held, "did not open an unarmed pull request") {
			t.Fatalf("unexpected held message at cap: %q", res.Held)
		}
		if res.HeldNeedsAgent {
			t.Fatalf("expected idle held at failsafe cap escalation, got HeldNeedsAgent=true")
		}
		arm, _, _, _, next := e.decision(r)
		if arm != AgainCap || next != 0 {
			t.Fatalf("decision arm=%q next=%d, want %q and 0", arm, next, AgainCap)
		}
		var reqCount, reqNum int
		var reqKind, reqTitle, reqBody, reqProj string
		var reqBlocking bool
		err = e.s.db.R.QueryRow(`SELECT count(*), coalesce(min(r.number), 0), coalesce(min(p.key), ''), coalesce(min(r.kind), ''), coalesce(min(r.title), ''), coalesce(min(r.body), ''), coalesce(min(r.blocking), 0)
			FROM requests r LEFT JOIN projects p ON p.id = r.project_id WHERE r.tool_use_id = ?`, fmt.Sprintf("%s%d", reviewCapRequestKey, r)).
			Scan(&reqCount, &reqNum, &reqProj, &reqKind, &reqTitle, &reqBody, &reqBlocking)
		if err != nil || reqCount != 1 {
			t.Fatalf("expected exactly 1 human escalation request, got count=%d err=%v", reqCount, err)
		}
		if reqKind != RequestAction || !reqBlocking || !strings.Contains(reqTitle, "25-round") || !strings.Contains(reqBody, "did NOT open an unarmed pull request") {
			t.Fatalf("unexpected escalation request: kind=%q blocking=%v title=%q body=%q", reqKind, reqBlocking, reqTitle, reqBody)
		}
		wantRef := requestRef(reqProj, reqNum)
		if !strings.Contains(res.Held, wantRef) {
			t.Fatalf("held message did not cite created escalation request ref %q: %q", wantRef, res.Held)
		}
		// Postconditions: halted round transitioned to RoundDone and persisted ship_stop.
		if rd := e.round(r); rd.state != RoundDone {
			t.Fatalf("cap-halted round state = %q, want %q", rd.state, RoundDone)
		}
		if bp := roundBeforePR(e.ctx, e.s.db.R, r); bp == nil || bp.ShipStop == "" {
			t.Fatalf("cap-halted round missing ship_stop: %+v", bp)
		}

		// Retry wp ship (in.Decisions > 0): MUST still refuse to open an unarmed
		// PR and MUST NOT create a duplicate human request!
		res2, err := e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatalf("retry ship at failsafe cap: %v", err)
		}
		if res2.Pull != nil || len(e.g.created) != 0 {
			t.Fatalf("retry at failsafe cap leaked an unarmed PR: pull=%+v created=%d", res2.Pull, len(e.g.created))
		}
		if !strings.Contains(res2.Held, "did not open an unarmed pull request") {
			t.Fatalf("retry held = %q, want no-PR cap message", res2.Held)
		}
		var reqCountAfter int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", reviewCapRequestKey, r)).Scan(&reqCountAfter); err != nil || reqCountAfter != 1 {
			t.Fatalf("retry duplicated escalation request: count=%d err=%v", reqCountAfter, err)
		}
	})

	t.Run("cap 25 with no standing critical/high findings opens cleanly without escalation request", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "moderate", "fixes": "complete"})
		r := e.review("Minor naming suggestion")
		_, au := e.roundAuditRow(r)
		e.exec(`UPDATE code_audit_findings SET severity = 'low' WHERE audit_id = ?`, au.ID)
		e.mark(r, "fixed")
		for i := 1; i < reviewRoundsCap; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r)
		}
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil || res.Held != "" || res.Pull == nil {
			t.Fatalf("cap with low-only finding should open cleanly: res=%+v err=%v", res, err)
		}
		if reqCount := e.capRequests(); reqCount != 0 {
			t.Fatalf("expected 0 cap escalation requests when capBlocking==0, got %d", reqCount)
		}
	})

	t.Run("failed human escalation at cap still refuses unarmed PR, skips ship_stop, and surfaces manual escalation notice", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r := e.review("Critical token verification bypass")
		e.mark(r, "fixed")
		for i := 1; i < reviewRoundsCap; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r)
		}
		// Force CreateRequest to fail so escalateCapRequest returns "".
		e.exec(`CREATE TRIGGER fail_cap_req_4594 BEFORE INSERT ON requests WHEN NEW.tool_use_id LIKE 'auto:review-cap:%' BEGIN SELECT RAISE(ABORT, 'requests unavailable'); END`)
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatalf("ship with failed escalation: %v", err)
		}
		if res.Pull != nil || len(e.g.created) != 0 {
			t.Fatalf("failed escalation at cap must still refuse unarmed PR: pull=%+v created=%d", res.Pull, len(e.g.created))
		}
		if !strings.Contains(res.Held, "Automatic human escalation request could not be filed") {
			t.Fatalf("expected failed-escalation warning in held message, got: %q", res.Held)
		}
		if !strings.Contains(res.Notice, "Manual escalation required") {
			t.Fatalf("expected non-empty fallback notice when escalation fails, got: %q", res.Notice)
		}
		// ship_stop must NOT be set when escalation failed so a retry can still file the request.
		if bp := roundBeforePR(e.ctx, e.s.db.R, r); bp == nil || bp.ShipStop != "" {
			t.Fatalf("expected empty ship_stop when escalation failed, got: %+v", bp)
		}
		// Also verify holdOnly returns an explicit failure notice when reqRef == "".
		bpHold := beforePR{Branch: "wp-1-first", Repo: "acme/app", Project: e.p.Key, facts: &shipFacts{holdOnly: true}}
		_, holdNotice := e.s.finalizeCapHalt(e.ctx, e.ag, &reviewGate{key: e.task.Key, issueID: e.task.ID, taskPID: e.p.ID}, bpHold, r, 1, 1, 0, capLimit{n: reviewRoundsCap}, 1, nil)
		if !strings.Contains(holdNotice, "Automatic human escalation request could not be filed") {
			t.Fatalf("expected holdOnly fallback notice when escalation fails, got: %q", holdNotice)
		}
		// Once requests work again, the next ship asks, and still opens nothing.
		e.exec(`DROP TRIGGER fail_cap_req_4594`)
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil || res.Pull != nil || !strings.Contains(res.Held, "Escalated to a person via request") {
			t.Fatalf("retry once requests work = %+v, %v, want it held and a person asked", res, err)
		}
		if bp := roundBeforePR(e.ctx, e.s.db.R, r); bp == nil || bp.ShipStop == "" {
			t.Fatalf("no ship_stop once a person was asked: %+v", bp)
		}
	})

	t.Run("retry at cap with CapBlocking == 0 falls through and opens PR cleanly", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "moderate", "fixes": "complete"})
		r := e.review("Minor naming suggestion")
		_, au := e.roundAuditRow(r)
		e.exec(`UPDATE code_audit_findings SET severity = 'low' WHERE audit_id = ?`, au.ID)
		e.mark(r, "fixed")
		// Seed a prior AgainCap decision (in.Decisions > 0) with CapBlocking == 0
		// to simulate a retry after a transient CreatePR failure at cap.
		e.exec(`INSERT INTO review_again_decisions(round_id, audit_id, issue_id, project_id, round_index, arm, findings, fixed, rejected, created_at)
			VALUES (?, ?, ?, ?, ?, ?, 1, 1, 0, ?)`, r, au.ID, e.task.ID, e.p.ID, reviewRoundsCap, AgainCap, e.s.nowMS())
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || res.Held != "" || res.Pull == nil {
			t.Fatalf("retry at cap with CapBlocking==0 should open PR cleanly: res=%+v err=%v", res, err)
		}
	})
}

// TestPrePREarlyLoopDiagnosisAndCrossFamilyEscalation proves that well before
// the 25-round emergency failsafe (at round 4+ or on early deterministic churn
// signals), Waypoint:
//  1. Attaches prePRLoopEscalation with a rotated cross-family reviewer target.
//  2. Injects Layer-3 churn policy into the pre-PR reviewer prompt (roundContext).
//  3. Injects Layer-2 architectural diagnosis + chronological finding timeline +
//     cross-family guidance into the session prompt (planFromFindings).
//  4. Rotates the next round's audit to the target model family in auditForRound.
func TestPrePREarlyLoopDiagnosisAndCrossFamilyEscalation(t *testing.T) {
	t.Run("round 4+ triggers architectural diagnosis, reviewer churn policy, and cross-family rotation", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		// Author session runs Claude; earlier rounds were reviewed by Grok.
		e.exec(`UPDATE agent_sessions SET model = 'claude-sonnet-5-5' WHERE id = ?`, e.ag.Session)

		r3 := e.review("Unclosed transaction on retry path")
		_, au3 := e.roundAuditRow(r3)
		e.exec(`UPDATE code_audits SET model = 'cursor/grok-4.7-high' WHERE id = ?`, au3.ID)
		e.exec(`UPDATE code_audit_findings SET path = 'internal/sync.go', line = 42 WHERE audit_id = ?`, au3.ID)

		// Seed rounds 1 and 2 in the same loop (also reviewed by Grok on different files).
		for i, file := range []string{"internal/a.go", "internal/b.go"} {
			rID := int64(-(i + 1))
			aRes, err := e.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, base, title, instructions, models, model, status, purpose, created_at, finished_at)
				SELECT project_id, forge_id, owner_id, repo, target, ref, base, title, instructions, models, 'cursor/grok-4.7-high', 'done', ?, created_at, finished_at
				FROM code_audits WHERE id = ?`, AuditReview, au3.ID)
			if err != nil {
				t.Fatal(err)
			}
			aID, _ := aRes.LastInsertId()
			e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state, note)
				VALUES (?, 1, ?, ?, 'high', ?, 'Problem detail', 'fixed', 'Fixed')`,
				aID, file, 20+i*10, fmt.Sprintf("Round %d defect", i+1))
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, audit_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, ?, before_pr FROM work_log WHERE id = ?`,
				rID, aID, r3)
		}

		e.mark(r3, "fixed")
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil || res.Pull != nil {
			t.Fatalf("round 3 ship should schedule round 4: res=%+v err=%v", res, err)
		}
		_, _, _, _, r4 := e.decision(r3)
		if r4 == 0 {
			t.Fatal("expected round 4 scheduled")
		}
		var r3Body string
		if err := e.s.db.R.QueryRow(`SELECT body FROM work_log WHERE id = ?`, r3).Scan(&r3Body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r3Body, "Early loop diagnosis triggered") || !strings.Contains(r3Body, "cross-family rotation scheduled for") {
			t.Fatalf("expected early loop-breaking + cross-family rotation in r3 work_log body, got: %q", r3Body)
		}
		bp4 := roundBeforePR(e.ctx, e.s.db.R, r4)
		if bp4 == nil || bp4.LoopEscalation == nil || !bp4.LoopEscalation.Tripped {
			t.Fatalf("expected LoopEscalation tripped on round 4 before_pr, got %+v", bp4)
		}
		if bp4.LoopEscalation.EscalatedAtRound != 4 {
			t.Fatalf("EscalatedAtRound = %d, want 4", bp4.LoopEscalation.EscalatedAtRound)
		}
		if bp4.LoopEscalation.TargetFamily == "" || bp4.LoopEscalation.TargetFamily == "claude" || bp4.LoopEscalation.TargetFamily == "grok" {
			t.Fatalf("expected cross-family rotation away from author (claude) and prior reviewer (grok), got %q", bp4.LoopEscalation.TargetFamily)
		}

		// Layer 3: roundContext for round 4 MUST include the pre-PR churn policy.
		rc := e.s.roundContext(e.ctx, e.round(r4))
		for _, want := range []string{
			"Pre-PR review loop churn alert (round 4",
			"STOP emitting incremental low-severity / P3 nit counterexamples",
			"architectural finding",
		} {
			if !strings.Contains(rc, want) {
				t.Errorf("round 4 roundContext missing %q:\n%s", want, rc)
			}
		}

		// Layer 2: when round 4's audit finishes with findings, planFromFindings
		// MUST inject PRE-PR LOOP DIAGNOSIS & ARCHITECTURAL ESCALATION + timeline +
		// cross-family guidance into the session's prompt!
		e.tick(61 * time.Second)
		e.endAudit(e.box, "done", "Still racing on state update")
		e.tick(time.Second)
		var prompt string
		if err := e.s.db.R.QueryRow(`SELECT prompt FROM work_log WHERE id = ?`, r4).Scan(&prompt); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"PRE-PR LOOP DIAGNOSIS & ARCHITECTURAL ESCALATION (Round 4)",
			"Cross-family escalation:",
			"Chronological finding timeline",
			"internal/sync.go:42",
		} {
			if !strings.Contains(prompt, want) {
				t.Errorf("round 4 session prompt missing %q:\n%s", want, prompt)
			}
		}
	})

	t.Run("early regex/heuristic churn trips before round 4 (at round 2 -> 3)", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		r2 := e.review("Heuristic regex misses multiline input")
		_, au2 := e.roundAuditRow(r2)
		e.exec(`UPDATE code_audit_findings SET path = 'internal/parse.go', line = 30, problem = 'regexp.MustCompile pattern drops trailing quotes' WHERE audit_id = ?`, au2.ID)

		// Seed only 1 earlier round (round 1) hitting a regex finding on the same file.
		aRes, err := e.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, base, title, instructions, models, model, status, purpose, created_at, finished_at)
			SELECT project_id, forge_id, owner_id, repo, target, ref, base, title, instructions, models, 'cursor/grok-4.7-high', 'done', ?, created_at, finished_at
			FROM code_audits WHERE id = ?`, AuditReview, au2.ID)
		if err != nil {
			t.Fatal(err)
		}
		aID, _ := aRes.LastInsertId()
		e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state, note)
			VALUES (?, 1, 'internal/parse.go', 28, 'high', 'Regex fails on escaped backslash', 'regexp.MustCompile pattern fails on backslash', 'fixed', 'Patched regex')`, aID)
		e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, audit_id, before_pr)
			SELECT -1, issue_id, 'review', 'done', '', created_at, updated_at, run_id, ?, before_pr FROM work_log WHERE id = ?`, aID, r2)

		e.mark(r2, "fixed")
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil || res.Pull != nil {
			t.Fatalf("round 2 ship should schedule round 3: res=%+v err=%v", res, err)
		}
		_, _, _, _, r3 := e.decision(r2)
		if r3 == 0 {
			t.Fatal("expected round 3 scheduled")
		}
		bp3 := roundBeforePR(e.ctx, e.s.db.R, r3)
		if bp3 == nil || bp3.LoopEscalation == nil || !bp3.LoopEscalation.Tripped {
			t.Fatalf("expected heuristic-churn to trip escalation before round 4, got %+v", bp3)
		}
		foundHeuristic := false
		for _, reason := range bp3.LoopEscalation.Reasons {
			if strings.Contains(reason, "heuristic-churn") {
				foundHeuristic = true
			}
		}
		if !foundHeuristic {
			t.Fatalf("expected heuristic-churn reason in LoopEscalation, got %+v", bp3.LoopEscalation.Reasons)
		}
	})

	t.Run("intra-round mark-check spin counts only disputed checks (ignores clean checks) and injects guidance at 3+", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
		r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Auth bypass")
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 1 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 0"}); err != nil {
			t.Fatal(err)
		}
		// Seed two clean AuditDone check audits (0 findings) on r1 to prove clean
		// checks do NOT inflate the disputed-check spin counter (Audit #4594.5).
		for c := 1; c <= 2; c++ {
			e.exec(`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, base, title, instructions, models, model, status, purpose, request_key, created_at, finished_at)
				SELECT project_id, forge_id, owner_id, repo, target, ref, base, 'Clean check', instructions, models, model, 'done', ?, ?, created_at, finished_at
				FROM code_audits WHERE id = ?`, AuditCheck, fmt.Sprintf(checkAuditKey+":clean%d", r1, c), sonnetID)
		}
		var lastCheckID int64
		for i := 1; i <= checkSpinDiagnosisCount; i++ {
			sha := fmt.Sprintf("%07d%033d", i+1, i)
			e.g.tips = map[string]string{"wp-1-first": sha}
			e.g.heads = map[string]string{"wp-1-first": sha}
			e.setClock(e.clockNow().Add(2 * time.Second))
			res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
				in.HeadSHA = sha
				in.HeadTime = e.clockNow().Unix()
			})
			if err != nil || !strings.Contains(res.Held, "checking") {
				t.Fatalf("check %d ship = %+v, %v", i, res, err)
			}
			e.s.Wait()
			chk := e.poll(e.admin, e.box, RunnerPoll{})
			if chk.Job == nil {
				t.Fatalf("expected check %d job", i)
			}
			e.finishAuditAtSHA(chk.Job, sha, "high", fmt.Sprintf("[%d.1] Fix %d incomplete", sonnetID, i))
			e.s.Wait()
			if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE purpose = ? ORDER BY id DESC LIMIT 1`, AuditCheck).Scan(&lastCheckID); err != nil {
				t.Fatal(err)
			}
			// Ship while the disputed finding is still open: disputes 1 and 2 must
			// NOT trigger Loop diagnosis (even with 2 clean checks already done), and
			// dispute 3 MUST trigger it with exact count 3 (Audit #4594.5, #4594.15).
			resDisp, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
				in.HeadSHA = sha
				in.HeadTime = e.clockNow().Unix()
			})
			if err != nil {
				t.Fatalf("ship with disputed check #%d: %v", i, err)
			}
			if i < checkSpinDiagnosisCount {
				if strings.Contains(resDisp.Held, "Loop diagnosis:") {
					t.Fatalf("dispute #%d (with 2 clean checks) should not trigger Loop diagnosis yet: %q", i, resDisp.Held)
				}
				cf, err := e.s.GetAudit(e.ctx, e.admin, lastCheckID)
				if err != nil || len(cf.Findings) != 1 {
					t.Fatalf("check %d findings = %+v, %v", i, cf, err)
				}
				e.setClock(e.clockNow().Add(2 * time.Second))
				if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{cf.Findings[0].ID}, State: "fixed", Note: fmt.Sprintf("Fix %d", i)}); err != nil {
					t.Fatal(err)
				}
			} else if !strings.Contains(resDisp.Held, "Loop diagnosis:") || !strings.Contains(resDisp.Held, "disputed fixes 3 times") {
				t.Fatalf("expected intra-round spin diagnosis guidance (count 3) in held text, got: %q", resDisp.Held)
			}
		}
	})

	t.Run("auditForRound rotates target_family and elevates bar on escalated round", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		taskGateway(t, e.s)
		// Schedule a round and stamp LoopEscalation targeting gemini.
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		e.stopWith("Pushed.")
		roundID := e.step().reviewID.Int64
		bp := roundBeforePR(e.ctx, e.s.db.R, roundID)
		if bp == nil {
			t.Fatal("missing before_pr")
		}
		bp.LoopEscalation = &prePRLoopEscalation{
			Tripped:          true,
			Reasons:          []string{"long review loop: review loop reached round 4"},
			TargetFamily:     "gemini",
			PreviousFamilies: []string{"grok"},
			EscalatedAtRound: 4,
		}
		st := &stepRow{userID: e.admin.User.ID, projectID: e.p.ID, sessionID: e.ag.Session}
		aid, err := e.s.auditForRound(e.ctx, st, e.round(roundID), bp, reviewAuditKey)
		if err != nil || aid == 0 {
			t.Fatalf("auditForRound = %d, %v", aid, err)
		}
		var targetFam, weakest string
		if err := e.s.db.R.QueryRow(`SELECT coalesce(target_family, ''), coalesce(weakest, '') FROM code_audits WHERE id = ?`, aid).Scan(&targetFam, &weakest); err != nil {
			t.Fatal(err)
		}
		if targetFam != "gemini" {
			t.Fatalf("rotated audit target_family = %q, want %q", targetFam, "gemini")
		}
		if weakest == "" || weakest == reviewFloorBar {
			t.Fatalf("expected escalated audit weakest bar elevated above floor, got %q", weakest)
		}
	})

	t.Run("an unroutable escalation target keeps its plan, says it didn't run, and rotates on a retry", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		setGemini := func(target string) {
			t.Helper()
			if _, err := e.s.SavePipeline(e.ctx, e.admin, e.p.Key, "", pipeline.SaveOverrideInput{
				Overrides: pipeline.ConfigOverride{MultiModel: &pipeline.MultiModelOverride{
					FamilyTargets: map[string]*string{"gemini": &target},
				}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Gemini goes to a CLI runner model no online runner provides.
		setGemini("cursor/grok-4")
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		e.stopWith("Pushed.")
		roundID := e.step().reviewID.Int64
		e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.loop_escalation', json('{"tripped":true,"target_family":"gemini","previous_families":["grok"],"escalated_at_round":4}')) WHERE id = ?`, roundID)
		st := &stepRow{userID: e.admin.User.ID, projectID: e.p.ID, sessionID: e.ag.Session}
		launch := func() (int64, string) {
			t.Helper()
			bp := roundBeforePR(e.ctx, e.s.db.R, roundID)
			if bp == nil || bp.LoopEscalation == nil || bp.LoopEscalation.TargetFamily != "gemini" {
				t.Fatalf("the escalation's planned target is gone: %+v", bp)
			}
			aid, err := e.s.auditForRound(e.ctx, st, e.round(roundID), bp, reviewAuditKey)
			if err != nil || aid == 0 {
				t.Fatalf("auditForRound = %d, %v", aid, err)
			}
			var fam string
			if err := e.s.db.R.QueryRow(`SELECT coalesce(target_family, '') FROM code_audits WHERE id = ?`, aid).Scan(&fam); err != nil {
				t.Fatal(err)
			}
			return aid, fam
		}
		aid, fam := launch()
		if fam == "gemini" {
			t.Fatalf("the unroutable gemini target was assigned")
		}
		// The prompt says what the round's audit did: gemini was planned and
		// didn't run, and no family nothing ran on is suggested.
		e.exec(`UPDATE work_log SET audit_id = ? WHERE id = ?`, aid, roundID)
		e.exec(`UPDATE code_audits SET status = 'done', finished_at = ? WHERE id = ?`, e.s.nowMS(), aid)
		e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state) VALUES (?, 1, 'internal/a.go', 10, 'high', 'Still racing', 'Problem', 'open')`, aid)
		aRow, err := e.s.GetAudit(e.ctx, e.admin, aid)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := e.s.planFromFindings(e.ctx, e.round(roundID), aRow, roundBeforePR(e.ctx, e.s.db.R, roundID), e.s.nowMS())
		if err != nil {
			t.Fatalf("planFromFindings: %v", err)
		}
		if strings.Contains(plan.prompt, "Waypoint rotated") || strings.Contains(strings.ToLower(plan.prompt), "consider consulting") {
			t.Fatalf("prompt claims a rotation or suggests a family:\n%s", plan.prompt)
		}
		if !strings.Contains(plan.prompt, "planned to rotate this round's review to the gemini model family, but it didn't run there") {
			t.Fatalf("prompt doesn't say the planned rotation didn't run:\n%s", plan.prompt)
		}
		// The route comes back and the audit is launched again (a retry
		// renames the old one's key): it runs on the planned family.
		e.exec(`UPDATE code_audits SET status = 'failed', request_key = request_key || ':rerun:' || id WHERE id = ?`, aid)
		e.exec(`DELETE FROM code_audit_findings WHERE audit_id = ?`, aid)
		taskGateway(t, e.s)
		setGemini("gateway/audit")
		if _, fam = launch(); fam != "gemini" {
			t.Fatalf("retried audit ran on %q, want the planned gemini", fam)
		}
	})

	t.Run("selectCrossFamilyEscalation respects paused claudeGate and offline routes", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		// With paused claudeGate and active gateway, claude must be excluded and another runnable family picked.
		fam, runnable := e.s.selectCrossFamilyEscalation(e.ctx, e.admin.User.ID, e.p.ID, "acme/app", "grok-4", []string{"grok"}, claudeGate{why: "paused", hard: true})
		if !runnable || fam == "claude" || fam == "grok" || fam == "" {
			t.Fatalf("with paused claudeGate + gateway: got fam=%q runnable=%v, want runnable non-claude/non-grok", fam, runnable)
		}

		// With gateway disabled and all runners offline: runnable must be false (advisory hint only).
		e.exec(`DELETE FROM server_settings WHERE key = ?`, settingGatewayProvider)
		e.s.LLM = nil
		e.exec(`UPDATE runners SET last_seen_at = 0`)
		fam, runnable = e.s.selectCrossFamilyEscalation(e.ctx, e.admin.User.ID, e.p.ID, "acme/app", "claude-sonnet-5-5", []string{"grok"}, claudeGate{why: "paused", hard: true})
		if runnable {
			t.Fatalf("expected runnable=false when gateway unavailable and runners offline, got fam=%q runnable=true", fam)
		}
		if fam == "claude" || fam == "grok" || fam == "" {
			t.Fatalf("expected non-claude/non-grok advisory family, got %q", fam)
		}
	})

	t.Run("councilRunsForRound checkpoints escalated loops without multiplying every intermediate round", func(t *testing.T) {
		mm := pipeline.MultiModelConfig{
			Enabled:        true,
			Families:       []string{"grok", "gemini", "claude"},
			TriggerStakes:  []string{"high", "elevated"},
			FirstRoundOnly: true,
		}
		// at is the record of a loop's round, whose first escalated one was first.
		at := func(round, first int) *beforePR {
			return &beforePR{LoopEscalation: &prePRLoopEscalation{Tripped: true, EscalatedAtRound: round, FirstAtRound: first}}
		}
		for _, c := range []struct {
			name         string
			round, first int
			want         bool
		}{
			{"first trip at 2", 2, 2, true},
			{"first trip at 3", 3, 3, true},
			{"first trip at 4", 4, 4, true},
			{"first trip past 4", 5, 5, true},
			{"round 3 after a trip at 2", 3, 2, false},
			{"round 4 after a trip at 2", 4, 2, true},
			{"round 4 after a trip at 3", 4, 3, true},
			{"round 5 after a trip at 4", 5, 4, false},
			{"round 6 after a trip at 4", 6, 4, false},
			{"round 7 after a trip at 4", 7, 4, false},
			{"round 8 after a trip at 4", 8, 4, true},
			{"round 8 after a trip at 5", 8, 5, true},
			{"round 9 after a trip at 2", 9, 2, false},
		} {
			// The run's own count is the loop's, and then is ahead of it, as
			// when the run had an earlier loop: the loop's decides.
			for _, runRound := range []int{c.round, c.round + 1, c.round + 3} {
				if got := councilRunsForRound(mm, StakesHigh, runRound, at(c.round, c.first)); got != c.want {
					t.Errorf("%s, round %d of its run: council = %v, want %v", c.name, runRound, got, c.want)
				}
			}
			if councilRunsForRound(mm, StakesNormal, c.round, at(c.round, c.first)) {
				t.Errorf("%s: council ran at stakes outside TriggerStakes", c.name)
			}
		}
		if councilRunsForRound(mm, StakesHigh, 4, &beforePR{}) || councilRunsForRound(mm, StakesHigh, 4, nil) {
			t.Error("council ran on a later round of a loop that wasn't escalated")
		}
	})

	t.Run("clearShip resets LoopEscalation for a fresh round", func(t *testing.T) {
		bp := beforePR{
			Branch:         "wp-1-first",
			CapBlocking:    2,
			LoopEscalation: &prePRLoopEscalation{Tripped: true, TargetFamily: "gemini", EscalatedAtRound: 4},
		}
		bp.clearShip()
		if bp.LoopEscalation != nil {
			t.Fatalf("expected clearShip to reset LoopEscalation, got %+v", bp.LoopEscalation)
		}
	})
}

// seedRounds puts n finished rounds before round r in its loop.
func (e *loopEnv) seedRounds(r int64, n int) {
	e.t.Helper()
	for i := 1; i <= n; i++ {
		e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
			SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r)
	}
}

// capRequests counts what was asked of a person about a review loop's cap.
func (e *loopEnv) capRequests() (n int) {
	e.t.Helper()
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, reviewCapRequestKey+"%").Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// An agent's ship can't get past the failsafe cap by not asking for the
// review: the round at the cap was never decided when its first ship skips
// the review, so nothing else would hold it or its pull request (Audit
// #4607.1). A person's ship opens what it likes.
func TestCapHoldsShipsThatSkipTheReview(t *testing.T) {
	atCap := func(t *testing.T) (*loopEnv, int64) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r := e.review("Auth check bypassed on empty token")
		e.mark(r, "fixed")
		e.seedRounds(r, reviewRoundsCap-1)
		return e, r
	}
	skip := func(in *OpenPRInput) { in.Reason = "The review has gone on long enough." }
	held := func(t *testing.T, e *loopEnv, res *OpenPRResult, err error) {
		t.Helper()
		if err != nil || res.Pull != nil || len(e.g.created) != 0 || !strings.Contains(res.Held, "25-round pre-PR review failsafe cap") {
			t.Fatalf("ship at the cap = %+v, %v (%d opened), want it held", res, err, len(e.g.created))
		}
		if res.HeldNeedsAgent {
			t.Error("the hold waits on a person, not on the agent")
		}
		if n := e.capRequests(); n != 1 {
			t.Errorf("%d requests ask a person about the cap, want 1", n)
		}
	}
	t.Run("the first ship at the cap, and the next", func(t *testing.T) {
		e, _ := atCap(t)
		res, err := e.ship(e.task.Key, ShipSkip, skip)
		held(t, e, res, err)
		res, err = e.ship(e.task.Key, ShipSkip, skip)
		held(t, e, res, err)
	})
	t.Run("a round short of the cap", func(t *testing.T) {
		e, _ := atCap(t)
		e.exec(`DELETE FROM work_log WHERE id = -1`)
		if res, err := e.ship(e.task.Key, ShipSkip, skip); err != nil || res.Pull == nil {
			t.Fatalf("ship = %+v, %v, want it opened", res, err)
		}
	})
	t.Run("only low findings at the cap", func(t *testing.T) {
		e, r := atCap(t)
		_, au := e.roundAuditRow(r)
		e.exec(`UPDATE code_audit_findings SET severity = 'low' WHERE audit_id = ?`, au.ID)
		if res, err := e.ship(e.task.Key, ShipSkip, skip); err != nil || res.Pull == nil || e.capRequests() != 0 {
			t.Fatalf("ship = %+v, %v, %d requests, want it opened and nobody asked", res, err, e.capRequests())
		}
	})
	t.Run("reviews turned off meanwhile", func(t *testing.T) {
		e, _ := atCap(t)
		if _, err := e.s.SetAutopilot(e.ctx, e.admin, e.p.Key, AutopilotSettingInput{Merge: true, Limits: AutopilotLimits{Review: ptrOf(false)}}); err != nil {
			t.Fatal(err)
		}
		res, err := e.ship(e.task.Key, ShipAuto)
		held(t, e, res, err)
	})
	t.Run("a person's ship", func(t *testing.T) {
		e, _ := atCap(t)
		res, err := e.s.OpenPullRequest(e.ctx, e.admin, OpenPRInput{Project: e.p.Key, Repo: "acme/app", Head: "wp-1-first", Title: "First", Issue: e.task.Key, For: e.task.Key,
			Ready: true, Review: ShipSkip, Reason: "I read it.", HeadSHA: shippedHead, HeadTime: shippedHeadTime})
		if err != nil || res.Pull == nil {
			t.Fatalf("person's ship = %+v, %v, want it opened", res, err)
		}
	})
	t.Run("the branch's later pull request was merged", func(t *testing.T) {
		e, r := atCap(t)
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Pull != nil {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		if arm, _, _, _, _ := e.decision(r); arm != AgainCap {
			t.Fatalf("arm = %q", arm)
		}
		res, err := e.ship(e.task.Key, ShipSkip, skip)
		held(t, e, res, err)
		_, au := e.roundAuditRow(r)
		now := e.clockNow().UnixMilli()
		e.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, created_at, updated_at)
			SELECT forge_id, 'acme/app', 404, 'By hand', 'https://git.example/acme/app/pull/404', 'merged', 'wp-1-first', 'main', ?, ?, ? FROM code_audits WHERE id = ?`, shippedHead, now, now, au.ID)
		if res, err := e.ship(e.task.Key, ShipSkip, skip); err != nil || res.Pull == nil {
			t.Fatalf("ship after the merge = %+v, %v, want it opened", res, err)
		}
	})
}

// The cap on checks of one round's marks holds as the round cap does: the
// last fix of a high finding is one nothing will check (Audit #4593.5). With
// only low ones the pull request still opens, unarmed (uncheckedPostCheckPR).
func TestCheckCapHoldsStandingBlockingFindings(t *testing.T) {
	for _, decided := range []bool{false, true} {
		t.Run(fmt.Sprintf("decided before=%v", decided), func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
			r, _, auditID := e.sonnetWinsRound(lineageSHA1, "high", "Auth bypass")
			e.exec(`UPDATE code_audit_findings SET state = 'fixed' WHERE audit_id = ?`, auditID)
			for c := 1; c <= maxRoundChecks; c++ {
				res, err := e.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, base, to_sha, title, instructions, models, model, status, purpose, request_key, created_at, finished_at)
					SELECT project_id, forge_id, owner_id, repo, target, ref, base, ?, 'Check', instructions, models, model, 'done', ?, ?, created_at, finished_at FROM code_audits WHERE id = ?`,
					fmt.Sprintf("%040d", c), AuditCheck, fmt.Sprintf(checkAuditKey, r)+fmt.Sprintf(":%d", c), auditID)
				if err != nil {
					t.Fatal(err)
				}
				id, _ := res.LastInsertId()
				e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state) VALUES (?, 1, 'internal/a.go', 1, 'high', ?, 'Still open', 'fixed')`,
					id, fmt.Sprintf("[%d.1] Fix %d incomplete", auditID, c))
			}
			if decided {
				e.exec(`INSERT INTO review_again_decisions(round_id, audit_id, issue_id, project_id, round_index, arm, findings, fixed, rejected, created_at)
					VALUES (?, ?, ?, ?, 1, ?, 1, 1, 0, ?)`, r, auditID, e.task.ID, e.p.ID, AgainEnough, e.s.nowMS())
			}
			e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
			e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
			e.setClock(e.clockNow().Add(time.Minute))
			for try := 1; try <= 2; try++ {
				res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) { in.HeadSHA, in.HeadTime = lineageSHA2, e.clockNow().Unix() })
				if err != nil || res.Pull != nil || len(e.g.created) != 0 || !strings.Contains(res.Held, "25-check failsafe cap") {
					t.Fatalf("ship %d past the last check = %+v, %v, want it held at the check cap", try, res, err)
				}
			}
			if arm, index, _, _, next := e.decision(r); arm != AgainCap || index != 1 || next != 0 {
				t.Errorf("decision = %s at round %d, next %d; want %s at 1, none", arm, index, next, AgainCap)
			}
			if bp := roundBeforePR(e.ctx, e.s.db.R, r); bp == nil || bp.CapBlocking == 0 {
				t.Errorf("no blocking findings recorded: %+v", bp)
			}
			if n := e.capRequests(); n != 1 {
				t.Errorf("%d requests ask a person, want 1", n)
			}
		})
	}
}

// A hold that could ask no one doesn't tell the agent to wait for an answer.
func TestCapHeldMessageWithoutARequest(t *testing.T) {
	asked := capHeldMessage("WP-1", "b", capLimit{n: 25}, 1, "R-7", nil)
	if !strings.Contains(asked, "R-7") || !strings.Contains(asked, "Wait for their guidance") {
		t.Errorf("asked: %q", asked)
	}
	alone := capHeldMessage("WP-1", "b", capLimit{n: 25}, 1, "", nil)
	if strings.Contains(alone, "Wait for their guidance") || !strings.Contains(alone, "No one was asked yet") {
		t.Errorf("not asked: %q", alone)
	}
}

// What the next round's reviewer is told and which model it is must be what
// happens.
func TestLoopEscalationSaysWhatRan(t *testing.T) {
	// trip runs a round whose ship schedules an escalated one, and returns
	// that round's record.
	trip := func(t *testing.T, e *loopEnv, titles ...string) *beforePR {
		t.Helper()
		r := e.review(titles...)
		marks := make([]string, len(titles))
		for i := range marks {
			marks[i] = "fixed"
		}
		e.mark(r, marks...)
		e.seedRounds(r, 3)
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Pull != nil {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		_, _, _, _, next := e.decision(r)
		bp := roundBeforePR(e.ctx, e.s.db.R, next)
		if next == 0 || bp == nil || bp.LoopEscalation == nil || !bp.LoopEscalation.Tripped {
			t.Fatalf("round %d wasn't escalated: %+v", next, bp)
		}
		return bp
	}

	t.Run("a reviewer the person named isn't rotated", func(t *testing.T) {
		for _, c := range []struct {
			model   string
			rotates bool
		}{{ReviewModelAuto, true}, {ReviewModelSession, false}} {
			e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
			taskGateway(t, e.s)
			r := e.review("Unclosed transaction on retry path")
			e.mark(r, "fixed")
			e.seedRounds(r, 3)
			if _, err := e.s.SetAutopilot(e.ctx, e.admin, e.p.Key, AutopilotSettingInput{Merge: true,
				Limits: AutopilotLimits{Review: ptrOf(true), SpacingMinutes: ptrOf(120), ReviewModel: ptrOf(c.model)}}); err != nil {
				t.Fatal(err)
			}
			if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Pull != nil {
				t.Fatalf("%s: ship = %+v, %v", c.model, res, err)
			}
			_, _, _, _, next := e.decision(r)
			bp := roundBeforePR(e.ctx, e.s.db.R, next)
			if bp == nil || bp.LoopEscalation == nil {
				t.Fatalf("%s: round not escalated: %+v", c.model, bp)
			}
			if got := bp.LoopEscalation.TargetFamily != ""; got != c.rotates {
				t.Errorf("%s: target family %q, want one: %v", c.model, bp.LoopEscalation.TargetFamily, c.rotates)
			}
		}
	})

	t.Run("the first escalated round is carried on", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		bp := trip(t, e, "Unclosed transaction on retry path")
		if bp.LoopEscalation.EscalatedAtRound != 5 || bp.LoopEscalation.FirstAtRound != 5 {
			t.Errorf("first trip: %+v, want round 5, first 5", bp.LoopEscalation)
		}
		e = newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		r := e.review("Unclosed transaction on retry path")
		e.mark(r, "fixed")
		e.seedRounds(r, 3)
		e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.loop_escalation', json('{"tripped":true,"escalated_at_round":2,"first_at_round":2}')) WHERE id = -2`)
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Pull != nil {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		_, _, _, _, next := e.decision(r)
		if bp := roundBeforePR(e.ctx, e.s.db.R, next); bp == nil || bp.LoopEscalation == nil || bp.LoopEscalation.EscalatedAtRound != 5 || bp.LoopEscalation.FirstAtRound != 2 {
			t.Errorf("later trip: %+v, want round 5, first 2", bp)
		}
	})

	t.Run("a restarted round isn't counted", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		r := e.review("Unclosed transaction on retry path")
		_, au := e.roundAuditRow(r)
		e.seedRounds(r, 2)
		// Both earlier rounds have an audit; one was restarted, so r is the
		// loop's second round and the one after it the third.
		e.exec(`UPDATE work_log SET audit_id = ? WHERE id IN (-1, -2)`, au.ID)
		e.exec(`UPDATE work_log SET state = ?, reason = ? WHERE id = -2`, RoundInterrupted, roundRestarted)
		churn, err := e.s.loadPrePRLoopChurn(e.ctx, r, e.round(r).runID.Int64, true, nil, 0)
		if err != nil || churn == nil || churn.roundIndex != 2 {
			t.Fatalf("churn = %+v, %v, want round 2", churn, err)
		}
	})

	t.Run("no rotation to the author's or the last reviewer's family", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		taskGateway(t, e.s)
		fams := []string{"grok", "claude"}
		if _, err := e.s.SavePipeline(e.ctx, e.admin, e.p.Key, "", pipeline.SaveOverrideInput{
			Overrides: pipeline.ConfigOverride{MultiModel: &pipeline.MultiModelOverride{Families: &fams}},
		}); err != nil {
			t.Fatal(err)
		}
		if fam, runnable := e.s.selectCrossFamilyEscalation(e.ctx, e.admin.User.ID, e.p.ID, "acme/app", "claude-sonnet-5-5", []string{"gemini", "grok"}, claudeGate{}); fam != "" || runnable {
			t.Errorf("rotates to %q (runnable %v), want none", fam, runnable)
		}
	})

	t.Run("the prompt goes by the audit that ran", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		r := e.review("Unclosed transaction on retry path")
		for _, ran := range []string{"", "grok", "gemini"} {
			e.exec(`UPDATE code_audits SET target_family = ? WHERE request_key = ?`, ran, fmt.Sprintf(reviewAuditKey, r))
			if got := e.s.roundReviewFamily(e.ctx, r); got != ran {
				t.Errorf("round's review family = %q, want %q", got, ran)
			}
		}
		prior := []string{"grok", "grok", "openai"}
		for _, c := range []struct {
			planned, ran string
			want, not    []string
		}{
			{"gemini", "gemini", []string{"rotated this round's review to the gemini model family (distinct from author family claude)", "[grok, openai]"}, []string{"didn't run"}},
			{"gemini", "", []string{"planned to rotate this round's review to the gemini model family, but it didn't run there"}, []string{"rotated this"}},
			{"gemini", "grok", []string{"but it didn't run there"}, []string{"rotated this"}},
			// No plan: only the families that ran are named, none suggested.
			{"", "", []string{"[grok, openai]", "consult a different model family"}, []string{"gemini", "rotate", "mistral", "consider"}},
			{"", "grok", []string{"[grok, openai]"}, []string{"rotate", "consider"}},
		} {
			hint := formatCrossFamilyHint(c.planned, c.ran, "claude", prior)
			for _, w := range c.want {
				if !strings.Contains(hint, w) {
					t.Errorf("planned %q, ran %q: hint lacks %q: %s", c.planned, c.ran, w, hint)
				}
			}
			for _, n := range c.not {
				if strings.Contains(hint, n) {
					t.Errorf("planned %q, ran %q: hint has %q: %s", c.planned, c.ran, n, hint)
				}
			}
		}
	})
}
