package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

type reconcileRunnerPick struct {
	ownerID    int64
	cli        string
	model      string
	retryAfter *time.Time
	why        string
}

// selectReconcileRunner picks an authorized runner owner and an online CLI for
// proactive reconciliation, preferring Antigravity (Gemini) and other non-Claude
// CLIs so architectural reconciliation does not burn or stall on Claude weekly quota.
func (s *Service) selectReconcileRunner(ctx context.Context, projectID int64, prA, prB *PullRequest) reconcileRunnerPick {
	if why, _ := s.babysitGateCheck(ctx, nil, prA, false); why != "" {
		return reconcileRunnerPick{why: fmt.Sprintf("PR #%d failed runner gate: %s", prA.Number, why)}
	}
	if why, _ := s.babysitGateCheck(ctx, nil, prB, false); why != "" {
		return reconcileRunnerPick{why: fmt.Sprintf("PR #%d failed runner gate: %s", prB.Number, why)}
	}

	var candidates []int64
	addOwner := func(uid int64) {
		if uid != 0 && !slices.Contains(candidates, uid) {
			candidates = append(candidates, uid)
		}
	}
	if b, err := s.activeBabysit(ctx, s.db.R, prA.ID); err == nil && b != nil {
		addOwner(b.ownerID)
	}
	if b, err := s.activeBabysit(ctx, s.db.R, prB.ID); err == nil && b != nil {
		addOwner(b.ownerID)
	}
	if fb, err := s.projectFallbackRunnerOwner(ctx, projectID, assessorCLI); err == nil {
		addOwner(fb)
	}
	if fb, err := s.projectFallbackRunnerOwner(ctx, projectID, ""); err == nil {
		addOwner(fb)
	}

	preferred := []struct {
		cli   string
		model string
	}{
		{assessorCLI, assessorModel},                     // antigravity / gemini-4-neon-high
		{assessorCLI, antigravitySonnetAuditModel.Model}, // antigravity / 3P sonnet fallback (WP-2514)
		{"codex", ""},
		{"opencode", opencode.OpenLLMsFree},
		{"cursor", ""},
		{claudeCLI, "sonnet"},
	}

	now := s.now()
	var quotaUntil *time.Time
	recordUntil := func(t time.Time) {
		if t.After(now) && (quotaUntil == nil || t.Before(*quotaUntil)) {
			cp := t
			quotaUntil = &cp
		}
	}
	for _, pref := range preferred {
		for _, uid := range candidates {
			if _, why, _ := s.runnerOwnerAccess(ctx, uid, projectID); why != "" {
				continue
			}
			runners, err := s.ownerRunners(ctx, uid)
			if err != nil || len(runners) == 0 {
				continue
			}
			ready := slices.ContainsFunc(runners, func(r *Runner) bool {
				if pref.cli == "opencode" && opencode.IsOpenLLMs(pref.model) {
					return opencodeOpenLLMsReady(r)
				}
				return runnerCLIReady(r, pref.cli)
			})
			if !ready {
				continue
			}
			model := pref.model
			if pref.cli == assessorCLI && model == antigravitySonnetAuditModel.Model {
				model = s.antigravitySonnetAuditModelFor(ctx, uid).Model
			}
			if pref.cli == assessorCLI {
				if s.auditModelSpent(ctx, uid, AgentModel{CLI: pref.cli, Model: model}, now) {
					recordUntil(s.auditSpent.untilModel(now, uid, pref.cli, model))
					if pool := quotaPoolForCLI(pref.cli, model); pool != "" {
						recordUntil(s.quotaFullUntilPool(ctx, uid, pool, now))
					}
					continue
				}
			}
			if pref.cli == claudeCLI {
				if hold, err := s.claudeQuotaHoldFor(ctx, s.db.R, uid, projectID); err == nil && hold != nil {
					recordUntil(hold.Until)
					continue
				}
				if s.auditModelSpent(ctx, uid, AgentModel{CLI: claudeCLI}, now) {
					recordUntil(s.auditSpent.untilCLI(now, uid, claudeCLI))
					recordUntil(s.quotaFullUntil(ctx, uid, now))
					continue
				}
			}
			return reconcileRunnerPick{ownerID: uid, cli: pref.cli, model: model}
		}
	}

	if quotaUntil != nil {
		return reconcileRunnerPick{retryAfter: quotaUntil, why: "only Claude runner available and Claude quota is currently held"}
	}
	return reconcileRunnerPick{why: "no online runner with a ready CLI is available"}
}

// overlapSnapshot captures the pre-I/O row state used for strict SQL CAS so
// slow forge HTTP calls or job enqueues can never resurrect a dismissed row or
// clobber a concurrent reset for new heads or a new shared base.
type overlapSnapshot struct {
	id          int64
	status      string
	stage       string
	baseRef     string
	lowHeadSHA  string
	highHeadSHA string
}

func snapshotOf(row *prOverlapRow) overlapSnapshot {
	return overlapSnapshot{
		id:          row.ID,
		status:      row.Status,
		stage:       row.Stage,
		baseRef:     row.BaseRef,
		lowHeadSHA:  row.LowHeadSHA,
		highHeadSHA: row.HighHeadSHA,
	}
}

// guard is the WHERE clause, and its arguments, that matches the row only while
// it is still what the snapshot saw and has no runner job.
//
// Detection (recordDetectedOverlap) writes without the overlap lock. It resets a
// row for new heads or a new shared base by putting it back to detected/assess,
// which the status and stage alone can't tell from a row that was already
// there, so the heads and the base are part of the match. A StageRetarget row is
// the exception: it is never reset, detection only records the new heads and
// base on it in place, and whatever was decided for it under the lock (retarget
// done, retry deferred, handed to a person) still holds for them. Matching the
// heads there would drop that write whenever a push arrived during the forge
// call.
func (sn overlapSnapshot) guard() (string, []any) {
	where := `id = ? AND status = ? AND stage = ? AND runner_job_id IS NULL`
	args := []any{sn.id, sn.status, sn.stage}
	if overlapIsRetargetStage(sn.stage) {
		return where, args
	}
	return where + ` AND base_ref = ? AND low_head_sha = ? AND high_head_sha = ?`,
		append(args, sn.baseRef, sn.lowHeadSHA, sn.highHeadSHA)
}

// matches is guard for a row already read.
func (sn overlapSnapshot) matches(cur *prOverlapRow) bool {
	if cur == nil || cur.ID != sn.id || cur.Status != sn.status || cur.Stage != sn.stage || cur.RunnerJobID != 0 {
		return false
	}
	if overlapIsRetargetStage(sn.stage) {
		return true
	}
	return cur.BaseRef == sn.baseRef && cur.LowHeadSHA == sn.lowHeadSHA && cur.HighHeadSHA == sn.highHeadSHA
}

// dispatchPROverlapReconcile advances a pending overlap record:
//   - StageRetarget: retries only the forge EditPRBase call and finalizes
//     without enqueuing any runner job.
//   - StageAssess: enqueues a read-only assessment (ReadOnly: true, Push: false,
//     Permission: AgentRead) with both PRs' diffs injected directly into the prompt.
//   - StageApply: enqueues targeted branch integration (Push: true, Permission:
//     AgentEditRun) on the exact branch chosen in StageAssess.
//
// All database state transitions use strict SQL CAS against the pre-I/O snapshot;
// if the row was dismissed or reset while network I/O ran, any newly enqueued
// runner job is cancelled immediately.
func (s *Service) dispatchPROverlapReconcile(ctx context.Context, overlapID int64) error {
	unlock := s.overlapLocks.lock(overlapID)
	defer unlock()
	if err := s.dispatchPROverlapReconcileLocked(ctx, overlapID); !errors.Is(err, errPROverlapDispatchOff) {
		return err
	}
	return nil
}

// errPROverlapDispatchOff says the row's repository has no project that
// reconciles overlaps now, so no job is coming and nothing should wait for one.
var errPROverlapDispatchOff = errors.New("PR overlap reconciliation is off for this repository")

