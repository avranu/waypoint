package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

const (
	// EvPROverlapDetected is emitted when Waypoint detects two unstacked open
	// or draft pull requests that overlap in files, hunks, or explicit issue
	// relations (WP-2565).
	EvPROverlapDetected = "pr.overlap_detected"
	// EvPRReconciled is emitted when proactive PR overlap reconciliation
	// applies a decision (stack, consolidate, keep_separate, escalate)
	// or changes state (WP-2565).
	EvPRReconciled = "pr.reconciled"

	prReconcileSource           = "pr_reconcile"
	prReconcileTimeout          = 3600
	prReconcileWorkTimeout      = 2700
	prReconcileMaxAttempts      = 3
	prReconcileApplyMaxAttempts = 5
	prReconcileRetryDelay       = 10 * time.Minute
	prReconcileDiffTimeout      = 15 * time.Second
	prOverlapMaxIssues          = 5
	prOverlapMaxGoals           = 8
	prOverlapMaxDecisions       = 6
	prOverlapMaxRequestBody     = 32000
)

// prOverlapDecisionSchema is registered in llmSchemas (schema_strict_test.go)
// so TestEverySchemaSentToModelsIsStrictValid walks it.
var prOverlapDecisionSchema = proverlap.DecisionSchemaMap()

const prOverlapCols = `id, forge_id, repo, base_ref, low_pr_id, high_pr_id, low_head_sha, high_head_sha,
	status, stage, severity, reasons_json, shared_files_json, conflict_files_json, relations_json,
	suggested_parent_pr_id, target_pr_id, runner_job_id, action, parent_pr_id, child_pr_id,
	keep_pr_id, close_pr_id, decision_json, context_summary, outcome_note, request_id,
	attempts, next_retry_at, created_at, updated_at, resolved_at`

type prOverlapRow struct {
	proverlap.Record
}

func scanPROverlap(sc interface{ Scan(...any) error }) (*prOverlapRow, error) {
	var r prOverlapRow
	var reasonsRaw, sharedRaw, conflictRaw, relsRaw, decRaw string
	var suggestedParent, targetPR, jobID, parentPR, childPR, keepPR, closePR, reqID sql.NullInt64
	var nextRetry, resolvedAt sql.NullInt64
	var createdAt, updatedAt int64
	err := sc.Scan(
		&r.ID, &r.ForgeID, &r.Repo, &r.BaseRef, &r.LowPRID, &r.HighPRID, &r.LowHeadSHA, &r.HighHeadSHA,
		&r.Status, &r.Stage, &r.Severity, &reasonsRaw, &sharedRaw, &conflictRaw, &relsRaw,
		&suggestedParent, &targetPR, &jobID, &r.Action, &parentPR, &childPR,
		&keepPR, &closePR, &decRaw, &r.ContextSummary, &r.OutcomeNote, &reqID,
		&r.Attempts, &nextRetry, &createdAt, &updatedAt, &resolvedAt,
	)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(reasonsRaw), &r.Reasons)
	_ = json.Unmarshal([]byte(sharedRaw), &r.SharedFiles)
	_ = json.Unmarshal([]byte(conflictRaw), &r.ConflictFiles)
	_ = json.Unmarshal([]byte(relsRaw), &r.Relations)
	if decRaw != "" {
		var d proverlap.ReconcileDecision
		if json.Unmarshal([]byte(decRaw), &d) == nil {
			r.Decision = &d
		}
	}
	r.SuggestedParentPRID = suggestedParent.Int64
	r.TargetPRID = targetPR.Int64
	r.RunnerJobID = jobID.Int64
	r.ParentPRID = parentPR.Int64
	r.ChildPRID = childPR.Int64
	r.KeepPRID = keepPR.Int64
	r.ClosePRID = closePR.Int64
	r.RequestID = reqID.Int64
	r.CreatedAt = msTime(createdAt)
	r.UpdatedAt = msTime(updatedAt)
	if nextRetry.Valid {
		t := msTime(nextRetry.Int64)
		r.NextRetryAt = &t
	}
	if resolvedAt.Valid {
		t := msTime(resolvedAt.Int64)
		r.ResolvedAt = &t
	}
	return &r, nil
}

func maxAttemptsForStage(stage string) int {
	if stage == proverlap.StageApply || stage == proverlap.StageRetarget {
		return prReconcileApplyMaxAttempts
	}
	return prReconcileMaxAttempts
}

