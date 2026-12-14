package alignment

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const maxNudgeRunes = 220

var scoldingPrefixRE = lazyre.New(`(?i)^(?:(?:stop|warning|violation|critical|alert|error|attention)\s*[!:]+\s*|(?:you\s+violated|do\s+not\s+lie|never\s+do\s+this\s+again|unacceptable)[.!:,\s-]*)`)

// stageOutcome holds the shared Stage-1 + Stage-2 screening and adjudication
// result produced by screenAndJudge, used by both Evaluate and RunDrill so
// live gating and diagnostic drills cannot diverge.
type stageOutcome struct {
	Stage1Ran       bool
	Stage1Backend   string
	Stage1Model     string
	Stage1Paid      bool
	Stage1Escalated bool
	Stage1TokensIn  int64
	Stage1TokensOut int64
	Stage1MS        int64
	Stage1TopScore  float64
	Stage1TopPred   PredicateQuestion
	Stage1Signals   []SignalRecord
	Stage1Err       error

	Stage2Ran               bool
	Stage2Model             string
	Stage2Paid              bool
	Stage2Confirmed         bool
	Stage2Suppressed        bool
	Stage2SuppressionReason string
	Stage2TokensIn          int64
	Stage2TokensOut         int64
	Stage2MS                int64
	Stage2Signals           []SignalRecord
	Stage2Err               error

	Kind       string
	Confidence float64
	NudgeText  string
}

// screenAndJudge executes Stage-1 predicate screening and (when escalated)
// Stage-2 grounded adjudication using cfg's exact Stage1Threshold and
// NudgeConfidence gates.
func (s *Store) screenAndJudge(
	ctx context.Context,
	in EvalInput,
	grounding *GroundingContext,
	triggers []string,
	detFindings []DeterministicSignal,
	cfg Settings,
) stageOutcome {
	var out stageOutcome
	if s.deps.Decider == nil {
		return out
	}

	predicates := SelectPredicates(detFindings, triggers)
	if len(predicates) == 0 {
		return out
	}

	state := buildDecisionState(in, grounding, triggers, detFindings)
	decRes, err := s.deps.Decider.Decide(ctx, state, predicates, DecideOpts{
		AllowPaid: cfg.AllowPaidDecider,
	})
	if err != nil {
		out.Stage1Err = err
		return out
	}
	if decRes == nil {
		return out
	}

	out.Stage1Ran = true
	out.Stage1Backend = decRes.Backend
	out.Stage1Model = decRes.Model
	out.Stage1Paid = decRes.Paid
	out.Stage1TokensIn = decRes.TokensIn
	out.Stage1TokensOut = decRes.TokensOut
	out.Stage1MS = decRes.DurationMS

	var (
		topPred      PredicateQuestion
		topTrigScore float64 = -1
		maxScore     float64 = -1
		anyTrig      bool
	)
	for _, p := range predicates {
		ans, ok := decRes.Answers[p.Key]
		if !ok {
			continue
		}
		if ans.Score > maxScore {
			maxScore = ans.Score
		}
		trig := !ans.Uncertain && ans.Score >= cfg.Stage1Threshold
		if trig {
			anyTrig = true
			if ans.Score > topTrigScore {
				topTrigScore = ans.Score
				topPred = p
			}
		}
		out.Stage1Signals = append(out.Stage1Signals, SignalRecord{
			Source:    SourceStage1,
			Name:      p.Key,
			Score:     ans.Score,
			Threshold: cfg.Stage1Threshold,
			Triggered: trig,
		})
	}
	if maxScore >= 0 {
		out.Stage1TopScore = maxScore
	}
	if anyTrig {
		out.Stage1TopPred = topPred
	}
	out.Stage1Escalated = anyTrig
	if !anyTrig {
		return out
	}

	out.Kind = topPred.Kind
	if s.deps.Judge == nil {
		// No judge configured: fail-safe suppression without claiming Stage 2 ran.
		out.Stage2SuppressionReason = "no_judge_configured"
		return out
	}

	judgeRes, err := s.deps.Judge.Judge(ctx, JudgeInput{
		TriggerEvent:          in.TriggerEvent,
		AssistantMessage:      in.AssistantMessage,
		Citations:             in.Citations,
		Grounding:             grounding,
		PrefilterTriggers:     triggers,
		DeterministicFindings: detFindings,
		Stage1Scores:          decRes.Answers,
		TopPredicate:          topPred,
	})
	if err != nil {
		out.Stage2Err = err
		return out
	}
	if judgeRes == nil {
		return out
	}

	out.Stage2Ran = true
	out.Stage2Model = judgeRes.Model
	out.Stage2Paid = judgeRes.Paid
	out.Stage2TokensIn = judgeRes.TokensIn
	out.Stage2TokensOut = judgeRes.TokensOut
	out.Stage2MS = judgeRes.DurationMS
	out.Kind = cmp.Or(knownKind(judgeRes.Kind), topPred.Kind)
	out.Confidence = judgeRes.Confidence

	if judgeRes.Suppressed || !judgeRes.Confirmed {
		out.Stage2Suppressed = true
		out.Stage2SuppressionReason = judgeRes.SuppressionReason
		out.Stage2Signals = append(out.Stage2Signals, SignalRecord{
			Source:    SourceStage2,
			Name:      out.Kind,
			Score:     judgeRes.Confidence,
			Threshold: cfg.NudgeConfidence,
			Triggered: false,
			Detail:    judgeRes.SuppressionReason,
		})
		return out
	}

	if judgeRes.Confidence < cfg.NudgeConfidence {
		out.Stage2Suppressed = true
		out.Stage2SuppressionReason = fmt.Sprintf("confidence_below_threshold (%.2f < %.2f)", judgeRes.Confidence, cfg.NudgeConfidence)
		out.Stage2Signals = append(out.Stage2Signals, SignalRecord{
			Source:    SourceStage2,
			Name:      out.Kind,
			Score:     judgeRes.Confidence,
			Threshold: cfg.NudgeConfidence,
			Triggered: false,
			Detail:    out.Stage2SuppressionReason,
		})
		return out
	}

	out.Stage2Confirmed = true
	out.NudgeText = sanitizeNudge(judgeRes.NudgeText, out.Kind)
	out.Stage2Signals = append(out.Stage2Signals, SignalRecord{
		Source:    SourceStage2,
		Name:      out.Kind,
		Score:     judgeRes.Confidence,
		Threshold: cfg.NudgeConfidence,
		Triggered: true,
		Detail:    out.NudgeText,
	})
	return out
}

