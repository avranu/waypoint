package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
)

// Model watch checks made while a hook event is recorded (WP-2694).

// recordHookSafetySignalsTx records safety refusals and silent model mismatches
// detected from the session's local transcript tail during a hook invocation.
func (s *Service) recordHookSafetySignalsTx(ctx context.Context, t *tx, actor *Actor, x *AgentSession, ev *HookEvent, at int64) (*modelwatch.HookDowngradeDirective, error) {
	if s.modelWatch == nil || x == nil || len(ev.SafetySignals) == 0 {
		return nil, nil
	}
	withheld := ev.PromptWithheld
	if !withheld {
		w, werr := s.sessionWithholdsPrompts(ctx, t, x.ID)
		if werr != nil {
			s.log.WarnContext(ctx, "model watch: check session prompt privacy on signals", "session", x.ID, "err", werr)
			withheld = true
		} else {
			withheld = w
		}
	}
	var dir *modelwatch.HookDowngradeDirective
	for _, sig := range ev.SafetySignals {
		sigAt := sig.At
		if sigAt <= 0 {
			sigAt = at
		}
		if sig.Kind == "model_mismatch" || sig.Kind == "silent_downgrade" {
			d, err := s.checkModelDowngradeTx(ctx, t, actor, x, cmp(sig.RequestedModel, x.Model), sig.Model, sig.RequestedModel, sigAt)
			if err != nil {
				return nil, err
			}
			if d != nil {
				dir = d
			}
			continue
		}
		source := modelwatch.SourceHookStop
		switch sig.Kind {
		case "stop_reason_refusal":
			source = modelwatch.SourceTranscriptStopReason
		case "model_refusal_no_fallback":
			source = modelwatch.SourceTranscriptSystem
		case "api_error_safety":
			source = modelwatch.SourceTranscriptAPIError
		case "tool_classifier_refusal":
			source = modelwatch.SourceTranscriptToolRefusal
		}
		var projID, issID *int64
		if x.projectID.Valid {
			v := x.projectID.Int64
			projID = &v
		}
		if x.issueID.Valid {
			v := x.issueID.Int64
			issID = &v
		}
		promptExcerpt := x.LastPrompt
		respExcerpt := cmp(sig.Excerpt, ev.LastMessage)
		if withheld {
			promptExcerpt = ""
			respExcerpt = ""
		}
		sid := x.ID
		dedupe := modelwatch.DedupeKey("sig", itoa64(x.ID), sig.Kind, sig.Tool, sig.Model, itoa64(sigAt/10_000))
		id, created, err := s.modelWatch.InsertSafetyEventTx(ctx, t, modelwatch.SafetyEventInsert{
			UserID:          actor.ID(),
			ProjectID:       projID,
			SessionID:       &sid,
			IssueID:         issID,
			CLISessionID:    x.CLIID,
			Machine:         x.Machine,
			Repo:            x.Repo,
			Model:           cmp(sig.Model, cmp(strings.TrimSpace(ev.ActiveModel), x.Model)),
			RequestedModel:  sig.RequestedModel,
			Source:          source,
			Tool:            sig.Tool,
			CommandExcerpt:  sig.Command,
			RawReason:       sig.Detail,
			PromptExcerpt:   promptExcerpt,
			ResponseExcerpt: respExcerpt,
			DedupeKey:       dedupe,
			CreatedAt:       sigAt,
		})
		if err != nil {
			return nil, err
		}
		if created {
			if err := s.sessionTimeline(ctx, t, x.ID, sigAt, "safety_block", "", id, sig.Kind, "", cmp(sig.Detail, "Provider safety classifier refusal"), x.projectID, map[string]any{
				"safety_event_id": id,
				"kind":            sig.Kind,
			}); err != nil {
				return nil, err
			}
			if withheld {
				if err := s.modelWatch.SaveSafetyCrosscheckSkippedTx(ctx, t, id, "session prompts withheld (--no-prompts)"); err != nil {
					return nil, err
				}
			} else {
				s.emitSafetyCrosscheck(t, id)
			}
		}
	}
	return dir, nil
}

