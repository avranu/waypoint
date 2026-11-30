package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

// AuditStageReview is the code_audits.purpose used for independent adversarial
// reviews of structured multi-stage workflow deliverables (WP-2076).
const AuditStageReview = "stage_review"

// StageFinishInput is posted by `wp stage done` to complete the active stage
// of a structured workflow and launch its independent adversarial review.
type StageFinishInput struct {
	Repo        string `json:"repo,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Worktree    string `json:"worktree,omitempty"`
	ArtifactRef string `json:"artifact_ref,omitempty"`
	Summary     string `json:"summary,omitempty"`
	RedTestsOK  bool   `json:"red_tests_ok,omitempty"`
}

// StageFinishResult reports what happened when a stage finished or settled.
type StageFinishResult struct {
	Stage         *StructuredStageRun `json:"stage"`
	NextStage     *StructuredStageRun `json:"next_stage,omitempty"`
	ReviewWait    bool                `json:"review_wait"`
	AuditID       int64               `json:"audit_id,omitempty"`
	ReviewerModel string              `json:"reviewer_model,omitempty"`
	Message       string              `json:"message"`
}

// StageAbortResult reports the result of aborting a structured workflow.
type StageAbortResult struct {
	AbortedStages   int    `json:"aborted_stages"`
	CancelledAudits int    `json:"cancelled_audits"`
	Message         string `json:"message"`
}

// GetStructuredConfig returns the effective structured workflow configuration
// for a project (and optional repository override).
func (s *Service) GetStructuredConfig(ctx context.Context, actor *Actor, projectKey, repo string) (*ResolvedStructuredConfig, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermIssuesRead); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	return s.stages.ResolveConfig(ctx, p.ID, repo)
}

// SaveStructuredConfig saves a project or per-repo structured workflow config.
// Restricted to direct humans with project Owner role so agents cannot weaken
// their own review stages.
func (s *Service) SaveStructuredConfig(ctx context.Context, actor *Actor, projectKey, repo string, in SaveStructuredConfigIn) (*ResolvedStructuredConfig, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermProjectsManage); err != nil {
		return nil, err
	}
	if err := actor.RequirePersonDirect("changing structured workflow settings"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleOwner); err != nil {
		return nil, err
	}
	return s.stages.SaveConfig(ctx, actor, p.ID, repo, in)
}

// ResetStructuredConfig removes a project or per-repo structured workflow override.
func (s *Service) ResetStructuredConfig(ctx context.Context, actor *Actor, projectKey, repo string, expectedVersion *int) (*ResolvedStructuredConfig, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermProjectsManage); err != nil {
		return nil, err
	}
	if err := actor.RequirePersonDirect("resetting structured workflow settings"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleOwner); err != nil {
		return nil, err
	}
	return s.stages.ResetConfig(ctx, actor, p.ID, repo, expectedVersion)
}

// GetStrategyOutcomes returns evidence-based outcome metrics comparing one-shot
// and structured workflows for a project (and optional repo).
func (s *Service) GetStrategyOutcomes(ctx context.Context, actor *Actor, projectKey, repo string, days int) (*StrategyOutcomeReport, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermIssuesRead); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	return s.stages.OutcomeStats(ctx, p.ID, repo, days)
}

// ActiveStageWorktrees returns worktrees/branches held by active structured
// stages visible to actor, so `wp tidy` and runner sweeps preserve them across
// clean sessions (H8).
func (s *Service) ActiveStageWorktrees(ctx context.Context, actor *Actor, projectKey string) ([]ActiveStageWorktree, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermIssuesRead); err != nil {
		return nil, err
	}
	var projectID int64
	if strings.TrimSpace(projectKey) != "" {
		p, err := s.projectByRef(ctx, s.db.R, projectKey)
		if err != nil {
			return nil, err
		}
		if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
			return nil, err
		}
		projectID = p.ID
	}
	all, err := s.stages.ActiveWorktrees(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if projectID > 0 {
		return all, nil
	}
	out := make([]ActiveStageWorktree, 0, len(all))
	vis := map[int64]bool{}
	for _, w := range all {
		ok, seen := vis[w.ProjectID]
		if !seen {
			r, rerr := s.projectRole(ctx, s.db.R, actor, w.ProjectID)
			ok = rerr == nil && r >= RoleViewer
			vis[w.ProjectID] = ok
		}
		if ok {
			out = append(out, w)
		}
	}
	return out, nil
}

// EvaluateTaskStrategy evaluates whether an issue should run as autonomous
// one-shot or blind multi-stage structured workflow using real, project-scoped
// signals (WP-2076, H9).
func (s *Service) EvaluateTaskStrategy(ctx context.Context, actor *Actor, projectKey, issueKey, repo, override string, record bool) (*StrategyDecision, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if record {
		if err := actor.CanWrite(); err != nil {
			return nil, err
		}
		if err := actor.Need(PermIssuesEdit); err != nil {
			return nil, err
		}
	} else {
		if err := actor.Need(PermIssuesRead); err != nil {
			return nil, err
		}
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	minRole := RoleViewer
	if record {
		minRole = RoleEditor
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, minRole); err != nil {
		return nil, err
	}
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, minRole, true)
	if err != nil {
		return nil, err
	}
	if iss.ProjectID != p.ID {
		return nil, ErrNotFound
	}
	normRepo := s.resolveIssueRepo(ctx, p.ID, iss.ID, repo)
	resolved, err := s.stages.ResolveConfig(ctx, p.ID, normRepo)
	if err != nil {
		return nil, err
	}
	cfg := resolved.Config
	if wfSpecs := s.workflowStageSpecs(ctx, iss); len(wfSpecs) > 0 {
		cfg.Stages = wfSpecs
	}
	signals := s.gatherStrategySignals(ctx, actor, p, iss, cfg, override)
	dec := stages.EvaluateStrategy(signals, cfg)
	dec.ProjectID = p.ID
	dec.IssueID = iss.ID
	dec.Repo = normRepo
	if record {
		id, err := s.stages.RecordDecision(ctx, actor, dec)
		if err != nil {
			return nil, err
		}
		dec.ID = id
		dec.DecidedAt = s.now().UTC()
	}
	return &dec, nil
}

// GetIssueStageRuns returns the structured workflow stage runs for an issue.
func (s *Service) GetIssueStageRuns(ctx context.Context, actor *Actor, projectKey, issueKey string) ([]StructuredStageRun, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermIssuesRead); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleViewer, false)
	if err != nil {
		return nil, err
	}
	if iss.ProjectID != p.ID {
		return nil, ErrNotFound
	}
	return s.stages.ListStages(ctx, iss.ID)
}

// StartStructuredWorkflow initializes a blind structured multi-stage workflow
// on an issue if none is currently active. Enforces project scoping (C3),
// concurrent-start uniqueness (H8), and refuses all-disabled stages (H8).
func (s *Service) StartStructuredWorkflow(ctx context.Context, actor *Actor, projectKey, issueKey, repo, branch, worktree string) ([]StructuredStageRun, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(PermIssuesEdit); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, err
	}
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleEditor, true)
	if err != nil {
		return nil, err
	}
	if iss.ProjectID != p.ID {
		return nil, ErrNotFound
	}
	if active, err := s.stages.ActiveStage(ctx, iss.ID); err != nil {
		return nil, err
	} else if active != nil {
		return s.stages.ListStages(ctx, iss.ID)
	}

	normRepo := s.resolveIssueRepo(ctx, p.ID, iss.ID, repo)
	resolved, err := s.stages.ResolveConfig(ctx, p.ID, normRepo)
	if err != nil {
		return nil, err
	}
	specs := resolved.Config.Stages
	if wfSpecs := s.workflowStageSpecs(ctx, iss); len(wfSpecs) > 0 {
		specs = wfSpecs
	}
	if len(stages.EnabledStages(specs)) == 0 {
		return nil, invalid("cannot start structured workflow: all stages are disabled")
	}

	dec, err := s.EvaluateTaskStrategy(ctx, actor, p.Key, iss.Key, normRepo, stages.StrategyStructured, true)
	if err != nil {
		return nil, err
	}
	var did *int64
	if dec.ID > 0 {
		did = &dec.ID
	}
	var sid *int64
	if actor.Session > 0 {
		v := actor.Session
		sid = &v
	}
	runs, _, err := s.stages.InitStages(ctx, actor, p.ID, iss.ID, did, normRepo, specs, branch, worktree, sid)
	return runs, err
}

// FinishStructuredStage completes the active stage (`wp stage done`), resolves
// its repo override (H8), and launches a REAL independent adversarial review
// audit via code_audits when review is enabled (C5).
func (s *Service) FinishStructuredStage(ctx context.Context, actor *Actor, projectKey, issueKey string, in StageFinishInput) (*StageFinishResult, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(PermIssuesEdit); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, err
	}
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleEditor, true)
	if err != nil {
		return nil, err
	}
	if iss.ProjectID != p.ID {
		return nil, ErrNotFound
	}
	runs, err := s.stages.ListStages(ctx, iss.ID)
	if err != nil {
		return nil, err
	}
	activeIdx := -1
	for i := range runs {
		if runs[i].State == stages.StateWorking || runs[i].State == stages.StateRevising {
			activeIdx = i
			break
		}
	}
	if activeIdx < 0 {
		return nil, invalid("issue %s has no active structured stage waiting for completion", iss.Key)
	}
	cur := runs[activeIdx]
	if r := stages.NormalizeRepo(in.Repo); r != "" {
		cur.Repo = r
	} else if cur.Repo == "" {
		cur.Repo = s.resolveIssueRepo(ctx, p.ID, iss.ID, "")
	}
	if strings.TrimSpace(in.Branch) != "" {
		cur.Branch = strings.TrimSpace(in.Branch)
	}
	if strings.TrimSpace(in.Worktree) != "" {
		cur.Worktree = strings.TrimSpace(in.Worktree)
	}
	if strings.TrimSpace(in.ArtifactRef) != "" {
		cur.ArtifactRef = strings.TrimSpace(in.ArtifactRef)
	}
	if strings.TrimSpace(in.Summary) != "" {
		cur.LastSummary = strings.TrimSpace(in.Summary)
	}
	if actor.Session > 0 {
		v := actor.Session
		cur.SessionID = &v
	}

	// Resolve effective config with the stage's repository override (H8).
	resolved, err := s.stages.ResolveConfig(ctx, p.ID, cur.Repo)
	if err != nil {
		return nil, err
	}
	reviewEnabled := cur.ReviewEnabled
	maxRounds := cur.MaxRounds
	firstModel := cur.FirstReviewModel
	followupModel := cur.FollowupReviewModel
	for _, def := range resolved.Config.Stages {
		if def.ID == cur.StageID {
			reviewEnabled = def.ReviewEnabled
			if def.MaxReviewRounds > 0 {
				maxRounds = def.MaxReviewRounds
			}
			if def.FirstReviewModel != "" {
				firstModel = def.FirstReviewModel
			}
			if def.FollowupReviewModel != "" {
				followupModel = def.FollowupReviewModel
			}
			break
		}
	}
	if reviewEnabled && maxRounds <= 0 {
		maxRounds = 3
	}
	cur.ReviewEnabled = reviewEnabled
	cur.MaxRounds = maxRounds
	cur.FirstReviewModel = firstModel
	cur.FollowupReviewModel = followupModel

	if reviewEnabled && cur.StageID != "ship" {
		if cur.ReviewRound >= maxRounds {
			reason := fmt.Sprintf("stage %q exceeded max review rounds (%d/%d) without passing", cur.StageName, cur.ReviewRound, maxRounds)
			if err := s.stages.FailStage(ctx, actor, cur, reason, 0, 0); err != nil {
				return nil, err
			}
			cur.State = stages.StateFailed
			return &StageFinishResult{Stage: &cur, Message: reason}, nil
		}
		nextRound := cur.ReviewRound + 1
		audit, reviewerLabel, err := s.launchStageReviewAudit(ctx, actor, p, iss, &cur, nextRound)
		if err != nil {
			return nil, fmt.Errorf("launch adversarial review for stage %q: %w", cur.StageName, err)
		}
		cur.ReviewRound = nextRound
		cur.State = stages.StateReviewing
		aid := audit.ID
		cur.AuditID = &aid
		if err := s.stages.UpdateStage(ctx, actor, cur, "reviewing"); err != nil {
			return nil, err
		}
		msg := fmt.Sprintf("Stage %q submitted for independent adversarial review (round %d/%d, audit #%d, reviewer %s). End your turn while the review runs.",
			cur.StageName, cur.ReviewRound, cur.MaxRounds, audit.ID, reviewerLabel)
		return &StageFinishResult{
			Stage:         &cur,
			ReviewWait:    true,
			AuditID:       audit.ID,
			ReviewerModel: reviewerLabel,
			Message:       msg,
		}, nil
	}

	return s.advanceAfterStagePassed(ctx, actor, p, iss, runs, activeIdx, cur)
}

// SettleStructuredStage manually settles a reviewing stage. Strictly restricted
// to direct humans (actor.RequirePersonDirect) so an agent can NEVER settle its
// own review with [] (C5). Non-empty findings on the final round transition the
// stage to failed rather than passing (C5).
func (s *Service) SettleStructuredStage(ctx context.Context, actor *Actor, projectKey, issueKey string, findings []string) (*StageFinishResult, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.RequirePersonDirect("manually settling a structured stage review"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(PermIssuesEdit); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, err
	}
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleEditor, true)
	if err != nil {
		return nil, err
	}
	if iss.ProjectID != p.ID {
		return nil, ErrNotFound
	}
	runs, err := s.stages.ListStages(ctx, iss.ID)
	if err != nil {
		return nil, err
	}
	idx := -1
	for i := range runs {
		if runs[i].State == stages.StateReviewing {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, invalid("issue %s has no stage currently in reviewing state", iss.Key)
	}
	reviewer := "person"
	if actor.User.Username != "" {
		reviewer = "person:" + actor.User.Username
	}
	var auditID int64
	if runs[idx].AuditID != nil {
		auditID = *runs[idx].AuditID
	}
	return s.applyStageReviewResult(ctx, actor, p, iss, runs, idx, reviewer, auditID, findings)
}

// AbortStructuredWorkflow cancels an active structured workflow on an issue,
// cancels any in-flight stage review audits, and records OutcomeAborted (H8).
// Restricted to direct humans so agents cannot abort their own blind stages.
func (s *Service) AbortStructuredWorkflow(ctx context.Context, actor *Actor, projectKey, issueKey, reason string) (*StageAbortResult, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.RequirePersonDirect("aborting a structured workflow"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(PermIssuesEdit); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, err
	}
	iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleEditor, false)
	if err != nil {
		return nil, err
	}
	if iss.ProjectID != p.ID {
		return nil, ErrNotFound
	}
	aborted, auditIDs, err := s.stages.AbortStages(ctx, actor, p.ID, iss.ID, strings.TrimSpace(reason))
	if err != nil {
		return nil, err
	}
	if aborted == 0 {
		return nil, invalid("issue %s has no active structured workflow to abort", iss.Key)
	}
	cancelled := 0
	for _, aid := range auditIDs {
		if _, err := s.CancelAudit(ctx, SystemActor(), aid); err == nil {
			cancelled++
		}
	}
	return &StageAbortResult{
		AbortedStages:   aborted,
		CancelledAudits: cancelled,
		Message:         fmt.Sprintf("Aborted structured workflow on %s (%d stage(s) aborted, %d review audit(s) cancelled).", iss.Key, aborted, cancelled),
	}, nil
}

// onStageAuditEvent automatically settles a reviewing structured stage when its
// independent code_audits row finishes (C5).
func (s *Service) onStageAuditEvent(ctx context.Context, e *Event) {
	if e.Kind != EvCodeAudit || (e.Field != "" && e.Field != "settled") {
		return
	}
	auditID, _ := e.Data["audit"].(int64)
	if auditID == 0 {
		return
	}
	cur, err := s.stages.StageByAuditID(ctx, auditID)
	if err != nil || cur == nil {
		return
	}
	a, err := s.auditRow(ctx, auditID)
	if err != nil || a == nil {
		return
	}
	switch a.Status {
	case AuditQueued, AuditRunning:
		return
	}
	p, err := s.projectByID(ctx, s.db.R, cur.ProjectID)
	if err != nil {
		return
	}
	iss, err := s.issueByID(ctx, s.db.R, cur.IssueID, true)
	if err != nil {
		return
	}
	if a.Status != AuditDone {
		reason := fmt.Sprintf("stage %q adversarial review audit #%d ended with status %s", cur.StageName, a.ID, a.Status)
		if err := s.stages.FailStage(ctx, SystemActor(), *cur, reason, 1, 0); err != nil {
			s.log.WarnContext(ctx, "structured stage: fail on audit status", "stage", cur.ID, "audit", a.ID, "err", err)
		}
		return
	}
	if err := s.loadFindings(ctx, a); err != nil {
		s.log.WarnContext(ctx, "structured stage: load audit findings", "stage", cur.ID, "audit", a.ID, "err", err)
		return
	}
	findings := make([]string, 0, len(a.Findings))
	for _, f := range a.Findings {
		if f.State == "rejected" || f.State == "fixed" {
			continue
		}
		loc := f.Path
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
		}
		line := fmt.Sprintf("[%s] %s", cmp(f.Severity, "medium"), strings.TrimSpace(f.Title))
		if loc != "" {
			line = fmt.Sprintf("[%s] %s — %s", cmp(f.Severity, "medium"), loc, strings.TrimSpace(f.Title))
		}
		if prob := strings.TrimSpace(f.Problem); prob != "" {
			line += ": " + ClipText(prob, 400, "…")
		}
		findings = append(findings, line)
	}
	runs, err := s.stages.ListStages(ctx, iss.ID)
	if err != nil {
		return
	}
	idx := -1
	for i := range runs {
		if runs[i].ID == cur.ID && runs[i].State == stages.StateReviewing {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	if _, err := s.applyStageReviewResult(ctx, SystemActor(), p, iss, runs, idx, cmp(a.Model, "audit"), a.ID, findings); err != nil {
		s.log.WarnContext(ctx, "structured stage: apply audit result", "stage", cur.ID, "audit", a.ID, "err", err)
	}
}

func (s *Service) applyStageReviewResult(ctx context.Context, actor *Actor, p *Project, iss *Issue, runs []StructuredStageRun, idx int, reviewerModel string, auditID int64, rawFindings []string) (*StageFinishResult, error) {
	cur := runs[idx]
	findings := make([]string, 0, len(rawFindings))
	for _, f := range rawFindings {
		if f = strings.TrimSpace(f); f != "" {
			findings = append(findings, f)
		}
	}
	now := s.now().UTC()
	var decID int64
	if cur.DecisionID != nil {
		decID = *cur.DecisionID
	}

	if len(findings) > 0 {
		cur.Reflexion = append(cur.Reflexion, stages.ReflexionEntry{
			Round:    cur.ReviewRound,
			Model:    reviewerModel,
			AuditID:  auditID,
			Findings: len(findings),
			Notes:    findings,
			At:       now.UnixMilli(),
		})
		// Critical fix (C5): if findings remain on the final allowed round,
		// FAIL the stage rather than silently passing it.
		if cur.ReviewRound >= cur.MaxRounds {
			reason := fmt.Sprintf("Stage %q failed adversarial review after %d/%d rounds with %d unresolved finding(s).",
				cur.StageName, cur.ReviewRound, cur.MaxRounds, len(findings))
			if err := s.stages.FailStage(ctx, actor, cur, reason, 1, len(findings)); err != nil {
				return nil, err
			}
			cur.State = stages.StateFailed
			cur.FinishedAt = &now
			cur.LastSummary = reason
			return &StageFinishResult{
				Stage:   &cur,
				Message: reason,
			}, nil
		}
		cur.State = stages.StateRevising
		cur.LastSummary = fmt.Sprintf("Round %d review found %d issue(s) to fix.", cur.ReviewRound, len(findings))
		if err := s.stages.UpdateStage(ctx, actor, cur, "revising"); err != nil {
			return nil, err
		}
		if err := s.stages.RecordOutcome(ctx, actor, iss.ID, decID, "", 1, len(findings)); err != nil {
			s.log.WarnContext(ctx, "structured stage: record review metrics", "issue", iss.Key, "err", err)
		}
		s.deliverStageHandoff(ctx, p, iss, cur, len(runs), true)
		return &StageFinishResult{
			Stage: &cur,
			Message: fmt.Sprintf("Stage %q review found %d issue(s); returned for revision (round %d/%d).",
				cur.StageName, len(findings), cur.ReviewRound, cur.MaxRounds),
		}, nil
	}

	if err := s.stages.RecordOutcome(ctx, actor, iss.ID, decID, "", 1, 0); err != nil {
		s.log.WarnContext(ctx, "structured stage: record clean review round", "issue", iss.Key, "err", err)
	}
	return s.advanceAfterStagePassed(ctx, actor, p, iss, runs, idx, cur)
}

func (s *Service) advanceAfterStagePassed(ctx context.Context, actor *Actor, p *Project, iss *Issue, runs []StructuredStageRun, idx int, cur StructuredStageRun) (*StageFinishResult, error) {
	now := s.now().UTC()
	cur.State = stages.StateDone
	cur.FinishedAt = &now
	if err := s.stages.UpdateStage(ctx, actor, cur, "done"); err != nil {
		return nil, err
	}
	var nextStage *StructuredStageRun
	for j := idx + 1; j < len(runs); j++ {
		if runs[j].State == stages.StatePending {
			nxt := runs[j]
			nxt.State = stages.StateWorking
			nxt.Repo = cmp(nxt.Repo, cur.Repo)
			nxt.Branch = cmp(nxt.Branch, cur.Branch)
			nxt.Worktree = cmp(nxt.Worktree, cur.Worktree)
			nxt.ArtifactRef = cmp(nxt.ArtifactRef, cur.ArtifactRef)
			if nxt.SessionID == nil {
				nxt.SessionID = cur.SessionID
			}
			nxt.StartedAt = &now
			if err := s.stages.UpdateStage(ctx, actor, nxt, "working"); err != nil {
				return nil, err
			}
			nextStage = &nxt
			break
		}
	}
	if nextStage != nil {
		s.deliverStageHandoff(ctx, p, iss, *nextStage, len(runs), false)
		return &StageFinishResult{
			Stage:     &cur,
			NextStage: nextStage,
			Message:   fmt.Sprintf("Stage %q complete; advanced to %q.", cur.StageName, nextStage.StageName),
		}, nil
	}
	var decID int64
	if cur.DecisionID != nil {
		decID = *cur.DecisionID
	}
	if err := s.stages.RecordOutcome(ctx, actor, iss.ID, decID, stages.OutcomeShipped, 0, 0); err != nil {
		s.log.WarnContext(ctx, "structured stage: record shipped outcome", "issue", iss.Key, "err", err)
	}
	return &StageFinishResult{
		Stage:   &cur,
		Message: fmt.Sprintf("Stage %q complete; all structured stages finished.", cur.StageName),
	}, nil
}

// launchStageReviewAudit creates and enqueues a real independent code_audits
// job for the stage (C5). Round 1 uses a competent model (FirstReviewModel or
// Grok/Sonnet/trustedAuditBar); subsequent rounds use FollowupReviewModel or
// Waypoint's default audit chain.
func (s *Service) launchStageReviewAudit(ctx context.Context, actor *Actor, p *Project, iss *Issue, cur *StructuredStageRun, round int) (*CodeAudit, string, error) {
	chain, weakest, label := s.stageReviewChain(ctx, cur, round)
	var authorModel string
	if cur.SessionID != nil && *cur.SessionID > 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE id = ?`, *cur.SessionID).Scan(&authorModel)
	}
	target := "repo"
	ref := ""
	if !cur.NonDiffReview && cur.Branch != "" {
		target = "branch"
		ref = cur.Branch
	}

	var ctxBuf strings.Builder
	fmt.Fprintf(&ctxBuf, "Structured workflow stage under adversarial review: %s (round %d/%d) for %s %q.\n", cur.StageName, round, cur.MaxRounds, iss.Key, iss.Title)
	if desc := strings.TrimSpace(iss.Description); desc != "" {
		fmt.Fprintf(&ctxBuf, "\nTask description:\n%s\n", ClipText(desc, 3000, "…"))
	}
	if cur.DoneCondition != "" {
		fmt.Fprintf(&ctxBuf, "\nStage done condition:\n%s\n", cur.DoneCondition)
	}
	if cur.ArtifactRef != "" {
		fmt.Fprintf(&ctxBuf, "\nArtifact reference: %s\n", cur.ArtifactRef)
	}
	if cur.LastSummary != "" {
		fmt.Fprintf(&ctxBuf, "\nAuthor's stage completion summary:\n%s\n", ClipText(cur.LastSummary, 2000, "…"))
	}
	if len(cur.Reflexion) > 0 {
		ctxBuf.WriteString("\nPrevious review rounds for this stage (check whether every item was genuinely fixed):\n")
		for _, r := range cur.Reflexion {
			fmt.Fprintf(&ctxBuf, "- Round %d (%s): %s\n", r.Round, cmp(r.Model, "reviewer"), strings.Join(r.Notes, "; "))
		}
	}

	instructions := stageReviewInstructions(cur)
	off := false
	in := AuditInput{
		Project:      p.Key,
		Repo:         cur.Repo,
		Target:       target,
		Ref:          ref,
		Instructions: instructions,
		Comment:      &off,
		Via:          "system",
		requestKey:   fmt.Sprintf("stage-review:%d:r%d", cur.ID, round),
		chain:        chain,
		owner:        actor.ID(),
		purpose:      AuditStageReview,
		authorModel:  authorModel,
		weakest:      weakest,
		roundContext: ctxBuf.String(),
	}
	// Strip Session from the audit request actor so raw code_audit notifications
	// never leak to a blind authoring session; stage feedback flows exclusively
	// through deliverStageHandoff and the Reflexion ledger.
	auditActor := *actor
	auditActor.Session = 0
	audit, err := s.RequestAudit(ctx, &auditActor, in)
	if err != nil {
		return nil, "", err
	}
	return audit, label, nil
}

