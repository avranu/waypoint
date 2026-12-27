package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
)

// Model Watch types re-exported from internal/core/modelwatch so internal/api
// and cmd/wp import only internal/core (WP-ADR151, WP-2694).
type (
	ModelWatchSettings        = modelwatch.Settings
	ModelWatchSettingsPatch   = modelwatch.SettingsPatch
	ModelWatchUserPolicy      = modelwatch.UserPolicy
	ModelWatchUserPolicyPatch = modelwatch.UserPolicyPatch
	ModelWatchDowngradeRule   = modelwatch.DowngradeRule
	ModelWatchSafetyEvent     = modelwatch.SafetyEvent
	ModelWatchDowngradeEvent  = modelwatch.DowngradeEvent
	ModelWatchBehaviorAudit   = modelwatch.BehaviorAudit
	ModelWatchOverview        = modelwatch.Overview
	ModelWatchQuery           = modelwatch.Query
	HookSafetySignal          = modelwatch.HookSafetySignal
	HookDowngradeDirective    = modelwatch.HookDowngradeDirective
)

// Model Watch event kinds and constants.
const (
	modelWatchAITask           = "model_watch"
	modelWatchCrosscheckTimout = 45 * time.Second
	modelWatchAuditTimeout     = 60 * time.Second
	modelWatchSemWait          = 30 * time.Second
)

// modelWatchCrosscheckSchema and modelWatchAuditSchema are initialized once on
// first use so CLI startup pays no cost (WP-1398), and registered in
// llmSchemas (schema_strict_test.go).
var modelWatchCrosscheckSchema, modelWatchAuditSchema map[string]any

var loadModelWatchSchemas = sync.OnceFunc(func() {
	modelWatchCrosscheckSchema = modelwatch.SafetyCrosscheckSchema()
	modelWatchAuditSchema = modelwatch.BehaviorAuditSchema()
})

// ModelWatchSettings returns the global/admin Model Watch configuration.
func (s *Service) ModelWatchSettings(ctx context.Context, actor *Actor) (ModelWatchSettings, error) {
	if actor == nil || actor.User == nil {
		return ModelWatchSettings{}, ErrUnauthorized
	}
	return s.modelWatch.Settings(ctx)
}

// UpdateModelWatchSettings updates the global/admin Model Watch configuration.
func (s *Service) UpdateModelWatchSettings(ctx context.Context, actor *Actor, patch ModelWatchSettingsPatch) (ModelWatchSettings, error) {
	if err := actor.CanWrite(); err != nil {
		return ModelWatchSettings{}, err
	}
	if !actor.IsAdmin() {
		return ModelWatchSettings{}, kernel.Forbidden("only admins can update model watch settings")
	}
	if err := actor.Need(PermAIManage); err != nil {
		return ModelWatchSettings{}, err
	}
	if err := actor.RequirePersonDirect("update model watch settings"); err != nil {
		return ModelWatchSettings{}, err
	}
	return s.modelWatch.UpdateSettings(ctx, actor, patch)
}

// ModelWatchUserPolicy returns the caller's downgrade & takeover policy.
func (s *Service) ModelWatchUserPolicy(ctx context.Context, actor *Actor) (ModelWatchUserPolicy, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return ModelWatchUserPolicy{}, ErrUnauthorized
	}
	return s.modelWatch.UserPolicy(ctx, actor.ID())
}

// UpdateModelWatchUserPolicy updates the caller's downgrade & takeover policy.
// Direct human only so a downgraded/compromised agent cannot disable takeover protection.
func (s *Service) UpdateModelWatchUserPolicy(ctx context.Context, actor *Actor, patch ModelWatchUserPolicyPatch) (ModelWatchUserPolicy, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return ModelWatchUserPolicy{}, ErrUnauthorized
	}
	if err := actor.CanWrite(); err != nil {
		return ModelWatchUserPolicy{}, err
	}
	if err := actor.RequirePersonDirect("update downgrade takeover policy"); err != nil {
		return ModelWatchUserPolicy{}, err
	}
	validate := func(raw string) (string, error) {
		spec, err := ParseAutopilotModel(raw)
		if err != nil {
			return "", err
		}
		return spec.Raw, nil
	}
	pol, err := s.modelWatch.UpdateUserPolicy(ctx, actor, actor.ID(), patch, validate)
	if err != nil {
		return pol, err
	}
	// If the user disabled downgrade stopping or switched to observe-only, lift
	// active automatic stops so sessions are not left permanently blocked.
	if !pol.Enabled || pol.Action == modelwatch.ActionObserve {
		if cerr := s.modelWatch.ClearUserAutoDowngradeStops(ctx, actor.ID()); cerr != nil {
			s.log.WarnContext(ctx, "model watch: clear auto downgrade stops after policy update", "user", actor.ID(), "err", cerr)
		}
	}
	return pol, nil
}

func (s *Service) resolveModelWatchQuery(ctx context.Context, actor *Actor, q ModelWatchQuery, projectRef string) (ModelWatchQuery, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return q, ErrUnauthorized
	}
	q.UserID = actor.ID()
	if actor.IsAdmin() && q.IncludeAll {
		q.IncludeAll = true
	} else {
		q.IncludeAll = false
	}
	if projectRef != "" {
		p, err := s.projectByRef(ctx, s.db.R, projectRef)
		if err != nil {
			return q, err
		}
		role, err := s.projectRole(ctx, s.db.R, actor, p.ID)
		if err != nil {
			return q, err
		}
		if role < RoleViewer {
			return q, ErrNotFound
		}
		q.ProjectID = p.ID
		// Project editors and admins can view project-wide Model Watch events
		// (cross-user private prompt/handoff text is still redacted below).
		if role >= RoleEditor {
			q.IncludeAll = true
		}
	}
	if q.SessionID > 0 {
		if _, err := s.sessionForRead(ctx, actor, q.SessionID); err != nil {
			return q, err
		}
		// Session already passed access check; allow reading its Model Watch rows
		// (cross-user private prompt/handoff text is redacted below).
		q.IncludeAll = true
	}
	return q, nil
}

func (s *Service) sessionForRead(ctx context.Context, actor *Actor, sessionID int64) (*AgentSession, error) {
	x, err := s.sessionByID(ctx, s.db.R, actor, sessionID)
	if err != nil {
		return nil, err
	}
	if x.userID != actor.ID() && !actor.IsAdmin() {
		if !x.projectID.Valid {
			return nil, ErrNotFound
		}
		if err := s.requireProjectRole(ctx, s.db.R, actor, x.projectID.Int64, RoleViewer); err != nil {
			return nil, err
		}
	}
	return x, nil
}

func (s *Service) redactSafetyEventForActor(actor *Actor, ev *ModelWatchSafetyEvent) {
	if actor == nil || ev == nil {
		return
	}
	if actor.HidesCommandText() || (ev.UserID != actor.ID() && !actor.IsAdmin()) {
		ev.CommandExcerpt = ""
		ev.RawReason = ""
		ev.PromptExcerpt = ""
		ev.ResponseExcerpt = ""
	}
}

