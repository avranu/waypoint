package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// WP-2122: when OpenLLMs is parked (*aiWaitError) on Round 2 and Round 3 with
// new standing high/critical findings (or unchecked high/critical rejections),
// settle must fail closed (order another round) instead of failing open to
// AgainNoModel / AgainUnscored. Below-high (medium) findings still spend the
// one unscored later round.
func TestWP2122OpenLLMsParkedFailsClosedOnCriticalAndHigh(t *testing.T) {
	t.Run("new high finding on round 3 does not fail open", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update")
		e.mark(r1, "fixed")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		// Park OpenLLMs for Round 2 and Round 3.
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Cache key misses tenant")
		e.mark(r2, "fixed")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Pull != nil || res.Held == "" {
			t.Fatalf("round 2 ship = %+v, %v; want held for round 3", res, err)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}

		e.setClock(e.clockNow().Add(time.Minute))
		r3 := e.review("Retry drops the second save") // high severity
		e.mark(r3, "fixed")
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("round 3 failed open on high finding while OpenLLMs parked: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r3); arm != AgainReview || next == 0 {
			t.Fatalf("round 3 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("unchecked critical rejection on round 3 does not fail open", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update")
		e.mark(r1, "fixed")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Cache key misses tenant")
		e.mark(r2, "fixed")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Pull != nil {
			t.Fatalf("round 2 ship = %+v, %v", res, err)
		}

		e.setClock(e.clockNow().Add(time.Minute))
		r3 := e.review("SQL injection in filter")
		_, au3 := e.roundAuditRow(r3)
		e.exec(`UPDATE code_audit_findings SET severity = 'critical' WHERE audit_id = ?`, au3.ID)
		e.mark(r3, "rejected")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 3 ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("round 3 failed open on unchecked critical rejection: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r3); arm != AgainReview || next == 0 {
			t.Fatalf("round 3 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})
}

// WP-2122: when OpenLLMs is parked (!scored), conservative repeat matching runs
// exclusively against earlier verified rejections and already-filed issues
// (never against earlier fixed findings, and never suppressing a finding the
// agent marked fixed).
func TestWP2122OpenLLMsParkedConservativeRepeatMatching(t *testing.T) {
	t.Run("re-raised verified Round 1 rejection converges without looping", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update", "Intentional legacy behavior")
		e.mark(r1, "fixed", "rejected")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		// Park OpenLLMs. Round 2 re-raises the verified Round 1 rejection verbatim,
		// agent rejects it again, and the check fails (so it would be unchecked
		// if not recognized as a repeat of the verified Round 1 rejection).
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Intentional legacy behavior")
		e.mark(r2, "rejected")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 2 ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull == nil || res.Held != "" {
			t.Fatalf("round 2 looped on verbatim re-raise of verified Round 1 rejection: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r2); next != 0 {
			t.Fatalf("round 2 scheduled round %d (arm=%q), want convergence", next, arm)
		}
	})

	t.Run("re-raised already-filed Round 1 finding converges without looping", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "cosmetic", "fixes": "complete"})
		followup := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Pre-existing refactor"})
		r1 := e.review("Pre-existing helper leaks goroutine")
		_, au1 := e.roundAuditRow(r1)
		e.exec(`UPDATE code_audit_findings SET severity = 'medium' WHERE audit_id = ?`, au1.ID)
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
			IDs: []string{fmt.Sprintf("%d.1", au1.ID)}, State: "confirmed", Note: "Filed for later", Issue: followup.Key,
		}); err != nil {
			t.Fatal(err)
		}
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		// Park OpenLLMs. Round 2 re-raises the exact same already-filed finding.
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Pre-existing helper leaks goroutine")
		_, au2 := e.roundAuditRow(r2)
		e.exec(`UPDATE code_audit_findings SET severity = 'medium' WHERE audit_id = ?`, au2.ID)
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
			IDs: []string{fmt.Sprintf("%d.1", au2.ID)}, State: "confirmed", Note: "Already filed", Issue: followup.Key,
		}); err != nil {
			t.Fatal(err)
		}
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull == nil || res.Held != "" {
			t.Fatalf("round 2 looped on re-raised already-filed finding: %+v", res)
		}
	})

	t.Run("earlier fixed finding is never suppressed as a repeat when parked", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update")
		e.mark(r1, "fixed")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}
		// Park OpenLLMs. Round 2 finds the same issue again (fix didn't work) and
		// agent marks it fixed again: MUST NOT be suppressed as a repeat!
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Merge loses an update")
		e.mark(r2, "fixed")
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("round 2 suppressed regression of earlier fixed finding: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("severity escalation over earlier verified rejection is never suppressed", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update", "Intentional legacy behavior")
		_, au1 := e.roundAuditRow(r1)
		e.exec(`UPDATE code_audit_findings SET severity = 'medium' WHERE audit_id = ? AND ordinal = 2`, au1.ID)
		e.mark(r1, "fixed", "rejected")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}
		// Park OpenLLMs. Round 2 raises the same title/location at CRITICAL severity
		// (escalated above Round 1's medium) and check fails: MUST NOT suppress!
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Intentional legacy behavior")
		_, au2 := e.roundAuditRow(r2)
		e.exec(`UPDATE code_audit_findings SET severity = 'critical' WHERE audit_id = ?`, au2.ID)
		e.mark(r2, "rejected")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 2 ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("round 2 suppressed critical escalation against earlier medium rejection: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("never-checked round 1 rejection does not count as verified", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update", "Unchecked legacy claim")
		e.mark(r1, "fixed", "rejected")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}
		// Simulate a round where no check audit ever existed (e.g. replaced before check).
		e.exec(`DELETE FROM code_audits WHERE purpose = ? AND request_key LIKE ?`, AuditCheck, fmt.Sprintf("review-round:%d:check%%", r1))

		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Unchecked legacy claim")
		e.mark(r2, "rejected")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 2 ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("round 2 treated never-checked round 1 rejection as verified: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("disputed rejection and rejected check finding never count as verified", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Disputed auth bypass")
		e.mark(r1, "rejected")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		// Check disagrees with the agent's rejection of the high finding!
		e.endCheck(e.box, "done", "[1.1] Rejection is wrong: bypass is reachable")
		e.s.Wait()
		var checkID int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
			t.Fatal(err)
		}
		chkFull, err := e.s.GetAudit(e.ctx, e.admin, checkID)
		if err != nil || len(chkFull.Findings) != 1 {
			t.Fatalf("check = %+v, %v", chkFull, err)
		}
		// Agent rejects the check's disagreement too -> Round 1 schedules Round 2.
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{chkFull.Findings[0].ID}, State: "rejected", Note: "Stand by rejection"}); err != nil {
			t.Fatal(err)
		}
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil || res.Held == "" {
			t.Fatalf("round 1 after rejected check disagreement = %+v, %v", res, err)
		}
		// Park OpenLLMs on Round 2: reviewer re-raises the same high finding, agent
		// rejects it again, and check fails. Because Round 1's check DISPUTED the
		// rejection, it must NOT count as verified repeat-suppression!
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Disputed auth bypass")
		e.mark(r2, "rejected")
		res2, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res2.Held, "checking your marks") {
			t.Fatalf("round 2 ship = %+v, %v", res2, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res2, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if res2.Pull != nil || res2.Held == "" {
			t.Fatalf("round 2 suppressed re-raise of DISPUTED round 1 rejection: %+v", res2)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("round 2 parked after unchecked round 1 still treats medium finding as unscoredLater", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Round 1 fixed finding")
		e.mark(r1, "fixed")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil || res.Held == "" {
			t.Fatalf("round 1 after failed check = %+v, %v; want held for round 2", res, err)
		}
		// Park OpenLLMs on Round 2 with a new medium finding. Even though Round 1's
		// unverified fixed finding was dropped from againEarlier, Round 2 has
		// index == 2 > 1 so unscoredLater MUST still order Round 3 (not AgainNoModel)!
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Round 2 medium finding")
		_, au2 := e.roundAuditRow(r2)
		e.exec(`UPDATE code_audit_findings SET severity = 'medium' WHERE audit_id = ?`, au2.ID)
		e.mark(r2, "fixed")
		res2, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatal(err)
		}
		if res2.Pull != nil || res2.Held == "" {
			t.Fatalf("round 2 failed open as first round after unchecked round 1: %+v", res2)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("current round check dispute of rejection is never suppressed as repeat when parked", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Trigger round 2", "Disputed auth invariant")
		e.mark(r1, "fixed", "rejected")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}
		// Park OpenLLMs on Round 2: Round 2 re-raises "Disputed auth invariant",
		// agent rejects it, and Round 2's OWN mark check disputes it with the same
		// title/path! Agent rejects the check dispute -> MUST NOT be conservatively
		// suppressed as a repeat of Round 1's rejection!
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Disputed auth invariant")
		e.mark(r2, "rejected")
		res2, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res2.Held, "checking your marks") {
			t.Fatalf("round 2 ship = %+v, %v", res2, err)
		}
		e.stopWith("Waiting for round 2 check.")
		e.endCheck(e.box, "done", "[1.1] Disputed auth invariant")
		e.s.Wait()
		var check2ID int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r2)).Scan(&check2ID); err != nil {
			t.Fatal(err)
		}
		chkFull, err := e.s.GetAudit(e.ctx, e.admin, check2ID)
		if err != nil || len(chkFull.Findings) != 1 {
			t.Fatalf("check2 = %+v, %v", chkFull, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{chkFull.Findings[0].ID}, State: "rejected", Note: "Stand by rejection"}); err != nil {
			t.Fatal(err)
		}
		res2, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if res2.Pull != nil || res2.Held == "" {
			t.Fatalf("round 2 suppressed its own mark check's high dispute as a repeat: %+v", res2)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})
}