// dispatchPROverlapReconcileLocked is dispatchPROverlapReconcile for a caller
// that holds the row's overlap lock. Unlike it, it returns
// errPROverlapDispatchOff.
func (s *Service) dispatchPROverlapReconcileLocked(ctx context.Context, overlapID int64) error {
	row, err := s.prOverlapByID(ctx, s.db.R, overlapID)
	if err != nil {
		return err
	}
	if row.RunnerJobID != 0 && proverlap.IsActive(row.Status) {
		return nil
	}
	if proverlap.IsTerminal(row.Status) {
		return nil
	}
	if row.Attempts >= maxAttemptsForStage(row.Stage) && !overlapIsRetargetStage(row.Stage) {
		if row.Status == proverlap.StatusApplying {
			if err := s.markOverlapResolvedCAS(ctx, snapshotOf(row), proverlap.StatusFailed, cmp(row.OutcomeNote, "reconciliation attempts exhausted")); err != nil {
				return err
			}
			s.nudgeBabysit(row.LowPRID, false)
			s.nudgeBabysit(row.HighPRID, false)
			return nil
		}
		return nil
	}

	// StageRetarget never enqueues an LLM runner job: it only retries the forge
	// EditPRBase call for already-pushed Stage-2 commits and finalizes.
	if row.Status == proverlap.StatusApplying && overlapIsRetargetStage(row.Stage) {
		return s.retryOverlapRetargetLocked(ctx, row)
	}

	snap := snapshotOf(row)

	prA, err := s.prByID(ctx, s.db.R, row.LowPRID)
	if err != nil {
		return err
	}
	prB, err := s.prByID(ctx, s.db.R, row.HighPRID)
	if err != nil {
		return err
	}
	if !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
		return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "one or both pull requests are no longer open/eligible")
	}
	if row.Stage == proverlap.StageAssess && (prA.BaseRef == prB.HeadRef || prB.BaseRef == prA.HeadRef) {
		return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "pull requests are already stacked")
	}
	if row.Stage == proverlap.StageAssess && prA.BaseRef != prB.BaseRef {
		return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "pull requests no longer target the same base branch")
	}

	projectID, err := s.attachedProject(ctx, s.db.R, prA.ForgeID, prA.Repo)
	if err != nil {
		return err
	}
	if projectID == 0 {
		return errPROverlapDispatchOff
	}
	proj, err := s.projectByID(ctx, s.db.R, projectID)
	if missingOrDenied(err) {
		return errPROverlapDispatchOff
	}
	if err != nil {
		return err
	}
	if proj.Settings.NoPROverlapReconcile || proj.Settings.AgentsPaused {
		return errPROverlapDispatchOff
	}

	// Pick target, other, and Stage-2 gated PRs before checking blockers, so healthy, bounded in-flight blockers (active sibling
	// reconciliation, running babysit round, or active babysit_held push) take
	// precedence and never burn or expire the deferral budget (5926.1, c11694).
	var targetPR, otherPR *PullRequest
	var stage2GatedPRs []*PullRequest
	mode := proverlap.ModeAssessAndApply
	isApply := row.Stage == proverlap.StageApply && row.TargetPRID != 0
	if isApply {
		mode = proverlap.ModeExecutePlan
		if row.TargetPRID == prA.ID {
			targetPR, otherPR = prA, prB
		} else {
			targetPR, otherPR = prB, prA
		}
		stage2GatedPRs = []*PullRequest{targetPR}
		if row.Action == proverlap.ActionConsolidate && otherPR != nil {
			stage2GatedPRs = append(stage2GatedPRs, otherPR)
		}
	} else {
		if row.SuggestedParentPRID == prB.ID {
			targetPR, otherPR = prA, prB
		} else {
			targetPR, otherPR = prB, prA
		}
	}

	// Do not collide with another active reconciliation job on either PR.
	// That active job has its own bounded timeout/queue-expiry, so waiting on
	// it does not consume this row's deferral budget (c11694).
	if active, _ := s.activePROverlapFor(ctx, prA.ID); active != nil && active.ID != row.ID {
		return s.deferOverlapWaitBlockerCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "another reconciliation is active on #"+strconv.Itoa(prA.Number))
	}
	if active, _ := s.activePROverlapFor(ctx, prB.ID); active != nil && active.ID != row.ID {
		return s.deferOverlapWaitBlockerCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "another reconciliation is active on #"+strconv.Itoa(prB.Number))
	}

	// Never enqueue Stage-2 concurrently with a running babysit round or a
	// queued/running babysit_held push on a gated PR. Queued babysit rounds
	// are intentionally left intact here so failed runner selection, diff
	// fetch, or CAS never cancels them prematurely (5834.5); claim-time
	// mutual exclusion prevents races, queuedFrontRounds and
	// urgentOverlapApplyJob starvation,
	// and reconcileJobStarted withdraws queued rounds once Stage-2 runs.
	// Babysit rounds have their own 60-90m timeout and immediately wake
	// Stage-2 via resumeDeferredPROverlapApplyForPR on completion, so waiting
	// on them must not consume or expire the deferral budget (5926.1, c11694).
	if isApply {
		if waitNote, berr := s.blockingBabysitPushForOverlap(ctx, stage2GatedPRs); berr != nil {
			return berr
		} else if waitNote != "" {
			return s.deferOverlapWaitBlockerCAS(ctx, snap, s.now().Add(prReconcileBabysitRetryDelay), waitNote)
		}
	}

	// An expired budget doesn't fail the row here: time when nothing could be
	// dispatched (paused agents, an outage) counts toward it, so each row gets
	// this attempt, and deferOverlapPreEnqueueCAS fails it if that defers too
	// (c11885).

	// Defer if a live interactive session is actively editing either PR.
	if who, active := s.liveSessionOnPRQ(ctx, s.db.R, nil, prA); active {
		return s.deferOverlapPreEnqueueCAS(ctx, row, snap, s.now().Add(5*time.Minute), "deferred to live session "+who+" on #"+strconv.Itoa(prA.Number))
	}
	if who, active := s.liveSessionOnPRQ(ctx, s.db.R, nil, prB); active {
		return s.deferOverlapPreEnqueueCAS(ctx, row, snap, s.now().Add(5*time.Minute), "deferred to live session "+who+" on #"+strconv.Itoa(prB.Number))
	}

	// Before enqueuing Stage 2 on an ActionStack or ActionConsolidate row,
	// re-check the ci-urgent / blocked-parent guard on EVERY StageApply row —
	// including ActionStack rows where Stage 1 already retargeted childPR onto
	// parentPR.HeadRef (c12781, 7371.1, WP-2906). If already retargeted,
	// downgradeBlockedStage2ApplyLocked reverts childPR's base back to
	// row.BaseRef BEFORE finalizing resolved/keep_separate.
	if isApply && (row.Action == proverlap.ActionStack || row.Action == proverlap.ActionConsolidate) {
		why, berr := s.stage2BlockedReasonQ(ctx, s.db.R, row, prA, prB, targetPR, otherPR)
		if berr != nil {
			return berr
		}
		if why != "" {
			return s.downgradeBlockedStage2ApplyLocked(ctx, projectID, row, snap, prA, prB, targetPR, otherPR, why)
		}
	}
	if isApply && row.Action == proverlap.ActionStack {
		parentPR, childPR := stage2StackPair(row, prA, prB, targetPR, otherPR)
		if parentPR, err = s.prByID(ctx, s.db.R, parentPR.ID); err != nil {
			return err
		}
		if childPR, err = s.prByID(ctx, s.db.R, childPR.ID); err != nil {
			return err
		}
		if childPR.BaseRef != parentPR.HeadRef {
			// Only retarget if both PRs are still on the recorded shared base;
			// if a person moved either PR onto another base, do not overwrite it.
			if row.BaseRef != "" && (childPR.BaseRef != row.BaseRef || parentPR.BaseRef != row.BaseRef) {
				return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "pull requests no longer target the same base branch")
			}
			if s.wouldCreateStackCycle(ctx, childPR, parentPR) {
				return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusFailed,
					fmt.Sprintf("refused stacking #%d onto #%d: would create a stack cycle", childPR.Number, parentPR.Number))
			}
			f, ferr := s.forgeByID(ctx, prA.ForgeID)
			if ferr != nil {
				return s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "read forge: "+ferr.Error(), true)
			}
			summary := ""
			if row.Decision != nil {
				summary = row.Decision.Summary
			}
			why, rerr := s.retargetPRUnlessBlocked(ctx, f, projectID, parentPR, childPR, summary)
			if why != "" {
				return s.downgradeBlockedStage2ApplyLocked(ctx, projectID, row, snap, prA, prB, targetPR, otherPR, why)
			}
			if rerr != nil {
				if row.Attempts+1 >= maxAttemptsForStage(row.Stage) {
					return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusFailed,
						fmt.Sprintf("retargeting #%d base to %s failed: %v", childPR.Number, parentPR.HeadRef, rerr))
				}
				return s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay),
					fmt.Sprintf("retargeting #%d base to %s failed (will retry): %v", childPR.Number, parentPR.HeadRef, rerr), true)
			}
			// Re-read childPR after retarget.
			if fresh, ferr := s.prByID(ctx, s.db.R, childPR.ID); ferr == nil {
				if childPR.ID == prA.ID {
					prA = fresh
				} else {
					prB = fresh
				}
				if targetPR.ID == childPR.ID {
					targetPR = fresh
					stage2GatedPRs[0] = fresh
				}
			}
		}
	}

	pick := s.selectReconcileRunner(ctx, projectID, prA, prB)
	if pick.ownerID == 0 || pick.cli == "" {
		retryAt := s.now().Add(prReconcileRetryDelay)
		if pick.retryAfter != nil && pick.retryAfter.After(s.now()) {
			retryAt = *pick.retryAfter
		}
		return s.deferOverlapPreEnqueueCAS(ctx, row, snap, retryAt, pick.why)
	}

	f, err := s.forgeByID(ctx, prA.ForgeID)
	if err != nil {
		return err
	}
	cloneURL := (&stepRepo{Forge: f, Repo: prA.Repo}).cloneURL()

	s.loadPRFiles(ctx, prA)
	s.loadPRFiles(ctx, prB)
	var diffA, diffB string
	// Stage-1 read-only jobs run in AgentRead without shell/git access on 4/5 CLIs,
	// so always fetch both PR diffs (even for relation-only overlaps with 0 shared
	// files) and inject them directly into the Stage-1 prompt. Never dispatch a
	// Stage-1 assessment blind when a transient forge diff error occurs (c11096, 5525.5).
	if !isApply || len(row.SharedFiles) > 0 {
		var okA, okB bool
		diffA, okA = s.readPRDiffForOverlap(ctx, prA)
		diffB, okB = s.readPRDiffForOverlap(ctx, prB)
		if !isApply && (!okA || !okB) {
			return s.deferOverlapPreEnqueueCAS(ctx, row, snap, s.now().Add(prReconcileRetryDelay),
				"failed to fetch PR diff from forge for assessment; will retry")
		}
	}
	rctx, ctxSummary := s.buildPROverlapContext(ctx, row, prA, prB, projectID, pick.ownerID, targetPR, otherPR, diffA, diffB)
	prompt := proverlap.RenderReconcilePrompt(rctx, mode, untrusted)

	// Serialize the enqueue+commit section across overlapping pairs that share
	// either PR in canonical ascending PR-ID order (prA.ID < prB.ID because
	// low_pr_id < high_pr_id), eliminating the check-then-act race where two
	// pairs sharing a PR both enqueue jobs concurrently (c11095).
	unlockLowPR := s.overlapPRDispatchLocks.lock(prA.ID)
	unlockHighPR := s.overlapPRDispatchLocks.lock(prB.ID)
	prLocksHeld := true
	releasePRLocks := func() {
		if prLocksHeld {
			prLocksHeld = false
			unlockHighPR()
			unlockLowPR()
		}
	}
	defer releasePRLocks()

	// Re-check under PR dispatch locks before enqueuing a runner job if the row
	// changed or another pair sharing prA/prB acquired an active job during slow
	// forge diff I/O.
	if cur, cerr := s.prOverlapByID(ctx, s.db.R, row.ID); cerr != nil {
		if missingOrDenied(cerr) {
			return nil
		}
		return cerr
	} else if !snap.matches(cur) {
		return nil
	}
	if active, _ := s.activePROverlapFor(ctx, prA.ID); active != nil && active.ID != row.ID {
		releasePRLocks()
		return s.deferOverlapWaitBlockerCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "another reconciliation is active on #"+strconv.Itoa(prA.Number))
	}
	if active, _ := s.activePROverlapFor(ctx, prB.ID); active != nil && active.ID != row.ID {
		releasePRLocks()
		return s.deferOverlapWaitBlockerCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "another reconciliation is active on #"+strconv.Itoa(prB.Number))
	}
	if isApply {
		if waitNote, berr := s.blockingBabysitPushForOverlap(ctx, stage2GatedPRs); berr != nil {
			return berr
		} else if waitNote != "" {
			releasePRLocks()
			return s.deferOverlapWaitBlockerCAS(ctx, snap, s.now().Add(prReconcileBabysitRetryDelay), waitNote)
		}
		// Re-check urgency/blocked-parent guard after slow forge diff I/O so a
		// ci-urgent label added while diffs were fetched prevents Stage-2
		// enqueue and reverts any Stage-1 retarget (7456.2, WP-2906).
		if row.Action == proverlap.ActionStack || row.Action == proverlap.ActionConsolidate {
			why, berr := s.stage2BlockedReasonQ(ctx, s.db.R, row, prA, prB, targetPR, otherPR)
			if berr != nil {
				return berr
			}
			if why != "" {
				releasePRLocks()
				return s.downgradeBlockedStage2ApplyLocked(ctx, projectID, row, snap, prA, prB, targetPR, otherPR, why)
			}
		}
	}

	var aj AgentJob
	if isApply {
		protect, _ := babysitProtectPaths(targetPR)
		aj = AgentJob{
			CLI:           pick.cli,
			Model:         pick.model,
			Prompt:        prompt,
			Repo:          cloneURL,
			Base:          targetPR.HeadRef,
			Branch:        targetPR.HeadRef,
			Target:        otherPR.HeadRef,
			Push:          true,
			Permission:    AgentEditRun,
			ProtectPaths:  protect,
			CommitMessage: fmt.Sprintf("Reconcile #%d and #%d", prA.Number, prB.Number),
			WorkTimeout:   prReconcileWorkTimeout,
			KeepOnTimeout: false,
			JSONSchema:    proverlap.DecisionSchemaJSON(),
		}
	} else {
		// Stage 1: strictly read-only assessment so checkPreRoundConflict never
		// forces a merge and deliver() never pushes unwanted commits.
		aj = AgentJob{
			CLI:         pick.cli,
			Model:       pick.model,
			Prompt:      prompt,
			Repo:        cloneURL,
			Base:        targetPR.HeadRef,
			ReadOnly:    true,
			Permission:  AgentRead,
			WorkTimeout: prReconcileWorkTimeout,
			JSONSchema:  proverlap.DecisionSchemaJSON(),
		}
	}
	rawInput, err := json.Marshal(aj)
	if err != nil {
		return err
	}

	job, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{
		Kind:      JobAgent,
		OwnerID:   pick.ownerID,
		ProjectID: projectID,
		Input:     rawInput,
		Source:    prReconcileSource,
		SourceID:  row.ID,
		Timeout:   prReconcileTimeout,
	})
	if err != nil {
		releasePRLocks()
		return s.deferOverlapPreEnqueueCAS(ctx, row, snap, s.now().Add(prReconcileRetryDelay), "enqueue reconciliation job failed: "+err.Error())
	}

	if hook := s.overlapBeforeDispatchCommitHook; hook != nil {
		hook(row.ID, job.ID)
	}

	nextStatus := proverlap.StatusQueued
	if isApply {
		nextStatus = proverlap.StatusApplying
	}
	now := s.nowMS()
	where, whereArgs := snap.guard()
	var committed bool
	var lostPRRace bool
	var blockedWhy string
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		// Re-check urgency inside the commit transaction so a label committed
		// via SetPRUrgent or a forge webhook during EnqueueRunnerJob never
		// lets a Stage-2 push job commit (7456.2, WP-2906).
		if isApply && (row.Action == proverlap.ActionStack || row.Action == proverlap.ActionConsolidate) {
			why, berr := s.stage2BlockedReasonQ(ctx, t, row, prA, prB, targetPR, otherPR)
			if berr != nil {
				return berr
			}
			if why != "" {
				blockedWhy = why
				return nil
			}
		}
		args := append([]any{nextStatus, targetPR.ID, job.ID, ctxSummary, now, now}, whereArgs...)
		args = append(args,
			row.ID,
			prA.ID, prB.ID,
			proverlap.StatusApplying, proverlap.StageApply, proverlap.ActionStack,
			prA.ID, prB.ID,
			proverlap.StatusApplying, proverlap.StageApply, proverlap.ActionStack,
			proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying,
		)
		// #nosec G202 -- guard and overlapStackApplyParentSQL are fixed SQL fragments; values are bound
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, target_pr_id = ?, runner_job_id = ?, context_summary = ?,
			    attempts = attempts + 1, defer_count = 0,
			    stage_started_at = CASE WHEN attempts = 0 OR stage_started_at = 0 THEN ? ELSE stage_started_at END,
			    next_retry_at = NULL, outcome_note = '', updated_at = ?
			WHERE `+where+`
			  AND NOT EXISTS (
			      SELECT 1 FROM pr_overlaps o2
			      JOIN pull_requests l2 ON l2.id = o2.low_pr_id
			      JOIN pull_requests h2 ON h2.id = o2.high_pr_id
			      WHERE o2.id != ?
			        AND (
			            (o2.low_pr_id IN (?, ?) AND NOT `+overlapStackApplyParentSQL("o2", "l2", "h2")+`)
			            OR (o2.high_pr_id IN (?, ?) AND NOT `+overlapStackApplyParentSQL("o2", "h2", "l2")+`)
			        )
			        AND o2.runner_job_id IS NOT NULL
			        AND o2.status IN (?, ?, ?)
			        AND l2.state IN ('open', 'draft') AND l2.outside = 0 AND l2.superseded_at IS NULL
			        AND h2.state IN ('open', 'draft') AND h2.outside = 0 AND h2.superseded_at IS NULL
			  )`, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			committed = true
		} else if cur, cerr := s.prOverlapByID(ctx, t, row.ID); cerr == nil && snap.matches(cur) {
			lostPRRace = true
		}
		return nil
	}); err != nil {
		releasePRLocks()
		s.cancelStepJob(context.WithoutCancel(ctx), job.ID, "PR overlap dispatch DB update failed")
		return err
	}
	releasePRLocks()
	if blockedWhy != "" {
		s.cancelStepJob(context.WithoutCancel(ctx), job.ID, "PR overlap blocked before dispatch commit: "+blockedWhy)
		return s.downgradeBlockedStage2ApplyLocked(ctx, projectID, row, snap, prA, prB, targetPR, otherPR, blockedWhy)
	}
	if !committed {
		// Row was dismissed, resolved, reset for fresh heads, or another pair
		// sharing one of these PRs claimed an active job first: abort the
		// orphaned job immediately.
		s.cancelStepJob(context.WithoutCancel(ctx), job.ID, "PR overlap state changed during dispatch")
		if lostPRRace {
			return s.deferOverlapWaitBlockerCAS(ctx, snap, s.now().Add(prReconcileRetryDelay),
				fmt.Sprintf("another reconciliation became active on #%d or #%d", prA.Number, prB.Number))
		}
		return nil
	}

	// Guard against enqueue-before-update race: if the job already reached a
	// terminal state (done, failed, cancelled, expired) before runner_job_id was
	// persisted, process it now.
	var jState string
	if s.db.R.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, job.ID).Scan(&jState) == nil &&
		runnerJobTerminal(jState) {
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() { s.handleReconcileJobFinished(bg, job.ID) })
	}
	return nil
}

// retryOverlapRetarget acquires the overlap lock and retries a parked
// StageRetarget row (with humanRequested=true when triggered by an explicit
// person choice on the escalation request).
func (s *Service) retryOverlapRetarget(ctx context.Context, overlapID int64, humanRequested bool) error {
	unlock := s.overlapLocks.lock(overlapID)
	defer unlock()
	row, err := s.prOverlapByID(ctx, s.db.R, overlapID)
	if err != nil {
		return err
	}
	if row.Status != proverlap.StatusApplying || !overlapIsRetargetStage(row.Stage) {
		return nil
	}
	return s.retryOverlapRetargetOptLocked(ctx, row, humanRequested)
}

// retryOverlapRetargetLocked retries ONLY the forge EditPRBase call for an
// overlap in StageRetarget (whose Stage-2 commits were already pushed) and
// finalizes as StatusReconciled on success — never enqueuing an LLM job. Stage 2
// already merged the parent into the child, so every way this can give up short
// of a pull request ending hands the row to a person (escalatePushedStack) and
// keeps the merge hold; nothing here fails or resolves it.
func (s *Service) retryOverlapRetargetLocked(ctx context.Context, row *prOverlapRow) error {
	return s.retryOverlapRetargetOptLocked(ctx, row, false)
}

func (s *Service) retryOverlapRetargetOptLocked(ctx context.Context, row *prOverlapRow, humanRequested bool) error {
	snap := snapshotOf(row)
	prA, prB, err := s.loadOverlapPRPair(ctx, s.db.R, row.LowPRID, row.HighPRID)
	if err != nil {
		return err
	}
	if row.Stage == proverlap.StageHeldRetarget {
		return s.recoverHeldRetargetLocked(ctx, row, snap, prA, prB)
	}
	roleParent, roleChild := overlapStackRoles(row, prA, prB)
	childID := row.ChildPRID
	if childID == 0 {
		childID = row.TargetPRID
	}
	if childID != 0 {
		if !prEligibleForOverlap(roleChild) {
			return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "held pull request is no longer open/eligible")
		}
		if pushedStackParentMergedIntoBase(row, roleParent) {
			return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "parent pull request merged into shared base")
		}
		if roleParent != nil && prEligibleForOverlap(roleParent) && roleParent.HeadRef != "" && roleChild.BaseRef == roleParent.HeadRef {
			s.finalizeRetargetAlreadyDoneLocked(ctx, row, roleParent, roleChild)
			return nil
		}
		if !pushedStackHoldsPR(row, roleChild, roleParent) {
			return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "pull requests no longer target the same base branch")
		}
		if !prEligibleForOverlap(roleParent) {
			return s.escalatePushedStackEndedParentLocked(ctx, row, snap, prA, prB, roleParent, roleChild, true)
		}
	} else {
		if !prEligibleForOverlap(prA) && !prEligibleForOverlap(prB) {
			return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "one or both pull requests are no longer open/eligible")
		}
		if !pushedStackHoldsPR(row, prA, prB) && !pushedStackHoldsPR(row, prB, prA) {
			return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "pull requests no longer target the same base branch")
		}
		if !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
			return s.escalatePushedStackEndedParentLocked(ctx, row, snap, prA, prB, nil, nil, true)
		}
	}
	projectID, err := s.attachedProject(ctx, s.db.R, row.ForgeID, row.Repo)
	if err != nil {
		return err
	}
	optOut := false
	if projectID != 0 {
		proj, perr := s.projectByID(ctx, s.db.R, projectID)
		if perr != nil && !overlapPRNotFound(perr) {
			return perr
		}
		if perr == nil && proj.Settings.NoPROverlapReconcile {
			optOut = true
		}
	}
	parentPR, childPR := overlapStackPair(row, prA, prB)
	if optOut && !humanRequested {
		// Honor project opt-out by making zero forge calls, while still handing
		// the already-pushed child to a person so it keeps its merge hold and
		// gets a Waypoint request instead of sitting silently in StatusApplying.
		var parentID, childID int64
		reason := fmt.Sprintf("stacked #%d and #%d pushed merged commits, but PR overlap reconciliation was disabled for this project before base retarget completed; human action needed", prA.Number, prB.Number)
		if parentPR != nil && childPR != nil {
			parentID, childID = parentPR.ID, childPR.ID
			reason = fmt.Sprintf("stacked #%d onto #%d and pushed merged commits, but PR overlap reconciliation was disabled for this project before base retarget completed; human action needed", childPR.Number, parentPR.Number)
		}
		s.escalatePushedStack(ctx, nil, projectID, snap, prA, prB, parentID, childID, row.Decision, reason)
		return nil
	}
	f, err := s.forgeByID(ctx, prA.ForgeID)
	if err != nil {
		return s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "read forge: "+err.Error(), true)
	}
	if parentPR == nil || childPR == nil {
		s.escalatePushedStack(ctx, f, projectID, snap, prA, prB, 0, 0, row.Decision,
			fmt.Sprintf("a stack of #%d and #%d pushed merged commits, but the record lost which is stacked on which; check neither carries the other's commits before merging",
				prA.Number, prB.Number))
		return nil
	}
	dec := row.Decision
	if dec == nil {
		dec = &proverlap.ReconcileDecision{
			Action:         proverlap.ActionStack,
			ParentPRNumber: parentPR.Number,
			ChildPRNumber:  childPR.Number,
			Summary:        fmt.Sprintf("Stack #%d onto #%d", childPR.Number, parentPR.Number),
		}
	}
	if s.wouldCreateStackCycle(ctx, childPR, parentPR) {
		s.escalateExhaustedRetarget(ctx, f, projectID, snap, prA, prB, parentPR, childPR, dec,
			fmt.Sprintf("refused stacking #%d onto #%d: would create a stack cycle", childPR.Number, parentPR.Number))
		return nil
	}
	if row.Attempts >= maxAttemptsForStage(row.Stage) {
		// Retries were exhausted (e.g. rows from before escalation existed): escalate
		// instead of failing so the child keeps its merge hold.
		s.escalateExhaustedRetarget(ctx, f, projectID, snap, prA, prB, parentPR, childPR, dec,
			cmp(row.OutcomeNote, "retarget retries exhausted"))
		return nil
	}
	if err := s.retargetPRForReconcile(ctx, f, projectID, parentPR, childPR, dec.Summary); err != nil {
		if row.Attempts+1 >= maxAttemptsForStage(row.Stage) {
			s.escalateExhaustedRetarget(ctx, f, projectID, snap, prA, prB, parentPR, childPR, dec,
				fmt.Sprintf("retargeting #%d base to %s failed: %v", childPR.Number, parentPR.HeadRef, err))
			return nil
		}
		return s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay),
			fmt.Sprintf("retargeting #%d base to %s failed (will retry): %v", childPR.Number, parentPR.HeadRef, err), true)
	}
	outcomeNote := fmt.Sprintf("stacked #%d onto #%d (retargeted base to %s) and pushed reconciled commits", childPR.Number, parentPR.Number, parentPR.HeadRef)
	if s.finalizeReconciliationCAS(ctx, f, projectID, snap, 0, prA, prB, dec, proverlap.StatusReconciled, parentPR.ID, childPR.ID, 0, 0, 0, childPR.ID, "", outcomeNote, true) {
		s.nudgeBabysit(prA.ID, false)
		s.nudgeBabysit(prB.ID, false)
	}
	return nil
}

// recoverHeldRetargetLocked finishes escalating a StageHeldRetarget row that
// remained in StatusApplying (for example if the process restarted between
// parking and escalating). Held protected-file changes always require a person's
// decision, so this never finalizes as StatusReconciled or drops the hold while
// the child PR is still open/eligible.
func (s *Service) recoverHeldRetargetLocked(ctx context.Context, row *prOverlapRow, snap overlapSnapshot, prA, prB *PullRequest) error {
	prByRole := func(id int64) *PullRequest {
		if id == 0 {
			return nil
		}
		if prA != nil && prA.ID == id {
			return prA
		}
		if prB != nil && prB.ID == id {
			return prB
		}
		return nil
	}
	parentPR, childPR := prByRole(row.ParentPRID), prByRole(row.ChildPRID)
	if childPR == nil {
		if target := prByRole(row.TargetPRID); target != nil {
			childPR = target
			if prA != nil && childPR.ID == prA.ID {
				parentPR = prB
			} else {
				parentPR = prA
			}
		}
	}
	if childPR != nil && !prEligibleForOverlap(childPR) {
		return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "held pull request is no longer open/eligible")
	}
	if childPR == nil && !prEligibleForOverlap(prA) && !prEligibleForOverlap(prB) {
		return s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusResolved, "one or both pull requests are no longer open/eligible")
	}
	projectID, err := s.attachedProject(ctx, s.db.R, row.ForgeID, row.Repo)
	if err != nil {
		return err
	}
	optOut := false
	if projectID != 0 {
		proj, perr := s.projectByID(ctx, s.db.R, projectID)
		if perr != nil && !overlapPRNotFound(perr) {
			return perr
		}
		if perr == nil && proj.Settings.NoPROverlapReconcile {
			optOut = true
		}
	}
	var f *Forge
	if !optOut {
		var ferr error
		f, ferr = s.forgeByID(ctx, row.ForgeID)
		if ferr != nil {
			return s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "read forge: "+ferr.Error(), true)
		}
	}
	dispA := overlapDisplayPR(prA, row.LowPRID, row.ForgeID, row.Repo)
	dispB := overlapDisplayPR(prB, row.HighPRID, row.ForgeID, row.Repo)
	var parentID, childID int64
	if parentPR != nil {
		parentID = parentPR.ID
	} else {
		parentID = row.ParentPRID
	}
	if childPR != nil {
		childID = childPR.ID
	} else {
		childID = row.ChildPRID
	}
	reason := cmp(row.OutcomeNote, fmt.Sprintf("stacked %s and %s with held protected-file changes; human review needed", overlapPRRef(prA, row.LowPRID), overlapPRRef(prB, row.HighPRID)))
	s.escalatePushedStack(ctx, f, projectID, snap, dispA, dispB, parentID, childID, row.Decision, reason)
	if childPR != nil && (!prEligibleForOverlap(parentPR) || (parentPR != nil && childPR.BaseRef == parentPR.HeadRef)) {
		if err := s.downgradeHeldRetargetToApply(ctx, row.ID, ""); err != nil {
			s.log.WarnContext(ctx, "preserve held protected-file hold after recovery", "overlap", row.ID, "err", err)
		}
	}
	return nil
}

// escalatePushedStackEndedParentLocked hands a StageRetarget row whose parent
// ended without merging into the shared base to a person so the child keeps
// its merge hold (5981.1). Respects project opt-out by skipping forge reads
// and comments when NoPROverlapReconcile is set.
func (s *Service) escalatePushedStackEndedParentLocked(ctx context.Context, row *prOverlapRow, snap overlapSnapshot, prA, prB, parentPR, childPR *PullRequest, deferOnForgeErr bool) error {
	projectID, err := s.attachedProject(ctx, s.db.R, row.ForgeID, row.Repo)
	if err != nil {
		return err
	}
	optOut := false
	if projectID != 0 {
		proj, perr := s.projectByID(ctx, s.db.R, projectID)
		if perr != nil && !overlapPRNotFound(perr) {
			return perr
		}
		if perr == nil && proj.Settings.NoPROverlapReconcile {
			optOut = true
		}
	}
	var f *Forge
	if !optOut {
		var ferr error
		f, ferr = s.forgeByID(ctx, row.ForgeID)
		if ferr != nil {
			if deferOnForgeErr {
				return s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "read forge: "+ferr.Error(), true)
			}
			return ferr
		}
	}
	dispA := overlapDisplayPR(prA, row.LowPRID, row.ForgeID, row.Repo)
	dispB := overlapDisplayPR(prB, row.HighPRID, row.ForgeID, row.Repo)
	var parentID, childID int64
	var reason string
	if childPR != nil {
		childID = childPR.ID
		parentID = row.ParentPRID
		if parentPR != nil {
			parentID = parentPR.ID
		}
		reason = fmt.Sprintf("stacked #%d onto %s and pushed merged commits, but %s ended without merging into %s before base retarget completed; human review needed",
			childPR.Number, overlapPRRef(parentPR, parentID), overlapPRRef(parentPR, parentID), cmp(row.BaseRef, childPR.BaseRef))
	} else {
		reason = fmt.Sprintf("a stack of %s and %s pushed merged commits, but one pull request ended without merging into %s before base retarget completed; human review needed",
			overlapPRRef(prA, row.LowPRID), overlapPRRef(prB, row.HighPRID), cmp(row.BaseRef, "the shared base"))
	}
	s.escalatePushedStack(ctx, f, projectID, snap, dispA, dispB, parentID, childID, row.Decision, reason)
	return nil
}

// escalateExhaustedRetarget hands an overlap whose forge retarget cannot be
// completed (retries ran out, or the stack would now form a cycle) to a person
// instead of failing it: see escalatePushedStack.
func (s *Service) escalateExhaustedRetarget(ctx context.Context, f *Forge, projectID int64, snap overlapSnapshot, prA, prB, parentPR, childPR *PullRequest, dec *proverlap.ReconcileDecision, note string) {
	reason := fmt.Sprintf("stacked #%d onto #%d and pushed merged commits, but retargeting the base could not be completed; human action needed (%s)",
		childPR.Number, parentPR.Number, excerpt(note, 200))
	s.escalatePushedStack(ctx, f, projectID, snap, prA, prB, parentPR.ID, childPR.ID, dec, reason)
}

// escalatePushedStack moves a parked StageRetarget row (snap) to needs_person
// with a request. Stage 2 already pushed merged commits onto the child, so the
// row must keep holding it from auto-merging on the shared base until someone
// resolves it. The row stays in StageRetarget and keeps the head SHAs it
// recorded (the pushed commit, which pull_requests may not have caught up to),
// so it stays an overlapHoldsPushedStack row that no later push resets.
func (s *Service) escalatePushedStack(ctx context.Context, f *Forge, projectID int64, snap overlapSnapshot, prA, prB *PullRequest, parentID, childID int64, dec *proverlap.ReconcileDecision, reason string) {
	var d proverlap.ReconcileDecision
	if dec != nil {
		d = *dec
	} else {
		d = proverlap.ReconcileDecision{Action: proverlap.ActionStack, Summary: fmt.Sprintf("Stack #%d and #%d", prA.Number, prB.Number)}
	}
	d.NeedsHumanReason = cmp(d.NeedsHumanReason, reason)
	reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, &d, true)
	if s.finalizeReconciliationCAS(ctx, f, projectID, snap, 0, prA, prB, &d, proverlap.StatusNeedsPerson,
		parentID, childID, 0, 0, reqID, 0, "", reason, true) {
		s.nudgeBabysit(prA.ID, false)
		s.nudgeBabysit(prB.ID, false)
	}
}

// parkPushedStackLocked is the one way out for a Stage-2 stack job that pushed
// merged commits onto a child still targeting the shared base, whatever else
// went wrong with it (the retarget failed, the job timed out after its commits
// were delivered, its answer was unusable, heads moved under it). The row is
// parked in applying/retarget with the pushed commit recorded, which keeps the
// merge hold and leaves only the forge retarget to do. With retryNow the
// retarget is tried (or, out of attempts, escalated) at once rather than at the
// next sweep. The caller holds the overlap lock.
func (s *Service) parkPushedStackLocked(ctx context.Context, row *prOverlapRow, jobID int64, prA, prB, parentPR, childPR *PullRequest, dec *proverlap.ReconcileDecision, pushed bool, pushedSHA, note string, retryNow bool) {
	if dec == nil {
		dec = &proverlap.ReconcileDecision{
			Action:         proverlap.ActionStack,
			ParentPRNumber: parentPR.Number,
			ChildPRNumber:  childPR.Number,
			Summary:        fmt.Sprintf("Stack #%d onto #%d", childPR.Number, parentPR.Number),
		}
	}
	if !s.parkOverlapRetarget(ctx, row.ID, jobID, prA, prB, dec, parentPR.ID, childPR.ID, pushedSHA, s.now().Add(prReconcileRetryDelay), note) {
		return
	}
	if pushed {
		s.refreshFromForge(ctx, childPR.ID)
		if pushedSHA == "" {
			s.syncOverlapHeadSHA(ctx, row.ID, childPR.ID, childPR.HeadSHA)
		}
	}
	if !retryNow {
		return
	}
	fresh, err := s.prOverlapByID(ctx, s.db.R, row.ID)
	if err != nil || !overlapHoldsPushedStack(fresh) || fresh.Status != proverlap.StatusApplying {
		return
	}
	if err := s.retryOverlapRetargetLocked(ctx, fresh); err != nil {
		s.log.WarnContext(ctx, "retry PR overlap retarget after park", "overlap", row.ID, "err", err)
	}
}

// finalizeRetargetAlreadyDoneLocked marks a parked applying/retarget row
// reconciled once childPR is found stacked on parentPR without the retry having
// done it (a person retargeted it, or the forge applied a call that had reported
// an error). It does nothing unless the child's base is the parent's head: two
// pull requests stacked the other way round are not this.
func (s *Service) finalizeRetargetAlreadyDoneLocked(ctx context.Context, fresh *prOverlapRow, parentPR, childPR *PullRequest) {
	if fresh == nil || fresh.Status != proverlap.StatusApplying || fresh.Stage != proverlap.StageRetarget || fresh.RunnerJobID != 0 {
		return
	}
	if parentPR == nil || childPR == nil || parentPR.HeadRef == "" || childPR.BaseRef != parentPR.HeadRef {
		return
	}
	prA, prB := parentPR, childPR
	if prB.ID < prA.ID {
		prA, prB = prB, prA
	}
	projectID, perr := s.attachedProject(ctx, s.db.R, prA.ForgeID, prA.Repo)
	if perr != nil {
		s.log.WarnContext(ctx, "read project for PR overlap retarget finalize", "overlap", fresh.ID, "err", perr)
	}
	optOut := false
	if projectID != 0 {
		if proj, perr := s.projectByID(ctx, s.db.R, projectID); perr == nil && proj.Settings.NoPROverlapReconcile {
			optOut = true
		}
	}
	var f *Forge
	if !optOut {
		var ferr error
		f, ferr = s.forgeByID(ctx, prA.ForgeID)
		if ferr != nil {
			return
		}
	}
	dec := fresh.Decision
	if dec == nil {
		dec = &proverlap.ReconcileDecision{
			Action:         proverlap.ActionStack,
			ParentPRNumber: parentPR.Number,
			ChildPRNumber:  childPR.Number,
		}
	}
	outcomeNote := fmt.Sprintf("stacked #%d onto #%d (base already set to %s)", childPR.Number, parentPR.Number, parentPR.HeadRef)
	if s.finalizeReconciliationCAS(ctx, f, projectID, snapshotOf(fresh), 0, prA, prB, dec, proverlap.StatusReconciled, parentPR.ID, childPR.ID, 0, 0, 0, childPR.ID, "", outcomeNote, !optOut) {
		s.nudgeBabysit(prA.ID, false)
		s.nudgeBabysit(prB.ID, false)
	}
}

// deferOverlapWaitBlockerCAS records a retry deferral while waiting on a
// healthy, bounded in-flight blocker (another pair's active reconciliation
// job, a running babysit round, or an active babysit_held push). Unlike
// deferOverlapPreEnqueueCAS, it never burns or expires the deferral budget and
// clears any prior transient defer_count so overlapHoldReasonAt keeps the
// merge hold intact until the blocker finishes (5926.1, c11694).
func (s *Service) deferOverlapWaitBlockerCAS(ctx context.Context, snap overlapSnapshot, retryAt time.Time, note string) error {
	now := s.nowMS()
	where, whereArgs := snap.guard()
	return s.write(ctx, SystemActor(), func(t *tx) error {
		// #nosec G202 -- fixed SQL fragments; values are bound
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET defer_count = 0, outcome_note = ?, next_retry_at = ?, updated_at = ?
			WHERE `+where,
			append([]any{excerpt(note, 500), retryAt.UnixMilli(), now}, whereArgs...)...)
		return err
	})
}

