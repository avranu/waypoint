package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// endVerifyWith ends verifying audit id with the given status, error text, and
// attempts JSON at the current fake clock time.
func (be *bsEnv) endVerifyWith(id int64, status, errText string, attempts []AuditAttempt) time.Time {
	be.t.Helper()
	at := be.clockNow()
	raw, err := json.Marshal(attempts)
	if err != nil {
		be.t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = ?`, id); err != nil {
		be.t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE code_audits SET status = ?, error = ?, attempts = ?, finished_at = ? WHERE id = ?`,
		status, errText, string(raw), at.UnixMilli(), id); err != nil {
		be.t.Fatal(err)
	}
	return at
}

// recordDoneQualifyingAudit inserts a completed qualifying audit on another PR
// (or standalone branch) at the current fake clock time to prove the verifier
// provider/runner pool has recovered.
func (be *bsEnv) recordDoneQualifyingAudit(model string) int64 {
	be.t.Helper()
	now := be.clockNow().UnixMilli()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'branch', 'main', 'deadbeef0000', 'done', ?, ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, be.pr(7).Repo, model, DefaultAuditInstructions, be.admin.User.ID, now-1_000, now)
	if err != nil {
		be.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestInfraFailedVerifyingAuditUsesExponentialBackoffAndStaysWatching(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "ActionRequiredError: You've used all your included usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "api_error: nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 39 candidate models failed (1 tried, 38 skipped while cooling down or at a limit)"},
	}

	at := be.endVerifyWith(id, AuditFailed, infraAttempts[1].Error, infraAttempts)
	wantBackoffs := []time.Duration{
		30 * time.Minute,
		1 * time.Hour,
		2 * time.Hour,
		4 * time.Hour,
		6 * time.Hour,
		6 * time.Hour,
	}

	// Must NOT stop at verifyAuditMaxRetries (2) or park in needs_person while
	// retrying with exponential backoff across a multi-hour provider outage.
	for i, wait := range wantBackoffs {
		be.setClock(at.Add(wait - time.Millisecond))
		be.step()
		if got := be.audits(); len(got) != 2+i {
			t.Fatalf("infra retry %d started before %s backoff: %v", i+1, wait, got)
		}
		if b := be.babysit(); b.State != BabysitWatching {
			t.Fatalf("before infra retry %d babysit = %s %q, want watching", i+1, b.State, b.Wait)
		}

		be.setClock(at.Add(wait))
		be.step()
		if got := be.audits(); len(got) != 2+i+1 {
			t.Fatalf("infra retry %d did not start after %s backoff: %v", i+1, wait, got)
		}
		if i < len(wantBackoffs)-1 {
			at = be.endVerifyWith(be.auditID(), AuditFailed, "upstream 502 Bad Gateway", []AuditAttempt{
				{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "skipped", Error: "cursor/grok-4.7-high hit a usage limit recently; skipping to the next model"},
				{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "upstream 502 Bad Gateway"},
			})
		}
	}

	// Complete the final retry cleanly: the unverified-fix hold must clear
	// without human confirmation.
	box := be.auditBox()
	be.endAudit(box, "done")
	be.step()
	if r := be.reasons(7); strings.Contains(r, "without a verifying follow-up audit") {
		t.Fatalf("hold remained after clean verifying retry: %q", r)
	}
}

