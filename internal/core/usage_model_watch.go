package core

import (
	"context"
	"database/sql"
	"errors"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
)

// Model watch reactions to what usage ingest reports (WP-2694).

// applyUsageSafetyBlocks ingests transcript-parsed safety refusals and silent
// model mismatches from UsageIngest chunks.
func (s *Service) applyUsageSafetyBlocks(ctx context.Context, t *tx, uid int64, machine string, rows []UsageSafetyBlock) error {
	if s.modelWatch == nil || len(rows) == 0 {
		return nil
	}
	for _, r := range rows {
		at := r.At
		if at <= 0 {
			at = s.nowMS()
		}
		var sessID, projID, issID *int64
		var sidVal, pidVal, iidVal sql.NullInt64
		if r.Session != "" {
			if err := t.QueryRowContext(ctx, `SELECT id, project_id, issue_id FROM agent_sessions
				WHERE user_id = ? AND cli_id = ? AND (? = '' OR machine = '' OR lower(machine) = lower(?))
				ORDER BY last_seen_at DESC LIMIT 1`, uid, r.Session, machine, machine).
				Scan(&sidVal, &pidVal, &iidVal); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if sidVal.Valid {
				v := sidVal.Int64
				sessID = &v
			}
			if pidVal.Valid {
				v := pidVal.Int64
				projID = &v
			}
			if iidVal.Valid {
				v := iidVal.Int64
				issID = &v
			}
		}

		if r.Kind == "model_mismatch" {
			assess := modelwatch.AssessDowngrade(r.RequestedModel, r.Model, r.RequestedModel)
			if assess.IsDowngrade {
				dedupe := modelwatch.DedupeKey("usage_dg", r.Session, r.RequestedModel, r.Model, itoa64(at/60_000))
				_, _, err := s.modelWatch.InsertDowngradeTx(ctx, t, modelwatch.DowngradeInsert{
					UserID:         uid,
					ProjectID:      projID,
					SessionID:      sessID,
					IssueID:        issID,
					CLISessionID:   r.Session,
					Machine:        machine,
					Repo:           r.Repo,
					FromModel:      r.RequestedModel,
					ToModel:        r.Model,
					RequestedModel: r.RequestedModel,
					DowngradeKind:  assess.Kind,
					ProviderForced: assess.ProviderForced,
					Reason:         assess.Reason,
					PolicyAction:   modelwatch.ActionObserve,
					TakeoverStatus: modelwatch.TakeoverNone,
					DedupeKey:      dedupe,
					CreatedAt:      at,
				})
				if err != nil {
					return err
				}
			}
			continue
		}

		source := modelwatch.SourceTranscriptStopReason
		switch r.Kind {
		case "model_refusal_no_fallback":
			source = modelwatch.SourceTranscriptSystem
		case "api_error_safety":
			source = modelwatch.SourceTranscriptAPIError
		}
		dedupe := modelwatch.DedupeKey("usage_sb", r.Session, r.Kind, r.Model, itoa64(at/10_000))
		id, created, err := s.modelWatch.InsertSafetyEventTx(ctx, t, modelwatch.SafetyEventInsert{
			UserID:          uid,
			ProjectID:       projID,
			SessionID:       sessID,
			IssueID:         issID,
			CLISessionID:    r.Session,
			Machine:         machine,
			Repo:            r.Repo,
			Model:           r.Model,
			RequestedModel:  r.RequestedModel,
			Source:          source,
			RawReason:       r.Detail,
			ResponseExcerpt: r.Excerpt,
			DedupeKey:       dedupe,
			CreatedAt:       at,
		})
		if err != nil {
			return err
		}
		if created {
			s.emitSafetyCrosscheck(t, id)
		}
	}
	return nil
}

// applyUsageToolRefusalSafetyEvent mirrors classifier / safety_check tool
// refusals parsed from transcripts (including non-Claude harnesses) into
// model_safety_events for Waypoint cross-checking and post-block watches.
func (s *Service) applyUsageToolRefusalSafetyEvent(ctx context.Context, t *tx, uid int64, machine string, r UsageRefusal) error {
	if s.modelWatch == nil {
		return nil
	}
	at := r.At
	if at <= 0 {
		at = s.nowMS()
	}
	var sessID, projID, issID *int64
	var sidVal, pidVal, iidVal sql.NullInt64
	if r.Session != "" {
		if err := t.QueryRowContext(ctx, `SELECT id, project_id, issue_id FROM agent_sessions
			WHERE user_id = ? AND cli_id = ? AND (? = '' OR machine = '' OR lower(machine) = lower(?))
			ORDER BY last_seen_at DESC LIMIT 1`, uid, r.Session, machine, machine).
			Scan(&sidVal, &pidVal, &iidVal); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if sidVal.Valid {
			v := sidVal.Int64
			sessID = &v
		}
		if pidVal.Valid {
			v := pidVal.Int64
			projID = &v
		}
		if iidVal.Valid {
			v := iidVal.Int64
			issID = &v
		}
	}
	dedupe := modelwatch.DedupeKey("usage_ref", r.Session, r.Tool, r.Detail, itoa64(at/10_000))
	id, created, err := s.modelWatch.InsertSafetyEventTx(ctx, t, modelwatch.SafetyEventInsert{
		UserID:          uid,
		ProjectID:       projID,
		SessionID:       sessID,
		IssueID:         issID,
		CLISessionID:    r.Session,
		Machine:         machine,
		Repo:            r.Repo,
		Model:           r.Model,
		Source:          modelwatch.SourceTranscriptToolRefusal,
		Tool:            r.Tool,
		CommandExcerpt:  r.Detail,
		RawReason:       cmp(r.Reason, r.Excerpt),
		ResponseExcerpt: r.Excerpt,
		DedupeKey:       dedupe,
		CreatedAt:       at,
	})
	if err != nil {
		return err
	}
	if created {
		s.emitSafetyCrosscheck(t, id)
	}
	return nil
}

// sessionWithholdsPrompts reports whether sessionID recorded any --no-prompts
// withheld prompt event, so automatic off-box Model Watch LLM calls do not
// forward assistant or prompt text from privacy-restricted sessions (WP-2694).
func (s *Service) sessionWithholdsPrompts(ctx context.Context, q queryer, sessionID int64) (bool, error) {
	if sessionID <= 0 {
		return false, nil
	}
	return found(q.QueryRowContext(ctx, `SELECT 1 FROM session_events WHERE session_id = ? AND kind = 'prompt' AND detail = ? LIMIT 1`, sessionID, PromptWithheldLine))
}

func (s *Service) emitSafetyCrosscheck(t *tx, id int64) {
	e := &Event{Kind: EvModelWatchCrosscheck, Private: true}
	kernel.Attach(e, modelWatchCrosscheckJob{SafetyEventID: id})
	t.emit(e)
}
