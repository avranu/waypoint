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
	if _, err := be.s.db.W.Exec(`UPDATE code_audits SET status = ?, job_id = NULL, error = ?, attempts = ?, finished_at = ? WHERE id = ?`,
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

func infraBackoffSchedule() []time.Duration {
	out := make([]time.Duration, verifyInfraMaxRetries)
	for i := range verifyInfraMaxRetries {
		out[i] = verifyInfraBackoff(i)
	}
	return out
}

func TestClassifyVerifyAuditFailureEdgeCases(t *testing.T) {
	cases := []struct {
		name     string
		status   string
		attempts []AuditAttempt
		want     verifyFailClass
	}{
		{
			name:   "limited status always limited",
			status: AuditLimited,
			want:   verifyFailLimited,
		},
		{
			name:   "empty attempts failed is hard",
			status: AuditFailed,
			want:   verifyFailHard,
		},
		{
			name:   "busy only is infra",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
			},
			want: verifyFailInfra,
		},
		{
			name:   "plain no_model_at_bar is infra",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "no_model_at_bar"},
			},
			want: verifyFailInfra,
		},
		{
			name:   "runner timeout is hard not infra",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "timeout", Error: "the runner job didn't finish within 30m and was cancelled"},
			},
			want: verifyFailHard,
		},
		{
			name:   "permanent runner setup error as unavailable is hard",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "unavailable", Error: "this rule has no owner for runners: save it yourself to use your runners"},
			},
			want: verifyFailHard,
		},
		{
			name:   "bare number 1500 does not match 500",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "diff has 1500 changed lines"},
			},
			want: verifyFailHard,
		},
		{
			name:   "word thereof does not match eof",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "invalid schema thereof"},
			},
			want: verifyFailHard,
		},
		{
			name:   "permanent marker overrides transient marker in model error",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "body_too_large: upstream 502"},
			},
			want: verifyFailHard,
		},
		{
			name:   "hard model attempt beats later transient attempt in same round",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "model", Error: "invalid model"},
				{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
			},
			want: verifyFailHard,
		},
		{
			name:   "only max round decides classification",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "error", Error: "transient git glitch"},
				{Model: "gateway/audit", Round: 1, Outcome: "busy", Error: "queue_full"},
			},
			want: verifyFailInfra,
		},
		{
			name:   "permanent gateway unconfigured alone is hard",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "gateway/audit", Round: 0, Outcome: "unavailable", Error: "no LLM gateway that runs agent tasks is set up on this Waypoint"},
			},
			want: verifyFailHard,
		},
		{
			name:   "offline cursor runner with unconfigured gateway is infra",
			status: AuditFailed,
			attempts: []AuditAttempt{
				{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "unavailable", Error: "no runner with cursor is online"},
				{Model: "gateway/audit", Round: 0, Outcome: "unavailable", Error: "no LLM gateway that runs agent tasks is set up on this Waypoint"},
			},
			want: verifyFailInfra,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyVerifyAuditFailure(tc.status, 0, tc.attempts); got != tc.want {
				t.Fatalf("classifyVerifyAuditFailure(%q, 0, %+v) = %v, want %v", tc.status, tc.attempts, got, tc.want)
			}
		})
	}
	t.Run("missing active job outcome treated as hard", func(t *testing.T) {
		got := classifyVerifyAuditFailure(AuditFailed, 42, []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Job: 0, Round: 0, Outcome: "unavailable", Error: "no runner with cursor is online"},
		})
		if got != verifyFailHard {
			t.Fatalf("classifyVerifyAuditFailure with unrecorded active job 42 = %v, want hard", got)
		}
	})
}

