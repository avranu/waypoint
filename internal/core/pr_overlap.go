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

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

const (
	// EvPROverlapDetected is emitted when Waypoint detects two unstacked open
	// or draft pull requests that overlap in files, hunks, or explicit issue
	// relations (WP-2565).
	EvPROverlapDetected = "pr.overlap_detected"
	// EvPRReconciled is emitted when proactive PR overlap reconciliation
	// applies a decision (stack, rebase, consolidate, keep_separate, escalate)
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
	if stage == proverlap.StageApply {
		return prReconcileApplyMaxAttempts
	}
	return prReconcileMaxAttempts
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

// onPROverlapEvent reacts to PR open/push/ready/reopen/edit and issue link or
// relation/parent changes by proactively checking for unstacked overlapping PRs.
// It subscribes to EvPRActivity (emitted once per recordPR regardless of bots
// setting, avoiding duplicate dispatches with EvPRUpdated), EvIssueLinked, and
// EvIssueUpdated (Field == "relation" or "parent").
func (s *Service) onPROverlapEvent(ctx context.Context, e *Event) {
	if e == nil {
		return
	}
	switch e.Kind {
	case EvPRActivity:
		if e.New != "opened" && e.New != "reopened" && e.New != "pushed" && e.New != "ready" && e.New != "edited" {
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
// reconciliation runner job (runner_job_id IS NOT NULL) involving prID, or nil
// when none is active. Requiring runner_job_id IS NOT NULL prevents a deferred
// StageApply row without a live job from deadlocking other overlaps or babysit.
func (s *Service) activePROverlapFor(ctx context.Context, prID int64) (*proverlap.Record, int) {
	r, err := scanPROverlap(s.db.R.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps
		WHERE (low_pr_id = ? OR high_pr_id = ?)
		  AND runner_job_id IS NOT NULL
		  AND status IN (?, ?, ?)
		ORDER BY updated_at DESC LIMIT 1`,
		prID, prID, proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying))
	if err != nil {
		return nil, 0
	}
	otherID := r.HighPRID
	if otherID == prID {
		otherID = r.LowPRID
	}
	otherNum := 0
	if other, err := s.prByID(ctx, s.db.R, otherID); err == nil {
		otherNum = other.Number
	}
	return &r.Record, otherNum
}

// mergeOverlapHold reports whether an active reconciliation job or a
// needs_person overlap escalation currently holds pr from auto-merging.
//
// A PR can overlap several others at once, so every holding row is weighed,
// not only the newest: a row whose other PR has closed or merged holds
// nothing and must not hide a live one behind it (updated_at moves on every
// detection pass, so a stale row is often the newest). A needs_person hold is
// named ahead of a running reconciliation, as the one that won't clear itself.
func (s *Service) mergeOverlapHold(ctx context.Context, pr *PullRequest) (string, error) {
	if pr == nil {
		return "", nil
	}
	var status string
	var otherNum int
	err := s.db.R.QueryRowContext(ctx, `SELECT o.status, other.number FROM pr_overlaps o
		JOIN pull_requests other ON other.id = CASE WHEN o.low_pr_id = ? THEN o.high_pr_id ELSE o.low_pr_id END
		WHERE (o.low_pr_id = ? OR o.high_pr_id = ?)
		  AND other.state IN ('open', 'draft')
		  AND (
		      (o.runner_job_id IS NOT NULL AND o.status IN (?, ?, ?))
		      OR o.status = ?
		  )
		ORDER BY o.status = ? DESC, o.updated_at DESC, o.id DESC LIMIT 1`,
		pr.ID, pr.ID, pr.ID,
		proverlap.StatusQueued, proverlap.StatusRunning, proverlap.StatusApplying,
		proverlap.StatusNeedsPerson, proverlap.StatusNeedsPerson).Scan(&status, &otherNum)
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

// DetectPROverlaps checks prID against every other open/draft non-fork PR in
// the same repo targeting the same base branch unstacked, records detected
// overlaps, and proactively triggers goal-aware reconciliation.
func (s *Service) DetectPROverlaps(ctx context.Context, prID int64) ([]*PROverlap, error) {
	return s.detectPROverlaps(ctx, prID, nil, false)
}

func (s *Service) detectPROverlaps(ctx context.Context, prID int64, seenPairs map[[2]int64]bool, forceRecheck bool) ([]*PROverlap, error) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if !prEligibleForOverlap(pr) {
		return nil, nil
	}
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil || projectID == 0 {
		return nil, nil
	}
	proj, err := s.projectByID(ctx, s.db.R, projectID)
	if err != nil || proj.Settings.NoPROverlapReconcile {
		return nil, nil
	}

	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prCols+` FROM pull_requests
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ?
		  AND id != ? AND state IN ('open', 'draft')
		  AND outside = 0 AND superseded_at IS NULL
		  AND (head_repo = '' OR head_repo = repo COLLATE NOCASE)
		ORDER BY id`, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID)
	if err != nil {
		return nil, err
	}
	var siblings []*PullRequest
	for rows.Next() {
		sib, err := scanPR(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		if prEligibleForOverlap(sib) {
			siblings = append(siblings, sib)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(siblings) == 0 {
		return nil, nil
	}

	s.loadPRFiles(ctx, pr)

	var detected []*PROverlap
	now := s.now()
	for _, sib := range siblings {
		if ctx.Err() != nil {
			break
		}
		if (pr.HeadRef != "" && sib.BaseRef == pr.HeadRef) || (sib.HeadRef != "" && pr.BaseRef == sib.HeadRef) {
			continue
		}
		low, high := pr, sib
		if high.ID < low.ID {
			low, high = high, low
		}
		pairKey := [2]int64{low.ID, high.ID}
		if seenPairs != nil {
			if seenPairs[pairKey] {
				continue
			}
			seenPairs[pairKey] = true
		}

		rels := s.issueRelationsBetweenPRs(ctx, low, high)

		// Fast-path: before calling PRDiff on the forge or opening a write tx,
		// skip pairs whose existing record already covers these exact heads and
		// relation count and is active, terminal, or cooling down.
		if !forceRecheck {
			if cur, err := scanPROverlap(s.db.R.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`, low.ID, high.ID)); err == nil {
				sameHeads := sameSHA(cur.LowHeadSHA, low.HeadSHA) && sameSHA(cur.HighHeadSHA, high.HeadSHA)
				noNewRels := len(rels) <= len(cur.Relations)
				if sameHeads && noNewRels {
					activeJob := proverlap.IsActive(cur.Status) && cur.RunnerJobID != 0
					terminal := proverlap.IsTerminal(cur.Status)
					cooling := (cur.Status == proverlap.StatusDetected || cur.Status == proverlap.StatusApplying) &&
						(cur.Attempts >= maxAttemptsForStage(cur.Stage) || (cur.NextRetryAt != nil && cur.NextRetryAt.After(now)))
					if activeJob || terminal || cooling {
						s.populateOverlapNumbers(ctx, &cur.Record)
						detected = append(detected, &cur.Record)
						continue
					}
				}
			}
		}

		s.loadPRFiles(ctx, sib)
		sumA := prToSummary(low)
		sumB := prToSummary(high)

		prelim := proverlap.DetectOverlap(sumA, sumB, rels, "", "")
		if prelim == nil {
			continue
		}
		var diffA, diffB string
		if len(prelim.SharedFiles) > 0 {
			diffA = s.readPRDiffForOverlap(ctx, low)
			diffB = s.readPRDiffForOverlap(ctx, high)
		}
		sig := proverlap.DetectOverlap(sumA, sumB, rels, diffA, diffB)
		if sig == nil {
			continue
		}

		rec, shouldDispatch, err := s.recordDetectedOverlap(ctx, projectID, low, high, sig, forceRecheck)
		if err != nil {
			s.log.WarnContext(ctx, "record detected PR overlap", "low", low.ID, "high", high.ID, "err", err)
			continue
		}
		if shouldDispatch && !proj.Settings.AgentsPaused {
			if derr := s.dispatchPROverlapReconcile(ctx, rec.ID); derr != nil {
				s.log.WarnContext(ctx, "dispatch PR overlap reconciliation", "overlap", rec.ID, "err", derr)
			} else if fresh, ferr := s.prOverlapByID(ctx, s.db.R, rec.ID); ferr == nil {
				rec = &fresh.Record
			}
		}
		s.populateOverlapNumbers(ctx, rec)
		detected = append(detected, rec)
	}
	return detected, nil
}

func prEligibleForOverlap(pr *PullRequest) bool {
	if pr == nil {
		return false
	}
	if pr.State != "open" && pr.State != "draft" {
		return false
	}
	if pr.Outside || pr.SupersededAt != nil {
		return false
	}
	if pr.BaseRef == "" || pr.HeadRef == "" {
		return false
	}
	if pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo) {
		return false
	}
	return true
}

