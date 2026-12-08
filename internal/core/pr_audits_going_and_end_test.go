package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// auditGoingErr and auditGoingExceptFootprint filter active PR audits by
// sameChangeHeads: clean base-merge carryovers keep holding the PR, whereas
// superseded older-head audits (including diverged pushes, transient-error
// queued audits, and handed-over branch audits) no longer hold the merge gate
// while still letting running audits finish (WP-2235).
func TestAuditGoingErrFiltersBySameChangeHeads(t *testing.T) {
	const (
		shaA     = "7777777aaaa"
		shaMain  = "1111111main"
		shaMerge = "8888888bbbb"
		shaB     = "9999999cccc"
	)

	t.Run("clean base-merge carryover stays valid and holds merge", func(t *testing.T) {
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
			shaMerge: sampleDiff,
		}

		pr := be.openMine()
		id := be.auditID()
		be.takeAudit(box)

		be.pushMine(shaMerge)

		cur := be.pr(pr.Number)
		if !sameSHA(cur.carriedSHA, shaMerge) || !sameSHA(cur.carriedFromSHA, shaA) {
			t.Fatalf("clean base merge did not carry: carried=%q from=%q", cur.carriedSHA, cur.carriedFromSHA)
		}
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil || got.Status != AuditRunning {
			t.Fatalf("audit after clean base merge = %+v %v, want running", got, err)
		}
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || !going || goingID != id {
			t.Fatalf("auditGoingErr = (%d, %v, %v), want (%d, true, nil)", goingID, going, err, id)
		}
		if goingID, going, err := be.s.auditGoingExceptFootprint(be.ctx, pr.ID); err != nil || !going || goingID != id {
			t.Fatalf("auditGoingExceptFootprint = (%d, %v, %v), want (%d, true, nil)", goingID, going, err, id)
		}
		if r := be.reasons(pr.Number); !strings.Contains(r, "waiting for audit #"+itoa64(id)) {
			t.Errorf("PRReadiness reasons = %q, want waiting for audit #%d", r, id)
		}
	})

	t.Run("diverged push preserves running audit but auditGoingErr ignores stale head", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		box := be.auditBox()
		be.auditOn()
		// Diverged history (force-push): running audit is preserved so its
		// findings can still land, while the new head is not held by it.
		be.sg.setContainsFn(dagContains(map[string][]string{}))

		pr := be.openMine()
		id := be.auditID()
		job := be.takeAudit(box)

		be.pushMine(shaB)

		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil || got.Status != AuditRunning {
			t.Fatalf("running audit after diverged push = %+v %v, want running", got, err)
		}
		if st := be.jobState(job.ID); st != "running" {
			t.Errorf("runner job state = %q, want running", st)
		}
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || going || goingID != 0 {
			t.Fatalf("auditGoingErr on superseded running audit = (%d, %v, %v), want (0, false, nil)", goingID, going, err)
		}
		if goingID, going, err := be.s.auditGoingExceptFootprint(be.ctx, pr.ID); err != nil || going || goingID != 0 {
			t.Fatalf("auditGoingExceptFootprint on superseded running audit = (%d, %v, %v), want (0, false, nil)", goingID, going, err)
		}
		if r := be.reasons(pr.Number); strings.Contains(r, "waiting for audit #"+itoa64(id)) {
			t.Errorf("PRReadiness still held by stale audit #%d: %q", id, r)
		}
	})

	t.Run("queued audit on old head ignored by auditGoingErr even before cancel", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		be.auditOn()
		// Transient forge failure prevents immediate push-time cancel;
		// auditGoingErr must still ignore the superseded queued audit.
		be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
			return false, errors.New("forge 502")
		})

		pr := be.openMine()
		id := be.auditID()
		be.pushMine(shaB)

		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || going || goingID != 0 {
			t.Fatalf("auditGoingErr on superseded queued audit = (%d, %v, %v), want (0, false, nil)", goingID, going, err)
		}
		if r := be.reasons(pr.Number); strings.Contains(r, "waiting for audit #"+itoa64(id)) {
			t.Errorf("PRReadiness still held by stale queued audit #%d: %q", id, r)
		}
	})

	t.Run("handed-over branch audit honors before_pr head_sha and unblocks newer heads", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.auditBox()
		be.sg.parents = map[string][]string{
			shaMerge: {shaA, shaMain},
		}
		be.sg.setContainsFn(dagContains(be.sg.parents))
		be.diffs = map[string]string{
			shaA:     sampleDiff,
			shaMerge: sampleDiff,
			shaB:     diffPlus("fix.go"),
		}

		pr := be.openMine()
		// Seed a reviewed_heads diff hash for shaA so clean base merge carries.
		be.s.noteAuditHeadDiff(be.ctx, pr)

		now := be.s.nowMS()
		bpRaw, err := json.Marshal(beforePR{Branch: pr.HeadRef, HeadSHA: shaA})
		if err != nil {
			t.Fatal(err)
		}
		wRes, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO work_log(kind, state, before_pr, created_at, updated_at) VALUES ('review', 'skipped', ?, ?, ?)`,
			string(bpRaw), now, now)
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ := wRes.LastInsertId()
		aRes, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
			 VALUES (?, ?, ?, 'branch', ?, ?, ?, 'running', ?, '', ?, ?)`,
			be.p.ID, be.f.ID, pr.Repo, pr.HeadRef, pr.ID, pr.Number, be.admin.User.ID, fmt.Sprintf(reviewAuditKey, roundID), now)
		if err != nil {
			t.Fatal(err)
		}
		branchAuditID, _ := aRes.LastInsertId()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE work_log SET audit_id = ? WHERE id = ?`, branchAuditID, roundID); err != nil {
			t.Fatal(err)
		}

		// At shaA, the handed-over branch audit matches before_pr.head_sha -> holds PR.
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || !going || goingID != branchAuditID {
			t.Fatalf("at shaA: auditGoingErr = (%d, %v, %v), want (%d, true, nil)", goingID, going, err, branchAuditID)
		}

		// Clean base merge carrying shaA -> still holds PR.
		be.pushMine(shaMerge)
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || !going || goingID != branchAuditID {
			t.Fatalf("after clean base merge: auditGoingErr = (%d, %v, %v), want (%d, true, nil)", goingID, going, err, branchAuditID)
		}

		// Real code-change push to shaB -> branch audit stays running (not cancelled)
		// while auditGoingErr ignores it so it no longer blocks merge readiness.
		be.pushMine(shaB)
		got, err := be.s.GetAudit(be.ctx, be.admin, branchAuditID)
		if err != nil || got.Status != AuditRunning {
			t.Fatalf("handed-over branch audit after push = %+v %v, want running", got, err)
		}
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || going || goingID != 0 {
			t.Fatalf("after push to shaB: auditGoingErr = (%d, %v, %v), want (0, false, nil)", goingID, going, err)
		}
		if r := be.reasons(pr.Number); strings.Contains(r, "waiting for audit #"+itoa64(branchAuditID)) {
			t.Errorf("PRReadiness still held by superseded branch audit #%d: %q", branchAuditID, r)
		}

		// A branch audit without a recorded head SHA whose branch name happens
		// to be a prefix of pr.HeadSHA must not falsely match via SameSHA.
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, created_at)
			 VALUES (?, ?, ?, 'branch', '999', ?, ?, 'running', ?, '', ?)`,
			be.p.ID, be.f.ID, pr.Repo, pr.ID, pr.Number, be.admin.User.ID, now); err != nil {
			t.Fatal(err)
		}
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || going || goingID != 0 {
			t.Fatalf("unpinned branch audit whose ref prefixes head = (%d, %v, %v), want (0, false, nil)", goingID, going, err)
		}
	})
}