func (s *Service) deferOverlapPreEnqueueCAS(ctx context.Context, row *prOverlapRow, snap overlapSnapshot, retryAt time.Time, note string) error {
	if overlapIsRetargetStage(row.Stage) {
		return s.deferOverlapRetryCAS(ctx, snap, retryAt, note, false)
	}
	now := s.now()
	started := overlapStageStart(row)
	if row.DeferCount == 0 || started.IsZero() {
		started = now
	}
	maxAge := overlapDeferralMaxForStage(row.Stage)
	if maxAge > 0 && (row.DeferCount+1 >= prReconcileMaxDeferrals || !now.Before(started.Add(maxAge))) {
		err := s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusFailed,
			fmt.Sprintf("reconciliation deferral budget exhausted (%s)", excerpt(note, 250)))
		if err == nil {
			s.log.InfoContext(ctx, "PR overlap deferral budget exhausted", "overlap", row.ID, "stage", row.Stage, "defer_count", row.DeferCount+1, "reason", excerpt(note, 120))
			s.nudgeBabysit(row.LowPRID, false)
			s.nudgeBabysit(row.HighPRID, false)
		}
		return err
	}
	if maxAge > 0 {
		deadline := started.Add(maxAge)
		if retryAt.After(deadline) {
			retryAt = deadline
		}
	}
	where, whereArgs := snap.guard()
	return s.write(ctx, SystemActor(), func(t *tx) error {
		// #nosec G202 -- fixed SQL fragments; values are bound
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET defer_count = defer_count + 1,
			    stage_started_at = CASE WHEN defer_count = 0 OR stage_started_at = 0 THEN ? ELSE stage_started_at END,
			    outcome_note = ?, next_retry_at = ?, updated_at = ?
			WHERE `+where,
			append([]any{started.UnixMilli(), excerpt(note, 500), retryAt.UnixMilli(), now.UnixMilli()}, whereArgs...)...)
		return err
	})
}

func (s *Service) deferOverlapRetryCAS(ctx context.Context, snap overlapSnapshot, retryAt time.Time, note string, incAttempts bool) error {
	now := s.nowMS()
	where, whereArgs := snap.guard()
	set := `outcome_note = ?, next_retry_at = ?, updated_at = ?`
	if incAttempts {
		set = `attempts = attempts + 1, ` + set
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		// #nosec G202 -- fixed SQL fragments; values are bound
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET `+set+` WHERE `+where,
			append([]any{excerpt(note, 500), retryAt.UnixMilli(), now}, whereArgs...)...)
		return err
	})
}

func (s *Service) markOverlapResolvedCAS(ctx context.Context, snap overlapSnapshot, status, note string) error {
	now := s.nowMS()
	where, whereArgs := snap.guard()
	var closeReqID int64
	var updated bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		cur, err := s.prOverlapByID(ctx, t, snap.id)
		if err != nil {
			return err
		}
		if cur.RequestID != 0 && cur.Status == proverlap.StatusNeedsPerson {
			closeReqID = cur.RequestID
		}
		setAction := ""
		if status == proverlap.StatusResolved {
			setAction = "stage = 'assess', action = '', "
		}
		// #nosec G202 -- fixed SQL fragments; values are bound
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, `+setAction+`runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE `+where,
			append([]any{status, excerpt(note, 500), now, now}, whereArgs...)...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
		}
		return nil
	})
	if err == nil && updated && closeReqID != 0 {
		s.closeStaleRequest(context.WithoutCancel(ctx), closeReqID, "Closed automatically: PR overlap "+status+" ("+excerpt(note, 200)+").")
	}
	return err
}

func (s *Service) markOverlapResolvedForJob(ctx context.Context, overlapID, jobID int64, status, note string) {
	now := s.nowMS()
	var closeReqID int64
	var updated bool
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		cur, err := s.prOverlapByID(ctx, t, overlapID)
		if err != nil {
			return err
		}
		if cur.RequestID != 0 && cur.Status == proverlap.StatusNeedsPerson {
			closeReqID = cur.RequestID
		}
		setAction := ""
		if status == proverlap.StatusResolved {
			setAction = "stage = 'assess', action = '', "
		}
		// #nosec G202 -- fixed SQL fragments; values are bound
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, `+setAction+`runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE id = ? AND runner_job_id = ? AND status != ?`,
			status, excerpt(note, 500), now, now, overlapID, jobID, proverlap.StatusDismissed)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "update PR overlap state", "overlap", overlapID, "status", status, "err", err)
		return
	}
	if updated && closeReqID != 0 {
		s.closeStaleRequest(context.WithoutCancel(ctx), closeReqID, "Closed automatically: PR overlap "+status+" ("+excerpt(note, 200)+").")
	}
}

// blockingBabysitPushForOverlap checks whether any Stage-2 gated PR currently
// has a running non-audit babysit push job or a queued/running babysit_held
// protected-file push job. It returns a structured deferral note prefixed by
// prOverlapWaitBabysitPrefix or prOverlapWaitHeldPushPrefix so
// resumeDeferredPROverlapApplyForPR wakes only babysit-deferred rows (5869.2).
// Queued babysit rounds are intentionally NOT withdrawn here (5834.5).
func (s *Service) blockingBabysitPushForOverlap(ctx context.Context, prs []*PullRequest) (string, error) {
	for _, pr := range prs {
		if pr == nil {
			continue
		}
		b, berr := s.activeBabysit(ctx, s.db.R, pr.ID)
		if berr != nil {
			return "", berr
		}
		if b != nil && b.JobID != 0 {
			j, jerr := lookupRunnerJob(ctx, s, b.JobID)
			if jerr != nil && !missingOrDenied(jerr) {
				return "", jerr
			}
			if j != nil && j.State == "running" && isBabysitPushJob(j.Source, j.Kind) {
				return fmt.Sprintf("%s #%d on #%d", prOverlapWaitBabysitPrefix, b.Round, pr.Number), nil
			}
		}
		held, herr := s.hasActiveBabysitHeldJob(ctx, pr.ID)
		if herr != nil {
			return "", herr
		}
		if held {
			return fmt.Sprintf("%s on #%d", prOverlapWaitHeldPushPrefix, pr.Number), nil
		}
	}
	return "", nil
}