func prToSummary(pr *PullRequest) proverlap.PRSummary {
	return proverlap.PRSummary{
		ID:        pr.ID,
		Repo:      pr.Repo,
		Number:    pr.Number,
		Title:     pr.Title,
		State:     pr.State,
		BaseRef:   pr.BaseRef,
		HeadRef:   pr.HeadRef,
		HeadSHA:   pr.HeadSHA,
		URL:       pr.URL,
		Author:    pr.Author,
		Agent:     pr.Agent,
		CIState:   pr.CIState,
		GateState: pr.GateState,
		Mergeable: pr.Mergeable,
		OpenedAt:  pr.OpenedAt,
		Files:     slices.Clone(pr.files),
	}
}

func (s *Service) readPRDiffForOverlap(ctx context.Context, pr *PullRequest) string {
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return ""
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return ""
	}
	dctx, cancel := context.WithTimeout(ctx, prReconcileDiffTimeout)
	defer cancel()
	diff, err := cl.PRDiff(dctx, f, pr.Repo, &ForgePR{
		Number: pr.Number, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef,
	})
	if err != nil {
		return ""
	}
	return diff
}

// issueRelationsBetweenPRs loads explicit issue relations (blocks, follows,
// parent, duplicates, supersedes, relates) between issues linked to low and
// issues linked to high.
func (s *Service) issueRelationsBetweenPRs(ctx context.Context, low, high *PullRequest) []proverlap.RelationSignal {
	sys := SystemActor()
	linksA, errA := s.prLinks(ctx, sys, []any{low.ID})
	linksB, errB := s.prLinks(ctx, sys, []any{high.ID})
	if errA != nil || errB != nil || len(linksA) == 0 || len(linksB) == 0 {
		return nil
	}
	aIssues := map[int64]string{}
	for _, l := range linksA {
		aIssues[l.issue.ID] = l.issue.Key
	}
	bIssues := map[int64]string{}
	for _, l := range linksB {
		bIssues[l.issue.ID] = l.issue.Key
	}

	var allIDs []any
	seen := map[int64]bool{}
	for id := range aIssues {
		if !seen[id] {
			seen[id] = true
			allIDs = append(allIDs, id)
		}
	}
	for id := range bIssues {
		if !seen[id] {
			seen[id] = true
			allIDs = append(allIDs, id)
		}
	}
	if len(allIDs) < 2 {
		return nil
	}

	var out []proverlap.RelationSignal
	seenKey := map[string]bool{}
	addSig := func(sig proverlap.RelationSignal) {
		k := fmt.Sprintf("%s:%d:%d:%s:%s", sig.Kind, sig.SourcePRID, sig.TargetPRID, sig.SourceIssue, sig.TargetIssue)
		if !seenKey[k] {
			seenKey[k] = true
			out = append(out, sig)
		}
	}

	// #nosec G202 -- idList builds fixed ? placeholders; values are bound
	q := `SELECT source_id, target_id, kind, coalesce(subkind, '')
		FROM issue_relations
		WHERE source_id IN (` + idList(len(allIDs)) + `)
		  AND target_id IN (` + idList(len(allIDs)) + `)
		  AND (kind != 'follows' OR (coalesce(basis, '') != 'inferred' AND coalesce(found, '') NOT IN ('session', 'files')))`
	args := append(slices.Clone(allIDs), allIDs...)
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err == nil {
		for rows.Next() {
			var srcID, dstID int64
			var kind, subkind string
			if rows.Scan(&srcID, &dstID, &kind, &subkind) != nil {
				continue
			}
			srcKeyA, srcInA := aIssues[srcID]
			dstKeyB, dstInB := bIssues[dstID]
			if srcInA && dstInB {
				addSig(proverlap.RelationSignal{
					Kind:        kind,
					Subkind:     subkind,
					SourcePRID:  low.ID,
					TargetPRID:  high.ID,
					SourceIssue: srcKeyA,
					TargetIssue: dstKeyB,
					Summary:     fmt.Sprintf("%s (PR #%d) %s %s (PR #%d)", srcKeyA, low.Number, kind, dstKeyB, high.Number),
				})
			}
			srcKeyB, srcInB := bIssues[srcID]
			dstKeyA, dstInA := aIssues[dstID]
			if srcInB && dstInA {
				addSig(proverlap.RelationSignal{
					Kind:        kind,
					Subkind:     subkind,
					SourcePRID:  high.ID,
					TargetPRID:  low.ID,
					SourceIssue: srcKeyB,
					TargetIssue: dstKeyA,
					Summary:     fmt.Sprintf("%s (PR #%d) %s %s (PR #%d)", srcKeyB, high.Number, kind, dstKeyA, low.Number),
				})
			}
		}
		_ = rows.Close()
	}

	// #nosec G202 -- idList builds fixed ? placeholders; values are bound
	pRows, err := s.db.R.QueryContext(ctx, `SELECT id, parent_id FROM issues WHERE id IN (`+idList(len(allIDs))+`) AND parent_id IS NOT NULL`, allIDs...)
	if err == nil {
		for pRows.Next() {
			var childID, parentID int64
			if pRows.Scan(&childID, &parentID) != nil {
				continue
			}
			if cKey, okC := aIssues[childID]; okC {
				if pKey, okP := bIssues[parentID]; okP {
					addSig(proverlap.RelationSignal{
						Kind:        "parent",
						SourcePRID:  low.ID,
						TargetPRID:  high.ID,
						SourceIssue: cKey,
						TargetIssue: pKey,
						Summary:     fmt.Sprintf("%s (PR #%d) is a child of %s (PR #%d)", cKey, low.Number, pKey, high.Number),
					})
				}
			}
			if cKey, okC := bIssues[childID]; okC {
				if pKey, okP := aIssues[parentID]; okP {
					addSig(proverlap.RelationSignal{
						Kind:        "parent",
						SourcePRID:  high.ID,
						TargetPRID:  low.ID,
						SourceIssue: cKey,
						TargetIssue: pKey,
						Summary:     fmt.Sprintf("%s (PR #%d) is a child of %s (PR #%d)", cKey, high.Number, pKey, low.Number),
					})
				}
			}
		}
		_ = pRows.Close()
	}
	return out
}

