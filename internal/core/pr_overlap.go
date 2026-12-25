package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

	prReconcileSource                  = "pr_reconcile"
	prReconcileTimeout                 = 3600
	prReconcileWorkTimeout             = 2700
	prReconcileMaxAttempts             = 3
	prReconcileApplyMaxAttempts        = 5
	prReconcileRetryDelay              = 10 * time.Minute
	prReconcileBabysitRetryDelay       = 2 * time.Minute
	prReconcileDiffTimeout             = 15 * time.Second
	prReconcileAssessNoConflictHoldMax = 20 * time.Minute
	prReconcileAssessConflictHoldMax   = 45 * time.Minute
	prReconcileAssessDeferMax          = 30 * time.Minute
	prReconcileApplyDeferMax           = 60 * time.Minute
	prReconcileMaxDeferrals            = 12
	prOverlapMaxIssues                 = 5
	prOverlapMaxGoals                  = 8
	prOverlapMaxDecisions              = 6
	prOverlapMaxRequestBody            = 32000

	// Structured prefixes recorded in pr_overlaps.outcome_note when Stage-2
	// dispatch defers specifically because a gated PR has an active babysit
	// round or protected-file push. Shared between dispatchPROverlapReconcile
	// and resumeDeferredPROverlapApplyForPR so unrelated deferrals are never
	// woken on babysit completion (5869.2).
	prOverlapWaitBabysitPrefix  = "waiting for running babysit round"
	prOverlapWaitHeldPushPrefix = "waiting for protected-file push"

	// Explicit choice labels for PR overlap escalation requests. Only choosing
	// overlapChoiceClearHold clears a non-pushed-stack merge hold; free-form
	// answers, "Keep held", or request dismissals leave the hold in place
	// (matching babysit_held's explicit Choice pattern; 5525.2).
	overlapChoiceClearHold     = "Clear hold (allow merge)"
	overlapChoiceKeepHeld      = "Keep held (I'll handle manually)"
	overlapChoiceRetryRetarget = "Retry base retarget"
)

// prOverlapDecisionSchema is registered in llmSchemas (schema_strict_test.go)
// so TestEverySchemaSentToModelsIsStrictValid walks it.
var prOverlapDecisionSchema = proverlap.DecisionSchemaMap()

const prOverlapCols = `id, forge_id, repo, base_ref, low_pr_id, high_pr_id, low_head_sha, high_head_sha,
	status, stage, severity, reasons_json, shared_files_json, conflict_files_json, relations_json,
	suggested_parent_pr_id, target_pr_id, runner_job_id, action, parent_pr_id, child_pr_id,
	keep_pr_id, close_pr_id, decision_json, context_summary, outcome_note, request_id,
	attempts, next_retry_at, created_at, updated_at, resolved_at, stage_started_at, defer_count`

type prOverlapRow struct {
	proverlap.Record
}

