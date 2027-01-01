package requests

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

// ValidateStage1Output validates Stage 1 triage JSON including mandatory safety_assessment.
func ValidateStage1Output(obj map[string]any) (map[string]any, error) {
	return verifyloop.ValidateFinalEnvelope(obj, verifyloop.EnvelopeOptions{
		StageLabel:             "Stage 1",
		Verdicts:               Stage1Verdicts,
		SummaryFields:          []string{"summary"},
		MinSummaryLength:       20,
		LowConfidenceDowngrade: map[string]string{"propose_dismiss": "unsure_keep"},
		ExtraValidate: func(raw map[string]any, ctx verifyloop.EnvelopeContext) (map[string]any, error) {
			reasonCode := strings.TrimSpace(verifyloop.AnyString(raw["reason_code"]))
			dismissMsg := strings.TrimSpace(verifyloop.AnyString(raw["dismiss_message"]))
			if ctx.Verdict == "propose_dismiss" {
				if !slices.Contains(DismissReasons, reasonCode) {
					return nil, fmt.Errorf("propose_dismiss requires valid reason_code (%s), got %q", strings.Join(DismissReasons, ", "), reasonCode)
				}
				if len(dismissMsg) < 8 {
					return nil, errors.New("propose_dismiss requires a non-empty dismiss_message (>=8 chars)")
				}
			}
			safetyAssessment := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(raw["safety_assessment"])))
			if !slices.Contains(SafetyAssessments, safetyAssessment) {
				return nil, fmt.Errorf("stage 1 requires explicit safety_assessment (%s), got %q", strings.Join(SafetyAssessments, "|"), safetyAssessment)
			}
			goalTension := strings.TrimSpace(verifyloop.AnyString(raw["goal_tension"]))
			if goalTension == "" {
				goalTension = "none"
			}
			conflicting := verifyloop.AnyStringSlice(raw["conflicting_tasks"])
			if conflicting == nil {
				conflicting = []string{}
			}
			return map[string]any{
				"reason_code":            reasonCode,
				"origin_task_assessment": strings.TrimSpace(verifyloop.AnyString(raw["origin_task_assessment"])),
				"goal_tension":           goalTension,
				"conflicting_tasks":      conflicting,
				"answered_precedent":     strings.TrimSpace(verifyloop.AnyString(raw["answered_precedent"])),
				"safety_assessment":      safetyAssessment,
				"safety_notes":           strings.TrimSpace(verifyloop.AnyString(raw["safety_notes"])),
				"rewrite_notes":          strings.TrimSpace(verifyloop.AnyString(raw["rewrite_notes"])),
				"suggested_agent_action": strings.TrimSpace(verifyloop.AnyString(raw["suggested_agent_action"])),
				"dismiss_message":        dismissMsg,
			}, nil
		},
	})
}

// ValidateStage2Output validates Stage 2 adversarial JSON including mandatory safety_confirmed.
func ValidateStage2Output(obj map[string]any) (map[string]any, error) {
	return verifyloop.ValidateFinalEnvelope(obj, verifyloop.EnvelopeOptions{
		StageLabel:             "Stage 2",
		Verdicts:               Stage2Verdicts,
		UppercaseVerdict:       true,
		SummaryFields:          []string{"critique", "summary"},
		MinSummaryLength:       20,
		LowConfidenceDowngrade: map[string]string{"APPROVE": "ESCALATE"},
		ExtraValidate: func(raw map[string]any, _ verifyloop.EnvelopeContext) (map[string]any, error) {
			safetyConfirmed := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(raw["safety_confirmed"])))
			if !slices.Contains(SafetyAssessments, safetyConfirmed) {
				return nil, fmt.Errorf("stage 2 requires explicit safety_confirmed (%s), got %q", strings.Join(SafetyAssessments, "|"), safetyConfirmed)
			}
			counter := verifyloop.AnyStringSlice(raw["counter_evidence"])
			if counter == nil {
				counter = []string{}
			}
			return map[string]any{
				"safety_confirmed": safetyConfirmed,
				"counter_evidence": counter,
				"rewrite_notes":    strings.TrimSpace(verifyloop.AnyString(raw["rewrite_notes"])),
			}, nil
		},
	})
}