func (s *Service) recordDetectedOverlap(ctx context.Context, projectID int64, low, high *PullRequest, sig *proverlap.OverlapSignal, forceRecheck bool) (*proverlap.Record, bool, error) {
	reasonsJSON, _ := json.Marshal(sig.Reasons)
	sharedJSON, _ := json.Marshal(sig.SharedFiles)
	conflictJSON, _ := json.Marshal(sig.ConflictFiles)
	relsJSON, _ := json.Marshal(sig.Relations)

	now := s.nowMS()
	var recID int64
	var shouldDispatch bool
	var staleJobToCancel int64

	err := s.write(ctx, SystemActor(), func(t *tx) error {
		cur, err := scanPROverlap(t.QueryRowContext(ctx, `SELECT `+prOverlapCols+` FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`, low.ID, high.ID))
		if errors.Is(err, sql.ErrNoRows) {
			var sugParent any
			if sig.SuggestedParentID != 0 {
				sugParent = sig.SuggestedParentID
			}
			res, err := t.ExecContext(ctx, `INSERT INTO pr_overlaps(
				forge_id, repo, base_ref, low_pr_id, high_pr_id, low_head_sha, high_head_sha,
				status, stage, severity, reasons_json, shared_files_json, conflict_files_json,
				relations_json, suggested_parent_pr_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				low.ForgeID, low.Repo, low.BaseRef, low.ID, high.ID, low.HeadSHA, high.HeadSHA,
				proverlap.StatusDetected, proverlap.StageAssess, sig.Severity,
				string(reasonsJSON), string(sharedJSON), string(conflictJSON), string(relsJSON),
				sugParent, now, now)
			if err != nil {
				return err
			}
			recID, _ = res.LastInsertId()
			shouldDispatch = true
			t.audit(AuditEntry{
				Action: "pr.overlap", Category: AuditControl, ProjectID: projectID,
				TargetType: "pr", TargetID: low.ID, Target: fmt.Sprintf("%s#%d", low.Repo, low.Number),
				URL: low.URL, Actor: "pr overlap detector",
				Detail: fmt.Sprintf("detected %s overlap between #%d and #%d (%s)", sig.Severity, low.Number, high.Number, strings.Join(sig.Reasons, ", ")),
			})
			t.emit(&Event{
				Kind: EvPROverlapDetected, ProjectID: projectID, New: sig.Severity,
				Data: map[string]any{
					"overlap_id": recID, "low_pr_id": low.ID, "high_pr_id": high.ID,
					"low_number": low.Number, "high_number": high.Number,
					"reasons": sig.Reasons,
				},
			})
			return nil
		}
		if err != nil {
			return err
		}
		recID = cur.ID
		sameHeads := sameSHA(cur.LowHeadSHA, low.HeadSHA) && sameSHA(cur.HighHeadSHA, high.HeadSHA)
		var sugParent any
		if sig.SuggestedParentID != 0 {
			sugParent = sig.SuggestedParentID
		}
		newRels := len(sig.Relations) > len(cur.Relations)

		if sameHeads {
			// If a newly linked issue/relation arrived while StageAssess is queued,
			// or after a previous keep_separate resolution (or explicit forceRecheck
			// on resolved/failed), re-assess with full relation & task context.
			reassessQueued := cur.Status == proverlap.StatusQueued &&
				(newRels || (sig.SuggestedParentID != 0 && sig.SuggestedParentID != cur.SuggestedParentPRID))
			reassessNewRel := newRels && cur.Status == proverlap.StatusResolved
			reassessForced := forceRecheck && (cur.Status == proverlap.StatusFailed || cur.Status == proverlap.StatusDetected)
			if reassessQueued || reassessNewRel || reassessForced {
				if cur.Status == proverlap.StatusQueued && cur.RunnerJobID != 0 {
					staleJobToCancel = cur.RunnerJobID
				}
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
					SET base_ref = ?, status = ?, stage = ?, severity = ?, reasons_json = ?,
					    shared_files_json = ?, conflict_files_json = ?, relations_json = ?,
					    suggested_parent_pr_id = ?, runner_job_id = NULL, target_pr_id = NULL,
					    attempts = 0, next_retry_at = NULL, resolved_at = NULL, updated_at = ?
					WHERE id = ?`,
					low.BaseRef, proverlap.StatusDetected, proverlap.StageAssess, sig.Severity,
					string(reasonsJSON), string(sharedJSON), string(conflictJSON), string(relsJSON),
					sugParent, now, cur.ID)
				if err != nil {
					return err
				}
				shouldDispatch = true
				return nil
			}
			_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
				SET base_ref = ?, severity = ?, reasons_json = ?, shared_files_json = ?,
				    conflict_files_json = ?, relations_json = ?, suggested_parent_pr_id = ?, updated_at = ?
				WHERE id = ?`,
				low.BaseRef, sig.Severity, string(reasonsJSON), string(sharedJSON),
				string(conflictJSON), string(relsJSON), sugParent, now, cur.ID)
			if err != nil {
				return err
			}
			if (cur.Status == proverlap.StatusDetected || (cur.Status == proverlap.StatusApplying && cur.RunnerJobID == 0)) &&
				cur.Attempts < maxAttemptsForStage(cur.Stage) &&
				(cur.NextRetryAt == nil || !cur.NextRetryAt.After(s.now())) {
				shouldDispatch = true
			}
			return nil
		}

		// Heads changed since last recorded overlap.
		switch cur.Status {
		case proverlap.StatusRunning, proverlap.StatusApplying:
			if cur.RunnerJobID != 0 {
				// If a StageApply job is still queued (not yet claimed by a runner),
				// cancel it and reset immediately for the fresh heads just like StatusQueued.
				if cur.Status == proverlap.StatusApplying {
					var jState string
					if t.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, cur.RunnerJobID).Scan(&jState) == nil && jState == "queued" {
						staleJobToCancel = cur.RunnerJobID
						break
					}
				}
				// Let the running job finish; keep low_head_sha/high_head_sha at the
				// snapshot it started on so handleReconcileJobFinished detects the head
				// mismatch on completion and immediately triggers fresh detection.
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
					SET base_ref = ?, severity = ?, reasons_json = ?, shared_files_json = ?,
					    conflict_files_json = ?, relations_json = ?, suggested_parent_pr_id = ?, updated_at = ?
					WHERE id = ?`,
					low.BaseRef, sig.Severity, string(reasonsJSON), string(sharedJSON),
					string(conflictJSON), string(relsJSON), sugParent, now, cur.ID)
				return err
			}
		case proverlap.StatusDismissed:
			// Respect dismissal unless brand-new hunk conflicts emerged.
			if !forceRecheck && (len(sig.ConflictFiles) == 0 || len(cur.ConflictFiles) > 0) {
				_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
					SET low_head_sha = ?, high_head_sha = ?, base_ref = ?, updated_at = ?
					WHERE id = ?`, low.HeadSHA, high.HeadSHA, low.BaseRef, now, cur.ID)
				return err
			}
		case proverlap.StatusQueued:
			if cur.RunnerJobID != 0 {
				staleJobToCancel = cur.RunnerJobID
			}
		}

		// Reset for fresh heads.
		_, err = t.ExecContext(ctx, `UPDATE pr_overlaps
			SET base_ref = ?, low_head_sha = ?, high_head_sha = ?,
			    status = ?, stage = ?, severity = ?, reasons_json = ?, shared_files_json = ?,
			    conflict_files_json = ?, relations_json = ?, suggested_parent_pr_id = ?,
			    runner_job_id = NULL, target_pr_id = NULL, next_retry_at = NULL,
			    attempts = 0, resolved_at = NULL, updated_at = ?
			WHERE id = ?`,
			low.BaseRef, low.HeadSHA, high.HeadSHA,
			proverlap.StatusDetected, proverlap.StageAssess, sig.Severity,
			string(reasonsJSON), string(sharedJSON), string(conflictJSON), string(relsJSON),
			sugParent, now, cur.ID)
		if err != nil {
			return err
		}
		shouldDispatch = true
		t.emit(&Event{
			Kind: EvPROverlapDetected, ProjectID: projectID, New: sig.Severity,
			Data: map[string]any{
				"overlap_id": cur.ID, "low_pr_id": low.ID, "high_pr_id": high.ID,
				"low_number": low.Number, "high_number": high.Number,
				"reasons": sig.Reasons,
			},
		})
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if staleJobToCancel != 0 {
		s.cancelStepJob(context.WithoutCancel(ctx), staleJobToCancel, "PR overlap head or relations changed; re-queuing reconciliation")
	}
	fresh, err := s.prOverlapByID(ctx, s.db.R, recID)
	if err != nil {
		return nil, false, err
	}
	return &fresh.Record, shouldDispatch, nil
}

// buildPROverlapContext automatically gathers the full context for both PRs,
// their linked issues (original task prompts/descriptions + permitted human
// prompts), linked project goals (full body + parent hierarchy), project-wide
// active goals, and approved/requested ADRs, strictly enforcing ownerActor
// project/draft visibility and WP-2352 agent prompt visibility.
func (s *Service) buildPROverlapContext(ctx context.Context, row *prOverlapRow, prA, prB *PullRequest, projectID, ownerID int64, targetPR, otherPR *PullRequest, diffA, diffB string) (proverlap.ReconcileContext, string) {
	sumA := prToSummary(prA)
	sumB := prToSummary(prB)
	sumA.Description = s.prDescriptionForContext(ctx, prA)
	sumB.Description = s.prDescriptionForContext(ctx, prB)

	var ownerActor, promptActor *Actor
	if ownerID != 0 {
		if u, err := s.userByID(ctx, s.db.R, ownerID); err == nil && !u.Disabled {
			ownerActor = &Actor{User: u}
			// WP-2352 / audit 4434.1: pass an agent-marked actor to humanPromptFor
			// so another person's verbatim session prompts never enter an AI agent's
			// prompt even when ownerID is an admin.
			promptActor = &Actor{User: u, Agent: "waypoint/pr-reconcile"}
		}
	}

	var issuesA, issuesB []proverlap.IssueContext
	var issueIDsA, issueIDsB []int64
	var issueGoalsA, issueGoalsB map[int64][]string
	if ownerActor != nil {
		issuesA, issueIDsA, issueGoalsA = s.loadPRIssueContexts(ctx, prA, ownerActor, promptActor)
		issuesB, issueIDsB, issueGoalsB = s.loadPRIssueContexts(ctx, prB, ownerActor, promptActor)
	}

	allIssueIDs := append(slices.Clone(issueIDsA), issueIDsB...)
	issueKeyByID := map[int64]string{}
	for _, ic := range issuesA {
		issueKeyByID[ic.ID] = ic.Key
	}
	for _, ic := range issuesB {
		issueKeyByID[ic.ID] = ic.Key
	}

	linkedGoalIssues := map[int64][]string{}
	addGoalIssue := func(goalID int64, issueKey string) {
		if goalID == 0 || issueKey == "" {
			return
		}
		if !slices.Contains(linkedGoalIssues[goalID], issueKey) {
			linkedGoalIssues[goalID] = append(linkedGoalIssues[goalID], issueKey)
		}
	}
	for gid, keys := range issueGoalsA {
		for _, k := range keys {
			addGoalIssue(gid, k)
		}
	}
	for gid, keys := range issueGoalsB {
		for _, k := range keys {
			addGoalIssue(gid, k)
		}
	}

	var goals []proverlap.GoalContext
	var decisions []proverlap.DecisionContext
	if ownerActor != nil {
		goals = s.loadOverlapGoals(ctx, projectID, allIssueIDs, issueKeyByID, linkedGoalIssues, ownerActor)
		decisions = s.loadOverlapDecisions(ctx, projectID, allIssueIDs, ownerActor)
	}

	var hunkConflicts []proverlap.HunkConflict
	if len(row.SharedFiles) > 0 && diffA != "" && diffB != "" {
		hunkConflicts = proverlap.DetectHunkConflicts(diffA, diffB)
	}
	_, _, orderNote := proverlap.SuggestStackOrder(sumA, sumB, row.Relations)
	sugParent := row.SuggestedParentPRID
	sugChild := prB.ID
	switch sugParent {
	case prB.ID:
		sugChild = prA.ID
	case 0:
		sugParent = prA.ID
	}

	sig := proverlap.OverlapSignal{
		Severity:           row.Severity,
		Reasons:            row.Reasons,
		SharedFiles:        row.SharedFiles,
		ConflictFiles:      row.ConflictFiles,
		HunkConflicts:      hunkConflicts,
		Relations:          row.Relations,
		SuggestedParentID:  sugParent,
		SuggestedChildID:   sugChild,
		SuggestedOrderNote: orderNote,
	}

	rctx := proverlap.ReconcileContext{
		Repo:             row.Repo,
		BaseRef:          row.BaseRef,
		PRA:              sumA,
		PRB:              sumB,
		IssuesA:          issuesA,
		IssuesB:          issuesB,
		Goals:            goals,
		Decisions:        decisions,
		Signal:           sig,
		CheckedOutPR:     targetPR.Number,
		CheckedOutBranch: targetPR.HeadRef,
		OtherPR:          otherPR.Number,
		OtherBranch:      otherPR.HeadRef,
		PriorDecision:    row.Decision,
	}

	var keysA, keysB []string
	for _, ic := range issuesA {
		keysA = append(keysA, ic.Key)
	}
	for _, ic := range issuesB {
		keysB = append(keysB, ic.Key)
	}
	summary := fmt.Sprintf("#%d (%s) vs #%d (%s); %d shared file%s, %d goal%s, %d decision%s",
		prA.Number, cmp(strings.Join(keysA, ","), "no task"),
		prB.Number, cmp(strings.Join(keysB, ","), "no task"),
		len(row.SharedFiles), plural(len(row.SharedFiles)),
		len(goals), plural(len(goals)),
		len(decisions), plural(len(decisions)))
	return rctx, summary
}

func (s *Service) prDescriptionForContext(ctx context.Context, pr *PullRequest) string {
	if fp := s.footprintOf(ctx, pr.ID); fp.Ship != nil && strings.TrimSpace(fp.Ship.Body) != "" {
		return fp.Ship.Body
	}
	return s.prBodyNow(ctx, pr)
}

func (s *Service) canReadProjectItem(ctx context.Context, actor *Actor, projectID *int64) bool {
	if actor == nil {
		return false
	}
	if projectID == nil || *projectID == 0 {
		return true // global note
	}
	return s.requireProjectRole(ctx, s.db.R, actor, *projectID, RoleViewer) == nil
}

func (s *Service) loadPRIssueContexts(ctx context.Context, pr *PullRequest, ownerActor, promptActor *Actor) ([]proverlap.IssueContext, []int64, map[int64][]string) {
	// Use ownerActor (not SystemActor) so private-project issues and drafts
	// invisible to the runner owner never enter the agent prompt.
	links, err := s.prLinks(ctx, ownerActor, []any{pr.ID})
	if err != nil || len(links) == 0 {
		return nil, nil, nil
	}
	var out []proverlap.IssueContext
	var ids []int64
	goalIssues := map[int64][]string{}
	seen := map[int64]bool{}
	for _, l := range links {
		if seen[l.issue.ID] || len(out) >= prOverlapMaxIssues {
			continue
		}
		seen[l.issue.ID] = true
		is, err := s.issueByID(ctx, s.db.R, l.issue.ID, true)
		if err != nil || is.Draft {
			continue
		}
		pid := is.ProjectID
		if !s.canReadProjectItem(ctx, ownerActor, &pid) {
			continue
		}
		ids = append(ids, is.ID)
		ic := proverlap.IssueContext{
			ID:      is.ID,
			Key:     l.issue.Key,
			Type:    is.Type,
			Outside: is.Outside,
		}
		if is.Outside {
			out = append(out, ic)
			continue
		}
		ic.Title = is.Title
		ic.Description = is.Description
		var intent string
		var hpID sql.NullInt64
		if s.db.R.QueryRowContext(ctx, `SELECT coalesce(intent, ''), human_prompt_id FROM issues WHERE id = ?`, is.ID).Scan(&intent, &hpID) == nil {
			ic.Intent = intent
			if hpID.Valid && hpID.Int64 != 0 && promptActor != nil {
				if hp, err := s.humanPromptFor(ctx, s.db.R, promptActor, &pid, hpID); err == nil && hp != nil && !hp.TextHidden {
					ic.HumanPrompt = hp.Text
				}
			}
		}
		if g := s.issueGoal(ctx, s.db.R, ownerActor, is.ID, is.ProjectID); g != nil && g.Goal != nil {
			ic.GoalID = g.Goal.ID
			ic.GoalTitle = g.Goal.Title
			ic.GoalGrounding = g.Grounding
			goalIssues[g.Goal.ID] = append(goalIssues[g.Goal.ID], ic.Key)
		}
		out = append(out, ic)
	}
	return out, ids, goalIssues
}

func (s *Service) loadOverlapGoals(ctx context.Context, projectID int64, issueIDs []int64, issueKeyByID map[int64]string, linkedGoalIssues map[int64][]string, ownerActor *Actor) []proverlap.GoalContext {
	if len(issueIDs) > 0 {
		args := make([]any, 0, len(issueIDs)+3)
		args = append(args, KIssue, KDesign)
		for _, id := range issueIDs {
			args = append(args, id)
		}
		// #nosec G202 -- idList builds fixed ? placeholders; values are bound
		rows, err := s.db.R.QueryContext(ctx, `SELECT src_id, dst_id FROM knowledge_links
			WHERE src_type = ? AND dst_type = ? AND rel = 'serves' AND src_id IN (`+idList(len(issueIDs))+`)`, args...)
		if err == nil {
			for rows.Next() {
				var issID, goalID int64
				if rows.Scan(&issID, &goalID) == nil {
					if key := issueKeyByID[issID]; key != "" && !slices.Contains(linkedGoalIssues[goalID], key) {
						linkedGoalIssues[goalID] = append(linkedGoalIssues[goalID], key)
					}
				}
			}
			_ = rows.Close()
		}
	}

	var orderedIDs []int64
	seen := map[int64]bool{}
	addID := func(id int64) {
		if id == 0 || seen[id] || len(orderedIDs) >= prOverlapMaxGoals {
			return
		}
		seen[id] = true
		orderedIDs = append(orderedIDs, id)
	}

	var directIDs []int64
	for gid := range linkedGoalIssues {
		directIDs = append(directIDs, gid)
	}
	slices.Sort(directIDs)
	for _, gid := range directIDs {
		addID(gid)
	}

	if projectID != 0 && len(orderedIDs) < prOverlapMaxGoals {
		rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM design_notes
			WHERE kind = 'goal' AND status = 'active'
			  AND (approved_at IS NOT NULL OR requested_by IS NOT NULL)
			  AND (project_id = ? OR project_id IS NULL)
			ORDER BY CASE WHEN project_id = ? THEN 0 ELSE 1 END, id
			LIMIT ?`, projectID, projectID, prOverlapMaxGoals)
		if err == nil {
			for rows.Next() {
				var id int64
				if rows.Scan(&id) == nil {
					addID(id)
				}
			}
			_ = rows.Close()
		}
	}

	var out []proverlap.GoalContext
	for _, gid := range orderedIDs {
		row := s.db.R.QueryRowContext(ctx, designSelect(true)+` WHERE n.id = ? AND n.kind = 'goal' AND n.status = 'active'`, gid)
		note, err := scanDesign(row)
		if err != nil {
			continue
		}
		if !s.canReadProjectItem(ctx, ownerActor, note.ProjectID) {
			continue
		}
		var parentChain []string
		for _, step := range s.goalParents(ctx, s.db.R, ownerActor, gid) {
			parentChain = append(parentChain, step.Title)
		}
		linked := slices.Clone(linkedGoalIssues[gid])
		slices.Sort(linked)
		out = append(out, proverlap.GoalContext{
			ID:           note.ID,
			Code:         note.Code,
			Title:        note.Title,
			Body:         note.Body,
			ProjectKey:   note.ProjectKey,
			LinkedIssues: linked,
			ParentChain:  parentChain,
		})
	}
	return out
}