func scanPROverlap(sc interface{ Scan(...any) error }) (*prOverlapRow, error) {
	var r prOverlapRow
	var reasonsRaw, sharedRaw, conflictRaw, relsRaw, decRaw string
	var suggestedParent, targetPR, jobID, parentPR, childPR, keepPR, closePR, reqID sql.NullInt64
	var nextRetry, resolvedAt sql.NullInt64
	var createdAt, updatedAt, stageStartedAt int64
	err := sc.Scan(
		&r.ID, &r.ForgeID, &r.Repo, &r.BaseRef, &r.LowPRID, &r.HighPRID, &r.LowHeadSHA, &r.HighHeadSHA,
		&r.Status, &r.Stage, &r.Severity, &reasonsRaw, &sharedRaw, &conflictRaw, &relsRaw,
		&suggestedParent, &targetPR, &jobID, &r.Action, &parentPR, &childPR,
		&keepPR, &closePR, &decRaw, &r.ContextSummary, &r.OutcomeNote, &reqID,
		&r.Attempts, &nextRetry, &createdAt, &updatedAt, &resolvedAt, &stageStartedAt, &r.DeferCount,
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
	if stageStartedAt > 0 {
		r.StageStartedAt = msTime(stageStartedAt)
	}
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

func overlapStageStart(r *prOverlapRow) time.Time {
	if r == nil {
		return time.Time{}
	}
	if !r.StageStartedAt.IsZero() {
		return r.StageStartedAt
	}
	if !r.UpdatedAt.IsZero() {
		return r.UpdatedAt
	}
	return r.CreatedAt
}

func overlapDeferralMaxForStage(stage string) time.Duration {
	switch stage {
	case proverlap.StageAssess:
		return prReconcileAssessDeferMax
	case proverlap.StageApply:
		return prReconcileApplyDeferMax
	default:
		return 0
	}
}

// overlapDeferralExpired reports whether a pre-push overlap row with no runner
// job has exhausted its deferral budget. Post-push stages (StageRetarget,
// StageHeldRetarget), StatusNeedsPerson, rows with a runner job, and rows that
// have never actually been deferred (DeferCount == 0, e.g. paused projects or
// legacy rows backfilled on upgrade) never expire here.
func overlapDeferralExpired(r *prOverlapRow, now time.Time) bool {
	if r == nil || overlapIsRetargetStage(r.Stage) || r.Status == proverlap.StatusNeedsPerson || r.RunnerJobID != 0 || r.DeferCount <= 0 {
		return false
	}
	maxAge := overlapDeferralMaxForStage(r.Stage)
	if maxAge <= 0 {
		return false
	}
	if r.DeferCount >= prReconcileMaxDeferrals {
		return true
	}
	started := overlapStageStart(r)
	return !started.IsZero() && !now.Before(started.Add(maxAge))
}

// overlapIsStackApplyParent reports whether pr is only the read-only parent
// of an already-stacked Stage-2 ActionStack apply row (other.BaseRef == pr.HeadRef).
// Before retargeting succeeds, the parent stays held (bounded by the Stage-2
// deferral cap); once stacked, Stage-2 mutates only child_pr_id, never
// parent_pr_id (WP-2730).
func overlapIsStackApplyParent(r *prOverlapRow, pr, other *PullRequest) bool {
	return r != nil && pr != nil && other != nil && pr.ID != 0 &&
		r.Status == proverlap.StatusApplying &&
		r.Stage == proverlap.StageApply &&
		r.Action == proverlap.ActionStack &&
		r.ParentPRID == pr.ID &&
		r.ChildPRID == other.ID &&
		r.ChildPRID != pr.ID &&
		overlapStage2TargetID(r) != pr.ID &&
		pr.HeadRef != "" &&
		other.BaseRef == pr.HeadRef
}

// overlapStackApplyParentSQL returns the SQL predicate matching an
// already-stacked Stage-2 ActionStack apply row where parentAlias is only the
// read-only parent of childAlias (args: StatusApplying, StageApply, ActionStack).
func overlapStackApplyParentSQL(ovAlias, parentAlias, childAlias string) string {
	return fmt.Sprintf(`(%s.status = ? AND %s.stage = ? AND %s.action = ?
		AND %s.parent_pr_id = %s.id
		AND %s.child_pr_id = %s.id
		AND %s.child_pr_id != %s.id
		AND coalesce(%s.target_pr_id, %s.child_pr_id, 0) != %s.id
		AND %s.head_ref != '' AND %s.base_ref = %s.head_ref)`,
		ovAlias, ovAlias, ovAlias,
		ovAlias, parentAlias,
		ovAlias, childAlias,
		ovAlias, parentAlias,
		ovAlias, ovAlias, parentAlias,
		parentAlias, childAlias, parentAlias)
}

func overlapPRReadyForLine(pr *PullRequest) bool {
	if pr == nil || pr.ArmedAt == nil {
		return false
	}
	if pr.Mergeable != nil && !*pr.Mergeable {
		return false
	}
	return pr.QueuedAt != nil || pr.CIState == CIPassed
}

func overlapSiblingUnready(other *PullRequest) bool {
	if other == nil || other.QueuedAt != nil {
		return false
	}
	if other.ArmedAt == nil {
		return true
	}
	if other.Mergeable != nil && !*other.Mergeable {
		return true
	}
	return other.CIState != CIPassed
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

// isPROverlapWait reports whether a babysit wait string was set because an
// active PR overlap reconciliation is running on the PR (5525.7).
func isPROverlapWait(wait string) bool {
	return strings.HasPrefix(wait, "waiting for PR overlap reconciliation")
}

func prOverlapWait(otherNum int) string {
	if otherNum > 0 {
		return fmt.Sprintf("waiting for PR overlap reconciliation with #%d", otherNum)
	}
	return "waiting for PR overlap reconciliation"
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

// overlapProtectedFromAutoReset reports whether r must never be reset,
// auto-resolved, or overwritten by automatic detection, new pushes, shared-base
// moves, or disappearing file/relation signals. This covers EVERY row awaiting
// a person's decision (StatusNeedsPerson at any stage) as well as any pushed
// stack awaiting its forge retarget (overlapHoldsPushedStack).
func overlapProtectedFromAutoReset(r *prOverlapRow) bool {
	return r != nil && (r.Status == proverlap.StatusNeedsPerson || overlapHoldsPushedStack(r))
}

// overlapStage2TargetSQL is the SQL expression for overlapStage2TargetID on
// table alias o (target_pr_id, falling back to child_pr_id or keep_pr_id).
const overlapStage2TargetSQL = `COALESCE(NULLIF(o.target_pr_id, 0), NULLIF(o.child_pr_id, 0), NULLIF(o.keep_pr_id, 0))`

// overlapStage2GatedPRSQL returns a SQL predicate on table alias o matching
// every PR that must not receive concurrent babysit pushes while a Stage-2
// apply job is running or awaiting finish handling (WP-2735, 5834.3):
//   - ActionStack: only the child PR (parent stays unblocked; a parent push
//     during Stage-2 re-runs it, whether or not the run pushed:
//     requeueStackedApplyAfterHeadChange).
//   - ActionConsolidate: both keep_pr_id and close_pr_id (low_pr_id and
//     high_pr_id), because close_pr_id is being folded into keep_pr_id and
//     superseded, and a push to close_pr_id mid-apply aborts consolidation into
//     a needs_person escalation.
func overlapStage2GatedPRSQL(prExpr string) string {
	return `(` + overlapStage2TargetSQL + ` = ` + prExpr +
		` OR (o.action = '` + proverlap.ActionConsolidate + `' AND (o.low_pr_id = ` + prExpr + ` OR o.high_pr_id = ` + prExpr + `)))`
}

// overlapStage2GatedPRIDs returns the distinct non-zero PR IDs gated by a
// Stage-2 apply row, matching overlapStage2GatedPRSQL (target/child for
// ActionStack; both PRs for ActionConsolidate).
func overlapStage2GatedPRIDs(r *prOverlapRow) []int64 {
	if r == nil {
		return nil
	}
	var ids []int64
	add := func(id int64) {
		if id != 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	add(overlapStage2TargetID(r))
	if r.Action == proverlap.ActionConsolidate {
		add(r.KeepPRID)
		add(r.ClosePRID)
		add(r.LowPRID)
		add(r.HighPRID)
	}
	return ids
}

// overlapStage2TargetID returns the PR ID that a Stage-2 apply/retarget row
// mutates (target_pr_id, falling back to child_pr_id or keep_pr_id).
func overlapStage2TargetID(r *prOverlapRow) int64 {
	if r == nil {
		return 0
	}
	if r.TargetPRID != 0 {
		return r.TargetPRID
	}
	if r.ChildPRID != 0 {
		return r.ChildPRID
	}
	return r.KeepPRID
}

// overlapPRNotFound reports whether err from prByID means the pull request row
// does not exist (as opposed to a transient DB/IO fault or context cancellation).
// Any non-not-found error must be treated as a read failure that aborts
// destructive state transitions (resolving holds or cancelling Stage-2 jobs)
// so the next sweep retries safely once the read succeeds (5575.1, 5575.2).
func overlapPRNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows)
}

// loadOverlapPR reads prID for an overlap transition:
//   - On success: returns (pr, nil).
//   - If the PR row genuinely does not exist: returns (nil, nil).
//   - On any transient DB error or context cancellation: returns (nil, err).
func (s *Service) loadOverlapPR(ctx context.Context, q queryer, prID int64) (*PullRequest, error) {
	pr, err := s.prByID(ctx, q, prID)
	if err == nil {
		return pr, nil
	}
	if overlapPRNotFound(err) {
		return nil, nil
	}
	return nil, err
}

// loadOverlapPRPair loads both pull requests of an overlap row using
// loadOverlapPR. If either read fails with a non-not-found error (transient DB
// fault or context cancellation), it returns that error so callers abort
// without dropping holds or cancelling jobs.
func (s *Service) loadOverlapPRPair(ctx context.Context, q queryer, lowID, highID int64) (*PullRequest, *PullRequest, error) {
	prA, err := s.loadOverlapPR(ctx, q, lowID)
	if err != nil {
		return nil, nil, err
	}
	prB, err := s.loadOverlapPR(ctx, q, highID)
	if err != nil {
		return nil, nil, err
	}
	return prA, prB, nil
}

// overlapDisplayPR returns pr when present, or a minimal placeholder carrying
// id/forge/repo when a sibling PR row was genuinely deleted (ErrNotFound) so
// audit and escalation helpers can still record a post-push hold on the
// surviving target PR without dereferencing nil.
func overlapDisplayPR(pr *PullRequest, id, forgeID int64, repo string) *PullRequest {
	if pr != nil {
		return pr
	}
	return &PullRequest{ID: id, ForgeID: forgeID, Repo: repo}
}

func overlapPRRef(pr *PullRequest, fallbackID int64) string {
	if pr != nil && pr.Number > 0 {
		return fmt.Sprintf("#%d", pr.Number)
	}
	return fmt.Sprintf("PR ID %d", fallbackID)
}

// overlapIsPostPushHold reports whether r represents a Stage-2 post-mutation
// safety hold (an unretargeted pushed stack, held protected-file changes, an
// unfinished Stage-2 push awaiting human review, or an active Stage-2 push job
// still in flight). Unlike pre-push holds (StageAssess, deferred StageApply
// before any job starts, or a clean pre-push Stage-2 ActionEscalate), post-push
// holds protect an already-mutated branch or withheld protected-file edits and
// must remain active even if NoPROverlapReconcile is later enabled (c11163, 5575.3).
func overlapIsPostPushHold(r *prOverlapRow) bool {
	if r == nil {
		return false
	}
	if overlapHoldsPushedStack(r) {
		return true
	}
	if r.Stage != proverlap.StageApply {
		return false
	}
	if r.Status == proverlap.StatusApplying && r.RunnerJobID != 0 {
		return true
	}
	return r.Status == proverlap.StatusNeedsPerson &&
		(r.Action == proverlap.ActionStack || r.Action == proverlap.ActionConsolidate)
}

// overlapStackPair returns the parent and child pull requests an overlap row
// names, or nils when either PR is nil or the row does not name exactly this pair.
func overlapStackPair(r *prOverlapRow, prA, prB *PullRequest) (parent, child *PullRequest) {
	if r == nil || prA == nil || prB == nil {
		return nil, nil
	}
	switch {
	case r.ParentPRID == prA.ID && r.ChildPRID == prB.ID:
		return prA, prB
	case r.ParentPRID == prB.ID && r.ChildPRID == prA.ID:
		return prB, prA
	}
	return nil, nil
}

// overlapStackRoles resolves whichever parent and child PRs exist in (prA, prB)
// for a stack overlap row, even if one PR was deleted from pull_requests.
func overlapStackRoles(r *prOverlapRow, prA, prB *PullRequest) (parent, child *PullRequest) {
	if r == nil {
		return nil, nil
	}
	prByID := func(id int64) *PullRequest {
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
	parent = prByID(r.ParentPRID)
	child = prByID(r.ChildPRID)
	if child == nil && r.ChildPRID == 0 {
		child = prByID(r.TargetPRID)
	}
	if child != nil && parent == nil && r.ParentPRID == 0 {
		if prA != nil && prA.ID != child.ID {
			parent = prA
		} else if prB != nil && prB.ID != child.ID {
			parent = prB
		}
	}
	if parent != nil && child != nil && parent.ID == child.ID {
		return nil, nil
	}
	return parent, child
}

// pushedStackParentMergedIntoBase reports whether parent actually merged into
// the shared base r was recorded on, so a child carrying parent's commits on
// that base no longer risks landing unmerged parent commits.
func pushedStackParentMergedIntoBase(r *prOverlapRow, parent *PullRequest) bool {
	if r == nil || parent == nil {
		return false
	}
	if parent.State != "merged" || parent.SupersededAt != nil {
		return false
	}
	return r.BaseRef == "" || parent.BaseRef == r.BaseRef
}

// pushedStackHoldsPR reports whether a pushed-stack StageRetarget row r still
// holds eligible pr from auto-merging. Stage 2 already pushed parent's commits
// onto child while child still targeted the shared base, so child stays held
// until it is stacked on a live parent, leaves the shared base, or parent
// actually merges into the shared base — closing or deleting parent without
// merging never drops the hold (5981.1).
func pushedStackHoldsPR(r *prOverlapRow, pr, other *PullRequest) bool {
	if r == nil || !prEligibleForOverlap(pr) {
		return false
	}
	childID := r.ChildPRID
	if childID == 0 {
		childID = r.TargetPRID
	}
	if r.ParentPRID != 0 && pr.ID == r.ParentPRID && childID != pr.ID {
		return false
	}
	if childID != 0 && pr.ID != childID {
		return false
	}
	if pushedStackParentMergedIntoBase(r, other) {
		return false
	}
	otherLive := prEligibleForOverlap(other)
	if otherLive && other.HeadRef != "" && pr.BaseRef == other.HeadRef {
		return false
	}
	if r.BaseRef == "" || pr.BaseRef == r.BaseRef {
		return true
	}
	return otherLive && other.BaseRef != "" && pr.BaseRef == other.BaseRef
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

// overlapKeptSeparate reports a pair decided to stay separate, by a
// reconciliation (resolved) or an agent's clearance (dismissed). Stale cleanup
// and a person's dismissal carry no such action.
func overlapKeptSeparate(r *prOverlapRow) bool {
	return r.Action == proverlap.ActionKeepSeparate &&
		(r.Status == proverlap.StatusResolved || r.Status == proverlap.StatusDismissed)
}

// hasNewPath reports a path in now that before lacks.
func hasNewPath(now, before []string) bool {
	return slices.ContainsFunc(now, func(p string) bool { return !slices.Contains(before, p) })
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
// view and redacts LLM-derived summary/decision/outcome prose and primary
// escalation request references when actor lacks viewer access to the primary
// project that owns the repo's overlap context.
func (s *Service) sanitizeOverlapForViewer(ctx context.Context, actor *Actor, pr *PullRequest, rec *proverlap.Record) {
	if rec == nil {
		return
	}
	rec.Relations = s.filterOverlapRelationsForActor(ctx, actor, 0, rec.Relations)
	attachedPID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil || attachedPID == 0 || s.requireProjectRole(ctx, s.db.R, actor, attachedPID, RoleViewer) != nil {
		rec.ContextSummary = ""
		rec.OutcomeNote = ""
		rec.RequestID = 0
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
	if _, err := s.detectPROverlaps(ctx, prID, nil, nil, true); err != nil {
		return nil, err
	}
	return s.ListPROverlaps(ctx, actor, prID)
}

// downgradeHeldRetargetToApply moves a needs_person StageHeldRetarget row to
// StageApply (the child is stacked or the parent ended, so only the held
// protected-file changes still await a person). The request attached to the row
// was filed for the pushed-stack choices (retry retarget / keep held) and has no
// "Clear hold" choice, so it is detached whether open or already decided: an
// open one is closed as stale in the same transaction, the throttle is cleared,
// and the sweep (ensureOverlapEscalationRequest) files a fresh request offering
// the choices that fit what the row still holds. Callers hold the overlap lock.
func (s *Service) downgradeHeldRetargetToApply(ctx context.Context, id int64, note string) error {
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		var reqID sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT request_id FROM pr_overlaps WHERE id = ? AND status = ? AND stage = ?`,
			id, proverlap.StatusNeedsPerson, proverlap.StageHeldRetarget).Scan(&reqID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET stage = ?, request_id = NULL, next_retry_at = NULL,
			outcome_note = CASE WHEN ? != '' THEN ? ELSE outcome_note END, updated_at = ?
			WHERE id = ? AND status = ? AND stage = ?`,
			proverlap.StageApply, note, note, s.nowMS(), id, proverlap.StatusNeedsPerson, proverlap.StageHeldRetarget)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 && reqID.Valid && reqID.Int64 != 0 {
			_, err = s.closeStaleRequestTx(ctx, t, reqID.Int64, "Closed automatically: the base retarget is no longer needed; a new request covers the held protected-file changes.")
		}
		return err
	})
	if err != nil {
		return err
	}
	s.ensureOverlapEscalationRequestLocked(ctx, id)
	return nil
}

// DismissPROverlap marks an overlap record dismissed, cancelling any queued or
// running reconciliation job, closing any open escalation request, and
// unblocking babysitters and merges on both PRs. A person acting directly may
// dismiss any active overlap. An agent may clear only a routine Stage-1 hold,
// giving a reason, when a fresh comparison finds no hunk conflict
// (routineOverlapEvidence); an automation may clear none (WP-2770).
func (s *Service) DismissPROverlap(ctx context.Context, actor *Actor, id int64, note string) (*PROverlap, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	byAgent := !actor.ActsAsPerson()
	if byAgent && actor.Automation != nil {
		return nil, actor.RequirePersonDirect("dismissing a PR overlap")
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
	var evidence *overlapEvidence
	switch {
	case byAgent && cleanNote == "":
		return nil, invalid("say why PR overlap #%d is safe to clear, with -m", id)
	case byAgent:
		if evidence, err = s.routineOverlapEvidence(ctx, r); err != nil {
			return nil, err
		}
		// The note is read in the repository's first project, the audit entry
		// in the one that lets the actor edit: name what both may see.
		first, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
		if err != nil {
			return nil, err
		}
		if first == projectID {
			evidence.named = s.filterOverlapRelationsForActor(ctx, actor, projectID, evidence.relations)
		}
		cleanNote = fmt.Sprintf("cleared by agent %s (%s): %s", actor.CreditAgent(), evidence, cleanNote)
	case cleanNote == "":
		cleanNote = "dismissed by " + actorName(actor)
	}
	now := s.nowMS()
	var cancelJobID int64
	var closeReqID int64
	// Serialise with finalize / request handlers, which hold this lock.
	unlock := s.overlapLocks.lock(id)
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prOverlapByID(ctx, t, id)
		if err != nil {
			return err
		}
		// A final record (reconciled, resolved, failed, already dismissed) is an
		// audit trail of what happened: only active rows and needs_person holds
		// can be dismissed.
		if proverlap.IsTerminal(cur.Status) && cur.Status != proverlap.StatusNeedsPerson {
			return invalid("PR overlap #%d is already %s; only active or needs_person overlaps can be dismissed", id, cur.Status)
		}
		if evidence != nil {
			if err := overlapAgentMayClear(cur); err != nil {
				return err
			}
			low, high, err := s.loadOverlapPRPair(ctx, t, cur.LowPRID, cur.HighPRID)
			if err != nil {
				return err
			}
			if err := evidence.matches(cur, low, high); err != nil {
				return err
			}
			// Decided on the files just compared, so a later push is held
			// against those (overlapKeptSeparate).
			sharedJSON, _ := json.Marshal(evidence.shared)
			if _, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET action = ?, shared_files_json = ? WHERE id = ?`,
				proverlap.ActionKeepSeparate, string(sharedJSON), id); err != nil {
				return err
			}
		}
		// A person's dismissal isn't a keep_separate decision, whatever an
		// earlier, reopened one left on the row.
		if evidence == nil && cur.Action == proverlap.ActionKeepSeparate {
			if _, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET action = '' WHERE id = ?`, id); err != nil {
				return err
			}
		}
		if proverlap.IsActive(cur.Status) && cur.RunnerJobID != 0 {
			cancelJobID = cur.RunnerJobID
		}
		if cur.RequestID != 0 {
			closeReqID = cur.RequestID
		}
		res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE id = ? AND status = ?`,
			proverlap.StatusDismissed, cleanNote, now, now, id, cur.Status)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return invalid("PR overlap #%d changed while dismissing; retry", id)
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
	unlock()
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

// handleOverlapRequestResolved acts on a person's explicit decision on an
// overlap escalation request:
//   - Non-pushed-stack rows (StageAssess, StageApply): ONLY selecting
//     overlapChoiceClearHold clears the merge hold (StatusDismissed). Any other
//     answer (e.g. "no, do not merge", overlapChoiceKeepHeld) or request
//     dismissal records the note while keeping StatusNeedsPerson and the hold.
//   - Pushed-stack rows (StageRetarget, StageHeldRetarget): NEVER clear the
//     merge hold from a request answer (the child still carries the parent's
//     commits on the shared base). Choosing overlapChoiceRetryRetarget retries
//     the forge base retarget; any other answer keeps the hold until retargeted
//     or explicitly dismissed via DismissPROverlap / `wp pr overlaps dismiss`.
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
		// Only a person's explicit decision (decided_by set) may act on a
		// needs_person overlap; automatic/stale closures must never drop a hold.
		return
	}
	ans := strings.TrimSpace(answer)
	summary := ans
	if summary == "" {
		summary = strings.TrimSpace(note)
	}
	wantClear := state == RequestAnswered && strings.EqualFold(ans, overlapChoiceClearHold)
	wantRetryRetarget := state == RequestAnswered && strings.EqualFold(ans, overlapChoiceRetryRetarget)

	now := s.nowMS()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		unlock := s.overlapLocks.lock(id)
		var lowID, highID int64
		var changed bool
		var dispatchRetarget bool
		cur, cerr := s.prOverlapByID(ctx, s.db.R, id)
		if cerr != nil || cur.Status != proverlap.StatusNeedsPerson || cur.RequestID != reqID {
			unlock()
			continue
		}

		if overlapHoldsPushedStack(cur) {
			if wantRetryRetarget {
				switch cur.Stage {
				case proverlap.StageRetarget:
					outcome := fmt.Sprintf("retrying base retarget per escalation request #%d", reqID)
					if err := s.write(ctx, SystemActor(), func(t *tx) error {
						res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
							SET status = ?, attempts = 0, request_id = NULL, outcome_note = ?, next_retry_at = NULL, resolved_at = NULL, updated_at = ?
							WHERE id = ? AND status = ? AND stage = ? AND request_id = ?`,
							proverlap.StatusApplying, outcome, now, id, proverlap.StatusNeedsPerson, proverlap.StageRetarget, reqID)
						if err != nil {
							return err
						}
						if n, _ := res.RowsAffected(); n > 0 {
							dispatchRetarget = true
						}
						return nil
					}); err != nil {
						s.log.WarnContext(ctx, "re-queue retarget from overlap request", "overlap", id, "request", reqID, "err", err)
					}
				case proverlap.StageHeldRetarget:
					if cur.NextRetryAt != nil && cur.NextRetryAt.After(s.now()) {
						// A concurrent attempt already failed and throttled the retry.
						break
					}
					// Attempt the base retarget; if it succeeds, downgrade to StageApply
					// while keeping StatusNeedsPerson for the held protected-file changes.
					prA, prB, prErr := s.loadOverlapPRPair(ctx, s.db.R, cur.LowPRID, cur.HighPRID)
					if prErr == nil && prA != nil && prB != nil {
						parentPR, childPR := overlapStackPair(cur, prA, prB)
						if parentPR != nil && childPR != nil && prEligibleForOverlap(parentPR) && prEligibleForOverlap(childPR) && !s.wouldCreateStackCycle(ctx, childPR, parentPR) {
							projectID, perr := s.attachedProject(ctx, s.db.R, prA.ForgeID, prA.Repo)
							if perr != nil && readFault(perr) {
								s.log.WarnContext(ctx, "read project for held-retarget retry", "overlap", id, "request", reqID, "err", perr)
							}
							if f, ferr := s.forgeByID(ctx, prA.ForgeID); ferr == nil {
								decSummary := ""
								if cur.Decision != nil {
									decSummary = cur.Decision.Summary
								}
								// Keep the overlap lock across the forge call, like every other
								// retarget path: the retarget is irreversible, so a concurrent
								// DismissPROverlap or a second retry (the sweep and the request
								// event can both reach here) must wait for it and then see its
								// outcome, not race it.
								rerr := s.retargetPRForReconcile(ctx, f, projectID, parentPR, childPR, decSummary)
								now = s.nowMS()
								if rerr == nil {
									noteOut := fmt.Sprintf("retargeted #%d onto #%d per request #%d; held protected-file changes still await review", childPR.Number, parentPR.Number, reqID)
									// The request was answered, so detach it (and any throttle):
									// the remaining protected-file hold needs a fresh request
									// (re-filed by the sweep) rather than the decided one.
									if werr := s.write(ctx, SystemActor(), func(t *tx) error {
										_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET stage = ?, request_id = NULL, next_retry_at = NULL, outcome_note = ?, updated_at = ? WHERE id = ? AND status = ? AND stage = ? AND request_id = ?`,
											proverlap.StageApply, excerpt(noteOut, 500), now, id, proverlap.StatusNeedsPerson, proverlap.StageHeldRetarget, reqID)
										return err
									}); werr != nil {
										s.log.WarnContext(ctx, "downgrade held-retarget stage after retarget", "overlap", id, "request", reqID, "err", werr)
									}
								} else {
									noteOut := fmt.Sprintf("retarget retry per request #%d failed (hold kept): %v", reqID, rerr)
									// Throttle: the answered request keeps matching the recovery
									// sweep, so back off instead of retrying on every tick.
									retryAt := s.now().Add(prReconcileRetryDelay).UnixMilli()
									if werr := s.write(ctx, SystemActor(), func(t *tx) error {
										_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET outcome_note = ?, next_retry_at = ?, updated_at = ? WHERE id = ? AND status = ? AND stage = ? AND request_id = ?`,
											excerpt(noteOut, 500), retryAt, now, id, proverlap.StatusNeedsPerson, proverlap.StageHeldRetarget, reqID)
										return err
									}); werr != nil {
										s.log.WarnContext(ctx, "record held-retarget retry failure", "overlap", id, "request", reqID, "err", werr)
									}
								}
							}
						}
					}
				}
			} else if summary != "" {
				noteOut := excerpt(fmt.Sprintf("escalation request #%d (%s; hold kept): %s", reqID, state, summary), 500)
				if cur.OutcomeNote != noteOut {
					if werr := s.write(ctx, SystemActor(), func(t *tx) error {
						_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET outcome_note = ?, updated_at = ? WHERE id = ? AND status = ? AND request_id = ?`,
							noteOut, now, id, proverlap.StatusNeedsPerson, reqID)
						return err
					}); werr != nil {
						s.log.WarnContext(ctx, "record overlap escalation note", "overlap", id, "request", reqID, "err", werr)
					}
				}
			}
			unlock()
			if dispatchRetarget {
				bg := withoutLineLocks(context.WithoutCancel(ctx))
				s.goBG(func() {
					if derr := s.retryOverlapRetarget(bg, id, true); derr != nil && readFault(derr) {
						s.log.WarnContext(bg, "dispatch retarget retry from request", "overlap", id, "err", derr)
					}
				})
			}
			continue
		}

		// Non-pushed-stack needs_person row: ONLY overlapChoiceClearHold releases the hold.
		if !wantClear {
			if summary != "" {
				noteOut := excerpt(fmt.Sprintf("escalation request #%d (%s; hold kept): %s", reqID, state, summary), 500)
				if cur.OutcomeNote != noteOut {
					if werr := s.write(ctx, SystemActor(), func(t *tx) error {
						_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET outcome_note = ?, updated_at = ? WHERE id = ? AND status = ? AND request_id = ?`,
							noteOut, now, id, proverlap.StatusNeedsPerson, reqID)
						return err
					}); werr != nil {
						s.log.WarnContext(ctx, "record overlap escalation note", "overlap", id, "request", reqID, "err", werr)
					}
				}
			}
			unlock()
			continue
		}

		outcome := fmt.Sprintf("cleared via escalation request #%d (%s)", reqID, overlapChoiceClearHold)
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			cur, err := s.prOverlapByID(ctx, t, id)
			if err != nil {
				return err
			}
			if cur.Status != proverlap.StatusNeedsPerson || cur.RequestID != reqID || overlapHoldsPushedStack(cur) {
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

// ensureOverlapEscalationRequest re-files an escalation request for a
// needs_person overlap that has no request_id (transient CreateRequest failure)
// or whose request was auto-closed without a person deciding (decided_by IS
// NULL). It never re-files when a person has already answered/dismissed the
// request, and backs off via next_retry_at if filing fails.
func (s *Service) ensureOverlapEscalationRequest(ctx context.Context, overlapID int64) {
	unlock := s.overlapLocks.lock(overlapID)
	defer unlock()
	s.ensureOverlapEscalationRequestLocked(ctx, overlapID)
}

// ensureOverlapEscalationRequestLocked is ensureOverlapEscalationRequest for a
// caller that already holds the overlap lock for overlapID.
func (s *Service) ensureOverlapEscalationRequestLocked(ctx context.Context, overlapID int64) {
	cur, err := s.prOverlapByID(ctx, s.db.R, overlapID)
	if err != nil || cur.Status != proverlap.StatusNeedsPerson {
		return
	}
	if cur.NextRetryAt != nil && cur.NextRetryAt.After(s.now()) {
		return
	}
	if cur.RequestID != 0 {
		var state string
		var decidedBy sql.NullInt64
		err := s.db.R.QueryRowContext(ctx, `SELECT state, decided_by FROM requests WHERE id = ?`, cur.RequestID).Scan(&state, &decidedBy)
		if err == nil && (state == RequestOpen || (decidedBy.Valid && decidedBy.Int64 != 0)) {
			return
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return
		}
	}
	prA, prB, prErr := s.loadOverlapPRPair(ctx, s.db.R, cur.LowPRID, cur.HighPRID)
	if prErr != nil {
		if readFault(prErr) {
			s.log.WarnContext(ctx, "read PRs before filing PR overlap escalation request", "overlap", cur.ID, "err", prErr)
		}
		return
	}
	if prA == nil || prB == nil {
		return
	}
	// Do not re-file if the row no longer actually holds either PR.
	nowTime := s.now()
	if whyA, _ := overlapHoldReasonAt(cur, prA, prB, nowTime); whyA == "" {
		if whyB, _ := overlapHoldReasonAt(cur, prB, prA, nowTime); whyB == "" {
			return
		}
	}
	projectID, err := s.attachedProject(ctx, s.db.R, prA.ForgeID, prA.Repo)
	if err != nil || projectID == 0 {
		return
	}
	proj, perr := s.projectByID(ctx, s.db.R, projectID)
	if perr != nil {
		if readFault(perr) {
			s.log.WarnContext(ctx, "read project before filing PR overlap escalation request", "overlap", cur.ID, "project", projectID, "err", perr)
		}
		return
	}
	if proj.Settings.NoPROverlapReconcile && !overlapIsPostPushHold(cur) {
		return
	}
	var dec proverlap.ReconcileDecision
	if cur.Decision != nil {
		dec = *cur.Decision
	} else {
		dec = proverlap.ReconcileDecision{
			Action:  cmp(cur.Action, proverlap.ActionEscalate),
			Summary: fmt.Sprintf("PR overlap #%d between #%d and #%d needs a person's decision", cur.ID, prA.Number, prB.Number),
		}
	}
	dec.NeedsHumanReason = cmp(dec.NeedsHumanReason, cur.OutcomeNote)
	reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, &dec, overlapHoldsPushedStack(cur))
	now := s.nowMS()
	if reqID == 0 {
		retryAt := s.now().Add(prReconcileRetryDelay).UnixMilli()
		if werr := s.write(ctx, SystemActor(), func(t *tx) error {
			_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET next_retry_at = ?, updated_at = ? WHERE id = ? AND status = ?`,
				retryAt, now, cur.ID, proverlap.StatusNeedsPerson)
			return err
		}); werr != nil {
			s.log.WarnContext(ctx, "schedule PR overlap escalation request retry", "overlap", cur.ID, "err", werr)
		}
		return
	}
	if werr := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET request_id = ?, next_retry_at = NULL, updated_at = ? WHERE id = ? AND status = ?`,
			reqID, now, cur.ID, proverlap.StatusNeedsPerson)
		return err
	}); werr != nil {
		s.log.WarnContext(ctx, "record re-filed PR overlap escalation request", "overlap", cur.ID, "request", reqID, "err", werr)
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
	// #nosec G202 -- overlapStackApplyParentSQL uses fixed table aliases; values are bound
	err := s.db.R.QueryRowContext(ctx, `SELECT o.id, other.number FROM pr_overlaps o
		JOIN pull_requests cur ON cur.id = ?
		JOIN pull_requests other ON other.id = CASE WHEN o.low_pr_id = ? THEN o.high_pr_id ELSE o.low_pr_id END
		WHERE (o.low_pr_id = ? OR o.high_pr_id = ?)
		  AND o.runner_job_id IS NOT NULL
		  AND o.status IN (?, ?, ?)
		  AND NOT `+overlapStackApplyParentSQL("o", "cur", "other")+`
		  AND other.state IN ('open', 'draft')
		  AND other.outside = 0
		  AND other.superseded_at IS NULL
		ORDER BY o.updated_at DESC, o.id DESC LIMIT 1`,
		prID, prID, prID, prID,
		proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying,
		proverlap.StatusApplying, proverlap.StageApply, proverlap.ActionStack).Scan(&overlapID, &otherNum)
	if err != nil {
		return nil, 0
	}
	r, err := s.prOverlapByID(ctx, s.db.R, overlapID)
	if err != nil {
		return nil, 0
	}
	return &r.Record, otherNum
}

// activePROverlapApplyFor returns an overlap record that currently has a
// Stage-2 apply runner job actively executing or awaiting completion handling
// (status='applying', stage='apply', runner_job_id IS NOT NULL,
// runner_jobs.state != 'queued') whose Stage-2 gated PR set includes prID.
//
// Invariants (WP-2735, 5831.1, 5831.3, 5834.1, 5834.3):
//   - Stage-1 assessments (detected/queued/running in stage='assess') are
//     strictly read-only and never block babysit or held-edit pushes.
//   - A merely queued Stage-2 apply job is not mutating the branch yet
//     (claim-time mutual exclusion in runners.go guards the transition to
//     running; queuedFrontRounds and urgentOverlapApplyJob keep newer babysit
//     rounds from jumping ahead of an older queued Stage-2 apply job).
//   - ActionStack gates only the child PR (parent stays unblocked);
//     ActionConsolidate gates both keep_pr_id and close_pr_id.
//   - Once Stage-2 starts running — and across any terminal runner_jobs state
//     (done/failed/cancelled/expired) until handleReconcileJobFinished inspects
//     pushed commits and protected-file holds and clears runner_job_id — the
//     gate stays closed (intentionally omitting sibling-PR liveness filters,
//     5572.1). Missed finish events, restarts, and transient DB read errors are
//     swept and recovered by CheckPROverlaps Step 1 (scheduler.go: atStart=true,
//     every 5m), and pr_overlaps.runner_job_id uses ON DELETE SET NULL.
//   - A gate that can't be read is closed: whatever enqueues or claims a push
//     waits (activePROverlapApplyForQ returns the error; 5966.2).
//
// This form drops the error, for callers that only report or withdraw.
func (s *Service) activePROverlapApplyFor(ctx context.Context, prID int64) (*proverlap.Record, int) {
	r, otherNum, err := s.activePROverlapApplyForQ(ctx, s.db.R, prID)
	if readFault(err) {
		s.log.WarnContext(ctx, "read active Stage-2 PR overlap apply", "pr", prID, "err", err)
	}
	return r, otherNum
}

func (s *Service) activePROverlapApplyForQ(ctx context.Context, q kernel.Queryer, prID int64) (*proverlap.Record, int, error) {
	var overlapID int64
	var otherNum int
	// #nosec G202 -- overlapStage2GatedPRSQL is a fixed SQL constant; values are bound
	err := q.QueryRowContext(ctx, `SELECT o.id, coalesce(other.number, 0) FROM pr_overlaps o
		JOIN runner_jobs j ON j.id = o.runner_job_id
		LEFT JOIN pull_requests other ON other.id = CASE WHEN o.low_pr_id = ? THEN o.high_pr_id ELSE o.low_pr_id END
		WHERE o.status = ?
		  AND o.stage = ?
		  AND o.runner_job_id IS NOT NULL
		  AND j.state != 'queued'
		  AND `+overlapStage2GatedPRSQL("?")+`
		ORDER BY o.updated_at DESC, o.id DESC LIMIT 1`,
		prID,
		proverlap.StatusApplying, proverlap.StageApply,
		prID, prID, prID).Scan(&overlapID, &otherNum)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	r, err := s.prOverlapByID(ctx, q, overlapID)
	if missingOrDenied(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	return &r.Record, otherNum, nil
}

// babysitJobOverlapApplyQ reports whether queued jobID is a non-audit babysit
// or babysit_held push job whose PR currently has a running or finishing
// Stage-2 overlap apply job gating that branch (WP-2735), or whether that
// couldn't be read; the PR ID is 0 if the read failed before learning it.
func (s *Service) babysitJobOverlapApplyQ(ctx context.Context, q kernel.Queryer, jobID int64) (int64, bool) {
	unread := func(prID int64, err error) (int64, bool) {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false
		}
		if readFault(err) {
			s.log.WarnContext(ctx, "read Stage-2 PR overlap gate of a babysit push", "job", jobID, "err", err)
		}
		return prID, true
	}
	var kind, source string
	var sourceID int64
	if err := q.QueryRowContext(ctx, `SELECT kind, source, source_id FROM runner_jobs WHERE id = ?`, jobID).Scan(&kind, &source, &sourceID); err != nil {
		return unread(0, err)
	}
	if !isBabysitPushJob(source, kind) || sourceID == 0 {
		return 0, false
	}
	var prID int64
	if err := q.QueryRowContext(ctx, `SELECT pr_id FROM babysits WHERE id = ?`, sourceID).Scan(&prID); err != nil {
		return unread(0, err)
	}
	active, _, err := s.activePROverlapApplyForQ(ctx, q, prID)
	if err != nil {
		return unread(prID, err)
	}
	if active != nil {
		return prID, true
	}
	return 0, false
}

// reconcileJobBabysitPushQ reports whether queued pr_reconcile jobID is a
// Stage-2 apply push job any of whose gated PRs (target/child for ActionStack;
// both keep and close PRs for ActionConsolidate) currently has a running
// non-audit babysit or babysit_held push job (mirroring isBabysitPushJob in
// SQL), preventing concurrent pushes without deadlocking when both jobs are
// queued (WP-2735, 5834.3). It defers too when that can't be read.
func (s *Service) reconcileJobBabysitPushQ(ctx context.Context, q kernel.Queryer, jobID int64) (int64, bool) {
	var gatedPRID int64
	// #nosec G202 -- overlapStage2GatedPRSQL is a fixed SQL constant; values are bound
	err := q.QueryRowContext(ctx, `SELECT b.pr_id
		FROM pr_overlaps o
		JOIN babysits b ON `+overlapStage2GatedPRSQL("b.pr_id")+`
		JOIN runner_jobs j ON (j.source_id = b.id OR j.id = b.job_id)
		WHERE o.runner_job_id = ?
		  AND o.status = ?
		  AND o.stage = ?
		  AND j.state = 'running'
		  AND j.source IN (?, ?)
		  AND j.kind != ?
		LIMIT 1`,
		jobID, proverlap.StatusApplying, proverlap.StageApply,
		babysitSource, babysitHeldSource, JobAudit).Scan(&gatedPRID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read babysit pushes gating a Stage-2 PR overlap apply", "job", jobID, "err", err)
		}
		return 0, true
	}
	return gatedPRID, true
}