func TestInfraFailedVerifyingAuditUsesExponentialBackoffAndStaysWatching(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "ActionRequiredError: You've used all your included usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "api_error: nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 39 candidate models failed (1 tried, 38 skipped while cooling down or at a limit)"},
	}

	at := be.endVerifyWith(id, AuditFailed, infraAttempts[1].Error, infraAttempts)
	wantBackoffs := infraBackoffSchedule()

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
	// Spend retry #1 (30m) on 8888888bbbb so the next retry requires a 1h backoff.
	be.setClock(at.Add(verifyInfraBackoff(0)))
	be.step()
	if got := be.audits(); len(got) != 3 {
		t.Fatalf("first retry on pre-renumber head did not start: %v", got)
	}
	at = be.endVerifyWith(be.auditID(), AuditFailed, infraAttempts[1].Error, infraAttempts)

	// Drive the real production renumber path (recordRenumber -> pushMine -> applyRenumberCarryTx)
	// so sameChangeHeads = ["9999999cccc", "8888888bbbb"] is written by production code.
	be.s.recordRenumber(be.ctx, be.pr(7), "9999999cccc", "0200 -> 0201")
	be.s.Wait()
	be.pushMine("9999999cccc")
	be.ci("9999999cccc", CheckSuccess)

	// At +35m (past 30m first-retry cooldown, before 1h second-retry backoff):
	// must NOT reset the retry budget to 0 and must stay watching (not needs_person).
	be.setClock(at.Add(35 * time.Minute))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("after same-change renumber during carried 1h backoff, babysit = %s %q, want watching", b.State, b.Wait)
	}
	if got := be.audits(); len(got) != 3 {
		t.Fatalf("renumber reset retry budget or retried before carried 1h backoff: %v", got)
	}

	// After the carried 1h backoff: must retry onto the new head SHA's canonical key.
	be.setClock(at.Add(verifyInfraBackoff(1)))
	be.step()
	if got := be.audits(); len(got) != 4 {
		t.Fatalf("expected verifying retry after carried 1h backoff on renumbered head, got audits %v", got)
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
		for _, wait := range infraBackoffSchedule() {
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

		// Provider recovers: another qualifying audit on the chain completes cleanly.
		be.setClock(at.Add(13 * time.Hour))
		be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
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

		for _, wait := range infraBackoffSchedule() {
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
	for _, wait := range infraBackoffSchedule() {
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

	// Provider recovers: another qualifying audit on the chain completes cleanly.
	be.setClock(at.Add(2 * time.Hour))
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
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
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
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
	// qualifying audit on the chain finishes done -> must wake early and retry immediately.
	be.setClock(at.Add(35 * time.Minute))
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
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
	for i, wait := range infraBackoffSchedule() {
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
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != exhaustedCount+1 {
		t.Fatalf("CheckAudits did not auto-requeue after verifier recovery: got %d, want %d", len(got), exhaustedCount+1)
	}
}

func TestRegisteredOfflineRunnerDoesNotTriggerAutoRecovery(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	unavailAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "unavailable", Error: "no runner with cursor is online"},
	}
	// Runner is registered (from limitedVerifyEnv) but offline (stale heartbeat before failure).
	stale := be.clockNow().Add(-10 * time.Minute).UnixMilli()
	be.exec(fmt.Sprintf(`UPDATE runners SET last_seen_at = %d`, stale))
	at := be.endVerifyWith(id, AuditFailed, "no runner with cursor is online", unavailAttempts)
	for _, wait := range infraBackoffSchedule() {
		be.setClock(at.Add(wait))
		be.step()
		at = be.endVerifyWith(be.auditID(), AuditFailed, "no runner with cursor is online", unavailAttempts)
	}
	exhaustedCount := len(be.audits())

	// Still registered but offline (and heartbeat older than failure): must NOT auto-requeue.
	be.setClock(at.Add(2 * time.Hour))
	be.s.CheckBabysits(be.ctx)
	if got := be.audits(); len(got) != exhaustedCount {
		t.Fatalf("registered-but-offline runner falsely triggered recovery: got %d, want %d", len(got), exhaustedCount)
	}
	// Even a newer heartbeat on a runner lacking cursor CLI must NOT trigger recovery.
	be.exec(fmt.Sprintf(`UPDATE runners SET clis = '[{"name":"claude","signed_in":true}]', last_seen_at = %d`, be.clockNow().UnixMilli()))
	be.s.CheckBabysits(be.ctx)
	if got := be.audits(); len(got) != exhaustedCount {
		t.Fatalf("online runner lacking required CLI falsely triggered recovery: got %d, want %d", len(got), exhaustedCount)
	}
}

func TestRecoveryEvidenceScopedAndNegativeSignalsRejected(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "out of usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
	}
	at := be.endVerifyWith(id, AuditFailed, "rate_limit", infraAttempts)
	for _, wait := range infraBackoffSchedule() {
		be.setClock(at.Add(wait))
		be.step()
		at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
	}
	exhaustedCount := len(be.audits())
	pr := be.pr(7)

	// Make PR Claude-authored and give the failed audit an explicit [cursor, gateway] chain.
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET agent = 'anthropic/claude-code' WHERE id = %d`, pr.ID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET models = '[{"cli":"cursor","model":"grok-4.7-high"},{"cli":"gateway","model":"audit"}]' WHERE id = %d`, be.auditID()))

	// 1. Audit finished at or before plan.finishedAt -> rejected.
	be.setClock(at)
	be.recordDoneQualifyingAudit("gateway/deepseek-v4.1-flash")
	// 2. Audit created before plan.finishedAt even if finished after -> rejected.
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'branch', 'main', 'deadbeef1111', 'done', 'gateway/deepseek-v4.1-flash', ?, ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, DefaultAuditInstructions, be.admin.User.ID, at.UnixMilli()-1000, at.Add(40*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// 3. readNothing() audit -> rejected.
	be.setClock(at.Add(45 * time.Minute))
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, model, instructions, owner_id, purpose, attempts, created_at, finished_at)
		VALUES (?, ?, ?, 'branch', 'main', 'deadbeef2222', 'done', 'gateway/deepseek-v4.1-flash', ?, ?, '', '[{"model":"gateway/audit","outcome":"nothing"}]', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, DefaultAuditInstructions, be.admin.User.ID, at.Add(44*time.Minute).UnixMilli(), at.Add(45*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// 4. Weak model (haiku), ownReport, and unrelated CLI / author family (claude/sonnet) -> rejected.
	be.recordDoneQualifyingAudit("claude/haiku")
	be.recordDoneQualifyingAudit(ownReportModel)
	be.recordDoneQualifyingAudit("claude/sonnet")

	be.setClock(at.Add(1 * time.Hour))
	be.step()
	if got := be.audits(); len(got) != exhaustedCount {
		t.Fatalf("non-qualifying/unrelated done audits falsely triggered recovery: got %d, want %d", len(got), exhaustedCount)
	}

	// 5. Qualifying gateway audit buried behind 25 newer haiku audits must still be found!
	be.setClock(at.Add(90 * time.Minute))
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
	for i := range 25 {
		be.setClock(at.Add(91*time.Minute + time.Duration(i)*time.Second))
		be.recordDoneQualifyingAudit("claude/haiku")
	}
	be.step()
	if got := be.audits(); len(got) != exhaustedCount+1 {
		t.Fatalf("qualifying audit buried behind >20 non-qualifying audits was missed: got %d, want %d", len(got), exhaustedCount+1)
	}
}

func TestEarlyRecoveryRespectsCooldownBoundaryAndDoesNotCollapseShortBackoff(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	infraAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "out of usage"},
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
	}
	at := be.endVerifyWith(id, AuditFailed, "rate_limit", infraAttempts)
	// Retry 1 (30m) fails -> next scheduled backoff is 1h (short backoff: must NOT be collapsed to 30m).
	be.setClock(at.Add(30 * time.Minute))
	be.step()
	at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
	countAfter1 := len(be.audits())

	be.setClock(at.Add(35 * time.Minute))
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
	be.step()
	if got := be.audits(); len(got) != countAfter1 {
		t.Fatalf("early wake collapsed 1h backoff to 35m: got %d, want %d", len(got), countAfter1)
	}

	// Retry 2 (1h) fails -> next scheduled backoff is 2h.
	be.setClock(at.Add(1 * time.Hour))
	be.step()
	at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
	countAfter2 := len(be.audits())

	// Recovery signal before 30m boundary (+29m59s) must be refused.
	be.setClock(at.Add(verifyAuditRetryCooldown - time.Second))
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
	be.step()
	if got := be.audits(); len(got) != countAfter2 {
		t.Fatalf("early recovery fired 1s before 30m cooldown boundary: got %d, want %d", len(got), countAfter2)
	}

	// At exact 30m boundary -> allowed!
	be.setClock(at.Add(verifyAuditRetryCooldown))
	be.step()
	if got := be.audits(); len(got) != countAfter2+1 {
		t.Fatalf("early recovery did not fire at exact 30m boundary: got %d, want %d", len(got), countAfter2+1)
	}
}