func (s *Service) stageReviewChain(ctx context.Context, cur *StructuredStageRun, round int) (chain []AgentModel, weakest, label string) {
	if round <= 1 {
		if spec := strings.TrimSpace(cur.FirstReviewModel); spec != "" {
			if m, err := parseStageModel(spec); err == nil {
				chain = append(chain, m)
				label = auditModelName(m)
				// Add competent fallbacks if the preferred Round 1 CLI isn't on a runner.
				if m.CLI != "claude" {
					chain = append(chain, AgentModel{CLI: "claude", Model: "sonnet"})
				}
				if m.CLI == GatewayCLI {
					weakest = trustedAuditBar
				} else if _, _, why := s.gatewayTasksLLM(ctx); why == "" {
					chain = append(chain, AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel})
					weakest = trustedAuditBar
				}
				return chain, weakest, label
			}
		}
		// Competent first-round default: Grok 4.7 high, Claude Sonnet, then gateway at trustedAuditBar.
		chain = []AgentModel{
			{CLI: "cursor", Model: "grok-4.7-high"},
			{CLI: "claude", Model: "sonnet"},
		}
		if _, _, why := s.gatewayTasksLLM(ctx); why == "" {
			chain = append(chain, AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel})
			weakest = trustedAuditBar
		}
		return chain, weakest, auditModelName(chain[0])
	}
	if spec := strings.TrimSpace(cur.FollowupReviewModel); spec != "" {
		if m, err := parseStageModel(spec); err == nil {
			return []AgentModel{m}, "", auditModelName(m)
		}
	}
	chain = s.defaultAuditChain(ctx)
	if len(chain) > 0 {
		label = auditModelName(chain[0])
	} else {
		label = "default"
	}
	return chain, "", label
}