// prOverlapSweepBatch is how many rows one page of a periodic overlap sweep reads.
const prOverlapSweepBatch = 100

// runnerJobTerminal reports whether a runner_jobs.state value is a final state
// (done, failed, cancelled, expired, etc. — anything other than queued/running).
func runnerJobTerminal(state string) bool {
	return state != "" && state != "queued" && state != "running"
}

// overlapHoldsPushedStack reports whether r records a Stage-2 stack push whose
// forge retarget has not landed: the child already carries the parent's merged
// commits while it still targets the shared base. Such a row is always in
// StageRetarget, either still retrying (applying) or handed to a person
// (needs_person), and it must keep holding the child from auto-merging until the
// child is stacked, either pull request ends, or a person dismisses it. No
// automatic path may reset, resolve, or fail it: new commits, changed overlap
// signals, and a parent that moved to another base all leave the child just as
// unsafe to merge.
func overlapHoldsPushedStack(r *prOverlapRow) bool {
	return r != nil && r.Stage == proverlap.StageRetarget &&
		(r.Status == proverlap.StatusApplying || r.Status == proverlap.StatusNeedsPerson)
}

// overlapStackPair returns the parent and child pull requests an overlap row
// names, or nils when the row does not name exactly this pair.
func overlapStackPair(r *prOverlapRow, prA, prB *PullRequest) (parent, child *PullRequest) {
	switch {
	case r.ParentPRID == prA.ID && r.ChildPRID == prB.ID:
		return prA, prB
	case r.ParentPRID == prB.ID && r.ChildPRID == prA.ID:
		return prB, prA
	}
	return nil, nil
}

func overlapRelationKey(r proverlap.RelationSignal) string {
	return fmt.Sprintf("%s|%s|%d|%d|%s|%s", r.Kind, r.Subkind, r.SourcePRID, r.TargetPRID, r.SourceIssue, r.TargetIssue)
}

// hasNewOverlapRelation reports whether now holds a relation (kind, direction,
// and the issues and pull requests it joins) that was not recorded in before. A
// replaced or reversed relation is new even when the count is unchanged.
func hasNewOverlapRelation(now, before []proverlap.RelationSignal) bool {
	seen := make(map[string]bool, len(before))
	for _, r := range before {
		seen[overlapRelationKey(r)] = true
	}
	for _, r := range now {
		if !seen[overlapRelationKey(r)] {
			return true
		}
	}
	return false
}

// sameOverlapRelations reports whether a and b hold the same set of relations.
func sameOverlapRelations(a, b []proverlap.RelationSignal) bool {
	return !hasNewOverlapRelation(a, b) && !hasNewOverlapRelation(b, a)
}

// ListPROverlaps returns recorded overlap/reconciliation records involving prID.
func (s *Service) ListPROverlaps(ctx context.Context, actor *Actor, prID int64) ([]*PROverlap, error) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if _, err := s.prAuthority(ctx, actor, pr, RoleViewer); err != nil {
		return nil, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps
		WHERE low_pr_id = ? OR high_pr_id = ?
		ORDER BY updated_at DESC, id DESC`, prID, prID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*PROverlap{}
	for rows.Next() {
		r, err := scanPROverlap(rows)
		if err != nil {
			return nil, err
		}
		s.populateOverlapNumbers(ctx, &r.Record)
		out = append(out, &r.Record)
	}
	return out, rows.Err()
}

// GetPROverlap returns one overlap/reconciliation record by id.
func (s *Service) GetPROverlap(ctx context.Context, actor *Actor, id int64) (*PROverlap, error) {
	r, err := s.prOverlapByID(ctx, s.db.R, id)
	if err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, r.LowPRID)
	if err != nil {
		return nil, err
	}
	if _, err := s.prAuthority(ctx, actor, pr, RoleViewer); err != nil {
		return nil, err
	}
	s.populateOverlapNumbers(ctx, &r.Record)
	return &r.Record, nil
}

// TriggerPROverlapCheck runs immediate overlap detection and reconciliation
// dispatch for prID. Requires RoleEditor on an attached project.
func (s *Service) TriggerPROverlapCheck(ctx context.Context, actor *Actor, prID int64) ([]*PROverlap, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if _, err := s.mayEditPRIn(ctx, actor, pr); err != nil {
		return nil, err
	}
	if _, err := s.detectPROverlaps(ctx, prID, nil, true); err != nil {
		return nil, err
	}
	return s.ListPROverlaps(ctx, actor, prID)
}

// DismissPROverlap marks an overlap record dismissed, cancelling any queued or
// running reconciliation job and unblocking babysitters and merges on both PRs.
func (s *Service) DismissPROverlap(ctx context.Context, actor *Actor, id int64, note string) (*PROverlap, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	r, err := s.prOverlapByID(ctx, s.db.R, id)
	if err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, r.LowPRID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return nil, err
	}
	cleanNote := strings.TrimSpace(excerpt(note, 500))
	if cleanNote == "" {
		cleanNote = "dismissed by " + actorName(actor)
	}
	now := s.nowMS()
	var cancelJobID int64
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prOverlapByID(ctx, t, id)
		if err != nil {
			return err
		}
		if proverlap.IsActive(cur.Status) && cur.RunnerJobID != 0 {
			cancelJobID = cur.RunnerJobID
		}
		_, err = t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE id = ?`,
			proverlap.StatusDismissed, cleanNote, now, now, id)
		if err != nil {
			return err
		}
		t.audit(AuditEntry{
			Action: "pr.reconcile", Category: AuditControl, ProjectID: projectID,
			TargetType: "pr", TargetID: pr.ID, Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
			URL: pr.URL, Detail: fmt.Sprintf("dismissed PR overlap #%d: %s", id, cleanNote),
		})
		t.emit(&Event{Kind: EvPRReconciled, ProjectID: projectID, New: proverlap.StatusDismissed,
			Data: map[string]any{"overlap_id": id, "low_pr_id": cur.LowPRID, "high_pr_id": cur.HighPRID}})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cancelJobID != 0 {
		s.cancelStepJob(context.WithoutCancel(ctx), cancelJobID, "PR overlap reconciliation dismissed: "+cleanNote)
	}
	s.nudgeBabysit(r.LowPRID, false)
	s.nudgeBabysit(r.HighPRID, false)
	return s.GetPROverlap(ctx, actor, id)
}

