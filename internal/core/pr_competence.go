package core

import (
	"context"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/prcloseassess"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// isPRGateAgent reports whether actor is an LLM/coding agent subject to PR
// competence gates. Person-authored automation rules (actor.Automation != nil)
// are NOT coding agents and keep their saving person's authority (WP-2987,
// audit #7134.1).
func isPRGateAgent(actor *Actor) bool {
	return actor != nil && actor.WritesAsAgent() && actor.Automation == nil
}

// actorPRModel resolves the authoritative model and effort an agent actor is
// running as for PR action competence checks (WP-2987, audit #7134.9):
//   - Live sessions and runner jobs always use server-recorded observations
//     via rejecterModel (anti-spoofing).
//   - Sessionless bearer-token requests (TokenID != 0) trust ONLY the
//     server-bound api_tokens.agent (TokenAgent), never a client-supplied
//     X-Waypoint-Agent header.
//   - In-process actors with TokenID == 0 (no bearer token, session, or runner
//     job) fall back to cmp(TokenAgent, Agent).
func (s *Service) actorPRModel(ctx context.Context, q queryer, actor *Actor) (strength.Model, error) {
	if actor == nil {
		return strength.Model{}, nil
	}
	m, err := rejecterModel(ctx, q, actor)
	if err != nil {
		return strength.Model{}, err
	}
	if !m.Known() && actor.Session == 0 && actor.RunnerJob == 0 {
		identity := strings.TrimSpace(actor.TokenAgent)
		if identity == "" && actor.TokenID == 0 {
			identity = strings.TrimSpace(actor.Agent)
		}
		if identity != "" {
			return resolveStrengthAtQ(ctx, q, strength.Parse(identity, ""), s.nowMS()), nil
		}
	}
	return m, nil
}

// checkPRAgentCompetence reports whether m meets Waypoint's competence floor
// (>= sonnet 5.5 on medium reasoning) for high-impact PR actions (WP-2987).
// Unknown/unranked models, Tier 1 (fast/small) models, older mid-tier versions
// below sonnet 5.5, and mid-tier models on minimal/low reasoning fail closed.
func checkPRAgentCompetence(m strength.Model) (bool, string) {
	floor := prcloseassess.MinCompetentModel
	if !m.Known() {
		if m.Name != "" {
			return false, fmt.Sprintf("your model (%s) isn't ranked by Waypoint", m.Name)
		}
		return false, "Waypoint doesn't know which model this session runs"
	}
	if m.Tier() < strength.TierMid {
		return false, fmt.Sprintf("%s is below the capability floor (%s)", m, floor)
	}
	if v, reason := strength.Compare(m, floor); v == strength.Weaker {
		return false, fmt.Sprintf("%s is below the capability floor (%s: %s)", m, floor, reason)
	}
	if m.Tier() == strength.TierMid && (m.Effort == "minimal" || m.Effort == "low") {
		return false, fmt.Sprintf("%s reasoning effort is below medium (required for %s)", m, floor)
	}
	return true, ""
}

// requireCompetentPRAgent enforces the competence floor for coding-agent
// actors on high-impact PR actions (WP-2987). People and person-authored
// automations pass immediately. When auditRefusal is true (mutating calls, not
// read-only capability checks like CanMerge), refusals are logged and recorded
// in audit_log for observability (audit #7134.18).
func (s *Service) requireCompetentPRAgent(ctx context.Context, actor *Actor, projectID int64, pr *PullRequest, action string, auditRefusal bool) (strength.Model, error) {
	if !isPRGateAgent(actor) {
		return strength.Model{}, nil
	}
	m, err := s.actorPRModel(ctx, s.db.R, actor)
	if err != nil {
		return strength.Model{}, err
	}
	if ok, why := checkPRAgentCompetence(m); !ok {
		if auditRefusal {
			s.log.InfoContext(ctx, "PR action refused by competence floor",
				"action", action, "model", m.String(), "agent", actor.AgentName(), "reason", why)
			if pr != nil {
				s.audit(ctx, actor, AuditEntry{
					Action:     "pr.competence.refused",
					Category:   AuditControl,
					ProjectID:  projectID,
					TargetType: "pr",
					TargetID:   pr.ID,
					Target:     fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
					URL:        pr.URL,
					Detail:     fmt.Sprintf("refused %s for %s: %s", action, cmp(m.String(), cmp(actor.AgentName(), "unknown")), excerpt(why, 200)),
					About:      actor.AgentName(),
				})
			}
		}
		return m, forbidden("%s requires a model at least as capable as %s (%s); have a stronger agent or a person do it", action, prcloseassess.MinCompetentModel, why)
	}
	return m, nil
}