func parseStageModel(spec string) (AgentModel, error) {
	spec = strings.TrimSpace(spec)
	if strings.EqualFold(spec, "neon") {
		return AgentModel{CLI: GatewayCLI, Model: "neon"}, nil
	}
	return parseAuditModel(spec)
}

func stageReviewInstructions(cur *StructuredStageRun) string {
	switch {
	case cur.NonDiffReview:
		return "Adversarially review the implementation plan against the live codebase. Verify every file path, symbol, schema, and assumption; identify missing edge cases, security or authorization gaps, concurrency bugs, or unaddressed requirements."
	case cur.AllowRedTests:
		return "Adversarially review these failing TDD tests. Verify they test the public/package behavioral surface, genuinely fail for the missing behavior (not broken setup), cover key edge cases from the plan, and do not hardcode trivial mocks."
	case cur.StageID == "test_coverage":
		return "Adversarially review test coverage for the branch. Identify untested code paths, missing negative/authorization/error tests, concurrency races, or brittle assertions."
	default:
		return "Adversarially review this stage's deliverable against the task requirements and done condition. Find bugs, incomplete work, authorization bypasses, race conditions, and silent failures."
	}
}

// deliverStageHandoff delivers the blind stage prompt (or Reflexion revision
// prompt) to the active session, respecting FreshSession and Blind (C5).
func (s *Service) deliverStageHandoff(ctx context.Context, p *Project, iss *Issue, stage StructuredStageRun, totalStages int, isRevision bool) {
	prompt := stages.BuildStagePrompt(stage, iss.Key, totalStages)
	var sessionID int64
	if stage.SessionID != nil {
		sessionID = *stage.SessionID
	}
	if sessionID == 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions WHERE issue_id = ? AND ended_at IS NULL ORDER BY updated_at DESC LIMIT 1`, iss.ID).Scan(&sessionID)
	}
	if sessionID == 0 {
		return
	}
	now := s.nowMS()
	x, err := scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, sessionID), now)
	if err != nil || x == nil || x.EndedAt != nil {
		return
	}

	// Clean next-stage handoff on the same worktree when FreshSession is true
	// and autopilot is enabled for this session's project.
	if !isRevision && stage.FreshSession && !cliPolledSession(x) {
		on, _, err := s.autopilotFor(ctx, s.db.R, x.userID, p.ID)
		if err == nil && on {
			if err := s.enqueueFreshStageRestart(ctx, x, p, iss, stage, prompt); err == nil {
				return
			}
		}
	}

	// In-place revision (with Reflexion ledger) or non-fresh / CLI-polled handoff.
	stepKey := fmt.Sprintf("stage:%d:r%d:%s", stage.ID, stage.ReviewRound, stage.State)
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO session_messages(session_id, body, step_key, created_by, created_at, passive, agent, automation_id)
			VALUES (?,?,?,NULL,?,0,'',NULL)`, x.ID, prompt, stepKey, now)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "structured stage: queue session prompt", "session", x.ID, "stage", stage.ID, "err", err)
	}
}

