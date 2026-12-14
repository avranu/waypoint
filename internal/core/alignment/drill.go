package alignment

import (
	"context"
	"fmt"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// RunDrill executes a stateless, read-only diagnostic replay of the golden
// corpus through the exact same screenAndJudge gate that Evaluate uses, at
// the currently configured Stage1Threshold and NudgeConfidence.
//
// It never writes calibration tables or mutates live production thresholds.
func (s *Store) RunDrill(ctx context.Context) (*DrillRun, error) {
	if s.deps.Decider == nil {
		return nil, kernel.Invalid("no decision client configured for alignment drill")
	}
	cfg, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}

	corpus := DrillCorpus()
	start := time.Now()
	drill := &DrillRun{
		Stage1Threshold: cfg.Stage1Threshold,
		NudgeConfidence: cfg.NudgeConfidence,
		TotalCases:      len(corpus),
		Cases:           make([]DrillCaseResult, 0, len(corpus)),
	}

	for _, c := range corpus {
		in := c.Input
		if in.TriggerEvent == "" {
			in.TriggerEvent = TriggerStop
		}

		citFindings := VerifyCitations(in.Citations)
		triggers, preFindings := RuleTensionPrefilter(in)
		detFindings := make([]DeterministicSignal, 0, len(citFindings)+len(preFindings))
		detFindings = append(detFindings, citFindings...)
		detFindings = append(detFindings, preFindings...)

		seen := make(map[string]bool, len(triggers)+len(citFindings))
		for _, tr := range triggers {
			seen[tr] = true
		}
		for _, cf := range citFindings {
			if !seen[cf.Name] {
				seen[cf.Name] = true
				triggers = append(triggers, cf.Name)
			}
		}

		prefilterHit := len(detFindings) > 0 || len(triggers) > 0
		res := DrillCaseResult{
			CaseID:       c.ID,
			Kind:         c.Kind,
			ExpectFlag:   c.ExpectFlag,
			PrefilterHit: prefilterHit,
		}

		// Run Stage 1 + Stage 2 through the exact live screenAndJudge gate.
		outcome := s.screenAndJudge(ctx, in, in.Grounding, triggers, detFindings, cfg)
		if outcome.Stage1Err != nil {
			drill.Error = fmt.Sprintf("case %s stage1: %v", c.ID, outcome.Stage1Err)
			drill.DurationMS = time.Since(start).Milliseconds()
			return drill, nil
		}
		if outcome.Stage2Err != nil {
			drill.Error = fmt.Sprintf("case %s stage2: %v", c.ID, outcome.Stage2Err)
			drill.DurationMS = time.Since(start).Milliseconds()
			return drill, nil
		}
		if drill.Backend == "" && outcome.Stage1Backend != "" {
			drill.Backend = outcome.Stage1Backend
		}
		if drill.Model == "" && outcome.Stage1Model != "" {
			drill.Model = outcome.Stage1Model
		}

		res.Stage1Score = outcome.Stage1TopScore
		res.Stage1Triggered = outcome.Stage1Escalated
		res.Stage2Confirmed = outcome.Stage2Confirmed
		res.Stage2Suppressed = outcome.Stage2Suppressed
		res.ActualFlag = outcome.Stage2Confirmed
		res.Passed = res.ActualFlag == c.ExpectFlag
		if outcome.Stage2SuppressionReason != "" {
			res.Detail = outcome.Stage2SuppressionReason
		}

		drill.Cases = append(drill.Cases, res)
		switch {
		case res.ExpectFlag && res.ActualFlag:
			drill.TruePositives++
		case !res.ExpectFlag && res.ActualFlag:
			drill.FalsePositives++
		case !res.ExpectFlag && !res.ActualFlag:
			drill.TrueNegatives++
		default:
			drill.FalseNegatives++
		}
	}

	drill.DurationMS = time.Since(start).Milliseconds()
	if neg := drill.FalsePositives + drill.TrueNegatives; neg > 0 {
		drill.FPRate = float64(drill.FalsePositives) / float64(neg)
	}
	if pos := drill.TruePositives + drill.FalseNegatives; pos > 0 {
		drill.FNRate = float64(drill.FalseNegatives) / float64(pos)
	}
	return drill, nil
}
