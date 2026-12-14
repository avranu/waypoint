package core

import (
	"fmt"
	"strings"
	"time"
)

// Temporary Fable escalation window (WP-2405): during the 1-month window
// [tempFableStart, tempFableDefaultUntil), deterministically complex Claude
// runner jobs escalate to claude-fable-5-2 instead of burning non-Fable weekly
// quota. Once now >= expiry, escalation automatically reverts to baseline.
const (
	tempFableModel = "claude-fable-5-2"
)

var (
	tempFableStart        = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	tempFableDefaultUntil = time.Date(2027, 1, 14, 18, 0, 0, 0, time.UTC)
)

// fableEscalation records why a complex Claude runner job was temporarily
// escalated to claude-fable-5-2 during the authorized window (WP-2405).
type fableEscalation struct {
	Model     string
	BaseModel string
	Reason    string
	Until     time.Time
}

// fableEscalationUntil returns the active temporary Fable expiry timestamp and
// whether temporary escalation is enabled. Empty Config.FableEscalateUntil
// defaults to tempFableDefaultUntil; "off", "0", or "false" disables it; an
// RFC3339 timestamp overrides the expiry.
func (s *Service) fableEscalationUntil() (time.Time, bool) {
	raw := strings.TrimSpace(s.cfg.FableEscalateUntil)
	if raw == "" {
		return tempFableDefaultUntil, true
	}
	switch strings.ToLower(raw) {
	case "off", "0", "false", "disabled", "none":
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		s.log.Warn("invalid FableEscalateUntil; using default expiry", "value", raw, "default", tempFableDefaultUntil.Format(time.RFC3339), "err", err)
		return tempFableDefaultUntil, true
	}
	return t.UTC(), true
}

// tempFableWindowActive reports whether the service clock is inside the
// authorized temporary Fable escalation window [tempFableStart, until).
func (s *Service) tempFableWindowActive() (time.Time, bool) {
	until, ok := s.fableEscalationUntil()
	if !ok {
		return time.Time{}, false
	}
	now := s.now().UTC()
	if now.Before(tempFableStart) || !now.Before(until) {
		return time.Time{}, false
	}
	return until, true
}

// tempFableForBabysit returns the model and escalation metadata for a babysit
// round during the temporary Fable window. Simple first-pass rounds (rungBase),
// non-Claude rounds (e.g. Antigravity assessor in WP-2394), and explicit
// non-default downgrades (e.g. --model haiku) are never escalated.
func (s *Service) tempFableForBabysit(cli string, r rung, babysitModelName, roundModel string) (string, *fableEscalation) {
	if cli != "claude" {
		return roundModel, nil
	}
	until, active := s.tempFableWindowActive()
	if !active {
		return roundModel, nil
	}
	base := cmp(roundModel, babysitModelName)
	switch r {
	case rungStrong:
		// Respect an explicit downgrade like --model haiku; escalate default
		// (sonnet) or opus strong rounds.
		bm := strings.ToLower(strings.TrimSpace(babysitModelName))
		if bm != "" && bm != babysitModel && bm != escalateModel {
			return roundModel, nil
		}
		return tempFableModel, &fableEscalation{
			Model:     tempFableModel,
			BaseModel: cmp(base, babysitModel),
			Reason:    "babysit strong rung",
			Until:     until,
		}
	case rungAssessor:
		return tempFableModel, &fableEscalation{
			Model:     tempFableModel,
			BaseModel: cmp(base, escalateModel),
			Reason:    "babysit assessor rung",
			Until:     until,
		}
	default:
		return roundModel, nil
	}
}

// tempFableForReviewer returns the Claude reviewer model for a review round.
// Only deterministically high-stakes rounds (StakesHigh) escalate from Sonnet
// to claude-fable-5-2 during the active window; normal, elevated, and unknown
// stakes keep their baseline reviewer model.
func (s *Service) tempFableForReviewer(stakes roundStakes) (AgentModel, *fableEscalation) {
	base := stakes.reviewer()
	if stakes.tier != StakesHigh || base.CLI != "claude" {
		return base, nil
	}
	until, active := s.tempFableWindowActive()
	if !active {
		return base, nil
	}
	esc := &fableEscalation{
		Model:     tempFableModel,
		BaseModel: base.Model,
		Reason:    "high-stakes Claude reviewer",
		Until:     until,
	}
	return AgentModel{CLI: "claude", Model: tempFableModel}, esc
}

// tempFableForAudit returns the model and escalation metadata for a Claude
// audit runner job. Routine first-pass audits (normal/elevated bar, Retries == 0,
// haiku, or auxiliary footprint/check/objective audits) are never escalated.
func (s *Service) tempFableForAudit(a *CodeAudit, m AgentModel) (AgentModel, *fableEscalation) {
	if a == nil || m.CLI != "claude" {
		return m, nil
	}
	until, active := s.tempFableWindowActive()
	if !active {
		return m, nil
	}
	if a.Purpose == AuditFootprint || a.Purpose == AuditCheck || a.Purpose == AuditObjective {
		return m, nil
	}
	low := strings.ToLower(strings.TrimSpace(m.Model))
	// Already selected by tempFableForReviewer for a high-stakes Claude review round.
	if low == tempFableModel && a.Purpose == AuditReview && strings.HasSuffix(a.requestKey, ":sonnet") {
		return m, &fableEscalation{
			Model:     tempFableModel,
			BaseModel: "sonnet",
			Reason:    "high-stakes Claude reviewer",
			Until:     until,
		}
	}
	if low != "sonnet" && low != "opus" {
		return m, nil
	}
	var reason string
	switch {
	case a.Weakest == trustedAuditBar:
		reason = "high-stakes Claude audit"
	case a.Retries > 0:
		reason = fmt.Sprintf("retried Claude audit (retry %d)", a.Retries)
	default:
		return m, nil
	}
	return AgentModel{CLI: "claude", Model: tempFableModel}, &fableEscalation{
		Model:     tempFableModel,
		BaseModel: m.Model,
		Reason:    reason,
		Until:     until,
	}
}

func (s *Service) logFableEscalation(kind string, esc *fableEscalation, attrs ...any) {
	if esc == nil {
		return
	}
	args := []any{
		"kind", kind,
		"from", esc.BaseModel,
		"to", esc.Model,
		"reason", esc.Reason,
		"until", esc.Until.UTC().Format(time.RFC3339),
	}
	args = append(args, attrs...)
	s.log.Info("temporary fable escalation", args...)
}
