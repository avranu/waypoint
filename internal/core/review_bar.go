package core

import (
	"fmt"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

// legacyReviewFloorBar is the single-model floor bar stored on historical
// audits and review_stakes rows before qwen4-35b-a3b joined reviewFloorBar
// (WP-2977).
const legacyReviewFloorBar = "deepseek-v4.1-flash"

// qwen4FloorModel is the Qwen4 35B-A3B model included in reviewFloorBar so
// OpenLLMs can use local ollama-eshu Qwen4 and peer free cloud models
// (glm-5.3-flash, minimax-m3.1-flash, qwen3.8-flash-next, mimo-v2.6-flash,
// inkling-2-mini, qwen4-35b-a3b) when higher-bar cloud pools are rate-limited
// (WP-2977). Using the concrete 35b-a3b model name (rather than bare "qwen4")
// prevents OpenLLMs's weakest-of-matches rule from dropping the bar to tiny
// Qwen4 variants while still matching both hosted qwen4-35b-a3b and local
// Qwen4-abliterated:35b-a3b-UD-IQ3_S.
const qwen4FloorModel = "qwen4-35b-a3b"

// reviewFloorBar is the minimum of every code-review, audit, and safety-screen
// request that has no higher one (WP-1440, WP-2977). It is a comma-separated
// list of concrete model names the gateway rates (serialized to OpenLLMs as a
// JSON array in routing.weakest), not a route.
//
// Purposes intentionally left without a weakest bar (assessed in WP-2977):
// prep/prep_trial (surplus exploration ranked by merged-diff hit feedback),
// extract/judge (fast 0-3 similarity scoring ranked by label feedback),
// alignment, periodic_triage, review_again_fallback, and lightweight free-route
// tasks (title, pr_body, work_log, story, breakdown, estimate, automation) —
// leaving them unbarred keeps both local Qwen4 and fast small free models
// eligible without introducing unnecessary no_model_at_bar 503s.
const reviewFloorBar = legacyReviewFloorBar + ", " + qwen4FloorModel

// canonicalWeakestKey returns an order-, case-, and whitespace-insensitive
// canonical key for a weakest model bar (deduplicating repeated entries).
// Falls back to lowercased trimmed text when bar is empty or invalid.
func canonicalWeakestKey(bar string) string {
	models, ok := opencode.ParseWeakest(bar)
	if !ok || len(models) == 0 {
		return strings.ToLower(strings.TrimSpace(bar))
	}
	norm := make([]string, len(models))
	for i, m := range models {
		norm[i] = strings.ToLower(m)
	}
	slices.Sort(norm)
	norm = slices.Compact(norm)
	return strings.Join(norm, ", ")
}

var (
	canonicalReviewFloorBar        = canonicalWeakestKey(reviewFloorBar)
	canonicalLegacyReviewFloorBar  = canonicalWeakestKey(legacyReviewFloorBar)
	canonicalTrustedAuditBar       = canonicalWeakestKey(trustedAuditBar)
	canonicalLegacyTrustedAuditBar = canonicalWeakestKey(legacyTrustedAuditBar)
)

// isReviewFloorBar reports whether weakest is the current reviewFloorBar or
// its historical single-model predecessor (legacyReviewFloorBar), regardless
// of entry order or whitespace, so existing DB rows and equivalent bar lists
// keep their floor classification across deploys.
func isReviewFloorBar(weakest string) bool {
	w := canonicalWeakestKey(weakest)
	return w == canonicalReviewFloorBar || w == canonicalLegacyReviewFloorBar
}

// isTrustedAuditBar reports whether weakest is the current trustedAuditBar or
// its historical single-model predecessor (legacyTrustedAuditBar), regardless
// of entry order, case, or whitespace, so existing DB rows and equivalent bar
// lists keep their high-stakes classification across deploys (WP-3053).
func isTrustedAuditBar(weakest string) bool {
	w := canonicalWeakestKey(weakest)
	return w == canonicalTrustedAuditBar || w == canonicalLegacyTrustedAuditBar
}

// currentAuditBar upgrades a stored floor or trusted bar (including
// legacyReviewFloorBar and legacyTrustedAuditBar) to the current bar so reruns
// and retries of older audits include newly added models.
func currentAuditBar(weakest string) string {
	if isReviewFloorBar(weakest) {
		return reviewFloorBar
	}
	if isTrustedAuditBar(weakest) {
		return trustedAuditBar
	}
	return weakest
}

// sameAuditBar reports whether two stored or computed audit bars represent the
// same quality tier (order- and whitespace-insensitive), treating
// legacyReviewFloorBar/reviewFloorBar and legacyTrustedAuditBar/trustedAuditBar
// as equal.
func sameAuditBar(a, b string) bool {
	if canonicalWeakestKey(a) == canonicalWeakestKey(b) {
		return true
	}
	return (isReviewFloorBar(a) && isReviewFloorBar(b)) ||
		(isTrustedAuditBar(a) && isTrustedAuditBar(b))
}

// legacyTrustedAuditBar is the single-model trusted bar stored on historical
// audits and review_stakes rows before trustedAuditBar expanded to a
// multi-model list (WP-1752, WP-3053).
const legacyTrustedAuditBar = "grok-4.7-medium"

// trustedAuditBar is the weakest model bar a high-stakes change's audit (and
// Tier-2 cross-family verification) accepts (WP-1752, WP-3053): a
// comma-separated list of concrete Tier-2 model IDs across distinct families
// (serialized to OpenLLMs as a JSON array in routing.weakest) so OpenLLMs can
// route across available pools when Cursor/Grok 4.7 candidates are cooling
// down or at limit without dropping below trusted Tier-2 quality.
//
// The bar, not the author's family, is what makes the reviewer trusted, so an
// audit held to it sends no exclude (auditFamilyExclude).
//
// Never use gateway route names ("sonnet", "haiku", "opus", "grok", "claude",
// "audit"): routing.weakest refuses a route with HTTP 400 (WP-1134).
const trustedAuditBar = legacyTrustedAuditBar + ", claude-sonnet-5-5, gemini-helium"

// elevatedAuditBar is the bar of an elevated change's audit (WP-1248): a
// medium-sized or medium-risk change asks for Claude Haiku or better, which
// keeps out the free models whose audits are mostly empty without holding
// out for the few at Sonnet's level. Not "haiku", for the same reason as
// trustedAuditBar: that is one of the gateway's routes.
const elevatedAuditBar = "claude haiku"

// ReviewFloorBar is the exported alias of reviewFloorBar for cmd/wp helpers.
const ReviewFloorBar = reviewFloorBar

// ElevatedAuditBar is the exported alias of elevatedAuditBar for cmd/wp helpers.
const ElevatedAuditBar = elevatedAuditBar

// TrustedAuditBar is the exported alias of trustedAuditBar for cmd/wp helpers.
const TrustedAuditBar = trustedAuditBar

// babysitFloorBar is the minimum capability bar for a babysitter fallback round
// routed through OpenLLMs's code purpose (WP-2538): concrete rated model name
// (never a route like "sonnet"), admitting DeepSeek 4.1 Flash 1214, Muse Ember
// 1.1, anthropic-credits/*, and future coding models that clear the bar.
const babysitFloorBar = reviewFloorBar

// babysitStrongBar is the escalated capability bar for strong/assessor babysit
// fallback rounds routed through OpenLLMs (WP-2538).
const babysitStrongBar = trustedAuditBar

// highStakes says why a change's review needs a trusted reviewer, from the
// facts triage recorded at wp ship ("" when nothing does): a high-risk task,
// sensitive paths, or code the index shows breaks often or much depends on.
// Size alone doesn't count: it is what free models are measured on most.
func highStakes(f *TriageFeatures) string {
	var why []string
	if f.Provenance == RiskHigh {
		why = append(why, "the task's risk is high")
	}
	if len(f.Sensitive) > 0 {
		why = append(why, "it changes sensitive paths ("+strings.Join(f.Sensitive, ", ")+")")
	}
	if f.RiskyFiles > 0 {
		why = append(why, fmt.Sprintf("it changes %s with past bug fixes or many importers", plural1(f.RiskyFiles, "file")))
	}
	return strings.Join(why, "; ")
}