func (s *Service) loadOverlapDecisions(ctx context.Context, projectID int64, issueIDs []int64, ownerActor *Actor) []proverlap.DecisionContext {
	var out []proverlap.DecisionContext
	seen := map[int64]bool{}
	appendNote := func(n *DesignNote) {
		if n == nil || seen[n.ID] || len(out) >= prOverlapMaxDecisions {
			return
		}
		if !s.canReadProjectItem(ctx, ownerActor, n.ProjectID) {
			return
		}
		seen[n.ID] = true
		out = append(out, proverlap.DecisionContext{
			ID:    n.ID,
			Code:  n.Code,
			Title: n.Title,
			Body:  n.Body,
		})
	}

	// 1. Active approved or person-requested ADRs linked to either PR's issues
	// (either direction in knowledge_links or via requested_issue_id).
	if len(issueIDs) > 0 {
		idArgs := make([]any, len(issueIDs))
		for i, id := range issueIDs {
			idArgs[i] = id
		}
		args := make([]any, 0, len(idArgs)*3+5)
		args = append(args, idArgs...)
		args = append(args, KDesign, KIssue)
		args = append(args, idArgs...)
		args = append(args, KIssue, KDesign)
		args = append(args, idArgs...)
		args = append(args, prOverlapMaxDecisions)
		// #nosec G202 -- fixed columns and ? placeholders; values are bound
		rows, err := s.db.R.QueryContext(ctx, designSelect(true)+` WHERE n.kind = 'decision' AND n.status = 'active'
			AND (n.approved_at IS NOT NULL OR n.requested_by IS NOT NULL)
			AND (
				n.requested_issue_id IN (`+idList(len(idArgs))+`)
				OR n.id IN (SELECT src_id FROM knowledge_links WHERE src_type = ? AND dst_type = ? AND dst_id IN (`+idList(len(idArgs))+`))
				OR n.id IN (SELECT dst_id FROM knowledge_links WHERE src_type = ? AND dst_type = ? AND src_id IN (`+idList(len(idArgs))+`))
			)
			ORDER BY n.id LIMIT ?`, args...)
		if err == nil {
			for rows.Next() {
				if n, err := scanDesign(rows); err == nil {
					appendNote(n)
				}
			}
			_ = rows.Close()
		}
	}

	// 2. Fallback to active approved project-wide ADRs if capacity remains.
	if projectID != 0 && len(out) < prOverlapMaxDecisions {
		rows, err := s.db.R.QueryContext(ctx, designSelect(true)+` WHERE n.kind = 'decision' AND n.status = 'active'
			AND n.approved_at IS NOT NULL AND n.project_id = ?
			ORDER BY n.updated_at DESC, n.id DESC LIMIT ?`, projectID, prOverlapMaxDecisions)
		if err == nil {
			for rows.Next() {
				if n, err := scanDesign(rows); err == nil {
					appendNote(n)
				}
			}
			_ = rows.Close()
		}
	}
	return out
}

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
		{"opencode", ""},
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
			ready := slices.ContainsFunc(runners, func(r *Runner) bool { return runnerCLIReady(r, pref.cli) })
			if !ready {
				continue
			}
			if pref.cli == assessorCLI {
				if s.auditModelSpent(ctx, uid, AgentModel{CLI: pref.cli, Model: pref.model}, now) {
					recordUntil(s.auditSpent.untilModel(now, uid, pref.cli, pref.model))
					if pool := quotaPoolForCLI(pref.cli, pref.model); pool != "" {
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
			return reconcileRunnerPick{ownerID: uid, cli: pref.cli, model: pref.model}
		}
	}

	if quotaUntil != nil {
		return reconcileRunnerPick{retryAfter: quotaUntil, why: "only Claude runner available and Claude quota is currently held"}
	}
	return reconcileRunnerPick{why: "no online runner with a ready CLI is available"}
}