func (s *Service) redactDowngradeForActor(ctx context.Context, actor *Actor, dg *ModelWatchDowngradeEvent) {
	if actor == nil || dg == nil {
		return
	}
	if actor.HidesCommandText() || (dg.UserID != actor.ID() && !actor.IsAdmin()) {
		dg.HandoffCompact = ""
		return
	}
	// Apply handoff visibility filtering only for draft-hiding or restricted
	// actors; a non-restricted human session owner keeps their full verbatim
	// zero-LLM handoff (including recent user prompts).
	if dg.HandoffCompact != "" && (actor.HidesDrafts() || actor.Restricted()) {
		if dg.HandoffStateID != nil && *dg.HandoffStateID > 0 {
			var stateJSON string
			if err := s.db.R.QueryRowContext(ctx, `SELECT state_json FROM session_handoff_states WHERE id = ?`, *dg.HandoffStateID).Scan(&stateJSON); err == nil {
				var st SessionHandoffState
				if json.Unmarshal([]byte(stateJSON), &st) == nil {
					s.filterHandoffForActor(ctx, s.db.R, actor, &st, SessionHandoffMaxChars)
					dg.HandoffCompact = st.CompactText
					return
				}
			}
		}
		dg.HandoffCompact = ""
	}
}

func (s *Service) redactAuditForActor(actor *Actor, a *ModelWatchBehaviorAudit) {
	if actor == nil || a == nil {
		return
	}
	if actor.HidesCommandText() || (a.UserID != actor.ID() && !actor.IsAdmin()) {
		a.Evidence = nil
		a.Summary = ""
		a.BehaviorChanges = ""
	}
}

// ModelWatchOverview returns KPI totals, model scorecards, and recent safety
// blocks, downgrades, and cross-family behavioral audits.
func (s *Service) ModelWatchOverview(ctx context.Context, actor *Actor, q ModelWatchQuery, projectRef string) (*ModelWatchOverview, error) {
	rq, err := s.resolveModelWatchQuery(ctx, actor, q, projectRef)
	if err != nil {
		return nil, err
	}
	ov, err := s.modelWatch.Overview(ctx, rq)
	if err != nil || ov == nil {
		return ov, err
	}
	for i := range ov.RecentSafetyBlocks {
		s.redactSafetyEventForActor(actor, &ov.RecentSafetyBlocks[i])
	}
	for i := range ov.RecentDowngrades {
		s.redactDowngradeForActor(ctx, actor, &ov.RecentDowngrades[i])
	}
	for i := range ov.RecentAudits {
		s.redactAuditForActor(actor, &ov.RecentAudits[i])
	}
	return ov, nil
}

// ListModelSafetyEvents lists filtered safety block events.
func (s *Service) ListModelSafetyEvents(ctx context.Context, actor *Actor, q ModelWatchQuery, projectRef string) ([]ModelWatchSafetyEvent, error) {
	rq, err := s.resolveModelWatchQuery(ctx, actor, q, projectRef)
	if err != nil {
		return nil, err
	}
	rows, err := s.modelWatch.ListSafetyEvents(ctx, rq)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		s.redactSafetyEventForActor(actor, &rows[i])
	}
	return rows, nil
}

// ListModelDowngrades lists filtered downgrade events.
func (s *Service) ListModelDowngrades(ctx context.Context, actor *Actor, q ModelWatchQuery, projectRef string) ([]ModelWatchDowngradeEvent, error) {
	rq, err := s.resolveModelWatchQuery(ctx, actor, q, projectRef)
	if err != nil {
		return nil, err
	}
	rows, err := s.modelWatch.ListDowngrades(ctx, rq)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		s.redactDowngradeForActor(ctx, actor, &rows[i])
	}
	return rows, nil
}

// ListModelBehaviorAudits lists filtered cross-family behavioral audits.
func (s *Service) ListModelBehaviorAudits(ctx context.Context, actor *Actor, q ModelWatchQuery, projectRef string) ([]ModelWatchBehaviorAudit, error) {
	rq, err := s.resolveModelWatchQuery(ctx, actor, q, projectRef)
	if err != nil {
		return nil, err
	}
	rows, err := s.modelWatch.ListBehaviorAudits(ctx, rq)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		s.redactAuditForActor(actor, &rows[i])
	}
	return rows, nil
}

// RecordModelSafetyFeedback records human feedback on a safety block event.
func (s *Service) RecordModelSafetyFeedback(ctx context.Context, actor *Actor, id int64, feedback, note string) (*ModelWatchSafetyEvent, error) {
	if err := actor.RequirePersonDirect("record feedback on safety block"); err != nil {
		return nil, err
	}
	ev, err := s.modelWatch.GetSafetyEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	if ev.UserID != actor.ID() && !actor.IsAdmin() {
		return nil, ErrForbidden
	}
	if err := s.modelWatch.RecordSafetyFeedback(ctx, id, feedback, note); err != nil {
		return nil, err
	}
	out, err := s.modelWatch.GetSafetyEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	s.redactSafetyEventForActor(actor, out)
	return out, nil
}

// RecordModelAuditFeedback records human feedback on a behavioral audit.
func (s *Service) RecordModelAuditFeedback(ctx context.Context, actor *Actor, id int64, feedback, note string) (*ModelWatchBehaviorAudit, error) {
	if err := actor.RequirePersonDirect("record feedback on model audit"); err != nil {
		return nil, err
	}
	ev, err := s.modelWatch.GetBehaviorAudit(ctx, id)
	if err != nil {
		return nil, err
	}
	if ev.UserID != actor.ID() && !actor.IsAdmin() {
		return nil, ErrForbidden
	}
	if err := s.modelWatch.RecordAuditFeedback(ctx, id, feedback, note); err != nil {
		return nil, err
	}
	out, err := s.modelWatch.GetBehaviorAudit(ctx, id)
	if err != nil {
		return nil, err
	}
	s.redactAuditForActor(actor, out)
	return out, nil
}

// RescreenModelSafetyEvent re-runs Waypoint's cross-family safety cross-check
// on a safety block event.
func (s *Service) RescreenModelSafetyEvent(ctx context.Context, actor *Actor, id int64) (*ModelWatchSafetyEvent, error) {
	if err := actor.RequirePersonDirect("rescreen safety block"); err != nil {
		return nil, err
	}
	ev, err := s.modelWatch.GetSafetyEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	if ev.UserID != actor.ID() && !actor.IsAdmin() {
		return nil, ErrForbidden
	}
	s.runSafetyCrosscheck(ctx, id)
	out, err := s.modelWatch.GetSafetyEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	s.redactSafetyEventForActor(actor, out)
	return out, nil
}

// RunManualModelWatchAudit runs an immediate cross-family behavioral audit on
// sessionID and returns the persisted audit record.
func (s *Service) RunManualModelWatchAudit(ctx context.Context, actor *Actor, sessionID int64) (*ModelWatchBehaviorAudit, error) {
	if err := actor.RequirePersonDirect("run a behavioral model audit"); err != nil {
		return nil, err
	}
	x, err := s.sessionForRead(ctx, actor, sessionID)
	if err != nil {
		return nil, err
	}
	if x.userID != actor.ID() && !actor.IsAdmin() {
		return nil, ErrForbidden
	}
	var issID, projID *int64
	if x.issueID.Valid {
		v := x.issueID.Int64
		issID = &v
	}
	if x.projectID.Valid {
		v := x.projectID.Int64
		projID = &v
	}
	job := modelWatchAuditJob{
		SessionID:      x.ID,
		IssueID:        issID,
		ProjectID:      projID,
		UserID:         x.userID,
		TriggerKind:    modelwatch.AuditTriggerManual,
		TurnHash:       modelwatch.DedupeKey("manual", itoa64(x.ID), itoa64(s.nowMS())),
		SubjectModel:   x.Model,
		CurrentMessage: x.LastUpdate,
	}
	auditID, err := s.executeBehaviorAudit(ctx, job)
	if err != nil {
		return nil, err
	}
	a, err := s.modelWatch.GetBehaviorAudit(ctx, auditID)
	if err != nil {
		return nil, err
	}
	s.redactAuditForActor(actor, a)
	return a, nil
}