func (s *Service) prOverlapByID(ctx context.Context, q queryer, id int64) (*prOverlapRow, error) {
	r, err := scanPROverlap(q.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("PR overlap")
	}
	return r, err
}

func (s *Service) populateOverlapNumbers(ctx context.Context, rec *proverlap.Record) {
	if rec == nil {
		return
	}
	if pr, err := s.prByID(ctx, s.db.R, rec.LowPRID); err == nil {
		rec.LowPRNumber = pr.Number
	}
	if pr, err := s.prByID(ctx, s.db.R, rec.HighPRID); err == nil {
		rec.HighPRNumber = pr.Number
	}
}

// onPROverlapEvent reacts to PR lifecycle/base/push events and issue link or
// relation/parent changes by proactively checking for unstacked overlapping PRs
// and clearing overlaps that no longer apply.
func (s *Service) onPROverlapEvent(ctx context.Context, e *Event) {
	if e == nil {
		return
	}
	switch e.Kind {
	case EvPRActivity:
		switch e.New {
		case "opened", "reopened", "pushed", "ready", "edited", "closed", "merged", "superseded", "unsuperseded":
		default:
			return
		}
		prID := dataInt(e, "pr_id")
		if prID == 0 {
			return
		}
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() {
			if _, err := s.DetectPROverlaps(bg, prID); err != nil && readFault(err) {
				s.log.WarnContext(bg, "proactive PR overlap check failed", "pr", prID, "err", err)
			}
		})
	case EvIssueLinked:
		if e.IssueID == 0 {
			return
		}
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() {
			s.detectOverlapsForIssue(bg, e.IssueID)
		})
	case EvIssueUpdated:
		if e.IssueID == 0 || (e.Field != "relation" && e.Field != "parent") {
			return
		}
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() {
			s.detectOverlapsForIssue(bg, e.IssueID)
		})
	}
}

func (s *Service) detectOverlapsForIssue(ctx context.Context, issueID int64) {
	prIDs := s.openPRIDsForIssue(ctx, issueID)
	for _, prID := range prIDs {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.DetectPROverlaps(ctx, prID); err != nil && readFault(err) {
			s.log.WarnContext(ctx, "proactive PR overlap check for issue", "issue", issueID, "pr", prID, "err", err)
		}
	}
}