func (s *Service) enqueueFreshStageRestart(ctx context.Context, x *AgentSession, p *Project, iss *Issue, stage StructuredStageRun, prompt string) error {
	if strings.TrimSpace(x.Machine) == "" {
		return errors.New("session has no machine")
	}
	user, err := s.userByID(ctx, s.db.R, x.userID)
	if err != nil {
		return err
	}
	agent, _ := s.stepAgent(ctx, s.db.R, sql.NullInt64{}, x.ID)
	held, heldErr := s.autopilotHeld(ctx, x)
	in := AutopilotJob{
		CLIID:       x.CLIID,
		Dir:         cmp(stage.Worktree, x.Cwd),
		Worktree:    stage.Worktree,
		Key:         iss.Key,
		Title:       excerpt(iss.Title, 200),
		Agent:       agent,
		Prompt:      prompt,
		Held:        held,
		HeldUnknown: heldErr != nil,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = enqueueRunnerJob(ctx, s, &Actor{User: user}, RunnerJobInput{
		Kind:      JobAutopilot,
		OwnerID:   x.userID,
		Label:     x.Machine,
		Input:     raw,
		Source:    "structured_stage",
		SourceID:  stage.ID,
		ProjectID: p.ID,
	})
	return err
}

// ensureTaskStrategy runs strategy evaluation when an issue is handed to an
// agent or autopilot (C5). Returns the active structured stage and total stage
// count if structured execution applies, or (nil, 0) for one-shot tasks.
func (s *Service) ensureTaskStrategy(ctx context.Context, actor *Actor, iss *Issue, repo string) (*StructuredStageRun, int) {
	if s.stages == nil || iss == nil {
		return nil, 0
	}
	if active, err := s.stages.ActiveStage(ctx, iss.ID); err == nil && active != nil {
		runs, lerr := s.stages.ListStages(ctx, iss.ID)
		if lerr != nil {
			s.log.WarnContext(ctx, "structured stage: list stages", "issue", iss.Key, "err", lerr)
		}
		return active, len(runs)
	}
	// If the issue already has a completed/aborted/failed batch or a recent
	// undecided strategy decision for this run, don't re-roll repeatedly.
	if runs, err := s.stages.ListStages(ctx, iss.ID); err == nil && len(runs) > 0 {
		return nil, 0
	}
	if latest, err := s.stages.LatestDecision(ctx, iss.ID); err == nil && latest != nil && latest.Outcome == "" {
		return nil, 0
	}

	p, err := s.projectByID(ctx, s.db.R, iss.ProjectID)
	if err != nil {
		return nil, 0
	}
	normRepo := s.resolveIssueRepo(ctx, p.ID, iss.ID, repo)
	resolved, err := s.stages.ResolveConfig(ctx, p.ID, normRepo)
	if err != nil {
		return nil, 0
	}
	cfg := resolved.Config
	// If the issue is explicitly attached to a Workflow whose steps configure
	// structured options (H15), honor those steps directly.
	wfSpecs := s.workflowStageSpecs(ctx, iss)
	if len(wfSpecs) > 0 {
		cfg.Stages = wfSpecs
		cfg.Mode = stages.StrategyStructured
	}
	signals := s.gatherStrategySignals(ctx, actor, p, iss, cfg, "")
	dec := stages.EvaluateStrategy(signals, cfg)
	dec.ProjectID = p.ID
	dec.IssueID = iss.ID
	dec.Repo = normRepo

	recActor := actor
	if recActor == nil || recActor.ReadOnly {
		recActor = SystemActor()
	}
	did, err := s.stages.RecordDecision(ctx, recActor, dec)
	if err != nil {
		s.log.WarnContext(ctx, "structured strategy: record decision", "issue", iss.Key, "err", err)
		return nil, 0
	}
	if dec.Strategy != stages.StrategyStructured || len(dec.Stages) == 0 {
		return nil, 0
	}
	var sid *int64
	if actor != nil && actor.Session > 0 {
		v := actor.Session
		sid = &v
	}
	runs, _, err := s.stages.InitStages(ctx, recActor, p.ID, iss.ID, &did, normRepo, dec.Stages, "", "", sid)
	if err != nil || len(runs) == 0 {
		return nil, 0
	}
	return &runs[0], len(runs)
}

// checkStructuredShipGate blocks premature `wp ship` while an issue is still in
// an earlier structured workflow stage, and marks the final `ship` stage done
// when appropriate (C5).
func (s *Service) checkStructuredShipGate(ctx context.Context, issueID int64, issueKey string) string {
	if s.stages == nil || issueID == 0 {
		return ""
	}
	runs, err := s.stages.ListStages(ctx, issueID)
	if err != nil || len(runs) == 0 {
		return ""
	}
	for _, r := range runs {
		switch r.State {
		case stages.StateWorking, stages.StateRevising:
			if r.StageID == "ship" {
				return ""
			}
			if r.Blind {
				return fmt.Sprintf("Cannot ship %s yet: complete the current deliverable and run `wp stage done %s -m \"summary\"` first.", issueKey, issueKey)
			}
			return fmt.Sprintf("Cannot ship %s yet: active structured stage %q (%s) must be completed with `wp stage done %s` first.", issueKey, r.StageName, r.State, issueKey)
		case stages.StateReviewing:
			return fmt.Sprintf("Cannot ship %s yet: independent adversarial review for stage %q is still running (round %d/%d). Wait for the review to settle.", issueKey, r.StageName, r.ReviewRound, r.MaxRounds)
		case stages.StateFailed:
			return fmt.Sprintf("Cannot ship %s: structured stage %q failed adversarial review (%s). A person must review or abort the workflow (`wp stage abort %s`).", issueKey, r.StageName, cmp(r.LastSummary, "max rounds reached"), issueKey)
		}
	}
	return ""
}

// recordShippedOutcome marks the final `ship` stage done (if present) and records
// OutcomeShipped on the issue's latest strategy decision (H9).
func (s *Service) recordShippedOutcome(ctx context.Context, issueID int64) {
	if s.stages == nil || issueID == 0 {
		return
	}
	var decID int64
	if active, err := s.stages.ActiveStage(ctx, issueID); err == nil && active != nil && active.StageID == "ship" {
		now := s.now().UTC()
		active.State = stages.StateDone
		active.FinishedAt = &now
		if err := s.stages.UpdateStage(ctx, SystemActor(), *active, "done"); err != nil {
			s.log.WarnContext(ctx, "structured stage: mark ship stage done", "issue_id", issueID, "err", err)
		}
		if active.DecisionID != nil {
			decID = *active.DecisionID
		}
	}
	if err := s.stages.RecordOutcome(ctx, SystemActor(), issueID, decID, stages.OutcomeShipped, 0, 0); err != nil {
		s.log.WarnContext(ctx, "structured strategy: record shipped outcome", "issue_id", issueID, "err", err)
	}
}

// recordReleasedOutcome records OutcomeReleased on an undecided one-shot
// decision when an issue is released (H9).
func (s *Service) recordReleasedOutcome(ctx context.Context, issueID int64) {
	if s.stages == nil || issueID == 0 {
		return
	}
	if err := s.stages.RecordOutcome(ctx, SystemActor(), issueID, 0, stages.OutcomeReleased, 0, 0); err != nil {
		s.log.WarnContext(ctx, "structured strategy: record released outcome", "issue_id", issueID, "err", err)
	}
}

// gatherStrategySignals populates every StrategySignals field from real,
// strictly project-scoped database state (H9).
func (s *Service) gatherStrategySignals(ctx context.Context, actor *Actor, p *Project, iss *Issue, cfg stages.StrategyConfig, override string) stages.StrategySignals {
	sig := stages.StrategySignals{
		IssueKey:         iss.Key,
		IssueType:        iss.Type,
		Category:         iss.Category,
		Priority:         priorityName(iss.Priority),
		DescriptionLen:   len(iss.Description),
		ExplicitOverride: strings.TrimSpace(override),
		OverrideSource:   actorOverrideSource(actor),
	}

	// Subtask count (project-scoped via parent_id).
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM issues WHERE parent_id = ? AND project_id = ?`, iss.ID, p.ID).Scan(&sig.SubtaskCount)

	// Provenance risk from real risk engine.
	if r, err := s.issueRiskByID(ctx, s.db.R, actor, iss.ID); err == nil && r != nil {
		sig.ProvenanceRisk = r.Level
	} else {
		sig.ProvenanceRisk = RiskLow
	}

	// Prior failed runs, releases, and reopens for this issue.
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND outcome IN ('expired', 'timeout', 'failed')`, iss.ID).Scan(&sig.PriorFailedRuns)
	var trReleases, runReleases int
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM task_releases WHERE issue_id = ?`, iss.ID).Scan(&trReleases)
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND outcome = 'released'`, iss.ID).Scan(&runReleases)
	sig.PriorReleases = max(trReleases, runReleases)
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE issue_id = ? AND kind = ?`, iss.ID, EvIssueReopened).Scan(&sig.PriorReopens)

	// Gather touched file paths from ready task prep + path tokens in issue text.
	paths := s.issueTouchedPaths(ctx, iss)
	sig.HasSensitiveArea = stages.DetectSensitiveArea(iss.Category, iss.Title, iss.Description, paths)

	// Hotspots and max importers from code_summary_files scoped to project p.ID.
	if len(paths) > 0 {
		sig.PrepHotspots, sig.PrepMaxImporters = s.projectFileRiskSignals(ctx, p.ID, paths)
		sig.PrepEscapes = s.projectEscapesForPaths(ctx, p.ID, paths)
	} else {
		// Fallback: project-scoped escapes in last 30 days (strictly p.ID).
		cutoff := s.now().AddDate(0, 0, -30).UnixMilli()
		_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM escapes WHERE project_id = ? AND fixed_at >= ?`, p.ID, cutoff).Scan(&sig.PrepEscapes)
	}

	// Optional WQL MatchQuery rule evaluation.
	if q := strings.TrimSpace(cfg.MatchQuery); q != "" && actor != nil {
		if matched, err := s.issueMatchesStrategyQuery(ctx, actor, p.Key, iss.ID, q); err == nil && matched {
			sig.QueryMatched = true
		}
	}

	return sig
}