func TestRecoveryRetriesRespectSpacingCapAndLimitedRecovery(t *testing.T) {
	t.Run("infra recovery retries space out and cap at verifyRecoveryMaxRetries", func(t *testing.T) {
		be, id := limitedVerifyEnv(t)
		infraAttempts := []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "spent", Error: "out of usage"},
			{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate_limit"},
		}
		at := be.endVerifyWith(id, AuditFailed, "rate_limit", infraAttempts)
		for _, wait := range infraBackoffSchedule() {
			be.setClock(at.Add(wait))
			be.step()
			at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
		}

		// Recovery 1..3 each space out (30m, 2h, 6h) and fail again.
		recoveryWaits := []time.Duration{30 * time.Minute, 2 * time.Hour, 6 * time.Hour}
		for i, wait := range recoveryWaits {
			before := len(be.audits())
			if wait > 30*time.Minute {
				be.setClock(at.Add(wait - time.Minute))
				be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
				be.step()
				if got := be.audits(); len(got) != before {
					t.Fatalf("recovery %d fired before %s spacing: got %d, want %d", i+1, wait, len(got), before)
				}
			}
			be.setClock(at.Add(wait))
			be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
			be.step()
			if got := be.audits(); len(got) != before+1 {
				t.Fatalf("recovery %d did not fire after %s: got %d, want %d", i+1, wait, len(got), before+1)
			}
			at = be.endVerifyWith(be.auditID(), AuditFailed, "rate_limit", infraAttempts)
		}

		// 4th recovery must be refused even after 24h and another qualifying done audit.
		cappedCount := len(be.audits())
		be.setClock(at.Add(24 * time.Hour))
		be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
		be.step()
		if got := be.audits(); len(got) != cappedCount {
			t.Fatalf("exceeded verifyRecoveryMaxRetries (%d): got %d audits, want %d", verifyRecoveryMaxRetries, len(got), cappedCount)
		}
		if b := be.babysit(); b.State != BabysitNeedsPerson {
			t.Fatalf("after recovery cap babysit = %s %q, want needs_person", b.State, b.Wait)
		}
	})

	t.Run("limited exhausted audit auto-recovers once qualifying audit completes", func(t *testing.T) {
		be, id := limitedVerifyEnv(t)
		at := be.endVerify(id, AuditLimited)
		for range verifyLimitedMaxRetries {
			be.setClock(at.Add(verifyLimitedRetryAfter))
			be.step()
			at = be.endVerify(be.auditID(), AuditLimited)
		}
		exhaustedCount := len(be.audits())
		be.setClock(at.Add(2 * time.Hour))
		be.step()
		if b := be.babysit(); b.State != BabysitNeedsPerson {
			t.Fatalf("exhausted limited audit babysit = %s %q, want needs_person", b.State, b.Wait)
		}

		// Qualifying audit finishes cleanly -> auto-requeues and clears.
		be.setClock(at.Add(3 * time.Hour))
		be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
		be.s.CheckBabysits(be.ctx)
		if got := be.audits(); len(got) != exhaustedCount+1 {
			t.Fatalf("exhausted limited audit did not auto-requeue on recovery: got %d, want %d", len(got), exhaustedCount+1)
		}
	})
}

