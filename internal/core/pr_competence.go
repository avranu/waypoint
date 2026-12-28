package core

import (
	"context"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// minCompetentPRAgent is the capability floor for autonomous high-impact PR
// actions (immediate merge, undraft/draft, label edits, and direct close
// without flagship escalation): sonnet 5.5 on medium reasoning (WP-2987).
var minCompetentPRAgent = strength.Parse("claude-sonnet-5-5", "medium")

// actorPRModel resolves the model and effort an agent actor is running as for
// PR action competence checks (WP-2987). Live sessions and runner jobs always
// use server-recorded observations via rejecterModel (anti-spoofing). For
// sessionless agent API/token calls where neither Session nor RunnerJob is
// set, actor.Agent is parsed through the alias timeline so concrete identities
// (such as "anthropic/claude-haiku-5-5" or "google/gemini-4-neon-high") are
// ranked accurately while generic harness labels stay unknown.
func (s *Service) actorPRModel(ctx context.Context, q queryer, actor *Actor) (strength.Model, error) {
	if actor == nil {
		return strength.Model{}, nil
	}
	m, err := rejecterModel(ctx, q, actor)
	if err != nil {
		return strength.Model{}, err
	}
	if !m.Known() && actor.Session == 0 && actor.RunnerJob == 0 && strings.TrimSpace(actor.Agent) != "" {
		return resolveStrengthAtQ(ctx, q, strength.Parse(strings.TrimSpace(actor.Agent), ""), s.nowMS()), nil
	}
	return m, nil
}

// checkPRAgentCompetence reports whether m meets Waypoint's competence floor
// (>= sonnet 5.5 on medium reasoning) for high-impact PR actions (WP-2987).
// Unknown/unranked models, Tier 1 (fast/small) models, older mid-tier versions
// below sonnet 5.5, and mid-tier models on minimal/low reasoning fail closed.
func checkPRAgentCompetence(m strength.Model) (bool, string) {
	if !m.Known() {
		if m.Name != "" {
			return false, fmt.Sprintf("your model (%s) isn't ranked by Waypoint", m.Name)
		}
		return false, "Waypoint doesn't know which model this session runs"
	}
	if m.Tier() < strength.TierMid {
		return false, fmt.Sprintf("%s is below the capability floor (%s)", m, minCompetentPRAgent)
	}
	if v, reason := strength.Compare(m, minCompetentPRAgent); v == strength.Weaker {
		return false, fmt.Sprintf("%s is below the capability floor (%s: %s)", m, minCompetentPRAgent, reason)
	}
	if m.Tier() == strength.TierMid && (m.Effort == "minimal" || m.Effort == "low") {
		return false, fmt.Sprintf("%s reasoning effort is below medium (required for %s)", m, minCompetentPRAgent)
	}
	return true, ""
}

// requireCompetentPRAgent enforces the competence floor for agent actors on
// high-impact PR actions (WP-2987). People pass immediately.
func (s *Service) requireCompetentPRAgent(ctx context.Context, actor *Actor, action string) (strength.Model, error) {
	if actor == nil || !actor.WritesAsAgent() {
		return strength.Model{}, nil
	}
	m, err := s.actorPRModel(ctx, s.db.R, actor)
	if err != nil {
		return strength.Model{}, err
	}
	if ok, why := checkPRAgentCompetence(m); !ok {
		return m, forbidden("%s requires a model at least as capable as %s (%s); have a stronger agent or a person do it", action, minCompetentPRAgent, why)
	}
	return m, nil
}