// dispatchPROverlapReconcile enqueues a goal-aware reconciliation runner job
// for overlapID:
//   - StageAssess: read-only assessment (ReadOnly: true, Push: false, Permission: AgentRead)
//     so the agent never mutates or pushes to the wrong branch before its decision.
//   - StageApply: targeted branch integration (Push: true, Permission: AgentEditRun)
//     on the exact branch chosen in StageAssess.
func (s *Service) dispatchPROverlapReconcile(ctx context.Context, overlapID int64) error {
	unlock := s.overlapLocks.lock(overlapID)
	defer unlock()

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
	if row.Attempts >= maxAttemptsForStage(row.Stage) {
		return nil
	}

	prA, err := s.prByID(ctx, s.db.R, row.LowPRID)
	if err != nil {
		return err
	}
	prB, err := s.prByID(ctx, s.db.R, row.HighPRID)
	if err != nil {
		return err
	}
	if !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
		return s.markOverlapResolved(ctx, row.ID, proverlap.StatusResolved, "one or both pull requests are no longer open/eligible")
	}
	if row.Stage == proverlap.StageAssess && (prA.BaseRef == prB.HeadRef || prB.BaseRef == prA.HeadRef) {
		return s.markOverlapResolved(ctx, row.ID, proverlap.StatusResolved, "pull requests are already stacked")
	}

	projectID, err := s.attachedProject(ctx, s.db.R, prA.ForgeID, prA.Repo)
	if err != nil || projectID == 0 {
		return nil
	}
	proj, err := s.projectByID(ctx, s.db.R, projectID)
	if err != nil || proj.Settings.NoPROverlapReconcile || proj.Settings.AgentsPaused {
		return nil
	}

	// Do not collide with another active reconciliation job on either PR.
	if active, _ := s.activePROverlapFor(ctx, prA.ID); active != nil && active.ID != row.ID {
		return s.deferOverlapRetry(ctx, row.ID, s.now().Add(prReconcileRetryDelay), "another reconciliation is active on #"+strconv.Itoa(prA.Number))
	}
	if active, _ := s.activePROverlapFor(ctx, prB.ID); active != nil && active.ID != row.ID {
		return s.deferOverlapRetry(ctx, row.ID, s.now().Add(prReconcileRetryDelay), "another reconciliation is active on #"+strconv.Itoa(prB.Number))
	}

	// Defer if a live interactive session is actively editing either PR.
	if who, active := s.liveSessionOnPRQ(ctx, s.db.R, nil, prA); active {
		return s.deferOverlapRetry(ctx, row.ID, s.now().Add(5*time.Minute), "deferred to live session "+who+" on #"+strconv.Itoa(prA.Number))
	}
	if who, active := s.liveSessionOnPRQ(ctx, s.db.R, nil, prB); active {
		return s.deferOverlapRetry(ctx, row.ID, s.now().Add(5*time.Minute), "deferred to live session "+who+" on #"+strconv.Itoa(prB.Number))
	}

	// Pick target and other PRs.
	var targetPR, otherPR *PullRequest
	mode := proverlap.ModeAssessAndApply
	isApply := row.Stage == proverlap.StageApply && row.TargetPRID != 0
	if isApply {
		mode = proverlap.ModeExecutePlan
		if row.TargetPRID == prA.ID {
			targetPR, otherPR = prA, prB
		} else {
			targetPR, otherPR = prB, prA
		}
		// Never push concurrently with a running babysit round on targetPR;
		// withdraw any queued babysit round before enqueuing StageApply.
		if b, berr := s.activeBabysit(ctx, s.db.R, targetPR.ID); berr == nil && b != nil && b.JobID != 0 {
			if j, jerr := lookupRunnerJob(ctx, s, b.JobID); jerr == nil && j != nil {
				switch j.State {
				case "running":
					return s.deferOverlapRetry(ctx, row.ID, s.now().Add(2*time.Minute), fmt.Sprintf("waiting for running babysit round #%d on #%d", b.Round, targetPR.Number))
				case "queued":
					s.withdrawQueuedRoundWhy(ctx, b, targetPR, b.JobID, fmt.Sprintf("Withdrawn: PR overlap reconciliation with #%d is applying changes.", otherPR.Number), babysitRoundsWithdrawn)
				}
			}
		}
	} else {
		if row.SuggestedParentPRID == prB.ID {
			targetPR, otherPR = prA, prB
		} else {
			targetPR, otherPR = prB, prA
		}
	}

	pick := s.selectReconcileRunner(ctx, projectID, prA, prB)
	if pick.ownerID == 0 || pick.cli == "" {
		retryAt := s.now().Add(prReconcileRetryDelay)
		if pick.retryAfter != nil && pick.retryAfter.After(s.now()) {
			retryAt = *pick.retryAfter
		}
		return s.deferOverlapRetry(ctx, row.ID, retryAt, pick.why)
	}

	f, err := s.forgeByID(ctx, prA.ForgeID)
	if err != nil {
		return err
	}
	cloneURL := (&stepRepo{Forge: f, Repo: prA.Repo}).cloneURL()

	s.loadPRFiles(ctx, prA)
	s.loadPRFiles(ctx, prB)
	var diffA, diffB string
	if len(row.SharedFiles) > 0 {
		diffA = s.readPRDiffForOverlap(ctx, prA)
		diffB = s.readPRDiffForOverlap(ctx, prB)
	}
	rctx, ctxSummary := s.buildPROverlapContext(ctx, row, prA, prB, projectID, pick.ownerID, targetPR, otherPR, diffA, diffB)
	prompt := proverlap.RenderReconcilePrompt(rctx, mode, untrusted)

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
			KeepOnTimeout: true,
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
		return s.deferOverlapRetry(ctx, row.ID, s.now().Add(prReconcileRetryDelay), "enqueue reconciliation job failed: "+err.Error())
	}

	nextStatus := proverlap.StatusQueued
	if isApply {
		nextStatus = proverlap.StatusApplying
	}
	now := s.nowMS()
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, target_pr_id = ?, runner_job_id = ?, context_summary = ?,
			    attempts = attempts + 1, next_retry_at = NULL, outcome_note = '', updated_at = ?
			WHERE id = ?`,
			nextStatus, targetPR.ID, job.ID, ctxSummary, now, row.ID)
		return err
	}); err != nil {
		return err
	}

	// Guard against enqueue-before-update race: if the job already reached a
	// terminal state before runner_job_id was persisted, process it now.
	var jState string
	if s.db.R.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, job.ID).Scan(&jState) == nil &&
		(jState == "done" || jState == "failed" || jState == "cancelled" || jState == "timed_out") {
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() { s.handleReconcileJobFinished(bg, job.ID) })
	}
	return nil
}

func (s *Service) deferOverlapRetry(ctx context.Context, overlapID int64, retryAt time.Time, note string) error {
	now := s.nowMS()
	return s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET outcome_note = ?, next_retry_at = ?, updated_at = ?
			WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
			excerpt(note, 500), retryAt.UnixMilli(), now, overlapID,
			proverlap.StatusReconciled, proverlap.StatusResolved, proverlap.StatusDismissed, proverlap.StatusNeedsPerson)
		return err
	})
}

func (s *Service) markOverlapResolved(ctx context.Context, overlapID int64, status, note string) error {
	now := s.nowMS()
	return s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE id = ?`,
			status, excerpt(note, 500), now, now, overlapID)
		return err
	})
}