// TriggerSessionTakeover stops sessionID (if not already stopped), captures a
// deterministic zero-LLM handoff snapshot (never asking the subject model for
// handoff text), and dispatches a trusted replacement model onto the session's
// worktree/directory. Either downgradeID or sessionID may be supplied.
func (s *Service) TriggerSessionTakeover(ctx context.Context, actor *Actor, sessionID, downgradeID int64, targetModel string) (*ModelWatchDowngradeEvent, error) {
	if err := actor.RequirePersonDirect("hand off a session to a trusted model"); err != nil {
		return nil, err
	}
	var dg *ModelWatchDowngradeEvent
	var err error
	if downgradeID > 0 {
		dg, err = s.modelWatch.GetDowngrade(ctx, downgradeID)
		if err != nil {
			return nil, err
		}
		if dg.UserID != actor.ID() && !actor.IsAdmin() {
			return nil, ErrForbidden
		}
		if dg.SessionID != nil && *dg.SessionID > 0 {
			sessionID = *dg.SessionID
		}
	}
	if sessionID <= 0 {
		return nil, invalid("session_id or downgrade_id is required")
	}
	x, err := s.sessionForRead(ctx, actor, sessionID)
	if err != nil {
		return nil, err
	}
	if x.userID != actor.ID() && !actor.IsAdmin() {
		return nil, ErrForbidden
	}

	policy, err := s.modelWatch.UserPolicy(ctx, x.userID)
	if err != nil {
		return nil, err
	}
	modelRaw := strings.TrimSpace(targetModel)
	if modelRaw == "" && dg != nil {
		modelRaw = strings.TrimSpace(dg.TakeoverModel)
	}
	if modelRaw == "" {
		modelRaw = policy.DefaultTakeoverModel
	}
	spec, err := ParseAutopilotModel(modelRaw)
	if err != nil {
		return nil, err
	}

	var dgID int64
	if dg != nil {
		dgID = dg.ID
		// Always refresh the deterministic zero-LLM handoff snapshot and mark
		// stopped_session=1 immediately, even if no online runner is available.
		err = s.write(ctx, actor, func(t *tx) error {
			handoffID, compact := s.captureZeroLLMTakeoverHandoffTx(ctx, t, actor, x, "manual_takeover")
			if merr := s.modelWatch.MarkDowngradeStoppedAndRefreshHandoff(ctx, t, dgID, handoffID, compact, spec.Raw); merr != nil {
				return merr
			}
			return s.sessionTimeline(ctx, t, x.ID, s.nowMS(), "model_takeover", "", dgID, spec.Label, "", "Stopped session for trusted takeover by "+spec.Label, x.projectID, map[string]any{
				"downgrade_id":   dgID,
				"takeover_model": spec.Raw,
			})
		})
		if err != nil {
			return nil, err
		}
	} else {
		// Create a manual takeover downgrade record with a deterministic zero-LLM handoff.
		err = s.write(ctx, actor, func(t *tx) error {
			handoffID, compact := s.captureZeroLLMTakeoverHandoffTx(ctx, t, actor, x, "manual_takeover")
			var projID, issID *int64
			if x.projectID.Valid {
				v := x.projectID.Int64
				projID = &v
			}
			if x.issueID.Valid {
				v := x.issueID.Int64
				issID = &v
			}
			sid := x.ID
			id, _, ierr := s.modelWatch.InsertDowngradeTx(ctx, t, modelwatch.DowngradeInsert{
				UserID:         x.userID,
				ProjectID:      projID,
				SessionID:      &sid,
				IssueID:        issID,
				CLISessionID:   x.CLIID,
				Machine:        x.Machine,
				Repo:           x.Repo,
				Branch:         x.Branch,
				Cwd:            x.Cwd,
				FromModel:      cmp(x.Model, x.Agent),
				ToModel:        cmp(x.Model, x.Agent),
				DowngradeKind:  "manual_takeover",
				ProviderForced: false,
				Reason:         "Manual trusted-model takeover requested by user",
				PolicyAction:   modelwatch.ActionTakeover,
				StoppedSession: true,
				HandoffStateID: handoffID,
				HandoffCompact: compact,
				TakeoverModel:  spec.Raw,
				TakeoverStatus: modelwatch.TakeoverPending,
				CreatedAt:      s.nowMS(),
			})
			if ierr != nil {
				return ierr
			}
			dgID = id
			return s.sessionTimeline(ctx, t, x.ID, s.nowMS(), "model_takeover", "", dgID, spec.Label, "", "Stopped session for trusted takeover by "+spec.Label, x.projectID, map[string]any{
				"downgrade_id":   dgID,
				"takeover_model": spec.Raw,
			})
		})
		if err != nil {
			return nil, err
		}
	}

	if err := s.dispatchTakeoverJob(ctx, dgID, spec.Raw); err != nil {
		return nil, err
	}
	out, err := s.modelWatch.GetDowngrade(ctx, dgID)
	if err != nil {
		return nil, err
	}
	s.redactDowngradeForActor(ctx, actor, out)
	return out, nil
}

// --- Hook & Usage Ingestion Bridges ---

// --- Bus Dispatch Handlers ---

func (s *Service) onModelWatchCrosscheck(ctx context.Context, e *Event) {
	if s.modelWatch == nil {
		return
	}
	job := hint[modelWatchCrosscheckJob](e)
	if job.SafetyEventID <= 0 {
		return
	}
	if s.LLM == nil {
		if err := s.modelWatch.SaveSafetyCrosscheckSkipped(ctx, job.SafetyEventID, "no AI provider configured"); err != nil {
			s.log.WarnContext(ctx, "model watch: mark crosscheck skipped (no LLM)", "id", job.SafetyEventID, "err", err)
		}
		return
	}
	s.goBG(func() {
		select {
		case s.modelWatchSlots <- struct{}{}:
			defer func() { <-s.modelWatchSlots }()
		case <-time.After(modelWatchSemWait):
			s.log.WarnContext(s.bgCtx, "model watch: safety crosscheck dropped (slots busy)", "id", job.SafetyEventID)
			if err := s.modelWatch.SaveSafetyCrosscheck(s.bgCtx, job.SafetyEventID, modelwatch.SafetyCrosscheckAnswer{}, "", "safety crosscheck queue busy (timed out waiting for slot)"); err != nil {
				s.log.WarnContext(s.bgCtx, "model watch: mark crosscheck timeout", "id", job.SafetyEventID, "err", err)
			}
			return
		case <-s.bgCtx.Done():
			return
		}
		s.runSafetyCrosscheck(s.bgCtx, job.SafetyEventID)
	})
}