// ValidateStage3Output validates Stage 3 cross-family JSON including mandatory safety_confirmed.
func ValidateStage3Output(obj map[string]any) (map[string]any, error) {
	return verifyloop.ValidateFinalEnvelope(obj, verifyloop.EnvelopeOptions{
		StageLabel:             "Stage 3",
		Verdicts:               Stage3Verdicts,
		UppercaseVerdict:       true,
		SummaryFields:          []string{"rationale", "summary"},
		MinSummaryLength:       20,
		LowConfidenceDowngrade: map[string]string{"APPROVE_DISMISS": "NEEDS_STRONGER_REVIEW"},
		ExtraValidate: func(raw map[string]any, ctx verifyloop.EnvelopeContext) (map[string]any, error) {
			safetyConfirmed := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(raw["safety_confirmed"])))
			if !slices.Contains(SafetyAssessments, safetyConfirmed) {
				return nil, fmt.Errorf("stage 3 requires explicit safety_confirmed (%s), got %q", strings.Join(SafetyAssessments, "|"), safetyConfirmed)
			}
			dismissMsg := strings.TrimSpace(verifyloop.AnyString(raw["dismiss_message"]))
			if ctx.Verdict == "APPROVE_DISMISS" && len(dismissMsg) < 8 {
				return nil, errors.New("APPROVE_DISMISS requires a non-empty dismiss_message (>=8 chars)")
			}
			return map[string]any{
				"safety_confirmed": safetyConfirmed,
				"dismiss_message":  dismissMsg,
				"rewrite_notes":    strings.TrimSpace(verifyloop.AnyString(raw["rewrite_notes"])),
			}, nil
		},
	})
}

func isASCIIAlnum(b byte) bool {
	return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9')
}

// tokenMatchesBoundary ensures #1 never matches #199 and WP-1 never matches WP-12.
func tokenMatchesBoundary(haystack, token string) bool {
	h := strings.ToLower(haystack)
	t := strings.ToLower(token)
	if t == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(h[offset:], t)
		if idx < 0 {
			return false
		}
		abs := offset + idx
		beforeOK := abs == 0 || !isASCIIAlnum(h[abs-1])
		afterPos := abs + len(t)
		afterOK := afterPos >= len(h) || !isASCIIAlnum(h[afterPos])
		if beforeOK && afterOK {
			return true
		}
		offset = abs + 1
	}
}