// hasActiveBabysitHeldJob reports whether prID currently has a queued or
// running babysit_held protected-file push job.
func (s *Service) hasActiveBabysitHeldJob(ctx context.Context, prID int64) (bool, error) {
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT j.id FROM runner_jobs j
		JOIN babysits b ON b.id = j.source_id
		WHERE j.source = ? AND b.pr_id = ? AND j.state IN ('queued', 'running')
		LIMIT 1`, babysitHeldSource, prID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return id != 0, nil
}

// reconcileAgentActor returns an admin-scoped actor marked as an automated
// agent (WritesAsAgent() == true) so SupersedePullRequest enforces the
// in-transaction agentSupersedeRule and leaves person-requested audits alone.
func reconcileAgentActor() *Actor {
	return &Actor{
		User:  &User{ID: 0, Username: "system", DisplayName: "Waypoint", IsAdmin: true},
		Agent: "waypoint/pr-reconcile",
	}
}

func (s *Service) stillOwnsReconcileJob(ctx context.Context, overlapID, jobID int64) (bool, error) {
	row, err := s.prOverlapByID(ctx, s.db.R, overlapID)
	if err != nil {
		return false, err
	}
	return row.Status != proverlap.StatusDismissed && row.RunnerJobID == jobID, nil
}

// reconcileJobStarted marks a queued pr_reconcile overlap record as running
// when a runner claims its job.
func (s *Service) reconcileJobStarted(ctx context.Context, e *Event) {
	if e == nil || e.Kind != EvRunnerJobUpdated {
		return
	}
	if st, _ := e.Data["state"].(string); st != "running" {
		return
	}
	jobID := dataInt(e, "job")
	if jobID == 0 {
		return
	}
	bg := withoutLineLocks(context.WithoutCancel(ctx))
	s.goBG(func() {
		if err := s.write(bg, SystemActor(), func(t *tx) error {
			_, err := t.ExecContext(bg, `UPDATE pr_overlaps SET status = ?, updated_at = ?
				WHERE runner_job_id = ? AND status = ?`,
				proverlap.StatusRunning, s.nowMS(), jobID, proverlap.StatusQueued)
			return err
		}); err != nil {
			s.log.WarnContext(bg, "mark PR overlap reconciliation running", "job", jobID, "err", err)
		}
		// When a Stage-2 apply job starts running, nudge every gated PR's
		// babysitter (child for ActionStack; both keep and close for
		// ActionConsolidate) so any queued babysit round is withdrawn
		// immediately (WP-2735, 5834.3).
		if row, err := scanPROverlap(s.db.R.QueryRowContext(bg, `SELECT `+prOverlapCols+`
			FROM pr_overlaps
			WHERE runner_job_id = ? AND status = ? AND stage = ?`,
			jobID, proverlap.StatusApplying, proverlap.StageApply)); err == nil {
			for _, prID := range overlapStage2GatedPRIDs(row) {
				s.nudgeBabysit(prID, false)
			}
		}
	})
}

// reconcileJobFinished is invoked from afterDispatch when a pr_reconcile runner
// job completes. It parses the structured architectural decision and executes
// stacking, rebasing, consolidation, merge-ordering, or human escalation.
func (s *Service) reconcileJobFinished(ctx context.Context, e *Event) {
	if e == nil || e.Kind != EvRunnerJobFinished {
		return
	}
	source, _ := e.Data["source"].(string)
	if source != prReconcileSource {
		return
	}
	jobID := dataInt(e, "job")
	if jobID == 0 {
		return
	}
	bg := withoutLineLocks(context.WithoutCancel(ctx))
	s.goBG(func() {
		s.handleReconcileJobFinished(bg, jobID)
	})
}

// overlapHeadsChanged reports whether either PR received new commits that the
// in-flight reconciliation job did not run against, or either PR moved off the
// expected base branch. For StageApply, a head change on checkedOutPR matching
// our own job's push is not external, and for ActionStack a child stacked on
// its parent (child.BaseRef == parent.HeadRef) is expected.
func overlapHeadsChanged(row *prOverlapRow, prA, prB *PullRequest, state string, pushed bool, pushedSHA string, checkedOutPR *PullRequest) bool {
	ownPush := func(pr *PullRequest) bool {
		if row.Stage != proverlap.StageApply || state != "done" || !pushed || checkedOutPR == nil || checkedOutPR.ID != pr.ID {
			return false
		}
		return pushedSHA == "" || sameSHA(pr.HeadSHA, pushedSHA)
	}
	if row.LowHeadSHA != "" && prA.HeadSHA != "" && !sameSHA(row.LowHeadSHA, prA.HeadSHA) && !ownPush(prA) {
		return true
	}
	if row.HighHeadSHA != "" && prB.HeadSHA != "" && !sameSHA(row.HighHeadSHA, prB.HeadSHA) && !ownPush(prB) {
		return true
	}
	if row.BaseRef != "" {
		if row.Stage == proverlap.StageApply && row.Action == proverlap.ActionStack {
			if parent, child := overlapStackPair(row, prA, prB); parent != nil && child != nil {
				if parent.BaseRef != row.BaseRef {
					return true
				}
				if child.BaseRef != parent.HeadRef && child.BaseRef != row.BaseRef {
					return true
				}
				return false
			}
		}
		if prA.BaseRef != row.BaseRef || prB.BaseRef != row.BaseRef {
			return true
		}
	}
	return false
}

// overlapBaseNoLongerMatches reports whether one or both PRs moved off the base
// branch expected for this reconciliation stage (for example, a person moved one
// PR to another branch while the job was running).
func overlapBaseNoLongerMatches(row *prOverlapRow, prA, prB *PullRequest) bool {
	if row.BaseRef == "" {
		return false
	}
	if row.Stage == proverlap.StageApply && row.Action == proverlap.ActionStack {
		if parent, child := overlapStackPair(row, prA, prB); parent != nil && child != nil {
			return parent.BaseRef != row.BaseRef || (child.BaseRef != parent.HeadRef && child.BaseRef != row.BaseRef)
		}
	}
	return prA.BaseRef != row.BaseRef || prB.BaseRef != row.BaseRef
}

func (s *Service) handleReconcileJobFinished(ctx context.Context, jobID int64) {
	row, err := scanPROverlap(s.db.R.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps WHERE runner_job_id = ?`, jobID))
	if err != nil {
		return
	}
	var recheckPRID int64
	defer func() {
		if recheckPRID != 0 {
			bg := withoutLineLocks(context.WithoutCancel(ctx))
			s.goBG(func() {
				if _, err := s.DetectPROverlaps(bg, recheckPRID); err != nil && readFault(err) {
					s.log.WarnContext(bg, "re-check PR overlap after head change", "pr", recheckPRID, "err", err)
				}
			})
		}
	}()
	unlock := s.overlapLocks.lock(row.ID)
	defer unlock()

	// Re-read under lock: verify it wasn't dismissed AND that jobID is still the
	// current runner_job_id (a cancelled stale job must never clobber its replacement).
	row, err = s.prOverlapByID(ctx, s.db.R, row.ID)
	if err != nil || row.Status == proverlap.StatusDismissed || row.RunnerJobID != jobID {
		return
	}

	var state, errText string
	var resultRaw sql.NullString
	if err := s.db.R.QueryRowContext(ctx, `SELECT state, coalesce(error, ''), result FROM runner_jobs WHERE id = ?`, jobID).Scan(&state, &errText, &resultRaw); err != nil {
		return
	}

	prA, prB, prErr := s.loadOverlapPRPair(ctx, s.db.R, row.LowPRID, row.HighPRID)
	if prErr != nil {
		if readFault(prErr) {
			s.log.WarnContext(ctx, "read PRs for finished PR overlap job", "overlap", row.ID, "job", jobID, "err", prErr)
		}
		return
	}

	projectID, perr := s.attachedProject(ctx, s.db.R, row.ForgeID, row.Repo)
	if perr != nil {
		if readFault(perr) {
			s.log.WarnContext(ctx, "read project for PR overlap reconciliation", "overlap", row.ID, "job", jobID, "err", perr)
		}
		return
	}
	projectOptedOut := false
	if projectID != 0 {
		proj, perr := s.projectByID(ctx, s.db.R, projectID)
		if perr != nil && !overlapPRNotFound(perr) {
			if readFault(perr) {
				s.log.WarnContext(ctx, "read project settings for PR overlap reconciliation", "overlap", row.ID, "project", projectID, "err", perr)
			}
			return
		}
		if perr == nil && proj.Settings.NoPROverlapReconcile {
			projectOptedOut = true
		}
	}

	var suppressBabysitNudge map[int64]bool
	suppressNudge := func(prIDs ...int64) {
		if suppressBabysitNudge == nil {
			suppressBabysitNudge = make(map[int64]bool, len(prIDs))
		}
		for _, id := range prIDs {
			if id != 0 {
				suppressBabysitNudge[id] = true
			}
		}
	}
	defer func() {
		if !suppressBabysitNudge[row.LowPRID] {
			s.nudgeBabysit(row.LowPRID, false)
		}
		if !suppressBabysitNudge[row.HighPRID] {
			s.nudgeBabysit(row.HighPRID, false)
		}
	}()

	// Parse the runner result BEFORE any early exit (sibling PR deleted/ended,
	// project opt-out, non-done state, invalid/deviating output, head/base
	// changes, or forge errors) so the Stage-2 post-mutation safety invariant
	// applies uniformly across every exit path (5572.1, 5572.2, 5575.1, c11163).
	var parsed struct {
		Answer     string          `json:"answer"`
		Structured json.RawMessage `json:"structured"`
		Pushed     bool            `json:"pushed"`
		Commit     string          `json:"commit"`
		Commits    []string        `json:"commits"`
		HeldAll    bool            `json:"held_all"`
		HeldPatch  string          `json:"held_patch"`
	}
	if resultRaw.Valid && resultRaw.String != "" {
		_ = json.Unmarshal([]byte(resultRaw.String), &parsed)
	}

	// Only trust parsed.Pushed — deliver() populates commits BEFORE holdProtected,
	// so held_all runs have len(commits) > 0 with pushed == false.
	pushed := parsed.Pushed
	pushedSHA := strings.TrimSpace(parsed.Commit)
	if pushedSHA == "" && pushed && len(parsed.Commits) > 0 {
		pushedSHA = parsed.Commits[len(parsed.Commits)-1]
	}
	hasHeldProtected := parsed.HeldAll || strings.TrimSpace(parsed.HeldPatch) != ""

	prByRole := func(id int64) *PullRequest {
		if id == 0 {
			return nil
		}
		if prA != nil && prA.ID == id {
			return prA
		}
		if prB != nil && prB.ID == id {
			return prB
		}
		return nil
	}
	checkedOutPR := prByRole(row.TargetPRID)

	isStage2 := row.Stage == proverlap.StageApply &&
		(row.Action == proverlap.ActionStack || row.Action == proverlap.ActionConsolidate)

	var stackParent, stackChild *PullRequest
	var consKeep, consClose *PullRequest
	var stage2Target *PullRequest
	if isStage2 {
		switch row.Action {
		case proverlap.ActionStack:
			stackParent, stackChild = prByRole(row.ParentPRID), prByRole(row.ChildPRID)
			if stackChild == nil && checkedOutPR != nil {
				stackChild = checkedOutPR
				if prA != nil && stackChild.ID == prA.ID {
					stackParent = prB
				} else {
					stackParent = prA
				}
			}
			stage2Target = stackChild
		case proverlap.ActionConsolidate:
			consKeep, consClose = prByRole(row.KeepPRID), prByRole(row.ClosePRID)
			if consKeep == nil && checkedOutPR != nil {
				consKeep = checkedOutPR
				if prA != nil && consKeep.ID == prA.ID {
					consClose = prB
				} else {
					consClose = prA
				}
			}
			stage2Target = consKeep
		}
	}

	// Stage-2 post-mutation safety predicates:
	//  - unstackedPush: Stage-2 stack job pushed merged parent commits onto a
	//    child still targeting the shared base while both PRs remain live.
	//  - consolidatePushed: Stage-2 consolidation job pushed combined commits
	//    onto keepPR while keepPR remains live; until closePR is cleanly
	//    superseded, neither PR may lose its merge hold (5572.2).
	unstackedPush := isStage2 && row.Action == proverlap.ActionStack && pushed &&
		stackParent != nil && stackChild != nil &&
		prEligibleForOverlap(stackParent) && prEligibleForOverlap(stackChild) &&
		stackChild.BaseRef != stackParent.HeadRef
	stackPushed := isStage2 && row.Action == proverlap.ActionStack && pushed &&
		stackChild != nil && prEligibleForOverlap(stackChild)
	consolidatePushed := isStage2 && row.Action == proverlap.ActionConsolidate && pushed &&
		consKeep != nil && prEligibleForOverlap(consKeep)

	parkUnstackedPush := func(note string) {
		if projectOptedOut {
			// Project opted out: never issue forge retargets/comments, but park
			// the pushed SHA in StageRetarget and escalate directly to a person
			// so the unstacked child keeps its merge hold (c11163).
			s.parkAndEscalateUnstackedOptOutLocked(ctx, row, jobID, projectID, prA, prB, stackParent, stackChild, row.Decision, pushedSHA, note)
			return
		}
		s.parkPushedStackLocked(ctx, row, jobID, prA, prB, stackParent, stackChild, row.Decision, pushed, pushedSHA, note, true)
	}
	holdIncompleteConsolidatePush := func(dec *proverlap.ReconcileDecision, note string) {
		s.holdIncompleteConsolidatePushLocked(ctx, row, jobID, projectID, projectOptedOut, prA, prB, consKeep, consClose, dec, pushedSHA, note)
	}
	// holdUnfinishedStage2Push enforces the unified post-push safety invariant
	// on every non-clean Stage-2 exit (opt-out, timeout/failure, malformed or
	// deviating output, head/base changes, forge error, or supersede failure).
	holdUnfinishedStage2Push := func(dec *proverlap.ReconcileDecision, note string) bool {
		if unstackedPush {
			parkUnstackedPush(note)
			return true
		}
		if consolidatePushed {
			holdIncompleteConsolidatePush(dec, note)
			return true
		}
		return false
	}

	// Gate 1: Protected-file changes a Stage-2 run held back (whole or partial)
	// were NOT pushed, so a person must review them before the still-open target
	// PR may merge. Check this BEFORE sibling-PR eligibility, project opt-out,
	// or any non-done/invalid exit so a partial hold is never dropped (5572.1,
	// 5567.1, 5575.1, c11163).
	if isStage2 && hasHeldProtected {
		if stage2Target != nil && !prEligibleForOverlap(stage2Target) {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "held pull request ended before reconciliation finished")
			return
		}
		if stage2Target == nil && !prEligibleForOverlap(prA) && !prEligibleForOverlap(prB) {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "one or both pull requests ended before reconciliation finished")
			return
		}
		held := row.Decision
		if state == "done" && prA != nil && prB != nil {
			if d, derr := proverlap.ParseDecision(parsed.Structured, parsed.Answer); derr == nil &&
				proverlap.ValidateDecision(d, prToSummary(prA), prToSummary(prB)) == nil &&
				stage2MatchesPlan(row, d, prA, prB) == nil {
				held = d
			}
		}
		s.holdStage2ProtectedLocked(ctx, row, jobID, projectID, projectOptedOut, prA, prB, held, pushed, pushedSHA, state)
		return
	}

	// Gate 2: One or both pull requests ended (or were deleted) before
	// reconciliation finished. If Stage-2 already pushed commits onto a
	// still-open target PR:
	//  - consolidate: keepPR stays held for human review until closePR is resolved.
	//  - stack: if the parent merged cleanly and Stage-2 succeeded with ActionStack,
	//    refresh the child from the forge and resolve cleanly; if the parent ended
	//    without merging or Stage-2 failed/returned non-stack output after pushing,
	//    hold the child in StatusNeedsPerson/StageApply for human review (5874.1).
	if !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
		if consolidatePushed {
			closeID := row.ClosePRID
			if closeID == 0 {
				if consKeep.ID == row.LowPRID {
					closeID = row.HighPRID
				} else {
					closeID = row.LowPRID
				}
			}
			holdIncompleteConsolidatePush(row.Decision,
				fmt.Sprintf("consolidated changes were pushed to #%d, but %s ended before reconciliation finished; human review needed", consKeep.Number, overlapPRRef(consClose, closeID)))
			return
		}
		if stackPushed {
			cleanStackDone := false
			if pushedStackParentMergedIntoBase(row, stackParent) && state == "done" && prA != nil && prB != nil {
				if d, derr := proverlap.ParseDecision(parsed.Structured, parsed.Answer); derr == nil &&
					d.Action == proverlap.ActionStack &&
					proverlap.ValidateDecision(d, prToSummary(prA), prToSummary(prB)) == nil &&
					stage2MatchesPlan(row, d, prA, prB) == nil {
					cleanStackDone = true
				}
			}
			if cleanStackDone {
				if !projectOptedOut {
					s.refreshFromForge(ctx, stackChild.ID)
				}
				s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved,
					fmt.Sprintf("parent #%d merged while stacked reconciliation finished on #%d", stackParent.Number, stackChild.Number))
				return
			}
			parentID := row.ParentPRID
			if parentID == 0 {
				if stackChild.ID == row.LowPRID {
					parentID = row.HighPRID
				} else {
					parentID = row.LowPRID
				}
			}
			s.holdIncompleteStackPushLocked(ctx, row, jobID, projectID, projectOptedOut, prA, prB, stackParent, stackChild, row.Decision, pushedSHA,
				fmt.Sprintf("stacked commits were pushed to #%d, but %s ended before reconciliation finished cleanly (job %s); human review needed",
					stackChild.Number, overlapPRRef(stackParent, parentID), state))
			return
		}
		s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "one or both pull requests ended before reconciliation finished")
		return
	}

	// Gate 3: Honor project opt-out before executing any new forge or DB side
	// effects — while never dropping a post-push hold on commits Stage 2 already
	// pushed (c11163).
	if projectOptedOut {
		if holdUnfinishedStage2Push(row.Decision, "PR overlap reconciliation was disabled for this project after Stage-2 commits were pushed; human review needed") {
			return
		}
		s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "PR overlap reconciliation disabled for project")
		return
	}

	// requeueStackedApplyAfterHeadChange handles head changes during an already-
	// stacked Stage-2 stack run (where child.BaseRef == parent.HeadRef): marking
	// the row resolved and triggering DetectPROverlaps would strand the pair
	// because detection skips already-stacked PRs. Instead, update the recorded
	// SHAs and re-queue Stage 2 cleanly (bounded by prReconcileApplyMaxAttempts).
	requeueStackedApplyAfterHeadChange := func(note string) bool {
		if row.Stage != proverlap.StageApply || row.Action != proverlap.ActionStack ||
			stackParent == nil || stackChild == nil || stackChild.BaseRef != stackParent.HeadRef ||
			overlapBaseNoLongerMatches(row, prA, prB) {
			return false
		}
		if row.Attempts >= maxAttemptsForStage(proverlap.StageApply) {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, note+" (apply attempts exhausted)")
			return true
		}
		// The run's own push may not have reached pull_requests yet: record the
		// pushed commit, or the re-run would read it as someone else's. A
		// finished push also resolved the conflicts detection recorded, so a
		// re-run with nothing left to merge must not fail for not pushing.
		lowSHA, highSHA := prA.HeadSHA, prB.HeadSHA
		if pushed && pushedSHA != "" && checkedOutPR != nil {
			switch checkedOutPR.ID {
			case prA.ID:
				lowSHA = pushedSHA
			case prB.ID:
				highSHA = pushedSHA
			}
		}
		var requeued bool
		nowMS := s.nowMS()
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET status = ?, stage = ?, low_head_sha = ?, high_head_sha = ?,
				    conflict_files_json = CASE WHEN ? THEN '[]' ELSE conflict_files_json END,
				    runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL,
				    stage_started_at = ?, defer_count = 0, updated_at = ?
				WHERE id = ? AND runner_job_id = ? AND status != ?`,
				proverlap.StatusApplying, proverlap.StageApply, lowSHA, highSHA,
				pushed && state == "done",
				excerpt(note, 500), nowMS, nowMS, row.ID, jobID, proverlap.StatusDismissed)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				requeued = true
			}
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "re-queue stacked Stage-2 apply after head change", "overlap", row.ID, "err", err)
			return true
		}
		if requeued {
			if pushed && checkedOutPR != nil {
				s.refreshFromForge(ctx, checkedOutPR.ID)
				if pushedSHA == "" {
					s.syncOverlapHeadSHA(ctx, row.ID, checkedOutPR.ID, checkedOutPR.HeadSHA)
				}
			}
			suppressNudge(stackChild.ID)
			bg := withoutLineLocks(context.WithoutCancel(ctx))
			s.goBG(func() {
				if derr := s.dispatchPROverlapReconcile(bg, row.ID); derr != nil && readFault(derr) {
					s.log.WarnContext(bg, "dispatch stacked Stage-2 apply retry", "overlap", row.ID, "err", derr)
				}
			})
		}
		return true
	}

	if state != "done" {
		if holdUnfinishedStage2Push(row.Decision, fmt.Sprintf("reconciliation job #%d %s after pushing commits; human review needed", jobID, state)) {
			return
		}
		if overlapBaseNoLongerMatches(row, prA, prB) {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "pull requests no longer target the expected base branch")
			return
		}
		if overlapHeadsChanged(row, prA, prB, state, false, "", nil) {
			if requeueStackedApplyAfterHeadChange("heads changed while stacked reconciliation was in flight; re-running integration") {
				return
			}
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "heads changed while reconciliation was in flight; re-checking")
			recheckPRID = prA.ID
			return
		}
		note := fmt.Sprintf("reconciliation job #%d %s", jobID, state)
		if strings.TrimSpace(errText) != "" {
			note += ": " + excerpt(errText, 300)
		}
		maxAtt := maxAttemptsForStage(row.Stage)
		if row.Attempts < maxAtt && state != "cancelled" {
			retryAt := s.now().Add(prReconcileRetryDelay)
			retryStatus := proverlap.StatusDetected
			if row.Stage == proverlap.StageApply {
				retryStatus = proverlap.StatusApplying
			}
			if err := s.write(ctx, SystemActor(), func(t *tx) error {
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
					SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = ?, updated_at = ?
					WHERE id = ? AND runner_job_id = ? AND status != ?`,
					retryStatus, note, retryAt.UnixMilli(), s.nowMS(), row.ID, jobID, proverlap.StatusDismissed)
				return err
			}); err != nil {
				s.log.WarnContext(ctx, "schedule PR overlap reconciliation retry", "overlap", row.ID, "err", err)
			}
		} else {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, note)
		}
		return
	}

	baseMismatch := overlapBaseNoLongerMatches(row, prA, prB)
	headsChanged := overlapHeadsChanged(row, prA, prB, state, pushed, pushedSHA, checkedOutPR)
	if (baseMismatch || headsChanged) && row.Stage == proverlap.StageAssess {
		if baseMismatch && prA.BaseRef != prB.BaseRef {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "pull requests no longer target the same base branch")
			return
		}
		// Assessment ran against stale commits or an old shared base: discard
		// its result and immediately re-run detection for the fresh state.
		s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "heads changed while assessment was in flight; re-checking")
		recheckPRID = prA.ID
		return
	}

	dec, err := proverlap.ParseDecision(parsed.Structured, parsed.Answer)
	if err != nil {
		if holdUnfinishedStage2Push(row.Decision, "stage-2 integration pushed commits but its output was invalid: "+err.Error()) {
			return
		}
		s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, "invalid reconciliation output: "+err.Error())
		return
	}
	sumA, sumB := prToSummary(prA), prToSummary(prB)
	if err := proverlap.ValidateDecision(dec, sumA, sumB); err != nil {
		if holdUnfinishedStage2Push(row.Decision, "stage-2 integration pushed commits but its decision was invalid: "+err.Error()) {
			return
		}
		s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, "invalid reconciliation decision: "+err.Error())
		return
	}
	// Enforce the approved Stage-1 plan on Stage-2 apply runs: Stage 2 executes
	// the approved action and PR roles and cannot switch actions (e.g. from stack
	// to consolidate) or swap target PRs. Only a clean pre-push escalation is
	// allowed to hand off to a person.
	if row.Stage == proverlap.StageApply {
		if dec.Action == proverlap.ActionEscalate && !pushed && !unstackedPush {
			// Clean pre-push escalation: allow handing off to a person below.
		} else if perr := stage2MatchesPlan(row, dec, prA, prB); perr != nil {
			if holdUnfinishedStage2Push(row.Decision, "stage-2 integration pushed commits but deviated from approved plan: "+perr.Error()) {
				return
			}
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, "stage-2 decision deviated from approved stage-1 plan: "+perr.Error())
			return
		}
	}

	// headsChanged already excuses the job's own push, so what is left is a
	// commit the run may not have seen: on the stack parent (not gated while
	// Stage 2 runs) or on the branch it pushed to. Pushing doesn't change that,
	// so a pushed run is never finalized over it (5931.1).
	if (baseMismatch || headsChanged) && row.Stage == proverlap.StageApply && !hasHeldProtected {
		if holdUnfinishedStage2Push(dec, "heads or base changed while Stage-2 reconciliation was applying after pushing commits; human review needed") {
			return
		}
		if !baseMismatch && requeueStackedApplyAfterHeadChange("heads changed while stacked reconciliation was applying; re-running integration") {
			return
		}
		if pushed && checkedOutPR != nil {
			s.refreshFromForge(ctx, checkedOutPR.ID)
		}
		if baseMismatch {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "pull requests no longer target the expected base branch")
			if prA.BaseRef == prB.BaseRef {
				recheckPRID = prA.ID
			}
			return
		}
		s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusResolved, "heads changed while reconciliation was applying; re-checking")
		recheckPRID = prA.ID
		return
	}

	f, err := s.forgeByID(ctx, prA.ForgeID)
	if err != nil {
		if holdUnfinishedStage2Push(dec, "read forge: "+err.Error()) {
			return
		}
		s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, "read forge: "+err.Error())
		return
	}

	byNumber := func(n int) *PullRequest {
		switch n {
		case prA.Number:
			return prA
		case prB.Number:
			return prB
		default:
			return nil
		}
	}

	switch dec.Action {
	case proverlap.ActionStack:
		parentPR := byNumber(dec.ParentPRNumber)
		childPR := byNumber(dec.ChildPRNumber)
		if parentPR == nil || childPR == nil || parentPR.ID == childPR.ID {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, "stack decision did not name valid PRs")
			return
		}
		if s.wouldCreateStackCycle(ctx, childPR, parentPR) {
			if unstackedPush {
				// The retarget retry sees the cycle and hands the row to a person.
				parkUnstackedPush(fmt.Sprintf("refused stacking #%d onto #%d: would create a stack cycle", childPR.Number, parentPR.Number))
				return
			}
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed,
				fmt.Sprintf("refused stacking #%d onto #%d: would create a stack cycle", childPR.Number, parentPR.Number))
			return
		}

		// Stage 1 is read-only assessment: before transitioning to StageApply,
		// guard against automatically stacking an armed CI-green child behind
		// an unarmed, needs_person, resting, or stalled parent. Downgrade
		// cleanly to StatusResolved (kept separate) instead of retrying into
		// needs_person escalation (WP-ADR179).
		if row.Stage == proverlap.StageAssess {
			// Re-read both PRs fresh so a ci-urgent label added after the
			// initial Stage-1 job load is immediately seen before retargeting
			// (c12793, WP-2906).
			if freshParent, perr := s.prByID(ctx, s.db.R, parentPR.ID); perr == nil {
				parentPR = freshParent
			}
			if freshChild, cerr := s.prByID(ctx, s.db.R, childPR.ID); cerr == nil {
				childPR = freshChild
			}
			if why := s.prBlockedForAutoParent(ctx, parentPR, childPR); why != "" {
				if _, derr := s.downgradeBlockedStackLocked(ctx, f, projectID, row, overlapSnapshot{id: row.ID}, jobID, prA, prB, parentPR, childPR, dec, why); derr != nil {
					s.log.WarnContext(ctx, "downgrade blocked overlap stack", "overlap", row.ID, "stage", row.Stage, "err", derr)
				}
				return
			}
			note := fmt.Sprintf("retargeted #%d onto %s (#%d); dispatching branch integration on #%d", childPR.Number, parentPR.HeadRef, parentPR.Number, childPR.Number)
			if !s.transitionOverlapToApply(ctx, row.ID, jobID, projectID, dec, parentPR.ID, childPR.ID, 0, 0, childPR.ID, nil, note) {
				return
			}
			applySnap := overlapSnapshot{
				id: row.ID, status: proverlap.StatusApplying, stage: proverlap.StageApply,
				baseRef: row.BaseRef, lowHeadSHA: row.LowHeadSHA, highHeadSHA: row.HighHeadSHA,
			}
			why, err := s.retargetPRUnlessBlocked(ctx, f, projectID, parentPR, childPR, dec.Summary)
			if why != "" {
				if _, derr := s.downgradeBlockedStackLocked(ctx, f, projectID, row, applySnap, 0, prA, prB, parentPR, childPR, dec, why); derr != nil {
					s.log.WarnContext(ctx, "downgrade blocked overlap stack", "overlap", row.ID, "stage", proverlap.StageApply, "err", derr)
				}
				return
			}
			if err != nil {
				if row.Attempts < prReconcileApplyMaxAttempts {
					retryAt := s.now().Add(prReconcileRetryDelay)
					if derr := s.deferOverlapRetryCAS(ctx, applySnap, retryAt,
						fmt.Sprintf("retargeting #%d base to %s failed (will retry before Stage 2): %v", childPR.Number, parentPR.HeadRef, err), false); derr != nil {
						s.log.WarnContext(ctx, "defer PR overlap retry after stage-1 retarget error", "overlap", row.ID, "err", derr)
					}
					return
				}
				if merr := s.markOverlapResolvedCAS(ctx, applySnap, proverlap.StatusFailed,
					fmt.Sprintf("retargeting #%d base to %s failed: %v", childPR.Number, parentPR.HeadRef, err)); merr != nil {
					s.log.WarnContext(ctx, "fail PR overlap after stage-1 retarget error", "overlap", row.ID, "err", merr)
				}
				return
			}
			suppressNudge(childPR.ID)
			s.goBG(func() {
				if derr := s.dispatchPROverlapReconcile(ctx, row.ID); derr != nil {
					s.log.WarnContext(ctx, "dispatch stage-2 stack integration", "overlap", row.ID, "err", derr)
				}
			})
			return
		}

		// Stage 2 finished on childPR: validate push/conflict outcome first.
		// (Protected-file holds were handled before this switch: holdStage2ProtectedLocked.)
		checkedOutChild := checkedOutPR != nil && checkedOutPR.ID == childPR.ID
		if !pushed && len(row.ConflictFiles) > 0 {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed,
				fmt.Sprintf("stacked #%d onto #%d, but stage-2 integration did not push conflict resolution commits", childPR.Number, parentPR.Number))
			return
		}
		if !pushed && !dec.ConflictsResolved {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed,
				fmt.Sprintf("stacked #%d onto #%d, but stage-2 integration did not push or confirm conflicts resolved", childPR.Number, parentPR.Number))
			return
		}

		if owns, oerr := s.stillOwnsReconcileJob(ctx, row.ID, jobID); oerr != nil || !owns {
			if oerr != nil {
				s.log.WarnContext(ctx, "check PR overlap ownership before forge action", "overlap", row.ID, "job", jobID, "err", oerr)
			}
			return
		}
		// If Stage 2 pushed nothing (zero-conflict ConflictsResolved) and child
		// became ci-urgent in the meantime, revert its base (if retargeted) and
		// downgrade cleanly rather than finalizing a stack behind a non-urgent
		// parent (WP-2906).
		var why string
		var err error
		if pushed {
			err = s.retargetPRForReconcile(ctx, f, projectID, parentPR, childPR, dec.Summary)
		} else {
			why, err = s.retargetPRUnlessBlocked(ctx, f, projectID, parentPR, childPR, dec.Summary)
			if why != "" {
				if _, derr := s.downgradeBlockedStackLocked(ctx, f, projectID, row, overlapSnapshot{id: row.ID}, jobID, prA, prB, parentPR, childPR, dec, why); derr != nil {
					s.log.WarnContext(ctx, "downgrade blocked overlap stack", "overlap", row.ID, "stage", row.Stage, "err", derr)
				}
				return
			}
		}
		if err != nil {
			// Stage-2 push already succeeded: park in StageRetarget with pushedSHA
			// recorded so (1) the push webhook does not reset to Stage 1, (2) auto-merge
			// stays held, and (3) retry only re-invokes EditPRBase without another agent job.
			// Out of attempts (Stage-1 attempts carry over), the parked row is escalated
			// at once: parking first is what records the pushed commit and StageRetarget
			// on it, so the push webhook cannot reset the escalation either.
			exhausted := row.Attempts >= maxAttemptsForStage(proverlap.StageRetarget)
			note := fmt.Sprintf("retargeting #%d base to %s failed after push (will retry retarget only): %v", childPR.Number, parentPR.HeadRef, err)
			if exhausted {
				note = fmt.Sprintf("retargeting #%d base to %s failed: %v", childPR.Number, parentPR.HeadRef, err)
			}
			s.parkPushedStackLocked(ctx, row, jobID, prA, prB, parentPR, childPR, dec, pushed, pushedSHA, note, exhausted)
			return
		}

		outcomeNote := fmt.Sprintf("stacked #%d onto #%d (retargeted base to %s)", childPR.Number, parentPR.Number, parentPR.HeadRef)
		if pushed && checkedOutChild {
			outcomeNote += " and pushed reconciled commits"
		}
		if s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, prA, prB, dec, proverlap.StatusReconciled, parentPR.ID, childPR.ID, 0, 0, 0, childPR.ID, pushedSHA, outcomeNote, true) && pushed {
			s.refreshFromForge(ctx, childPR.ID)
			if pushedSHA == "" {
				s.syncOverlapHeadSHA(ctx, row.ID, childPR.ID, childPR.HeadSHA)
			}
		}

	case proverlap.ActionConsolidate:
		keepPR := byNumber(dec.KeepPRNumber)
		closePR := byNumber(dec.ClosePRNumber)
		if keepPR == nil || closePR == nil || keepPR.ID == closePR.ID {
			s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, "consolidate decision did not name valid PRs")
			return
		}
		// Stage 1 guard: do not consolidate a ci-urgent PR into a non-urgent PR
		// (closing the urgent PR into the normal lane) unless an explicit
		// prerequisite requires it (WP-2906). Checked before prepareAgentSupersede
		// so we downgrade cleanly to keep_separate instead of paging a human.
		if row.Stage == proverlap.StageAssess {
			if why := s.urgentConsolidateBlocked(ctx, keepPR, closePR); why != "" {
				s.downgradeBlockedConsolidateLocked(ctx, projectID, row, overlapSnapshot{id: row.ID}, jobID, prA, prB, keepPR, closePR, dec, why)
				return
			}
		}
		// Stage 2 finished on keepPR: NEVER close closePR (or escalate as a
		// post-push consolidation hold) unless keepPR pushed cleanly!
		if row.Stage == proverlap.StageApply {
			checkedOutKeep := checkedOutPR != nil && checkedOutPR.ID == keepPR.ID
			if !pushed || !checkedOutKeep {
				s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed,
					fmt.Sprintf("consolidation did not push combined changes to #%d; #%d was left open", keepPR.Number, closePR.Number))
				return
			}
		}
		// Safety invariant: check agentSupersedeRule BEFORE pushing anything
		// (in Stage 1) or before superseding (in Stage 2 after push).
		// Automated consolidation never closes a person-authored PR; escalate cleanly.
		if _, _, rule, rerr := s.prepareAgentSupersede(ctx, closePR); rerr != nil || rule.allows(closePR, []*PullRequest{keepPR}) != nil {
			if owns, oerr := s.stillOwnsReconcileJob(ctx, row.ID, jobID); oerr != nil || !owns {
				if oerr != nil {
					s.log.WarnContext(ctx, "check PR overlap ownership before forge action", "overlap", row.ID, "job", jobID, "err", oerr)
				}
				return
			}
			reason := fmt.Sprintf("consolidation recommended keeping #%d and closing #%d, but #%d requires a person's approval to supersede", keepPR.Number, closePR.Number, closePR.Number)
			dec.NeedsHumanReason = cmp(dec.NeedsHumanReason, reason)
			reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, dec, false)
			pushedPRID := int64(0)
			pushCommit := ""
			if row.Stage == proverlap.StageApply && pushed {
				pushedPRID = keepPR.ID
				pushCommit = pushedSHA
			}
			if s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, prA, prB, dec, proverlap.StatusNeedsPerson, 0, 0, keepPR.ID, closePR.ID, reqID, pushedPRID, pushCommit, reason, true) && pushedPRID != 0 {
				s.refreshFromForge(ctx, keepPR.ID)
				if pushedSHA == "" {
					s.syncOverlapHeadSHA(ctx, row.ID, keepPR.ID, keepPR.HeadSHA)
				}
			}
			return
		}

		// Stage 1 is read-only: transition to Stage 2 on keepPR first.
		if row.Stage == proverlap.StageAssess {
			note := fmt.Sprintf("dispatching consolidation onto #%d (%s) before superseding #%d", keepPR.Number, keepPR.HeadRef, closePR.Number)
			if s.transitionOverlapToApply(ctx, row.ID, jobID, projectID, dec, 0, 0, keepPR.ID, closePR.ID, keepPR.ID, nil, note) {
				suppressNudge(keepPR.ID, closePR.ID)
				s.goBG(func() {
					if derr := s.dispatchPROverlapReconcile(ctx, row.ID); derr != nil {
						s.log.WarnContext(ctx, "dispatch stage-2 consolidation", "overlap", row.ID, "err", derr)
					}
				})
			}
			return
		}

		if owns, oerr := s.stillOwnsReconcileJob(ctx, row.ID, jobID); oerr != nil || !owns {
			if oerr != nil {
				s.log.WarnContext(ctx, "check PR overlap ownership before forge action", "overlap", row.ID, "job", jobID, "err", oerr)
			}
			return
		}
		// Check the urgency guard BEFORE SupersedePullRequest and BEFORE
		// copyPRIssueLinks so copying multi-issue links onto keepPR cannot
		// synthesize a cross-PR prerequisite or pollute external_links (7456.1).
		// SupersedePullRequest also re-checks urgency atomically inside its
		// write transaction for waypoint/pr-reconcile (7456.4).
		urgentWhy := s.urgentConsolidateBlocked(ctx, keepPR, closePR)
		var serr error
		if urgentWhy == "" {
			supNote := fmt.Sprintf("Consolidated into #%d during proactive goal-aware PR overlap reconciliation.", keepPR.Number)
			_, serr = s.SupersedePullRequest(ctx, reconcileAgentActor(), closePR.ID, SupersedePRInput{
				By:   []SupersedeTarget{{Repo: keepPR.Repo, Number: keepPR.Number}},
				Note: excerpt(supNote, 500),
			})
			var urgentErr *urgentConsolidateBlockedError
			if errors.As(serr, &urgentErr) {
				urgentWhy = urgentErr.why
				serr = nil
			}
		}
		if urgentWhy != "" {
			// Already pushed, so a person decides rather than a downgrade.
			holdIncompleteConsolidatePush(dec,
				fmt.Sprintf("consolidated changes pushed to #%d, but ci-urgent #%d was left open: %s", keepPR.Number, closePR.Number, urgentWhy))
			return
		}
		if serr != nil {
			// keepPR already carries closePR's pushed commits on the shared base
			// while closePR remains open: escalate to needs_person so both PRs
			// keep their merge holds rather than failing open (5572.2).
			holdIncompleteConsolidatePush(dec,
				fmt.Sprintf("consolidated changes pushed to #%d, but superseding #%d failed: %v", keepPR.Number, closePR.Number, serr))
			return
		}
		s.copyPRIssueLinks(ctx, closePR, keepPR)
		outcomeNote := fmt.Sprintf("consolidated #%d into #%d and superseded #%d", closePR.Number, keepPR.Number, closePR.Number)
		if s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, prA, prB, dec, proverlap.StatusReconciled, 0, 0, keepPR.ID, closePR.ID, 0, keepPR.ID, pushedSHA, outcomeNote, true) {
			s.refreshFromForge(ctx, keepPR.ID)
			if pushedSHA == "" {
				s.syncOverlapHeadSHA(ctx, row.ID, keepPR.ID, keepPR.HeadSHA)
			}
		}

	case proverlap.ActionKeepSeparate:
		var parentID, childID int64
		outcomeNote := "kept pull requests separate"
		if dec.ParentPRNumber > 0 && dec.ChildPRNumber > 0 {
			if p := byNumber(dec.ParentPRNumber); p != nil {
				parentID = p.ID
			}
			if c := byNumber(dec.ChildPRNumber); c != nil {
				childID = c.ID
			}
			if parentID != 0 && childID != 0 {
				applied, skipReason, merr := s.setReconcileMergeAfter(ctx, projectID, childID, parentID)
				if merr != nil {
					note := fmt.Sprintf("recording merge-after ordering #%d after #%d failed: %v", dec.ChildPRNumber, dec.ParentPRNumber, merr)
					if row.Attempts < maxAttemptsForStage(row.Stage) {
						retryAt := s.now().Add(prReconcileRetryDelay)
						if err := s.write(ctx, SystemActor(), func(t *tx) error {
							_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
								SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = ?, updated_at = ?
								WHERE id = ? AND runner_job_id = ? AND status != ?`,
								proverlap.StatusDetected, excerpt(note, 500), retryAt.UnixMilli(), s.nowMS(), row.ID, jobID, proverlap.StatusDismissed)
							return err
						}); err != nil {
							s.log.WarnContext(ctx, "schedule retry after merge-after error", "overlap", row.ID, "err", err)
						}
					} else {
						s.markOverlapResolvedForJob(ctx, row.ID, jobID, proverlap.StatusFailed, note)
					}
					return
				}
				if applied {
					outcomeNote = fmt.Sprintf("kept pull requests separate (ordered #%d to merge after #%d)", dec.ChildPRNumber, dec.ParentPRNumber)
				} else {
					parentID, childID = 0, 0
					outcomeNote = fmt.Sprintf("kept pull requests separate (skipped ordering #%d after #%d: %s)", dec.ChildPRNumber, dec.ParentPRNumber, cmp(skipReason, "opposite merge wait already exists"))
				}
			}
		}
		s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, prA, prB, dec, proverlap.StatusResolved, parentID, childID, 0, 0, 0, 0, "", outcomeNote, false)

	case proverlap.ActionEscalate:
		if owns, oerr := s.stillOwnsReconcileJob(ctx, row.ID, jobID); oerr != nil || !owns {
			if oerr != nil {
				s.log.WarnContext(ctx, "check PR overlap ownership before forge action", "overlap", row.ID, "job", jobID, "err", oerr)
			}
			return
		}
		reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, dec, false)
		outcomeNote := cmp(dec.NeedsHumanReason, dec.Summary)
		var parentID, childID, keepID, closeID int64
		if row.Stage == proverlap.StageApply {
			// Preserve the Stage-1 stack/consolidate roles on Stage-2 escalation
			// so mergeOverlapHold and reconcileStaleOverlapRow keep holding both
			// PRs even when childPR is already retargeted onto parentPR.
			parentID, childID = row.ParentPRID, row.ChildPRID
			keepID, closeID = row.KeepPRID, row.ClosePRID
		}
		s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, prA, prB, dec, proverlap.StatusNeedsPerson, parentID, childID, keepID, closeID, reqID, 0, "", outcomeNote, true)
	}
}

func (s *Service) transitionOverlapToApply(ctx context.Context, overlapID, jobID, projectID int64, dec *proverlap.ReconcileDecision, parentID, childID, keepID, closeID, targetID int64, retryAt *time.Time, note string) bool {
	now := s.nowMS()
	var nextRetry any
	if retryAt != nil {
		nextRetry = retryAt.UnixMilli()
	}
	var updated bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?,
			    parent_pr_id = ?, child_pr_id = ?, keep_pr_id = ?, close_pr_id = ?,
			    target_pr_id = ?, runner_job_id = NULL, decision_json = ?,
			    outcome_note = ?, next_retry_at = ?, stage_started_at = ?, defer_count = 0, updated_at = ?
			WHERE id = ? AND runner_job_id = ? AND status != ?`,
			proverlap.StatusApplying, proverlap.StageApply, dec.Action,
			nullID(parentID), nullID(childID), nullID(keepID), nullID(closeID),
			nullID(targetID), proverlap.RawDecision(dec),
			excerpt(note, 500), nextRetry, now, now,
			overlapID, jobID, proverlap.StatusDismissed)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
			t.emit(&Event{Kind: EvPRReconciled, ProjectID: projectID, New: proverlap.StatusApplying,
				Data: map[string]any{"overlap_id": overlapID, "action": dec.Action}})
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "transition PR overlap to apply", "overlap", overlapID, "err", err)
		return false
	}
	return updated
}

// holdStage2ProtectedLocked hands a Stage-2 run that held protected-file changes
// back (held_all or a held_patch) to a person, and keeps the merge hold for it.
// It never retries, fails, or resolves the row: the held changes are not on the
// branch, so the pair is unsafe to merge however the run itself ended (state),
// whatever it answered, whether the sibling PR ended, or whether the project
// later opted out. The row's approved action and roles drive this, not the
// run's answer, so an invalid or deviating answer cannot drop the hold.
//
//   - stack, parent already ended or child already on parent's head: needs_person
//     directly in StageApply (never trying to retarget onto an ended parent).
//   - stack, child pushed while still on shared base with live parent: retarget
//     it (unless opted out), or park it in StageHeldRetarget (never StageRetarget,
//     whose retry would reconcile the row and release the hold) and escalate.
//   - consolidate: needs_person in StageApply with keepPR held unconditionally.
//
// The caller holds the overlap lock.
func (s *Service) holdStage2ProtectedLocked(ctx context.Context, row *prOverlapRow, jobID, projectID int64, projectOptedOut bool, prA, prB *PullRequest, dec *proverlap.ReconcileDecision, pushed bool, pushedSHA, state string) {
	if owns, oerr := s.stillOwnsReconcileJob(ctx, row.ID, jobID); oerr != nil || !owns {
		if oerr != nil {
			s.log.WarnContext(ctx, "check PR overlap ownership before forge action", "overlap", row.ID, "job", jobID, "err", oerr)
		}
		return
	}
	var d proverlap.ReconcileDecision
	if dec != nil {
		d = *dec
	}
	d.Action = row.Action
	dispA := overlapDisplayPR(prA, row.LowPRID, row.ForgeID, row.Repo)
	dispB := overlapDisplayPR(prB, row.HighPRID, row.ForgeID, row.Repo)
	var f *Forge
	var ferr error
	if !projectOptedOut {
		f, ferr = s.forgeByID(ctx, row.ForgeID)
		if ferr != nil {
			s.log.WarnContext(ctx, "read forge for held protected-file hold", "overlap", row.ID, "err", ferr)
			f = nil
		}
	}
	byNumber := func(n int) *PullRequest {
		if n <= 0 {
			return nil
		}
		if prA != nil && prA.Number == n {
			return prA
		}
		if prB != nil && prB.Number == n {
			return prB
		}
		return nil
	}
	byID := func(id int64) *PullRequest {
		if id == 0 {
			return nil
		}
		if prA != nil && prA.ID == id {
			return prA
		}
		if prB != nil && prB.ID == id {
			return prB
		}
		return nil
	}
	suffix := ""
	if state != "done" {
		suffix = fmt.Sprintf(" (job #%d %s)", jobID, state)
	}

	if row.Action == proverlap.ActionConsolidate {
		keepPR, closePR := byID(row.KeepPRID), byID(row.ClosePRID)
		if keepPR == nil {
			keepPR = byNumber(d.KeepPRNumber)
		}
		if keepPR == nil {
			keepPR = byID(row.TargetPRID)
		}
		if closePR == nil {
			closePR = byNumber(d.ClosePRNumber)
		}
		keepID, closeID := row.KeepPRID, row.ClosePRID
		if keepPR != nil {
			keepID = keepPR.ID
		}
		if closePR != nil {
			closeID = closePR.ID
		}
		reason := "consolidation held protected-file changes back; the pull requests were left open for human review" + suffix
		if keepPR != nil {
			reason = fmt.Sprintf("consolidation onto #%d held protected-file changes back; %s was left open for human review%s", keepPR.Number, overlapPRRef(closePR, closeID), suffix)
		}
		d.NeedsHumanReason = cmp(d.NeedsHumanReason, reason)
		reqID := s.askAboutPROverlap(ctx, projectID, dispA, dispB, &d, false)
		if s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, dispA, dispB, &d, proverlap.StatusNeedsPerson, 0, 0, keepID, closeID, reqID, keepID, pushedSHA, reason, f != nil) && pushed && keepPR != nil && !projectOptedOut {
			s.refreshFromForge(ctx, keepID)
			if pushedSHA == "" {
				s.syncOverlapHeadSHA(ctx, row.ID, keepID, keepPR.HeadSHA)
			}
		}
		return
	}

	parentPR, childPR := overlapStackPair(row, prA, prB)
	if childPR == nil {
		childPR = byID(row.ChildPRID)
	}
	if parentPR == nil {
		parentPR = byID(row.ParentPRID)
	}
	if parentPR == nil && childPR == nil {
		parentPR, childPR = byNumber(d.ParentPRNumber), byNumber(d.ChildPRNumber)
	}
	if childPR == nil {
		if child := byID(row.TargetPRID); child != nil {
			childPR = child
			if prA != nil && child.ID == prA.ID {
				parentPR = prB
			} else {
				parentPR = prA
			}
		}
	}
	if childPR == nil || (parentPR != nil && parentPR.ID == childPR.ID) {
		reason := "stage-2 integration held protected-file changes back; human review needed" + suffix
		d.NeedsHumanReason = cmp(d.NeedsHumanReason, reason)
		reqID := s.askAboutPROverlap(ctx, projectID, dispA, dispB, &d, false)
		s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, dispA, dispB, &d, proverlap.StatusNeedsPerson, 0, 0, 0, 0, reqID, 0, "", reason, f != nil)
		return
	}
	parentID := row.ParentPRID
	if parentPR != nil {
		parentID = parentPR.ID
	}
	// Only attempt base retargeting when parentPR is still open/eligible; if
	// parentPR already merged, closed, or was deleted, hold the still-open
	// childPR directly in StageApply without attempting a doomed retarget onto
	// an ended parent (5572.1, 5575.1).
	if pushed && prEligibleForOverlap(parentPR) && childPR.BaseRef != parentPR.HeadRef {
		var rerr error
		switch {
		case projectOptedOut:
			rerr = errors.New("PR overlap reconciliation disabled for project")
		case f == nil:
			rerr = ferr
		case s.wouldCreateStackCycle(ctx, childPR, parentPR):
			rerr = fmt.Errorf("would create a stack cycle")
		default:
			rerr = s.retargetPRForReconcile(ctx, f, projectID, parentPR, childPR, d.Summary)
		}
		if rerr != nil {
			note := fmt.Sprintf("stacked #%d onto #%d with held protected-file changes, and retargeting base to %s failed: %v%s",
				childPR.Number, parentPR.Number, parentPR.HeadRef, rerr, suffix)
			if s.parkOverlapRetargetStage(ctx, row.ID, jobID, proverlap.StageHeldRetarget, dispA, dispB, &d, parentPR.ID, childPR.ID, pushedSHA, s.now().Add(prReconcileRetryDelay), note) {
				if !projectOptedOut {
					s.refreshFromForge(ctx, childPR.ID)
					if pushedSHA == "" {
						s.syncOverlapHeadSHA(ctx, row.ID, childPR.ID, childPR.HeadSHA)
					}
				}
				if fresh, ferr := s.prOverlapByID(ctx, s.db.R, row.ID); ferr == nil && overlapHoldsPushedStack(fresh) {
					s.escalatePushedStack(ctx, f, projectID, snapshotOf(fresh), dispA, dispB, parentPR.ID, childPR.ID, &d, note)
				}
			}
			return
		}
	}
	reason := fmt.Sprintf("stacked #%d onto %s, but protected-file changes were held and not pushed; human review needed%s", childPR.Number, overlapPRRef(parentPR, parentID), suffix)
	d.NeedsHumanReason = cmp(d.NeedsHumanReason, reason)
	reqID := s.askAboutPROverlap(ctx, projectID, dispA, dispB, &d, false)
	if s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, dispA, dispB, &d, proverlap.StatusNeedsPerson, parentID, childPR.ID, 0, 0, reqID, childPR.ID, pushedSHA, reason, f != nil) && pushed && !projectOptedOut {
		s.refreshFromForge(ctx, childPR.ID)
		if pushedSHA == "" {
			s.syncOverlapHeadSHA(ctx, row.ID, childPR.ID, childPR.HeadSHA)
		}
	}
}