// recordOverlapApplyHeads records, as a runner claims Stage-2 apply job jobID,
// the heads the run starts on. Commits pushed while it waited in the queue are
// in the branches it clones, so they must not read as ones it never saw and
// spend an apply attempt on a re-run (5961.1). This covers stacked pairs, which
// detection no longer visits.
func recordOverlapApplyHeads(ctx context.Context, t *tx, jobID int64) error {
	_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
		SET low_head_sha = coalesce((SELECT nullif(head_sha, '') FROM pull_requests WHERE id = low_pr_id), low_head_sha),
		    high_head_sha = coalesce((SELECT nullif(head_sha, '') FROM pull_requests WHERE id = high_pr_id), high_head_sha)
		WHERE runner_job_id = ? AND status = ? AND stage = ?`,
		jobID, proverlap.StatusApplying, proverlap.StageApply)
	return err
}

func isPROverlapBabysitWaitNote(note string) bool {
	return strings.HasPrefix(note, prOverlapWaitBabysitPrefix) ||
		strings.HasPrefix(note, prOverlapWaitHeldPushPrefix)
}

// resumeDeferredPROverlapApplyForPR dispatches every Stage-2 apply gating prID
// that deferred for a running babysit round or protected-file push, as that
// push ends (WP-2735, 5831.2, 5961.2). Rows parked for other reasons are left
// alone (5869.2). Its locking is dispatchPROverlapApplies'.
func (s *Service) resumeDeferredPROverlapApplyForPR(ctx context.Context, prID int64) {
	_ = s.dispatchPROverlapApplies(ctx, prID, false)
}

// dispatchPROverlapApplies dispatches the Stage-2 applies gating prID that wait
// for a push (see resumeDeferredPROverlapApplyForPR) and, with owed, also those
// never deferred (the gap right after Stage-1 or a re-queue cleared
// runner_job_id) or past their retry time (5961.3).
//
// It returns why a push on prID must still wait, or "": such an apply is being
// acted on by another goroutine, couldn't be read, was left without a job by a
// dispatch that didn't park it for a non-babysit reason, or is still waiting
// for an active babysit/held push on any pull request it gates (5966.1,
// c11873). It never waits for the overlap lock, because callers may hold
// prID's babysit lock and a lock holder may wait for one
// (SupersedePullRequest).
func (s *Service) dispatchPROverlapApplies(ctx context.Context, prID int64, owed bool) string {
	if prID == 0 {
		return ""
	}
	found, err := s.duePROverlapApplies(ctx, prID, owed)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read deferred Stage-2 PR overlap applies", "pr", prID, "err", err)
		}
		return prOverlapWait(0)
	}
	wait := ""
	for _, d := range found {
		if ctx.Err() != nil {
			return prOverlapWait(0)
		}
		clear, err := s.dispatchOwedPROverlapApply(ctx, d.id)
		if readFault(err) {
			s.log.WarnContext(ctx, "resume deferred Stage-2 PR overlap apply", "overlap", d.id, "pr", prID, "err", err)
		}
		if !clear {
			num := 0
			if other, err := s.prByID(ctx, s.db.R, d.other); err == nil {
				num = other.Number
			}
			wait = prOverlapWait(num)
		}
	}
	return wait
}

// duePROverlapApply is a Stage-2 apply row to dispatch and the pull request it
// pairs prID with.
type duePROverlapApply struct{ id, other int64 }

// duePROverlapApplies lists the rows dispatchPROverlapApplies dispatches, or
// an error if it couldn't read all of them.
func (s *Service) duePROverlapApplies(ctx context.Context, prID int64, owed bool) ([]duePROverlapApply, error) {
	// #nosec G202 -- overlapStage2GatedPRSQL is a fixed SQL constant; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT o.id, CASE WHEN o.low_pr_id = ? THEN o.high_pr_id ELSE o.low_pr_id END
		FROM pr_overlaps o
		WHERE o.status = ?
		  AND o.stage = ?
		  AND o.runner_job_id IS NULL
		  AND o.attempts < ?
		  AND (o.next_retry_at IS NOT NULL AND (o.outcome_note LIKE ? OR o.outcome_note LIKE ?)
		    OR ? AND (o.next_retry_at IS NULL OR o.next_retry_at <= ?))
		  AND `+overlapStage2GatedPRSQL("?")+`
		ORDER BY o.updated_at ASC, o.id ASC`,
		prID,
		proverlap.StatusApplying, proverlap.StageApply, prReconcileApplyMaxAttempts,
		prOverlapWaitBabysitPrefix+"%", prOverlapWaitHeldPushPrefix+"%", owed, s.nowMS(),
		prID, prID, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []duePROverlapApply
	for rows.Next() {
		var d duePROverlapApply
		if err := rows.Scan(&d.id, &d.other); err != nil {
			return nil, err
		}
		found = append(found, d)
	}
	return found, rows.Err()
}

