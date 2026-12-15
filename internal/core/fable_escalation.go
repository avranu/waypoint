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
// WP-2405: temporary 1-month window; safe to remove after 2027-01-14T18:00:00Z.
const (
	tempFableModel = "claude-fable-5-2"

	fableReasonBabysitStrong      = "babysit strong rung"
	fableReasonBabysitAssessor    = "babysit assessor rung"
	fableReasonHighStakesReviewer = "high-stakes Claude reviewer"
	fableReasonHighStakesAudit    = "high-stakes Claude audit"
)

var (
	// Window spans 1 month from the 2026-12-14 ~18:00 UTC request through
	// 2027-01-14T18:00:00Z (starting 2026-12-14T00:00:00Z so deploy on the
	// request day activates immediately while older test clocks stay on baseline).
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
// defaults to tempFableDefaultUntil; "off", "disable", "disabled", "0",
// "false", or "none" disables it; an RFC3339 timestamp overrides the expiry.
// Any other unparseable value fails closed (disables escalation) so a typo by
// an operator never keeps Fable spend turned on.
func (s *Service) fableEscalationUntil() (time.Time, bool) {
	raw := strings.TrimSpace(s.cfg.FableEscalateUntil)
	if raw == "" {
		return tempFableDefaultUntil, true
	}
	switch strings.ToLower(raw) {
	case "off", "0", "false", "disable", "disabled", "none":
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		s.log.Warn("invalid FableEscalateUntil; disabling temporary fable escalation (fail closed)", "value", raw, "err", err)
		return time.Time{}, false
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
	// Respect an explicit downgrade like --model haiku on both strong and assessor rungs.
	bm := strings.ToLower(strings.TrimSpace(babysitModelName))
	if bm != "" && bm != babysitModel && bm != escalateModel {
		return roundModel, nil
	}
	base := cmp(roundModel, babysitModelName)
	switch r {
	case rungStrong:
		return tempFableModel, &fableEscalation{
			Model:     tempFableModel,
			BaseModel: cmp(base, babysitModel),
			Reason:    fableReasonBabysitStrong,
			Until:     until,
		}
	case rungAssessor:
		return tempFableModel, &fableEscalation{
			Model:     tempFableModel,
			BaseModel: cmp(base, escalateModel),
			Reason:    fableReasonBabysitAssessor,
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
		Reason:    fableReasonHighStakesReviewer,
		Until:     until,
	}
	return AgentModel{CLI: "claude", Model: tempFableModel}, esc
}

// isReviewerAuditKey reports whether requestKey is a review round's Claude
// reviewer audit key (reviewerAuditKey = "review-round:%d:sonnet").
func isReviewerAuditKey(requestKey string) bool {
	return strings.HasPrefix(requestKey, "review-round:") && strings.HasSuffix(requestKey, ":sonnet")
}

// tempFableForAudit returns the model and escalation metadata for a Claude
// audit runner job. Routine first-pass audits (normal/elevated bar, Retries == 0,
// haiku, or auxiliary footprint/check/objective audits) are never escalated.
// Once the window expires, an already-queued high-stakes Fable reviewer chain
// automatically reverts back to sonnet.
func (s *Service) tempFableForAudit(a *CodeAudit, m AgentModel) (AgentModel, *fableEscalation) {
	if a == nil || m.CLI != "claude" {
		return m, nil
	}
	low := strings.ToLower(strings.TrimSpace(m.Model))
	until, active := s.tempFableWindowActive()
	if !active {
		if low == tempFableModel && a.Purpose == AuditReview && isReviewerAuditKey(a.requestKey) {
			return AgentModel{CLI: "claude", Model: "sonnet"}, nil
		}
		return m, nil
	}
	if a.Purpose == AuditFootprint || a.Purpose == AuditCheck || a.Purpose == AuditObjective {
		return m, nil
	}
	// Already selected by tempFableForReviewer for a high-stakes Claude review round.
	if low == tempFableModel && a.Purpose == AuditReview && isReviewerAuditKey(a.requestKey) {
		return m, &fableEscalation{
			Model:     tempFableModel,
			BaseModel: "sonnet",
			Reason:    fableReasonHighStakesReviewer,
			Until:     until,
		}
	}
	if low != "sonnet" && low != "opus" {
		return m, nil
	}
	var reason string
	switch {
	case a.Weakest == trustedAuditBar:
		reason = fableReasonHighStakesAudit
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

// effectiveAuditModel returns the effective model name for a running or
// finished audit, reflecting any temporary Fable escalation applied at
// dispatch when a.Model has not been settled yet.
func (s *Service) effectiveAuditModel(a *CodeAudit) string {
	if a == nil {
		return ""
	}
	if a.Model != "" {
		return a.Model
	}
	if a.Slot >= 0 && a.Slot < len(a.chain) {
		m, _ := s.tempFableForAudit(a, a.chain[a.Slot])
		return auditModelName(m)
	}
	return auditActiveModel(a)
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