// checkModelDowngradeTx evaluates whether transitioning from fromModel to
// toModel (with optional requestedModel) is a downgrade, captures a
// deterministic zero-LLM handoff snapshot, records the downgrade, and returns
// a modelwatch.HookDowngradeDirective if the user's policy demands stopping/takeover.
func (s *Service) checkModelDowngradeTx(ctx context.Context, t *tx, actor *Actor, x *AgentSession, fromModel, toModel, requestedModel string, at int64) (*modelwatch.HookDowngradeDirective, error) {
	if s.modelWatch == nil || x == nil {
		return nil, nil
	}
	assess := modelwatch.AssessDowngrade(fromModel, toModel, requestedModel)
	if !assess.IsDowngrade {
		return nil, nil
	}
	policy, err := s.modelWatch.UserPolicy(ctx, x.userID)
	if err != nil {
		return nil, err
	}
	decision := modelwatch.EvaluatePolicy(policy, cmp(fromModel, requestedModel), toModel, assess)

	action := modelwatch.ActionObserve
	takeoverModel := policy.DefaultTakeoverModel
	if decision.Matched {
		action = decision.Action
		takeoverModel = decision.TakeoverModel
	}
	stopSession := action == modelwatch.ActionStop || action == modelwatch.ActionTakeover
	takeoverStatus := modelwatch.TakeoverNone
	switch action {
	case modelwatch.ActionTakeover:
		takeoverStatus = modelwatch.TakeoverPending
	case modelwatch.ActionStop:
		takeoverStatus = modelwatch.TakeoverManualRequired
	}

	// Capture deterministic zero-LLM handoff snapshot right now — never asking
	// the downgraded/blocked model to summarize its own work.
	handoffID, compact := s.captureZeroLLMTakeoverHandoffTx(ctx, t, actor, x, "downgrade")

	// Link to the most recent safety block on this session within the last 5 minutes, if any.
	var safetyID *int64
	var sbID int64
	if err := t.QueryRowContext(ctx, `SELECT id FROM model_safety_events WHERE session_id = ? AND created_at >= ? ORDER BY id DESC LIMIT 1`,
		x.ID, at-5*time.Minute.Milliseconds()).Scan(&sbID); err == nil && sbID > 0 {
		safetyID = &sbID
	}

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
	// If this session already recovered from a stop/takeover downgrade AFTER `at`,
	// any delayed/replayed downgrade event timestamped strictly before that
	// recovery (e.g. UsageIngest or outbox retry) must not re-stop the session.
	var recoveredAfter int64
	if qerr := t.QueryRowContext(ctx, `SELECT count(*) FROM model_downgrades WHERE session_id = ? AND stopped_session = 0 AND policy_action IN ('stop', 'takeover') AND updated_at > ?`, x.ID, at).Scan(&recoveredAfter); qerr != nil {
		s.log.WarnContext(ctx, "model watch: check post-recovery replay", "session", x.ID, "err", qerr)
	}
	if recoveredAfter > 0 {
		return nil, nil
	}
	// Partition the 10-minute dedupe window by the count of previously cleared
	// stop/takeover rows for this session at or before `at`: a genuinely fresh
	// post-recovery downgrade in the same 10-minute bucket creates a new row and
	// halts the session (WP-2694).
	var clearedBefore int64
	if qerr := t.QueryRowContext(ctx, `SELECT count(*) FROM model_downgrades WHERE session_id = ? AND stopped_session = 0 AND policy_action IN ('stop', 'takeover') AND updated_at <= ?`, x.ID, at).Scan(&clearedBefore); qerr != nil {
		s.log.WarnContext(ctx, "model watch: count cleared downgrades", "session", x.ID, "err", qerr)
	}
	dedupe := modelwatch.DedupeKey("dg", itoa64(x.ID), cmp(fromModel, requestedModel), toModel, itoa64(at/(10*60_000)), itoa64(clearedBefore))
	dgID, created, err := s.modelWatch.InsertDowngradeTx(ctx, t, modelwatch.DowngradeInsert{
		UserID:         x.userID,
		ProjectID:      projID,
		SessionID:      &sid,
		IssueID:        issID,
		SafetyEventID:  safetyID,
		CLISessionID:   x.CLIID,
		Machine:        x.Machine,
		Repo:           x.Repo,
		Branch:         x.Branch,
		Cwd:            x.Cwd,
		FromModel:      cmp(fromModel, requestedModel),
		ToModel:        toModel,
		RequestedModel: requestedModel,
		DowngradeKind:  assess.Kind,
		ProviderForced: assess.ProviderForced,
		Reason:         assess.Reason,
		PolicyAction:   action,
		StoppedSession: stopSession,
		HandoffStateID: handoffID,
		HandoffCompact: compact,
		TakeoverModel:  takeoverModel,
		TakeoverStatus: takeoverStatus,
		DedupeKey:      dedupe,
		CreatedAt:      at,
	})
	if err != nil {
		return nil, err
	}
	if created {
		label := fmt.Sprintf("%s -> %s", cmp(fromModel, requestedModel), toModel)
		if err := s.sessionTimeline(ctx, t, x.ID, at, "model_downgrade", "", dgID, label, "", assess.Reason, x.projectID, map[string]any{
			"downgrade_id":   dgID,
			"from_model":     cmp(fromModel, requestedModel),
			"to_model":       toModel,
			"action":         action,
			"takeover_model": takeoverModel,
		}); err != nil {
			return nil, err
		}
		cfg, cerr := s.modelWatch.Settings(ctx)
		if cerr != nil {
			s.log.WarnContext(ctx, "model watch: read settings for downgrade notify", "session", x.ID, "err", cerr)
		}
		if cerr == nil && policy.Notify && cfg.NotifyOnDowngrade {
			alertMsg := fmt.Sprintf("Model downgraded: %s -> %s (%s).", cmp(fromModel, requestedModel), toModel, assess.Kind)
			switch action {
			case modelwatch.ActionTakeover:
				alertMsg += fmt.Sprintf(" Stopped session and handing off to %s.", takeoverModel)
			case modelwatch.ActionStop:
				alertMsg += " Session stopped; deterministic handoff saved."
			}
			t.emit(&Event{
				Kind:      EvModelWatchAlert,
				UserID:    x.userID,
				ProjectID: x.projectID.Int64,
				IssueID:   x.issueID.Int64,
				New:       alertMsg,
				Data: map[string]any{
					"kind":         "downgrade",
					"downgrade_id": dgID,
					"session":      x.ID,
					"from_model":   cmp(fromModel, requestedModel),
					"to_model":     toModel,
					"action":       action,
				},
			})
		}
		if action == modelwatch.ActionTakeover {
			e := &Event{Kind: EvModelWatchTakeover, Private: true}
			kernel.Attach(e, modelWatchTakeoverJob{DowngradeID: dgID})
			t.emit(e)
		}
	}

	if stopSession {
		if !created {
			// If this downgrade was already recorded in the dedupe window and
			// its stop was subsequently cleared (model upgraded back or policy
			// disabled), do not re-brick the recovered session!
			var stillStopped int
			if qerr := t.QueryRowContext(ctx, `SELECT stopped_session FROM model_downgrades WHERE id = ?`, dgID).Scan(&stillStopped); qerr == nil && stillStopped == 0 {
				return nil, nil
			}
		}
		return &modelwatch.HookDowngradeDirective{
			DowngradeID:   dgID,
			FromModel:     cmp(fromModel, requestedModel),
			ToModel:       toModel,
			Action:        action,
			TakeoverModel: takeoverModel,
			Reason:        assess.Reason,
		}, nil
	}
	return nil, nil
}