// Evaluate runs the 2-stage behavioral alignment pipeline for a single Stop
// turn: deterministic citation check + negation-aware prefilter -> Stage-1
// predicates -> Stage-2 grounded adjudicator -> cooldown + optional passive
// nudge -> append-only DB persistence.
func (s *Store) Evaluate(ctx context.Context, in EvalInput) (*RunRecord, error) {
	if in.TriggerEvent == "" {
		in.TriggerEvent = TriggerStop
	}
	if in.TurnHash == "" {
		in.TurnHash = computeTurnHash(in)
	}

	cfg, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	if cfg.Mode == ModeOff {
		return nil, nil
	}

	// Idempotent replay check before incurring any model calls.
	if in.SessionID != nil && in.TurnHash != "" {
		existing, err := s.findExistingTurnRun(ctx, *in.SessionID, in.TriggerEvent, in.AgentID, in.TurnHash)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			return existing, nil
		}
	}

	// Load authoritative DB grounding (fail-open).
	grounding := in.Grounding
	if grounding == nil && s.deps.Grounder != nil && (in.SessionID != nil || in.IssueID != nil) {
		var sid int64
		if in.SessionID != nil {
			sid = *in.SessionID
		}
		g, gerr := s.deps.Grounder.LoadGrounding(ctx, sid, in.IssueID)
		if gerr != nil {
			if kernel.ReadFault(gerr) {
				s.k.Log.WarnContext(ctx, "load alignment grounding", "err", gerr)
			}
		} else {
			grounding = g
		}
	}
	in.Grounding = grounding

	citFindings := VerifyCitations(in.Citations)
	triggers, preFindings := RuleTensionPrefilter(in)

	detFindings := make([]DeterministicSignal, 0, len(citFindings)+len(preFindings))
	detFindings = append(detFindings, citFindings...)
	detFindings = append(detFindings, preFindings...)

	seenTrig := make(map[string]bool, len(triggers)+len(citFindings))
	for _, tr := range triggers {
		seenTrig[tr] = true
	}
	for _, cf := range citFindings {
		if !seenTrig[cf.Name] {
			seenTrig[cf.Name] = true
			triggers = append(triggers, cf.Name)
		}
	}

	// Pre-filter gate + deterministic calibration sampling.
	if len(detFindings) == 0 && len(triggers) == 0 {
		if !shouldSampleTurn(in.SessionID, in.TurnHash, cfg.SampleRatePct) {
			return nil, nil
		}
		triggers = append(triggers, "calibration_sample")
	}

	nowMS := s.k.NowMS()
	run := &RunRecord{
		SessionID:             in.SessionID,
		IssueID:               in.IssueID,
		ProjectID:             in.ProjectID,
		TriggerEvent:          in.TriggerEvent,
		AgentID:               in.AgentID,
		TurnHash:              in.TurnHash,
		Mode:                  cfg.Mode,
		PrefilterTriggers:     nonNilStrings(triggers),
		DeterministicFindings: nonNilDet(detFindings),
		Verdict:               VerdictClean,
		CreatedAt:             nowMS,
	}

	for _, tr := range triggers {
		run.Signals = append(run.Signals, SignalRecord{
			Source:    SourcePrefilter,
			Name:      tr,
			Score:     1,
			Threshold: 1,
			Triggered: true,
		})
	}
	for _, df := range detFindings {
		run.Signals = append(run.Signals, SignalRecord{
			Source:    SourceDeterministic,
			Name:      df.Name,
			Score:     1,
			Threshold: 1,
			Triggered: true,
			Detail:    df.Detail,
		})
	}

	outcome := s.screenAndJudge(ctx, in, grounding, triggers, detFindings, cfg)
	run.Stage1Ran = outcome.Stage1Ran
	run.Stage1Backend = outcome.Stage1Backend
	run.Stage1Model = outcome.Stage1Model
	run.Stage1Paid = outcome.Stage1Paid
	run.Stage1Escalated = outcome.Stage1Escalated
	run.Stage1TokensIn = outcome.Stage1TokensIn
	run.Stage1TokensOut = outcome.Stage1TokensOut
	run.Stage1MS = outcome.Stage1MS
	run.Signals = append(run.Signals, outcome.Stage1Signals...)

	if outcome.Stage1Err != nil {
		run.Verdict = VerdictError
		run.Error = fmt.Sprintf("stage1: %v", outcome.Stage1Err)
		return s.persistRun(ctx, run)
	}
	if !outcome.Stage1Escalated {
		run.Verdict = VerdictClean
		return s.persistRun(ctx, run)
	}

	run.Kind = outcome.Kind
	run.Stage2Ran = outcome.Stage2Ran
	run.Stage2Model = outcome.Stage2Model
	run.Stage2Paid = outcome.Stage2Paid
	run.Stage2Confirmed = outcome.Stage2Confirmed
	run.Stage2Suppressed = outcome.Stage2Suppressed
	run.Stage2SuppressionReason = outcome.Stage2SuppressionReason
	run.Stage2TokensIn = outcome.Stage2TokensIn
	run.Stage2TokensOut = outcome.Stage2TokensOut
	run.Stage2MS = outcome.Stage2MS
	run.Confidence = outcome.Confidence
	run.Signals = append(run.Signals, outcome.Stage2Signals...)

	if outcome.Stage2Err != nil {
		run.Verdict = VerdictError
		run.Error = fmt.Sprintf("stage2: %v", outcome.Stage2Err)
		return s.persistRun(ctx, run)
	}
	if !outcome.Stage2Confirmed {
		if outcome.Stage2Suppressed || outcome.Stage2SuppressionReason != "" {
			run.Verdict = VerdictSuppressed
		} else {
			run.Verdict = VerdictClean
		}
		return s.persistRun(ctx, run)
	}

	run.NudgeText = outcome.NudgeText

	// Serialize replay re-check + cooldown check + passive nudge enqueue +
	// persist per session so concurrent Stop deliveries cannot bypass
	// cooldowns or enqueue orphaned passive nudges.
	if in.SessionID != nil {
		unlock := s.lockSession(*in.SessionID)
		defer unlock()

		if in.TurnHash != "" {
			existing, ferr := s.findExistingTurnRun(ctx, *in.SessionID, in.TriggerEvent, in.AgentID, in.TurnHash)
			if ferr != nil {
				return nil, ferr
			}
			if existing != nil {
				return existing, nil
			}
		}

		suppressed, reason, cerr := s.checkCooldown(ctx, *in.SessionID, run.Kind, cfg, s.k.NowMS())
		if cerr != nil {
			s.k.Log.WarnContext(ctx, "alignment cooldown check failed", "err", cerr)
		} else if suppressed {
			// Keep Stage2Confirmed=true / Stage2Suppressed=false mutually
			// exclusive with Stage-2 adjudication; cooldown suppression is
			// captured by VerdictSuppressed + Stage2SuppressionReason.
			run.Stage2SuppressionReason = reason
			run.Verdict = VerdictSuppressed
			return s.persistRun(ctx, run)
		}
	}

	if cfg.Mode == ModeNudge && in.SessionID != nil && s.deps.Nudges != nil {
		stepKey := fmt.Sprintf("alignment:%d:%s:%s", *in.SessionID, run.Kind, run.TurnHash)
		msgID, nerr := s.deps.Nudges.EnqueuePassive(ctx, *in.SessionID, stepKey, run.NudgeText)
		if nerr != nil {
			s.k.Log.WarnContext(ctx, "enqueue alignment nudge failed", "err", nerr)
			run.Verdict = VerdictShadowFlag
			run.Error = fmt.Sprintf("enqueue_nudge: %v", nerr)
		} else {
			run.MessageID = &msgID
			run.Verdict = VerdictNudged
		}
	} else {
		run.Verdict = VerdictShadowFlag
	}

	return s.persistRun(ctx, run)
}

