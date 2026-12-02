package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// dagContains returns a Contains predicate for a commit graph specified as
// child -> parents.
func dagContains(parents map[string][]string) func(sha, headSHA string) (bool, error) {
	return func(sha, headSHA string) (bool, error) {
		if sameSHA(sha, headSHA) {
			return true, nil
		}
		seen := map[string]bool{}
		queue := []string{headSHA}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if seen[cur] {
				continue
			}
			seen[cur] = true
			for _, p := range parents[cur] {
				if sameSHA(p, sha) {
					return true, nil
				}
				queue = append(queue, p)
			}
		}
		return false, nil
	}
}

func (be *bsEnv) jobState(id int64) string {
	be.t.Helper()
	var st string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, id).Scan(&st); err != nil {
		be.t.Fatalf("read runner job %d: %v", id, err)
	}
	return st
}

// A fast-forward push that changes the diff cancels both a running PR audit
// (and its runner job) and a queued PR audit targeting the superseded commit.
func TestSupersededPRAuditCancelledOnFastForwardPush(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{
		shaB: {shaA},
	}))
	pr := be.openMine()
	id := be.auditID()
	job := be.takeAudit(box)

	be.pushMine(shaB)

	got, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditCancelled {
		t.Fatalf("running audit after fast-forward push = %s (error %q), want cancelled", got.Status, got.Error)
	}
	if !strings.Contains(got.Error, "Superseded by push to "+short(shaB)) {
		t.Errorf("cancel error = %q, want mention of push to %s", got.Error, short(shaB))
	}
	if st := be.jobState(job.ID); st != "cancelled" {
		t.Errorf("runner job %d state = %q, want cancelled", job.ID, st)
	}
	if !be.owes(be.pr(pr.Number)) {
		t.Error("new head should still owe its own audit after the superseded audit was cancelled")
	}

	// Now verify a queued audit (no runner took it yet) is also cancelled on the next push.
	const shaC = "9999999cccc"
	be.sg.setContainsFn(dagContains(map[string][]string{
		shaB: {shaA},
		shaC: {shaB},
	}))
	be.ready(be.pr(pr.Number))
	idB := be.auditID()
	if idB == id {
		t.Fatalf("no audit created for %s", shaB)
	}
	aB, err := be.s.auditRow(be.ctx, idB)
	if err != nil || aB.JobID == nil {
		t.Fatalf("audit for %s = %+v %v", shaB, aB, err)
	}
	// Make it queued with no job (as during retry wait) to exercise the pure AuditQueued path.
	be.exec("UPDATE code_audits SET status = 'queued', job_id = NULL WHERE id = " + itoa64(idB))

	be.pushMine(shaC)

	gotB, err := be.s.GetAudit(be.ctx, be.admin, idB)
	if err != nil {
		t.Fatal(err)
	}
	if gotB.Status != AuditCancelled || !strings.Contains(gotB.Error, short(shaC)) {
		t.Fatalf("queued audit after push = %s %q, want cancelled for %s", gotB.Status, gotB.Error, short(shaC))
	}
}

// Multi-commit ancestry (A -> B -> C) cancels A's audit when C is pushed.
func TestSupersededPRAuditMultiHopPushCancelsEarlierHeads(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
		shaC = "9999999cccc"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{
		shaB: {shaA},
		shaC: {shaB},
	}))
	be.openMine()
	id := be.auditID()
	be.takeAudit(box)

	be.pushMine(shaC)

	got, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditCancelled {
		t.Fatalf("multi-hop push left audit %s, want cancelled", got.Status)
	}
}