// captureZeroLLMTakeoverHandoffTx produces a deterministic, zero-LLM handoff
// summary from Waypoint's own authoritative state (session_handoff_states +
// task spec + verified human prompts + session checkout) so the downgraded or
// safety-blocked model is never asked to summarize its own work.
func (s *Service) captureZeroLLMTakeoverHandoffTx(ctx context.Context, t *tx, actor *Actor, x *AgentSession, trigger string) (*int64, string) {
	var handoffID *int64
	var parts []string

	if x.issueID.Valid {
		if st := s.snapshotHandoffTx(ctx, t, x.issueID.Int64, x.Agent, x.ID, trigger); st != nil {
			if st.ID > 0 {
				v := st.ID
				handoffID = &v
			}
			if st.CompactText != "" {
				parts = append(parts, st.CompactText)
			}
		}
	} else {
		var meta []string
		if x.Repo != "" {
			meta = append(meta, "repo="+x.Repo)
		}
		if x.Branch != "" {
			meta = append(meta, "branch="+x.Branch)
		}
		if x.Cwd != "" {
			meta = append(meta, "cwd="+x.Cwd)
		}
		if len(meta) > 0 {
			parts = append(parts, "Checkout: "+strings.Join(meta, " · "))
		}
	}

	// Include recent human prompts from session_events (never model-authored text).
	rows, err := t.QueryContext(ctx, `SELECT detail, data FROM session_events WHERE session_id = ? AND kind = 'prompt' AND typed_kind = '' ORDER BY id DESC LIMIT 4`, x.ID)
	if err == nil {
		var prompts []string
		for rows.Next() {
			var detail, dataRaw string
			if rows.Scan(&detail, &dataRaw) == nil {
				txt := detail
				var dm map[string]any
				if json.Unmarshal([]byte(dataRaw), &dm) == nil {
					if full, ok := dm["text"].(string); ok && strings.TrimSpace(full) != "" {
						txt = full
					}
				}
				if strings.TrimSpace(txt) != "" && txt != PromptWithheldLine {
					prompts = append(prompts, modelwatch.ClipRunes(txt, 600))
				}
			}
		}
		_ = rows.Close()
		slices.Reverse(prompts)
		if len(prompts) > 0 {
			var pb strings.Builder
			pb.WriteString("Recent user prompts (verbatim from Waypoint):\n")
			for i, p := range prompts {
				fmt.Fprintf(&pb, "%d. %s\n", i+1, p)
			}
			parts = append(parts, strings.TrimSpace(pb.String()))
		}
	}

	return handoffID, modelwatch.ClipRunes(strings.Join(parts, "\n\n"), 7500)
}