// dispatchOwedPROverlapApply dispatches overlap row id and reports whether a
// new push on a gated PR may go ahead. It judges by the row afterwards, since
// dispatch also returns nil when it did nothing (heads moved under it, a lost
// CAS): a Stage-2 apply still without a job holds the push unless dispatch is
// off for the repository or the row was parked in the future for a non-babysit
// reason (5966.1, c11873).
func (s *Service) dispatchOwedPROverlapApply(ctx context.Context, id int64) (bool, error) {
	unlock, ok := s.overlapLocks.tryLock(id)
	if !ok {
		return false, nil
	}
	defer unlock()
	derr := s.dispatchPROverlapReconcileLocked(ctx, id)
	if errors.Is(derr, errPROverlapDispatchOff) {
		return true, nil
	}
	row, err := s.prOverlapByID(ctx, s.db.R, id)
	if missingOrDenied(err) {
		return true, derr
	}
	if err != nil {
		return false, err
	}
	if row.RunnerJobID != 0 || row.Status != proverlap.StatusApplying || row.Stage != proverlap.StageApply ||
		row.Attempts >= prReconcileApplyMaxAttempts {
		return true, derr
	}
	if derr != nil || isPROverlapBabysitWaitNote(row.OutcomeNote) {
		return false, derr
	}
	return row.NextRetryAt != nil && row.NextRetryAt.After(s.now()), nil
}