func (s *Service) openPRIDsForIssue(ctx context.Context, issueID int64) []int64 {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT pr.id
		FROM external_links el
		JOIN pull_requests pr ON (
			pr.url = el.url
			OR (el.repo != '' AND el.number > 0 AND pr.repo = el.repo COLLATE NOCASE AND pr.number = el.number)
		)
		WHERE el.issue_id = ? AND el.kind = 'pull'
		  AND pr.state IN ('open', 'draft')
		  AND pr.outside = 0
		  AND pr.superseded_at IS NULL`, issueID)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// activePROverlapFor returns an overlap record that currently has an active
// reconciliation runner job (runner_job_id IS NOT NULL) involving prID whose
// other PR is still live (open/draft, not outside, not superseded). Requiring
// runner_job_id IS NOT NULL prevents a deferred StageApply row waiting on a
// running babysit round from deadlocking that round or other dispatches.
func (s *Service) activePROverlapFor(ctx context.Context, prID int64) (*proverlap.Record, int) {
	var overlapID int64
	var otherNum int
	err := s.db.R.QueryRowContext(ctx, `SELECT o.id, other.number FROM pr_overlaps o
		JOIN pull_requests other ON other.id = CASE WHEN o.low_pr_id = ? THEN o.high_pr_id ELSE o.low_pr_id END
		WHERE (o.low_pr_id = ? OR o.high_pr_id = ?)
		  AND o.runner_job_id IS NOT NULL
		  AND o.status IN (?, ?, ?)
		  AND other.state IN ('open', 'draft')
		  AND other.outside = 0
		  AND other.superseded_at IS NULL
		ORDER BY o.updated_at DESC, o.id DESC LIMIT 1`,
		prID, prID, prID,
		proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying).Scan(&overlapID, &otherNum)
	if err != nil {
		return nil, 0
	}
	r, err := s.prOverlapByID(ctx, s.db.R, overlapID)
	if err != nil {
		return nil, 0
	}
	return &r.Record, otherNum
}

// mergeOverlapHold reports whether an active reconciliation, pending Stage-2
// apply/retarget, or needs_person overlap escalation holds pr from auto-merging.
//
// Invariants enforced directly in the query (so stale rows can never deadlock
// auto-merge even before background cleanup runs):
//   - The other PR must still be open/draft, non-outside, non-fork, and NOT superseded.
//   - StatusNeedsPerson and Stage-1 queued/running only hold while both PRs are
//     still unstacked on the same base branch.
//   - StatusApplying holds REGARDLESS of whether runner_job_id is NULL (covering
//     Stage-2 deferrals, retries, and StageRetarget retries so neither a closePR
//     in a pending consolidate nor a childPR with merged commits can auto-merge).
//     For ActionStack, StatusApplying holds both while unstacked (retarget pending
//     or slipped back) and while already stacked on each other (Stage 2 running).
//   - A pushed stack whose retarget is pending or was handed to a person
//     (overlapHoldsPushedStack) holds the child while it still targets the
//     recorded shared base, wherever the parent's base has moved since.
//   - A Stage-2 stack escalation (e.g. held protected-file changes) holds the
//     stacked child while it sits on the parent until a person resolves it.
//   - If the project opted out via NoPROverlapReconcile, no overlap holds merge.
//   - A needs_person hold is named ahead of an active reconciliation.
func (s *Service) mergeOverlapHold(ctx context.Context, pr *PullRequest) (string, error) {
	if !prEligibleForOverlap(pr) {
		return "", nil
	}
	if projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); err == nil && projectID != 0 {
		if proj, err := s.projectByID(ctx, s.db.R, projectID); err == nil && proj.Settings.NoPROverlapReconcile {
			return "", nil
		}
	}
	var status string
	var otherNum int
	err := s.db.R.QueryRowContext(ctx, `SELECT o.status, other.number FROM pr_overlaps o
		JOIN pull_requests other ON other.id = CASE WHEN o.low_pr_id = ? THEN o.high_pr_id ELSE o.low_pr_id END
		WHERE (o.low_pr_id = ? OR o.high_pr_id = ?)
		  AND other.state IN ('open', 'draft')
		  AND other.outside = 0
		  AND other.superseded_at IS NULL
		  AND (other.head_repo = '' OR other.head_repo = other.repo COLLATE NOCASE)
		  AND (
		      (
		          o.status = ?
		          AND (
		              (other.base_ref = ? AND other.base_ref != '' AND other.base_ref != ? AND ? != other.head_ref)
		              OR (o.action = ? AND (other.base_ref = ? OR ? = other.head_ref))
		          )
		      )
		      OR (
		          (
		              (o.runner_job_id IS NOT NULL AND o.status IN (?, ?))
		              OR o.status = ?
		          )
		          AND other.base_ref = ?
		          AND other.base_ref != ''
		          AND other.base_ref != ?
		          AND ? != other.head_ref
		      )
		      OR (
		          o.stage = ? AND o.status IN (?, ?)
		          AND o.child_pr_id = ?
		          AND o.base_ref = ?
		          AND ? != other.head_ref
		      )
		      OR (
		          o.stage = ? AND o.status = ? AND o.action = ?
		          AND o.child_pr_id = ?
		          AND ? = other.head_ref
		      )
		  )
		ORDER BY o.status = ? DESC, o.updated_at DESC, o.id DESC LIMIT 1`,
		pr.ID, pr.ID, pr.ID,
		proverlap.StatusApplying,
		pr.BaseRef, pr.HeadRef, pr.BaseRef,
		proverlap.ActionStack, pr.HeadRef, pr.BaseRef,
		proverlap.StatusQueued, proverlap.StatusRunning,
		proverlap.StatusNeedsPerson,
		pr.BaseRef, pr.HeadRef, pr.BaseRef,
		proverlap.StageRetarget, proverlap.StatusApplying, proverlap.StatusNeedsPerson,
		pr.ID, pr.BaseRef, pr.BaseRef,
		proverlap.StageApply, proverlap.StatusNeedsPerson, proverlap.ActionStack,
		pr.ID, pr.BaseRef,
		proverlap.StatusNeedsPerson).Scan(&status, &otherNum)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if status == proverlap.StatusNeedsPerson {
		return fmt.Sprintf("PR overlap with #%d needs a person's decision", otherNum), nil
	}
	return fmt.Sprintf("waiting for PR overlap reconciliation with #%d", otherNum), nil
}

// reconcileJobLiveSessionQ reports whether queued pr_reconcile jobID is a push
// job (StageApply) whose target PR currently has a live interactive session.
func (s *Service) reconcileJobLiveSessionQ(ctx context.Context, q kernel.Queryer, jobID int64) (int64, bool) {
	var targetPRID int64
	var stage string
	err := q.QueryRowContext(ctx, `SELECT coalesce(target_pr_id, 0), stage FROM pr_overlaps
		WHERE runner_job_id = ? AND status IN (?, ?, ?)`,
		jobID, proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying).Scan(&targetPRID, &stage)
	if err != nil || targetPRID == 0 || stage != proverlap.StageApply {
		return 0, false
	}
	pr, err := s.prByID(ctx, q, targetPRID)
	if err != nil {
		return 0, false
	}
	if _, active := s.liveSessionOnPRQ(ctx, q, nil, pr); active {
		return pr.ID, true
	}
	return 0, false
}

// resolveStaleOverlapsForPR resolves any non-final overlap rows involving pr
// that are no longer valid because either PR ended/was superseded, the PRs are
// now stacked on each other (except an active Stage-2 ActionStack apply), or
// they no longer target the same base branch. Any cancelled runner job is
// aborted immediately and both PRs' babysitters are nudged.
func (s *Service) resolveStaleOverlapsForPR(ctx context.Context, pr *PullRequest) {
	if pr == nil {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps
		WHERE (low_pr_id = ? OR high_pr_id = ?)
		  AND status IN (?, ?, ?, ?, ?)`,
		pr.ID, pr.ID,
		proverlap.StatusDetected, proverlap.StatusQueued, proverlap.StatusRunning,
		proverlap.StatusApplying, proverlap.StatusNeedsPerson)
	if err != nil {
		return
	}
	var list []*prOverlapRow
	for rows.Next() {
		if r, serr := scanPROverlap(rows); serr == nil {
			list = append(list, r)
		}
	}
	_ = rows.Close()
	for _, r := range list {
		if ctx.Err() != nil {
			return
		}
		s.reconcileStaleOverlapRow(ctx, r)
	}
}

