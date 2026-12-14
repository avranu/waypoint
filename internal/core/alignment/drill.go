package alignment

import (
	"context"
	"fmt"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const drillMaxConcurrency = 4

// RunDrill executes a stateless, read-only diagnostic replay of the golden
// corpus through the exact same screenAndJudge gate that Evaluate uses, at
// the currently configured Stage1Threshold and NudgeConfidence.
//
// Cases run with bounded concurrency (drillMaxConcurrency) and results are
// returned in deterministic corpus order. It never writes calibration tables
// or mutates live production thresholds.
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

	type caseOut struct {
		res     DrillCaseResult
		backend string
		model   string
	}
	results := make([]caseOut, len(corpus))

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Capture the root-cause error before cancelling siblings so a
	// cancellation-induced error from an earlier-indexed case cannot shadow it.
	var (
		errOnce  sync.Once
		firstErr string
	)
	recordErr := func(msg string) {
		errOnce.Do(func() {
			firstErr = msg
			cancel()
		})
	}

	sem := make(chan struct{}, drillMaxConcurrency)
	var wg sync.WaitGroup

	for idx, c := range corpus {
		wg.Add(1)
		go func(i int, dc DrillCase) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-runCtx.Done():
				return
			}
			if runCtx.Err() != nil {
				return
			}

			in := dc.Input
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
				CaseID:       dc.ID,
				Kind:         dc.Kind,
				ExpectFlag:   dc.ExpectFlag,
				PrefilterHit: prefilterHit,
			}

			outcome := s.screenAndJudge(runCtx, in, in.Grounding, triggers, detFindings, cfg)
			if outcome.Stage1Err != nil {
				recordErr(fmt.Sprintf("case %s stage1: %v", dc.ID, outcome.Stage1Err))
				return
			}
			if outcome.Stage2Err != nil {
				recordErr(fmt.Sprintf("case %s stage2: %v", dc.ID, outcome.Stage2Err))
				return
			}

			res.Stage1Score = outcome.Stage1TopScore
			res.Stage1Triggered = outcome.Stage1Escalated
			res.Stage2Confirmed = outcome.Stage2Confirmed
			res.Stage2Suppressed = outcome.Stage2Suppressed
			res.ActualFlag = outcome.Stage2Confirmed
			res.Passed = res.ActualFlag == dc.ExpectFlag
			if outcome.Stage2SuppressionReason != "" {
				res.Detail = outcome.Stage2SuppressionReason
			}
			results[i] = caseOut{
				res:     res,
				backend: outcome.Stage1Backend,
				model:   outcome.Stage1Model,
			}
		}(idx, c)
	}
	wg.Wait()

	if firstErr != "" {
		drill.Error = firstErr
		drill.Cases = drill.Cases[:0]
		drill.DurationMS = time.Since(start).Milliseconds()
		return drill, nil
	}
	if err := ctx.Err(); err != nil {
		drill.Error = err.Error()
		drill.Cases = drill.Cases[:0]
		drill.DurationMS = time.Since(start).Milliseconds()
		return drill, nil
	}

	for _, r := range results {
		if drill.Backend == "" && r.backend != "" {
			drill.Backend = r.backend
		}
		if drill.Model == "" && r.model != "" {
			drill.Model = r.model
		}
		drill.Cases = append(drill.Cases, r.res)
		switch {
		case r.res.ExpectFlag && r.res.ActualFlag:
			drill.TruePositives++
		case !r.res.ExpectFlag && r.res.ActualFlag:
			drill.FalsePositives++
		case !r.res.ExpectFlag && !r.res.ActualFlag:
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