// holdIncompleteStackPushLocked hands a Stage-2 stack run that already pushed
// commits onto childPR (when parentPR ended without merging or Stage-2 exited
// uncleanly after pushing) to a person in StatusNeedsPerson/StageApply.
// Recording pushedSHA prevents subsequent webhooks from resetting the row, and
// StageApply/StatusNeedsPerson keeps childPR merge-held unconditionally while
// open until a person reviews and clears the hold (5874.1).
// The caller holds the overlap lock.
func (s *Service) holdIncompleteStackPushLocked(ctx context.Context, row *prOverlapRow, jobID, projectID int64, projectOptedOut bool, prA, prB, parentPR, childPR *PullRequest, dec *proverlap.ReconcileDecision, pushedSHA, note string) {
	if owns, oerr := s.stillOwnsReconcileJob(ctx, row.ID, jobID); oerr != nil || !owns {
		if oerr != nil {
			s.log.WarnContext(ctx, "check PR overlap ownership before holding stack push", "overlap", row.ID, "job", jobID, "err", oerr)
		}
		return
	}
	dispA := overlapDisplayPR(prA, row.LowPRID, row.ForgeID, row.Repo)
	dispB := overlapDisplayPR(prB, row.HighPRID, row.ForgeID, row.Repo)
	var d proverlap.ReconcileDecision
	if dec != nil {
		d = *dec
	} else if row.Decision != nil {
		d = *row.Decision
	}
	d.Action = proverlap.ActionStack
	if parentPR != nil {
		d.ParentPRNumber = parentPR.Number
	}
	if childPR != nil {
		d.ChildPRNumber = childPR.Number
	}
	d.Summary = cmp(d.Summary, fmt.Sprintf("Stack %s onto %s", overlapPRRef(childPR, row.ChildPRID), overlapPRRef(parentPR, row.ParentPRID)))
	d.NeedsHumanReason = cmp(note, d.NeedsHumanReason)

	var f *Forge
	if !projectOptedOut {
		if fg, ferr := s.forgeByID(ctx, row.ForgeID); ferr == nil {
			f = fg
		}
	}
	parentID, childID := row.ParentPRID, row.ChildPRID
	if parentPR != nil {
		parentID = parentPR.ID
	}
	if childPR != nil {
		childID = childPR.ID
	}
	reqID := s.askAboutPROverlap(ctx, projectID, dispA, dispB, &d, false)
	if s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, dispA, dispB, &d, proverlap.StatusNeedsPerson, parentID, childID, 0, 0, reqID, childID, pushedSHA, note, f != nil) && childPR != nil && !projectOptedOut {
		s.refreshFromForge(ctx, childID)
		if pushedSHA == "" {
			s.syncOverlapHeadSHA(ctx, row.ID, childID, childPR.HeadSHA)
		}
	}
}

