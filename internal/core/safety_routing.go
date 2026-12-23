package core

import (
	"context"
	"slices"
	"strings"
)

// safetyFloorBar is the minimum model capability bar for task_safety requests
// routed through OpenLLMs (WP-2716). Holding routing.weakest at reviewFloorBar
// keeps out weak or mismatched free models while models that prove themselves
// on extract/safety feedback automatically clear the bar (OpenLLMs ADR 0096).
const safetyFloorBar = reviewFloorBar

// safetyRouting returns the gateway routing for a task_safety call of kind
// (e.g. "issue", "req", "drill", "drift", "drift-weekly", "xcheck"): an
// X-Request-ID prefix for feedback attribution, routing.paid="never" so
// gateway calls never hit paid pacing upgrades (admin-configured non-gateway
// providers remain respected), and held to safetyFloorBar.
func safetyRouting(kind string) *gatewayRouting {
	return &gatewayRouting{
		prefix:  safetyRequestPrefix(kind),
		paid:    "never",
		weakest: safetyFloorBar,
	}
}

// safetySurplusRouting returns surplus-priority gateway routing for
// zero-capacity-impact task_safety work (calibration, daily drill probes,
// cross-family shadow checks).
func safetySurplusRouting(kind string) *gatewayRouting {
	return &gatewayRouting{
		prefix:   safetyRequestPrefix(kind),
		paid:     "never",
		priority: prioritySurplus,
		weakest:  safetyFloorBar,
	}
}

func safetyRequestPrefix(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return "wp-safety"
	}
	return "wp-safety-" + kind
}

// mergeGatewayExclude appends extra patterns (expanded via excludePatterns)
// onto any exclude list already on ctx without mutating caller slices or
// widening caller-supplied exact entries.
func mergeGatewayExclude(ctx context.Context, extra []string) context.Context {
	if len(extra) == 0 {
		return ctx
	}
	existing := gatewayExcludeOf(ctx)
	if len(existing) == 0 {
		return withGatewayExclude(ctx, extra)
	}
	pats := make([]string, len(existing), len(existing)+len(extra)*2)
	copy(pats, existing)
	for _, m := range extra {
		for _, p := range excludePatterns(m) {
			if !slices.Contains(pats, p) {
				pats = append(pats, p)
			}
		}
	}
	if len(pats) == len(existing) {
		return ctx
	}
	return context.WithValue(ctx, gatewayExcludeKey{}, pats[:min(len(pats), maxExcludes)])
}

// runSafetyAI runs a task_safety structured-output request through the
// configured task_safety chain with safety gateway routing (free-only,
// safetyFloorBar, wp-safety-<kind> X-Request-ID) and WP_SAFETY_EXCLUDE merged
// with any caller-supplied excludes. A caller that already attached a
// *gatewayRouting (such as safetySurplusRouting) keeps its routing.
func (s *Service) runSafetyAI(ctx context.Context, kind, system, prompt string, schema map[string]any, out any) (model, requestID string, err error) {
	chain, err := s.taskChain(ctx, "task_safety")
	if err != nil {
		return "", "", err
	}
	if len(chain) == 0 {
		return "", "", errNoModel
	}
	if gatewayRoutingOf(ctx) == nil {
		ctx = withGatewayRouting(ctx, safetyRouting(kind))
	}
	ctx = mergeGatewayExclude(ctx, gatewaySafetyExclude())
	return s.runAIAnswer(ctx, "task_safety", chain, system, prompt, schema, out)
}

// safetyExtraFamilies maps common free/open model families beyond
// gatewayFamilies so cross-family safety adjudicators (WP-2717) can identify
// and exclude the original screener's family even when it is not one of the
// seven council families.
var safetyExtraFamilies = []struct {
	name  string
	words []string
}{
	{"qwen", []string{"qwen"}},
	{"kimi", []string{"kimi"}},
	{"glm", []string{"glm"}},
	{"minimax", []string{"minimax"}},
	{"mimo", []string{"mimo"}},
	{"nemotron", []string{"nemotron"}},
	{"llama", []string{"llama"}},
	{"sealion", []string{"sealion", "sea-lion"}},
	{"gemma", []string{"gemma"}},
	{"cohere", []string{"cohere", "command"}},
	{"phi", []string{"phi-"}},
	{"granite", []string{"granite"}},
	{"step", []string{"step-"}},
	{"doubao", []string{"doubao"}},
	{"hunyuan", []string{"hunyuan"}},
	{"yi", []string{"yi-"}},
}

// safetyModelFamily returns the normalized model family name for a safety
// screener's served model (handling both raw model IDs and "Provider · model"
// display strings returned by runSafetyAI), or "" if unknown.
func safetyModelFamily(model string) string {
	raw := strings.TrimSpace(model)
	if _, after, ok := strings.Cut(raw, " · "); ok {
		raw = strings.TrimSpace(after)
	}
	if raw == "" {
		return ""
	}
	if fam := modelFamilyOf(raw); fam != "" {
		return fam
	}
	low := strings.ToLower(raw)
	for _, f := range safetyExtraFamilies {
		if slices.ContainsFunc(f.words, func(w string) bool { return strings.Contains(low, w) }) {
			return f.name
		}
	}
	return ""
}