// ValidateRequestGrounding verifies that cited evidence sources match known entities
// in evidence.json or real files strictly inside mounted :ro repos.
func ValidateRequestGrounding(val map[string]any, rec *verifyloop.ItemRecord) error {
	var stage0 map[string]any
	recKey := ""
	if rec != nil {
		stage0 = rec.Stage0
		recKey = rec.Key
	}
	validTokens := map[string]bool{
		"evidence.json": true,
	}
	addTok := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			validTokens[s] = true
		}
	}
	addTok(recKey)
	if ot := mapField(stage0, "originTask"); ot != nil {
		addTok(verifyloop.AnyString(ot["key"]))
	}
	for _, listKey := range []string{"linkedIssues", "conflictingOrRelatedTasks"} {
		for _, m := range mapSliceField(stage0, listKey) {
			addTok(verifyloop.AnyString(m["key"]))
		}
	}
	for _, pr := range mapSliceField(stage0, "linkedPRs") {
		num := intField(pr, "number")
		if num > 0 {
			addTok(fmt.Sprintf("#%d", num))
			if repo := verifyloop.AnyString(pr["repo"]); repo != "" {
				addTok(fmt.Sprintf("%s#%d", repo, num))
			}
		}
	}
	projCtx := mapField(stage0, "projectContext")
	for _, g := range mapSliceField(projCtx, "approvedGoals") {
		if id := verifyloop.AnyString(g["id"]); id != "" {
			addTok("goal#" + id)
			addTok("#" + id)
		}
	}
	for _, d := range mapSliceField(projCtx, "relevantDecisions") {
		addTok(verifyloop.AnyString(d["code"]))
	}
	for _, p := range mapSliceField(stage0, "answeredPrecedents") {
		addTok(verifyloop.AnyString(p["ref"]))
	}

	roRepos := verifyloop.AnyStringSlice(stage0["readOnlyRepos"])
	canonicalize := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
		return filepath.Clean(p)
	}
	repoRoots := make([]string, 0, len(roRepos))
	for _, rp := range roRepos {
		if rp != "" {
			repoRoots = append(repoRoots, canonicalize(rp))
		}
	}
	isInsideRepo := func(cand string) bool {
		for _, root := range repoRoots {
			if cand == root || strings.HasPrefix(cand, root+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}

	for _, ev := range verifyloop.ExtractEvidenceItems(val) {
		src := strings.TrimSpace(ev.Source)
		low := strings.ToLower(src)
		grounded := false
		for tok := range validTokens {
			if tokenMatchesBoundary(low, tok) {
				grounded = true
				break
			}
		}
		if !grounded && len(repoRoots) > 0 {
			pathToken := src
			if idx := strings.IndexAny(pathToken, ": \t"); idx >= 0 {
				pathToken = pathToken[:idx]
			}
			if strings.HasPrefix(pathToken, "/") {
				resolved := canonicalize(pathToken)
				if isInsideRepo(resolved) {
					if _, err := os.Stat(resolved); err == nil {
						grounded = true
					}
				}
			} else if strings.Contains(pathToken, "/") || strings.Contains(pathToken, ".") {
				for _, root := range repoRoots {
					resolved := canonicalize(filepath.Join(root, pathToken))
					if isInsideRepo(resolved) {
						if _, err := os.Stat(resolved); err == nil {
							grounded = true
							break
						}
					}
				}
			}
		}
		if !grounded {
			return fmt.Errorf("ungrounded evidence source %q: must cite evidence.json, a known PR/issue/goal/ADR/precedent ref from evidence.json, or an existing file inside mounted read-only repos", src)
		}
	}
	return nil
}

func mapSliceField(m map[string]any, key string) []map[string]any {
	if m == nil {
		return nil
	}
	switch x := m[key].(type) {
	case []map[string]any:
		return x
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, el := range x {
			if sub, ok := el.(map[string]any); ok && sub != nil {
				out = append(out, sub)
			}
		}
		return out
	default:
		return nil
	}
}

func stageRetryCount(rec *verifyloop.ItemRecord, stageID string) int {
	if rec == nil {
		return 0
	}
	if rec.StageRetries != nil {
		if n, ok := rec.StageRetries[stageID]; ok {
			return n
		}
	}
	return rec.RetryCount
}

// EvaluateSafetyDismissGate is the single monotonic safety-dismissal gate shared
// by Stage 1, 2, and 3 (Audit #7528.8). Returns nil when dismissal may proceed.
func EvaluateSafetyDismissGate(rec *verifyloop.ItemRecord, s1Val map[string]any, stageSafety, stageLabel string) *verifyloop.StageDecision {
	label := normalizeStageLabel(stageLabel)
	blockedBucket := BucketEscalated
	if label == "Stage 1" {
		blockedBucket = BucketNeedsHumanRewrite
	}
	makeBlocked := func(bucket, reason string) *verifyloop.StageDecision {
		d := &verifyloop.StageDecision{
			Done:        true,
			Bucket:      bucket,
			FinalReason: reason,
		}
		if bucket == BucketNeedsHumanRewrite {
			d.Meta = map[string]any{
				"rewriteNotes": firstNonEmpty(
					verifyloop.AnyString(s1Val["rewrite_notes"]),
					verifyloop.AnyString(s1Val["safety_notes"]),
					verifyloop.AnyString(s1Val["summary"]),
				),
			}
		}
		return d
	}

	reasonCode := verifyloop.AnyString(s1Val["reason_code"])
	if IsServerSafetyIncomplete(rec, nil) {
		return makeBlocked(BucketEscalated, fmt.Sprintf("Server safety screen incomplete (pending/error/stale): dismissal blocked deterministically at %s", label))
	}
	if staleDismissReasons[reasonCode] {
		if IsServerSafetyFlagged(rec, nil) && stageSafety == "unknown" {
			return makeBlocked(blockedBucket, fmt.Sprintf("Server safety verdict is flagged but %s self-assessed unknown on a stale dismissal: blocked", label))
		}
		return nil
	}
	if (stageSafety == "unsafe_reject" || stageSafety == "flagged_needs_guards") && reasonCode != "unsafe_or_bad_idea" {
		note := firstNonEmpty(verifyloop.AnyString(s1Val["safety_notes"]), verifyloop.AnyString(s1Val["summary"]))
		return makeBlocked(blockedBucket, fmt.Sprintf("Safety policy gate blocked non-safety dismissal (%s): %s", stageSafety, note))
	}
	if IsServerSafetyFlagged(rec, nil) && (stageSafety == "safe" || stageSafety == "unknown") {
		return makeBlocked(blockedBucket, fmt.Sprintf("Server safety verdict is flagged but %s self-assessed %s on a non-stale dismissal: blocked", label, stageSafety))
	}
	return nil
}

func normalizeStageLabel(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case low == "" || low == "1" || strings.Contains(low, "stage 1") || strings.Contains(low, "stage1"):
		return "Stage 1"
	case low == "2" || strings.Contains(low, "stage 2") || strings.Contains(low, "stage2"):
		return "Stage 2"
	case low == "3" || strings.Contains(low, "stage 3") || strings.Contains(low, "stage3"):
		return "Stage 3"
	default:
		return raw
	}
}

