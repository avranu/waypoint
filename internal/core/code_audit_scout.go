package core

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
)

const (
	// DefaultAuditScoutTimeoutSecs reserves up to 6 minutes on top of
	// auditTimeout for the runner's deterministic wp scout fan-out +
	// verification pass (sized to fit a 60-90s Stage 1 fan-out + Stage 3
	// verification + Stage 4 dedup with retry headroom, WP-2400).
	DefaultAuditScoutTimeoutSecs = 360
	// DefaultAuditScoutMaxSlices caps deterministic audit slices so Stage 1
	// stays within two Haiku concurrency waves (DefaultConcurrencyCaps["claude"]=6).
	DefaultAuditScoutMaxSlices = 10
	// DefaultAuditScoutBudgetUSD caps total scout + verifier spend per audit
	// attempt well below a typical multi-turn Sonnet/Opus synthesis pass.
	DefaultAuditScoutBudgetUSD = 1.00
	// DefaultAuditScoutDedupThreshold triggers Stage 4 Haiku deduplication only
	// when enough verified claims exist to make grouping worthwhile.
	DefaultAuditScoutDedupThreshold = 6
	// DefaultAuditScoutModel is the default leaf-scout model for runner audits.
	DefaultAuditScoutModel = helperCLI + "/" + helperModel
)

// AuditScoutTelemetry records what the runner's wp scout fan-out and
// independent evidence-verification pass ran for an audit (WP-2400, PL30).
type AuditScoutTelemetry struct {
	BundleID           string   `json:"bundle_id,omitempty"`
	Status             string   `json:"status"` // done, partial, failed, skipped
	Error              string   `json:"error,omitempty"`
	Models             []string `json:"models,omitempty"`
	VerifyModel        string   `json:"verify_model,omitempty"`
	AgentsRan          int      `json:"agents_ran"`
	SlicesTotal        int      `json:"slices_total"`
	SlicesOK           int      `json:"slices_ok"`
	SlicesClean        int      `json:"slices_clean,omitempty"`
	SlicesFinding      int      `json:"slices_finding,omitempty"`
	SlicesUnverified   int      `json:"slices_unverified,omitempty"`
	SlicesFailed       int      `json:"slices_failed,omitempty"`
	ClaimsTotal        int      `json:"claims_total,omitempty"`
	QuotesVerified     int      `json:"quotes_verified,omitempty"`
	QuotesTotal        int      `json:"quotes_total,omitempty"`
	VerifiedFindings   int      `json:"verified_findings"`
	VerifyConfirmed    int      `json:"verify_confirmed"`
	VerifyContested    int      `json:"verify_contested"`
	VerifyInconclusive int      `json:"verify_inconclusive,omitempty"`
	VerifyFailed       int      `json:"verify_failed,omitempty"`
	UnverifiedClaims   int      `json:"unverified_claims,omitempty"`
	Conflicts          int      `json:"conflicts,omitempty"`
	DedupGroups        int      `json:"dedup_groups,omitempty"`
	DurationMS         int64    `json:"duration_ms,omitempty"`
	InputTokens        int64    `json:"input_tokens,omitempty"`
	OutputTokens       int64    `json:"output_tokens,omitempty"`
	CacheReadTokens    int64    `json:"cache_read_tokens,omitempty"`
	CostUSD            float64  `json:"cost_usd,omitempty"`
	BudgetEstimateUSD  float64  `json:"budget_estimate_usd,omitempty"`
	Estimated          bool     `json:"estimated,omitempty"`
	Unpriced           bool     `json:"unpriced,omitempty"`
	Unmeasured         bool     `json:"unmeasured,omitempty"`
	Reused             bool     `json:"reused,omitempty"`
}

var scoutTelemetryStatuses = []string{"done", "partial", "failed", "skipped"}

// auditScoutFor returns the runner scout configuration for an adversarial
// code audit executed by a local CLI reviewer (e.g. claude/sonnet). Gateway
// audits, non-adversarial helper audits (footprint, check, objective, stage),
// and audits already targeting a cheap Haiku reviewer return nil.
func auditScoutFor(a *CodeAudit, m AgentModel) *AuditScout {
	if a == nil || m.CLI == "" || m.CLI == GatewayCLI {
		return nil
	}
	if a.Purpose != "" && a.Purpose != AuditReview {
		return nil
	}
	if isCheapAuditReviewer(m) {
		return nil
	}
	sc := &AuditScout{
		Models:         []string{DefaultAuditScoutModel},
		Verify:         true,
		Dedup:          true,
		DedupThreshold: DefaultAuditScoutDedupThreshold,
		MaxSlices:      DefaultAuditScoutMaxSlices,
		BudgetUSD:      DefaultAuditScoutBudgetUSD,
		TimeoutSecs:    DefaultAuditScoutTimeoutSecs,
		Instructions:   clipText(strings.TrimSpace(a.Instructions), 1200),
		Focus:          slices.Clone(a.Focus),
	}
	if a.Scout.reusable() {
		sc.ReuseBundleID = a.Scout.BundleID
	}
	var ctxText string
	if a.Helpers != nil && strings.TrimSpace(a.Helpers.Context) != "" {
		ctxText = strings.TrimSpace(a.Helpers.Context)
	} else if strings.TrimSpace(a.roundContext) != "" {
		ctxText = strings.TrimSpace(a.roundContext)
	}
	if ctxText != "" {
		sc.Context = clipText(ctxText, 4000)
	}
	return sc
}

// reusable reports whether t names a scout bundle worth handing to a later
// attempt: one that finished (done or partial) with at least one good slice.
func (t *AuditScoutTelemetry) reusable() bool {
	return t != nil && t.BundleID != "" && (t.Status == "done" || t.Status == "partial") && t.SlicesOK > 0
}