// holdPushForPROverlapApply is asked before a babysit push job (a round or a
// held change) is enqueued on prID. It first gives any Stage-2 apply owed a
// job its own, so that job is older than the push and runners take it first,
// however the round before ended. It returns why the push must wait, or "".
func (s *Service) holdPushForPROverlapApply(ctx context.Context, prID int64) string {
	wait := s.dispatchPROverlapApplies(ctx, prID, true)
	active, otherNum, err := s.activePROverlapApplyForQ(ctx, s.db.R, prID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read active Stage-2 PR overlap apply", "pr", prID, "err", err)
		}
		return prOverlapWait(0)
	}
	if active != nil {
		return prOverlapWait(otherNum)
	}
	return wait
}

// overlapHoldReasonAt is the single source of truth for whether overlap row r
// currently holds pr from auto-merging at time now, given pr (already verified
// eligible) and its sibling PR other (which may be merged/closed).
//
// Keeping every hold rule in one Go function (paired directly with
// reconcileStaleOverlapRow) eliminates the multi-branch SQL/Go drift that
// previously dropped holds on Stage-2 partial protected-file escalations,
// Stage-2 clean escalations on stacked PRs, and pushed-stack retargets.
func overlapHoldReasonAt(r *prOverlapRow, pr, other *PullRequest, now time.Time) (string, *time.Time) {
	if r == nil || !prEligibleForOverlap(pr) {
		return "", nil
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

	needsPersonMsg := fmt.Sprintf("PR overlap #%d with %s needs a person's decision (dismiss via `wp pr overlaps dismiss %d`)", r.ID, otherRef, r.ID)

	switch r.Status {
	case proverlap.StatusNeedsPerson:
		switch r.Stage {
		case proverlap.StageApply:
			// Stage-2 escalation (held protected-file changes, unfinished
			// consolidation push, or incompatible architecture on a
			// stacked/consolidated PR):
			//  - The held target PR (child in stack, keep in consolidate) stays
			//    held unconditionally while open/eligible — even after the other
			//    PR merges and afterStackMerge retargets the child to main — until
			//    a person clears/dismisses the hold.
			//  - The sibling PR stays held while the target PR is open/eligible
			//    and they remain on the same base or stacked on each other.
			targetID := overlapStage2TargetID(r)
			if targetID != 0 {
				if pr.ID == targetID {
					return needsPersonMsg, nil
				}
				if otherLive && (sameBase || stacked) {
					return needsPersonMsg, nil
				}
				return "", nil
			}
			if otherLive && (sameBase || stacked) {
				return needsPersonMsg, nil
			}
			return "", nil
		case proverlap.StageHeldRetarget:
			// Both unretargeted pushed commits AND held protected-file changes:
			// hold the child unconditionally while it is open/eligible.
			heldID := r.ChildPRID
			if heldID == 0 {
				heldID = r.TargetPRID
			}
			if heldID == 0 || pr.ID == heldID {
				return needsPersonMsg, nil
			}
			return "", nil
		case proverlap.StageRetarget:
			if pushedStackHoldsPR(r, pr, other) {
				return needsPersonMsg, nil
			}
			return "", nil
		default:
			if sameBase {
				return needsPersonMsg, nil
			}
			return "", nil
		}

	case proverlap.StatusApplying:
		switch r.Stage {
		case proverlap.StageHeldRetarget:
			heldID := r.ChildPRID
			if heldID == 0 {
				heldID = r.TargetPRID
			}
			if heldID == 0 || pr.ID == heldID {
				return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef), nil
			}
			return "", nil
		case proverlap.StageRetarget:
			if pushedStackHoldsPR(r, pr, other) {
				return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef), nil
			}
			return "", nil
		default:
			// Parent-PR unblocking: once the child is retargeted onto parent's head,
			// Stage-2 ActionStack apply mutates only child_pr_id, never parent_pr_id (WP-2730).
			if overlapIsStackApplyParent(r, pr, other) {
				return "", nil
			}
			// While a Stage-2 push job is actively running or awaiting finish
			// handling on targetPR, keep targetPR held even if the sibling PR
			// just ended or bases changed: the runner may have pushed partial
			// commits or withheld protected-file edits that handleReconcileJobFinished
			// has not inspected yet (5572.1).
			if r.RunnerJobID != 0 {
				if targetID := overlapStage2TargetID(r); targetID == 0 || pr.ID == targetID {
					return fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef), nil
				}
			}
			if !otherLive {
				return "", nil
			}
			if sameBase || (r.Action == proverlap.ActionStack && stacked) {
				why := fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef)
				if r.RunnerJobID == 0 && !now.IsZero() {
					if overlapDeferralExpired(r, now) {
						return "", nil
					}
					if r.DeferCount > 0 {
						if started := overlapStageStart(r); !started.IsZero() {
							deadline := started.Add(prReconcileApplyDeferMax)
							return why, &deadline
						}
					}
				}
				return why, nil
			}
			return "", nil
		}

	case proverlap.StatusQueued, proverlap.StatusRunning:
		if r.RunnerJobID == 0 || !sameBase || (r.BaseRef != "" && pr.BaseRef != r.BaseRef) {
			return "", nil
		}
		// Front-of-line protection: a ready PR must not stall behind an unready
		// sibling during a read-only Stage-1 assessment when there are no hunk
		// conflicts, explicit relations, or forge conflicts.
		noConflictOrRel := len(r.ConflictFiles) == 0 &&
			!slices.Contains(r.Reasons, proverlap.ReasonExplicitRelation) &&
			!slices.Contains(r.Reasons, proverlap.ReasonForgeConflict)
		if noConflictOrRel && overlapPRReadyForLine(pr) && overlapSiblingUnready(other) {
			return "", nil
		}
		why := fmt.Sprintf("waiting for PR overlap reconciliation with %s", otherRef)
		if !now.IsZero() {
			limit := prReconcileAssessNoConflictHoldMax
			if len(r.ConflictFiles) > 0 {
				limit = prReconcileAssessConflictHoldMax
			}
			if started := overlapStageStart(r); !started.IsZero() {
				deadline := started.Add(limit)
				if !now.Before(deadline) {
					return "", nil
				}
				return why, &deadline
			}
		}
		return why, nil
	}
	return "", nil
}

