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

func overlapIsRetargetStage(stage string) bool {
	return stage == proverlap.StageRetarget || stage == proverlap.StageHeldRetarget
}

func maxAttemptsForStage(stage string) int {
	if stage == proverlap.StageApply || overlapIsRetargetStage(stage) {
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
// StageRetarget or StageHeldRetarget, either still retrying (applying) or
// handed to a person (needs_person), and it must keep holding the child from
// auto-merging until the child is stacked, either pull request ends, or a
// person dismisses it. No automatic path may reset, resolve, or fail it: new
// commits, changed overlap signals, and a parent that moved to another base all
// leave the child just as unsafe to merge.
func overlapHoldsPushedStack(r *prOverlapRow) bool {
	return r != nil && overlapIsRetargetStage(r.Stage) &&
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

// ListPROverlaps returns recorded overlap/reconciliation records involving prID,
// filtered to what actor is permitted to see.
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
		s.sanitizeOverlapForViewer(ctx, actor, pr, &r.Record)
		out = append(out, &r.Record)
	}
	return out, rows.Err()
}

// GetPROverlap returns one overlap/reconciliation record by id, filtered to
// what actor is permitted to see.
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
	s.sanitizeOverlapForViewer(ctx, actor, pr, &r.Record)
	return &r.Record, nil
}

// filterOverlapRelationsForActor drops any relation whose source or target
// issue is a hidden draft, belongs to a project actor cannot view, or (when
// requiredProjectID != 0) belongs to a different project.
func (s *Service) filterOverlapRelationsForActor(ctx context.Context, actor *Actor, requiredProjectID int64, rels []proverlap.RelationSignal) []proverlap.RelationSignal {
	if len(rels) == 0 || actor == nil {
		return nil
	}
	cache := map[string]bool{}
	canSee := func(key string) bool {
		if key == "" {
			return false
		}
		if ok, seen := cache[key]; seen {
			return ok
		}
		id, err := s.resolveIssueID(ctx, s.db.R, key)
		if err != nil || id == 0 {
			cache[key] = false
			return false
		}
		is, err := s.issueByID(ctx, s.db.R, id, true)
		if err != nil || (is.Draft && actor.HidesDrafts()) {
			cache[key] = false
			return false
		}
		if requiredProjectID != 0 && is.ProjectID != requiredProjectID {
			cache[key] = false
			return false
		}
		pid := is.ProjectID
		ok := s.canReadProjectItem(ctx, actor, &pid)
		cache[key] = ok
		return ok
	}
	var out []proverlap.RelationSignal
	for _, rel := range rels {
		if canSee(rel.SourceIssue) && canSee(rel.TargetIssue) {
			out = append(out, rel)
		}
	}
	return out
}

