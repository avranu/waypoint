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
		var reqCount int
		var reqKind, reqTitle, reqBody string
		var reqBlocking bool
		err = e.s.db.R.QueryRow(`SELECT count(*), coalesce(min(kind), ''), coalesce(min(title), ''), coalesce(min(body), ''), coalesce(min(blocking), 0)
			FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", reviewCapRequestKey, r)).
			Scan(&reqCount, &reqKind, &reqTitle, &reqBody, &reqBlocking)
		if err != nil || reqCount != 1 {
			t.Fatalf("expected exactly 1 human escalation request, got count=%d err=%v", reqCount, err)
		}
		if reqKind != RequestAction || !reqBlocking || !strings.Contains(reqTitle, "25-round") || !strings.Contains(reqBody, "did NOT open an unarmed pull request") {
			t.Fatalf("unexpected escalation request: kind=%q blocking=%v title=%q body=%q", reqKind, reqBlocking, reqTitle, reqBody)
		}
		if !strings.Contains(res.Held, ":R-") && !strings.Contains(res.Held, "R-") {
			t.Fatalf("held message did not cite escalation request ref: %q", res.Held)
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
		var reqCount int
		_ = e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, reviewCapRequestKey+"%").Scan(&reqCount)
		if reqCount != 0 {
			t.Fatalf("expected 0 cap escalation requests when capBlocking==0, got %d", reqCount)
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
		if !strings.Contains(r3Body, "Early loop diagnosis triggered") || !strings.Contains(r3Body, "cross-family rotation to") {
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

	t.Run("intra-round mark-check spin injects root-cause guidance at check 3+ before cap 25", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
		r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Auth bypass")
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 1 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 0"}); err != nil {
			t.Fatal(err)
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
			if i < checkSpinDiagnosisCount {
				cf, err := e.s.GetAudit(e.ctx, e.admin, lastCheckID)
				if err != nil || len(cf.Findings) != 1 {
					t.Fatalf("check %d findings = %+v, %v", i, cf, err)
				}
				e.setClock(e.clockNow().Add(2 * time.Second))
				if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{cf.Findings[0].ID}, State: "fixed", Note: fmt.Sprintf("Fix %d", i)}); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Shipping while check #3's disputed finding is still open MUST surface
		// intra-round loop diagnosis guidance (long before maxRoundChecks=25)!
		res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = fmt.Sprintf("%07d%033d", checkSpinDiagnosisCount+1, checkSpinDiagnosisCount)
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil {
			t.Fatalf("ship with disputed check #3: %v", err)
		}
		if !strings.Contains(res.Held, "Loop diagnosis: mark verification has already disputed fixes 3 times") {
			t.Fatalf("expected intra-round spin diagnosis guidance in held text, got: %q", res.Held)
		}
		_ = r1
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

	t.Run("selectCrossFamilyEscalation respects paused claudeGate and offline routes", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		// With paused claudeGate and active gateway, claude must be excluded and another runnable family picked.
		fam, runnable, hint := e.s.selectCrossFamilyEscalation(e.ctx, e.admin.User.ID, e.p.ID, "acme/app", "grok-4", []string{"grok"}, claudeGate{why: "paused", hard: true})
		if !runnable || fam == "claude" || fam == "grok" || fam == "" {
			t.Fatalf("with paused claudeGate + gateway: got fam=%q runnable=%v, want runnable non-claude/non-grok", fam, runnable)
		}
		if !strings.Contains(hint, "Waypoint rotated") {
			t.Fatalf("runnable rotation hint should announce rotation: %q", hint)
		}

		// With gateway disabled and all runners offline: runnable must be false (advisory hint only).
		e.exec(`DELETE FROM server_settings WHERE key = ?`, settingGatewayProvider)
		e.s.LLM = nil
		e.exec(`UPDATE runners SET last_seen_at = 0`)
		fam, runnable, hint = e.s.selectCrossFamilyEscalation(e.ctx, e.admin.User.ID, e.p.ID, "acme/app", "claude-sonnet-5-5", []string{"grok"}, claudeGate{why: "paused", hard: true})
		if runnable {
			t.Fatalf("expected runnable=false when gateway unavailable and runners offline, got fam=%q runnable=true", fam)
		}
		if fam == "claude" || fam == "grok" || fam == "" {
			t.Fatalf("expected non-claude/non-grok advisory family, got %q", fam)
		}
		if strings.Contains(hint, "Waypoint rotated") || !strings.Contains(hint, "consider consulting") {
			t.Fatalf("non-runnable hint should be advisory, not claim automated rotation: %q", hint)
		}
	})

	t.Run("councilRunsForRound checkpoints escalated loops without multiplying every intermediate round", func(t *testing.T) {
		mm := pipeline.MultiModelConfig{
			Enabled:        true,
			Families:       []string{"grok", "gemini", "claude"},
			TriggerStakes:  []string{"high", "elevated"},
			FirstRoundOnly: true,
		}
		esc4 := &beforePR{LoopEscalation: &prePRLoopEscalation{Tripped: true, EscalatedAtRound: 4}}
		if !councilRunsForRound(mm, StakesHigh, 4, esc4) {
			t.Fatal("expected council checkpoint to run on escalated round 4 for high stakes")
		}
		if councilRunsForRound(mm, StakesHigh, 5, esc4) || councilRunsForRound(mm, StakesHigh, 6, esc4) || councilRunsForRound(mm, StakesHigh, 7, esc4) {
			t.Fatal("expected intermediate escalated rounds 5..7 not to force full multi-model council")
		}
		if !councilRunsForRound(mm, StakesHigh, 8, esc4) {
			t.Fatal("expected periodic council checkpoint to run on escalated round 8")
		}
		if councilRunsForRound(mm, StakesNormal, 4, esc4) {
			t.Fatal("expected normal-stakes change outside TriggerStakes not to force full multi-model council")
		}
	})
}