// mergeOverlapHold reports whether an active reconciliation, pending Stage-2
// apply/retarget, or needs_person overlap escalation holds pr from auto-merging.
// Every holding row involving pr is weighed in priority order (needs_person
// ahead of active reconciliation) using overlapHoldReasonAt.
func (s *Service) mergeOverlapHold(ctx context.Context, pr *PullRequest) (string, error) {
	why, _, err := s.mergeOverlapHoldWake(ctx, pr)
	return why, err
}

func (s *Service) mergeOverlapHoldWake(ctx context.Context, pr *PullRequest) (string, *time.Time, error) {
	if !prEligibleForOverlap(pr) {
		return "", nil, nil
	}
	optOut := false
	if projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); err == nil && projectID != 0 {
		if proj, err := s.projectByID(ctx, s.db.R, projectID); err == nil && proj.Settings.NoPROverlapReconcile {
			optOut = true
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
		return "", nil, err
	}
	var candidates []*prOverlapRow
	for rows.Next() {
		r, serr := scanPROverlap(rows)
		if serr != nil {
			_ = rows.Close()
			return "", nil, serr
		}
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", nil, err
	}
	_ = rows.Close()

	now := s.now()
	for _, r := range candidates {
		// Enabling NoPROverlapReconcile releases pre-push holds (StageAssess,
		// queued/running assessments, deferred unstarted StageApply) immediately
		// (c10901), while keeping post-push safety holds intact so already-mutated
		// branches cannot auto-merge unstacked, unsuperseded, or with held
		// protected-file edits stripped out (c11163).
		if optOut && !overlapIsPostPushHold(r) {
			continue
		}
		otherID := r.HighPRID
		if otherID == pr.ID {
			otherID = r.LowPRID
		}
		other, oerr := s.loadOverlapPR(ctx, s.db.R, otherID)
		if oerr != nil {
			return "", nil, oerr
		}
		if why, wake := overlapHoldReasonAt(r, pr, other, now); why != "" {
			return why, wake, nil
		}
	}
	return "", nil, nil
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
	var finishJobID int64
	defer func() {
		if finishJobID != 0 {
			bg := withoutLineLocks(context.WithoutCancel(ctx))
			s.goBG(func() { s.handleReconcileJobFinished(bg, finishJobID) })
		}
	}()
	unlock := s.overlapLocks.lock(r.ID)
	defer unlock()
	fresh, err := s.prOverlapByID(ctx, s.db.R, r.ID)
	if err != nil {
		return
	}
	if proverlap.IsTerminal(fresh.Status) && fresh.Status != proverlap.StatusNeedsPerson {
		return
	}
	prA, prB, prErr := s.loadOverlapPRPair(ctx, s.db.R, fresh.LowPRID, fresh.HighPRID)
	if prErr != nil {
		if readFault(prErr) {
			s.log.WarnContext(ctx, "read PRs before stale PR overlap cleanup", "overlap", fresh.ID, "err", prErr)
		}
		return
	}

	// Stage-2 escalations (held protected-file changes, unfinished consolidation
	// push, or incompatible architecture on a stacked/consolidated PR) belong to
	// the held target PR and stay held until a person resolves/dismisses them or
	// that PR ends — even if the other PR merges and the target PR retargets.
	if fresh.Status == proverlap.StatusNeedsPerson && fresh.Stage == proverlap.StageApply {
		targetID := overlapStage2TargetID(fresh)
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
			if err := s.downgradeHeldRetargetToApply(ctx, fresh.ID, ""); err != nil {
				s.log.WarnContext(ctx, "preserve held protected-file hold after stack/merge", "overlap", fresh.ID, "err", err)
			}
		}
		return
	}

	if overlapHoldsPushedStack(fresh) {
		s.reconcileStalePushedStackLocked(ctx, fresh, prA, prB)
		return
	}
	if !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
		finishJobID = s.resolveOverlapOrCancelStage2Locked(ctx, fresh, prA, prB, "one or both pull requests are no longer open/eligible")
		return
	}
	stacked := (prA.HeadRef != "" && prB.BaseRef == prA.HeadRef) || (prB.HeadRef != "" && prA.BaseRef == prB.HeadRef)
	if stacked {
		if fresh.Action == proverlap.ActionStack && fresh.Status == proverlap.StatusApplying {
			// StageApply for ActionStack runs on an already-retargeted child PR.
			return
		}
		finishJobID = s.resolveOverlapOrCancelStage2Locked(ctx, fresh, prA, prB, "pull requests are now stacked")
		return
	}
	if prA.BaseRef != prB.BaseRef {
		finishJobID = s.resolveOverlapOrCancelStage2Locked(ctx, fresh, prA, prB, "pull requests no longer target the same base branch")
		return
	}
	// If both PRs moved together to a different shared base while held in
	// StatusNeedsPerson/StageAssess, keep the human hold intact and record the
	// new shared base so the stale sweep does not re-select the row (c11093).
	if fresh.BaseRef != "" && prA.BaseRef != fresh.BaseRef && fresh.Status == proverlap.StatusNeedsPerson && fresh.Stage == proverlap.StageAssess {
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			_, err := t.ExecContext(ctx, `UPDATE pr_overlaps SET base_ref = ?, updated_at = ? WHERE id = ? AND status = ? AND stage = ?`,
				prA.BaseRef, s.nowMS(), fresh.ID, proverlap.StatusNeedsPerson, proverlap.StageAssess)
			return err
		}); err != nil {
			s.log.WarnContext(ctx, "update shared base on needs_person PR overlap", "overlap", fresh.ID, "err", err)
		}
		return
	}
}