// WP-2122: a healthy LLM decider must NEVER be overridden or pre-filtered by
// heuristic repeat matching — even when a Round 2 finding has the exact same
// file/line/title as an earlier finding (e.g., regression or refuted rejection).
func TestWP2122HealthyDeciderNeverSuppressedByPreMatcher(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "r1": "new", "fixes": "complete"})
	r1 := e.review("Merge loses an update", "Intentional legacy behavior")
	e.mark(r1, "fixed", "rejected")
	if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
		t.Fatalf("round 1 ship = %+v, %v", res, err)
	}
	e.setClock(e.clockNow().Add(time.Minute))
	// Exact same title/path/line as Round 1's rejection, but reviewer gave new
	// evidence so agent fixed it and healthy Jev calls it "new".
	r2 := e.review("Intentional legacy behavior")
	e.mark(r2, "fixed")
	res, err := e.shipChecked(e.box, e.task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if res.Pull != nil || res.Held == "" {
		t.Fatalf("healthy decider was suppressed by pre-matcher: %+v", res)
	}
	if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
		t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
	}
}

// Audit 2814.1: when mark checks fail to start across rounds (e.g., checkChain
// unavailable), completed RoundDone rounds must STILL appear in againEarlier
// (with verified=false) so a healthy decision model can detect repeats instead
// of looping all the way to the 10-round cap.
func TestWP2122HealthyDeciderDetectsRepeatsEvenWhenMarkChecksFail(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "r1": "e1", "fixes": "complete"})
	// Make every mark-check audit insert fail.
	e.exec(`CREATE TRIGGER fail_all_checks BEFORE INSERT ON code_audits WHEN NEW.request_key LIKE 'review-round:%:check%' BEGIN SELECT RAISE(ABORT, 'haiku runner unavailable'); END`)
	r1 := e.review("Intentional legacy behavior")
	e.mark(r1, "rejected")
	res1, err := e.ship(e.task.Key, ShipPR)
	if err != nil || res1.Pull != nil || res1.Held == "" {
		t.Fatalf("round 1 ship = %+v, %v; want held for round 2 (unchecked rejection)", res1, err)
	}
	e.setClock(e.clockNow().Add(time.Minute))
	r2 := e.review("Intentional legacy behavior")
	e.mark(r2, "rejected")
	// Healthy decider identifies finding 1 as repeat e1 -> Round 2 must converge!
	res2, err := e.ship(e.task.Key, ShipPR)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Pull == nil || res2.Held != "" {
		t.Fatalf("round 2 looped instead of converging via healthy decider repeat match: %+v", res2)
	}
	if arm, _, _, _, next := e.decision(r2); next != 0 {
		t.Fatalf("round 2 scheduled round %d (arm=%q), want convergence", next, arm)
	}
}