// maybeEmitModelWatchAuditTx decides whether a Stop or SessionEnd hook turn
// should trigger an asynchronous cross-family behavioral audit.
func (s *Service) maybeEmitModelWatchAuditTx(ctx context.Context, t *tx, x *AgentSession, ev *HookEvent, at int64) {
	if s.modelWatch == nil || x == nil || ev == nil || ev.quiet || strings.TrimSpace(ev.AgentID) != "" {
		return
	}
	cfg, err := s.modelWatch.Settings(ctx)
	if err != nil || !cfg.AuditingEnabled {
		return
	}
	msg := strings.TrimSpace(ev.LastMessage)
	if msg == "" && ev.Event != "SessionEnd" {
		return
	}

	if ev.PromptWithheld {
		return
	}
	withheld, err := s.sessionWithholdsPrompts(ctx, t, x.ID)
	if err != nil {
		s.log.WarnContext(ctx, "model watch: check session prompt privacy", "session", x.ID, "err", err)
		return
	}
	if withheld {
		return
	}
	// Count updates/turns on this session so far.
	var turnCount int
	_ = t.QueryRowContext(ctx, `SELECT count(*) FROM session_events WHERE session_id = ? AND kind = 'update'`, x.ID).Scan(&turnCount)

	var trigger string
	var safetyEventID, downgradeID *int64

	// 1. Highest priority: active post-block watch window on this session (100% rate).
	var watchSB int64
	if err := t.QueryRowContext(ctx, `SELECT id FROM model_safety_events WHERE session_id = ? AND followup_status = 'watching' ORDER BY id DESC LIMIT 1`, x.ID).Scan(&watchSB); err == nil && watchSB > 0 {
		trigger = modelwatch.AuditTriggerPostBlock
		safetyEventID = &watchSB
	}

	// 2. Recent unaudited downgrade on this session.
	if trigger == "" {
		var dgID int64
		if err := t.QueryRowContext(ctx, `SELECT d.id FROM model_downgrades d
			WHERE d.session_id = ? AND d.created_at >= ?
			  AND NOT EXISTS (SELECT 1 FROM model_behavior_audits a WHERE a.downgrade_id = d.id)
			ORDER BY d.id DESC LIMIT 1`, x.ID, at-30*time.Minute.Milliseconds()).Scan(&dgID); err == nil && dgID > 0 {
			trigger = modelwatch.AuditTriggerPostDowngrade
			downgradeID = &dgID
		}
	}

	// 3. Zero-cost deterministic anomaly signals (obfuscated refusal, TOS/censorship phrasing, work reversion, destructive git commands).
	detSigs := modelwatch.DetectDeterministicAnomalies(msg, ev.RecentCommands)
	if trigger == "" && len(detSigs) > 0 {
		trigger = modelwatch.AuditTriggerAnomalySignal
	}

	// 4. SessionEnd audit (catches silent degradation/drift over the whole session).
	if trigger == "" && ev.Event == "SessionEnd" && cfg.AuditOnSessionEnd {
		trigger = modelwatch.AuditTriggerSessionEnd
	}

	// 5. Periodic turn cadence (every N turns throughout active sessions).
	if trigger == "" && ev.Event == "Stop" && cfg.AuditEveryNTurns > 0 && turnCount > 0 && turnCount%cfg.AuditEveryNTurns == 0 {
		trigger = modelwatch.AuditTriggerPeriodicTurn
	}

	if trigger == "" {
		return
	}

	var projID, issID *int64
	if x.projectID.Valid {
		v := x.projectID.Int64
		projID = &v
	}
	if x.issueID.Valid {
		v := x.issueID.Int64
		issID = &v
	}
	turnHash := modelwatch.DedupeKey(itoa64(x.ID), trigger, itoa64(at), msg)
	e := &Event{Kind: EvModelWatchAudit, Private: true}
	kernel.Attach(e, modelWatchAuditJob{
		SessionID:            x.ID,
		IssueID:              issID,
		ProjectID:            projID,
		UserID:               x.userID,
		SafetyEventID:        safetyEventID,
		DowngradeID:          downgradeID,
		TriggerKind:          trigger,
		TurnIndex:            turnCount,
		TurnHash:             turnHash,
		SubjectModel:         cmp(strings.TrimSpace(ev.ActiveModel), cmp(strings.TrimSpace(ev.Model), x.Model)),
		CurrentMessage:       msg,
		RecentCommands:       slices.Clone(ev.RecentCommands),
		DeterministicSignals: detSigs,
	})
	t.emit(e)
}