func TestSweepHandlesHardPlusInfraRetriesAndInMemoryCap(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	be.exec(`UPDATE babysits SET ended_at = 1, state = 'stopped'`)
	pr := be.pr(7)
	baseKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
	infraAttempts := `[{"model":"cursor/grok-4.7-high","round":0,"outcome":"busy","error":"rate_limit"}]`
	hardAttempts := `[{"model":"cursor/grok-4.7-high","round":0,"outcome":"error","error":"git error"}]`
	at := be.endVerifyWith(id, AuditFailed, "rate_limit", []AuditAttempt{{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "busy", Error: "rate_limit"}})

	// Seed 2 hard retry rows + 7 infra retry rows (9 total non-limited rows, but infraRetries=7 < 9).
	for i := range 2 {
		be.exec(fmt.Sprintf(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, request_key, attempts, created_at, finished_at)
			SELECT project_id, forge_id, repo, target, ref, to_sha, pr_id, 'failed', model, instructions, owner_id, '', '%s:verify-retry:h%d', '%s', %d, %d FROM code_audits WHERE id = %d`,
			baseKey, i, hardAttempts, at.UnixMilli()-10000, at.UnixMilli()-9000, id))
	}
	for i := range 7 {
		be.exec(fmt.Sprintf(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, status, model, instructions, owner_id, purpose, request_key, attempts, created_at, finished_at)
			SELECT project_id, forge_id, repo, target, ref, to_sha, pr_id, 'failed', model, instructions, owner_id, '', '%s:verify-retry:i%d', '%s', %d, %d FROM code_audits WHERE id = %d`,
			baseKey, i, infraAttempts, at.UnixMilli()-8000, at.UnixMilli()-7000, id))
	}
	beforeCount := len(be.audits())

	// After 2h recovery spacing + qualifying audit done, CheckAudits must NOT drop this PR in SQL prefilter!
	be.setClock(at.Add(3 * time.Hour))
	be.recordDoneQualifyingAudit("cursor/grok-4.7-high")
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != beforeCount+1 {
		t.Fatalf("CheckAudits SQL prefilter dropped PR with 2 hard + 7 infra retries: got %d, want %d", len(got), beforeCount+1)
	}

	// Verify in-memory start failures still cap at verifyAuditMaxRetries (2) even on an infra plan.
	be2, id2 := limitedVerifyEnv(t)
	be2.endVerifyWith(id2, AuditFailed, "rate_limit", []AuditAttempt{{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "busy", Error: "rate_limit"}})
	pr2 := be2.pr(7)
	key2 := fmt.Sprintf(prAuditKey, pr2.ID, strings.ToLower(pr2.HeadSHA))
	for range verifyAuditMaxRetries {
		be2.s.noteVerifyRetryFail(key2)
	}
	plan, ok := be2.s.verifyRetryPlanFor(be2.ctx, pr2)
	if !ok || !plan.exhausted || plan.canRecover {
		t.Fatalf("2 in-memory start failures on infra plan = (ok=%v exhausted=%v canRecover=%v), want (true, true, false)", ok, plan.exhausted, plan.canRecover)
	}
}