func (s *Service) issueTouchedPaths(ctx context.Context, iss *Issue) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(strings.Trim(p, "./-"))
		if len(p) < 3 || strings.Contains(p, "..") || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}

	// 1. Read ready task_preps notes/bundle files if available.
	var notesJSON, bundleJSON string
	if err := s.db.R.QueryRowContext(ctx, `SELECT notes, bundle FROM task_preps WHERE issue_id = ? AND state = 'ready'`, iss.ID).Scan(&notesJSON, &bundleJSON); err == nil {
		if notesJSON != "" {
			var n PrepNotes
			if json.Unmarshal([]byte(notesJSON), &n) == nil {
				for _, f := range n.Files {
					add(f.Path)
				}
			}
		}
		if bundleJSON != "" {
			var b PrepBundle
			if json.Unmarshal([]byte(bundleJSON), &b) == nil {
				for _, f := range b.Files {
					add(f.Path)
				}
			}
		}
	}

	// 2. Also extract explicit file path tokens mentioned in title/description.
	for _, tok := range pathTokenRE.FindAllString(iss.Title+"\n"+iss.Description, 24) {
		add(tok)
	}
	return out
}

func (s *Service) projectFileRiskSignals(ctx context.Context, projectID int64, paths []string) (hotspots, maxImporters int) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT r.forge_id, r.forge_repo_id FROM project_repos r
		JOIN code_summaries c ON c.forge_id = r.forge_id AND c.forge_repo_id = r.forge_repo_id
		WHERE r.project_id = ?`, projectID)
	if err != nil {
		return 0, 0
	}
	type rk struct{ forge, repo int64 }
	var repos []rk
	for rows.Next() {
		var k rk
		if rows.Scan(&k.forge, &k.repo) == nil {
			repos = append(repos, k)
		}
	}
	_ = rows.Close()
	if len(repos) == 0 {
		return 0, 0
	}
	counted := map[string]bool{}
	for _, k := range repos {
		for _, tok := range paths {
			r2, err := s.db.R.QueryContext(ctx, `SELECT path, hotspot, importers FROM code_summary_files
				WHERE forge_id = ?1 AND forge_repo_id = ?2 AND (path = ?3 OR path LIKE '%/' || ?4 ESCAPE '\')
				ORDER BY path = ?3 DESC LIMIT 2`, k.forge, k.repo, tok, likeEscape(tok))
			if err != nil {
				continue
			}
			for r2.Next() {
				var p string
				var hot, imp int
				if r2.Scan(&p, &hot, &imp) == nil {
					key := fmt.Sprintf("%d:%d:%s", k.forge, k.repo, p)
					if counted[key] {
						continue
					}
					counted[key] = true
					if hot != 0 {
						hotspots++
					}
					if imp > maxImporters {
						maxImporters = imp
					}
				}
			}
			_ = r2.Close()
		}
	}
	return hotspots, maxImporters
}

// projectEscapesForPaths counts escapes strictly scoped to projectID whose
// traced fix files match any of the issue's touched paths (H9).
func (s *Service) projectEscapesForPaths(ctx context.Context, projectID int64, paths []string) int {
	if len(paths) == 0 {
		return 0
	}
	seen := map[int64]bool{}
	for _, tok := range paths {
		rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT e.id FROM escapes e
			JOIN fix_trace_files ftf ON ftf.pr_id = e.pr_id
			WHERE e.project_id = ?1 AND (ftf.path = ?2 OR ftf.path LIKE '%/' || ?3 ESCAPE '\')`,
			projectID, tok, likeEscape(tok))
		if err != nil {
			continue
		}
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				seen[id] = true
			}
		}
		_ = rows.Close()
	}
	return len(seen)
}