func (s *Service) markOverlapResolvedLogged(ctx context.Context, overlapID int64, status, note string) {
	if err := s.markOverlapResolved(ctx, overlapID, status, note); err != nil {
		s.log.WarnContext(ctx, "update PR overlap state", "overlap", overlapID, "status", status, "err", err)
	}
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
// in-flight reconciliation job did not run against. For StageApply, a head
// change on checkedOutPR that matches our own job's push is not external.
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
	return false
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

	defer func() {
		s.nudgeBabysit(row.LowPRID, false)
		s.nudgeBabysit(row.HighPRID, false)
	}()

	prA, errA := s.prByID(ctx, s.db.R, row.LowPRID)
	prB, errB := s.prByID(ctx, s.db.R, row.HighPRID)
	if errA != nil || errB != nil || !prEligibleForOverlap(prA) || !prEligibleForOverlap(prB) {
		s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusResolved, "one or both pull requests ended before reconciliation finished")
		return
	}

	if state != "done" {
		if overlapHeadsChanged(row, prA, prB, state, false, "", nil) {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusResolved, "heads changed while reconciliation was in flight; re-checking")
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
					WHERE id = ?`,
					retryStatus, note, retryAt.UnixMilli(), s.nowMS(), row.ID)
				return err
			}); err != nil {
				s.log.WarnContext(ctx, "schedule PR overlap reconciliation retry", "overlap", row.ID, "err", err)
			}
		} else {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed, note)
		}
		return
	}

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

	var checkedOutPR *PullRequest
	switch row.TargetPRID {
	case prA.ID:
		checkedOutPR = prA
	case prB.ID:
		checkedOutPR = prB
	}

	headsChanged := overlapHeadsChanged(row, prA, prB, state, pushed, pushedSHA, checkedOutPR)
	if headsChanged && row.Stage == proverlap.StageAssess {
		// Assessment ran against stale commits: discard its result, keep old SHAs
		// on the row, and immediately re-run detection for the fresh heads.
		s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusResolved, "heads changed while assessment was in flight; re-checking")
		recheckPRID = prA.ID
		return
	}

	dec, err := proverlap.ParseDecision(parsed.Structured, parsed.Answer)
	if err != nil {
		s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed, "invalid reconciliation output: "+err.Error())
		return
	}
	sumA, sumB := prToSummary(prA), prToSummary(prB)
	if err := proverlap.ValidateDecision(dec, sumA, sumB); err != nil {
		s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed, "invalid reconciliation decision: "+err.Error())
		return
	}

	if headsChanged && row.Stage == proverlap.StageApply {
		alreadyStackedChildPush := dec.Action == proverlap.ActionStack && pushed &&
			(prA.BaseRef == prB.HeadRef || prB.BaseRef == prA.HeadRef) &&
			(checkedOutPR == nil || pushedSHA == "" || sameSHA(checkedOutPR.HeadSHA, pushedSHA) ||
				(checkedOutPR.ID == prA.ID && sameSHA(checkedOutPR.HeadSHA, row.LowHeadSHA)) ||
				(checkedOutPR.ID == prB.ID && sameSHA(checkedOutPR.HeadSHA, row.HighHeadSHA)))
		if !alreadyStackedChildPush {
			if pushed && checkedOutPR != nil {
				s.refreshFromForge(ctx, checkedOutPR.ID)
			}
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusResolved, "heads changed while reconciliation was applying; re-checking")
			recheckPRID = prA.ID
			return
		}
	}

	projectID, err := s.attachedProject(ctx, s.db.R, prA.ForgeID, prA.Repo)
	if err != nil {
		s.log.WarnContext(ctx, "read project for PR overlap reconciliation", "overlap", row.ID, "err", err)
	}
	f, err := s.forgeByID(ctx, prA.ForgeID)
	if err != nil {
		s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed, "read forge: "+err.Error())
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
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed, "stack decision did not name valid PRs")
			return
		}
		if s.wouldCreateStackCycle(ctx, childPR, parentPR) {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed,
				fmt.Sprintf("refused stacking #%d onto #%d: would create a stack cycle", childPR.Number, parentPR.Number))
			return
		}
		if err := s.retargetPRForReconcile(ctx, f, projectID, parentPR, childPR, dec.Summary); err != nil {
			// Retry transient forge retarget errors rather than failing permanently.
			if row.Attempts < maxAttemptsForStage(row.Stage) {
				retryAt := s.now().Add(prReconcileRetryDelay)
				note := fmt.Sprintf("retargeting #%d base to %s failed (will retry): %v", childPR.Number, parentPR.HeadRef, err)
				// Park the row in the status the step-3 retry sweep looks for at
				// this stage (detected+assess, applying+apply); detected+apply is
				// never picked up.
				retryStatus := proverlap.StatusDetected
				if row.Stage == proverlap.StageApply {
					retryStatus = proverlap.StatusApplying
				}
				if werr := s.write(ctx, SystemActor(), func(t *tx) error {
					_, uerr := t.ExecContext(ctx, `UPDATE pr_overlaps
						SET status = ?, runner_job_id = NULL, outcome_note = ?, next_retry_at = ?, updated_at = ?
						WHERE id = ?`,
						retryStatus, excerpt(note, 500), retryAt.UnixMilli(), s.nowMS(), row.ID)
					return uerr
				}); werr != nil {
					s.log.WarnContext(ctx, "defer retry after retarget error", "overlap", row.ID, "err", werr)
				}
				return
			}
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed,
				fmt.Sprintf("retargeting #%d base to %s failed: %v", childPR.Number, parentPR.HeadRef, err))
			return
		}

		// Stage 1 is read-only assessment: always dispatch Stage 2 (apply) on
		// childPR to integrate origin/<parent.HeadRef>, resolve conflicts, test,
		// and push!
		if row.Stage == proverlap.StageAssess {
			note := fmt.Sprintf("retargeted #%d onto %s (#%d); dispatching branch integration on #%d", childPR.Number, parentPR.HeadRef, parentPR.Number, childPR.Number)
			if err := s.transitionOverlapToApply(ctx, row.ID, projectID, dec, parentPR.ID, childPR.ID, 0, 0, childPR.ID, note); err == nil {
				s.goBG(func() {
					if derr := s.dispatchPROverlapReconcile(ctx, row.ID); derr != nil {
						s.log.WarnContext(ctx, "dispatch stage-2 stack integration", "overlap", row.ID, "err", derr)
					}
				})
			}
			return
		}

		// Stage 2 finished on childPR.
		if parsed.HeldAll {
			reason := fmt.Sprintf("stacked #%d onto #%d, but protected-file changes were held and not pushed; human review needed", childPR.Number, parentPR.Number)
			dec.NeedsHumanReason = cmp(dec.NeedsHumanReason, reason)
			reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, dec)
			s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusNeedsPerson, parentPR.ID, childPR.ID, 0, 0, reqID, 0, "", reason, true)
			return
		}
		checkedOutChild := checkedOutPR != nil && checkedOutPR.ID == childPR.ID
		if !pushed && len(row.ConflictFiles) > 0 {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed,
				fmt.Sprintf("stacked #%d onto #%d, but stage-2 integration did not push conflict resolution commits", childPR.Number, parentPR.Number))
			return
		}
		if !pushed && !dec.ConflictsResolved {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed,
				fmt.Sprintf("stacked #%d onto #%d, but stage-2 integration did not push or confirm conflicts resolved", childPR.Number, parentPR.Number))
			return
		}

		outcomeNote := fmt.Sprintf("stacked #%d onto #%d (retargeted base to %s)", childPR.Number, parentPR.Number, parentPR.HeadRef)
		if pushed && checkedOutChild {
			outcomeNote += " and pushed reconciled commits"
		}
		s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusReconciled, parentPR.ID, childPR.ID, 0, 0, 0, childPR.ID, pushedSHA, outcomeNote, true)
		if pushed {
			s.refreshFromForge(ctx, childPR.ID)
			if pushedSHA == "" {
				s.syncOverlapHeadSHA(ctx, row.ID, childPR.ID, childPR.HeadSHA)
			}
		}

	case proverlap.ActionRebase:
		var parentID, childID int64
		targetPR := checkedOutPR
		if dec.ParentPRNumber > 0 && dec.ChildPRNumber > 0 {
			if p := byNumber(dec.ParentPRNumber); p != nil {
				parentID = p.ID
			}
			if c := byNumber(dec.ChildPRNumber); c != nil {
				childID = c.ID
				targetPR = c
			}
			if parentID != 0 && childID != 0 {
				s.setReconcileMergeAfter(ctx, projectID, childID, parentID)
			}
		}
		if targetPR == nil {
			targetPR = prB
		}
		if row.Stage == proverlap.StageAssess {
			note := fmt.Sprintf("dispatching branch reconciliation on #%d", targetPR.Number)
			if err := s.transitionOverlapToApply(ctx, row.ID, projectID, dec, parentID, childID, 0, 0, targetPR.ID, note); err == nil {
				s.goBG(func() {
					if derr := s.dispatchPROverlapReconcile(ctx, row.ID); derr != nil {
						s.log.WarnContext(ctx, "dispatch stage-2 rebase reconciliation", "overlap", row.ID, "err", derr)
					}
				})
			}
			return
		}
		if parsed.HeldAll {
			reason := fmt.Sprintf("branch reconciliation on #%d held protected-file changes and did not push; human review needed", targetPR.Number)
			dec.NeedsHumanReason = cmp(dec.NeedsHumanReason, reason)
			reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, dec)
			s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusNeedsPerson, parentID, childID, 0, 0, reqID, 0, "", reason, true)
			return
		}
		if !pushed && (len(row.ConflictFiles) > 0 || !dec.ConflictsResolved) {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed,
				fmt.Sprintf("stage-2 rebase reconciliation on #%d did not push reconciled commits", targetPR.Number))
			return
		}
		outcomeNote := fmt.Sprintf("reconciled branch %s (#%d)", targetPR.HeadRef, targetPR.Number)
		s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusReconciled, parentID, childID, 0, 0, 0, targetPR.ID, pushedSHA, outcomeNote, true)
		if pushed {
			s.refreshFromForge(ctx, targetPR.ID)
			if pushedSHA == "" {
				s.syncOverlapHeadSHA(ctx, row.ID, targetPR.ID, targetPR.HeadSHA)
			}
		}

	case proverlap.ActionConsolidate:
		keepPR := byNumber(dec.KeepPRNumber)
		closePR := byNumber(dec.ClosePRNumber)
		if keepPR == nil || closePR == nil || keepPR.ID == closePR.ID {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed, "consolidate decision did not name valid PRs")
			return
		}
		// Safety invariant: check agentSupersedeRule BEFORE pushing anything.
		// Automated consolidation never closes a person-authored PR; escalate cleanly.
		if _, _, rule, rerr := s.prepareAgentSupersede(ctx, closePR); rerr != nil || rule.allows(closePR, []*PullRequest{keepPR}) != nil {
			reason := fmt.Sprintf("consolidation recommended keeping #%d and closing #%d, but #%d requires a person's approval to supersede", keepPR.Number, closePR.Number, closePR.Number)
			dec.NeedsHumanReason = cmp(dec.NeedsHumanReason, reason)
			reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, dec)
			s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusNeedsPerson, 0, 0, keepPR.ID, closePR.ID, reqID, 0, "", reason, true)
			return
		}

		// Stage 1 is read-only: transition to Stage 2 on keepPR first.
		if row.Stage == proverlap.StageAssess {
			note := fmt.Sprintf("dispatching consolidation onto #%d (%s) before superseding #%d", keepPR.Number, keepPR.HeadRef, closePR.Number)
			if err := s.transitionOverlapToApply(ctx, row.ID, projectID, dec, 0, 0, keepPR.ID, closePR.ID, keepPR.ID, note); err == nil {
				s.goBG(func() {
					if derr := s.dispatchPROverlapReconcile(ctx, row.ID); derr != nil {
						s.log.WarnContext(ctx, "dispatch stage-2 consolidation", "overlap", row.ID, "err", derr)
					}
				})
			}
			return
		}

		// Stage 2 finished on keepPR: NEVER close closePR unless keepPR pushed
		// cleanly AND no protected-file changes were held back!
		checkedOutKeep := checkedOutPR != nil && checkedOutPR.ID == keepPR.ID
		if hasHeldProtected {
			reason := fmt.Sprintf("consolidation onto #%d held protected-file changes back; #%d was left open for human review", keepPR.Number, closePR.Number)
			dec.NeedsHumanReason = cmp(dec.NeedsHumanReason, reason)
			reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, dec)
			s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusNeedsPerson, 0, 0, keepPR.ID, closePR.ID, reqID, keepPR.ID, pushedSHA, reason, true)
			return
		}
		if !pushed || !checkedOutKeep {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed,
				fmt.Sprintf("consolidation did not push combined changes to #%d; #%d was left open", keepPR.Number, closePR.Number))
			return
		}

		s.copyPRIssueLinks(ctx, closePR, keepPR)
		supNote := fmt.Sprintf("Consolidated into #%d during proactive goal-aware PR overlap reconciliation. %s", keepPR.Number, dec.Summary)
		if _, serr := s.SupersedePullRequest(ctx, SystemActor(), closePR.ID, SupersedePRInput{
			By:   []SupersedeTarget{{Repo: keepPR.Repo, Number: keepPR.Number}},
			Note: excerpt(supNote, 500),
		}); serr != nil {
			s.markOverlapResolvedLogged(ctx, row.ID, proverlap.StatusFailed,
				fmt.Sprintf("consolidated changes pushed to #%d, but superseding #%d failed: %v", keepPR.Number, closePR.Number, serr))
			return
		}
		outcomeNote := fmt.Sprintf("consolidated #%d into #%d and superseded #%d", closePR.Number, keepPR.Number, closePR.Number)
		s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusReconciled, 0, 0, keepPR.ID, closePR.ID, 0, keepPR.ID, pushedSHA, outcomeNote, true)
		s.refreshFromForge(ctx, keepPR.ID)
		if pushedSHA == "" {
			s.syncOverlapHeadSHA(ctx, row.ID, keepPR.ID, keepPR.HeadSHA)
		}

	case proverlap.ActionKeepSeparate:
		var parentID, childID int64
		if dec.ParentPRNumber > 0 && dec.ChildPRNumber > 0 {
			if p := byNumber(dec.ParentPRNumber); p != nil {
				parentID = p.ID
			}
			if c := byNumber(dec.ChildPRNumber); c != nil {
				childID = c.ID
			}
			if parentID != 0 && childID != 0 {
				s.setReconcileMergeAfter(ctx, projectID, childID, parentID)
			}
		}
		outcomeNote := "kept pull requests separate"
		if dec.ParentPRNumber > 0 && dec.ChildPRNumber > 0 {
			outcomeNote = fmt.Sprintf("kept pull requests separate (ordered #%d to merge after #%d)", dec.ChildPRNumber, dec.ParentPRNumber)
		}
		s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusResolved, parentID, childID, 0, 0, 0, 0, "", outcomeNote, false)

	case proverlap.ActionEscalate:
		reqID := s.askAboutPROverlap(ctx, projectID, prA, prB, dec)
		outcomeNote := cmp(dec.NeedsHumanReason, dec.Summary)
		s.finalizeReconciliation(ctx, f, projectID, row.ID, prA, prB, dec, proverlap.StatusNeedsPerson, 0, 0, 0, 0, reqID, 0, "", outcomeNote, true)
	}
}

func (s *Service) transitionOverlapToApply(ctx context.Context, overlapID, projectID int64, dec *proverlap.ReconcileDecision, parentID, childID, keepID, closeID, targetID int64, note string) error {
	now := s.nowMS()
	return s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?,
			    parent_pr_id = ?, child_pr_id = ?, keep_pr_id = ?, close_pr_id = ?,
			    target_pr_id = ?, runner_job_id = NULL, decision_json = ?,
			    outcome_note = ?, next_retry_at = NULL, updated_at = ?
			WHERE id = ?`,
			proverlap.StatusApplying, proverlap.StageApply, dec.Action,
			nullID(parentID), nullID(childID), nullID(keepID), nullID(closeID),
			nullID(targetID), proverlap.RawDecision(dec),
			excerpt(note, 500), now, overlapID)
		if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvPRReconciled, ProjectID: projectID, New: proverlap.StatusApplying,
			Data: map[string]any{"overlap_id": overlapID, "action": dec.Action}})
		return nil
	})
}