func isCheapAuditReviewer(m AgentModel) bool {
	if m.CLI != "claude" {
		return false
	}
	return strings.Contains(strings.ToLower(strings.TrimSpace(m.Model)), "haiku")
}

func (sc *AuditScout) extraTimeout() int {
	if sc == nil {
		return 0
	}
	if sc.TimeoutSecs <= 0 {
		return DefaultAuditScoutTimeoutSecs
	}
	return min(sc.TimeoutSecs, DefaultAuditScoutTimeoutSecs)
}

// scoutTelemetryOf validates and sanitizes the "scout" telemetry object
// reported by a runner job result. Unknown statuses or malformed payloads
// return nil so untrusted runner data cannot corrupt audit records.
func scoutTelemetryOf(result map[string]any) *AuditScoutTelemetry {
	raw, ok := result["scout"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var t AuditScoutTelemetry
	if json.Unmarshal(b, &t) != nil {
		return nil
	}
	t.Status = strings.ToLower(strings.TrimSpace(t.Status))
	if !slices.Contains(scoutTelemetryStatuses, t.Status) {
		return nil
	}
	t.BundleID = excerpt(strings.TrimSpace(t.BundleID), 80)
	t.Error = excerpt(strings.TrimSpace(t.Error), 500)
	t.VerifyModel = excerpt(strings.TrimSpace(t.VerifyModel), 120)
	if len(t.Models) > 8 {
		t.Models = t.Models[:8]
	}
	var cleanModels []string
	for _, m := range t.Models {
		if m = excerpt(strings.TrimSpace(m), 80); m != "" {
			cleanModels = append(cleanModels, m)
		}
	}
	t.Models = cleanModels
	t.AgentsRan = max(t.AgentsRan, 0)
	t.SlicesTotal = max(t.SlicesTotal, 0)
	t.SlicesOK = max(t.SlicesOK, 0)
	t.SlicesClean = max(t.SlicesClean, 0)
	t.SlicesFinding = max(t.SlicesFinding, 0)
	t.SlicesUnverified = max(t.SlicesUnverified, 0)
	t.SlicesFailed = max(t.SlicesFailed, 0)
	t.ClaimsTotal = max(t.ClaimsTotal, 0)
	t.QuotesVerified = max(t.QuotesVerified, 0)
	t.QuotesTotal = max(t.QuotesTotal, 0)
	t.VerifiedFindings = max(t.VerifiedFindings, 0)
	t.VerifyConfirmed = max(t.VerifyConfirmed, 0)
	t.VerifyContested = max(t.VerifyContested, 0)
	t.VerifyInconclusive = max(t.VerifyInconclusive, 0)
	t.VerifyFailed = max(t.VerifyFailed, 0)
	t.UnverifiedClaims = max(t.UnverifiedClaims, 0)
	t.Conflicts = max(t.Conflicts, 0)
	t.DedupGroups = max(t.DedupGroups, 0)
	t.DurationMS = max(t.DurationMS, 0)
	t.InputTokens = max(t.InputTokens, 0)
	t.OutputTokens = max(t.OutputTokens, 0)
	t.CacheReadTokens = max(t.CacheReadTokens, 0)
	if math.IsNaN(t.CostUSD) || math.IsInf(t.CostUSD, 0) || t.CostUSD < 0 {
		t.CostUSD = 0
	}
	if math.IsNaN(t.BudgetEstimateUSD) || math.IsInf(t.BudgetEstimateUSD, 0) || t.BudgetEstimateUSD < 0 {
		t.BudgetEstimateUSD = 0
	}
	return &t
}

// mergeScoutTelemetry preserves earlier attempt scout telemetry when a later
// fallback or retry attempt runs without scout, reuses an earlier bundle, or
// skips scout after an earlier attempt already paid for one. When a retry on
// another runner executes a fresh scout, the record keeps the better of the two
// bundles (the fresh one, unless it failed or has no good slice while the
// earlier one is reusable) and accumulates the other run's agents, tokens,
// spend and duration so no scout spend is lost and a failed retry can't hide a
// good bundle from later attempts (WP-2400, Audits 4610.3 and 4645.1).
func mergeScoutTelemetry(prev, cur *AuditScoutTelemetry) *AuditScoutTelemetry {
	if cur == nil {
		return prev
	}
	if prev == nil {
		return cur
	}
	if cur.Reused {
		return prev
	}
	// A later attempt that ran no scout agents (skipped, failed or an empty
	// partial) must not zero out what an earlier attempt already spent.
	if prev.AgentsRan > 0 && cur.AgentsRan == 0 {
		return prev
	}
	base, extra := cur, prev
	if prev.reusable() && !cur.reusable() {
		base, extra = prev, cur
	}
	if extra.AgentsRan == 0 {
		return base
	}
	merged := *base
	merged.Models = slices.Clone(base.Models)
	merged.AgentsRan += extra.AgentsRan
	merged.InputTokens += extra.InputTokens
	merged.OutputTokens += extra.OutputTokens
	merged.CacheReadTokens += extra.CacheReadTokens
	merged.CostUSD += extra.CostUSD
	merged.BudgetEstimateUSD += extra.BudgetEstimateUSD
	merged.DurationMS += extra.DurationMS
	merged.Estimated = merged.Estimated || extra.Estimated
	merged.Unpriced = merged.Unpriced || extra.Unpriced
	merged.Unmeasured = merged.Unmeasured || extra.Unmeasured
	return &merged
}

func scoutJSON(t *AuditScoutTelemetry) string {
	if t == nil {
		return ""
	}
	b, err := json.Marshal(t)
	if err != nil {
		return ""
	}
	return string(b)
}
