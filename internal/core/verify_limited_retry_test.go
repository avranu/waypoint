package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The retry-later behaviour of a verifying follow-up audit that ended limited
// (every model out of quota or unavailable): it doesn't spend the fast-retry
// budget, waits for the quota to come back, and is capped (WP-2337). The
// numbers are written out here so a change to them is a deliberate one.
const (
	testLimitedAfter = 6 * time.Hour
	testLimitedCap   = 4
)

// limitedVerifyEnv holds a pull request whose agent-marked fix waits on a
// verifying follow-up audit, which is queued; the returned id is its audit.
func limitedVerifyEnv(t *testing.T) (*bsEnv, int64) {
	t.Helper()
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))
	be.endAudit(box, "done", [2]string{"high", "Carried security bug"})
	carriedID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:77' WHERE id = %d`, carriedID))
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("8888888bbbb")
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "fixed",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("expected the verifying audit queued, got %v", got)
	}
	return be, be.auditID()
}

// endVerify ends audit id in status now and returns when.
func (be *bsEnv) endVerify(id int64, status string) time.Time {
	at := be.clockNow()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, id))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, status, at.UnixMilli(), id))
	return at
}

func TestLimitedVerifyingAuditRetriesLaterNotAtOnce(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	at := be.endVerify(id, AuditLimited)

	// Past the fast cooldown, before the quota is due back: nothing starts.
	be.setClock(at.Add(verifyAuditRetryCooldown + time.Minute))
	be.step()
	be.setClock(at.Add(testLimitedAfter - time.Millisecond))
	be.step()
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("retried a limited audit before %s: %v", testLimitedAfter, got)
	}
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("while a retry is scheduled babysit = %s %q, want watching", b.State, b.Wait)
	}

	// Limited attempts don't spend the fast budget: three more each start
	// once the wait is over, though verifyAuditMaxRetries is only 2.
	for n := 1; n <= 3; n++ {
		be.setClock(at.Add(testLimitedAfter))
		be.step()
		if got := be.audits(); len(got) != 2+n {
			t.Fatalf("limited retry %d not started after %s: %v", n, testLimitedAfter, got)
		}
		at = be.endVerify(be.auditID(), AuditLimited)
	}
}

func TestLimitedVerifyingAuditStopsAfterCapAndAsksAPerson(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	at := be.endVerify(id, AuditLimited)
	for n := 1; n <= testLimitedCap; n++ {
		be.setClock(at.Add(testLimitedAfter))
		be.step()
		if got := be.audits(); len(got) != 2+n {
			t.Fatalf("limited retry %d not started: %v", n, got)
		}
		at = be.endVerify(be.auditID(), AuditLimited)
	}
	be.setClock(at.Add(10 * testLimitedAfter))
	be.step()
	if got := be.audits(); len(got) != 2+testLimitedCap {
		t.Fatalf("started more than %d limited retries: %v", testLimitedCap, got)
	}
	reasons := be.reasons(7)
	if !strings.Contains(reasons, fmt.Sprintf("ran out of model quota after %d retries", testLimitedCap)) || !strings.Contains(reasons, "wp audit rerun") {
		t.Fatalf("hold after the cap = %q, want the ask for a person", reasons)
	}
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("after the cap babysit = %s %q, want needs_person", b.State, b.Wait)
	}
}

func TestFailedVerifyingAuditStillStopsAtTwoRetries(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	at := be.endVerify(id, AuditFailed)
	for n := 1; n <= verifyAuditMaxRetries; n++ {
		be.setClock(at.Add(verifyAuditRetryCooldown))
		be.step()
		if got := be.audits(); len(got) != 2+n {
			t.Fatalf("failed retry %d not started: %v", n, got)
		}
		at = be.endVerify(be.auditID(), AuditFailed)
	}
	be.setClock(at.Add(10 * testLimitedAfter))
	be.step()
	if got := be.audits(); len(got) != 2+verifyAuditMaxRetries {
		t.Fatalf("a failing audit retried more than %d times: %v", verifyAuditMaxRetries, got)
	}
	if r := be.reasons(7); !strings.Contains(r, "failed after 2 retries") {
		t.Fatalf("hold = %q, want the ask for a person", r)
	}
}

func TestLimitedAttemptDoesNotSpendFastRetryBudget(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	at := be.endVerify(id, AuditLimited)
	be.setClock(at.Add(testLimitedAfter))
	be.step()
	at = be.endVerify(be.auditID(), AuditFailed)
	// Two real failures after the limited one still get their two retries.
	for n := 1; n <= verifyAuditMaxRetries; n++ {
		be.setClock(at.Add(verifyAuditRetryCooldown))
		be.step()
		if got := be.audits(); len(got) != 2+n+1 {
			t.Fatalf("failed retry %d after a limited one not started: %v", n, got)
		}
		at = be.endVerify(be.auditID(), AuditFailed)
	}
	be.setClock(at.Add(10 * testLimitedAfter))
	be.step()
	if got := be.audits(); len(got) != 2+1+verifyAuditMaxRetries {
		t.Fatalf("more retries than the budgets allow: %v", got)
	}
}

func TestScheduledLimitedRetryNamesItsTime(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	at := be.endVerify(id, AuditLimited)
	be.setClock(at.Add(time.Hour))
	be.step()
	want := fmt.Sprintf("Waypoint retries it at %s UTC, try 1 of %d", at.Add(testLimitedAfter).UTC().Format("15:04"), testLimitedCap)
	reasons := be.reasons(7)
	if !strings.Contains(reasons, "ran out of model quota") || !strings.Contains(reasons, want) {
		t.Fatalf("scheduled-retry reason = %q, want it to say %q", reasons, want)
	}
	if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, want) {
		t.Fatalf("babysit = %s %q, want watching with %q", b.State, b.Wait, want)
	}
}

// A retry that can never run (a fork head) mustn't be promised.
func TestLimitedRetryNotPromisedForForkHead(t *testing.T) {
	be, id := limitedVerifyEnv(t)
	be.exec(`UPDATE pull_requests SET head_repo = 'someone/fork' WHERE id = (SELECT pr_id FROM code_audits WHERE id = ` + itoa64(id) + `)`)
	at := be.endVerify(id, AuditLimited)
	be.setClock(at.Add(time.Hour))
	if r := be.reasons(7); strings.Contains(r, "Waypoint retries it") {
		t.Fatalf("hold promises a retry that can't run: %q", r)
	}
}