func (s *Service) finalizeReconciliation(ctx context.Context, f *Forge, projectID, overlapID int64, prA, prB *PullRequest, dec *proverlap.ReconcileDecision, status string, parentID, childID, keepID, closeID, reqID, pushedPRID int64, pushedSHA, outcomeNote string, commentOnForge bool) {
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
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pr_overlaps
			SET status = ?, action = ?, runner_job_id = NULL,
			    low_head_sha = ?, high_head_sha = ?,
			    parent_pr_id = ?, child_pr_id = ?, keep_pr_id = ?, close_pr_id = ?,
			    decision_json = ?, outcome_note = ?, request_id = ?,
			    next_retry_at = NULL, updated_at = ?, resolved_at = ?
			WHERE id = ?`,
			status, dec.Action, lowSHA, highSHA,
			nullID(parentID), nullID(childID), nullID(keepID), nullID(closeID),
			proverlap.RawDecision(dec), excerpt(outcomeNote, 500), nullID(reqID),
			now, now, overlapID)
		if err != nil {
			return err
		}
		t.audit(AuditEntry{
			Action: "pr.reconcile", Category: AuditControl, ProjectID: projectID,
			TargetType: "pr", TargetID: prA.ID, Target: fmt.Sprintf("%s#%d", prA.Repo, prA.Number),
			URL: prA.URL, Actor: "pr overlap reconciliation",
			Detail: fmt.Sprintf("reconciled #%d and #%d (%s): %s", prA.Number, prB.Number, dec.Action, excerpt(outcomeNote, 200)),
		})
		t.emit(&Event{
			Kind: EvPRReconciled, ProjectID: projectID, New: status,
			Data: map[string]any{
				"overlap_id": overlapID, "low_pr_id": prA.ID, "high_pr_id": prB.ID,
				"action": dec.Action, "status": status,
			},
		})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "finalize PR overlap reconciliation", "overlap", overlapID, "err", err)
	}
	if commentOnForge {
		if prc, ok := s.Forges.(ForgePRs); ok {
			body := proverlap.FormatPRComment(dec, prToSummary(prA), prToSummary(prB), outcomeNote)
			targets := []*PullRequest{prA, prB}
			if dec.Action == proverlap.ActionConsolidate && keepID != 0 && status == proverlap.StatusReconciled {
				if keepID == prA.ID {
					targets = []*PullRequest{prA}
				} else {
					targets = []*PullRequest{prB}
				}
			}
			for _, pr := range targets {
				if c, cerr := prc.PostPRComment(ctx, f, pr.Repo, pr.Number, body); cerr == nil {
					s.noteOwnComment(ctx, pr.ID, c, 0, "", "")
				}
			}
		}
	}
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
			WHERE id = ?`, prID, pr.HeadSHA, prID, pr.HeadSHA, s.nowMS(), overlapID)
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