func TestVerifyingAuditRetryCarriesAcrossSameChangeRenumberCommit(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "ActionRequiredError: out of usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit: all providers cooling down"},
	}
	at := be.endVerifyWith(id, AuditFailed, infraAttempts[1].Error, infraAttempts)

	// Simulate a Waypoint migration-renumber commit carrying the same change
	// (sameChangeHeads = ["9999999cccc", "8888888bbbb"]) without triggering a
	// fresh uncarried push audit.
	pr := be.pr(7)
	be.sg.setChecks("9999999cccc", CommitCheck{Name: "ci", State: CheckSuccess})
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET head_sha = '9999999cccc', carried_sha = '9999999cccc', carried_from_sha = '8888888bbbb', ci_sha = '9999999cccc', ci_state = '%s' WHERE id = %d`,
		CIPassed, pr.ID))
	be.exec(fmt.Sprintf(`INSERT INTO reviewed_heads(pr_id, automation_id, head_sha, diff_hash, summary, content_sha, content_at, carried, from_sha, created_at)
		VALUES (%d, 0, '9999999cccc', 'hash-same', '', '8888888bbbb', 0, 1, '8888888bbbb', %d)`,
		pr.ID, be.clockNow().UnixMilli()))

	// Before cooldown: must stay watching (not orphaned into needs_person).
	be.setClock(at.Add(10 * time.Minute))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("after same-change renumber during cooldown, babysit = %s %q, want watching", b.State, b.Wait)
	}
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("retried before cooldown on renumbered head: %v", got)
	}

	// After cooldown: must retry onto the new head SHA's canonical key.
	be.setClock(at.Add(verifyAuditRetryCooldown))
	be.step()
	if got := be.audits(); len(got) != 3 {
		t.Fatalf("expected verifying retry after cooldown on renumbered head, got audits %v", got)
	}
	var gotKey, gotRef string
	if err := be.s.db.R.QueryRow(`SELECT coalesce(request_key, ''), ref FROM code_audits WHERE id = ?`, be.auditID()).Scan(&gotKey, &gotRef); err != nil {
		t.Fatal(err)
	}
	wantKey := fmt.Sprintf(prAuditKey, be.pr(7).ID, "9999999cccc")
	if gotKey != wantKey || gotRef != "9999999cccc" {
		t.Fatalf("retried audit key/ref = (%q, %q), want (%q, %q)", gotKey, gotRef, wantKey, "9999999cccc")
	}

	box := be.auditBox()
	be.endAudit(box, "done")
	be.step()
	if r := be.reasons(7); strings.Contains(r, "without a verifying follow-up audit") {
		t.Fatalf("hold remained after renumbered verifying retry completed: %q", r)
	}
}

func TestExhaustedInfraVerifyingAuditAutoRequeuesOnVerifierRecoveryAndClears(t *testing.T) {
	t.Run("qualifying audit done signals provider recovery", func(t *testing.T) {
		be, id := limitedVerifyEnv(t)
		infraAttempts := []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "out of usage"},
			{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "queue_full"},
		}
		at := be.endVerifyWith(id, AuditFailed, "Every model was still busy", infraAttempts)

		// Exhaust all scheduled infra retries during the prolonged outage.
		wantBackoffs := []time.Duration{
			30 * time.Minute,
			1 * time.Hour,
			2 * time.Hour,
			4 * time.Hour,
			6 * time.Hour,
			6 * time.Hour,
		}
		for _, wait := range wantBackoffs {
			be.setClock(at.Add(wait))
			be.step()
			at = be.endVerifyWith(be.auditID(), AuditFailed, "Every model was still busy", infraAttempts)
		}
		exhaustedCount := len(be.audits())

		// Still in outage (no recovery signal): must park in needs_person and not thrash.
		be.setClock(at.Add(12 * time.Hour))
		be.step()
		if got := be.audits(); len(got) != exhaustedCount {
			t.Fatalf("retried while outage was still ongoing: got %d audits, want %d", len(got), exhaustedCount)
		}
		if b := be.babysit(); b.State != BabysitNeedsPerson {
			t.Fatalf("after exhaustion during ongoing outage babysit = %s %q, want needs_person", b.State, b.Wait)
		}

		// Provider recovers: another qualifying audit completes cleanly.
		be.setClock(at.Add(13 * time.Hour))
		be.recordDoneQualifyingAudit("gateway/deepseek-v4.1-flash")
		be.s.CheckBabysits(be.ctx)

		if got := be.audits(); len(got) != exhaustedCount+1 {
			t.Fatalf("expected auto-requeued verifying audit after provider recovery, got %d audits (want %d)", len(got), exhaustedCount+1)
		}
		be.s.Wait()
		if b := be.babysit(); b.State != BabysitWatching && b.State != BabysitWaitingReview {
			t.Fatalf("after recovery requeue babysit = %s %q, want watching or waiting_review", b.State, b.Wait)
		}

		// Complete the recovered verifying audit cleanly -> hold clears without human confirmation.
		box := be.auditBox()
		be.endAudit(box, "done")
		be.s.CheckBabysits(be.ctx)
		if r := be.reasons(7); strings.Contains(r, "without a verifying follow-up audit") {
			t.Fatalf("hold remained after recovered verifying audit completed: %q", r)
		}
		if b := be.babysit(); b.State == BabysitNeedsPerson {
			t.Fatalf("babysit still in needs_person after hold cleared: %q", b.Wait)
		}
	})

	t.Run("runner reconnect signals recovery after unavailable outage", func(t *testing.T) {
		be, id := limitedVerifyEnv(t)
		// Mark all runners offline during the outage.
		be.exec(`UPDATE runners SET last_seen_at = 0`)
		unavailAttempts := []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "unavailable", Error: "no runner with cursor is online"},
			{Model: "gateway/audit", Round: 0, Outcome: "unavailable", Error: "no LLM gateway that runs agent tasks is set up on this Waypoint"},
		}
		at := be.endVerifyWith(id, AuditFailed, "no model of the chain could be started: no runner with cursor is online", unavailAttempts)

		wantBackoffs := []time.Duration{
			30 * time.Minute,
			1 * time.Hour,
			2 * time.Hour,
			4 * time.Hour,
			6 * time.Hour,
			6 * time.Hour,
		}
		for _, wait := range wantBackoffs {
			be.setClock(at.Add(wait))
			be.step()
			at = be.endVerifyWith(be.auditID(), AuditFailed, "no model of the chain could be started: no runner with cursor is online", unavailAttempts)
		}
		exhaustedCount := len(be.audits())

		be.setClock(at.Add(12 * time.Hour))
		be.step()
		if got := be.audits(); len(got) != exhaustedCount {
			t.Fatalf("retried while runner remained offline: got %d, want %d", len(got), exhaustedCount)
		}
		if b := be.babysit(); b.State != BabysitNeedsPerson {
			t.Fatalf("while runner offline babysit = %s %q, want needs_person", b.State, b.Wait)
		}

		// Runner comes back online with a fresh heartbeat after the failure.
		be.setClock(at.Add(13 * time.Hour))
		be.exec(fmt.Sprintf(`UPDATE runners SET last_seen_at = %d`, be.clockNow().UnixMilli()))
		be.s.CheckBabysits(be.ctx)

		if got := be.audits(); len(got) != exhaustedCount+1 {
			t.Fatalf("expected auto-requeue after runner came back online, got %d audits (want %d)", len(got), exhaustedCount+1)
		}
		be.s.Wait()
		if b := be.babysit(); b.State != BabysitWatching && b.State != BabysitWaitingReview {
			t.Fatalf("after runner reconnect babysit = %s %q, want watching or waiting_review", b.State, b.Wait)
		}
	})
}

func TestParkedAuditVerifyAutoRequeuesAndUnparksOnVerifierRecovery(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	// Find the carried audit ID (the first audit created in limitedVerifyEnv).
	var carriedID int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE pr_id = ? AND status = 'done' ORDER BY id ASC LIMIT 1`, be.pr(7).ID).Scan(&carriedID); err != nil {
		t.Fatal(err)
	}
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "out of usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
	}
	at := be.endVerifyWith(id, AuditFailed, "Every model was still busy", infraAttempts)
	wantBackoffs := []time.Duration{
		30 * time.Minute,
		1 * time.Hour,
		2 * time.Hour,
		4 * time.Hour,
		6 * time.Hour,
		6 * time.Hour,
	}
	for _, wait := range wantBackoffs {
		be.setClock(at.Add(wait))
		be.step()
		at = be.endVerifyWith(be.auditID(), AuditFailed, "Every model was still busy", infraAttempts)
	}
	exhaustedCount := len(be.audits())

	// Park an assessor round solely over the unverified audit hold (ParkedAuditVerify).
	pr := be.pr(7)
	b := be.babysit()
	b.Round = 1
	b.JobID = 0
	b.Rounds = []BabysitRound{{
		N:        1,
		SHA:      pr.HeadSHA,
		At:       be.clockNow(),
		Assessor: true,
		Outcome:  "done",
		Question: fmt.Sprintf("Can you confirm finding %d.1 is fixed or rerun the follow-up audit?", carriedID),
		Because:  "automatic follow-up audit retries were exhausted during the provider outage",
	}}
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.parkBabysit(be.ctx, b, pr, "automatic follow-up audit retries exhausted", b.Rounds[0].Question, nil, false, nil, nil)
	b = be.babysit()
	if b.State != BabysitNeedsPerson || !lastRound(b).ParkedAuditVerify {
		t.Fatalf("expected parked ParkedAuditVerify round, got state=%q round=%+v", b.State, lastRound(b))
	}
	req := be.parkRequest(1)

	// Provider recovers: another qualifying audit completes cleanly.
	be.setClock(at.Add(2 * time.Hour))
	be.recordDoneQualifyingAudit("gateway/deepseek-v4.1-flash")
	be.s.CheckBabysits(be.ctx)

	if got := be.audits(); len(got) != exhaustedCount+1 {
		t.Fatalf("expected ParkedAuditVerify sweep to auto-requeue verifying audit, got %d audits (want %d)", len(got), exhaustedCount+1)
	}

	// Finish the auto-requeued verifying audit cleanly -> park request withdrawn and PR unparks.
	box := be.auditBox()
	be.endAudit(box, "done")
	be.s.CheckBabysits(be.ctx)
	b = be.babysit()
	if b.State == BabysitNeedsPerson {
		t.Fatalf("PR stayed in needs_person after recovered verifying audit cleared hold: wait=%q", b.Wait)
	}
	if got := be.request(req.ID); got.State != RequestWithdrawn {
		t.Fatalf("park request state = %q, want withdrawn", got.State)
	}
}