// holdIncompleteConsolidatePushLocked hands a Stage-2 consolidation run that
// already pushed commits onto keepPR (without cleanly superseding closePR) to
// a person in StatusNeedsPerson/StageApply. Recording pushedSHA prevents
// subsequent webhooks from resetting the row, and StageApply/StatusNeedsPerson
// keeps both keepPR (unconditionally while open) and closePR (while open on the
// same base) merge-held until a person reviews and clears the hold (5572.2).
// The caller holds the overlap lock.
func (s *Service) holdIncompleteConsolidatePushLocked(ctx context.Context, row *prOverlapRow, jobID, projectID int64, projectOptedOut bool, prA, prB, keepPR, closePR *PullRequest, dec *proverlap.ReconcileDecision, pushedSHA, note string) {
	if owns, oerr := s.stillOwnsReconcileJob(ctx, row.ID, jobID); oerr != nil || !owns {
		if oerr != nil {
			s.log.WarnContext(ctx, "check PR overlap ownership before holding consolidate push", "overlap", row.ID, "job", jobID, "err", oerr)
		}
		return
	}
	dispA := overlapDisplayPR(prA, row.LowPRID, row.ForgeID, row.Repo)
	dispB := overlapDisplayPR(prB, row.HighPRID, row.ForgeID, row.Repo)
	var d proverlap.ReconcileDecision
	if dec != nil {
		d = *dec
	} else if row.Decision != nil {
		d = *row.Decision
	}
	d.Action = proverlap.ActionConsolidate
	if keepPR != nil {
		d.KeepPRNumber = keepPR.Number
	}
	if closePR != nil {
		d.ClosePRNumber = closePR.Number
	}
	d.Summary = cmp(d.Summary, fmt.Sprintf("Consolidate %s and %s", overlapPRRef(prA, row.LowPRID), overlapPRRef(prB, row.HighPRID)))
	d.NeedsHumanReason = cmp(note, d.NeedsHumanReason)

	var f *Forge
	if !projectOptedOut {
		if fg, ferr := s.forgeByID(ctx, row.ForgeID); ferr == nil {
			f = fg
		}
	}
	keepID, closeID := row.KeepPRID, row.ClosePRID
	if keepPR != nil {
		keepID = keepPR.ID
	}
	if closePR != nil {
		closeID = closePR.ID
	}
	reqID := s.askAboutPROverlap(ctx, projectID, dispA, dispB, &d, false)
	if s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, dispA, dispB, &d, proverlap.StatusNeedsPerson, 0, 0, keepID, closeID, reqID, keepID, pushedSHA, note, f != nil) && keepPR != nil && !projectOptedOut {
		s.refreshFromForge(ctx, keepID)
		if pushedSHA == "" {
			s.syncOverlapHeadSHA(ctx, row.ID, keepID, keepPR.HeadSHA)
		}
	}
}

// parkAndEscalateUnstackedOptOutLocked parks an unstacked Stage-2 stack push in
// StageRetarget with pushedSHA recorded and escalates immediately to a person
// without making any forge calls, honoring NoPROverlapReconcile while keeping
// the child PR merge-held (c11163). The caller holds the overlap lock.
func (s *Service) parkAndEscalateUnstackedOptOutLocked(ctx context.Context, row *prOverlapRow, jobID, projectID int64, prA, prB, parentPR, childPR *PullRequest, dec *proverlap.ReconcileDecision, pushedSHA, note string) {
	if dec == nil {
		dec = &proverlap.ReconcileDecision{
			Action:         proverlap.ActionStack,
			ParentPRNumber: parentPR.Number,
			ChildPRNumber:  childPR.Number,
			Summary:        fmt.Sprintf("Stack #%d onto #%d", childPR.Number, parentPR.Number),
		}
	}
	if !s.parkOverlapRetarget(ctx, row.ID, jobID, prA, prB, dec, parentPR.ID, childPR.ID, pushedSHA, s.now().Add(prReconcileRetryDelay), note) {
		return
	}
	if fresh, err := s.prOverlapByID(ctx, s.db.R, row.ID); err == nil && overlapHoldsPushedStack(fresh) {
		s.escalatePushedStack(ctx, nil, projectID, snapshotOf(fresh), prA, prB, parentPR.ID, childPR.ID, dec, note)
	}
}

// parkOverlapRetarget parks an overlap whose Stage-2 push already succeeded in
// StatusApplying / StageRetarget, persisting pushedSHA onto the row's head SHAs
// so the incoming forge push webhook matches sameHeads and does not reset to Stage 1.
func (s *Service) parkOverlapRetarget(ctx context.Context, overlapID, jobID int64, prA, prB *PullRequest, dec *proverlap.ReconcileDecision, parentID, childID int64, pushedSHA string, retryAt time.Time, note string) bool {
	return s.parkOverlapRetargetStage(ctx, overlapID, jobID, proverlap.StageRetarget, prA, prB, dec, parentID, childID, pushedSHA, retryAt, note)
}

func (s *Service) parkOverlapRetargetStage(ctx context.Context, overlapID, jobID int64, stage string, prA, prB *PullRequest, dec *proverlap.ReconcileDecision, parentID, childID int64, pushedSHA string, retryAt time.Time, note string) bool {
	now := s.nowMS()
	lowSHA, highSHA := prA.HeadSHA, prB.HeadSHA
	if pushedSHA != "" {
		switch childID {
		case prA.ID:
			lowSHA = pushedSHA
		case prB.ID:
			highSHA = pushedSHA
		}
	}
	var updated bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?,
			    low_head_sha = ?, high_head_sha = ?,
			    parent_pr_id = ?, child_pr_id = ?, target_pr_id = ?,
			    runner_job_id = NULL, decision_json = ?,
			    outcome_note = ?, next_retry_at = ?, updated_at = ?
			WHERE id = ? AND runner_job_id = ? AND status != ?`,
			proverlap.StatusApplying, stage, proverlap.ActionStack,
			lowSHA, highSHA,
			nullID(parentID), nullID(childID), nullID(childID),
			proverlap.RawDecision(dec),
			excerpt(note, 500), retryAt.UnixMilli(), now,
			overlapID, jobID, proverlap.StatusDismissed)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "park PR overlap for retarget retry", "overlap", overlapID, "err", err)
		return false
	}
	return updated
}

// finalizeReconciliationCAS commits a final overlap outcome using CAS:
//   - when jobID != 0: guards WHERE id = ? AND runner_job_id = ? AND status != 'dismissed'
//   - when jobID == 0: guards on the snapshot (overlapSnapshot.guard)
//
// With a job, the row's head SHAs are set to the pull requests' current heads
// (pushedSHA for the one the job pushed to). Without one the row keeps the SHAs
// it has: nothing was pushed by this step, and pull_requests may still hold a
// pre-push head (a failed forge refresh, a late webhook) that would make the
// push's own webhook look like new commits.
func (s *Service) finalizeReconciliationCAS(ctx context.Context, f *Forge, projectID int64, snap overlapSnapshot, jobID int64, prA, prB *PullRequest, dec *proverlap.ReconcileDecision, status string, parentID, childID, keepID, closeID, reqID, pushedPRID int64, pushedSHA, outcomeNote string, commentOnForge bool) bool {
	now := s.nowMS()
	lowSHA, highSHA := prA.HeadSHA, prB.HeadSHA
	if pushedSHA != "" {
		switch pushedPRID {
		case prA.ID:
			lowSHA = pushedSHA
		case prB.ID:
			highSHA = pushedSHA
		}
	}
	var committed bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		var res sql.Result
		var err error
		if jobID != 0 {
			res, err = t.ExecContext(ctx, `UPDATE pr_overlaps
				SET status = ?, action = ?, runner_job_id = NULL,
				    low_head_sha = ?, high_head_sha = ?,
				    parent_pr_id = ?, child_pr_id = ?, keep_pr_id = ?, close_pr_id = ?,
				    decision_json = ?, outcome_note = ?, request_id = ?,
				    next_retry_at = NULL, updated_at = ?, resolved_at = ?
				WHERE id = ? AND runner_job_id = ? AND status != ?`,
				status, dec.Action, lowSHA, highSHA,
				nullID(parentID), nullID(childID), nullID(keepID), nullID(closeID),
				proverlap.RawDecision(dec), excerpt(outcomeNote, 500), nullID(reqID),
				now, now, snap.id, jobID, proverlap.StatusDismissed)
		} else {
			where, whereArgs := snap.guard()
			// #nosec G202 -- guard is a fixed SQL fragment; values are bound
			res, err = t.ExecContext(ctx, `UPDATE pr_overlaps
				SET status = ?, action = ?, runner_job_id = NULL,
				    parent_pr_id = ?, child_pr_id = ?, keep_pr_id = ?, close_pr_id = ?,
				    decision_json = ?, outcome_note = ?, request_id = ?,
				    next_retry_at = NULL, updated_at = ?, resolved_at = ?
				WHERE `+where,
				append([]any{
					status, dec.Action,
					nullID(parentID), nullID(childID), nullID(keepID), nullID(closeID),
					proverlap.RawDecision(dec), excerpt(outcomeNote, 500), nullID(reqID),
					now, now,
				}, whereArgs...)...)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		committed = true
		auditPR := prA
		if auditPR.Number == 0 && prB.Number > 0 {
			auditPR = prB
		}
		t.audit(AuditEntry{
			Action: "pr.reconcile", Category: AuditControl, ProjectID: projectID,
			TargetType: "pr", TargetID: auditPR.ID, Target: fmt.Sprintf("%s%s", auditPR.Repo, overlapPRRef(auditPR, auditPR.ID)),
			URL: auditPR.URL, Actor: "pr overlap reconciliation",
			Detail: fmt.Sprintf("reconciled %s and %s (%s): %s", overlapPRRef(prA, prA.ID), overlapPRRef(prB, prB.ID), dec.Action, excerpt(outcomeNote, 200)),
		})
		t.emit(&Event{
			Kind: EvPRReconciled, ProjectID: projectID, New: status,
			Data: map[string]any{
				"overlap_id": snap.id, "low_pr_id": prA.ID, "high_pr_id": prB.ID,
				"action": dec.Action, "status": status,
			},
		})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "finalize PR overlap reconciliation", "overlap", snap.id, "err", err)
		return false
	}
	if !committed {
		return false
	}
	if commentOnForge && f != nil {
		if prc, ok := s.Forges.(ForgePRs); ok {
			body := proverlap.FormatPRComment(dec, prToSummary(prA), prToSummary(prB), status, outcomeNote)
			targets := []*PullRequest{prA, prB}
			if dec.Action == proverlap.ActionConsolidate && keepID != 0 && status == proverlap.StatusReconciled {
				if keepID == prA.ID {
					targets = []*PullRequest{prA}
				} else {
					targets = []*PullRequest{prB}
				}
			}
			for _, pr := range targets {
				if pr == nil || pr.Number <= 0 {
					continue
				}
				if c, cerr := prc.PostPRComment(ctx, f, pr.Repo, pr.Number, body); cerr == nil {
					s.noteOwnComment(ctx, pr.ID, c, 0, "", "")
				}
			}
		}
	}
	return true
}

// syncOverlapHeadSHA aligns pr_overlaps.low_head_sha/high_head_sha with the
// refreshed head SHA after a reconciliation push when the runner did not report
// the pushed commit SHA directly, ignoring stale pre-push SHAs.
func (s *Service) syncOverlapHeadSHA(ctx context.Context, overlapID, prID int64, prevSHA string) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr.HeadSHA == "" || sameSHA(pr.HeadSHA, prevSHA) {
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET low_head_sha = CASE WHEN low_pr_id = ? THEN ? ELSE low_head_sha END,
			    high_head_sha = CASE WHEN high_pr_id = ? THEN ? ELSE high_head_sha END,
			    updated_at = ?
			WHERE id = ? AND ((low_pr_id = ? AND low_head_sha = ?) OR (high_pr_id = ? AND high_head_sha = ?))`,
			prID, pr.HeadSHA, prID, pr.HeadSHA, s.nowMS(), overlapID, prID, prevSHA, prID, prevSHA)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "sync reconciled PR head SHA on overlap record", "overlap", overlapID, "pr", prID, "err", err)
	}
}