func (s *Service) setReconcileMergeAfter(ctx context.Context, projectID, childID, parentID int64) {
	if childID == 0 || parentID == 0 || childID == parentID {
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT INTO pr_merge_after(pr_id, after_id, created_at, created_by, created_agent)
			VALUES (?, ?, ?, NULL, 'waypoint/pr-reconcile')
			ON CONFLICT (pr_id, after_id) DO NOTHING`, childID, parentID, s.nowMS())
		if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "merge after", Data: map[string]any{"pr_id": childID, "after_id": parentID}})
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "record merge-after ordering from PR overlap reconciliation", "child", childID, "parent", parentID, "err", err)
	}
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

func (s *Service) askAboutPROverlap(ctx context.Context, projectID int64, prA, prB *PullRequest, dec *proverlap.ReconcileDecision) int64 {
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
	body := excerpt(proverlap.FormatPRComment(dec, prToSummary(prA), prToSummary(prB), "awaiting human architectural decision"), prOverlapMaxRequestBody)
	in := RequestInput{
		Project:   projectKey,
		Kind:      RequestQuestion,
		Title:     fmt.Sprintf("%s#%d & #%d: overlapping PRs need architectural decision", prA.Repo, prA.Number, prB.Number),
		Body:      body,
		Questions: []Question{{Question: question}},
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

// CheckPROverlaps is a periodic background sweep that:
//  1. Recovers any active overlap whose runner_job already finished (missed event / restart).
//  2. Scans open/draft PRs in repos with >=2 open/draft PRs on the same base
//     (deduplicating unordered pairs and skipping unchanged heads without forge calls).
//  3. Retries pending detected/applying overlaps whose retry window elapsed
//     (honoring stage-aware attempt limits).
func (s *Service) CheckPROverlaps(ctx context.Context) {
	// 1. Recover any active overlap whose runner job already ended.
	fRows, err := s.db.R.QueryContext(ctx, `SELECT o.runner_job_id FROM pr_overlaps o
		JOIN runner_jobs j ON j.id = o.runner_job_id
		WHERE o.runner_job_id IS NOT NULL
		  AND o.status IN (?, ?, ?)
		  AND j.state IN ('done', 'failed', 'cancelled', 'timed_out')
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

	// 2. Scan open/draft PRs in repos that currently have >=2 open/draft PRs on the same base.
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

	// 3. Retry pending detected/applying overlaps whose retry window elapsed.
	now := s.nowMS()
	pRows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pr_overlaps
		WHERE runner_job_id IS NULL
		  AND (
		      (status = ? AND stage = ? AND attempts < ?)
		      OR (status = ? AND stage = ? AND attempts < ?)
		  )
		  AND (next_retry_at IS NULL OR next_retry_at <= ?)
		ORDER BY updated_at
		LIMIT 50`,
		proverlap.StatusDetected, proverlap.StageAssess, prReconcileMaxAttempts,
		proverlap.StatusApplying, proverlap.StageApply, prReconcileApplyMaxAttempts,
		now)
	if err != nil {
		return
	}
	var pendingIDs []int64
	for pRows.Next() {
		var id int64
		if pRows.Scan(&id) == nil {
			pendingIDs = append(pendingIDs, id)
		}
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
}