func (s *Service) issueMatchesStrategyQuery(ctx context.Context, actor *Actor, projectKey string, issueID int64, query string) (bool, error) {
	res, err := s.Search(ctx, actor, SearchParams{Project: projectKey, Query: query, Limit: 500})
	if err != nil || res == nil {
		return false, err
	}
	for _, it := range res.Issues {
		if it.ID == issueID {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) resolveIssueRepo(ctx context.Context, projectID, issueID int64, explicit string) string {
	if r := stages.NormalizeRepo(explicit); r != "" {
		return r
	}
	var prepRepo string
	if err := s.db.R.QueryRowContext(ctx, `SELECT repo FROM task_preps WHERE issue_id = ? AND repo != ''`, issueID).Scan(&prepRepo); err == nil && prepRepo != "" {
		return stages.NormalizeRepo(prepRepo)
	}
	var linkRepo string
	if err := s.db.R.QueryRowContext(ctx, `SELECT repo FROM external_links WHERE issue_id = ? AND repo != '' ORDER BY id DESC LIMIT 1`, issueID).Scan(&linkRepo); err == nil && linkRepo != "" {
		return stages.NormalizeRepo(linkRepo)
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT repo FROM project_repos WHERE project_id = ? LIMIT 2`, projectID)
	if err == nil {
		defer rows.Close()
		var repos []string
		for rows.Next() {
			var r string
			if rows.Scan(&r) == nil && r != "" {
				repos = append(repos, r)
			}
		}
		if len(repos) == 1 {
			return stages.NormalizeRepo(repos[0])
		}
	}
	return ""
}

func (s *Service) workflowStageSpecs(ctx context.Context, iss *Issue) []stages.StageSpec {
	if iss == nil || iss.WorkflowID == nil {
		return nil
	}
	w, err := s.workflowByID(ctx, s.db.R, *iss.WorkflowID)
	if err != nil || w == nil {
		return nil
	}
	specs := make([]stages.WorkflowStepSpec, 0, len(w.Steps))
	for _, st := range w.Steps {
		specs = append(specs, stages.WorkflowStepSpec{
			Name:                st.Name,
			Instructions:        st.Instructions,
			FreshSession:        st.FreshSession,
			Blind:               st.Blind,
			ReviewEnabled:       st.ReviewEnabled,
			FirstReviewModel:    st.FirstReviewModel,
			FollowupReviewModel: st.FollowupReviewModel,
			MaxReviewRounds:     st.MaxReviewRounds,
			DoneCondition:       st.DoneCondition,
		})
	}
	if !stages.WorkflowHasStructuredOptions(specs) {
		return nil
	}
	return stages.FromWorkflowSteps(specs)
}

func actorOverrideSource(actor *Actor) string {
	if actor == nil {
		return "system"
	}
	if actor.Automation != nil {
		return "automation"
	}
	if actor.IsAgent() {
		if actor.Agent != "" {
			return "agent:" + actor.Agent
		}
		return "agent"
	}
	if actor.User != nil && actor.User.Username != "" {
		return "person:" + actor.User.Username
	}
	return "person"
}

func priorityName(p int) string {
	switch p {
	case 1:
		return "urgent"
	case 2:
		return "high"
	case 3:
		return "medium"
	case 4:
		return "low"
	default:
		return "none"
	}
}