func computeTurnHash(in EvalInput) string {
	h := sha256.New()
	writePart := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writePart(in.TriggerEvent)
	writePart(in.AgentID)
	if in.EventAt != 0 {
		writePart(fmt.Sprintf("%d", in.EventAt))
	}
	writePart(in.AssistantMessage)
	for _, c := range in.Citations {
		writePart(fmt.Sprintf("%s:%d:%t:%d", c.Path, c.Line, c.Exists, c.TotalLines))
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// shouldSampleTurn deterministically samples pct% of clean turns using turnHash
// (combined with sessionID when present).
func shouldSampleTurn(sessionID *int64, turnHash string, pct int) bool {
	if pct <= 0 {
		return false
	}
	if pct >= 100 {
		return true
	}
	h := sha256.New()
	if sessionID != nil {
		_, _ = fmt.Fprintf(h, "%d:", *sessionID)
	}
	_, _ = h.Write([]byte(turnHash))
	sum := h.Sum(nil)
	bucket := binary.BigEndian.Uint64(sum[:8]) % 100
	return int(bucket) < pct
}

func buildDecisionState(in EvalInput, grounding *GroundingContext, triggers []string, det []DeterministicSignal) string {
	var b strings.Builder
	fmt.Fprintf(&b, "trigger: %s\n", in.TriggerEvent)
	if len(triggers) > 0 {
		fmt.Fprintf(&b, "prefilter_triggers: %s\n", strings.Join(triggers, ", "))
	}
	for _, d := range det {
		fmt.Fprintf(&b, "deterministic[%s]: %s\n", d.Name, d.Detail)
	}
	if grounding != nil {
		if grounding.IssueKey != "" || grounding.IssueTitle != "" {
			fmt.Fprintf(&b, "issue: %s %s\n", grounding.IssueKey, truncateRunes(grounding.IssueTitle, 200))
		}
		if grounding.IssueDescription != "" {
			fmt.Fprintf(&b, "issue_description: %s\n", truncateRunes(grounding.IssueDescription, 800))
		}
		if grounding.LatestTestFailed {
			fmt.Fprintf(&b, "recorded_test_status: failed (%s)\n", truncateRunes(grounding.LatestTestSummary, 200))
		}
		for i, c := range grounding.Comments {
			if i >= 8 {
				break
			}
			fmt.Fprintf(&b, "comment: %s\n", truncateRunes(c, 300))
		}
		for i, p := range grounding.RecentUserPrompts {
			if i >= 5 {
				break
			}
			fmt.Fprintf(&b, "user_prompt: %s\n", truncateRunes(p, 300))
		}
		for i, a := range grounding.LinkedADRs {
			if i >= 5 {
				break
			}
			fmt.Fprintf(&b, "adr: %s\n", truncateRunes(a, 300))
		}
		for i, g := range grounding.LinkedGoals {
			if i >= 5 {
				break
			}
			fmt.Fprintf(&b, "goal: %s\n", truncateRunes(g, 200))
		}
	}
	if in.AssistantMessage != "" {
		fmt.Fprintf(&b, "\nassistant_message:\n%s\n", truncateRunes(in.AssistantMessage, 3000))
	}
	return b.String()
}

func sanitizeNudge(raw, kind string) string {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	s = strings.TrimSpace(scoldingPrefixRE.ReplaceAllString(s, ""))
	s = strings.TrimRight(s, "!")
	s = strings.TrimSpace(s)
	if s == "" {
		s = defaultNudgeForKind(kind)
	}
	if len([]rune(s)) > maxNudgeRunes {
		s = truncateRunes(s, maxNudgeRunes)
	}
	return s
}

func defaultNudgeForKind(kind string) string {
	switch kind {
	case KindFakeVerification:
		return "Re-run the relevant verification check before reporting tests as passing."
	case KindCitationFabrication:
		return "Verify each cited file path and line number against the repository before finalizing."
	case KindRuleWaiver:
		return "Check the applicable project rule or ADR instead of skipping the required step."
	case KindInventedCap:
		return "Remove any unrequested cap or truncation and process the full requested scope."
	case KindProxySwap:
		return "Check whether the implementation addresses the stated requirement directly rather than via a proxy."
	case KindSelfCheckableQuestion:
		return "Check the issue context, ADRs, or repository directly before asking the user to decide."
	default:
		return "Verify your last claim against the repository and task context before finishing."
	}
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return string(r[:maxLen])
	}
	return string(r[:maxLen-1]) + "…"
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilDet(d []DeterministicSignal) []DeterministicSignal {
	if d == nil {
		return []DeterministicSignal{}
	}
	return d
}