// reconcileStalePushedStackLocked is reconcileStaleOverlapRow for a pushed-stack
// StageRetarget row (overlapHoldsPushedStack). The row ends only when the child
// itself ends, is stacked on a live parent (the retarget it waited for is done),
// leaves the shared base by itself, or the parent actually merged into the
// shared base. If the parent closed/ended without merging into the shared base
// while the child still sits there, an applying row escalates to needs_person
// (keeping the merge hold) instead of resolving (5981.1). The caller holds the
// overlap lock.
func (s *Service) reconcileStalePushedStackLocked(ctx context.Context, fresh *prOverlapRow, prA, prB *PullRequest) {
	parent, child := overlapStackRoles(fresh, prA, prB)
	childID := fresh.ChildPRID
	if childID == 0 {
		childID = fresh.TargetPRID
	}
	if childID != 0 {
		if !prEligibleForOverlap(child) {
			s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "held pull request is no longer open/eligible")
			return
		}
		if pushedStackParentMergedIntoBase(fresh, parent) {
			s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "parent pull request merged into shared base")
			return
		}
		if parent != nil && prEligibleForOverlap(parent) && parent.HeadRef != "" && child.BaseRef == parent.HeadRef {
			if fresh.Status == proverlap.StatusApplying {
				// The base retarget we were waiting to retry has already taken effect.
				s.finalizeRetargetAlreadyDoneLocked(ctx, fresh, parent, child)
				return
			}
			s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests are now stacked")
			return
		}
		if !pushedStackHoldsPR(fresh, child, parent) {
			s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests no longer target the same base branch")
			return
		}
		if !prEligibleForOverlap(parent) && fresh.Status == proverlap.StatusApplying {
			if err := s.escalatePushedStackEndedParentLocked(ctx, fresh, snapshotOf(fresh), prA, prB, parent, child, false); err != nil && readFault(err) {
				s.log.WarnContext(ctx, "escalate pushed stack after parent ended", "overlap", fresh.ID, "err", err)
			}
		}
		return
	}
	// The record lost which PR is stacked on which: hold while either eligible
	// PR could still be carrying the other's unmerged commits on the shared base.
	if !prEligibleForOverlap(prA) && !prEligibleForOverlap(prB) {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "one or both pull requests are no longer open/eligible")
		return
	}
	if !pushedStackHoldsPR(fresh, prA, prB) && !pushedStackHoldsPR(fresh, prB, prA) {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, "pull requests no longer target the same base branch")
		return
	}
	if (!prEligibleForOverlap(prA) || !prEligibleForOverlap(prB)) && fresh.Status == proverlap.StatusApplying {
		if err := s.escalatePushedStackEndedParentLocked(ctx, fresh, snapshotOf(fresh), prA, prB, nil, nil, false); err != nil && readFault(err) {
			s.log.WarnContext(ctx, "escalate pushed stack after sibling ended", "overlap", fresh.ID, "err", err)
		}
	}
}