func TestHardFailedVerifyingAuditDoesNotAutoRecoverOnHealthyVerifier(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	hardAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "error", Error: "git checkout failed: bad object"},
	}
	at := be.endVerifyWith(id, AuditFailed, "git checkout failed: bad object", hardAttempts)
	for n := 1; n <= verifyAuditMaxRetries; n++ {
		be.setClock(at.Add(verifyAuditRetryCooldown))
		be.step()
		if got := be.audits(); len(got) != 2+n {
			t.Fatalf("hard retry %d not started: %v", n, got)
		}
		at = be.endVerifyWith(be.auditID(), AuditFailed, "git checkout failed: bad object", hardAttempts)
	}

	// Even if another audit succeeds later, a hard/non-transient failure must NOT auto-recover.
	be.setClock(at.Add(2 * time.Hour))
	be.recordDoneQualifyingAudit("gateway/deepseek-v4.1-flash")
	be.s.CheckBabysits(be.ctx)
	if got := be.audits(); len(got) != 2+verifyAuditMaxRetries {
		t.Fatalf("hard-failed audit must not auto-recover: got %d audits, want %d", len(got), 2+verifyAuditMaxRetries)
	}
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("hard-failed audit babysit = %s %q, want needs_person", b.State, b.Wait)
	}
}

