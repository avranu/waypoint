package core

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// WP-2457: a verifying follow-up audit nothing could run says nothing about
// the change, so it is retried until something can.

// outageAttempts is how the audits of the incident (#4253, #4288) ended:
// cursor passed over for its usage limit, and every provider of the gateway
// cooling down. TestAuditAttemptRecordsOutage pins that Waypoint records
// these as outages.
var outageAttempts = []AuditAttempt{
	{Model: "cursor/grok-4.7-high", Outcome: "skipped", Error: "cursor/grok-4.7-high hit a usage limit recently; skipping to the next model", Outage: true},
	{Model: "gateway/audit", Outcome: "model", Error: "every provider failed", Outage: true},
}

// The waits are written out here so a change to them is a deliberate one.
var outageWaits = []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour}

func (be *bsEnv) endVerifyWith(id int64, attempts []AuditAttempt) time.Time {
	be.t.Helper()
	at := be.endVerify(id, AuditFailed)
	if _, err := be.s.db.W.Exec(`UPDATE code_audits SET attempts = ? WHERE id = ?`, attemptsJSON(attempts), id); err != nil {
		be.t.Fatal(err)
	}
	return at
}

// outlast ends the verifying audit id and each retry after it in an outage,
// until the retries that come before a person is asked are spent.
func (be *bsEnv) outlast(id int64) time.Time {
	be.t.Helper()
	at := be.endVerifyWith(id, outageAttempts)
	for n, wait := range outageWaits {
		before := len(be.audits())
		be.setClock(at.Add(wait - time.Millisecond))
		be.step()
		if got := be.audits(); len(got) != before {
			be.t.Fatalf("retry %d started before %s: %v", n+1, wait, got)
		}
		if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, fmt.Sprintf("try %d of %d", n+1, len(outageWaits))) {
			be.t.Fatalf("before retry %d babysit = %s %q, want it watching for the retry", n+1, b.State, b.Wait)
		}
		be.setClock(at.Add(wait))
		be.step()
		if got := be.audits(); len(got) != before+1 {
			be.t.Fatalf("retry %d not started after %s: %v", n+1, wait, got)
		}
		at = be.endVerifyWith(be.auditID(), outageAttempts)
	}
	return at
}

func (be *bsEnv) verifiedAndClear() {
	be.t.Helper()
	be.endAudit(be.auditBox(), "done")
	be.step()
	if r := be.reasons(7); strings.Contains(r, "without a verifying follow-up audit") {
		be.t.Fatalf("the hold outlived a clean verifying audit: %q", r)
	}
	if b := be.babysit(); b != nil && b.State == BabysitNeedsPerson {
		be.t.Fatalf("after a clean verifying audit babysit = %s %q", b.State, b.Wait)
	}
}

// Whether an attempt was an outage is recorded from what Waypoint knows when
// it ends, and never read back out of its error text.
func TestAuditAttemptRecordsOutage(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		outage bool
	}{
		{"server", true}, {"rate_limit", true}, {"unavailable", true}, {"unreachable", true}, {gatewayQueuedTooLong, true}, {GatewayStalled, true}, {"quota", true},
		{"timeout", false}, {"invalid_output", false}, {"body_too_large", false}, {"excluded_model", false},
	} {
		t.Run("gateway "+tc.kind, func(t *testing.T) {
			ae := newAgentEnv(t)
			taskGateway(t, ae.s)
			box := ae.gatewayBox()
			a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway/audit"}})
			if err != nil {
				t.Fatal(err)
			}
			// Words of the other sort than the kind's, to show they don't count.
			text := "HTTP 503: rate limit, provider unavailable"
			if tc.outage {
				text = "the model refused: bad request"
			}
			ae.finish(ae.takeOn(box).ID, "failed", map[string]any{"gateway_error": tc.kind}, text)
			got := ae.audit(a.ID)
			if len(got.Attempts) == 0 || got.Attempts[0].Outage != tc.outage {
				t.Fatalf("attempts = %+v, want outage %v", got.Attempts, tc.outage)
			}
		})
	}

	t.Run("the incident: usage limit, then the gateway's providers", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		box := ae.gatewayBox()
		ae.s.auditSpent.note(ae.s.now(), ae.admin.User.ID, "cursor", "grok-4.7-high")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"cursor/grok-4.7-high", "gateway/audit"}})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(ae.takeOn(box).ID, "failed", map[string]any{"gateway_error": "server"}, "every provider failed")
		got := ae.audit(a.ID)
		if got.Status != AuditFailed || len(got.Attempts) != 2 || !verifyAuditOutage(got.Status, got.Attempts) {
			t.Fatalf("audit = %s %+v, want it failed on an outage", got.Status, got.Attempts)
		}
	})
}