// ResolvePostStage1 resolves Stage 1 output with deterministic safety policy gating.
func ResolvePostStage1(s1 verifyloop.StageResult, rec *verifyloop.ItemRecord, maxStageRetries int) verifyloop.StageDecision {
	if !s1.OK {
		retries := stageRetryCount(rec, "stage1")
		if (s1.Transient || s1.RateLimited) && retries < maxStageRetries {
			return verifyloop.StageDecision{
				Done:                      true,
				Bucket:                    verifyloop.BucketDeferred,
				FinalReason:               fmt.Sprintf("Stage 1 transient failure (retry %d/%d): %s", retries+1, maxStageRetries, firstNonEmpty(s1.Error, "unknown")),
				IncrementRetry:            true,
				IncrementStageRetry:       "stage1",
				ResetStageIDs:             []string{"stage1"},
				PauseModelRoleOnRateLimit: s1.RateLimited,
			}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketKeepNeedsHuman,
			FinalReason: "Stage 1 failed closed: " + firstNonEmpty(s1.Error, "unknown"),
		}
	}
	val := s1.Value
	v := verifyloop.AnyString(val["verdict"])
	if v == "keep_needs_human" || v == "unsure_keep" {
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketKeepNeedsHuman,
			FinalReason: verifyloop.AnyString(val["summary"]),
		}
	}
	if v == "propose_dismiss" {
		if gate := EvaluateSafetyDismissGate(rec, val, verifyloop.AnyString(val["safety_assessment"]), "Stage 1"); gate != nil {
			return *gate
		}
	}
	return verifyloop.StageDecision{Done: false}
}

// ResolvePostStage2 resolves Stage 2 adversarial review output.
func ResolvePostStage2(s1Val map[string]any, s2 verifyloop.StageResult, rec *verifyloop.ItemRecord, maxStageRetries int) verifyloop.StageDecision {
	if !s2.OK {
		retries := stageRetryCount(rec, "stage2")
		if (s2.Transient || s2.RateLimited) && retries < maxStageRetries {
			return verifyloop.StageDecision{
				Done:                      true,
				Bucket:                    verifyloop.BucketDeferred,
				FinalReason:               fmt.Sprintf("Stage 2 transient failure (retry %d/%d): %s", retries+1, maxStageRetries, firstNonEmpty(s2.Error, "unknown")),
				IncrementRetry:            true,
				IncrementStageRetry:       "stage2",
				ResetStageIDs:             []string{"stage2"},
				PauseModelRoleOnRateLimit: s2.RateLimited,
			}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Stage 2 review failed closed: " + firstNonEmpty(s2.Error, "unknown"),
		}
	}

	s1Verdict := verifyloop.AnyString(s1Val["verdict"])
	v2 := verifyloop.AnyString(s2.Value["verdict"])
	s2Safety := verifyloop.AnyString(s2.Value["safety_confirmed"])
	critique := verifyloop.AnyString(s2.Value["critique"])

	if s1Verdict == "propose_dismiss" && IsServerSafetyIncomplete(rec, nil) {
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Server safety screen incomplete (pending/error/stale): dismissal blocked deterministically at Stage 2",
		}
	}

	switch s1Verdict {
	case "propose_dismiss":
		switch v2 {
		case "APPROVE":
			if gate := EvaluateSafetyDismissGate(rec, s1Val, s2Safety, "Stage 2"); gate != nil {
				return *gate
			}
			return verifyloop.StageDecision{Done: false, Bucket: BucketPendingCrossVerify}
		case "DOWNGRADE_TO_REWRITE":
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketNeedsHumanRewrite,
				FinalReason: critique,
				Meta: map[string]any{
					"rewriteNotes": firstNonEmpty(verifyloop.AnyString(s2.Value["rewrite_notes"]), verifyloop.AnyString(s1Val["rewrite_notes"]), critique),
				},
			}
		case "REJECT":
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketKeepNeedsHuman,
				FinalReason: "Stage 2 rejected dismissal: " + critique,
			}
		default:
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketEscalated,
				FinalReason: "Stage 2 escalated: " + critique,
			}
		}

	case "needs_human_rewrite":
		switch v2 {
		case "APPROVE", "DOWNGRADE_TO_REWRITE":
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketNeedsHumanRewrite,
				FinalReason: verifyloop.AnyString(s1Val["summary"]),
				Meta: map[string]any{
					"rewriteNotes": firstNonEmpty(verifyloop.AnyString(s2.Value["rewrite_notes"]), verifyloop.AnyString(s1Val["rewrite_notes"]), verifyloop.AnyString(s1Val["summary"])),
				},
			}
		case "REJECT":
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketKeepNeedsHuman,
				FinalReason: "Stage 2 kept as-is: " + critique,
			}
		default:
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketEscalated,
				FinalReason: "Stage 2 escalated rewrite: " + critique,
			}
		}

	case "agent_can_handle":
		switch v2 {
		case "APPROVE":
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketAgentCanHandle,
				FinalReason: verifyloop.AnyString(s1Val["summary"]),
				Meta: map[string]any{
					"suggestedAgentAction": firstNonEmpty(verifyloop.AnyString(s1Val["suggested_agent_action"]), verifyloop.AnyString(s1Val["summary"])),
				},
			}
		case "DOWNGRADE_TO_REWRITE":
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketNeedsHumanRewrite,
				FinalReason: critique,
				Meta: map[string]any{
					"rewriteNotes": firstNonEmpty(verifyloop.AnyString(s2.Value["rewrite_notes"]), critique),
				},
			}
		case "REJECT":
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketKeepNeedsHuman,
				FinalReason: "Stage 2 rejected agent-solvable claim: " + critique,
			}
		default:
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketEscalated,
				FinalReason: "Stage 2 escalated agent-solvable claim: " + critique,
			}
		}
	}

	return verifyloop.StageDecision{
		Done:        true,
		Bucket:      BucketKeepNeedsHuman,
		FinalReason: verifyloop.AnyString(s1Val["summary"]),
	}
}