// A clean base merge carrying the same diff (sameChangeHeads) must NOT cancel
// the earlier head's audit, even though the earlier head is a strict ancestor;
// a base merge whose diff changed (e.g. conflict resolution) is not carried
// and DOES cancel the superseded audit.
func TestBaseMergeCarryDoesNotCancelPRAudit(t *testing.T) {
	const (
		shaA     = "7777777aaaa"
		shaMain  = "1111111main"
		shaMerge = "8888888bbbb"
	)
	for _, tc := range []struct {
		name       string
		mergeDiff  string
		wantStatus string
		dropDiffs  bool
		carryFails bool // carryDecision can't read the merge's parents: no carry is recorded
	}{
		{"clean base merge carries and keeps audit", sampleDiff, AuditRunning, false, false},
		{"conflict-resolving base merge changes diff and cancels audit", diffPlus("conflict.txt"), AuditCancelled, false, false},
		{"merge over a head with no recorded diff is ambiguous and keeps audit", sampleDiff, AuditRunning, true, false},
		{"clean base merge whose carry failed keeps audit (2662.2)", sampleDiff, AuditRunning, false, true},
		{"conflict-resolving base merge whose carry failed cancels audit", diffPlus("conflict.txt"), AuditCancelled, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			box := be.auditBox()
			be.auditOn()
			be.sg.parents = map[string][]string{
				shaMerge: {shaA, shaMain},
			}
			be.sg.setContainsFn(dagContains(be.sg.parents))
			be.diffs = map[string]string{
				shaA:     sampleDiff,
				shaMerge: tc.mergeDiff,
			}

			pr := be.openMine()
			id := be.auditID()
			be.takeAudit(box)
			if tc.dropDiffs {
				if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM reviewed_heads WHERE pr_id = ?`, pr.ID); err != nil {
					t.Fatal(err)
				}
			}

			if tc.carryFails {
				be.sg.sm.Lock()
				be.sg.parents = nil
				be.sg.sm.Unlock()
			}

			be.pushMine(shaMerge)
			be.s.CheckAudits(be.ctx) // the periodic sweep decides as the push did
			be.s.Wait()

			after := be.pr(pr.Number)
			if tc.wantStatus == AuditRunning && !tc.dropDiffs && !tc.carryFails && (!sameSHA(after.carriedSHA, shaMerge) || !sameSHA(after.carriedFromSHA, shaA)) {
				t.Fatalf("clean base merge did not carry: carried=%q from=%q", after.carriedSHA, after.carriedFromSHA)
			}
			got, err := be.s.GetAudit(be.ctx, be.admin, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.wantStatus {
				t.Fatalf("%s: audit status = %s (%q), want %s", tc.name, got.Status, got.Error, tc.wantStatus)
			}
		})
	}
}

// A Waypoint merge-queue renumber commit carries the change—whether recorded
// before the webhook, when the webhook beats recordRenumber during an in-flight
// renumber, or when recordRenumber runs between carryDecision and recordPR's
// write tx—and must NOT cancel the earlier head's audit even after renumberEnd
// and a CheckAudits sweep.
func TestRenumberCarryAndInFlightRenumberDoNotCancelPRAudit(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaR = "8888888bbbb"
	)
	cases := []string{
		"recorded before webhook",
		"webhook beats recordRenumber while in flight",
		"recordRenumber races between carryDecision and recordPR write",
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			box := be.auditBox()
			be.auditOn()
			be.sg.parents = map[string][]string{
				shaR: {shaA},
			}
			be.sg.setContainsFn(dagContains(be.sg.parents))

			pr := be.openMine()
			id := be.auditID()
			be.takeAudit(box)

			switch name {
			case "recorded before webhook":
				be.s.recordRenumber(be.ctx, pr, shaR, "0224.sql to 0228.sql")
				be.pushMine(shaR)
			case "webhook beats recordRenumber while in flight":
				be.s.renumberBegin(pr.ID)
				be.pushMine(shaR)
				be.s.recordRenumber(be.ctx, pr, shaR, "0224.sql to 0228.sql")
				be.s.renumberEnd(pr.ID)
			case "recordRenumber races between carryDecision and recordPR write":
				// Simulate carryDecision missing isRenumberCommit (e.g. CommitParents
				// absent or not yet recorded), then recordRenumber inserting pr_events
				// before recordPR writes shaR, and renumberEnd clearing the guard.
				be.sg.parents = nil // forces carryDecision to return nil before s.write
				be.s.recordRenumber(be.ctx, pr, shaR, "0224.sql to 0228.sql")
				be.pushMine(shaR)
			}

			// Subsequent CheckAudits sweep must also leave the carried audit running.
			be.s.CheckAudits(be.ctx)
			be.s.Wait()

			after := be.pr(pr.Number)
			if !sameSHA(after.carriedSHA, shaR) || !sameSHA(after.carriedFromSHA, shaA) {
				t.Fatalf("%s: renumber did not carry: carried=%q from=%q", name, after.carriedSHA, after.carriedFromSHA)
			}
			heads, err := be.s.sameChangeHeads(be.ctx, after)
			if err != nil || !slices.ContainsFunc(heads, func(h string) bool { return sameSHA(h, shaA) }) {
				t.Fatalf("%s: sameChangeHeads = %v (%v), want %s included", name, heads, err, shaA)
			}
			got, err := be.s.GetAudit(be.ctx, be.admin, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != AuditRunning {
				t.Fatalf("%s: audit status = %s (%q), want running", name, got.Status, got.Error)
			}
		})
	}
}

// When ancestry or live forge state cannot be reliably confirmed, leave the
// audit alone (fail safe).
func TestSupersededPRAuditFailsSafeWhenStalenessUnreliable(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	cases := []struct {
		name  string
		setup func(be *bsEnv)
		push  func(be *bsEnv)
	}{
		{
			name: "contains returns error",
			setup: func(be *bsEnv) {
				be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
					return false, errors.New("forge 502")
				})
			},
		},
		{
			name: "diverged force-push",
			setup: func(be *bsEnv) {
				be.sg.setContainsFn(dagContains(map[string][]string{})) // neither is ancestor of the other
			},
		},
		{
			// The old head is not in the new one (hasOld): a consistent DAG
			// can't reach the reverse check, which "ambiguous contains true in
			// both directions" covers.
			name: "reverse ancestry: the audited head is the newer one",
			setup: func(be *bsEnv) {
				be.sg.setContainsFn(dagContains(map[string][]string{
					shaA: {shaB}, // A is actually newer than B
				}))
			},
		},
		{
			name: "ambiguous contains true in both directions",
			setup: func(be *bsEnv) {
				be.sg.setContainsFn(func(sha, headSHA string) (bool, error) { return true, nil })
			},
		},
		{
			name: "forge GetPR still shows old head",
			setup: func(be *bsEnv) {
				be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
			},
			push: func(be *bsEnv) {
				// Record shaB in DB via recordPR while leaving the forge's live GetPR at shaA.
				p := bsPR
				p.Author = be.admin.User.Username
				p.HeadSHA = shaB
				if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &p, true); err != nil {
					be.t.Fatal(err)
				}
				be.s.Wait()
			},
		},
		{
			name: "forge GetPR returns error",
			setup: func(be *bsEnv) {
				be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
			},
			push: func(be *bsEnv) {
				be.sg.mu.Lock()
				delete(be.sg.prs, mk(be.f, "me/app", 7))
				be.sg.mu.Unlock()
				p := bsPR
				p.Author = be.admin.User.Username
				p.HeadSHA = shaB
				if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &p, true); err != nil {
					be.t.Fatal(err)
				}
				be.s.Wait()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			box := be.auditBox()
			be.auditOn()
			be.openMine()
			id := be.auditID()
			job := be.takeAudit(box)
			tc.setup(be)
			if tc.push != nil {
				tc.push(be)
			} else {
				be.pushMine(shaB)
			}
			got, err := be.s.GetAudit(be.ctx, be.admin, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != AuditRunning {
				t.Fatalf("%s: audit status = %s (%q), want running (fail safe)", tc.name, got.Status, got.Error)
			}
			if st := be.jobState(job.ID); st != "running" {
				t.Errorf("%s: runner job state = %q, want running", tc.name, st)
			}
		})
	}
}

// Only PR-owned audits (pr-audit:*) are auto-cancelled on push; manual PR
// audits and carried review-round mark checks are left alone.
func TestPushDoesNotCancelManualOrReviewRoundAudits(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
	pr := be.openMine()
	ownID := be.auditID()
	be.takeAudit(box)

	// Request a manual PR audit (no pr-audit:* request_key).
	manual, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, Target: "pr", PR: pr.Number, Instructions: "Check auth."})
	if err != nil {
		t.Fatal(err)
	}
	// Insert a carried review-round check audit on the PR.
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, ?, 'running', ?, '', 'review-round:42:check', ?)`,
		be.p.ID, be.f.ID, pr.Repo, shaA, pr.ID, pr.Number, be.admin.User.ID, be.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	checkID, _ := res.LastInsertId()

	be.pushMine(shaB)

	own, err := be.s.GetAudit(be.ctx, be.admin, ownID)
	if err != nil || own.Status != AuditCancelled {
		t.Fatalf("PR's own audit = %+v %v, want cancelled", own, err)
	}
	gotManual, err := be.s.GetAudit(be.ctx, be.admin, manual.ID)
	if err != nil || gotManual.Status == AuditCancelled {
		t.Fatalf("manual PR audit should not be auto-cancelled: %+v %v", gotManual, err)
	}
	var checkStatus string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM code_audits WHERE id = ?`, checkID).Scan(&checkStatus); err != nil || checkStatus != AuditRunning {
		t.Fatalf("review-round check audit status = %q (%v), want running", checkStatus, err)
	}
}

// If the push-time cancel failed safe on a transient forge error, advancing
// the queued retry directly via advanceAudit after the forge recovers cancels
// the superseded audit instead of enqueuing another runner job.
func TestAdvanceAuditSafetyNetCancelsSupersededQueuedAudit(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be, box, _ := retryEnv(t)
	id := be.auditID()
	if got := be.failChain(box, passingFault); got.Status != AuditQueued {
		t.Fatalf("no rerun queued: %s %q", got.Status, got.Error)
	}

	// Push shaB while forge ancestry fails transiently: audit stays queued.
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		return false, errors.New("temporary forge 502")
	})
	be.pushMine(shaB)
	if got := be.ownAudit(); got.Status != AuditQueued {
		t.Fatalf("during transient forge error audit = %s, want queued", got.Status)
	}

	// Forge recovers; advanceAudit itself cancels the queued audit cleanly.
	be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
	be.setClock(be.clockNow().Add(auditRetryStep + time.Minute))
	be.runnerOnline()
	be.s.advanceAudit(be.ctx, id)
	be.s.Wait()

	got, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditCancelled || !strings.Contains(got.Error, short(shaB)) {
		t.Fatalf("after recovery and advanceAudit: status = %s (%q), want cancelled for %s", got.Status, got.Error, short(shaB))
	}
	if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("superseded audit enqueued a runner job: %+v", w.Job)
	}
}

// Cancelling an older superseded audit after a newer audit already finished
// done with findings must not let the older cancelled audit shadow the newer
// audit's findings in newestAudit / auditHolds.
func TestCancelledOlderAuditDoesNotShadowNewerDoneAudit(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	// Fail safe during the push so audit #1 stays running while audit #2 runs and finishes.
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		return false, errors.New("forge 502")
	})
	pr := be.openMine()
	oldID := be.auditID()
	be.takeAudit(box)

	be.pushMine(shaB)
	be.ready(be.pr(pr.Number))
	newID := be.auditID()
	if newID == oldID {
		t.Fatal("no audit for newer head")
	}
	be.endAudit(box, "done", [2]string{"high", "Auth bypass"})

	// Later, cancel the older audit (giving it a later finished_at than newID).
	be.setClock(be.clockNow().Add(time.Minute))
	if _, err := be.s.CancelAudit(be.ctx, SystemActor(), oldID); err != nil {
		t.Fatal(err)
	}

	id, status, err := be.s.newestAudit(be.ctx, pr.ID)
	if err != nil || id != newID || status != AuditDone {
		t.Fatalf("newestAudit = (%d, %q, %v), want (%d, done, nil)", id, status, err, newID)
	}
	if r := be.reasons(pr.Number); !strings.Contains(r, "audit #"+itoa64(newID)) {
		t.Errorf("reasons = %q, want merge held by audit #%d", r, newID)
	}
}

// If a push-time cancel missed a running audit (e.g. a transient forge error
// during the push), the periodic CheckAudits sweep retries and cancels both
// the running audit and its runner job once the forge recovers (2648.1).
func TestCheckAuditsSweepCancelsRunningSupersededAuditAfterTransientError(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.openMine()
	id := be.auditID()
	job := be.takeAudit(box)

	// Push shaB while forge Contains transiently fails: audit stays running.
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		return false, errors.New("temporary forge 502")
	})
	be.pushMine(shaB)
	got, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil || got.Status != AuditRunning {
		t.Fatalf("during transient forge error: audit = %+v %v, want running", got, err)
	}
	if st := be.jobState(job.ID); st != "running" {
		t.Fatalf("during transient forge error: job state = %q, want running", st)
	}

	// Forge recovers; CheckAudits sweep cancels the stale running audit and job.
	be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
	be.s.CheckAudits(be.ctx)
	be.s.Wait()

	got, err = be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditCancelled || !strings.Contains(got.Error, "Superseded by push to "+short(shaB)) {
		t.Fatalf("after CheckAudits recovery: status = %s (%q), want cancelled for %s", got.Status, got.Error, short(shaB))
	}
	if st := be.jobState(job.ID); st != "cancelled" {
		t.Errorf("after CheckAudits recovery: runner job %d state = %q, want cancelled", job.ID, st)
	}
}

// A PR audit auto-cancelled as superseded by a push must not become newestAudit
// and hide an earlier done audit's findings while the newer head's audit has
// not finished yet (2648.2). A manual user cancellation of the latest audit
// keeps its existing behavior.
func TestSupersededCancelledAuditDoesNotHideEarlierDoneFindings(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
		shaC = "9999999cccc"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{
		shaB: {shaA},
		shaC: {shaB},
	}))
	pr := be.openMine()
	firstID := be.auditID()
	be.endAudit(box, "done", [2]string{"high", "SQL injection"})

	// Push B and start audit #2.
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine(shaB)
	be.ready(be.pr(pr.Number))
	secondID := be.auditID()
	if secondID == firstID {
		t.Fatal("no audit created for head B")
	}
	be.takeAudit(box)

	// Push C auto-cancels audit #2 before it finishes; no audit #3 exists yet.
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine(shaC)

	got2, err := be.s.GetAudit(be.ctx, be.admin, secondID)
	if err != nil || got2.Status != AuditCancelled {
		t.Fatalf("second audit = %+v %v, want cancelled", got2, err)
	}

	// newestAudit, auditTodo, and merge holds must still surface audit #1's high finding.
	id, status, err := be.s.newestAudit(be.ctx, pr.ID)
	if err != nil || id != firstID || status != AuditDone {
		t.Fatalf("newestAudit = (%d, %q, %v), want (%d, done, nil)", id, status, err, firstID)
	}
	todo := be.s.auditTodo(be.ctx, pr.ID)
	if len(todo) != 1 || todo[0].Audit != firstID || todo[0].Title != "SQL injection" {
		t.Fatalf("auditTodo = %+v, want audit #%d's finding", todo, firstID)
	}
	if r := be.reasons(pr.Number); !strings.Contains(r, "audit #"+itoa64(firstID)) {
		t.Errorf("reasons = %q, want merge still held by audit #%d", r, firstID)
	}

	// Contrast: a person manually cancelling the newest audit (not superseded)
	// still makes that cancelled audit the newest finished audit.
	be.setClock(be.clockNow().Add(time.Minute))
	be.ready(be.pr(pr.Number))
	thirdID := be.auditID()
	if thirdID == secondID {
		t.Fatal("no audit created for head C")
	}
	if _, err := be.s.CancelAudit(be.ctx, be.admin, thirdID); err != nil {
		t.Fatal(err)
	}
	id, status, err = be.s.newestAudit(be.ctx, pr.ID)
	if err != nil || id != thirdID || status != AuditCancelled {
		t.Fatalf("after manual cancel newestAudit = (%d, %q, %v), want (%d, cancelled, nil)", id, status, err, thirdID)
	}
}

// If a PR audit for shaA is auto-cancelled because shaB superseded it, and the
// branch is later reset back to shaA, headAudited and request_key must not
// block scheduling a fresh audit for shaA (WP-2153).
func TestSupersededResetBackToOldHeadReAudits(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))

	pr := be.openMine()
	firstID := be.auditID()
	be.takeAudit(box)

	// Push shaB -> auto-cancels firstID and releases its request_key.
	be.pushMine(shaB)
	got1, err := be.s.GetAudit(be.ctx, be.admin, firstID)
	if err != nil || got1.Status != AuditCancelled {
		t.Fatalf("first audit after push B = %+v %v, want cancelled", got1, err)
	}

	// Reset branch back to shaA.
	be.pushMine(shaA)
	cur := be.pr(pr.Number)
	if !be.owes(cur) {
		t.Fatal("reset back to shaA should owe a fresh audit, not treat superseded cancel as audited")
	}
	be.ready(cur)
	secondID := be.auditID()
	if secondID == firstID {
		t.Fatalf("ready after reset back to shaA reused cancelled audit #%d instead of creating a new one", firstID)
	}
	got2, err := be.s.GetAudit(be.ctx, be.admin, secondID)
	if err != nil || got2.Status == AuditCancelled || !sameSHA(got2.Ref, shaA) {
		t.Fatalf("fresh audit for shaA = %+v %v", got2, err)
	}
}

// CheckAudits runs local settlement/advancement synchronously without blocking
// on forge latency in sweepSupersededPRAudits, and a diverged force-push
// leaves the audit running.
func TestCheckAuditsDoesNotBlockLocalSettlementOnSlowForge(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.openMine()
	prAuditID := be.auditID()
	be.takeAudit(box)

	// Create a second standalone audit whose job is already done in runner_jobs
	// (simulating a restart where CheckAudits must settle it).
	other, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, Target: "repo", Ref: "main", Instructions: "Check."})
	if err != nil {
		t.Fatal(err)
	}
	otherJob := be.takeAudit(box)
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error {
		return t.finishRunnerJob(be.ctx, otherJob.ID, "done", nil, []byte(mustJSON(auditResult("Clean."))), "")
	}); err != nil {
		t.Fatal(err)
	}

	// Push shaB with a slow blocking Contains hook.
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return false, nil
	})
	// Record shaB directly so pushMine doesn't wait on the blocked goroutine.
	p := bsPR
	p.Author = be.admin.User.Username
	p.HeadSHA = shaB
	be.sg.setPR(be.f, "me/app", p, diffPlus("b.txt"))
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &p, false); err != nil {
		t.Fatal(err)
	}
	<-entered

	// CheckAudits must return promptly and settle the standalone audit even while
	// the forge call is blocked.
	done := make(chan struct{})
	go func() {
		be.s.CheckAudits(be.ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("CheckAudits blocked behind slow forge sweep")
	}
	gotOther, err := be.s.GetAudit(be.ctx, be.admin, other.ID)
	if err != nil || gotOther.Status != AuditDone {
		close(release)
		t.Fatalf("standalone audit after CheckAudits = %+v %v, want done", gotOther, err)
	}
	close(release)
	be.s.Wait()

	// Diverged force-push left prAuditID running.
	gotPR, err := be.s.GetAudit(be.ctx, be.admin, prAuditID)
	if err != nil || gotPR.Status != AuditRunning {
		t.Fatalf("diverged PR audit = %+v %v, want running", gotPR, err)
	}
}

// CancelAudit with a nil actor must return ErrUnauthorized, not panic.
func TestCancelAuditNilActorReturnsUnauthorized(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	be.openMine()
	id := be.auditID()
	if _, err := be.s.CancelAudit(be.ctx, nil, id); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("CancelAudit(nil) = %v, want ErrUnauthorized", err)
	}
}

// Verify strictAncestor against real httpForgeClient.Contains responses for
// Forgejo (total_commits), GitHub (ahead_by), and GitLab (commits).
func TestStrictAncestorHTTPForges(t *testing.T) {
	const (
		shaOld = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		shaNew = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	for _, kind := range []string{"forgejo", "github", "gitlab"} {
		t.Run(kind, func(t *testing.T) {
			mode := "ff"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "404" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var base, head string
				if kind == "gitlab" {
					base, head = r.URL.Query().Get("from"), r.URL.Query().Get("to")
				} else {
					idx := strings.Index(r.URL.Path, "/compare/")
					if idx < 0 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					parts := strings.SplitN(r.URL.Path[idx+len("/compare/"):], "...", 2)
					if len(parts) != 2 {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					base, head = parts[0], parts[1]
				}
				ahead := 0
				switch mode {
				case "ff":
					// shaOld is strict ancestor of shaNew:
					// new..old = 0 commits, old..new = 2 commits.
					if base == shaOld && head == shaNew {
						ahead = 2
					}
				case "reverse":
					// shaNew is strict ancestor of shaOld.
					if base == shaNew && head == shaOld {
						ahead = 2
					}
				case "diverged":
					ahead = 1
				}
				w.Header().Set("Content-Type", "application/json")
				switch kind {
				case "forgejo":
					_ = json.NewEncoder(w).Encode(map[string]any{"total_commits": ahead})
				case "github":
					_ = json.NewEncoder(w).Encode(map[string]any{"ahead_by": ahead})
				case "gitlab":
					commits := make([]map[string]string, ahead)
					for i := range commits {
						commits[i] = map[string]string{"id": "c"}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"commits": commits})
				}
			}))
			defer srv.Close()

			f := &Forge{ID: 1, Kind: kind, BaseURL: srv.URL}
			for _, tc := range []struct {
				mode string
				want bool
			}{
				{"ff", true},
				{"reverse", false},
				{"diverged", false},
				{"404", false},
			} {
				mode = tc.mode
				cl := &httpForgeClient{http: srv.Client()}
				if got, _ := strictAncestor(context.Background(), cl, f, "me/app", shaOld, shaNew); got != tc.want {
					t.Errorf("%s/%s: strictAncestor = %v, want %v", kind, tc.mode, got, tc.want)
				}
			}
		})
	}
}

// A pull request's own audit that a review round took as its audit
// (auditForRound reusing it) belongs to the round: no push-time cancel,
// periodic sweep or advanceAudit safety net ends it as superseded (WP-2153).
func TestSupersededPushLeavesRoundReusedPRAudit(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
	issue, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Main task"})
	if err != nil {
		t.Fatal(err)
	}
	be.openMine()
	id := be.auditID()
	job := be.takeAudit(box)
	now := be.s.nowMS()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, kind, state, created_at, updated_at, audit_id) VALUES (?, 'review', 'pending', ?, ?, ?)`,
		issue.ID, now, now, id); err != nil {
		t.Fatal(err)
	}

	be.pushMine(shaB)
	be.s.CheckAudits(be.ctx)
	be.s.Wait()

	got, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditRunning {
		t.Fatalf("round's reused audit after push = %s (%q), want running", got.Status, got.Error)
	}
	if st := be.jobState(job.ID); st != "running" {
		t.Errorf("round's reused audit job = %q, want running", st)
	}
	if _, _, stale := be.s.supersessionCandidate(be.ctx, id); stale {
		t.Error("safety net takes a round's audit as a superseded candidate")
	}
}

// The advanceAudit safety net reads the forge in the background: a hanging
// forge holds neither its caller nor CheckAudits, and the audit is cancelled
// once the forge answers (WP-2153).
func TestAdvanceAuditSafetyNetDoesNotBlockOnSlowForge(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be, box, _ := retryEnv(t)
	id := be.auditID()
	if got := be.failChain(box, passingFault); got.Status != AuditQueued {
		t.Fatalf("no rerun queued: %s %q", got.Status, got.Error)
	}
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		return false, errors.New("temporary forge 502")
	})
	be.pushMine(shaB)
	be.s.Wait()
	if got := be.ownAudit(); got.Status != AuditQueued {
		t.Fatalf("during transient forge error audit = %s, want queued", got.Status)
	}

	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	dag := dagContains(map[string][]string{shaB: {shaA}})
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return dag(sha, headSHA)
	})
	be.setClock(be.clockNow().Add(auditRetryStep + time.Minute))
	be.runnerOnline()

	done := make(chan struct{})
	go func() {
		be.s.advanceAudit(be.ctx, id)
		be.s.advanceAudit(be.ctx, id) // a second advance while the first checks: no second check
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("advanceAudit blocked behind the slow forge")
	}
	<-entered
	close(release)
	be.s.Wait()

	got, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditCancelled || !strings.Contains(got.Error, short(shaB)) {
		t.Fatalf("after the forge answered: status = %s (%q), want cancelled for %s", got.Status, got.Error, short(shaB))
	}
	if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("superseded audit enqueued a runner job: %+v", w.Job)
	}
}

