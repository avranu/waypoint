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
// providers remain respected), and held to safetyFloorBar (failing closed on
// no_model_at_bar so weak models below the floor never clear untrusted input).
func safetyRouting(kind string) *gatewayRouting {
	return &gatewayRouting{
		prefix:      safetyRequestPrefix(kind),
		paid:        "never",
		weakest:     safetyFloorBar,
		safetyFloor: true,
	}
}

// safetySurplusRouting returns surplus-priority gateway routing for
// zero-capacity-impact task_safety work (calibration, daily drill probes).
func safetySurplusRouting(kind string) *gatewayRouting {
	return &gatewayRouting{
		prefix:      safetyRequestPrefix(kind),
		paid:        "never",
		priority:    prioritySurplus,
		weakest:     safetyFloorBar,
		safetyFloor: true,
	}
}

// safetyCrossCheckRouting returns surplus-priority gateway routing for
// cross-family shadow checks whose per-row exclude list may empty the bar
// pool: a no_model_at_bar parks nothing, so the next row is asked (c11795).
func safetyCrossCheckRouting() *gatewayRouting {
	r := safetySurplusRouting("xcheck")
	r.perRequestExclude = true
	return r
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

// safetyFamilySpec defines matching tokens and explicit gateway exclude globs
// for model families used in cross-family safety adjudication (WP-2717).
// Short tokens (<=3 chars, or tokenOnly=true) match only on alphanumeric token
// boundaries so substrings never misclassify unrelated model IDs, and every
// family carries explicit globs covering all of its spellings (never naive
// "*<name>*" synthesis).
type safetyFamilySpec struct {
	name      string
	words     []string
	globs     []string
	tokenOnly bool
}

// safetyGatewayExtraGlobs adds globs beyond gatewayFamilies' defaults for
// alternate spellings (e.g. OpenAI o-series models and Claude aliases).
var safetyGatewayExtraGlobs = map[string][]string{
	"claude": {"*opus*", "*sonnet*", "*haiku*"},
	"gpt":    {"*/o1*", "*/o3*", "*/o4*", "o1-*", "o3-*", "o4-*"},
}

// safetyExtraFamilies maps common free/open model families beyond
// gatewayFamilies so cross-family safety adjudicators can identify and exclude
// every family a model belongs to (including multi-family fine-tunes such as
// Qwen-SEA-LION or Gemma-SEA-LION).
var safetyExtraFamilies = []safetyFamilySpec{
	{name: "qwen", words: []string{"qwen"}, globs: []string{"*qwen*"}},
	{name: "kimi", words: []string{"kimi"}, globs: []string{"*kimi*"}},
	{name: "glm", words: []string{"glm"}, globs: []string{"*glm*"}},
	{name: "minimax", words: []string{"minimax"}, globs: []string{"*minimax*"}},
	{name: "mimo", words: []string{"mimo"}, globs: []string{"*mimo*"}},
	{name: "nemotron", words: []string{"nemotron"}, globs: []string{"*nemotron*"}},
	{name: "llama", words: []string{"llama"}, globs: []string{"llama*", "*/llama*", "*-llama*", "*_llama*", "*codellama*", "*tinyllama*"}},
	{name: "sealion", words: []string{"sealion", "sea-lion"}, globs: []string{"*sealion*", "*sea-lion*"}},
	{name: "gemma", words: []string{"gemma"}, globs: []string{"*gemma*"}},
	{name: "cohere", words: []string{"cohere", "command"}, globs: []string{"*cohere*", "*command-*", "*/command*"}},
	{name: "phi", words: []string{"phi"}, globs: []string{"*phi-*", "*/phi-*"}, tokenOnly: true},
	{name: "granite", words: []string{"granite"}, globs: []string{"*granite*"}},
	{name: "step", words: []string{"step", "stepfun"}, globs: []string{"*step-*", "*/step-*", "*stepfun*"}, tokenOnly: true},
	{name: "doubao", words: []string{"doubao"}, globs: []string{"*doubao*"}},
	{name: "hunyuan", words: []string{"hunyuan"}, globs: []string{"*hunyuan*"}},
	{name: "yi", words: []string{"yi"}, globs: []string{"*yi-*", "*/yi-*"}, tokenOnly: true},
}

// stripSafetyModelPrefix removes any "Provider · " display prefix from a
// recorded model string.
func stripSafetyModelPrefix(model string) string {
	raw := strings.TrimSpace(model)
	if _, after, ok := strings.Cut(raw, " · "); ok {
		raw = strings.TrimSpace(after)
	}
	return raw
}

func safetyTokenIn(low, word string) bool {
	parts := strings.FieldsFunc(low, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	return slices.Contains(parts, word)
}

func safetyModelLeaf(raw string) string {
	if i := strings.LastIndex(raw, "/"); i >= 0 {
		return raw[i+1:]
	}
	return raw
}

// safetyModelFamilies returns ALL normalized model families matched by model
// (handling hybrid/fine-tuned IDs like Qwen-SEA-LION or Gemma-SEA-LION).
// Matching is performed strictly on the model leaf (after the last '/') so
// hosting/provider prefixes such as "ollama-eshu/" never bleed into model
// family detection (c11796).
func safetyModelFamilies(model string) []string {
	raw := stripSafetyModelPrefix(model)
	if raw == "" || raw == gatewaySafetyPurpose || raw == gatewayFreeRoute {
		return nil
	}
	low := strings.ToLower(safetyModelLeaf(raw))
	var out []string
	for _, f := range gatewayFamilies {
		if slices.ContainsFunc(f.words, func(w string) bool { return familyWordIn(low, w) }) {
			out = append(out, f.name)
		}
	}
	for _, f := range safetyExtraFamilies {
		matched := slices.ContainsFunc(f.words, func(w string) bool {
			if f.tokenOnly {
				return safetyTokenIn(low, w)
			}
			return strings.Contains(low, w)
		})
		if matched && !slices.Contains(out, f.name) {
			out = append(out, f.name)
		}
	}
	return out
}

// safetyCrossFamilyExcludes builds the gateway exclude list to keep the
// screener's exact model, weights, and every matched model family out of an
// independent cross-family adjudication. Returns (nil, false) when the
// screener model is missing, an unresolved route name, or does not match any
// known model family (failing closed so unlisted sibling models cannot grade
// each other).
func safetyCrossFamilyExcludes(model string) ([]string, bool) {
	raw := stripSafetyModelPrefix(model)
	if raw == "" || raw == gatewaySafetyPurpose || raw == gatewayFreeRoute {
		return nil, false
	}
	fams := safetyModelFamilies(raw)
	if len(fams) == 0 {
		return nil, false
	}
	var pats []string
	add := func(p string) {
		if p != "" && !slices.Contains(pats, p) {
			pats = append(pats, p)
		}
	}
	for _, p := range excludePatterns(raw) {
		add(p)
	}
	for _, f := range gatewayFamilies {
		if slices.Contains(fams, f.name) {
			for _, g := range f.globs {
				add(g)
			}
			for _, g := range safetyGatewayExtraGlobs[f.name] {
				add(g)
			}
		}
	}
	for _, f := range safetyExtraFamilies {
		if slices.Contains(fams, f.name) {
			for _, g := range f.globs {
				add(g)
			}
		}
	}
	if len(pats) == 0 {
		return nil, false
	}
	return pats[:min(len(pats), maxExcludes)], true
}

// safetyModelsShareFamily reports whether two served models are the same model,
// share the same leaf weights, share any model family (set intersection), or
// cannot be proven independent (empty, unresolved route name, or unrecognized
// family on either side).
func safetyModelsShareFamily(screener, auditor string) bool {
	rawA, rawB := stripSafetyModelPrefix(screener), stripSafetyModelPrefix(auditor)
	if rawA == "" || rawB == "" || rawA == gatewaySafetyPurpose || rawA == gatewayFreeRoute || rawB == gatewaySafetyPurpose || rawB == gatewayFreeRoute {
		return true
	}
	if strings.EqualFold(rawA, rawB) || strings.EqualFold(safetyModelLeaf(rawA), safetyModelLeaf(rawB)) {
		return true
	}
	famsA := safetyModelFamilies(rawA)
	famsB := safetyModelFamilies(rawB)
	if len(famsA) == 0 || len(famsB) == 0 {
		return true
	}
	for _, fa := range famsA {
		if slices.Contains(famsB, fa) {
			return true
		}
	}
	return false
}