// When a pull request merges or closes, queued and running audits attached to
// it are deterministically cancelled (freeing runner and gateway slots) without
// waking deferred peers; reopening a closed PR re-audits its head cleanly
// without hiding earlier done findings, and post-merge manual audits still run
// (WP-2235).
func TestPRAuditsCancelledOnMergeAndClose(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)

	t.Run("merged cancels running and queued paired audits and runner jobs", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("first-head audits = %d, want 2", len(audits))
		}
		// Runner claims one audit (running) while its peer stays queued/deferred.
		job1 := be.takeAudit(box)
		// Also attach a queued footprint check to verify non-default purposes are stopped.
		now := be.s.nowMS()
		fpRes, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
			 VALUES (?, ?, ?, 'pr', ?, ?, ?, 'queued', ?, ?, ?, ?)`,
			be.p.ID, be.f.ID, pr.Repo, shaA, pr.ID, pr.Number, be.admin.User.ID, AuditFootprint,
			fmt.Sprintf("pr-footprint:%d:%s", pr.ID, shaA), now)
		if err != nil {
			t.Fatal(err)
		}
		fpID, _ := fpRes.LastInsertId()

		merged := bsPR
		merged.Author = be.admin.User.Username
		merged.State = "merged"
		be.pullHook("closed", merged)
		be.s.Wait()
		be.drain()
		be.s.Wait()

		for _, id := range []int64{audits[0].ID, audits[1].ID, fpID} {
			got, err := be.s.GetAudit(be.ctx, be.admin, id)
			if err != nil {
				t.Fatalf("GetAudit(%d): %v", id, err)
			}
			if got.Status != AuditCancelled {
				t.Fatalf("audit #%d after PR merge = %s (%q), want cancelled", id, got.Status, got.Error)
			}
			if got.Error != prMergedAuditError {
				t.Errorf("audit #%d cancel error = %q, want %q", id, got.Error, prMergedAuditError)
			}
		}
		if st := be.jobState(job1.ID); st != "cancelled" {
			t.Errorf("runner job %d state after PR merge = %q, want cancelled", job1.ID, st)
		}
		if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
			t.Fatalf("merged PR woke or left a runner job queued: %+v", w.Job)
		}
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || going || goingID != 0 {
			t.Fatalf("auditGoingErr after merge = (%d, %v, %v), want (0, false, nil)", goingID, going, err)
		}
	})

	t.Run("closed cancels active audits and reopening re-audits without shadowing earlier findings", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		box := be.auditBox()
		be.auditOn()
		be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))

		pr := be.openMine()
		doneID := be.auditID()
		be.endAudit(box, "done", [2]string{"high", "Missing auth check"})

		// Push shaB and start a running PR audit + a queued manual audit.
		be.setClock(be.clockNow().Add(time.Minute))
		be.pushMine(shaB)
		be.ready(be.pr(pr.Number))
		prAuditB := be.auditID()
		if prAuditB == doneID {
			t.Fatal("no audit created for shaB")
		}
		jobB := be.takeAudit(box)
		manual, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, Target: "pr", PR: pr.Number, Instructions: "Check migrations."})
		if err != nil {
			t.Fatal(err)
		}

		// Close PR without merging.
		be.setClock(be.clockNow().Add(time.Minute))
		closed := bsPR
		closed.Author = be.admin.User.Username
		closed.HeadSHA = shaB
		closed.State = "closed"
		be.pullHook("closed", closed)
		be.s.Wait()
		be.drain()
		be.s.Wait()

		for _, id := range []int64{prAuditB, manual.ID} {
			got, err := be.s.GetAudit(be.ctx, be.admin, id)
			if err != nil {
				t.Fatalf("GetAudit(%d): %v", id, err)
			}
			if got.Status != AuditCancelled || got.Error != prClosedAuditError {
				t.Fatalf("audit #%d after PR close = %s (%q), want cancelled %q", id, got.Status, got.Error, prClosedAuditError)
			}
		}
		if st := be.jobState(jobB.ID); st != "cancelled" {
			t.Errorf("runner job %d state after PR close = %q, want cancelled", jobB.ID, st)
		}
		// Earlier done audit stays done.
		gotDone, err := be.s.GetAudit(be.ctx, be.admin, doneID)
		if err != nil || gotDone.Status != AuditDone {
			t.Fatalf("earlier done audit after close = %+v %v, want done", gotDone, err)
		}

		// Reopen PR at shaB: earlier done finding must not be shadowed, and
		// shaB must still owe a fresh audit (request_key released).
		be.setClock(be.clockNow().Add(time.Minute))
		reopened := closed
		reopened.State = "open"
		be.pullHook("reopened", reopened)
		be.s.Wait()
		be.drain()
		be.s.Wait()

		nid, nstatus, err := be.s.newestAudit(be.ctx, pr.ID)
		if err != nil || nid != doneID || nstatus != AuditDone {
			t.Fatalf("newestAudit after reopen = (%d, %q, %v), want (%d, done, nil)", nid, nstatus, err, doneID)
		}
		cur := be.pr(pr.Number)
		if !be.owes(cur) {
			t.Fatal("reopened PR at shaB should still owe an audit after close auto-cancel")
		}
		be.ready(cur)
		freshID := be.auditID()
		if freshID == prAuditB || freshID == manual.ID {
			t.Fatalf("reopened PR reused cancelled audit #%d instead of creating fresh audit", freshID)
		}
		fresh, err := be.s.GetAudit(be.ctx, be.admin, freshID)
		if err != nil || fresh.Status == AuditCancelled || !sameSHA(fresh.Ref, shaB) {
			t.Fatalf("fresh audit after reopen = %+v %v", fresh, err)
		}
	})

	t.Run("post-merge manual PR audit is not cancelled", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.auditBox()
		pr := be.openMine()

		merged := bsPR
		merged.Author = be.admin.User.Username
		merged.State = "merged"
		merged.MergeSHA = shaB
		be.pullHook("closed", merged)
		be.s.Wait()
		be.drain()
		be.s.Wait()

		manual, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, Target: "pr", PR: pr.Number, Instructions: "Post-merge check."})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got, err := be.s.GetAudit(be.ctx, be.admin, manual.ID)
		if err != nil || got.Status == AuditCancelled {
			t.Fatalf("post-merge manual audit = %+v %v, should remain active", got, err)
		}
	})
}