// wouldCreateStackCycle walks existing stack parents starting from proposedParent
// to verify setting child.BaseRef = proposedParent.HeadRef does not form a cycle.
func (s *Service) wouldCreateStackCycle(ctx context.Context, child, proposedParent *PullRequest) bool {
	if child == nil || proposedParent == nil || child.ID == proposedParent.ID {
		return true
	}
	if child.HeadRef == proposedParent.HeadRef {
		return true
	}
	cur := proposedParent
	seen := map[int64]bool{child.ID: true}
	for range 16 {
		if seen[cur.ID] {
			return true
		}
		seen[cur.ID] = true
		p, err := s.stackParent(ctx, s.db.R, cur)
		if err != nil || p == nil || (p.State != "open" && p.State != "draft") {
			return false
		}
		if p.ID == child.ID {
			return true
		}
		cur = p
	}
	return false
}

// urgentConsolidateBlockedError is returned inside SupersedePullRequest's
// write transaction when automated overlap consolidation (waypoint/pr-reconcile)
// would close a ci-urgent PR into a non-urgent PR without an explicit
// prerequisite (WP-2906, 7456.4).
type urgentConsolidateBlockedError struct{ why string }

func (e *urgentConsolidateBlockedError) Error() string { return e.why }

func stage2StackPair(row *prOverlapRow, prA, prB, targetPR, otherPR *PullRequest) (parentPR, childPR *PullRequest) {
	if row.ParentPRID == prA.ID && row.ChildPRID == prB.ID {
		return prA, prB
	}
	if row.ParentPRID == prB.ID && row.ChildPRID == prA.ID {
		return prB, prA
	}
	return otherPR, targetPR
}

func stage2ConsolidatePair(row *prOverlapRow, prA, prB, targetPR, otherPR *PullRequest) (keepPR, closePR *PullRequest) {
	if row.KeepPRID == prA.ID && row.ClosePRID == prB.ID {
		return prA, prB
	}
	if row.KeepPRID == prB.ID && row.ClosePRID == prA.ID {
		return prB, prA
	}
	return targetPR, otherPR
}

func downgradedKeepSeparateDecision(dec, fallback *proverlap.ReconcileDecision) proverlap.ReconcileDecision {
	var out proverlap.ReconcileDecision
	if dec != nil {
		out = *dec
	} else if fallback != nil {
		out = *fallback
	}
	out.Action = proverlap.ActionKeepSeparate
	out.ParentPRNumber = 0
	out.ChildPRNumber = 0
	out.KeepPRNumber = 0
	out.ClosePRNumber = 0
	return out
}

// stage2BlockedReasonQ checks whether a Stage-2 ActionStack or ActionConsolidate
// row is currently blocked by the priority-inversion / blocked-parent guard.
// Reads both PRs afresh through q (pass t inside s.write for transaction-atomic
// checks against concurrent pull_requests.labels updates).
func (s *Service) stage2BlockedReasonQ(ctx context.Context, q queryer, row *prOverlapRow, prA, prB, targetPR, otherPR *PullRequest) (string, error) {
	switch row.Action {
	case proverlap.ActionStack:
		parentPR, childPR := stage2StackPair(row, prA, prB, targetPR, otherPR)
		if parentPR == nil || childPR == nil {
			return "", nil
		}
		var err error
		if parentPR, err = s.prByID(ctx, q, parentPR.ID); err != nil {
			return "", err
		}
		if childPR, err = s.prByID(ctx, q, childPR.ID); err != nil {
			return "", err
		}
		return s.prBlockedForAutoParentQ(ctx, q, parentPR, childPR), nil
	case proverlap.ActionConsolidate:
		keepPR, closePR := stage2ConsolidatePair(row, prA, prB, targetPR, otherPR)
		if keepPR == nil || closePR == nil {
			return "", nil
		}
		return s.urgentConsolidateBlockedQ(ctx, q, keepPR, closePR), nil
	default:
		return "", nil
	}
}

func (s *Service) escalateRevertFailureLocked(ctx context.Context, f *Forge, projectID int64, row *prOverlapRow, jobID int64, prA, prB, parentPR, childPR *PullRequest, dec *proverlap.ReconcileDecision, rerr error) bool {
	s.log.WarnContext(ctx, "revert unpushed stage-2 stack base after urgent guard", "overlap", row.ID, "err", rerr)
	d := downgradedKeepSeparateDecision(dec, row.Decision)
	d.Action = proverlap.ActionStack
	d.ParentPRNumber = parentPR.Number
	d.ChildPRNumber = childPR.Number
	d.NeedsHumanReason = fmt.Sprintf("could not revert #%d base from %s back to %s (%v)", childPR.Number, childPR.BaseRef, row.BaseRef, rerr)
	reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, &d, false)
	return s.finalizeReconciliationCAS(ctx, f, projectID, overlapSnapshot{id: row.ID}, jobID, prA, prB, &d, proverlap.StatusNeedsPerson, parentPR.ID, childPR.ID, 0, 0, reqID, 0, "", d.NeedsHumanReason, f != nil)
}

// downgradeBlockedStackLocked is the single downgrade path for blocked
// ActionStack rows (dispatch-time, Stage-1 completion, unpushed Stage-2
// completion, and reactive ci-urgent unblock; c12891). If Stage 1 already
// retargeted childPR onto parentPR.HeadRef, it reverts childPR's base back to
// row.BaseRef before finalizing StatusResolved / ActionKeepSeparate.
// Returns committed=true only when finalizeReconciliationCAS persisted the
// terminal downgrade or escalation.
func (s *Service) downgradeBlockedStackLocked(ctx context.Context, f *Forge, projectID int64, row *prOverlapRow, snap overlapSnapshot, jobID int64, prA, prB, parentPR, childPR *PullRequest, dec *proverlap.ReconcileDecision, why string) (bool, error) {
	freshParent, freshChild := parentPR, childPR
	if p, err := s.prByID(ctx, s.db.R, parentPR.ID); err == nil {
		freshParent = p
	}
	if c, err := s.prByID(ctx, s.db.R, childPR.ID); err == nil {
		freshChild = c
	}
	if freshChild.BaseRef == freshParent.HeadRef && row.BaseRef != "" && row.BaseRef != freshChild.BaseRef {
		forge := f
		if forge == nil {
			var ferr error
			forge, ferr = s.forgeByID(ctx, prA.ForgeID)
			if ferr != nil {
				if jobID == 0 {
					return false, s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay), "read forge to revert stack base: "+ferr.Error(), true)
				}
				return s.escalateRevertFailureLocked(ctx, nil, projectID, row, jobID, prA, prB, freshParent, freshChild, dec, ferr), nil
			}
		}
		if rerr := s.revertPRBaseForReconcile(ctx, forge, projectID, freshChild, row.BaseRef, why); rerr != nil {
			if jobID == 0 {
				if row.Attempts+1 >= maxAttemptsForStage(row.Stage) {
					return false, s.markOverlapResolvedCAS(ctx, snap, proverlap.StatusFailed,
						fmt.Sprintf("reverting #%d base from %s back to %s failed: %v", freshChild.Number, freshChild.BaseRef, row.BaseRef, rerr))
				}
				return false, s.deferOverlapRetryCAS(ctx, snap, s.now().Add(prReconcileRetryDelay),
					fmt.Sprintf("reverting #%d base from %s back to %s failed (will retry): %v", freshChild.Number, freshChild.BaseRef, row.BaseRef, rerr), true)
			}
			return s.escalateRevertFailureLocked(ctx, forge, projectID, row, jobID, prA, prB, freshParent, freshChild, dec, rerr), nil
		}
	}
	note := fmt.Sprintf("kept pull requests separate (skipped auto-stacking #%d onto #%d: %s)", freshChild.Number, freshParent.Number, why)
	s.log.InfoContext(ctx, "downgrading automatic overlap stack behind blocked parent",
		"overlap", row.ID, "stage", row.Stage, "child", freshChild.Number, "parent", freshParent.Number, "why", why)
	downgraded := downgradedKeepSeparateDecision(dec, row.Decision)
	committed := s.finalizeReconciliationCAS(ctx, nil, projectID, snap, jobID, prA, prB, &downgraded, proverlap.StatusResolved, 0, 0, 0, 0, 0, 0, "", note, false)
	return committed, nil
}

// downgradeBlockedConsolidateLocked is the single downgrade path for blocked
// pre-push ActionConsolidate rows (Stage-1 completion, Stage-2 dispatch, and
// reactive ci-urgent unblock; c12891). Returns true when finalizeReconciliationCAS
// committed the downgrade.
func (s *Service) downgradeBlockedConsolidateLocked(ctx context.Context, projectID int64, row *prOverlapRow, snap overlapSnapshot, jobID int64, prA, prB, keepPR, closePR *PullRequest, dec *proverlap.ReconcileDecision, why string) bool {
	note := fmt.Sprintf("kept pull requests separate (skipped consolidating ci-urgent #%d into non-urgent #%d: %s)", closePR.Number, keepPR.Number, why)
	s.log.InfoContext(ctx, "downgrading automatic overlap consolidate closing urgent PR into non-urgent PR",
		"overlap", row.ID, "stage", row.Stage, "close", closePR.Number, "keep", keepPR.Number, "why", why)
	downgraded := downgradedKeepSeparateDecision(dec, row.Decision)
	return s.finalizeReconciliationCAS(ctx, nil, projectID, snap, jobID, prA, prB, &downgraded, proverlap.StatusResolved, 0, 0, 0, 0, 0, 0, "", note, false)
}

func (s *Service) downgradeBlockedStage2ApplyLocked(ctx context.Context, projectID int64, row *prOverlapRow, snap overlapSnapshot, prA, prB, targetPR, otherPR *PullRequest, why string) error {
	var committed bool
	var err error
	switch row.Action {
	case proverlap.ActionStack:
		parentPR, childPR := stage2StackPair(row, prA, prB, targetPR, otherPR)
		committed, err = s.downgradeBlockedStackLocked(ctx, nil, projectID, row, snap, 0, prA, prB, parentPR, childPR, row.Decision, why)
	case proverlap.ActionConsolidate:
		keepPR, closePR := stage2ConsolidatePair(row, prA, prB, targetPR, otherPR)
		committed = s.downgradeBlockedConsolidateLocked(ctx, projectID, row, snap, 0, prA, prB, keepPR, closePR, row.Decision, why)
	}
	if committed {
		s.nudgeLine(ctx, prA)
		s.nudgeLine(ctx, prB)
		s.nudgeBabysit(prA.ID, false)
		s.nudgeBabysit(prB.ID, false)
	}
	return err
}

// unblockUrgentPROverlaps checks any unpushed Stage-2 ActionStack or
// ActionConsolidate overlap rows that would still stack or close newly
// ci-urgent prID behind a non-urgent PR, withdrawing unclaimed queued Stage-2
// jobs, reverting any Stage-1 retarget, and downgrading to keep_separate
// (c12890, 7456.3, WP-2906). Running Stage-2 jobs are left to finish so
// handleReconcileJobFinished handles pushed vs unpushed outcomes safely.
func (s *Service) unblockUrgentPROverlaps(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || !pr.urgent() {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pr_overlaps
		WHERE status = ? AND stage = ?
		  AND ((action = ? AND child_pr_id = ?) OR (action = ? AND close_pr_id = ?))
		ORDER BY id ASC`,
		proverlap.StatusApplying, proverlap.StageApply,
		proverlap.ActionStack, prID,
		proverlap.ActionConsolidate, prID)
	if err != nil {
		s.log.WarnContext(ctx, "read applying overlaps for urgent PR", "pr", prID, "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if scanErr := rows.Scan(&id); scanErr != nil {
			s.log.WarnContext(ctx, "scan applying overlap id for urgent PR", "pr", prID, "err", scanErr)
			continue
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		s.log.WarnContext(ctx, "iterate applying overlaps for urgent PR", "pr", prID, "err", rerr)
	}
	_ = rows.Close()
	for _, id := range ids {
		s.unblockUrgentPROverlapLocked(ctx, id)
	}
}

func (s *Service) unblockUrgentPROverlapLocked(ctx context.Context, overlapID int64) {
	unlock := s.overlapLocks.lock(overlapID)
	defer unlock()
	row, err := s.prOverlapByID(ctx, s.db.R, overlapID)
	if err != nil || row.Status != proverlap.StatusApplying || row.Stage != proverlap.StageApply {
		return
	}
	prA, prB, err := s.loadOverlapPRPair(ctx, s.db.R, row.LowPRID, row.HighPRID)
	if err != nil || prA == nil || prB == nil {
		return
	}
	projectID, err := s.attachedProject(ctx, s.db.R, prA.ForgeID, prA.Repo)
	if err != nil || projectID == 0 {
		return
	}
	why, err := s.stage2BlockedReasonQ(ctx, s.db.R, row, prA, prB, nil, nil)
	if err != nil || why == "" {
		return
	}
	if row.RunnerJobID != 0 {
		var withdrawn bool
		var kickedRunners bool
		werr := s.write(ctx, SystemActor(), func(t *tx) error {
			cur, err := s.prOverlapByID(ctx, t, row.ID)
			if err != nil {
				return err
			}
			if cur.Status != proverlap.StatusApplying || cur.Stage != proverlap.StageApply || cur.RunnerJobID != row.RunnerJobID {
				return nil
			}
			var jState string
			if err := t.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, row.RunnerJobID).Scan(&jState); err != nil || jState != "queued" {
				return nil
			}
			ended, err := t.endRunnerJob(ctx, row.RunnerJobID, "cancelled", nil, nil, "PR became ci-urgent; cancelling Stage-2 reconciliation")
			if err != nil {
				return err
			}
			if !ended {
				return nil
			}
			kickedRunners = true
			res, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET runner_job_id = NULL, updated_at = ? WHERE id = ? AND runner_job_id = ?`, s.nowMS(), row.ID, row.RunnerJobID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				withdrawn = true
			}
			return nil
		})
		if kickedRunners {
			s.kickRunners()
		}
		if werr != nil || !withdrawn {
			// Job was already claimed/running or row changed; handleReconcileJobFinished
			// will enforce the guard on completion.
			return
		}
		row, err = s.prOverlapByID(ctx, s.db.R, overlapID)
		if err != nil || row.Status != proverlap.StatusApplying || row.Stage != proverlap.StageApply || row.RunnerJobID != 0 {
			return
		}
	}
	if derr := s.downgradeBlockedStage2ApplyLocked(ctx, projectID, row, snapshotOf(row), prA, prB, nil, nil, why); derr != nil {
		s.log.WarnContext(ctx, "downgrade blocked Stage-2 overlap after ci-urgent", "overlap", row.ID, "err", derr)
	}
}

// retargetPRUnlessBlocked is retargetPRForReconcile for a stack nothing has
// been pushed for yet: under the leaf stackmove lock it re-reads both PRs and
// checks prBlockedForAutoParent before EditPRBase, then re-checks inside the
// SQLite write transaction after EditPRBase. If a ci-urgent label committed
// (via SetPRUrgent or a forge webhook) during EditPRBase, it immediately
// reverts the forge base while still holding stackmove and returns why != "".
// After a push, use retargetPRForReconcile: the child already carries the
// parent's commits.
func (s *Service) retargetPRUnlessBlocked(ctx context.Context, f *Forge, projectID int64, parent, child *PullRequest, reason string) (why string, err error) {
	defer forgeLocks.lock(fmt.Sprintf("stackmove:%d", child.ID))()
	curParent, err := s.prByID(ctx, s.db.R, parent.ID)
	if err != nil {
		return "", err
	}
	if (curParent.State != "open" && curParent.State != "draft") || curParent.SupersededAt != nil {
		return "", invalid("parent PR #%d is %s and cannot be stacked onto", curParent.Number, curParent.State)
	}
	curChild, err := s.prByID(ctx, s.db.R, child.ID)
	if err != nil {
		return "", err
	}
	if (curChild.State != "open" && curChild.State != "draft") || curChild.SupersededAt != nil {
		return "", invalid("PR #%d is %s", curChild.Number, curChild.State)
	}
	if why := s.prBlockedForAutoParent(ctx, curParent, curChild); why != "" {
		return why, nil
	}
	if curChild.BaseRef == curParent.HeadRef {
		return "", nil
	}
	rb, ok := s.Forges.(ForgePRRetargeter)
	if !ok {
		return "", errors.New("this forge client can't change a pull request's base")
	}
	origBase := curChild.BaseRef
	if err := rb.EditPRBase(ctx, f, curChild.Repo, curChild.Number, curParent.HeadRef); err != nil {
		return "", err
	}
	var blockedWhy string
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		txParent, err := s.prByID(ctx, t, curParent.ID)
		if err != nil {
			return err
		}
		txChild, err := s.prByID(ctx, t, curChild.ID)
		if err != nil {
			return err
		}
		if w := s.prBlockedForAutoParentQ(ctx, t, txParent, txChild); w != "" {
			blockedWhy = w
			return nil
		}
		if err := setPRBase(ctx, t, curChild.ID, curParent.HeadRef, s.now()); err != nil {
			return err
		}
		detail := fmt.Sprintf("stacked #%d onto #%d (moved base from %s to %s)", curChild.Number, curParent.Number, origBase, curParent.HeadRef)
		if reason != "" {
			detail += ": " + excerpt(reason, 200)
		}
		t.audit(AuditEntry{
			Action: "pr.edit", Category: AuditControl, ProjectID: projectID,
			TargetType: "pr", TargetID: curChild.ID, Target: fmt.Sprintf("%s#%d", curChild.Repo, curChild.Number),
			URL: curChild.URL, Actor: "pr overlap reconciliation", Detail: detail,
		})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "edited", Data: map[string]any{"pr_id": curChild.ID}})
		return nil
	}); err != nil {
		return "", err
	}
	if blockedWhy != "" {
		// Urgency or parent state changed during EditPRBase: undo the forge
		// base edit before releasing stackmove so the child is not left
		// stacked behind a non-urgent parent.
		if undoErr := rb.EditPRBase(ctx, f, curChild.Repo, curChild.Number, origBase); undoErr != nil {
			// Forge still has curParent.HeadRef; record it in DB so retry/revert
			// paths know the base must still be restored to origBase.
			if werr := s.write(ctx, SystemActor(), func(t *tx) error {
				return setPRBase(ctx, t, curChild.ID, curParent.HeadRef, s.now())
			}); werr != nil {
				s.log.WarnContext(ctx, "record forge base after failed undo retarget", "pr", curChild.ID, "base", curParent.HeadRef, "err", werr)
			}
			return "", fmt.Errorf("undo retarget of #%d back to %s after %s failed: %w", curChild.Number, origBase, blockedWhy, undoErr)
		}
		return blockedWhy, nil
	}
	return "", nil
}