// resolveStaleOverlapsSweep cleans up every non-final overlap row whose pull
// requests are no longer a live, unstacked pair on one base. The staleness test
// runs in SQL and the scan pages by id, so rows that need nothing (long-lived
// needs_person escalations, rows waiting out a retry window, a Stage-2 stack
// apply on an already stacked child) can never fill the window and keep a stale
// row from being reached, however many of them there are.
func (s *Service) resolveStaleOverlapsSweep(ctx context.Context) {
	var afterID int64
	for ctx.Err() == nil {
		rows, err := s.db.R.QueryContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps
			WHERE status IN (?, ?, ?, ?, ?)
			  AND id > ?
			  AND NOT EXISTS (
			      SELECT 1 FROM pull_requests a, pull_requests b
			      WHERE a.id = pr_overlaps.low_pr_id AND b.id = pr_overlaps.high_pr_id
			        AND a.state IN ('open', 'draft') AND b.state IN ('open', 'draft')
			        AND a.outside = 0 AND b.outside = 0
			        AND a.superseded_at IS NULL AND b.superseded_at IS NULL
			        AND a.base_ref != '' AND a.head_ref != ''
			        AND b.base_ref != '' AND b.head_ref != ''
			        AND (a.head_repo = '' OR a.head_repo = a.repo COLLATE NOCASE)
			        AND (b.head_repo = '' OR b.head_repo = b.repo COLLATE NOCASE)
			        AND a.base_ref = b.base_ref
			        AND a.base_ref != b.head_ref AND b.base_ref != a.head_ref
			  )
			ORDER BY id
			LIMIT ?`,
			proverlap.StatusDetected, proverlap.StatusQueued, proverlap.StatusRunning,
			proverlap.StatusApplying, proverlap.StatusNeedsPerson,
			afterID, prOverlapSweepBatch)
		if err != nil {
			return
		}
		var list []*prOverlapRow
		n := 0
		for rows.Next() {
			n++
			r, serr := scanPROverlap(rows)
			if serr != nil {
				// An unreadable row can't be paged past by its id: stop here
				// and let the next sweep try again.
				_ = rows.Close()
				s.log.WarnContext(ctx, "read PR overlap in stale sweep", "err", serr)
				return
			}
			afterID = r.ID
			list = append(list, r)
		}
		_ = rows.Close()
		for _, r := range list {
			if ctx.Err() != nil {
				return
			}
			s.reconcileStaleOverlapRow(ctx, r)
		}
		if n < prOverlapSweepBatch {
			return
		}
	}
}

func (s *Service) reconcileStaleOverlapRow(ctx context.Context, r *prOverlapRow) {
	if r == nil {
		return
	}
	unlock := s.overlapLocks.lock(r.ID)
	defer unlock()
	fresh, err := s.prOverlapByID(ctx, s.db.R, r.ID)
	if err != nil {
		return
	}
	if proverlap.IsTerminal(fresh.Status) && fresh.Status != proverlap.StatusNeedsPerson {
		return
	}
	prA, errA := s.prByID(ctx, s.db.R, fresh.LowPRID)
	prB, errB := s.prByID(ctx, s.db.R, fresh.HighPRID)
	if errA != nil || errB != nil || !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "one or both pull requests are no longer open/eligible")
		return
	}
	if overlapHoldsPushedStack(fresh) {
		s.reconcileStalePushedStackLocked(ctx, fresh, prA, prB)
		return
	}
	stacked := (prA.HeadRef != "" && prB.BaseRef == prA.HeadRef) || (prB.HeadRef != "" && prA.BaseRef == prB.HeadRef)
	if stacked {
		if fresh.Action == proverlap.ActionStack {
			if fresh.Status == proverlap.StatusApplying {
				// StageApply for ActionStack runs on an already-retargeted child PR.
				return
			}
			if fresh.Status == proverlap.StatusNeedsPerson && fresh.Stage == proverlap.StageApply {
				// Stage-2 protected-file escalation on an already-stacked child stays
				// held until a person dismisses it or either pull request ends.
				if parent, child := overlapStackPair(fresh, prA, prB); parent != nil && child != nil && child.BaseRef == parent.HeadRef {
					return
				}
			}
		}
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests are now stacked")
		return
	}
	if prA.BaseRef != prB.BaseRef {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests no longer target the same base branch")
		return
	}
}

// pushedStackStillHeld reports whether child, which Stage 2 merged parent into,
// still sits where that is unsafe to merge: not stacked on parent, and targeting
// either the shared base the overlap was recorded on or whatever base parent
// targets now (both moved together). Which way the two are stacked matters: a
// parent stacked onto the child leaves the child at the bottom, on the shared
// base, free to merge the parent's commits there.
func pushedStackStillHeld(r *prOverlapRow, parent, child *PullRequest) bool {
	if child.BaseRef == parent.HeadRef {
		return false
	}
	return child.BaseRef == r.BaseRef || child.BaseRef == parent.BaseRef
}

// reconcileStalePushedStackLocked is reconcileStaleOverlapRow for a pushed-stack
// row (overlapHoldsPushedStack) between two still eligible pull requests. The
// row ends only when the child is stacked on the parent (the retarget it waited
// for is done) or has left the shared base by itself; a parent that moved to
// another base, or onto the child, leaves the pending retarget or the person it
// was handed to as the fix, and the row holding. The caller holds the overlap
// lock.
func (s *Service) reconcileStalePushedStackLocked(ctx context.Context, fresh *prOverlapRow, prA, prB *PullRequest) {
	parent, child := overlapStackPair(fresh, prA, prB)
	if parent == nil || child == nil {
		// The record lost which is stacked on which: hold while either could
		// be the child carrying the other's commits.
		if pushedStackStillHeld(fresh, prA, prB) || pushedStackStillHeld(fresh, prB, prA) {
			return
		}
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests no longer target the same base branch")
		return
	}
	switch {
	case child.BaseRef == parent.HeadRef:
		if fresh.Status == proverlap.StatusApplying {
			// The base retarget we were waiting to retry has already taken effect.
			s.finalizeRetargetAlreadyDoneLocked(ctx, fresh, parent, child)
			return
		}
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests are now stacked")
	case pushedStackStillHeld(fresh, parent, child):
	default:
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests no longer target the same base branch")
	}
}

// resolveOverlapPairIfNoLongerOverlapping clears an existing non-final overlap
// row (and cancels any queued/running job) when fresh file lists confirm two
// same-base PRs no longer share overlapping files, conflicts, or relations.
func (s *Service) resolveOverlapPairIfNoLongerOverlapping(ctx context.Context, lowID, highID int64, reason string) {
	cur, err := scanPROverlap(s.db.R.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps
		WHERE low_pr_id = ? AND high_pr_id = ?
		  AND status IN (?, ?, ?, ?, ?)`,
		lowID, highID,
		proverlap.StatusDetected, proverlap.StatusQueued, proverlap.StatusRunning,
		proverlap.StatusApplying, proverlap.StatusNeedsPerson))
	if err != nil {
		return
	}
	unlock := s.overlapLocks.lock(cur.ID)
	defer unlock()
	fresh, err := s.prOverlapByID(ctx, s.db.R, cur.ID)
	if err != nil {
		return
	}
	// Do not drop a post-push StageRetarget row, retrying or escalated: Stage 2
	// already pushed merged commits to childPR and only the forge EditPRBase
	// retarget remains.
	if overlapHoldsPushedStack(fresh) {
		return
	}
	s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, lowID, highID, reason)
}

