package core

import (
	"context"
	"strings"
)

// deliverInstructions answers a SessionStart, SubagentStart, UserPromptSubmit,
// or synchronous context PostModelSwitch with the session's instructions and
// records each one, sent or not (ADR145).
//
// Deduplication rules (so model-targeted instructions reach sessions whose
// model only becomes known at first prompt/context or changes mid-session,
// without duplicating already-delivered instructions):
//   - SessionStart(startup|clear|compact): fresh context epoch; delivers all
//     matching instructions (compact also includes moment="compact").
//   - SessionStart(resume): keeps existing context; skips instructions whose
//     current rev was already sent in the current compaction epoch.
//   - UserPromptSubmit / PostModelSwitch(source="context"): main-thread late
//     model discovery or mid-session model switch. Skips entirely when the model
//     is still unknown (to avoid spamming unknown_model on every prompt), and
//     skips instructions whose current rev was already sent or cut in the
//     current compaction epoch.
//   - SubagentStart(source="context"): OpenCode subagent late model discovery;
//     skips instructions whose current rev was already sent or cut for this
//     (session_id, agent_id).
func (s *Service) deliverInstructions(ctx context.Context, t *tx, x *AgentSession, ev *HookEvent) (string, error) {
	isSubagent := ev.Event == "SubagentStart"
	isLateMain := ev.Event == "UserPromptSubmit" || ev.Event == "PostModelSwitch"
	var a InstructionAudience
	if isSubagent {
		a = InstructionAudience{Scope: InstrScopeSubagent, Model: strings.TrimSpace(ev.AgentModel), AgentType: ev.AgentType}
	} else {
		model := cmp(strings.TrimSpace(ev.ActiveModel), cmp(strings.TrimSpace(ev.Model), x.Model))
		if isLateMain && model == "" {
			return "", nil
		}
		a = InstructionAudience{Scope: InstrScopeMain, Model: model, Compact: ev.Event == "SessionStart" && ev.Source == "compact"}
	}
	if isSubagent && ev.Source == "context" && a.Model == "" {
		return "", nil
	}
	_, picked, outcomes, err := s.instructionsFor(ctx, t, x.projectID, a)
	if err != nil || len(picked) == 0 {
		return "", err
	}
	// Main-thread deduplication is scoped to x.instrEpoch, which
	// applyHookEvent increments on every non-resume SessionStart
	// (startup|clear|compact) — including quiet Waypoint-initiated
	// compactions, zero-match compactions, and multi-event outbox batches.
	epoch := x.instrEpoch
	now := s.hookTime(ev)
	var parts []string
	for n, in := range picked {
		if ev.Event == "SessionStart" && ev.Source == "resume" && outcomes[n] == InstrSent {
			var had int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_instruction_deliveries
				WHERE session_id = ? AND epoch = ? AND instruction_id = ? AND rev = ? AND agent_id = '' AND outcome = ?`,
				x.ID, epoch, in.ID, in.Rev, InstrSent).Scan(&had); err != nil {
				return "", err
			}
			if had > 0 {
				continue
			}
		}
		if isLateMain {
			if outcomes[n] == InstrUnknownModel {
				continue
			}
			var had int
			// Only suppress InstrSent if already sent in this epoch (so an
			// instruction previously cut under a larger-instruction model still
			// delivers if a switch frees budget); suppress repeated InstrCut
			// rows when already sent or cut in this epoch.
			if outcomes[n] == InstrSent {
				if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_instruction_deliveries
					WHERE session_id = ? AND epoch = ? AND instruction_id = ? AND rev = ? AND agent_id = '' AND outcome = ?`,
					x.ID, epoch, in.ID, in.Rev, InstrSent).Scan(&had); err != nil {
					return "", err
				}
			} else {
				if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_instruction_deliveries
					WHERE session_id = ? AND epoch = ? AND instruction_id = ? AND rev = ? AND agent_id = '' AND outcome IN (?, ?)`,
					x.ID, epoch, in.ID, in.Rev, InstrSent, InstrCut).Scan(&had); err != nil {
					return "", err
				}
			}
			if had > 0 {
				continue
			}
		}
		if isSubagent && ev.Source == "context" {
			if outcomes[n] == InstrUnknownModel {
				continue
			}
			var had int
			if outcomes[n] == InstrSent {
				if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_instruction_deliveries
					WHERE session_id = ? AND instruction_id = ? AND rev = ? AND agent_id = ? AND outcome = ?`,
					x.ID, in.ID, in.Rev, ev.AgentID, InstrSent).Scan(&had); err != nil {
					return "", err
				}
			} else {
				if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_instruction_deliveries
					WHERE session_id = ? AND instruction_id = ? AND rev = ? AND agent_id = ? AND outcome IN (?, ?)`,
					x.ID, in.ID, in.Rev, ev.AgentID, InstrSent, InstrCut).Scan(&had); err != nil {
					return "", err
				}
			}
			if had > 0 {
				continue
			}
		}
		agentID := ""
		rowEpoch := epoch
		if isSubagent {
			agentID = ev.AgentID
			rowEpoch = 0
		}
		var model any
		if a.Model != "" {
			model = a.Model
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO agent_instruction_deliveries(instruction_id, rev, session_id, project_id, agent_id, agent_type, model, event, source, chars, outcome, created_at, epoch)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, in.ID, in.Rev, x.ID, x.projectID, agentID, a.AgentType, model, ev.Event, ev.Source, len(in.Body), outcomes[n], now, rowEpoch); err != nil {
			return "", err
		}
		if outcomes[n] == InstrSent {
			parts = append(parts, in.Body)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}