// Fable being out says nothing of the model the chain names, which ran next:
// when that one fails by itself, the audit failed, and isn't retried for as
// long as Fable is out.
func TestRefusedEscalationIsNoOutageOfTheChain(t *testing.T) {
	a := newEscalationAuditEnv(t)
	id := a.escalationAudit("feat", trustedAuditBar, "", AgentModel{CLI: "claude", Model: "sonnet"})
	j, in := a.claimAs(a.box)
	wantModel(t, "audit", in, testFableModel, "sonnet")
	a.finish(j.ID, "failed", nil, "claude reported an error: You've hit your weekly limit · resets Dec 24, 5pm (UTC)")
	a.work()
	again, in := a.claimAs(a.box)
	wantModel(t, "the audit again", in, "sonnet", "")
	a.finish(again.ID, "failed", nil, "claude reported an error: API Error: 400 invalid_request_error")
	a.work()
	got := a.audit(id)
	if got.Status != AuditFailed || len(got.Attempts) != 2 || !refusedEscalation(got.Attempts[0]) || got.Attempts[1].Outcome != "model" {
		t.Fatalf("audit = %s %+v, want it failed on Sonnet's own refusal after Fable's", got.Status, got.Attempts)
	}
	if verifyAuditOutage(got.Status, got.Attempts) {
		t.Fatalf("attempts %+v read as an outage, want an ordinary failure", got.Attempts)
	}
}

func TestVerifyAuditOutage(t *testing.T) {
	out := AuditAttempt{Outcome: "busy", Outage: true}
	in := func(round int, outcome string, outage bool) AuditAttempt {
		return AuditAttempt{Round: round, Outcome: outcome, Outage: outage}
	}
	fableOut := AuditAttempt{Outcome: "spent", Ran: testFableModel, Outage: true}
	for _, tc := range []struct {
		name     string
		status   string
		attempts []AuditAttempt
		want     bool
	}{
		{"limited", AuditLimited, nil, true},
		{"no attempts", AuditFailed, nil, false},
		{"only an outage", AuditFailed, []AuditAttempt{out}, true},
		{"a refusal beside an outage", AuditFailed, []AuditAttempt{out, in(0, "model", false)}, true},
		{"a paired model passed over beside an outage", AuditFailed, []AuditAttempt{in(0, "skipped", false), out}, true},
		{"a timeout beside an outage", AuditFailed, []AuditAttempt{in(0, "timeout", false), out}, false},
		{"a gateway_stalled timeout is an outage", AuditFailed, []AuditAttempt{{Round: 0, Outcome: "timeout", GatewayError: GatewayStalled, Outage: true}}, true},
		{"an unreadable answer beside an outage", AuditFailed, []AuditAttempt{out, in(0, "unreadable", false)}, false},
		{"an error beside an outage", AuditFailed, []AuditAttempt{out, in(0, "error", false)}, false},
		{"refusals only", AuditFailed, []AuditAttempt{in(0, "model", false)}, false},
		{"a gateway nobody set up", AuditFailed, []AuditAttempt{in(0, "unavailable", false)}, false},
		{"an outage in an earlier pass only", AuditFailed, []AuditAttempt{out, in(1, "model", false)}, false},
		{"a timeout in an earlier pass only", AuditFailed, []AuditAttempt{in(0, "timeout", false), in(1, "busy", true)}, true},
		{"Fable out, then the chain's model refused", AuditFailed, []AuditAttempt{fableOut, in(0, "model", false)}, false},
		{"Fable out, then the chain's model out", AuditFailed, []AuditAttempt{fableOut, out}, true},
		{"recorded before outages were", AuditFailed, []AuditAttempt{{Outcome: "busy", Error: "rate_limit"}}, false},
	} {
		if got := verifyAuditOutage(tc.status, tc.attempts); got != tc.want {
			t.Errorf("%s: outage = %v, want %v", tc.name, got, tc.want)
		}
	}
	for n, want := range append(slices.Clone(outageWaits), 6*time.Hour, 6*time.Hour) {
		if got := verifyOutageWait(n); got != want {
			t.Errorf("wait after %d retries = %s, want %s", n, got, want)
		}
	}
}