// CheckAudits advances a due queued audit through the safety net without
// waiting on the forge (2662.1): both the safety net's check and the periodic
// sweep run in the background, a second CheckAudits while they hang starts
// neither again, and the audit is cancelled once the forge answers (WP-2153).
func TestCheckAuditsSafetyNetDoesNotBlockOnSlowForge(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be, box, _ := retryEnv(t)
	id := be.auditID()
	if got := be.failChain(box, passingFault); got.Status != AuditQueued {
		t.Fatalf("no rerun queued: %s %q", got.Status, got.Error)
	}
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		return false, errors.New("temporary forge 502")
	})
	be.pushMine(shaB)
	if got := be.ownAudit(); got.Status != AuditQueued {
		t.Fatalf("during transient forge error audit = %s, want queued", got.Status)
	}

	release := make(chan struct{})
	var blocked atomic.Int32
	dag := dagContains(map[string][]string{shaB: {shaA}})
	be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		blocked.Add(1)
		<-release
		return dag(sha, headSHA)
	})
	be.setClock(be.clockNow().Add(auditRetryStep + time.Minute))
	be.runnerOnline()

	done := make(chan struct{})
	go func() {
		be.s.CheckAudits(be.ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("CheckAudits blocked behind the safety net's forge read")
	}
	// The safety net's check and the sweep each wait in Contains.
	for deadline := time.Now().Add(3 * time.Second); blocked.Load() < 2; {
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("forge reads under way = %d, want 2", blocked.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	be.s.CheckAudits(be.ctx) // both checks are still under way: neither starts again
	time.Sleep(100 * time.Millisecond)
	if n := blocked.Load(); n != 2 {
		close(release)
		t.Fatalf("forge reads under way after a second CheckAudits = %d, want 2", n)
	}
	close(release)
	be.s.Wait()

	got, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditCancelled || !strings.Contains(got.Error, short(shaB)) {
		t.Fatalf("after the forge answered: status = %s (%q), want cancelled for %s", got.Status, got.Error, short(shaB))
	}
	if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("superseded audit enqueued a runner job: %+v", w.Job)
	}
}

// One push decides each live audit of the pull request on its own (2662.9):
// the audit of a head the new one strictly contains is cancelled, while one
// of a diverged head is left alone.
func TestSupersededPushDecidesEachAuditOnItsOwn(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
		shaX = "5555555xxxx" // diverged: not in shaB's history
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
	pr := be.openMine()
	id := be.auditID()
	be.takeAudit(box)
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, ?, 'queued', ?, '', ?, ?)`,
		be.p.ID, be.f.ID, pr.Repo, shaX, pr.ID, pr.Number, be.admin.User.ID, fmt.Sprintf(prAuditKey, pr.ID, shaX), be.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	xID, _ := res.LastInsertId()

	be.pushMine(shaB)

	if got, err := be.s.GetAudit(be.ctx, be.admin, id); err != nil || got.Status != AuditCancelled {
		t.Fatalf("audit of the contained head = %+v %v, want cancelled", got, err)
	}
	if got, err := be.s.GetAudit(be.ctx, be.admin, xID); err != nil || got.Status != AuditQueued {
		t.Fatalf("audit of the diverged head = %+v %v, want queued", got, err)
	}
}

// A push to one pull request leaves another's audit of the same commit
// alone, and the same push again changes nothing more (2662.11).
func TestSupersededPushIsPerPullRequestAndIdempotent(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
	be.openMine()
	id := be.auditID()
	be.takeAudit(box)
	other := bsPR
	other.Author = be.admin.User.Username
	other.Number, other.HeadRef = 8, "other-branch"
	be.pullHook("opened", other)
	be.s.Wait()
	// Opening it asked for its own audit of the same commit.
	var otherID int64
	var otherStatus string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id, status FROM code_audits WHERE pr_id = ? AND ref = ? AND request_key LIKE 'pr-audit:%'`,
		be.pr(8).ID, shaA).Scan(&otherID, &otherStatus); err != nil {
		t.Fatal(err)
	}
	if otherStatus != AuditQueued && otherStatus != AuditRunning {
		t.Fatalf("other pull request's audit = %s, want live", otherStatus)
	}

	be.pushMine(shaB)
	first, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil || first.Status != AuditCancelled {
		t.Fatalf("pushed pull request's audit = %+v %v, want cancelled", first, err)
	}
	if got, err := be.s.GetAudit(be.ctx, be.admin, otherID); err != nil || got.Status != otherStatus {
		t.Fatalf("other pull request's audit of the same commit = %+v %v, want %s", got, err, otherStatus)
	}

	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine(shaB)
	be.s.CheckAudits(be.ctx)
	be.s.Wait()
	again, err := be.s.GetAudit(be.ctx, be.admin, id)
	if err != nil || again.Status != AuditCancelled || again.Error != first.Error || !reflect.DeepEqual(again.FinishedAt, first.FinishedAt) {
		t.Fatalf("after the same push again: %+v %v, want unchanged %+v", again, err, first)
	}
}