// chatFallbackLLM wraps gatewayScoringLLM so Complete() answers structured
// fallback scoring calls on a non-gateway provider when Jev is parked.
type chatFallbackLLM struct {
	*gatewayScoringLLM
	reply   map[string]any
	replies []map[string]any
	calls   int
}

func (c *chatFallbackLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	if p != nil && p.Kind == "openai" && (c.reply != nil || len(c.replies) > 0) {
		c.calls++
		rep := c.reply
		if len(c.replies) > 0 {
			idx := c.calls - 1
			if idx >= len(c.replies) {
				idx = len(c.replies) - 1
			}
			rep = c.replies[idx]
		}
		raw, _ := json.Marshal(rep)
		return raw, model, nil
	}
	return c.gatewayScoringLLM.Complete(ctx, p, model, system, prompt, schema)
}

// WP-2122: when OpenLLMs is parked and a non-OpenLLMs synchronous chat provider
// is configured, reviewAgain uses it synchronously before dropping to labelOnly,
// while clamping its output so a single-sample chat fallback cannot suppress
// fixed regressions or downgrade critical/high severities.
func TestWP2122NonOpenLLMsChatFallbackProviderScoresSynchronously(t *testing.T) {
	t.Run("recognizes paraphrased repeat of verified rejection synchronously", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		p, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{
			Name: ptrOf("Fallback Direct"), Kind: ptrOf("openai"), BaseURL: ptrOf("https://api.example.invalid/v1"), APIKey: ptrOf("sk-test"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.SetAITask(e.ctx, e.admin, "review", p.ID, "fallback-model-1", nil); err != nil {
			t.Fatal(err)
		}
		fb := &chatFallbackLLM{
			gatewayScoringLLM: e.s.LLM.(*gatewayScoringLLM),
			reply: map[string]any{
				"fixes": "complete",
				"findings": []map[string]any{
					{"finding": 1, "severity": "minor", "repeat_of": 2},
				},
			},
		}
		e.s.LLM = fb

		r1 := e.review("Merge loses an update", "Intentional legacy behavior")
		e.mark(r1, "fixed", "rejected")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		// Park OpenLLMs; Round 2 re-raises a paraphrased version of Round 1's
		// verified rejection (so deterministic matching won't match it), agent
		// rejects it, and check fails. Synchronous chat fallback scores it as
		// repeat_of E1 (the verified rejection) -> AgainRepeat (PR opens)!
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Legacy path deliberately preserves old semantics")
		e.mark(r2, "rejected")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 2 ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if fb.calls == 0 {
			t.Fatal("non-OpenLLMs synchronous chat fallback provider was never called")
		}
		if res.Pull == nil || res.Held != "" {
			t.Fatalf("round 2 ship = %+v, want PR opened via chat fallback repeat verdict", res)
		}
		var arm, model string
		var labels int
		if err := e.s.db.R.QueryRow(`SELECT arm, model, labels FROM review_again_decisions WHERE round_id = ?`, r2).Scan(&arm, &model, &labels); err != nil {
			t.Fatal(err)
		}
		if arm != AgainRejected || labels != 0 || !strings.Contains(model, "fallback-model-1") {
			t.Fatalf("round 2 decision arm=%q model=%q labels=%d, want %q containing fallback-model-1 with labels=0", arm, model, labels, AgainRejected)
		}
	})

	t.Run("cannot suppress fixed regression or downgrade high severity", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		p, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{
			Name: ptrOf("Fallback Direct"), Kind: ptrOf("openai"), BaseURL: ptrOf("https://api.example.invalid/v1"), APIKey: ptrOf("sk-test"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.SetAITask(e.ctx, e.admin, "review", p.ID, "fallback-model-1", nil); err != nil {
			t.Fatal(err)
		}
		// Malicious/over-optimistic single-sample chat fallback tries to downgrade
		// a high finding to minor AND claim it repeats Round 1's fixed finding.
		fb := &chatFallbackLLM{
			gatewayScoringLLM: e.s.LLM.(*gatewayScoringLLM),
			reply: map[string]any{
				"fixes": "complete",
				"findings": []map[string]any{
					{"finding": 1, "severity": "minor", "repeat_of": 1},
				},
			},
		}
		e.s.LLM = fb

		r1 := e.review("Merge loses an update")
		e.mark(r1, "fixed")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Merge loses an update again")
		e.mark(r2, "fixed")
		res, err := e.shipChecked(e.box, e.task.Key)
		if err != nil {
			t.Fatal(err)
		}
		if fb.calls == 0 {
			t.Fatal("chat fallback provider was not called")
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("chat fallback bypassed high fixed regression: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("cannot suppress current check dispute as repeat", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		p, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{
			Name: ptrOf("Fallback Direct"), Kind: ptrOf("openai"), BaseURL: ptrOf("https://api.example.invalid/v1"), APIKey: ptrOf("sk-test"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.SetAITask(e.ctx, e.admin, "review", p.ID, "fallback-model-1", nil); err != nil {
			t.Fatal(err)
		}
		// Round 1: one rejected high finding (becomes verified E1) and one fixed
		// high finding so Round 2 is scheduled.
		r1 := e.review("Earlier false positive", "Real bug fixed in round 1")
		_, au1 := e.roundAuditRow(r1)
		full1, err := e.s.GetAudit(e.ctx, e.admin, au1.ID)
		if err != nil || len(full1.Findings) != 2 {
			t.Fatalf("round 1 audit = %+v, %v", full1, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
			IDs: []string{full1.Findings[0].ID}, State: "rejected", Note: "Not reachable in this flow",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
			IDs: []string{full1.Findings[1].ID}, State: "fixed", Note: "Fixed in commit",
		}); err != nil {
			t.Fatal(err)
		}
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		// Round 2: round audit has one minor rejected finding, and its mark check
		// disagrees with a high finding on the check audit itself (f.audit != roundAuditID).
		// Author marks the check dispute confirmed (state != "fixed"), and OpenLLMs is parked.
		// Chat fallback tries to suppress the check dispute as repeat_of E1; must be refused (Audit #2864.3).
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Tiny naming nit")
		_, au2 := e.roundAuditRow(r2)
		e.exec(`UPDATE code_audit_findings SET severity = 'low' WHERE audit_id = ?`, au2.ID)
		e.mark(r2, "rejected")

		// Queue check on round 2 and have it disagree with a high finding.
		res2, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res2.Held, "checking your marks") {
			t.Fatalf("round 2 initial ship = %+v, %v", res2, err)
		}
		e.stopWith("Waiting for round 2 check.")
		e.endCheck(e.box, "done", "[1.1] Check found regression still broken")
		e.s.Wait()
		var chkID int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r2)).Scan(&chkID); err != nil {
			t.Fatalf("read round 2 check audit: %v", err)
		}
		chkFull, err := e.s.GetAudit(e.ctx, e.admin, chkID)
		if err != nil || len(chkFull.Findings) != 1 {
			t.Fatalf("check audit = %+v, %v", chkFull, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
			IDs: []string{chkFull.Findings[0].ID}, State: "rejected", Note: "Stand by rejection",
		}); err != nil {
			t.Fatal(err)
		}

		fb := &chatFallbackLLM{
			gatewayScoringLLM: e.s.LLM.(*gatewayScoringLLM),
			reply: map[string]any{
				"fixes": "complete",
				"findings": []map[string]any{
					{"finding": 1, "severity": "minor", "repeat_of": 1},
					{"finding": 2, "severity": "serious", "repeat_of": 1},
				},
			},
		}
		e.s.LLM = fb

		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if fb.calls != chatFallbackSamples {
			t.Fatalf("chat fallback calls = %d, want %d", fb.calls, chatFallbackSamples)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("chat fallback suppressed current check dispute as repeat: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})

	t.Run("disagreeing samples fail closed on repeat suppression", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "serious", "fixes": "complete"})
		p, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{
			Name: ptrOf("Fallback Direct"), Kind: ptrOf("openai"), BaseURL: ptrOf("https://api.example.invalid/v1"), APIKey: ptrOf("sk-test"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.SetAITask(e.ctx, e.admin, "review", p.ID, "fallback-model-1", nil); err != nil {
			t.Fatal(err)
		}
		// Round 1: one rejected high finding (verified E1) + one fixed high finding -> Round 2.
		r1 := e.review("Earlier false positive", "Real bug fixed in round 1")
		_, au1 := e.roundAuditRow(r1)
		full1, err := e.s.GetAudit(e.ctx, e.admin, au1.ID)
		if err != nil || len(full1.Findings) != 2 {
			t.Fatalf("round 1 audit = %+v, %v", full1, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
			IDs: []string{full1.Findings[0].ID}, State: "rejected", Note: "Not reachable",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
			IDs: []string{full1.Findings[1].ID}, State: "fixed", Note: "Fixed in commit",
		}); err != nil {
			t.Fatal(err)
		}
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v, %v", res, err)
		}

		// Round 2: high rejected finding on the round audit whose check fails.
		// Sample 1 says repeat_of E1, sample 2 says new (repeat_of 0). Empirical
		// probability is 0.5 < againRepeatSure (0.6), so repeat suppression must
		// fail closed and trigger another round instead of opening the PR (Audit #2864.7).
		e.j.err = &aiWaitError{}
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Disputed high finding")
		e.mark(r2, "rejected")
		fb := &chatFallbackLLM{
			gatewayScoringLLM: e.s.LLM.(*gatewayScoringLLM),
			replies: []map[string]any{
				{
					"fixes": "complete",
					"findings": []map[string]any{
						{"finding": 1, "severity": "serious", "repeat_of": 1},
					},
				},
				{
					"fixes": "complete",
					"findings": []map[string]any{
						{"finding": 1, "severity": "serious", "repeat_of": 0},
					},
				},
			},
		}
		e.s.LLM = fb

		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 2 initial ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if fb.calls != chatFallbackSamples {
			t.Fatalf("chat fallback calls = %d, want %d", fb.calls, chatFallbackSamples)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("disagreeing fallback samples suppressed finding: %+v", res)
		}
		if arm, _, _, _, next := e.decision(r2); arm != AgainReview || next == 0 {
			t.Fatalf("round 2 decision arm=%q next=%d, want %q >0", arm, next, AgainReview)
		}
	})
}