// The task's case: an armed pull request whose verifying audit spends every
// retry on an outage asks a person, once, and still clears by itself when a
// verifier is back.
func TestOutageVerifyingAuditClearsWithoutAPerson(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	at := be.outlast(id)
	be.step()
	b := be.babysit()
	if b.State != BabysitNeedsPerson {
		t.Fatalf("after %d retries babysit = %s %q, want a person asked", len(outageWaits), b.State, b.Wait)
	}
	for _, want := range []string{
		fmt.Sprintf("after %d retries", len(outageWaits)),
		"Waypoint retries it again at " + at.Add(6*time.Hour).UTC().Format("15:04") + " UTC",
		fmt.Sprintf("wp audit rerun %d", be.auditID()),
	} {
		if r := be.reasons(7); !strings.Contains(r, want) {
			t.Fatalf("hold = %q, want it to say %q", r, want)
		}
	}
	told := b.told

	found, err := be.s.doctorVerifyAuditHolds(be.ctx, be.clockNow(), func(int64, string) (string, bool) { return "", true })
	if err != nil || len(found) != 1 || found[0].Kind != "verify_audit_exhausted" || !strings.Contains(found[0].Detail, "Waypoint retries it again at") {
		t.Fatalf("doctor = %+v, %v, want the hold and its next retry", found, err)
	}

	// The outage goes on: the retries do too, and nobody is told again.
	for range 3 {
		before := len(be.audits())
		be.setClock(at.Add(6*time.Hour - time.Millisecond))
		be.step()
		if got := be.audits(); len(got) != before {
			t.Fatalf("retried within 6h: %v", got)
		}
		be.setClock(at.Add(6 * time.Hour))
		be.step()
		if got := be.audits(); len(got) != before+1 {
			t.Fatalf("no retry 6h on: %v", got)
		}
		at = be.endVerifyWith(be.auditID(), outageAttempts)
		be.step()
		if b := be.babysit(); b.State != BabysitNeedsPerson || b.told != told {
			t.Fatalf("babysit = %s told %q, want needs_person still told %q", b.State, b.told, told)
		}
	}

	be.setClock(at.Add(6 * time.Hour))
	be.step()
	if b := be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("while a retry runs babysit = %s %q", b.State, b.Wait)
	}
	be.verifiedAndClear()
}

// A round parked over the hold goes the same way: its request is withdrawn.
func TestParkedOutageVerifyingAuditUnparks(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	at := be.outlast(id)
	be.step()
	var carriedID int64
	if err := be.s.db.R.QueryRow(`SELECT min(id) FROM code_audits WHERE pr_id = ? AND status = 'done'`, be.pr(7).ID).Scan(&carriedID); err != nil {
		t.Fatal(err)
	}
	pr, b := be.pr(7), be.babysit()
	b.Round = 1
	b.Rounds = []BabysitRound{{
		N: 1, SHA: pr.HeadSHA, At: be.clockNow(), Assessor: true, Outcome: "done",
		Question: fmt.Sprintf("Can you confirm finding %d.1 is fixed or rerun the follow-up audit?", carriedID),
		Because:  "the follow-up audit's retries met an outage",
	}}
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.parkBabysit(be.ctx, b, pr, "the follow-up audit can't run", b.Rounds[0].Question, nil, false, nil, nil)
	if b = be.babysit(); b.State != BabysitNeedsPerson || !lastRound(b).ParkedAuditVerify {
		t.Fatalf("babysit = %s, round %+v, want it parked on the verifying audit", b.State, lastRound(b))
	}
	req, before := be.parkRequest(1), len(be.audits())

	be.setClock(at.Add(6 * time.Hour))
	be.s.CheckBabysits(be.ctx)
	if got := be.audits(); len(got) != before+1 {
		t.Fatalf("the parked pull request's audit wasn't retried: %v", got)
	}
	be.endAudit(be.auditBox(), "done")
	be.s.CheckBabysits(be.ctx)
	if b = be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("still parked after a clean verifying audit: %q", b.Wait)
	}
	if got := be.request(req.ID); got.State != RequestWithdrawn {
		t.Fatalf("park request = %q, want withdrawn", got.State)
	}
}