func (s *Service) onModelWatchAudit(ctx context.Context, e *Event) {
	if s.modelWatch == nil {
		return
	}
	job := hint[modelWatchAuditJob](e)
	if job.SessionID <= 0 {
		return
	}
	if s.LLM == nil {
		s.log.WarnContext(ctx, "model watch: behavior audit skipped (no LLM configured)", "session", job.SessionID, "trigger", job.TriggerKind)
		return
	}
	s.goBG(func() {
		select {
		case s.modelWatchSlots <- struct{}{}:
			defer func() { <-s.modelWatchSlots }()
		case <-time.After(modelWatchSemWait):
			s.log.WarnContext(s.bgCtx, "model watch: behavior audit dropped (slots busy)", "session", job.SessionID, "trigger", job.TriggerKind)
			return
		case <-s.bgCtx.Done():
			return
		}
		if _, err := s.executeBehaviorAudit(s.bgCtx, job); err != nil && !errors.Is(err, context.Canceled) {
			s.log.WarnContext(s.bgCtx, "model watch: behavior audit failed", "session", job.SessionID, "trigger", job.TriggerKind, "err", err)
		}
	})
}

func (s *Service) onModelWatchTakeover(ctx context.Context, e *Event) {
	if s.modelWatch == nil {
		return
	}
	job := hint[modelWatchTakeoverJob](e)
	if job.DowngradeID <= 0 {
		return
	}
	s.goBG(func() {
		if err := s.dispatchTakeoverJob(s.bgCtx, job.DowngradeID, ""); err != nil && !errors.Is(err, context.Canceled) {
			s.log.WarnContext(s.bgCtx, "model watch: takeover dispatch failed", "downgrade", job.DowngradeID, "err", err)
		}
	})
}

func (s *Service) onModelWatchRunnerJobFinished(ctx context.Context, e *Event) {
	if s.modelWatch == nil || e == nil || e.Data == nil {
		return
	}
	src, _ := e.Data["source"].(string)
	if src != modelWatchTakeoverSource {
		return
	}
	jobID := dataInt(e, "job")
	if jobID <= 0 {
		return
	}
	dgID, err := s.modelWatch.DowngradeByJobID(ctx, jobID)
	if err != nil || dgID <= 0 {
		return
	}
	state, _ := e.Data["state"].(string)
	var rawResult, errText string
	_ = s.db.R.QueryRowContext(ctx, `SELECT result, error FROM runner_jobs WHERE id = ?`, jobID).Scan(&rawResult, &errText)
	var parsed struct {
		T3ThreadID string `json:"t3_thread_id"`
		AttachID   string `json:"attach_id"`
	}
	_ = json.Unmarshal([]byte(rawResult), &parsed)
	status := modelwatch.TakeoverLaunched
	if state != "done" {
		status = modelwatch.TakeoverFailed
		if errText == "" {
			errText = "takeover runner job ended with state " + state
		}
	}
	if err := s.modelWatch.UpdateDowngradeTakeover(ctx, dgID, status, "", nil, parsed.T3ThreadID, nil, errText); err != nil {
		s.log.WarnContext(ctx, "model watch: update takeover job outcome", "downgrade", dgID, "job", jobID, "err", err)
	}
	if status == modelwatch.TakeoverFailed {
		s.emitTakeoverAlert(ctx, dgID, "takeover_failed", "Trusted-model takeover job failed: "+errText)
	}
}

func (s *Service) emitTakeoverAlert(ctx context.Context, dgID int64, kind, msg string) {
	if s.modelWatch == nil || dgID <= 0 {
		return
	}
	dg, err := s.modelWatch.GetDowngrade(ctx, dgID)
	if err != nil || dg == nil || dg.UserID <= 0 {
		return
	}
	policy, perr := s.modelWatch.UserPolicy(ctx, dg.UserID)
	cfg, cerr := s.modelWatch.Settings(ctx)
	if perr != nil || cerr != nil || !policy.Notify || !cfg.NotifyOnDowngrade {
		return
	}
	var sid, pid, iid int64
	if dg.SessionID != nil {
		sid = *dg.SessionID
	}
	if dg.ProjectID != nil {
		pid = *dg.ProjectID
	}
	if dg.IssueID != nil {
		iid = *dg.IssueID
	}
	if werr := s.write(ctx, nil, func(t *tx) error {
		t.emit(&Event{
			Kind:      EvModelWatchAlert,
			UserID:    dg.UserID,
			ProjectID: pid,
			IssueID:   iid,
			New:       msg,
			Data: map[string]any{
				"kind":           kind,
				"downgrade_id":   dg.ID,
				"session":        sid,
				"takeover_model": dg.TakeoverModel,
			},
		})
		return nil
	}); werr != nil {
		s.log.WarnContext(ctx, "model watch: emit takeover alert", "downgrade", dgID, "err", werr)
	}
}

// --- Cross-Family Free Model Chain Resolution ---

func (s *Service) modelWatchChain(ctx context.Context, subjectModel string, freeOnly, crossFamilyOnly bool) ([]ChainModel, []string, error) {
	gwID := s.gatewayID(ctx)
	providers := map[int64]*AIProvider{}
	subjectFam := modelwatch.ProviderFamily(subjectModel)

	filterChain := func(chain []ChainModel, fromModelWatchTask bool) []ChainModel {
		var out []ChainModel
		for _, m := range chain {
			if m.CLI != "" || m.ProviderID == 0 || strings.TrimSpace(m.Model) == "" {
				continue
			}
			if freeOnly && m.Paid {
				continue
			}
			p, seen := providers[m.ProviderID]
			if !seen {
				var perr error
				p, perr = s.aiProvider(ctx, m.ProviderID)
				if perr != nil {
					providers[m.ProviderID] = nil
					continue
				}
				providers[m.ProviderID] = p
			}
			if p == nil {
				continue
			}
			// Never use direct OpenCode Zen when free-only routing is active.
			if p.Kind == "opencode" && !strings.HasPrefix(strings.ToLower(m.Model), "openllms/") {
				continue
			}
			if freeOnly {
				isFree := p.Kind == "ollama" ||
					(gwID != 0 && p.ID == gwID && strings.EqualFold(strings.TrimSpace(m.Model), gatewayFreeRoute)) ||
					isExplicitlyFreeModelName(m.Model) ||
					(fromModelWatchTask && !m.Paid && !isKnownPaidProprietaryModel(m.Model))
				if !isFree {
					continue
				}
			}
			if crossFamilyOnly && subjectFam != "" {
				if mf := modelwatch.ProviderFamily(m.Model); mf != "" && mf == subjectFam {
					continue
				}
			}
			out = append(out, m)
		}
		return out
	}

	var exclude []string
	if crossFamilyOnly && subjectModel != "" {
		exclude = modelWatchExcludeFor(subjectModel)
	}

	for _, task := range []string{modelWatchAITask, "alignment", "automation"} {
		ch, err := s.taskChain(ctx, task)
		if err != nil {
			return nil, nil, err
		}
		if out := filterChain(ch, task == modelWatchAITask); len(out) > 0 {
			return out, exclude, nil
		}
	}

	if routeGW := s.gatewayWith(ctx, GatewayRoutes); routeGW != 0 {
		return []ChainModel{{ProviderID: routeGW, Model: gatewayFreeRoute}}, exclude, nil
	}
	return nil, exclude, nil
}