// A pull request no longer open in Waypoint, or not one of ours, or one the
// forge shows closed at the new head, has no audit cancelled as superseded
// (2662.4, 2662.5): the push-time cancel, the sweep and the safety net all
// leave it to the pull request's own end.
func TestSupersededCancelNeedsAnOpenPullRequest(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	for _, tc := range []struct {
		name string
		set  string // applied to the pull request's row after the push failed safe
	}{
		{"closed in Waypoint", "state = 'closed'"},
		{"merged in Waypoint", "state = 'merged'"},
		{"outside", "outside = 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			box := be.auditBox()
			be.auditOn()
			pr := be.openMine()
			id := be.auditID()
			job := be.takeAudit(box)
			be.sg.setContainsFn(func(sha, headSHA string) (bool, error) { return false, errors.New("forge 502") })
			be.pushMine(shaB)
			be.exec("UPDATE pull_requests SET " + tc.set + " WHERE id = " + itoa64(pr.ID))
			be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))

			be.s.cancelSupersededPRAudits(be.ctx, pr.ID)
			be.s.CheckAudits(be.ctx)
			be.s.Wait()

			if got, err := be.s.GetAudit(be.ctx, be.admin, id); err != nil || got.Status != AuditRunning {
				t.Fatalf("audit = %+v %v, want running", got, err)
			}
			if st := be.jobState(job.ID); st != "running" {
				t.Errorf("runner job = %q, want running", st)
			}
			if _, _, stale := be.s.supersessionCandidate(be.ctx, id); stale {
				t.Error("safety net takes the audit as a superseded candidate")
			}
		})
	}

	t.Run("forge shows it closed at the new head", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		box := be.auditBox()
		be.auditOn()
		be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
		be.openMine()
		id := be.auditID()
		be.takeAudit(box)
		p := bsPR
		p.Author = be.admin.User.Username
		p.HeadSHA = shaB
		closed := p
		closed.State = "closed"
		be.sg.setPR(be.f, "me/app", closed, diffPlus("b.txt"))
		if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &p, true); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.CheckAudits(be.ctx)
		be.s.Wait()
		if got, err := be.s.GetAudit(be.ctx, be.admin, id); err != nil || got.Status != AuditRunning {
			t.Fatalf("audit = %+v %v, want running", got, err)
		}
	})
}

// renumberBegin nests: a pull request stays in flight until its last
// renumberEnd (2662.8).
func TestRenumberInFlightNests(t *testing.T) {
	be := newBabysitEnv(t)
	be.s.renumberBegin(7)
	be.s.renumberBegin(7)
	be.s.renumberEnd(7)
	if !be.s.renumbering(7) {
		t.Fatal("one of two renumbers ended: no longer in flight")
	}
	if be.s.renumbering(8) {
		t.Fatal("another pull request is in flight")
	}
	be.s.renumberEnd(7)
	if be.s.renumbering(7) {
		t.Fatal("both renumbers ended: still in flight")
	}
}