// A head that only carries the change, as after Waypoint's own migration
// renumber, takes over the failed audit and its schedule: it neither starts
// the count again nor is left with no audit at all.
func TestVerifyingRetryFollowsARenumberedHead(t *testing.T) {
	for _, tc := range []struct {
		name string
		try  func(be *bsEnv)
	}{
		{"babysit", (*bsEnv).step},
		{"sweep", func(be *bsEnv) { be.s.CheckAudits(be.ctx); be.s.Wait() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, id := limitedVerifyEnv(t)
			at := be.endVerifyWith(id, outageAttempts)
			be.setClock(at.Add(outageWaits[0]))
			be.step()
			at = be.endVerifyWith(be.auditID(), outageAttempts)

			be.s.recordRenumber(be.ctx, be.pr(7), "9999999cccc", "0200 -> 0201")
			be.s.Wait()
			be.pushMine("9999999cccc")
			be.ci("9999999cccc", CheckSuccess)
			if tc.name == "sweep" {
				be.exec(`UPDATE babysits SET ended_at = 1`)
			}

			be.setClock(at.Add(outageWaits[1] - time.Millisecond))
			tc.try(be)
			if got := be.audits(); len(got) != 3 {
				t.Fatalf("the new head started the count again: %v", got)
			}
			be.setClock(at.Add(outageWaits[1]))
			tc.try(be)
			if got := be.audits(); len(got) != 4 || !strings.Contains(got[3], "9999999cccc") {
				t.Fatalf("audits = %v, want a retry on the new head", got)
			}
			plan, ok := be.s.verifyRetryPlanFor(be.ctx, be.pr(7))
			if ok {
				t.Fatalf("a plan while the retry is queued: %+v", plan)
			}
			be.endVerifyWith(be.auditID(), outageAttempts)
			if plan, ok = be.s.verifyRetryPlanFor(be.ctx, be.pr(7)); !ok || plan.retries != 2 {
				t.Fatalf("plan = %+v, want both heads' 2 retries", plan)
			}
		})
	}
}

// A model that ran and failed is an ordinary failure, whatever else was out.
func TestMixedFailureStopsAtOrdinaryRetries(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	mixed := []AuditAttempt{{Model: "cursor/grok-4.7-high", Outcome: "timeout"}, outageAttempts[1]}
	at := be.endVerifyWith(id, mixed)
	for n := 1; n <= verifyAuditMaxRetries; n++ {
		be.setClock(at.Add(verifyAuditRetryCooldown))
		be.step()
		if got := be.audits(); len(got) != 2+n {
			t.Fatalf("retry %d not started: %v", n, got)
		}
		at = be.endVerifyWith(be.auditID(), mixed)
	}
	be.setClock(at.Add(48 * time.Hour))
	be.step()
	be.s.CheckAudits(be.ctx)
	be.s.Wait()
	if got := be.audits(); len(got) != 2+verifyAuditMaxRetries {
		t.Fatalf("more than %d retries: %v", verifyAuditMaxRetries, got)
	}
	if b, r := be.babysit(), be.reasons(7); b.State != BabysitNeedsPerson || strings.Contains(r, "Waypoint retries it") {
		t.Fatalf("babysit = %s, hold %q, want a person asked and no retry promised", b.State, r)
	}
}

// A retry that can't even start, as when the outage took the last runner
// away, is the same outage: it goes on being retried, and whoever was asked
// isn't asked again.
func TestOutageRetryThatCannotStartStaysTheSameOutage(t *testing.T) {
	noRunner := func(be *bsEnv) { be.exec(`DELETE FROM runners`) }

	t.Run("before a person is asked", func(t *testing.T) {
		be, id := limitedVerifyEnv(t)
		at := be.endVerifyWith(id, outageAttempts)
		be.step()
		told := be.babysit().told
		noRunner(be)
		be.setClock(at.Add(outageWaits[0]))
		be.step()
		if got := be.audits(); len(got) != 2 {
			t.Fatalf("a retry started with no runner: %v", got)
		}
		if b := be.babysit(); b.State != BabysitWatching || b.told != told {
			t.Fatalf("babysit = %s %q told %q, want it watching for the next retry", b.State, b.Wait, b.told)
		}
	})

	t.Run("after a person is asked", func(t *testing.T) {
		be, id := limitedVerifyEnv(t)
		at := be.outlast(id)
		be.step()
		told := be.babysit().told
		noRunner(be)
		before := len(be.audits())
		be.setClock(at.Add(6 * time.Hour))
		be.step()
		if got := be.audits(); len(got) != before {
			t.Fatalf("a retry started with no runner: %v", got)
		}
		if b := be.babysit(); b.State != BabysitNeedsPerson || b.told != told {
			t.Fatalf("babysit = %s told %q, want needs_person still told %q", b.State, b.told, told)
		}
		// The failed start keeps the schedule: the next retry is another 6h
		// on, not 30m (audit 4799.1).
		failedAt := at.Add(6 * time.Hour)
		plan, ok := be.s.verifyRetryPlanFor(be.ctx, be.pr(7))
		if !ok || plan.notBeforeMS != failedAt.Add(6*time.Hour).UnixMilli() {
			t.Fatalf("next retry at %v (ok %v), want %v", time.UnixMilli(plan.notBeforeMS).UTC(), ok, failedAt.Add(6*time.Hour).UTC())
		}
	})
}