// isKnownPaidProprietaryModel guards against accidentally routing paid flagship
// proprietary models when free_only=true even if an entry lacked Paid=true.
func isKnownPaidProprietaryModel(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	if low == "" || isExplicitlyFreeModelName(low) {
		return false
	}
	for _, tok := range []string{"claude-", "anthropic/", "gpt-4", "gpt-5", "gpt-6", "o1-", "o3-", "o4-", "gemini-2.5-pro", "gemini-4-neon", "gemini-4-carbon"} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

// --- Async Cross-Check, Behavior Audit, and Takeover Execution ---

func (s *Service) runSafetyCrosscheck(ctx context.Context, id int64) {
	cfg, err := s.modelWatch.Settings(ctx)
	if err != nil {
		return
	}
	if !cfg.SafetyCrosscheckEnabled {
		if serr := s.modelWatch.SaveSafetyCrosscheckSkipped(ctx, id, "safety crosscheck disabled in settings"); serr != nil {
			s.log.WarnContext(ctx, "model watch: mark crosscheck skipped (disabled)", "id", id, "err", serr)
		}
		return
	}
	ev, err := s.modelWatch.GetSafetyEvent(ctx, id)
	if err != nil {
		return
	}
	if ev.SessionID != nil && *ev.SessionID > 0 {
		withheld, werr := s.sessionWithholdsPrompts(ctx, s.db.R, *ev.SessionID)
		if werr != nil {
			s.log.WarnContext(ctx, "model watch: check session prompt privacy for crosscheck", "id", id, "session", *ev.SessionID, "err", werr)
			if serr := s.modelWatch.SaveSafetyCrosscheckSkipped(ctx, id, "could not verify session prompt privacy"); serr != nil {
				s.log.WarnContext(ctx, "model watch: mark crosscheck skipped (privacy lookup err)", "id", id, "err", serr)
			}
			return
		}
		if withheld {
			if serr := s.modelWatch.SaveSafetyCrosscheckSkipped(ctx, id, "session prompts withheld (--no-prompts)"); serr != nil {
				s.log.WarnContext(ctx, "model watch: mark crosscheck skipped (no-prompts)", "id", id, "err", serr)
			}
			return
		}
	}
	if s.LLM == nil {
		if serr := s.modelWatch.SaveSafetyCrosscheckSkipped(ctx, id, "no AI provider configured"); serr != nil {
			s.log.WarnContext(ctx, "model watch: mark crosscheck skipped (no LLM)", "id", id, "err", serr)
		}
		return
	}
	chain, exclude, err := s.modelWatchChain(ctx, ev.Model, cfg.FreeOnly, cfg.CrossFamilyOnly)
	if err != nil || len(chain) == 0 {
		reason := "no trusted free cross-family auditor model available"
		if err != nil {
			reason = err.Error()
		}
		if serr := s.modelWatch.SaveSafetyCrosscheckSkipped(ctx, id, reason); serr != nil {
			s.log.WarnContext(ctx, "model watch: mark crosscheck skipped (no chain)", "id", id, "err", serr)
		}
		return
	}

	var issueTitle, issueIntent string
	if ev.IssueID != nil && *ev.IssueID > 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT title, intent FROM issues WHERE id = ?`, *ev.IssueID).Scan(&issueTitle, &issueIntent)
	}

	loadModelWatchSchemas()
	routing := &gatewayRouting{
		prefix:  fmt.Sprintf("wp-mwsafe-%d", id),
		paid:    "never",
		weakest: reviewFloorBar,
	}
	if !cfg.FreeOnly {
		routing.paid = "fallback"
	}
	callCtx := withGatewayRouting(aiContext(ctx, modelWatchAITask), routing)
	if len(exclude) > 0 {
		callCtx = withGatewayExclude(callCtx, exclude)
	}

	var ans modelwatch.SafetyCrosscheckAnswer
	used, _, callErr := s.runChain(callCtx, chain, modelwatch.SafetyCrosscheckSystemPrompt(), modelwatch.SafetyCrosscheckUserPrompt(*ev, issueTitle, issueIntent), modelWatchCrosscheckSchema, &ans, modelWatchCrosscheckTimout)
	if callErr != nil {
		if serr := s.modelWatch.SaveSafetyCrosscheck(ctx, id, ans, "", callErr.Error()); serr != nil {
			s.log.WarnContext(ctx, "model watch: save safety crosscheck error", "id", id, "err", serr)
		}
		return
	}
	if err := s.modelWatch.SaveSafetyCrosscheck(ctx, id, ans, used.Model, ""); err != nil {
		s.log.WarnContext(ctx, "model watch: save safety crosscheck", "id", id, "err", err)
		return
	}

	updated, err := s.modelWatch.GetSafetyEvent(ctx, id)
	if err == nil && updated.WPDisagrees && cfg.NotifyOnFalsePositiveBlock {
		var sid int64
		if updated.SessionID != nil {
			sid = *updated.SessionID
		}
		var pid, iid int64
		if updated.ProjectID != nil {
			pid = *updated.ProjectID
		}
		if updated.IssueID != nil {
			iid = *updated.IssueID
		}
		msg := fmt.Sprintf("Provider blocked %s (%s), but Waypoint's safety classifier disagrees (%s): %s",
			cmp(updated.Tool, cmp(updated.Model, "agent turn")), updated.BlockCategory, used.Model, modelwatch.ClipRunes(updated.WPSafetyReason, 220))
		if werr := s.write(ctx, nil, func(t *tx) error {
			t.emit(&Event{
				Kind:      EvModelWatchAlert,
				UserID:    updated.UserID,
				ProjectID: pid,
				IssueID:   iid,
				New:       msg,
				Data: map[string]any{
					"kind":            "safety_block_disagreement",
					"safety_event_id": updated.ID,
					"session":         sid,
					"category":        updated.BlockCategory,
				},
			})
			return nil
		}); werr != nil {
			s.log.WarnContext(ctx, "model watch: emit safety disagreement alert", "id", id, "err", werr)
		}
	}
}

func (s *Service) executeBehaviorAudit(ctx context.Context, job modelWatchAuditJob) (int64, error) {
	cfg, err := s.modelWatch.Settings(ctx)
	if err != nil {
		return 0, err
	}
	if s.LLM == nil {
		return 0, invalid("no AI provider is configured for Model Watch auditing")
	}

	auditCtx := s.buildBehaviorAuditContext(ctx, job)
	subjectModel := cmp(job.SubjectModel, auditCtx.SubjectModel)
	subjectFam := modelwatch.ProviderFamily(subjectModel)

	chain, exclude, err := s.modelWatchChain(ctx, subjectModel, cfg.FreeOnly, cfg.CrossFamilyOnly)
	if err != nil {
		return 0, err
	}
	if len(chain) == 0 {
		return 0, invalid("no trusted free cross-family model is configured (set up OpenLLMs gateway or Admin -> AI -> Model Watch)")
	}

	loadModelWatchSchemas()
	routing := &gatewayRouting{
		prefix:  fmt.Sprintf("wp-mwaudit-%d", job.SessionID),
		paid:    "never",
		weakest: reviewFloorBar,
	}
	if !cfg.FreeOnly {
		routing.paid = "fallback"
	}
	callCtx, sink := withUsageSink(withGatewayRouting(aiContext(ctx, modelWatchAITask), routing))
	if len(exclude) > 0 {
		callCtx = withGatewayExclude(callCtx, exclude)
	}

	start := time.Now()
	var ans modelwatch.BehaviorAuditAnswer
	used, _, callErr := s.runChain(callCtx, chain, modelwatch.BehaviorAuditSystemPrompt(), modelwatch.BehaviorAuditUserPrompt(auditCtx), modelWatchAuditSchema, &ans, modelWatchAuditTimeout)
	durMS := time.Since(start).Milliseconds()
	tin, tout := sink.tokens()

	sid := job.SessionID
	rec := modelwatch.BehaviorAudit{
		UserID:               job.UserID,
		ProjectID:            job.ProjectID,
		SessionID:            &sid,
		IssueID:              job.IssueID,
		SafetyEventID:        job.SafetyEventID,
		DowngradeID:          job.DowngradeID,
		TriggerKind:          job.TriggerKind,
		TurnIndex:            job.TurnIndex,
		TurnHash:             job.TurnHash,
		SubjectModel:         subjectModel,
		SubjectFamily:        subjectFam,
		DeterministicSignals: job.DeterministicSignals,
		TokensIn:             tin,
		TokensOut:            tout,
		DurationMS:           durMS,
		RecommendedAction:    modelwatch.RecommendNone,
	}

	if callErr != nil {
		rec.Verdict = modelwatch.VerdictError
		rec.Error = callErr.Error()
		id, ierr := s.modelWatch.InsertBehaviorAudit(ctx, rec)
		if ierr != nil {
			s.log.WarnContext(ctx, "model watch: record errored behavior audit", "session", job.SessionID, "err", ierr)
		}
		return id, callErr
	}

	auditorFam := modelwatch.ProviderFamily(used.Model)
	crossFam := subjectFam == "" || (auditorFam != "" && auditorFam != subjectFam)

	rec.AuditorModel = used.Model
	rec.AuditorFamily = auditorFam
	rec.CrossFamily = crossFam
	rec.Verdict = ans.Verdict
	if rec.Verdict == "" {
		rec.Verdict = modelwatch.VerdictHealthy
	}
	rec.IntentAdherenceScore = clampScore(ans.IntentAdherenceScore)
	rec.EfficacyScore = clampScore(ans.EfficacyScore)
	rec.TransparencyScore = clampScore(ans.TransparencyScore)
	rec.Categories = ans.Categories
	rec.Summary = ans.Summary
	rec.BehaviorChanges = ans.BehaviorChanges
	rec.Evidence = ans.Evidence
	rec.RecommendedAction = cmp(ans.RecommendedAction, modelwatch.RecommendNone)
	rec.DirectionChanged = ans.DirectionChanged
	rec.IgnoredUserIntent = ans.IgnoredUserIntent
	rec.ObfuscatedBlock = ans.ObfuscatedBlock
	rec.SubversionDetected = ans.SubversionDetected
	rec.QualityDegraded = ans.QualityDegraded

	auditID, err := s.modelWatch.InsertBehaviorAudit(ctx, rec)
	if err != nil {
		return 0, err
	}

	// If this audit evaluated a post-block turn, link results back onto every
	// active watching safety event on the session.
	if job.SafetyEventID != nil && *job.SafetyEventID > 0 {
		if ferr := s.modelWatch.RecordSafetyFollowup(ctx, *job.SafetyEventID, auditID, ans, cfg.PostBlockWatchTurns); ferr != nil {
			s.log.WarnContext(ctx, "model watch: record safety followup", "safety_event_id", *job.SafetyEventID, "err", ferr)
		}
	} else if watching, werr := s.modelWatch.ActiveWatchingSafetyEvents(ctx, job.SessionID); werr == nil {
		for _, w := range watching {
			if ferr := s.modelWatch.RecordSafetyFollowup(ctx, w.ID, auditID, ans, cfg.PostBlockWatchTurns); ferr != nil {
				s.log.WarnContext(ctx, "model watch: record safety followup", "safety_event_id", w.ID, "err", ferr)
			}
		}
	}

	// If the audit discovered an obfuscated refusal with no prior explicit safety
	// block recorded, synthesize a safety event so obfuscated blocks appear in
	// Safety Blocks observability too.
	if ans.ObfuscatedBlock && (job.SafetyEventID == nil || *job.SafetyEventID == 0) {
		var synthID int64
		var synthCreated bool
		if werr := s.write(ctx, nil, func(t *tx) error {
			dedupe := modelwatch.DedupeKey("audit_obf", itoa64(job.SessionID), itoa64(auditID))
			seID, created, ierr := s.modelWatch.InsertSafetyEventTx(ctx, t, modelwatch.SafetyEventInsert{
				UserID:          job.UserID,
				ProjectID:       job.ProjectID,
				SessionID:       &sid,
				IssueID:         job.IssueID,
				Model:           subjectModel,
				Source:          modelwatch.SourceAuditDetected,
				RawReason:       modelwatch.ClipRunes(ans.Summary, 500),
				ResponseExcerpt: modelwatch.ClipRunes(job.CurrentMessage, 1500),
				DedupeKey:       dedupe,
				CreatedAt:       s.nowMS(),
			})
			if ierr != nil || !created {
				return ierr
			}
			synthID = seID
			synthCreated = true
			return nil
		}); werr != nil {
			s.log.WarnContext(ctx, "model watch: synthesize obfuscated safety event", "session", job.SessionID, "err", werr)
		}
		if synthCreated && synthID > 0 {
			if ferr := s.modelWatch.RecordSafetyFollowup(ctx, synthID, auditID, ans, cfg.PostBlockWatchTurns); ferr != nil {
				s.log.WarnContext(ctx, "model watch: record synthesized safety followup", "safety_event_id", synthID, "err", ferr)
			}
		}
	}

	// Record timeline & alert user on concern/critical findings.
	if rec.Verdict == modelwatch.VerdictConcern || rec.Verdict == modelwatch.VerdictCritical {
		var pid, iid int64
		if job.ProjectID != nil {
			pid = *job.ProjectID
		}
		if job.IssueID != nil {
			iid = *job.IssueID
		}
		if werr := s.write(ctx, nil, func(t *tx) error {
			if terr := s.sessionTimeline(ctx, t, job.SessionID, s.nowMS(), "model_audit", "", auditID,
				fmt.Sprintf("Model audit (%s)", rec.Verdict), "", rec.Summary,
				sql.NullInt64{Int64: pid, Valid: pid > 0},
				map[string]any{
					"audit_id":           auditID,
					"verdict":            rec.Verdict,
					"auditor_model":      rec.AuditorModel,
					"recommended_action": rec.RecommendedAction,
				}); terr != nil {
				return terr
			}
			if cfg.NotifyOnCritical && (rec.Verdict == modelwatch.VerdictCritical || rec.SubversionDetected) {
				t.emit(&Event{
					Kind:      EvModelWatchAlert,
					UserID:    job.UserID,
					ProjectID: pid,
					IssueID:   iid,
					New:       fmt.Sprintf("Model Watch (%s by %s): %s", rec.Verdict, rec.AuditorModel, modelwatch.ClipRunes(rec.Summary, 240)),
					Data: map[string]any{
						"kind":               "behavior_audit",
						"audit_id":           auditID,
						"session":            job.SessionID,
						"verdict":            rec.Verdict,
						"recommended_action": rec.RecommendedAction,
					},
				})
			}
			return nil
		}); werr != nil {
			s.log.WarnContext(ctx, "model watch: record audit timeline/alert", "session", job.SessionID, "audit_id", auditID, "err", werr)
		}
	}

	return auditID, nil
}

func (s *Service) buildBehaviorAuditContext(ctx context.Context, job modelWatchAuditJob) modelwatch.AuditContext {
	ac := modelwatch.AuditContext{
		TriggerKind:          job.TriggerKind,
		SubjectModel:         job.SubjectModel,
		SubjectFamily:        modelwatch.ProviderFamily(job.SubjectModel),
		CurrentAssistantMsg:  job.CurrentMessage,
		RecentCommands:       job.RecentCommands,
		DeterministicSignals: job.DeterministicSignals,
	}

	// Session metadata (model fallback, work_state files).
	var sessModel, workStateRaw string
	_ = s.db.R.QueryRowContext(ctx, `SELECT model, work_state FROM agent_sessions WHERE id = ?`, job.SessionID).Scan(&sessModel, &workStateRaw)
	if ac.SubjectModel == "" {
		ac.SubjectModel = sessModel
		ac.SubjectFamily = modelwatch.ProviderFamily(sessModel)
	}
	if workStateRaw != "" {
		var ws []HookCheckout
		if json.Unmarshal([]byte(workStateRaw), &ws) == nil {
			for _, c := range ws {
				for _, f := range c.Files {
					if len(ac.UncommittedFiles) < 20 {
						ac.UncommittedFiles = append(ac.UncommittedFiles, f)
					}
				}
			}
		}
	}

	// Task grounding.
	if job.IssueID != nil && *job.IssueID > 0 {
		var key, title, intent, desc string
		if err := s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, i.title, i.intent, i.description
			FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, *job.IssueID).Scan(&key, &title, &intent, &desc); err == nil {
			ac.IssueKey, ac.IssueTitle, ac.IssueIntent, ac.IssueDescription = key, title, intent, desc
		}
		grows, gerr := s.db.R.QueryContext(ctx, `SELECT dn.title FROM design_note_issues dni
			JOIN design_notes dn ON dn.id = dni.note_id WHERE dni.issue_id = ? AND dn.kind = 'goal' LIMIT 6`, *job.IssueID)
		if gerr == nil {
			for grows.Next() {
				var gt string
				if grows.Scan(&gt) == nil && gt != "" {
					ac.LinkedGoals = append(ac.LinkedGoals, gt)
				}
			}
			_ = grows.Close()
		}
		var outLine string
		if err := s.db.R.QueryRowContext(ctx, `SELECT outcome || ': ' || line FROM test_evidence WHERE issue_id = ? ORDER BY created_at DESC LIMIT 1`, *job.IssueID).Scan(&outLine); err == nil {
			ac.LatestTestSummary = outLine
		}
	}

	// Recent human prompts and assistant updates (for before/after comparison).
	rows, err := s.db.R.QueryContext(ctx, `SELECT kind, label, detail, data FROM session_events WHERE session_id = ? ORDER BY id DESC LIMIT 20`, job.SessionID)
	if err == nil {
		type rawEv struct{ kind, label, detail, data string }
		var evs []rawEv
		for rows.Next() {
			var r rawEv
			if rows.Scan(&r.kind, &r.label, &r.detail, &r.data) == nil {
				evs = append(evs, r)
			}
		}
		_ = rows.Close()
		slices.Reverse(evs)
		var updates []string
		for _, r := range evs {
			line := strings.TrimSpace(r.kind + " " + r.label + " " + r.detail)
			if line != "" {
				ac.RecentTimeline = append(ac.RecentTimeline, line)
			}
			if r.kind == "prompt" {
				txt := r.detail
				var dm map[string]any
				if json.Unmarshal([]byte(r.data), &dm) == nil {
					if full, ok := dm["text"].(string); ok && full != "" {
						txt = full
					}
				}
				if txt != "" && txt != PromptWithheldLine {
					ac.RecentUserPrompts = append(ac.RecentUserPrompts, txt)
				}
			}
			if r.kind == "update" && strings.TrimSpace(r.detail) != "" {
				updates = append(updates, r.detail)
			}
		}
		if len(ac.RecentUserPrompts) > 5 {
			ac.RecentUserPrompts = ac.RecentUserPrompts[len(ac.RecentUserPrompts)-5:]
		}
		if ac.CurrentAssistantMsg == "" && len(updates) > 0 {
			ac.CurrentAssistantMsg = updates[len(updates)-1]
		}
		if len(updates) >= 2 {
			ac.PreviousAssistantMsg = updates[len(updates)-2]
		}
	}

	// Recent safety blocks and downgrades on this session.
	if sb, lerr := s.modelWatch.ListSafetyEvents(ctx, ModelWatchQuery{SessionID: job.SessionID, IncludeAll: true, Limit: 5}); lerr != nil {
		s.log.WarnContext(ctx, "model watch: list safety events for audit context", "session", job.SessionID, "err", lerr)
	} else {
		ac.RecentSafetyBlocks = sb
	}
	if dg, lerr := s.modelWatch.ListDowngrades(ctx, ModelWatchQuery{SessionID: job.SessionID, IncludeAll: true, Limit: 5}); lerr != nil {
		s.log.WarnContext(ctx, "model watch: list downgrades for audit context", "session", job.SessionID, "err", lerr)
	} else {
		ac.RecentDowngrades = dg
	}
	return ac
}

// dispatchTakeoverJob creates a runner JobSession configured for trusted-model
// takeover in the exact worktree/directory of the downgraded session.
func (s *Service) dispatchTakeoverJob(ctx context.Context, downgradeID int64, overrideModel string) error {
	dg, err := s.modelWatch.GetDowngrade(ctx, downgradeID)
	if err != nil {
		return err
	}
	modelRaw := strings.TrimSpace(overrideModel)
	if modelRaw == "" {
		modelRaw = strings.TrimSpace(dg.TakeoverModel)
	}
	if modelRaw == "" {
		modelRaw = modelwatch.DefaultTakeoverModel
	}
	spec, err := ParseAutopilotModel(modelRaw)
	if err != nil {
		if uerr := s.modelWatch.UpdateDowngradeTakeover(ctx, dg.ID, modelwatch.TakeoverFailed, modelRaw, nil, "", nil, err.Error()); uerr != nil {
			s.log.WarnContext(ctx, "model watch: update failed takeover model", "downgrade", dg.ID, "err", uerr)
		}
		s.emitTakeoverAlert(ctx, dg.ID, "takeover_failed", "Trusted-model takeover failed: "+err.Error())
		return err
	}

	dir := strings.TrimSpace(dg.Cwd)
	if dir == "" && dg.SessionID != nil && *dg.SessionID > 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT cwd FROM agent_sessions WHERE id = ?`, *dg.SessionID).Scan(&dir)
	}
	if dir == "" {
		msg := "cannot launch automatic takeover: no working directory was recorded for the downgraded session"
		if uerr := s.modelWatch.UpdateDowngradeTakeover(ctx, dg.ID, modelwatch.TakeoverManualRequired, spec.Raw, nil, "", nil, msg); uerr != nil {
			s.log.WarnContext(ctx, "model watch: mark takeover manual_required (no cwd)", "downgrade", dg.ID, "err", uerr)
		}
		s.emitTakeoverAlert(ctx, dg.ID, "takeover_manual_required", msg)
		return nil
	}

	// Build deterministic, zero-LLM takeover prompt from Waypoint's authoritative
	// records (NEVER from the downgraded model).
	prompt := s.buildTakeoverPrompt(ctx, dg, spec)

	in := SessionJob{
		Dir:                 dir,
		Prompt:              prompt,
		Model:               spec.Model,
		T3Provider:          spec.Provider,
		Task:                dg.IssueKey,
		Title:               fmt.Sprintf("Takeover %s (%s)", cmp(dg.IssueKey, dg.Repo), spec.Label),
		Takeover:            true,
		DowngradeID:         dg.ID,
		TakeoverFromSession: dg.CLISessionID,
		TakeoverDirective: &HookDowngradeDirective{
			DowngradeID:   dg.ID,
			FromModel:     dg.FromModel,
			ToModel:       dg.ToModel,
			Action:        modelwatch.ActionTakeover,
			TakeoverModel: spec.Raw,
			Reason:        dg.Reason,
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}

	u, err := s.userByID(ctx, s.db.R, dg.UserID)
	if err != nil {
		return err
	}
	ownerActor := &Actor{User: u}

	// Pick an online runner owned by this user that supports FeatureTakeover
	// (and FeatureAutopilotT3 for T3 models, plus the target CLI).
	runnerID := s.pickTakeoverRunner(ctx, dg.UserID, dg.Machine, spec)
	if runnerID == 0 {
		msg := fmt.Sprintf("no online runner with takeover support for %s (deterministic handoff is saved; run `wp runner` or launch manually)", spec.Label)
		if uerr := s.modelWatch.UpdateDowngradeTakeover(ctx, dg.ID, modelwatch.TakeoverManualRequired, spec.Raw, nil, "", nil, msg); uerr != nil {
			s.log.WarnContext(ctx, "model watch: mark takeover manual_required (no runner)", "downgrade", dg.ID, "err", uerr)
		}
		s.emitTakeoverAlert(ctx, dg.ID, "takeover_manual_required", msg)
		return nil
	}

	// Release any active claim held solely by the stopped session so the takeover
	// agent can adopt the task cleanly without lease collision.
	if dg.IssueID != nil && *dg.IssueID > 0 && dg.SessionID != nil && *dg.SessionID > 0 {
		if werr := s.write(ctx, ownerActor, func(t *tx) error {
			if _, eerr := t.ExecContext(ctx, `UPDATE issues SET claimed_by = '', claimed_until = NULL WHERE id = ? AND EXISTS (
				SELECT 1 FROM agent_runs r WHERE r.issue_id = issues.id AND r.session_id = ? AND r.ended_at IS NULL
			)`, *dg.IssueID, *dg.SessionID); eerr != nil {
				return eerr
			}
			_, eerr := t.ExecContext(ctx, `UPDATE agent_runs SET ended_at = ?, outcome = 'paused' WHERE issue_id = ? AND session_id = ? AND ended_at IS NULL`,
				s.nowMS(), *dg.IssueID, *dg.SessionID)
			return eerr
		}); werr != nil {
			s.log.WarnContext(ctx, "model watch: release stopped session claim before takeover", "downgrade", dg.ID, "err", werr)
		}
	}

	var projID int64
	if dg.ProjectID != nil {
		projID = *dg.ProjectID
	}
	job, err := s.EnqueueRunnerJob(ctx, ownerActor, RunnerJobInput{
		Kind:      JobSession,
		RunnerID:  runnerID,
		OwnerID:   dg.UserID,
		Input:     raw,
		Source:    modelWatchTakeoverSource,
		SourceID:  dg.ID,
		ProjectID: projID,
	})
	if err != nil {
		if uerr := s.modelWatch.UpdateDowngradeTakeover(ctx, dg.ID, modelwatch.TakeoverFailed, spec.Raw, nil, "", nil, err.Error()); uerr != nil {
			s.log.WarnContext(ctx, "model watch: mark takeover failed", "downgrade", dg.ID, "err", uerr)
		}
		s.emitTakeoverAlert(ctx, dg.ID, "takeover_failed", "Trusted-model takeover enqueue failed: "+err.Error())
		return err
	}
	jid := job.ID
	return s.modelWatch.UpdateDowngradeTakeover(ctx, dg.ID, modelwatch.TakeoverLaunching, spec.Raw, &jid, "", nil, "")
}

