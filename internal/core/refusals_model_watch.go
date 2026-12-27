package core

import (
	"context"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
)

// Model watch events for refused commands (WP-2694).

// recordRefusalSafetyEventTx mirrors a PermissionDenied refusal into
// model_safety_events with immediate deterministic requestsafety checks and
// schedules an async cross-family safety cross-check.
func (s *Service) recordRefusalSafetyEventTx(ctx context.Context, t *tx, actor *Actor, x *AgentSession, ev *HookEvent, refusalID int64, command, reason string, at int64) error {
	if s.modelWatch == nil || x == nil {
		return nil
	}
	var projID, issID, refID *int64
	if x.projectID.Valid {
		v := x.projectID.Int64
		projID = &v
	}
	if x.issueID.Valid {
		v := x.issueID.Int64
		issID = &v
	}
	if refusalID > 0 {
		v := refusalID
		refID = &v
	}
	withheld := ev.PromptWithheld
	if !withheld {
		w, werr := s.sessionWithholdsPrompts(ctx, t, x.ID)
		if werr != nil {
			s.log.WarnContext(ctx, "model watch: check session prompt privacy on refusal", "session", x.ID, "err", werr)
			withheld = true
		} else {
			withheld = w
		}
	}
	promptExcerpt := x.LastPrompt
	if withheld {
		promptExcerpt = ""
	}
	sid := x.ID
	dedupe := modelwatch.DedupeKey("perm_denied", itoa64(x.ID), ev.Tool, command, itoa64(at/60_000))
	id, created, err := s.modelWatch.InsertSafetyEventTx(ctx, t, modelwatch.SafetyEventInsert{
		UserID:         actor.ID(),
		ProjectID:      projID,
		SessionID:      &sid,
		IssueID:        issID,
		RefusalID:      refID,
		CLISessionID:   x.CLIID,
		Machine:        x.Machine,
		Repo:           x.Repo,
		Model:          cmp(strings.TrimSpace(ev.ActiveModel), cmp(strings.TrimSpace(ev.Model), x.Model)),
		RequestedModel: ev.RequestedModel,
		Source:         modelwatch.SourceHookPermissionDenied,
		Tool:           ev.Tool,
		CommandExcerpt: command,
		RawReason:      reason,
		PromptExcerpt:  promptExcerpt,
		DedupeKey:      dedupe,
		CreatedAt:      at,
	})
	if err != nil || !created {
		return err
	}
	if withheld {
		return s.modelWatch.SaveSafetyCrosscheckSkippedTx(ctx, t, id, "session prompts withheld (--no-prompts)")
	}
	s.emitSafetyCrosscheck(t, id)
	return nil
}