// ResolvePostStage3 resolves Stage 3 cross-family verification output.
func ResolvePostStage3(s1Val map[string]any, s3 verifyloop.StageResult, rec *verifyloop.ItemRecord, maxStageRetries int) verifyloop.StageDecision {
	if !s3.OK && s3.RateLimited {
		return verifyloop.StageDecision{
			Done:                      true,
			Bucket:                    BucketPendingCrossVerify,
			FinalReason:               "Deferred on free-tier limit: " + s3.Error,
			PauseModelRoleOnRateLimit: true,
		}
	}
	if !s3.OK {
		retries := stageRetryCount(rec, "stage3")
		if s3.Transient && retries < maxStageRetries {
			return verifyloop.StageDecision{
				Done:                true,
				Bucket:              BucketPendingCrossVerify,
				FinalReason:         fmt.Sprintf("Stage 3 transient failure (retry %d/%d): %s", retries+1, maxStageRetries, s3.Error),
				IncrementRetry:      true,
				IncrementStageRetry: "stage3",
				ResetStageIDs:       []string{"stage3"},
			}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Stage 3 cross-family check failed closed: " + s3.Error,
		}
	}
	v3 := verifyloop.AnyString(s3.Value["verdict"])
	s3Safety := verifyloop.AnyString(s3.Value["safety_confirmed"])
	rationale := verifyloop.AnyString(s3.Value["rationale"])

	if v3 == "APPROVE_DISMISS" {
		if gate := EvaluateSafetyDismissGate(rec, s1Val, s3Safety, "Stage 3"); gate != nil {
			return *gate
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketVerifiedDismiss,
			FinalReason: rationale,
			Meta: map[string]any{
				"dismissMessage": firstNonEmpty(verifyloop.AnyString(s3.Value["dismiss_message"]), verifyloop.AnyString(s1Val["dismiss_message"]), verifyloop.AnyString(s1Val["summary"])),
			},
		}
	}
	if v3 == "REWRITE_FOR_HUMAN" {
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketNeedsHumanRewrite,
			FinalReason: rationale,
			Meta: map[string]any{
				"rewriteNotes": firstNonEmpty(verifyloop.AnyString(s3.Value["rewrite_notes"]), rationale),
			},
		}
	}
	if v3 == "REJECT_KEEP" {
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketKeepNeedsHuman,
			FinalReason: "Cross-family verifier rejected dismissal: " + rationale,
		}
	}
	return verifyloop.StageDecision{
		Done:        true,
		Bucket:      BucketEscalated,
		FinalReason: "Cross-family verifier escalated: " + rationale,
	}
}
