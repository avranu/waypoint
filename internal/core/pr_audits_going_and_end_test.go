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

	t.Run("queued audit on old head cancelled on fast-forward push and ignored on transient error", func(t *testing.T) {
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

		// Once the forge confirms strict ancestry + diff change, the queued audit is cancelled.
		be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
		be.s.CheckAudits(be.ctx)
		be.s.Wait()
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil || got.Status != AuditCancelled {
			t.Fatalf("queued audit after forge recovery = %+v %v, want cancelled", got, err)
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

		// A handed-over branch audit with no resolvable SHA (empty to_sha and
		// before_pr without head_sha) must fail CLOSED on the merge gate so an
		// unpinned sole review hold is never silently dropped (3359.1).
		unpinnedBP, _ := json.Marshal(beforePR{Branch: pr.HeadRef})
		uwRes, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO work_log(kind, state, before_pr, created_at, updated_at) VALUES ('review', 'skipped', ?, ?, ?)`,
			string(unpinnedBP), now, now)
		if err != nil {
			t.Fatal(err)
		}
		unpinnedRound, _ := uwRes.LastInsertId()
		uaRes, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
			 VALUES (?, ?, ?, 'branch', ?, ?, ?, 'queued', ?, '', ?, ?)`,
			be.p.ID, be.f.ID, pr.Repo, pr.HeadRef, pr.ID, pr.Number, be.admin.User.ID, fmt.Sprintf(reviewAuditKey, unpinnedRound), now)
		if err != nil {
			t.Fatal(err)
		}
		unpinnedID, _ := uaRes.LastInsertId()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE work_log SET audit_id = ? WHERE id = ?`, unpinnedID, unpinnedRound); err != nil {
			t.Fatal(err)
		}
		if goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || !going || goingID != unpinnedID {
			t.Fatalf("unpinned branch audit without head_sha = (%d, %v, %v), want (%d, true, nil) (fail-closed)", goingID, going, err, unpinnedID)
		}
		if r := be.reasons(pr.Number); !strings.Contains(r, "waiting for audit #"+itoa64(unpinnedID)) {
			t.Errorf("PRReadiness did not fail closed on unpinned branch audit #%d: %q", unpinnedID, r)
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
		// reopening itself must automatically schedule a fresh audit for shaB
		// (without requiring a separate ready event, 3359.2).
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
		freshID := be.auditID()
		if freshID == prAuditB || freshID == manual.ID {
			t.Fatalf("reopened PR reused cancelled audit #%d instead of automatically creating a fresh audit", freshID)
		}
		fresh, err := be.s.GetAudit(be.ctx, be.admin, freshID)
		if err != nil || fresh.Status == AuditCancelled || !sameSHA(fresh.Ref, shaB) {
			t.Fatalf("fresh audit after reopen = %+v %v", fresh, err)
		}
	})

	t.Run("closed outside PR cancels active audits without leaking events", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		box := be.auditBox()
		pr := be.openMine()

		// Start a running manual audit on the PR, then mark the PR outside=1
		// (as if re-held) and close it via webhook (3359.4).
		manual, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, Target: "pr", PR: pr.Number, Instructions: "Check outside PR."})
		if err != nil {
			t.Fatal(err)
		}
		job := be.takeAudit(box)
		be.exec("UPDATE pull_requests SET outside = 1 WHERE id = " + itoa64(pr.ID))

		closed := bsPR
		closed.Author = "stranger"
		closed.State = "closed"
		be.pullHook("closed", closed)
		be.s.Wait()
		be.drain()
		be.s.Wait()

		got, err := be.s.GetAudit(be.ctx, be.admin, manual.ID)
		if err != nil {
			t.Fatalf("GetAudit(%d): %v", manual.ID, err)
		}
		if got.Status != AuditCancelled || got.Error != prClosedAuditError {
			t.Fatalf("audit #%d on closed outside PR = %s (%q), want cancelled %q", manual.ID, got.Status, got.Error, prClosedAuditError)
		}
		if st := be.jobState(job.ID); st != "cancelled" {
			t.Errorf("runner job %d state on closed outside PR = %q, want cancelled", job.ID, st)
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

// Superseded pre-PR branch audits (WP-2235, comment #6380):
//   - Re-shipping a pre-PR branch from another session supersedes the earlier
//     pending round and cancels both its primary (gateway/audit) and partner
//     reviewer audits immediately.
//   - When several pre-PR rounds on one branch end skipped/interrupted with
//     queued primary audits, sweepRounds cancels every older superseded primary
//     audit (and all partner reviewer audits) and hands only the newest round's
//     primary audit over to the pull request.
//   - A replaced/restarted round never hands its stale audit over to the PR
//     even if the successor round is later skipped.
//   - A sole skipped round followed by a skip-review round with no audit of
//     its own still preserves its audit for PR handover (WP-1059).
func TestSupersededPrePRBranchAuditsCancelled(t *testing.T) {
	t.Run("re-shipping taskless branch from another session cancels earlier gateway and partner audits", func(t *testing.T) {
		a, _, g := firstEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
			Limits: AutopilotLimits{Review: ptrOf(true), SpacingMinutes: ptrOf(120)}}); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(time.Minute))

		// Session 1 ships branch t3/9cf9b276 -> pending round 1 with primary + partner reviewer audits.
		if res, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
			in.Head = "t3/9cf9b276"
			in.Title = "Fix outgate"
			in.HeadSHA = "aaaa1111111"
			in.HeadTime = a.clockNow().Unix()
		}); err != nil || res.Held == "" {
			t.Fatalf("first ship = %+v, %v", res, err)
		}
		r1 := a.newestRoundID()
		a.stopWith("Waiting for review 1.")
		a.tick(61 * time.Second)
		ra1, au1 := a.roundAuditRow(r1)
		if au1 == nil || (au1.Status != AuditQueued && au1.Status != AuditRunning) {
			t.Fatalf("round 1 primary audit = %+v %+v, want queued or running", ra1, au1)
		}
		rv1 := a.copyAudit(ra1.id, fmt.Sprintf(reviewerAuditKey, r1), AuditQueued)

		// Session 2 re-ships the same branch on a newer commit -> round 1 is
		// superseded and both its primary and partner reviewer audits are cancelled.
		other := a.otherSession()
		a.setClock(a.clockNow().Add(time.Minute))
		g.sm.Lock()
		g.heads["t3/9cf9b276"] = "bbbb2222222"
		g.sm.Unlock()
		res2, err := a.s.OpenPullRequest(a.ctx, &other, OpenPRInput{
			Project:  a.p.Key,
			Repo:     "acme/app",
			Head:     "t3/9cf9b276",
			Title:    "Fix outgate v2",
			Ready:    true,
			Review:   ShipAuto,
			HeadSHA:  "bbbb2222222",
			HeadTime: a.clockNow().Unix(),
		})
		if err != nil || res2.Held == "" {
			t.Fatalf("second ship = %+v, %v", res2, err)
		}
		if r := a.round(r1); r.state != RoundInterrupted || a.reason(r1) != roundRestarted {
			t.Fatalf("round 1 after re-ship = %+v (%q), want interrupted (%q)", r, a.reason(r1), roundRestarted)
		}
		if st := a.auditStatus(ra1.id); st != AuditCancelled {
			t.Errorf("round 1 primary audit = %q, want cancelled", st)
		}
		if st := a.auditStatus(rv1); st != AuditCancelled {
			t.Errorf("round 1 partner reviewer audit = %q, want cancelled", st)
		}
		r2 := a.newestRoundID()
		if r2 == r1 {
			t.Fatalf("expected new round after re-ship, still got %d", r2)
		}
		if r := a.round(r2); r.state != RoundPending {
			t.Fatalf("round 2 = %+v, want pending", r)
		}
	})

	t.Run("multiple skipped pre-PR rounds cancel older primary audits and hand over only the newest", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
			Limits: AutopilotLimits{Review: ptrOf(true), SpacingMinutes: ptrOf(120)}}); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(time.Minute))

		// Create first taskless round + primary audit on branch t3/9cf9b276.
		if res, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
			in.Head = "t3/9cf9b276"
			in.Title = "Fix outgate"
			in.HeadSHA = "aaaa1111111"
			in.HeadTime = a.clockNow().Unix()
		}); err != nil || res.Held == "" {
			t.Fatalf("first ship = %+v, %v", res, err)
		}
		r1 := a.newestRoundID()
		a.stopWith("Waiting.")
		a.tick(61 * time.Second)
		ra1, _ := a.roundAuditRow(r1)
		rv1 := a.copyAudit(ra1.id, fmt.Sprintf(reviewerAuditKey, r1), AuditQueued)

		// Simulate two later rounds on the same branch (e.g. from different sessions)
		// that all ended skipped alongside r1 before the PR opened.
		other := a.otherSession()
		now := a.s.nowMS()
		bpRaw, err := json.Marshal(beforePR{Project: a.p.Key, Repo: "acme/app", Branch: "t3/9cf9b276", Base: "main", HeadSHA: "cccc3333333"})
		if err != nil {
			t.Fatal(err)
		}
		makeSkipped := func(sessID int64) (roundID, primaryID, reviewerID int64) {
			t.Helper()
			wRes, err := a.s.db.W.Exec(`INSERT INTO work_log(project_id, kind, state, session_id, user_id, agent, prompt, reason, before_pr, created_at, updated_at)
				VALUES (?, 'review', 'skipped', ?, ?, 'claude', '', 'the agent skipped it: re-shipped', ?, ?, ?)`,
				a.p.ID, sessID, a.admin.User.ID, string(bpRaw), now, now)
			if err != nil {
				t.Fatal(err)
			}
			roundID, _ = wRes.LastInsertId()
			primaryID = a.copyAudit(ra1.id, fmt.Sprintf(reviewAuditKey, roundID), AuditQueued)
			reviewerID = a.copyAudit(ra1.id, fmt.Sprintf(reviewerAuditKey, roundID), AuditQueued)
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ?, audit_at = ? WHERE id = ?`, primaryID, now, roundID); err != nil {
				t.Fatal(err)
			}
			return roundID, primaryID, reviewerID
		}
		_, p2, rv2 := makeSkipped(other.Session)
		_, p3, rv3 := makeSkipped(a.ag.Session)
		a.s.setRoundNow(a.ctx, r1, []string{RoundPending}, RoundSkipped, "the agent skipped it: re-shipped")

		// Open the PR on t3/9cf9b276 so handOverRoundAudits has a target PR.
		var forgeID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		prRes, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, url, author, head_ref, base_ref, head_sha, state, created_at, updated_at)
			VALUES (?, 'acme/app', 432, 'Fix outgate', 'https://git.example/acme/app/pulls/432', ?, 't3/9cf9b276', 'main', 'cccc3333333', 'open', ?, ?)`,
			forgeID, a.admin.User.Username, now, now)
		if err != nil {
			t.Fatal(err)
		}
		prID, _ := prRes.LastInsertId()

		a.s.sweepRounds(a.ctx)
		a.s.Wait()

		// All partner reviewers and older primary audits must be cancelled; only the
		// latest round's primary audit (p3) survives and is handed over to PR #432.
		for name, id := range map[string]int64{
			"r1 primary":  ra1.id,
			"r1 reviewer": rv1,
			"r2 primary":  p2,
			"r2 reviewer": rv2,
			"r3 reviewer": rv3,
		} {
			if st := a.auditStatus(id); st != AuditCancelled {
				t.Errorf("%s (#%d) = %q, want cancelled", name, id, st)
			}
		}
		st3 := handoffAudit(t, a, p3)
		if st3.status != AuditQueued || st3.purpose != "" || st3.prID != prID {
			t.Fatalf("newest primary audit #%d = %+v, want queued handed over to PR %d", p3, st3, prID)
		}
	})

	t.Run("restarted round audit does not outlive when successor is skipped; sole audit before auditless skip still outlives", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		r1, a1, prID := handoffStart(t, a)
		now := a.s.nowMS()

		// Case A: r1 was interrupted with roundRestarted, and r2 was skipped with no audit.
		// Because r1 was explicitly restarted, a1 must be cancelled and not handed over.
		a.s.setRoundNow(a.ctx, r1, []string{RoundPending}, RoundInterrupted, roundRestarted)
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(kind, session_id, run_id, issue_id, project_id, state, prompt, reason, created_at, updated_at)
			SELECT kind, session_id, run_id, issue_id, project_id, 'skipped', prompt, 'the agent skipped it: no need', ?, ? FROM work_log WHERE id = ?`,
			now, now, r1); err != nil {
			t.Fatal(err)
		}
		a.s.sweepRounds(a.ctx)
		if st := handoffAudit(t, a, a1); st.status != AuditCancelled || st.purpose != AuditReview {
			t.Fatalf("restarted round audit #%d = %+v, want cancelled review audit", a1, st)
		}

		// Case B: a fresh skipped round r3 with live audit a3 followed by an auditless
		// skip row r4 still hands a3 over to the PR (WP-1059).
		r3Res, err := a.s.db.W.Exec(`INSERT INTO work_log(kind, session_id, run_id, issue_id, project_id, state, prompt, reason, created_at, updated_at)
			SELECT kind, session_id, run_id, issue_id, project_id, 'skipped', prompt, 'the agent skipped it: ship now', ?, ? FROM work_log WHERE id = ?`,
			now, now, r1)
		if err != nil {
			t.Fatal(err)
		}
		r3, _ := r3Res.LastInsertId()
		a3 := a.copyAudit(a1, fmt.Sprintf(reviewAuditKey, r3), AuditQueued)
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET target = 'branch', ref = 'wp-1' WHERE id = ?`, a3); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ?, audit_at = ? WHERE id = ?`, a3, now, r3); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(kind, session_id, run_id, issue_id, project_id, state, prompt, reason, created_at, updated_at)
			SELECT kind, session_id, run_id, issue_id, project_id, 'skipped', prompt, 'the agent skipped it: auditless follow-up', ?, ? FROM work_log WHERE id = ?`,
			now, now, r3); err != nil {
			t.Fatal(err)
		}
		a.s.sweepRounds(a.ctx)
		if st := handoffAudit(t, a, a3); st.status != AuditQueued || st.purpose != "" || st.prID != prID {
			t.Fatalf("sole skipped round audit #%d before auditless skip = %+v, want queued handed over to PR %d", a3, st, prID)
		}
	})
}