func TestInfraBackoffWakesEarlyWhenQualifyingVerifierRecovers(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "out of usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
	}
	at := be.endVerifyWith(id, AuditFailed, "rate_limit", infraAttempts)
	// First retry after 30m fails -> next scheduled backoff is 1h.
	be.setClock(at.Add(30 * time.Minute))
	be.step()
	at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
	// Second retry after 1h fails -> next scheduled backoff is 2h.
	be.setClock(at.Add(1 * time.Hour))
	be.step()
	at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
	beforeCount := len(be.audits())

	// At +35m (past 30m minimum cooldown, well before 2h backoff), another
	// qualifying audit finishes done -> must wake early and retry immediately.
	be.setClock(at.Add(35 * time.Minute))
	be.recordDoneQualifyingAudit("gateway/deepseek-v4.1-flash")
	be.step()
	if got := be.audits(); len(got) != beforeCount+1 {
		t.Fatalf("expected early recovery retry before 2h backoff, got %d audits (want %d)", len(got), beforeCount+1)
	}
}

func TestCheckAuditsSweepsInfraBackoffAndRecoveryWithoutBabysit(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	// Stop the active babysit so only CheckAudits / sweepVerifyingFollowUpAudits runs.
	be.exec(`UPDATE babysits SET ended_at = 1, state = 'stopped'`)
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "out of usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
	}
	at := be.endVerifyWith(id, AuditFailed, "rate_limit", infraAttempts)

	// Sweep through all 6 infra backoff retries via CheckAudits alone (past verifyAuditMaxRetries=2).
	wantBackoffs := []time.Duration{
		30 * time.Minute,
		1 * time.Hour,
		2 * time.Hour,
		4 * time.Hour,
		6 * time.Hour,
		6 * time.Hour,
	}
	for i, wait := range wantBackoffs {
		be.setClock(at.Add(wait))
		be.s.CheckAudits(be.ctx)
		if got := be.audits(); len(got) != 2+i+1 {
			t.Fatalf("CheckAudits infra retry %d not started after %s: %v", i+1, wait, got)
		}
		at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
	}
	exhaustedCount := len(be.audits())

	// After exhaustion, CheckAudits stays quiet while outage persists, then
	// auto-requeues once a qualifying audit completes cleanly.
	be.setClock(at.Add(12 * time.Hour))
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != exhaustedCount {
		t.Fatalf("CheckAudits retried while exhausted with no recovery: got %d, want %d", len(got), exhaustedCount)
	}

	be.setClock(at.Add(13 * time.Hour))
	be.recordDoneQualifyingAudit("gateway/deepseek-v4.1-flash")
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != exhaustedCount+1 {
		t.Fatalf("CheckAudits did not auto-requeue after verifier recovery: got %d, want %d", len(got), exhaustedCount+1)
	}
}