// urgentConsolidateBlocked reports why closing closing in favour of keep would
// drop ci-urgent work into the normal lane ("" when it wouldn't). It reads both
// afresh and fails closed.
func (s *Service) urgentConsolidateBlocked(ctx context.Context, keep, closing *PullRequest) string {
	return s.urgentConsolidateBlockedQ(ctx, s.db.R, keep, closing)
}

func (s *Service) urgentConsolidateBlockedQ(ctx context.Context, q queryer, keep, closing *PullRequest) string {
	curKeep, err := s.prByID(ctx, q, keep.ID)
	if err != nil {
		return "could not re-read the pull request to keep: " + err.Error()
	}
	curClosing, err := s.prByID(ctx, q, closing.ID)
	if err != nil {
		return "could not re-read the pull request to close: " + err.Error()
	}
	if !curClosing.urgent() || curKeep.urgent() {
		return ""
	}
	return s.prBlockedForAutoParentQ(ctx, q, curKeep, curClosing)
}

// retargetPRForReconcile retargets child's base branch to parent.HeadRef on the
// forge and updates Waypoint's DB record (holding stackmove lock). It re-reads
// both parent and child under lock to verify parent is still open/draft.
func (s *Service) retargetPRForReconcile(ctx context.Context, f *Forge, projectID int64, parent, child *PullRequest, reason string) error {
	defer forgeLocks.lock(fmt.Sprintf("stackmove:%d", child.ID))()
	curParent, err := s.prByID(ctx, s.db.R, parent.ID)
	if err != nil {
		return err
	}
	if (curParent.State != "open" && curParent.State != "draft") || curParent.SupersededAt != nil {
		return invalid("parent PR #%d is %s and cannot be stacked onto", curParent.Number, curParent.State)
	}
	cur, err := s.prByID(ctx, s.db.R, child.ID)
	if err != nil {
		return err
	}
	if (cur.State != "open" && cur.State != "draft") || cur.SupersededAt != nil {
		return invalid("PR #%d is %s", cur.Number, cur.State)
	}
	if cur.BaseRef == curParent.HeadRef {
		return nil
	}
	rb, ok := s.Forges.(ForgePRRetargeter)
	if !ok {
		return errors.New("this forge client can't change a pull request's base")
	}
	if err := rb.EditPRBase(ctx, f, cur.Repo, cur.Number, curParent.HeadRef); err != nil {
		return err
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		if err := setPRBase(ctx, t, cur.ID, curParent.HeadRef, s.now()); err != nil {
			return err
		}
		detail := fmt.Sprintf("stacked #%d onto #%d (moved base from %s to %s)", cur.Number, curParent.Number, cur.BaseRef, curParent.HeadRef)
		if reason != "" {
			detail += ": " + excerpt(reason, 200)
		}
		t.audit(AuditEntry{
			Action: "pr.edit", Category: AuditControl, ProjectID: projectID,
			TargetType: "pr", TargetID: cur.ID, Target: fmt.Sprintf("%s#%d", cur.Repo, cur.Number),
			URL: cur.URL, Actor: "pr overlap reconciliation", Detail: detail,
		})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "edited", Data: map[string]any{"pr_id": cur.ID}})
		return nil
	})
}

// revertPRBaseForReconcile restores child's base branch to targetBase on the
// forge and in SQLite (under stackmove lock) when a deferred Stage-2 stack is
// cancelled before any merge commit was pushed (c12781, 7371.1, WP-2906).
func (s *Service) revertPRBaseForReconcile(ctx context.Context, f *Forge, projectID int64, child *PullRequest, targetBase, reason string) error {
	defer forgeLocks.lock(fmt.Sprintf("stackmove:%d", child.ID))()
	cur, err := s.prByID(ctx, s.db.R, child.ID)
	if err != nil {
		return err
	}
	if (cur.State != "open" && cur.State != "draft") || cur.SupersededAt != nil {
		return invalid("PR #%d is %s", cur.Number, cur.State)
	}
	if cur.BaseRef == targetBase {
		return nil
	}
	rb, ok := s.Forges.(ForgePRRetargeter)
	if !ok {
		return errors.New("this forge client can't change a pull request's base")
	}
	if err := rb.EditPRBase(ctx, f, cur.Repo, cur.Number, targetBase); err != nil {
		return err
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		if err := setPRBase(ctx, t, cur.ID, targetBase, s.now()); err != nil {
			return err
		}
		detail := fmt.Sprintf("unstacked #%d (restored base from %s to %s)", cur.Number, cur.BaseRef, targetBase)
		if reason != "" {
			detail += ": " + excerpt(reason, 200)
		}
		t.audit(AuditEntry{
			Action: "pr.edit", Category: AuditControl, ProjectID: projectID,
			TargetType: "pr", TargetID: cur.ID, Target: fmt.Sprintf("%s#%d", cur.Repo, cur.Number),
			URL: cur.URL, Actor: "pr overlap reconciliation", Detail: detail,
		})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "edited", Data: map[string]any{"pr_id": cur.ID}})
		return nil
	})
}

// stage2MatchesPlan verifies that a Stage-2 apply job's returned decision
// matches the approved Stage-1 action and PR roles stored on row.
func stage2MatchesPlan(row *prOverlapRow, dec *proverlap.ReconcileDecision, prA, prB *PullRequest) error {
	if dec.Action != row.Action {
		return fmt.Errorf("expected approved action %q, got %q", row.Action, dec.Action)
	}
	numFor := func(id int64) int {
		switch id {
		case prA.ID:
			return prA.Number
		case prB.ID:
			return prB.Number
		default:
			return 0
		}
	}
	switch row.Action {
	case proverlap.ActionStack:
		wantParent, wantChild := numFor(row.ParentPRID), numFor(row.ChildPRID)
		if wantParent == 0 || wantChild == 0 {
			return errors.New("approved stack plan is missing parent or child PR")
		}
		if dec.ParentPRNumber != wantParent || dec.ChildPRNumber != wantChild {
			return fmt.Errorf("expected stack #%d <- #%d, got #%d <- #%d", wantParent, wantChild, dec.ParentPRNumber, dec.ChildPRNumber)
		}
	case proverlap.ActionConsolidate:
		wantKeep, wantClose := numFor(row.KeepPRID), numFor(row.ClosePRID)
		if wantKeep == 0 || wantClose == 0 {
			return errors.New("approved consolidate plan is missing keep or close PR")
		}
		if dec.KeepPRNumber != wantKeep || dec.ClosePRNumber != wantClose {
			return fmt.Errorf("expected consolidate keep #%d / close #%d, got keep #%d / close #%d", wantKeep, wantClose, dec.KeepPRNumber, dec.ClosePRNumber)
		}
	default:
		return fmt.Errorf("unexpected stage-2 action %q", row.Action)
	}
	return nil
}

// hasExplicitPrerequisiteForPRsQ reports whether an explicit directional issue
// dependency (blocks, supersedes, follows, parent) or a person-set merge-after
// edge (created_agent == "") requires parent to land before child (WP-2906,
// 7363.2, 7363.5). Filtering on created_agent == "" excludes agent-written and
// waypoint/pr-reconcile edges while remaining intact if the author user is
// later deleted (ON DELETE SET NULL on created_by).
func (s *Service) hasExplicitPrerequisiteForPRsQ(ctx context.Context, q queryer, parent, child *PullRequest) (bool, error) {
	if parent == nil || child == nil || parent.ID == 0 || child.ID == 0 {
		return false, nil
	}
	rels, rerr := s.issueRelationsBetweenPRsErrQ(ctx, q, parent, child)
	if rerr != nil {
		return false, rerr
	}
	if proverlap.HasExplicitPrerequisite(rels, parent.ID, child.ID) {
		return true, nil
	}
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM pr_merge_after WHERE pr_id = ? AND after_id = ? AND coalesce(created_agent, '') = '' LIMIT 1`,
		child.ID, parent.ID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// clearReconcileMergeAfterForUrgentPR drops any automatic waypoint/pr-reconcile
// pr_merge_after rows that still order a newly ci-urgent PR behind a non-urgent
// PR without an explicit prerequisite (WP-2906). Person-set edges
// (created_agent == ""), other-agent edges, and explicit dependencies are
// preserved untouched.
func (s *Service) clearReconcileMergeAfterForUrgentPR(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || !pr.urgent() {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT after_id FROM pr_merge_after WHERE pr_id = ? AND created_agent = ?`,
		pr.ID, "waypoint/pr-reconcile")
	if err != nil {
		s.log.WarnContext(ctx, "read reconcile merge_after rows for urgent PR", "pr", pr.ID, "err", err)
		return
	}
	var afterIDs []int64
	for rows.Next() {
		var afterID int64
		if scanErr := rows.Scan(&afterID); scanErr != nil {
			s.log.WarnContext(ctx, "scan reconcile merge_after row for urgent PR", "pr", pr.ID, "err", scanErr)
			continue
		}
		afterIDs = append(afterIDs, afterID)
	}
	if rerr := rows.Err(); rerr != nil {
		s.log.WarnContext(ctx, "iterate reconcile merge_after rows for urgent PR", "pr", pr.ID, "err", rerr)
	}
	_ = rows.Close()
	if len(afterIDs) == 0 {
		return
	}
	cleared := false
	for _, afterID := range afterIDs {
		if s.dropInvertedReconcileMergeAfter(ctx, pr.ID, afterID) {
			cleared = true
		}
	}
	if cleared {
		s.nudgeLine(ctx, pr)
		s.nudgeBabysit(pr.ID, false)
	}
}

// dropInvertedReconcileMergeAfter deletes the reconcile merge_after row
// ordering ci-urgent prID behind non-urgent afterID, unless an explicit
// prerequisite requires it. Checking urgency, prerequisites, and deleting inside
// one SQLite write transaction strictly linearizes this with labelPRUrgent,
// recordPR, and setReconcileMergeAfter without a separate mutex.
func (s *Service) dropInvertedReconcileMergeAfter(ctx context.Context, prID, afterID int64) bool {
	var cleared bool
	var prNum, parentNum int
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		pr, err := s.prByID(ctx, t, prID)
		if err != nil || !pr.urgent() {
			return nil
		}
		parent, err := s.prByID(ctx, t, afterID)
		if err != nil || parent.urgent() {
			return nil
		}
		explicit, err := s.hasExplicitPrerequisiteForPRsQ(ctx, t, parent, pr)
		if err != nil {
			s.log.WarnContext(ctx, "check explicit prerequisite before clearing reconcile merge_after for urgent PR", "pr", pr.ID, "after", afterID, "err", err)
			return nil
		}
		if explicit {
			return nil
		}
		res, err := t.ExecContext(ctx, `DELETE FROM pr_merge_after WHERE pr_id = ? AND after_id = ? AND created_agent = ?`,
			pr.ID, afterID, "waypoint/pr-reconcile")
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		cleared = n > 0
		prNum, parentNum = pr.Number, parent.Number
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "delete stale reconcile merge_after for urgent PR", "pr", prID, "after", afterID, "err", err)
		return false
	}
	if cleared {
		s.log.InfoContext(ctx, "cleared stale waypoint/pr-reconcile merge_after behind non-urgent parent after PR became ci-urgent",
			"pr", prNum, "parent", parentNum)
	}
	return cleared
}

// prBlockedForAutoParent reports a reason why parent must not automatically
// become a blocking prerequisite (via ActionStack or reconcile merge_after)
// for child PR. Prevents priority inversion (stacking or ordering a ci-urgent
// PR behind a non-urgent PR without an explicit dependency, WP-2906) and
// prevents a stalled, unarmed, or human-parked PR from transitively freezing
// armed, CI-green PRs behind it (WP-ADR179).
func (s *Service) prBlockedForAutoParent(ctx context.Context, parent, child *PullRequest) string {
	return s.prBlockedForAutoParentQ(ctx, s.db.R, parent, child)
}

func (s *Service) prBlockedForAutoParentQ(ctx context.Context, q queryer, parent, child *PullRequest) string {
	if parent == nil || child == nil {
		return ""
	}
	// Never automatically stack or order a ci-urgent PR behind a non-urgent PR
	// unless an explicit directional dependency truly requires the non-urgent
	// PR to land first (WP-2906). Applies even while the urgent PR's CI is
	// still pending or running; fails closed on DB read errors.
	if child.urgent() && !parent.urgent() {
		explicit, err := s.hasExplicitPrerequisiteForPRsQ(ctx, q, parent, child)
		if err != nil {
			s.log.WarnContext(ctx, "read explicit prerequisite for urgent overlap check", "parent", parent.ID, "child", child.ID, "err", err)
			return fmt.Sprintf("could not verify whether ci-urgent #%d explicitly depends on #%d", child.Number, parent.Number)
		}
		if !explicit {
			return fmt.Sprintf("child #%d is ci-urgent while parent #%d is non-urgent", child.Number, parent.Number)
		}
	}
	// For non-urgent priority pairs, only guard when the child is already armed
	// and CI-green on its current head; if the child itself is still converging
	// or unarmed, normal ordering applies.
	if child.ArmedAt == nil || child.CIState != CIPassed || (child.HeadSHA != "" && !sameSHA(child.ciSHA, child.HeadSHA)) {
		return ""
	}
	if parent.SupersededAt != nil {
		return fmt.Sprintf("parent #%d is superseded", parent.Number)
	}
	if parent.ArmedAt == nil {
		return fmt.Sprintf("parent #%d is unarmed while #%d is armed and green", parent.Number, child.Number)
	}
	if b, err := s.activeBabysit(ctx, q, parent.ID); err == nil && b != nil {
		switch b.State {
		case BabysitNeedsPerson:
			return fmt.Sprintf("parent #%d is parked waiting for a person", parent.Number)
		case BabysitResting:
			return fmt.Sprintf("parent #%d is resting", parent.Number)
		case BabysitWorking:
			if isAnyQuotaWait(b.Wait) {
				return fmt.Sprintf("parent #%d is held on quota (%s)", parent.Number, excerpt(b.Wait, 80))
			}
			// Actively being worked on by a babysitter round; not stalled.
			return ""
		}
	}
	if parent.Mergeable != nil && !*parent.Mergeable && parent.State == "open" {
		return fmt.Sprintf("parent #%d has merge conflicts while #%d is armed and green", parent.Number, child.Number)
	}
	return ""
}

// setReconcileMergeAfter records childID merging after parentID unless parentID
// already waits on childID (directly or transitively via pr_merge_after, blocks
// relations, or stacking), child is ci-urgent while parent is non-urgent without
// an explicit prerequisite (WP-2906), or parent is blocked/stalled while child
// is armed and green (WP-ADR179). Returns applied=false and a descriptive
// skipReason when skipped, or an error if the database write fails.
func (s *Service) setReconcileMergeAfter(ctx context.Context, projectID, childID, parentID int64) (bool, string, error) {
	if childID == 0 || parentID == 0 || childID == parentID {
		return false, "invalid pair", nil
	}
	var applied bool
	var skipReason string
	var skippedChildNum, skippedParentNum int
	// Check urgency/blocked-parent and insert inside one SQLite write
	// transaction so this strictly linearizes with labelPRUrgent, recordPR,
	// and dropInvertedReconcileMergeAfter without an extra mutex.
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		parent, err := s.prByID(ctx, t, parentID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				skipReason = "parent pull request not found"
				return nil
			}
			return err
		}
		child, err := s.prByID(ctx, t, childID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				skipReason = "child pull request not found"
				return nil
			}
			return err
		}
		if why := s.prBlockedForAutoParentQ(ctx, t, parent, child); why != "" {
			skipReason = why
			skippedChildNum, skippedParentNum = child.Number, parent.Number
			return nil
		}
		loop, err := s.mergeLoop(ctx, t, parentID, childID, map[int64][]PRMergeWait{})
		if err != nil {
			return err
		}
		if loop > 0 {
			skipReason = "opposite merge wait already exists"
			return nil
		}
		_, err = t.ExecContext(ctx, `INSERT INTO pr_merge_after(pr_id, after_id, created_at, created_by, created_agent)
			VALUES (?, ?, ?, NULL, 'waypoint/pr-reconcile')
			ON CONFLICT (pr_id, after_id) DO NOTHING`, childID, parentID, s.nowMS())
		if err != nil {
			return err
		}
		applied = true
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "merge after", Data: map[string]any{"pr_id": childID, "after_id": parentID}})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "record merge-after ordering from PR overlap reconciliation", "child", childID, "parent", parentID, "err", err)
		return false, "", err
	}
	if skippedChildNum != 0 {
		s.log.InfoContext(ctx, "skipping automatic reconcile merge_after behind blocked parent",
			"child", skippedChildNum, "parent", skippedParentNum, "why", skipReason)
	}
	return applied, skipReason, nil
}

func (s *Service) copyPRIssueLinks(ctx context.Context, fromPR, toPR *PullRequest) {
	links, err := s.prLinks(ctx, SystemActor(), []any{fromPR.ID})
	if err != nil || len(links) == 0 {
		return
	}
	f, err := s.forgeByID(ctx, toPR.ForgeID)
	if err != nil {
		return
	}
	now := s.nowMS()
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		for _, l := range links {
			_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at, created_agent, via)
				VALUES (?, ?, 'pull', ?, ?, ?, ?, ?, ?, 'waypoint/pr-reconcile', 'reconcile')`,
				l.issue.ID, f.Kind, toPR.URL, toPR.Repo, toPR.Number, toPR.Title, toPR.State, now)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "copy issue links to consolidated PR", "from", fromPR.ID, "to", toPR.ID, "err", err)
	}
}

func (s *Service) askAboutPROverlap(ctx context.Context, projectID int64, prA, prB *PullRequest, dec *proverlap.ReconcileDecision, pushedStack bool) int64 {
	ownerID, err := s.projectFallbackRunnerOwner(ctx, projectID, "")
	if err != nil || ownerID == 0 {
		owners := s.userIDsWhere(ctx, `SELECT m.user_id FROM project_members m JOIN users u ON u.id = m.user_id
			WHERE m.project_id = ? AND m.role = 'owner' AND u.disabled = 0 ORDER BY m.user_id LIMIT 1`, projectID)
		if len(owners) == 0 {
			return 0
		}
		ownerID = owners[0]
	}
	u, err := s.userByID(ctx, s.db.R, ownerID)
	if err != nil || u.Disabled {
		return 0
	}
	projectKey := ""
	if p, err := s.projectByID(ctx, s.db.R, projectID); err == nil {
		projectKey = p.Key
	}
	question := fmt.Sprintf("How should overlapping PRs #%d and #%d in %s be reconciled?", prA.Number, prB.Number, prA.Repo)
	choices := []Choice{
		{Label: overlapChoiceClearHold},
		{Label: overlapChoiceKeepHeld},
	}
	if pushedStack {
		question = fmt.Sprintf("Child PR carries merged commits on shared base for #%d & #%d in %s; retry retargeting or keep held?", prA.Number, prB.Number, prA.Repo)
		choices = []Choice{
			{Label: overlapChoiceRetryRetarget},
			{Label: overlapChoiceKeepHeld},
		}
	}
	body := excerpt(proverlap.FormatEscalationBody(dec, prToSummary(prA), prToSummary(prB), "awaiting human architectural decision"), prOverlapMaxRequestBody)
	in := RequestInput{
		Project:   projectKey,
		Kind:      RequestQuestion,
		Title:     fmt.Sprintf("%s#%d & #%d: overlapping PRs need architectural decision", prA.Repo, prA.Number, prB.Number),
		Body:      body,
		Questions: []Question{{Question: question, Choices: choices}},
		Followup:  "never",
	}
	req, _, err := s.CreateRequest(ctx, &Actor{User: u, Agent: "waypoint/pr-reconcile"}, in)
	if err != nil {
		s.log.WarnContext(ctx, "create PR overlap escalation request", "repo", prA.Repo, "pr_a", prA.Number, "pr_b", prB.Number, "err", err)
		return 0
	}
	if req == nil {
		return 0
	}
	return req.ID
}