func (s *Service) resolveOverlapAndCancelJobLocked(ctx context.Context, overlapID, lowPRID, highPRID int64, note string) {
	now := s.nowMS()
	var cancelJobID int64
	var resolved bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		cur, err := s.prOverlapByID(ctx, t, overlapID)
		if err != nil {
			return err
		}
		if proverlap.IsTerminal(cur.Status) && cur.Status != proverlap.StatusNeedsPerson {
			return nil
		}
		if proverlap.IsActive(cur.Status) && cur.RunnerJobID != 0 {
			cancelJobID = cur.RunnerJobID
		}
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE id = ? AND status IN (?, ?, ?, ?, ?)`,
			proverlap.StatusResolved, excerpt(note, 500), now, now, overlapID,
			proverlap.StatusDetected, proverlap.StatusQueued, proverlap.StatusRunning,
			proverlap.StatusApplying, proverlap.StatusNeedsPerson)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			resolved = true
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "resolve stale PR overlap", "overlap", overlapID, "err", err)
		return
	}
	if cancelJobID != 0 {
		s.cancelStepJob(context.WithoutCancel(ctx), cancelJobID, "PR overlap no longer applies: "+note)
	}
	if resolved {
		s.nudgeBabysit(lowPRID, false)
		s.nudgeBabysit(highPRID, false)
	}
}

// CheckPROverlaps is a periodic background sweep that:
//  1. Recovers any active overlap whose runner_job already finished (missed event / restart).
//  2. Cleans up stale overlaps whose PRs ended, were superseded, stacked, or retargeted.
//  3. Scans open/draft PRs in repos with >=2 open/draft PRs on the same base
//     (deduplicating unordered pairs and skipping unchanged heads without forge calls).
//  4. Retries pending detected/assess, applying/apply, and applying/retarget
//     overlaps whose retry window elapsed (dispatch fails any exhausted applying/apply
//     row; exhausted retarget rows are escalated to needs_person by the retry
//     itself so the child keeps its merge hold).
func (s *Service) CheckPROverlaps(ctx context.Context) {
	// 1. Recover any active overlap whose runner job already ended (done, failed,
	// cancelled, expired — any state other than queued/running).
	fRows, err := s.db.R.QueryContext(ctx, `SELECT o.runner_job_id FROM pr_overlaps o
		JOIN runner_jobs j ON j.id = o.runner_job_id
		WHERE o.runner_job_id IS NOT NULL
		  AND o.status IN (?, ?, ?)
		  AND j.state NOT IN ('queued', 'running')
		LIMIT 50`, proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying)
	if err == nil {
		var doneJobs []int64
		for fRows.Next() {
			var jid int64
			if fRows.Scan(&jid) == nil {
				doneJobs = append(doneJobs, jid)
			}
		}
		_ = fRows.Close()
		for _, jid := range doneJobs {
			if ctx.Err() != nil {
				return
			}
			s.handleReconcileJobFinished(ctx, jid)
		}
	}

	// 2. Clean up stale overlaps (closed/merged/superseded/stacked/retargeted).
	s.resolveStaleOverlapsSweep(ctx)

	// 3. Scan open/draft PRs in repos that currently have >=2 open/draft PRs on the same base.
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id FROM pull_requests p
		WHERE p.state IN ('open', 'draft')
		  AND p.outside = 0 AND p.superseded_at IS NULL
		  AND p.base_ref != '' AND p.head_ref != ''
		  AND (p.head_repo = '' OR p.head_repo = p.repo COLLATE NOCASE)
		  AND EXISTS (
		      SELECT 1 FROM pull_requests o
		      WHERE o.forge_id = p.forge_id AND o.repo = p.repo COLLATE NOCASE
		        AND o.base_ref = p.base_ref AND o.id != p.id
		        AND o.state IN ('open', 'draft') AND o.outside = 0 AND o.superseded_at IS NULL
		        AND (o.head_repo = '' OR o.head_repo = o.repo COLLATE NOCASE)
		  )
		ORDER BY p.updated_at DESC
		LIMIT 100`)
	if err != nil {
		s.log.WarnContext(ctx, "sweep PR overlaps", "err", err)
		return
	}
	var prIDs []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			prIDs = append(prIDs, id)
		}
	}
	_ = rows.Close()
	seenPairs := map[[2]int64]bool{}
	for _, id := range prIDs {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.detectPROverlaps(ctx, id, seenPairs, false); err != nil && readFault(err) {
			s.log.WarnContext(ctx, "sweep detect PR overlaps", "pr", id, "err", err)
		}
	}

	// 4. Retry pending detected/assess, applying/apply, and applying/retarget
	// overlaps whose retry window elapsed. Dispatch handles exhaustion under the
	// overlap lock with a CAS: exhausted apply-stage rows are failed (so they cannot
	// hold auto-merge indefinitely), while retarget rows escalate to needs_person
	// because Stage 2 already pushed merged commits to the child.
	// Paged by id for the same reason as the stale sweep: a row dispatch leaves
	// untouched (its project is paused, say) must not keep later rows waiting.
	now := s.nowMS()
	var afterID int64
	for ctx.Err() == nil {
		pRows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pr_overlaps
			WHERE runner_job_id IS NULL
			  AND id > ?
			  AND (
			      (status = ? AND stage = ? AND attempts < ?)
			      OR (status = ? AND stage = ?)
			      OR (status = ? AND stage = ?)
			  )
			  AND (next_retry_at IS NULL OR next_retry_at <= ?)
			ORDER BY id
			LIMIT ?`,
			afterID,
			proverlap.StatusDetected, proverlap.StageAssess, prReconcileMaxAttempts,
			proverlap.StatusApplying, proverlap.StageApply,
			proverlap.StatusApplying, proverlap.StageRetarget,
			now, prOverlapSweepBatch)
		if err != nil {
			return
		}
		var pendingIDs []int64
		for pRows.Next() {
			var id int64
			if pRows.Scan(&id) != nil {
				_ = pRows.Close()
				return
			}
			pendingIDs = append(pendingIDs, id)
			afterID = id
		}
		_ = pRows.Close()
		for _, id := range pendingIDs {
			if ctx.Err() != nil {
				return
			}
			if err := s.dispatchPROverlapReconcile(ctx, id); err != nil && readFault(err) {
				s.log.WarnContext(ctx, "retry PR overlap reconciliation", "overlap", id, "err", err)
			}
		}
		if len(pendingIDs) < prOverlapSweepBatch {
			return
		}
	}
}