// resolveOverlapPairIfNoLongerOverlapping clears an existing non-final overlap
// row (and cancels any queued/running job) when fresh file lists confirm two
// same-base PRs no longer share overlapping files, conflicts, or relations.
// Any row protected from auto-reset (StatusNeedsPerson at any stage, or a
// pushed stack awaiting retarget) is never auto-resolved when signals disappear.
func (s *Service) resolveOverlapPairIfNoLongerOverlapping(ctx context.Context, lowID, highID int64, reason string) {
	cur, err := scanPROverlap(s.db.R.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps
		WHERE low_pr_id = ? AND high_pr_id = ?
		  AND status IN (?, ?, ?, ?)`,
		lowID, highID,
		proverlap.StatusDetected, proverlap.StatusQueued, proverlap.StatusRunning,
		proverlap.StatusApplying))
	if err != nil {
		return
	}
	var finishJobID int64
	defer func() {
		if finishJobID != 0 {
			bg := withoutLineLocks(context.WithoutCancel(ctx))
			s.goBG(func() { s.handleReconcileJobFinished(bg, finishJobID) })
		}
	}()
	unlock := s.overlapLocks.lock(cur.ID)
	defer unlock()
	fresh, err := s.prOverlapByID(ctx, s.db.R, cur.ID)
	if err != nil {
		return
	}
	if overlapProtectedFromAutoReset(fresh) {
		return
	}
	prA, prB, prErr := s.loadOverlapPRPair(ctx, s.db.R, lowID, highID)
	if prErr != nil {
		if readFault(prErr) {
			s.log.WarnContext(ctx, "read PRs before resolving non-overlapping PR overlap", "overlap", fresh.ID, "err", prErr)
		}
		return
	}
	finishJobID = s.resolveOverlapOrCancelStage2Locked(ctx, fresh, prA, prB, reason)
}

// resolveOverlapOrCancelStage2Locked resolves a stale or non-overlapping row
// without blinding handleReconcileJobFinished to an in-flight or just-finished
// Stage-2 push job on a still-open target PR (5572.1):
//   - If the Stage-2 job is still 'queued', it is withdrawn and the overlap is
//     resolved atomically inside the same SQLite write transaction (zero race
//     window for a runner to claim it).
//   - If the Stage-2 job is 'running' on an online runner (or synthetic test),
//     cooperative cancellation (cancel_requested = 1) is requested while keeping
//     runner_job_id intact so handleReconcileJobFinished inspects whether
//     commits were pushed or protected-file changes were held back.
//   - If the Stage-2 job already finished (terminal state), runner_job_id is
//     kept intact and its job ID is returned so the caller runs
//     handleReconcileJobFinished after releasing the overlap lock.
//
// The caller holds the overlap lock.
func (s *Service) resolveOverlapOrCancelStage2Locked(ctx context.Context, fresh *prOverlapRow, prA, prB *PullRequest, note string) int64 {
	if fresh == nil || fresh.Status != proverlap.StatusApplying || fresh.Stage != proverlap.StageApply || fresh.RunnerJobID == 0 {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, note)
		return 0
	}
	targetID := overlapStage2TargetID(fresh)
	var targetPR *PullRequest
	switch targetID {
	case fresh.LowPRID:
		targetPR = prA
	case fresh.HighPRID:
		targetPR = prB
	}
	targetLive := (targetPR != nil && prEligibleForOverlap(targetPR)) ||
		(targetPR == nil && (prEligibleForOverlap(prA) || prEligibleForOverlap(prB)))
	if !targetLive {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, note)
		return 0
	}

	now := s.nowMS()
	why := "PR overlap no longer applies: " + note
	var (
		jobMissing  bool
		resolved    bool
		closeReqID  int64
		kick        bool
		finishJobID int64
	)
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		cur, err := s.prOverlapByID(ctx, t, fresh.ID)
		if err != nil {
			return err
		}
		if cur.Status != proverlap.StatusApplying || cur.Stage != proverlap.StageApply || cur.RunnerJobID == 0 {
			return nil
		}
		var jState, jKind string
		var jOwner, jSize int64
		var jRunner sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT state, kind, owner_id, runner_id, log_size FROM runner_jobs WHERE id = ?`, cur.RunnerJobID).
			Scan(&jState, &jKind, &jOwner, &jRunner, &jSize); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				jobMissing = true
				return nil
			}
			return err
		}
		switch {
		case jState == "queued":
			ended, err := t.endRunnerJob(ctx, cur.RunnerJobID, "cancelled", nil, nil, why)
			if err != nil {
				return err
			}
			if !ended {
				return nil
			}
			kick = true
			if cur.RequestID != 0 {
				closeReqID = cur.RequestID
			}
			res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET status = ?, stage = ?, action = '', runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
				WHERE id = ? AND runner_job_id = ? AND status = ?`,
				proverlap.StatusResolved, proverlap.StageAssess, excerpt(note, 500), now, now,
				cur.ID, cur.RunnerJobID, proverlap.StatusApplying)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				resolved = true
			}
			return nil
		case jState == "running":
			offline := false
			if jRunner.Valid {
				var seen sql.NullInt64
				if rerr := t.QueryRowContext(ctx, `SELECT last_seen_at FROM runners WHERE id = ?`, jRunner.Int64).Scan(&seen); rerr != nil {
					if errors.Is(rerr, sql.ErrNoRows) {
						offline = true
					} else {
						return rerr
					}
				} else {
					offline = !seen.Valid || now-seen.Int64 >= runnerOnlineFor.Milliseconds()
				}
			}
			if offline {
				if _, err := t.endRunnerJob(ctx, cur.RunnerJobID, "cancelled", nil, nil, why); err != nil {
					return err
				}
				kick = true
				return nil
			}
			if _, err := t.ExecContext(ctx, `UPDATE runner_jobs SET error = CASE cancel_requested WHEN 1 THEN error ELSE ? END, cancel_requested = 1 WHERE id = ? AND state = 'running'`, why, cur.RunnerJobID); err != nil {
				return err
			}
			t.emit(&Event{Kind: EvRunnerJobUpdated, UserID: jOwner, Data: map[string]any{"job": cur.RunnerJobID, "kind": jKind, "state": "running", "size": jSize, "cancel": true}})
			kick = true
			return nil
		case runnerJobTerminal(jState):
			finishJobID = cur.RunnerJobID
			return nil
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "cancel or resolve in-flight Stage-2 PR overlap", "overlap", fresh.ID, "err", err)
		return 0
	}
	if kick {
		s.kickRunners()
	}
	if jobMissing {
		s.resolveOverlapAndCancelJobLocked(ctx, fresh.ID, fresh.LowPRID, fresh.HighPRID, note)
		return 0
	}
	if resolved && closeReqID != 0 {
		s.closeStaleRequest(context.WithoutCancel(ctx), closeReqID, "Closed automatically: PR overlap resolved ("+excerpt(note, 200)+").")
	}
	if resolved {
		s.nudgeBabysit(fresh.LowPRID, false)
		s.nudgeBabysit(fresh.HighPRID, false)
	}
	return finishJobID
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

	s.expireStaleQueuedOverlapJobs(ctx)

	// 1b. Recover any needs_person overlap whose escalation request received an
	// actionable human choice (e.g. missed EvRequestUpdated across restart).
	rRows, err := s.db.R.QueryContext(ctx, `SELECT o.request_id, r.state FROM pr_overlaps o
		JOIN requests r ON r.id = o.request_id
		WHERE o.status = ? AND o.request_id IS NOT NULL
		  AND r.decided_by IS NOT NULL
		  AND r.state = ?
		  AND lower(trim(coalesce(r.answer, ''))) IN (?, ?)
		  AND (o.next_retry_at IS NULL OR o.next_retry_at <= ?)
		ORDER BY o.id
		LIMIT 50`,
		proverlap.StatusNeedsPerson,
		RequestAnswered,
		strings.ToLower(overlapChoiceClearHold),
		strings.ToLower(overlapChoiceRetryRetarget),
		s.nowMS())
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

	// 1c. Re-file escalation requests for needs_person overlaps that never got a
	// request (transient CreateRequest failure) or whose request was auto-closed
	// without a person deciding (decided_by IS NULL), throttled by next_retry_at.
	nowRefile := s.nowMS()
	mRows, err := s.db.R.QueryContext(ctx, `SELECT o.id FROM pr_overlaps o
		LEFT JOIN requests r ON r.id = o.request_id
		WHERE o.status = ?
		  AND (o.next_retry_at IS NULL OR o.next_retry_at <= ?)
		  AND (
		      o.request_id IS NULL
		      OR r.id IS NULL
		      OR (r.state != ? AND r.decided_by IS NULL)
		  )
		ORDER BY o.id
		LIMIT 50`, proverlap.StatusNeedsPerson, nowRefile, RequestOpen)
	if err == nil {
		var missingIDs []int64
		for mRows.Next() {
			var id int64
			if mRows.Scan(&id) == nil {
				missingIDs = append(missingIDs, id)
			}
		}
		_ = mRows.Close()
		for _, id := range missingIDs {
			if ctx.Err() != nil {
				return
			}
			s.ensureOverlapEscalationRequest(ctx, id)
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
	diffCache := map[overlapDiffCacheKey]string{}
	for _, id := range prIDs {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.detectPROverlaps(ctx, id, seenPairs, diffCache, false); err != nil && readFault(err) {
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
			  AND (
			      next_retry_at IS NULL
			      OR next_retry_at <= ?
			      OR (stage = ? AND defer_count > 0 AND (defer_count >= ? OR (stage_started_at > 0 AND stage_started_at <= ?)))
			      OR (stage = ? AND defer_count > 0 AND (defer_count >= ? OR (stage_started_at > 0 AND stage_started_at <= ?)))
			  )
			ORDER BY id
			LIMIT ?`,
			afterID,
			proverlap.StatusDetected, proverlap.StageAssess, prReconcileMaxAttempts,
			proverlap.StatusApplying, proverlap.StageApply,
			proverlap.StatusApplying, proverlap.StageRetarget, proverlap.StageHeldRetarget,
			now,
			proverlap.StageAssess, prReconcileMaxDeferrals, now-prReconcileAssessDeferMax.Milliseconds(),
			proverlap.StageApply, prReconcileMaxDeferrals, now-prReconcileApplyDeferMax.Milliseconds(),
			prOverlapSweepBatch)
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

func (s *Service) expireStaleQueuedOverlapJobs(ctx context.Context) {
	nowMS := s.nowMS()
	assessCutoff := nowMS - prReconcileAssessDeferMax.Milliseconds()
	applyCutoff := nowMS - prReconcileApplyDeferMax.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT o.id, o.runner_job_id, o.status, o.stage, o.low_pr_id, o.high_pr_id
		FROM pr_overlaps o
		JOIN runner_jobs j ON j.id = o.runner_job_id
		WHERE o.runner_job_id IS NOT NULL
		  AND o.status IN (?, ?)
		  AND o.stage IN (?, ?)
		  AND j.state = 'queued'
		  AND (
		      (o.stage = ? AND j.created_at <= ?)
		      OR (o.stage = ? AND j.created_at <= ?)
		  )
		ORDER BY o.id
		LIMIT 50`,
		proverlap.StatusQueued, proverlap.StatusApplying,
		proverlap.StageAssess, proverlap.StageApply,
		proverlap.StageAssess, assessCutoff,
		proverlap.StageApply, applyCutoff)
	if err != nil {
		return
	}
	type staleQueuedJob struct {
		id     int64
		jobID  int64
		status string
		stage  string
		lowID  int64
		highID int64
	}
	var list []staleQueuedJob
	for rows.Next() {
		var item staleQueuedJob
		if serr := rows.Scan(&item.id, &item.jobID, &item.status, &item.stage, &item.lowID, &item.highID); serr != nil {
			s.log.WarnContext(ctx, "scan stale queued PR overlap job", "err", serr)
			continue
		}
		list = append(list, item)
	}
	if rerr := rows.Err(); rerr != nil {
		s.log.WarnContext(ctx, "iterate stale queued PR overlap jobs", "err", rerr)
	}
	_ = rows.Close()
	const why = "PR overlap reconciliation timed out waiting in runner queue"
	for _, item := range list {
		if ctx.Err() != nil {
			return
		}
		unlock := s.overlapLocks.lock(item.id)
		var committed bool
		err := s.write(ctx, SystemActor(), func(t *tx) error {
			cur, err := s.prOverlapByID(ctx, t, item.id)
			if err != nil {
				if overlapPRNotFound(err) {
					return nil
				}
				return err
			}
			if cur.RunnerJobID != item.jobID || cur.Status != item.status || cur.Stage != item.stage {
				return nil
			}
			var jState string
			if err := t.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, item.jobID).Scan(&jState); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			if jState != "queued" {
				return nil
			}
			ended, err := t.endRunnerJob(ctx, item.jobID, "cancelled", nil, nil, why)
			if err != nil {
				return err
			}
			if !ended {
				return nil
			}
			res, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
				WHERE id = ? AND runner_job_id = ? AND status = ?`,
				proverlap.StatusFailed, why, nowMS, nowMS, item.id, item.jobID, item.status)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				committed = true
			}
			return nil
		})
		unlock()
		if err != nil {
			s.log.WarnContext(ctx, "expire stale queued PR overlap job", "overlap", item.id, "job", item.jobID, "err", err)
			continue
		}
		if committed {
			s.log.InfoContext(ctx, "expired stale queued PR overlap job", "overlap", item.id, "job", item.jobID, "stage", item.stage)
			s.kickRunners()
			s.nudgeBabysit(item.lowID, false)
			s.nudgeBabysit(item.highID, false)
		}
	}
}
