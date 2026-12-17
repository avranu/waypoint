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

// endVerify ends audit id in status now and returns when; a failed one failed
// on an ordinary error (endVerifyWith ends it on others).
func (be *bsEnv) endVerify(id int64, status string) time.Time {
	at := be.clockNow()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, id))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, status, at.UnixMilli(), id))
	if status == AuditFailed {
		// As settleAuditMode records it: the model that ran failed by itself.
		be.exec(fmt.Sprintf(`UPDATE code_audits SET attempts = '[{"model":"gateway/audit","round":0,"outcome":"error"}]' WHERE id = %d`, id))
	}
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

// After the cap a person is asked, and the retries go on (WP-2457).
func TestLimitedVerifyingAuditAsksAPersonAfterCapAndKeepsTrying(t *testing.T) {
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
	be.setClock(at.Add(testLimitedAfter - time.Millisecond))
	be.step()
	if got := be.audits(); len(got) != 2+testLimitedCap {
		t.Fatalf("retried within %s: %v", testLimitedAfter, got)
	}
	reasons := be.reasons(7)
	if !strings.Contains(reasons, fmt.Sprintf("ran out of model quota after %d retries", testLimitedCap)) || !strings.Contains(reasons, "wp audit rerun") {
		t.Fatalf("hold after the cap = %q, want the ask for a person", reasons)
	}
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("after the cap babysit = %s %q, want needs_person", b.State, b.Wait)
	}
	be.setClock(at.Add(testLimitedAfter))
	be.step()
	if got := be.audits(); len(got) != 2+testLimitedCap+1 {
		t.Fatalf("no retry %s after the cap: %v", testLimitedAfter, got)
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

// A retry that can never run mustn't be promised: the hold says what
// retryFailedVerifyingAudit would do, for each thing that stops it (audit
// 4227.1, after 4223.1 covered only some).
func TestLimitedRetryNotPromisedWhenItCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block func(be *bsEnv, prID, verifyID int64)
	}{
		{"fork head", func(be *bsEnv, prID, _ int64) {
			be.exec(fmt.Sprintf(`UPDATE pull_requests SET head_repo = 'someone/fork' WHERE id = %d`, prID))
		}},
		{"no babysit owner", func(be *bsEnv, prID, _ int64) {
			be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_by = NULL, author = 'stranger', forge_author = 'stranger' WHERE id = %d`, prID))
		}},
		{"head's audit cancelled", func(be *bsEnv, prID, verifyID int64) {
			be.exec(fmt.Sprintf(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, owner_id, purpose, created_at, finished_at)
				SELECT project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, 'cancelled', model, instructions, owner_id, '', created_at + 1, finished_at
				FROM code_audits WHERE id = %d`, verifyID))
		}},
		{"conflict with base", func(be *bsEnv, prID, _ int64) {
			be.exec(fmt.Sprintf(`UPDATE pull_requests SET mergeable = 0, mergeable_since = NULL, head_at = NULL WHERE id = %d`, prID))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, id := limitedVerifyEnv(t)
			at := be.endVerify(id, AuditLimited)
			tc.block(be, be.pr(7).ID, id)
			be.setClock(at.Add(time.Hour))
			r := be.reasons(7)
			if !strings.Contains(r, "marked fixed by an agent") {
				t.Fatalf("hold = %q, want the agent-marked fix still holding", r)
			}
			if strings.Contains(r, "Waypoint retries it") {
				t.Fatalf("hold promises a retry that can't run: %q", r)
			}
		})
	}
}

// An agent's merge, refused while a limited verifying audit waits hours for
// its retry, names the retry and doesn't say to merge again "once it
// finishes": no audit is running (audit 4227.2).
func TestMergeRefusalNamesScheduledLimitedRetry(t *testing.T) {
	e, pull, verifyID, _, _ := uncheckedPostCheckPR(t)
	at := e.clockNow()
	e.exec(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = ?`, verifyID)
	e.exec(`UPDATE code_audits SET status = ?, finished_at = ? WHERE id = ?`, AuditLimited, at.UnixMilli(), verifyID)
	e.setClock(at.Add(time.Hour))
	mr, err := e.s.MergePR(e.ctx, e.ag, pull.ID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatal(err)
	}
	if mr == nil || !mr.ByHand || mr.Armed || len(mr.Reasons) == 0 {
		t.Fatalf("MergePR with a limited verifying audit = %+v, want refused", mr)
	}
	r := mr.Reasons[0]
	want := fmt.Sprintf("Waypoint retries it at %s UTC", at.Add(testLimitedAfter).UTC().Format("15:04"))
	if !strings.Contains(r, want) || strings.Contains(r, "once it finishes") {
		t.Fatalf("refusal = %q, want it to name %q and not ask to retry once it finishes", r, want)
	}
}

// A retry that's already due, held back for a while, isn't promised for a
// time that has passed (audit 4227.1).
func TestDueRetryNotPromisedForAPastTime(t *testing.T) {
	p := verifyRetryPlan{limited: true, try: 1, of: testLimitedCap, notBeforeMS: 1_000}
	if got := p.scheduledNote(2_000); strings.Contains(got, " UTC") || !strings.Contains(got, "on its next check") {
		t.Fatalf("note for a due retry = %q", got)
	}
}