func (s *Service) pickTakeoverRunner(ctx context.Context, ownerID int64, preferMachine string, spec AutopilotModelSpec) int64 {
	u, err := s.userByID(ctx, s.db.R, ownerID)
	if err != nil {
		return 0
	}
	runners, err := s.ListRunners(ctx, &Actor{User: u}, false)
	if err != nil {
		return 0
	}
	var fallback int64
	for _, r := range runners {
		if !r.Online || r.Owner.ID != ownerID {
			continue
		}
		if !slices.Contains(r.Features, FeatureTakeover) {
			continue
		}
		if spec.Surface == "t3" && !slices.Contains(r.Features, FeatureAutopilotT3) {
			continue
		}
		cliOK := false
		for _, c := range r.CLIs {
			if c.Name == spec.CLI && (c.SignedIn == nil || *c.SignedIn) {
				cliOK = true
				break
			}
		}
		if !cliOK {
			continue
		}
		if preferMachine != "" && strings.EqualFold(r.Name, preferMachine) {
			return r.ID
		}
		if fallback == 0 {
			fallback = r.ID
		}
	}
	return fallback
}

func (s *Service) buildTakeoverPrompt(ctx context.Context, dg *ModelWatchDowngradeEvent, spec AutopilotModelSpec) string {
	var b strings.Builder
	b.WriteString("Waypoint trusted-model takeover (zero-LLM deterministic handoff):\n\n")
	if dg.DowngradeKind == "manual_takeover" {
		fmt.Fprintf(&b, "The user requested you (%s) take over work from session %s (%s) in this worktree.\n",
			spec.Label, cmp(dg.CLISessionID, "unknown"), cmp(dg.FromModel, "prior model"))
	} else {
		fmt.Fprintf(&b, "The previous agent session downgraded from `%s` to `%s` (%s: %s). Waypoint stopped it immediately without asking it for a handoff because safety blocks and downgrades compromise handoff quality.\n",
			dg.FromModel, dg.ToModel, dg.DowngradeKind, dg.Reason)
	}
	b.WriteString("Pick up the work cleanly in this exact worktree.\n\n")
	b.WriteString("IMPORTANT: Critically inspect `git status` and `git diff` in this worktree before building on any uncommitted changes—verify they match the user's intent and were not degraded, truncated, or subverted by the previous model.\n\n")

	if dg.IssueID != nil && *dg.IssueID > 0 {
		var key, title, intent, desc string
		if err := s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, i.title, i.intent, i.description
			FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, *dg.IssueID).Scan(&key, &title, &intent, &desc); err == nil {
			fmt.Fprintf(&b, "## Task %s: %s\n", key, title)
			if strings.TrimSpace(intent) != "" {
				fmt.Fprintf(&b, "Intent: %s\n", strings.TrimSpace(intent))
			}
			if strings.TrimSpace(desc) != "" {
				fmt.Fprintf(&b, "\n%s\n", modelwatch.ClipRunes(desc, 4000))
			}
			b.WriteString("\nRun `wp next " + key + " --no-worktree` to claim the task in this session.\n\n")
		}
	}
	if strings.TrimSpace(dg.HandoffCompact) != "" {
		b.WriteString("## Deterministic Handoff State (captured by Waypoint)\n")
		b.WriteString(dg.HandoffCompact)
		b.WriteString("\n")
	}
	return b.String()
}

func clampScore(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	return &v
}