// sanitizeOverlapForViewer strips cross-project issue relations actor cannot
// view and redacts LLM-derived summary/decision prose when actor lacks viewer
// access to the primary project that owns the repo's overlap context.
func (s *Service) sanitizeOverlapForViewer(ctx context.Context, actor *Actor, pr *PullRequest, rec *proverlap.Record) {
	if rec == nil {
		return
	}
	rec.Relations = s.filterOverlapRelationsForActor(ctx, actor, 0, rec.Relations)
	attachedPID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil || attachedPID == 0 || s.requireProjectRole(ctx, s.db.R, actor, attachedPID, RoleViewer) != nil {
		rec.ContextSummary = ""
		if rec.Decision != nil {
			cp := *rec.Decision
			cp.Summary = ""
			cp.GoalAlignment = ""
			cp.ArchitecturePlan = ""
			cp.NeedsHumanReason = ""
			rec.Decision = &cp
		}
	}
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
// running reconciliation job, closing any open escalation request, and
// unblocking babysitters and merges on both PRs. Only a person acting directly
// may dismiss an overlap: agents cannot clear human escalations or merge holds.
func (s *Service) DismissPROverlap(ctx context.Context, actor *Actor, id int64, note string) (*PROverlap, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	if err := actor.RequirePersonDirect("dismissing a PR overlap"); err != nil {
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
	var closeReqID int64
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prOverlapByID(ctx, t, id)
		if err != nil {
			return err
		}
		if proverlap.IsActive(cur.Status) && cur.RunnerJobID != 0 {
			cancelJobID = cur.RunnerJobID
		}
		if cur.RequestID != 0 {
			closeReqID = cur.RequestID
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
	if closeReqID != 0 {
		s.closeStaleRequest(context.WithoutCancel(ctx), closeReqID, "Closed automatically: PR overlap dismissed ("+cleanNote+").")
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
	case EvRequestUpdated:
		if stale, _ := e.Data["stale"].(bool); stale {
			return
		}
		reqID := dataInt(e, "request")
		state, _ := e.Data["state"].(string)
		if reqID == 0 || !overlapRequestResolvedState(state) {
			return
		}
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() {
			s.handleOverlapRequestResolved(bg, reqID, state)
		})
	}
}

func overlapRequestResolvedState(state string) bool {
	switch state {
	case RequestAnswered, RequestDismissed, RequestApproved, RequestApplied:
		return true
	default:
		return false
	}
}

// handleOverlapRequestResolved clears a needs_person overlap hold when a person
// answers, approves, or dismisses the linked escalation request in Waypoint.
func (s *Service) handleOverlapRequestResolved(ctx context.Context, reqID int64, state string) {
	if reqID == 0 || !overlapRequestResolvedState(state) {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pr_overlaps
		WHERE request_id = ? AND status = ?`, reqID, proverlap.StatusNeedsPerson)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return
	}

	var answer, note string
	var decidedBy sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(answer, ''), coalesce(note, ''), decided_by FROM requests WHERE id = ?`, reqID).Scan(&answer, &note, &decidedBy); err != nil || !decidedBy.Valid || decidedBy.Int64 == 0 {
		// Only a person's explicit decision (decided_by set) clears a needs_person
		// overlap hold; automatic/stale request closures must never drop a hold.
		return
	}
	summary := strings.TrimSpace(answer)
	if summary == "" {
		summary = strings.TrimSpace(note)
	}
	outcome := fmt.Sprintf("resolved via escalation request #%d (%s)", reqID, state)
	if summary != "" {
		outcome = fmt.Sprintf("resolved via escalation request #%d (%s): %s", reqID, state, excerpt(summary, 350))
	}

	now := s.nowMS()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		unlock := s.overlapLocks.lock(id)
		var lowID, highID int64
		var changed bool
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			cur, err := s.prOverlapByID(ctx, t, id)
			if err != nil {
				return err
			}
			if cur.Status != proverlap.StatusNeedsPerson || cur.RequestID != reqID {
				return nil
			}
			res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
				WHERE id = ? AND status = ? AND request_id = ?`,
				proverlap.StatusDismissed, excerpt(outcome, 500), now, now, id, proverlap.StatusNeedsPerson, reqID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed = true
				lowID, highID = cur.LowPRID, cur.HighPRID
				var projectID int64
				if pr, perr := s.prByID(ctx, t, cur.LowPRID); perr == nil {
					if pid, aerr := s.attachedProject(ctx, t, pr.ForgeID, pr.Repo); aerr == nil {
						projectID = pid
					}
					t.audit(AuditEntry{
						Action: "pr.reconcile", Category: AuditControl, ProjectID: projectID,
						TargetType: "pr", TargetID: pr.ID, Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
						URL: pr.URL, Actor: "pr overlap reconciliation",
						Detail: fmt.Sprintf("cleared PR overlap #%d: %s", id, excerpt(outcome, 200)),
					})
				}
				t.emit(&Event{Kind: EvPRReconciled, ProjectID: projectID, New: proverlap.StatusDismissed,
					Data: map[string]any{"overlap_id": id, "low_pr_id": cur.LowPRID, "high_pr_id": cur.HighPRID, "request_id": reqID}})
			}
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "resolve PR overlap from request update", "overlap", id, "request", reqID, "err", err)
		}
		unlock()
		if changed {
			s.nudgeBabysit(lowID, false)
			s.nudgeBabysit(highID, false)
		}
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

// overlapHoldReason is the single source of truth for whether overlap row r
// currently holds pr from auto-merging, given pr (already verified eligible)
// and its sibling PR other (which may be merged/closed).
//
// Keeping every hold rule in one Go function (paired directly with
// reconcileStaleOverlapRow) eliminates the multi-branch SQL/Go drift that
// previously dropped holds on Stage-2 partial protected-file escalations,
// Stage-2 clean escalations on stacked PRs, and pushed-stack retargets.
func overlapHoldReason(r *prOverlapRow, pr, other *PullRequest) string {
	if r == nil || !prEligibleForOverlap(pr) {
		return ""
	}
	otherRef := "another pull request"
	if other != nil && other.Number > 0 {
		otherRef = fmt.Sprintf("#%d", other.Number)
	}
	otherLive := prEligibleForOverlap(other)
	sameBase := otherLive &&
		pr.BaseRef != "" &&
		pr.BaseRef == other.BaseRef &&
		pr.BaseRef != other.HeadRef &&
		other.BaseRef != pr.HeadRef
	stacked := otherLive &&
		((pr.HeadRef != "" && other.BaseRef == pr.HeadRef) ||
			(other.HeadRef != "" && pr.BaseRef == other.HeadRef))

	switch r.Status {
	case proverlap.StatusNeedsPerson:
		switch r.Stage {
		case proverlap.StageApply:
			// Stage-2 escalation (held protected-file changes or incompatible
			// architecture on a stacked/consolidated PR):
			//  - The held target PR (child in stack, keep in consolidate) stays
			//    held unconditionally while open/eligible — even after the other
			//    PR merges and afterStackMerge retargets the child to main — until
			//    a person answers/dismisses the escalation request.
			//  - The sibling PR stays held while the target PR is open/eligible
			//    and they remain on the same base or stacked on each other.
			targetID := r.TargetPRID
			if targetID == 0 {
				targetID = r.ChildPRID
			}
			if targetID != 0 {
				if pr.ID == targetID {
					return fmt.Sprintf("PR overlap with %s needs a person's decision", otherRef)
				}
				if otherLive && (sameBase || stacked) {
					return fmt.Sprintf("PR overlap with %s needs a person's decision", otherRef)
				}
				return ""
			}
			if otherLive && (sameBase || stacked) {
				return fmt.Sprintf("PR overlap with %s needs a person's decision", otherRef)
			}
			return ""
		case proverlap.StageHeldRetarget:
			// Both unretargeted pushed commits AND held protected-file changes:
			// hold the child unconditionally while it is open/eligible.
			heldID := r.ChildPRID
			if heldID == 0 {
				heldID = r.TargetPRID
			}
			if heldID == 0 || pr.ID == heldID {
				return fmt.Sprintf("PR overlap with %s needs a person's decision", otherRef)
			}
			return ""
		case proverlap.StageRetarget:
			if !otherLive {
				return ""
			}
			parent, child := overlapStackPair(r, pr, other)
			if parent == nil || child == nil {
				if pushedStackStillHeld(r, other, pr) {
					return fmt.Sprintf("PR overlap with %s needs a person's decision", otherRef)
				}
				return ""
			}
			if child.ID == pr.ID && pushedStackStillHeld(r, parent, child) {
				return fmt.Sprintf("PR overlap with %s needs a person's decision", otherRef)
			}
			return ""
		default:
			if sameBase && (r.BaseRef == "" || pr.BaseRef == r.BaseRef) {
				return fmt.Sprintf("PR overlap with %s needs a person's decision", otherRef)
			}
			return ""
		}

	case proverlap.StatusApplying:
		switch r.Stage {
		case proverlap.StageHeldRetarget:
			heldID := r.ChildPRID
			if heldID == 0 {
				heldID = r.TargetPRID
			}
			if heldID == 0 || pr.ID == heldID {
				return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef)
			}
			return ""
		case proverlap.StageRetarget:
			if !otherLive {
				return ""
			}
			parent, child := overlapStackPair(r, pr, other)
			if parent == nil || child == nil {
				if pushedStackStillHeld(r, other, pr) {
					return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef)
				}
				return ""
			}
			if child.ID == pr.ID && pushedStackStillHeld(r, parent, child) {
				return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef)
			}
			return ""
		default:
			if !otherLive {
				return ""
			}
			if sameBase || (r.Action == proverlap.ActionStack && stacked) {
				return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef)
			}
			return ""
		}

	case proverlap.StatusQueued, proverlap.StatusRunning:
		if r.RunnerJobID != 0 && sameBase && (r.BaseRef == "" || pr.BaseRef == r.BaseRef) {
			return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef)
		}
		return ""
	}
	return ""
}

// mergeOverlapHold reports whether an active reconciliation, pending Stage-2
// apply/retarget, or needs_person overlap escalation holds pr from auto-merging.
// Every holding row involving pr is weighed in priority order (needs_person
// ahead of active reconciliation) using overlapHoldReason.
func (s *Service) mergeOverlapHold(ctx context.Context, pr *PullRequest) (string, error) {
	if !prEligibleForOverlap(pr) {
		return "", nil
	}
	if projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); err == nil && projectID != 0 {
		if proj, err := s.projectByID(ctx, s.db.R, projectID); err == nil && proj.Settings.NoPROverlapReconcile {
			return "", nil
		}
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps
		WHERE (low_pr_id = ? OR high_pr_id = ?)
		  AND status IN (?, ?, ?, ?)
		ORDER BY status = ? DESC, updated_at DESC, id DESC`,
		pr.ID, pr.ID,
		proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying, proverlap.StatusNeedsPerson,
		proverlap.StatusNeedsPerson)
	if err != nil {
		return "", err
	}
	var candidates []*prOverlapRow
	for rows.Next() {
		r, serr := scanPROverlap(rows)
		if serr != nil {
			_ = rows.Close()
			return "", serr
		}
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", err
	}
	_ = rows.Close()

	for _, r := range candidates {
		otherID := r.HighPRID
		if otherID == pr.ID {
			otherID = r.LowPRID
		}
		other, oerr := s.prByID(ctx, s.db.R, otherID)
		if oerr != nil {
			if errors.Is(oerr, ErrNotFound) || errors.Is(oerr, sql.ErrNoRows) {
				other = nil
			} else {
				return "", oerr
			}
		}
		if why := overlapHoldReason(r, pr, other); why != "" {
			return why, nil
		}
	}
	return "", nil
}

// reconcileJobLiveSessionQ reports whether queued pr_reconcile jobID is a push
// job (StageApply) whose target PR currently has a live interactive session,
// bounded by liveSessionDeferMax (30 minutes) so a busy session cannot stall
// the overlap push until the 24h job expiry.
func (s *Service) reconcileJobLiveSessionQ(ctx context.Context, q kernel.Queryer, jobID int64) (int64, bool) {
	var targetPRID int64
	var stage string
	var createdAt int64
	err := q.QueryRowContext(ctx, `SELECT coalesce(o.target_pr_id, 0), o.stage, j.created_at
		FROM pr_overlaps o
		JOIN runner_jobs j ON j.id = o.runner_job_id
		WHERE o.runner_job_id = ? AND o.status IN (?, ?, ?)`,
		jobID, proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying).Scan(&targetPRID, &stage, &createdAt)
	if err != nil || targetPRID == 0 || stage != proverlap.StageApply {
		return 0, false
	}
	if createdAt > 0 && s.now().Sub(msTime(createdAt)) >= liveSessionDeferMax {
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
			        AND (pr_overlaps.base_ref = '' OR a.base_ref = pr_overlaps.base_ref)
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
	if errA != nil {
		prA = nil
	}
	if errB != nil {
		prB = nil
	}

	// Stage-2 escalations (held protected-file changes or incompatible
	// architecture on a stacked/consolidated PR) belong to the held target PR
	// and stay held until a person resolves/dismisses them or that PR ends —
	// even if the other PR merges and the target PR retargets onto main.
	if fresh.Status == proverlap.StatusNeedsPerson && fresh.Stage == proverlap.StageApply {
		targetID := fresh.TargetPRID
		if targetID == 0 {
			targetID = fresh.ChildPRID
		}
		var targetPR *PullRequest
		switch targetID {
		case fresh.LowPRID:
			targetPR = prA
		case fresh.HighPRID:
			targetPR = prB
		}
		if targetPR != nil {
			if prEligibleForOverlap(targetPR) {
				return
			}
			s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "held pull request is no longer open/eligible")
			return
		}
		if prEligibleForOverlap(prA) || prEligibleForOverlap(prB) {
			return
		}
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "one or both pull requests are no longer open/eligible")
		return
	}

	// StageHeldRetarget has BOTH unretargeted pushed commits AND held
	// protected-file changes: if the child itself ends, resolve; while the child
	// is eligible, never drop the row or mark it reconciled even if it is still
	// in StatusApplying awaiting escalation. Once escalated (StatusNeedsPerson),
	// if the child gets stacked or the parent ends, downgrade to StageApply so
	// the held protected-file changes still wait for a person.
	if fresh.Stage == proverlap.StageHeldRetarget && (fresh.Status == proverlap.StatusNeedsPerson || fresh.Status == proverlap.StatusApplying) {
		childID := fresh.ChildPRID
		if childID == 0 {
			childID = fresh.TargetPRID
		}
		var childPR, parentPR *PullRequest
		switch childID {
		case fresh.LowPRID:
			childPR, parentPR = prA, prB
		case fresh.HighPRID:
			childPR, parentPR = prB, prA
		}
		if !prEligibleForOverlap(childPR) {
			s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "held pull request is no longer open/eligible")
			return
		}
		if fresh.Status == proverlap.StatusNeedsPerson && (!prEligibleForOverlap(parentPR) || (parentPR != nil && childPR.BaseRef == parentPR.HeadRef)) {
			if err := s.write(ctx, SystemActor(), func(t *tx) error {
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET stage = ?, updated_at = ? WHERE id = ? AND status = ? AND stage = ?`,
					proverlap.StageApply, s.nowMS(), fresh.ID, proverlap.StatusNeedsPerson, proverlap.StageHeldRetarget)
				return err
			}); err != nil {
				s.log.WarnContext(ctx, "preserve held protected-file hold after stack/merge", "overlap", fresh.ID, "err", err)
			}
		}
		return
	}

	if !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "one or both pull requests are no longer open/eligible")
		return
	}
	if overlapHoldsPushedStack(fresh) {
		s.reconcileStalePushedStackLocked(ctx, fresh, prA, prB)
		return
	}
	stacked := (prA.HeadRef != "" && prB.BaseRef == prA.HeadRef) || (prB.HeadRef != "" && prA.BaseRef == prB.HeadRef)
	if stacked {
		if fresh.Action == proverlap.ActionStack && fresh.Status == proverlap.StatusApplying {
			// StageApply for ActionStack runs on an already-retargeted child PR.
			return
		}
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests are now stacked")
		return
	}
	if prA.BaseRef != prB.BaseRef {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests no longer target the same base branch")
		return
	}
	// If both PRs moved together to a different shared base while a non-terminal
	// row was queued/running/applying/needs_person on the old base, clear it so
	// detection re-evaluates cleanly against the new base.
	if fresh.BaseRef != "" && prA.BaseRef != fresh.BaseRef && fresh.Status == proverlap.StatusNeedsPerson && fresh.Stage == proverlap.StageAssess {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests moved to a different base branch")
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
	var closeReqID int64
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
		if cur.RequestID != 0 {
			closeReqID = cur.RequestID
		}
		// Clear stage and action on stale cleanup so detectPROverlaps distinguishes
		// stale-resolved rows (which must re-open if the pair becomes eligible
		// again with the same heads) from deliberate keep_separate decisions.
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = '', runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE id = ? AND status IN (?, ?, ?, ?, ?)`,
			proverlap.StatusResolved, proverlap.StageAssess, excerpt(note, 500), now, now, overlapID,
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
	if resolved && closeReqID != 0 {
		s.closeStaleRequest(context.WithoutCancel(ctx), closeReqID, "Closed automatically: PR overlap resolved ("+excerpt(note, 200)+").")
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

	// 1b. Recover any needs_person overlap whose escalation request was already
	// decided by a person (e.g. missed EvRequestUpdated across restart).
	rRows, err := s.db.R.QueryContext(ctx, `SELECT o.request_id, r.state FROM pr_overlaps o
		JOIN requests r ON r.id = o.request_id
		WHERE o.status = ? AND o.request_id IS NOT NULL
		  AND r.decided_by IS NOT NULL
		  AND r.state IN (?, ?, ?, ?)
		LIMIT 50`,
		proverlap.StatusNeedsPerson,
		RequestAnswered, RequestDismissed, RequestApproved, RequestApplied)
	if err == nil {
		type resolvedReq struct {
			id    int64
			state string
		}
		var reqs []resolvedReq
		for rRows.Next() {
			var rr resolvedReq
			if rRows.Scan(&rr.id, &rr.state) == nil {
				reqs = append(reqs, rr)
			}
		}
		_ = rRows.Close()
		for _, rr := range reqs {
			if ctx.Err() != nil {
				return
			}
			s.handleOverlapRequestResolved(ctx, rr.id, rr.state)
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
			      OR (status = ? AND stage IN (?, ?))
			  )
			  AND (next_retry_at IS NULL OR next_retry_at <= ?)
			ORDER BY id
			LIMIT ?`,
			afterID,
			proverlap.StatusDetected, proverlap.StageAssess, prReconcileMaxAttempts,
			proverlap.StatusApplying, proverlap.StageApply,
			proverlap.StatusApplying, proverlap.StageRetarget, proverlap.StageHeldRetarget,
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