// applyOutageBackfill runs the outage backfill migration against be's test DB,
// simulating an upgrade on a database that holds pre-WP-2457 failed verifying
// audits.
func applyOutageBackfill(t *testing.T, be *bsEnv) {
	t.Helper()
	sqlBytes, err := os.ReadFile("../db/migrations/0400_backfill_audit_attempt_outage.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(string(sqlBytes)); err != nil {
		t.Fatalf("apply outage backfill migration: %v", err)
	}
}

// WP-2643: verifying follow-up audits that failed before an instance upgraded
// to WP-2457 (such as ImageInn#34 audit #4340 on 2026-12-13, or a self-hosted
// instance that upgraded on 2026-12-18) have AuditAttempt.Outage backfilled
// once by the outage backfill migration so verifyAuditOutage stays strictly on Outage and
// CheckAudits retries them automatically without any human running wp audit rerun.
func TestLegacyPreWP2457OutageVerifyingAuditRecoversAutomatically(t *testing.T) {
	legacy4340 := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "skipped", Error: "cursor/grok-4.7-high hit a usage limit recently; skipping to the next model"},
		{Model: "cursor/grok-4.7-medium", Round: 0, Outcome: "skipped", Error: "cursor/grok-4.7-medium hit a usage limit recently; skipping to the next model"},
		{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "The audit through the gateway failed (server): none of the task's remaining models can run it"},
		{Model: "cursor/grok-4.7-high", Round: 1, Outcome: "skipped", Error: "cursor/grok-4.7-high hit a usage limit recently; skipping to the next model"},
		{Model: "cursor/grok-4.7-medium", Round: 1, Outcome: "skipped", Error: "cursor/grok-4.7-medium hit a usage limit recently; skipping to the next model"},
		{Model: "gateway/audit", Round: 1, Outcome: "model", Error: "The audit through the gateway failed (server): provider inferx is cooling down until 2026-12-14T03:30:11Z (from inferx/deepseek-v4.1-flash-1017-basic)"},
	}

	// Runtime verifyAuditOutage never inspects Error text (WP-2457 invariant).
	if verifyAuditOutage(AuditFailed, legacy4340) {
		t.Fatal("verifyAuditOutage must read only AuditAttempt.Outage, not Error text")
	}

	for name, legacyAt := range map[string]time.Time{
		"2026-12-13 ImageInn#34":      time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC),
		"2026-12-18 later deployment": time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
	} {
		t.Run("sweep auto-retries migrated legacy exhausted verifying audit/"+name, func(t *testing.T) {
			be, id := limitedVerifyEnv(t)
			pr := be.pr(7)
			baseKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
			be.endVerify(id, AuditFailed)
			if _, err := be.s.db.W.Exec(`UPDATE code_audits SET attempts = ?, created_at = ?, finished_at = ? WHERE id = ?`,
				attemptsJSON(legacy4340), legacyAt.Add(-time.Hour).UnixMilli(), legacyAt.UnixMilli(), id); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= verifyAuditMaxRetries; i++ {
				ts := legacyAt.Add(-time.Duration(i+1) * time.Hour).UnixMilli()
				if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, request_key, attempts, created_at, finished_at)
					VALUES (?, ?, ?, 'pr', ?, ?, 7, ?, ?, ?, ?, ?, ?)`,
					be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.ID, AuditFailed, be.admin.User.ID,
					fmt.Sprintf("%s:verify-retry:%d", baseKey, 900+i), attemptsJSON(legacy4340), ts-60_000, ts); err != nil {
					t.Fatal(err)
				}
			}

			// Before the backfill migration runs, legacy records without Outage are exhausted.
			if plan, ok := be.s.verifyRetryPlanFor(be.ctx, be.pr(7)); !ok || plan.outage || !plan.exhausted {
				t.Fatalf("before migration: plan = %+v (ok=%v), want outage=false exhausted=true", plan, ok)
			}

			// Applying the backfill migration sets Outage regardless of finished_at timestamp.
			applyOutageBackfill(t, be)

			plan, ok := be.s.verifyRetryPlanFor(be.ctx, be.pr(7))
			if !ok || !plan.outage || plan.exhausted {
				t.Fatalf("after migration: plan = %+v (ok=%v), want outage=true exhausted=false", plan, ok)
			}
			if r := be.reasons(7); !strings.Contains(r, "Waypoint retries it") {
				t.Fatalf("hold = %q, want automatic retry note", r)
			}

			// Server-side sweep automatically retries without any human running wp audit rerun.
			before := len(be.audits())
			be.setClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
			be.s.CheckAudits(be.ctx)
			be.s.Wait()
			if got := be.audits(); len(got) != before+1 {
				t.Fatalf("CheckAudits did not auto-retry legacy outage audit: %v", got)
			}
			be.verifiedAndClear()
		})
	}

	t.Run("legacy audit with timeout in last round stays ordinary failure after migration", func(t *testing.T) {
		be, id := limitedVerifyEnv(t)
		legacyMixed := append(slices.Clone(legacy4340), AuditAttempt{Model: "claude/sonnet", Round: 1, Outcome: "timeout", Error: "timed out"})
		be.endVerify(id, AuditFailed)
		if _, err := be.s.db.W.Exec(`UPDATE code_audits SET attempts = ? WHERE id = ?`, attemptsJSON(legacyMixed), id); err != nil {
			t.Fatal(err)
		}
		applyOutageBackfill(t, be)
		if plan, ok := be.s.verifyRetryPlanFor(be.ctx, be.pr(7)); !ok || plan.outage {
			t.Fatalf("mixed timeout audit became outage: %+v (ok=%v)", plan, ok)
		}
	})

	// Configuration failures also start with "no runner" but are recorded with
	// Outage=false: the backfill must leave them ordinary failures (c11114).
	for _, msg := range []string{
		"no runner has cursor installed and signed in",
		"no runner can run audits",
		"no runner of yours has cursor-agent installed and signed in (on the runner's machine: install it and sign in, then the runner sees it within a minute)",
	} {
		t.Run("configuration failure stays ordinary after migration/"+msg[:24], func(t *testing.T) {
			be, id := limitedVerifyEnv(t)
			be.endVerify(id, AuditFailed)
			cfg := []AuditAttempt{{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "unavailable", Error: msg}}
			if _, err := be.s.db.W.Exec(`UPDATE code_audits SET attempts = ? WHERE id = ?`, attemptsJSON(cfg), id); err != nil {
				t.Fatal(err)
			}
			applyOutageBackfill(t, be)
			got, err := be.s.auditRow(be.ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if verifyAuditOutage(AuditFailed, got.Attempts) {
				t.Fatalf("%q was backfilled as an outage: %+v", msg, got.Attempts)
			}
		})
	}
	for _, msg := range []string{"no runner with cursor is online", "no runner took it in 5m", "no runner can take it"} {
		t.Run("outage runner failure backfilled/"+msg, func(t *testing.T) {
			be, id := limitedVerifyEnv(t)
			be.endVerify(id, AuditFailed)
			legacy := []AuditAttempt{{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "unavailable", Error: msg}}
			if _, err := be.s.db.W.Exec(`UPDATE code_audits SET attempts = ? WHERE id = ?`, attemptsJSON(legacy), id); err != nil {
				t.Fatal(err)
			}
			applyOutageBackfill(t, be)
			got, err := be.s.auditRow(be.ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if !verifyAuditOutage(AuditFailed, got.Attempts) {
				t.Fatalf("%q was not backfilled as an outage: %+v", msg, got.Attempts)
			}
		})
	}
}

// WP-2643: a PR parked in needs_person over a question naming the failed
// verifying audit ID (e.g. "wp audit rerun 4340") must match
// unverifiedAuditHoldFindings, clarify that job tokens lack audits.run, and
// auto-retry + auto-unpark once providers recover.
func TestParkedLegacyOutageAuditNamingFailedAuditIDAutoUnparks(t *testing.T) {
	// The two sweeps run on their own clocks: either may retry the audit.
	for name, auditsFirst := range map[string]bool{"babysit sweep first": false, "audits sweep first": true} {
		t.Run(name, func(t *testing.T) { testParkedLegacyOutageUnparks(t, auditsFirst) })
	}
}

func testParkedLegacyOutageUnparks(t *testing.T, auditsFirst bool) {
	be, verifyID := limitedVerifyEnv(t)
	legacyAt := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	legacyAttempts := []AuditAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "skipped", Error: "cursor/grok-4.7-high hit a usage limit recently; skipping to the next model"},
		{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "The audit through the gateway failed (server): provider inferx is cooling down until 2026-12-14T03:30:11Z"},
	}
	be.endVerify(verifyID, AuditFailed)
	if _, err := be.s.db.W.Exec(`UPDATE code_audits SET attempts = ?, created_at = ?, finished_at = ? WHERE id = ?`,
		attemptsJSON(legacyAttempts), legacyAt.Add(-time.Hour).UnixMilli(), legacyAt.UnixMilli(), verifyID); err != nil {
		t.Fatal(err)
	}
	applyOutageBackfill(t, be)

	// Insert an unrelated failed audit on a different head SHA and a cancelled
	// audit on the current head to verify failedHeadAudits excludes both (5401.15).
	pr := be.pr(7)
	otherHeadKey := fmt.Sprintf(prAuditKey, pr.ID, "deadbeef0000")
	cancelledKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA)) + ":verify-retry:999"
	resOther, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, request_key, created_at)
		VALUES (?, ?, ?, 'pr', 'deadbeef0000', ?, 7, ?, ?, ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, AuditFailed, be.admin.User.ID, otherHeadKey, legacyAt.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	otherID, _ := resOther.LastInsertId()
	resCancelled, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, 7, ?, ?, ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.ID, AuditCancelled, be.admin.User.ID, cancelledKey, legacyAt.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	cancelledID, _ := resCancelled.LastInsertId()

	// Confirm unverifiedAuditHoldFindings includes the failed verifying audit ID
	// alongside the finding's audit ID, and excludes unrelated/cancelled audits.
	fs, as, err := be.s.unverifiedAuditHoldFindings(be.ctx, pr)
	if err != nil || len(fs) == 0 || !slices.Contains(as, verifyID) {
		t.Fatalf("unverifiedAuditHoldFindings = %v / %v (%v), want verifyID %d included", fs, as, err, verifyID)
	}
	if slices.Contains(as, otherID) || slices.Contains(as, cancelledID) {
		t.Fatalf("unverifiedAuditHoldFindings included unrelated/cancelled audits: got=%v other=%d cancelled=%d", as, otherID, cancelledID)
	}
	if namesUnverifiedAudit(fmt.Sprintf("Can you run wp audit rerun %d?", otherID), fs, as) {
		t.Fatalf("unrelated audit %d unexpectedly matched namesUnverifiedAudit", otherID)
	}
	// Remove the synthetic plain-cancelled audit on pr.HeadSHA so verifyRetryGate
	// does not treat it as a manual cancellation blocking automatic retries.
	if _, err := be.s.db.W.Exec(`DELETE FROM code_audits WHERE id = ?`, cancelledID); err != nil {
		t.Fatal(err)
	}

	// Simulate an existing pre-deploy park whose assessor asked a person to run
	// `wp audit rerun <verifyID>` because its job token lacked audits.run
	// (ParkedAuditVerify was false before this fix).
	b := be.babysit()
	b.Round = 1
	b.JobID = 0
	b.Rounds = []BabysitRound{{
		N: 1, SHA: pr.HeadSHA, At: legacyAt.Add(time.Hour), Assessor: true, Outcome: "done",
		Question: fmt.Sprintf("Can you re-run verifying audit %d (wp audit rerun %d)?", verifyID, verifyID),
		Because:  "babysitter token lacks permission",
	}}
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.parkBabysit(be.ctx, b, pr, "verifying audit failed", b.Rounds[0].Question, nil, false, nil, nil)
	// Clear ParkedAuditVerify to also test pre-deploy backfill on CheckBabysits.
	b = be.babysit()
	b.Rounds[0].ParkedAuditVerify = false
	raw, _ = json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	req := be.parkRequest(1)

	// Verify assessorPrompt warns against asking a person to run wp audit rerun
	// for an auto-retrying verifying audit, and unverifiedHold clarifies audits.run.
	prompt := be.s.assessorPrompt(be.ctx, b, pr, &b.Rounds[0], &PRTodo{}, "test")
	// The round's own text does not contain the guidance phrase, so removing
	// assessorPrompt's guidance fails this assertion (c11115).
	const guidance = "to run `wp audit rerun` on a verifying follow-up audit that Waypoint is already retrying automatically (job tokens intentionally lack `audits.run`"
	if !strings.Contains(prompt, guidance) {
		t.Errorf("assessorPrompt lacks the audits.run / wp audit rerun guidance:\n%s", prompt)
	}

	before := len(be.audits())
	be.setClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	if auditsFirst {
		be.s.CheckAudits(be.ctx)
		be.s.Wait()
	}
	be.s.CheckBabysits(be.ctx)
	if got := be.audits(); len(got) != before+1 {
		t.Fatalf("the sweeps did not auto-retry parked legacy outage audit: %v", got)
	}
	if b = be.babysit(); !lastRound(b).ParkedAuditVerify {
		t.Fatalf("ParkedAuditVerify not backfilled on parked legacy outage PR: %+v", lastRound(b))
	}
	be.endAudit(be.auditBox(), "done")
	be.s.CheckBabysits(be.ctx)
	if b = be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("still parked after fresh verifying audit succeeded: %q", b.Wait)
	}
	if got := be.request(req.ID); got.State != RequestWithdrawn {
		t.Fatalf("park request = %q, want withdrawn", got.State)
	}
}

// Audit 5568.3: when a person manually reruns a failed verifying audit via
// RerunAudit (suffixing the old audit's request_key with :rerun:<id>),
// failedHeadAudits must still recognize the old audit ID so pre-deploy parks
// asking for `wp audit rerun <oldID>` backfill ParkedAuditVerify and lift once
// the rerun succeeds.
func TestParkedLegacyOutageManualRerunUnparks(t *testing.T) {
	be, verifyID := limitedVerifyEnv(t)
	legacyAt := time.Date(2026, 12, 13, 19, 10, 0, 0, time.UTC)
	be.endVerify(verifyID, AuditFailed)
	if _, err := be.s.db.W.Exec(`UPDATE code_audits SET attempts = ?, created_at = ?, finished_at = ? WHERE id = ?`,
		attemptsJSON([]AuditAttempt{{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "model crashed"}}),
		legacyAt.Add(-time.Minute).UnixMilli(), legacyAt.UnixMilli(), verifyID); err != nil {
		t.Fatal(err)
	}
	pr := be.pr(7)

	// Pre-deploy park whose question names `wp audit rerun <verifyID>` with
	// ParkedAuditVerify=false.
	b := be.babysit()
	b.Round = 1
	b.JobID = 0
	b.Rounds = []BabysitRound{{
		N: 1, SHA: pr.HeadSHA, At: legacyAt.Add(time.Hour), Assessor: true, Outcome: "done",
		Question: fmt.Sprintf("Can you re-run verifying audit %d (wp audit rerun %d)?", verifyID, verifyID),
		Because:  "ordinary retries exhausted",
	}}
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "job_id": nil, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.parkBabysit(be.ctx, b, pr, "verifying audit failed", b.Rounds[0].Question, nil, false, nil, nil)
	b = be.babysit()
	b.Rounds[0].ParkedAuditVerify = false
	raw, _ = json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	req := be.parkRequest(1)

	// Seed a paired :2 peer on pr.HeadSHA so RerunAudit takes the
	// rerunPairedEndedPRAudit path and rotates verifyID's request_key to
	// "<verifyKey>:rerun:<verifyID>".
	peerKey := fmt.Sprintf(prAuditSecondKey, pr.ID, strings.ToLower(pr.HeadSHA))
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(
			project_id, forge_id, repo, target, base, ref, to_sha, pr_id, pr_number,
			status, model, instructions, owner_id, purpose, request_key, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', 'main', ?, ?, ?, ?, 'failed', 'gateway/audit', ?, ?, '', ?, ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number,
		DefaultAuditInstructions, be.admin.User.ID, peerKey,
		legacyAt.Add(-time.Minute).UnixMilli(), legacyAt.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Person manually runs `wp audit rerun <verifyID>`, which rotates verifyID's
	// request_key to `<verifyKey>:rerun:<verifyID>` and queues a new audit.
	if _, err := be.s.RerunAudit(be.ctx, be.admin, verifyID, ""); err != nil {
		t.Fatalf("RerunAudit(%d): %v", verifyID, err)
	}
	var rotatedKey string
	if err := be.s.db.R.QueryRow(`SELECT request_key FROM code_audits WHERE id = ?`, verifyID).Scan(&rotatedKey); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rotatedKey, ":rerun:") {
		t.Fatalf("expected :rerun: suffix on verifyID %d, got %q", verifyID, rotatedKey)
	}

	fs, as, err := be.s.unverifiedAuditHoldFindings(be.ctx, pr)
	if err != nil || len(fs) == 0 || !slices.Contains(as, verifyID) {
		t.Fatalf("after manual rerun: unverifiedAuditHoldFindings = %v / %v (%v), want verifyID %d still included", fs, as, err, verifyID)
	}

	be.s.CheckBabysits(be.ctx)
	if b = be.babysit(); !lastRound(b).ParkedAuditVerify {
		t.Fatalf("ParkedAuditVerify not backfilled after manual rerun: %+v", lastRound(b))
	}

	be.endAudit(be.auditBox(), "done")
	be.s.CheckBabysits(be.ctx)
	if b = be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("still parked after manual rerun succeeded: %q", b.Wait)
	}
	if got := be.request(req.ID); got.State != RequestWithdrawn {
		t.Fatalf("park request = %q, want withdrawn after manual rerun succeeded", got.State)
	}
}
