package pipeline

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// Default helper models for mechanical vs judgment tiers.
const (
	defaultHelperModel = "haiku"
	// DefaultJudgmentModel is the default model for judgment and judge-stage checks.
	DefaultJudgmentModel = "sonnet"
	// DefaultCrossFamilyModel is the default model floor sentinel for cross-family
	// server-side transcript judgment checks (WP-1936); on a routes-capable
	// gateway it maps to core.reviewFloorBar (WP-2977).
	DefaultCrossFamilyModel = "deepseek-v4.1-flash"

	// DefaultLoopMaxRounds matches core's reviewRoundsCap (high emergency failsafe, WP-2392).
	DefaultLoopMaxRounds = 25
	// MaxLoopRounds is the highest loop.max_rounds an override may set.
	MaxLoopRounds = 50
	// DefaultLoopYieldFloor matches core's againYieldFloor.
	DefaultLoopYieldFloor = 0.25
	// DefaultLoopNeedBase matches core's againNeedBase.
	DefaultLoopNeedBase = 1
	// DefaultLoopNeedGrowth matches core's againNeedGrowth.
	DefaultLoopNeedGrowth = 2

	// DefaultAggregatorMaxFindings caps panel-added findings before reaching the agent.
	DefaultAggregatorMaxFindings = 25

	// DefaultMultiModelMaxConcurrentGateway caps concurrent council gateway tasks
	// by default so single-model rounds keep reserve slots under
	// MaxMultiModelConcurrentGateway (matching core.GatewayTasksInFlight = 6).
	DefaultMultiModelMaxConcurrentGateway = 4
	// MaxMultiModelConcurrentGateway is the maximum configurable concurrent
	// gateway limit for council rounds (pinned to core.GatewayTasksInFlight in tests).
	MaxMultiModelConcurrentGateway = 6

	// DefaultEfficacyDays and MaxEfficacyDays bound the quality pipeline
	// efficacy lookback window across store, API, and CLI (WP-2104).
	DefaultEfficacyDays = 30
	MaxEfficacyDays     = 365
)

// DefaultCouncilFamilies is the default ordered set of model families for
// multi-model adversarial reviews (WP-2067): grok and gemini first (strongest
// cross-family reviewers for Claude-authored sessions), then claude, then
// mistral and deepseek.
var DefaultCouncilFamilies = []string{"grok", "gemini", "claude", "mistral", "deepseek"}

var knownModelFamilies = map[string]bool{
	"grok":     true,
	"claude":   true,
	"gemini":   true,
	"mistral":  true,
	"deepseek": true,
	"gpt":      true,
	"muse":     true,
	"qwen":     true,
}

// knownAuditCLIs lists the CLI prefixes accepted by parseAuditModel so
// family_targets validation rejects unknown CLIs at save time (Audit #2493.22).
var knownAuditCLIs = map[string]bool{
	"gateway":     true,
	"openllms":    true,
	"claude":      true,
	"codex":       true,
	"opencode":    true,
	"cursor":      true,
	"antigravity": true,
}

var knownTriggerStakes = map[string]bool{
	"high":     true,
	"elevated": true,
	"normal":   true,
	"unknown":  true,
	"all":      true,
}

// KnownModelFamilies returns the default council model families.
func KnownModelFamilies() []string {
	return slices.Clone(DefaultCouncilFamilies)
}

// AllKnownModelFamilies returns all recognized model family names (pinned in
// tests against core.gatewayFamilies to prevent drift, Audit #2493.37).
func AllKnownModelFamilies() []string {
	out := make([]string, 0, len(knownModelFamilies))
	for k := range knownModelFamilies {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ShouldRunMultiModel reports whether a review round at stakesTier and 1-based
// roundIdx should run the multi-model adversarial council (WP-2067).
func (m MultiModelConfig) ShouldRunMultiModel(stakesTier string, roundIdx int) bool {
	if !m.Enabled || len(m.Families) < 2 {
		return false
	}
	if m.FirstRoundOnly && roundIdx > 1 {
		return false
	}
	tier := strings.ToLower(strings.TrimSpace(stakesTier))
	if tier == "" {
		tier = "unknown"
	}
	for _, s := range m.TriggerStakes {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "all" || s == tier {
			return true
		}
	}
	return false
}

// modelSlugRE rejects whitespace, shell metacharacters, and leading hyphens
// so model strings can never be interpreted as CLI flags (audit M3).
var modelSlugRE = lazyre.New(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,79}$`)

// ValidModelSlug reports whether s is a safe, non-empty model identifier
// (starts with alphanumeric, at most 80 chars, no whitespace or shell
// metacharacters). Shared by override validation and the runner (WP-2104).
func ValidModelSlug(s string) bool {
	return modelSlugRE.MatchString(s)
}

var (
	codeAndTestsDiffs = []string{DiffCode, DiffTestsOnly, DiffMixed}
	codeOnlyDiffs     = []string{DiffCode, DiffMixed}
	nonDocsDiffs      = []string{DiffCode, DiffConfigOnly, DiffTestsOnly, DiffMixed}
)

// KnownChecks returns the catalog of live LLM quality checks enforced by the
// runtime. Every check listed here corresponds to a live check prompt and
// runtime handler in internal/core/review_helpers.go (WP-2068, WP-2077).
func KnownChecks() []CheckMeta {
	return []CheckMeta{
		// Baseline 10 checks (9 Haiku runner panel checks + 1 server-side cross-family
		// transcript_quality check required by WP-1936; expanded_checks=false keeps baseline cost)
		{ID: "goals", Label: "Goals & Intent", EveryRound: false, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			Description: "Checks the change against all active project goals to catch goal conflicts or departures."},
		{ID: "assumptions", Label: "Untested Assumptions", EveryRound: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			Description: "Finds untested assumptions about callers, callees, schemas, timing, thresholds, or external APIs."},
		{ID: "claims", Label: "Author Claims", EveryRound: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			Description: "Verifies claims in commit messages, ship summaries, PR descriptions, and comments against actual code."},
		{ID: "regressions", Label: "Regressions & Rewrites", EveryRound: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: nonDocsDiffs, Description: "Checks whether the change breaks callers, existing features, stored data, or rewrites prior fixes."},
		{ID: "complete", Label: "Completeness", EveryRound: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			Description: "Checks every requirement in the task text and prompts for dropped, half-done, or unfiled work."},
		{ID: "tests", Label: "Test Coverage (WP-2064)", EveryRound: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: codeAndTestsDiffs, Description: "Checks test levels, case coverage, stronger techniques, and 8 domain-specific test checklists."},
		{ID: "efficacy", Label: "Observability & Efficacy", EveryRound: false, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: codeOnlyDiffs, Description: "Checks whether behavioral changes record lightweight metrics, automatic measurement, and alarms."},
		{ID: "design", Label: "Design & Architecture", EveryRound: false, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: codeOnlyDiffs, Description: "Evaluates agent-made design decisions for maintainability, extensibility, ADRs, and domain boundaries."},
		{ID: "quality", Label: "Code Quality & Bugs", EveryRound: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: nonDocsDiffs, Description: "Checks for logic errors, off-by-ones, nil/empty cases, dropped errors, resource leaks, and repo rules."},
		{ID: "transcript_quality", Label: "Transcript Quality & TDD", EveryRound: false, Tier: TierJudgment, DefaultModel: DefaultCrossFamilyModel,
			DiffTypes: codeAndTestsDiffs, ServerSide: true, CrossFamily: true,
			Description: "Reads the session transcript on a separate model family (excluding the author's family) to flag missing TDD (red-before-green), deferred Sonnet-sized work, untested assumptions, reasoning gaps, and adopted poor architecture."},

		// Expanded 11 opt-in checks (active when expanded_checks=true via User Settings opt-in or project/repo override)
		{ID: "security", Label: "Security & Boundaries", EveryRound: true, Expanded: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: nonDocsDiffs, Description: "Expanded: auth, authorization, injection, secret handling, and trust-boundary checks across callers."},
		{ID: "concurrency", Label: "Concurrency & Lifecycle", EveryRound: true, Expanded: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: codeOnlyDiffs, Description: "Expanded: races, lock ordering, shared mutable state, cancellation, retries, and resource cleanup."},
		{ID: "error_handling", Label: "Failure Modes & Recovery", EveryRound: true, Expanded: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: codeOnlyDiffs, Description: "Expanded: bad input, timeouts, empty states, partial writes, transaction boundaries, and swallowed errors."},
		{ID: "unstated_expectations", Label: "Unstated Human Expectations", EveryRound: false, Expanded: true, Tier: TierJudgment, DefaultModel: DefaultJudgmentModel,
			HumanOnly: true, Description: "Expanded (human tasks): what the human author would expect or complain about on seeing the result."},
		{ID: "correct_by_construction", Label: "Correct by Construction", EveryRound: false, Expanded: true, Tier: TierTwoStage, DefaultModel: defaultHelperModel, DefaultJudgeModel: DefaultJudgmentModel,
			DiffTypes: codeOnlyDiffs, Description: "Expanded (two-stage): spots APIs/invariants that rely on caller discipline instead of being safe by construction."},
		{ID: "shortcuts", Label: "Shortcuts & Test Tampering", EveryRound: true, Expanded: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: codeAndTestsDiffs, Description: "Expanded: stubs, TODOs, hardcoded values, skipped/weakened tests, deleted assertions, or vacuous mocks."},
		{ID: "scope_creep", Label: "Scope Creep", EveryRound: true, Expanded: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			Description: "Expanded: drive-by refactors, unrequested config changes, or unrelated dependency bumps outside the task."},
		{ID: "duplication", Label: "Duplication & Convention Drift", EveryRound: false, Expanded: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			DiffTypes: codeOnlyDiffs, Description: "Expanded: reinvented helpers when one already exists, or drift from established repo conventions/AGENTS.md."},
		{ID: "blast_radius", Label: "Blast Radius & Reversibility", EveryRound: true, Expanded: true, Tier: TierTwoStage, DefaultModel: defaultHelperModel, DefaultJudgeModel: DefaultJudgmentModel,
			DiffTypes: nonDocsDiffs, Description: "Expanded (two-stage): checks all callers of changed signatures, schemas, migrations, and rollback safety."},
		{ID: "leftovers", Label: "Leftovers & Stale Docs", EveryRound: true, Expanded: true, Tier: TierMechanical, DefaultModel: defaultHelperModel,
			Description: "Expanded: debug logging, dead code, commented-out blocks, and docs/comments that no longer match code."},
		{ID: "improve", Label: "Propose & Judge Improvements", EveryRound: false, Expanded: true, Tier: TierProposeJudge, DefaultModel: defaultHelperModel, DefaultJudgeModel: DefaultJudgmentModel,
			DiffTypes: codeOnlyDiffs, Description: "Expanded (propose→judge): proposes design/code improvements and filters them with a senior-reviewer merge bar."},
	}
}

// KnownDeterministicChecks returns the catalog of zero-token deterministic
// pre-ship gates enforced on every ship path (WP-2069).
func KnownDeterministicChecks() []DeterministicMeta {
	return []DeterministicMeta{
		{ID: "secrets", Label: "Secret Scanner", DefaultMode: ModeBlock,
			Description: "Scans all added diff lines (including tests & docs) for leaked API keys, tokens, private keys, and DB credentials."},
		{ID: "diff_hygiene", Label: "Diff Hygiene", DefaultMode: ModeWarn,
			Description: "Flags unjustified linter suppressions, skipped/disabled tests, deleted assertions, debug logs, and unlinked TODO stubs."},
		{ID: "ui_screenshots", Label: "UI Screenshots", DefaultMode: ModeWarn,
			Description: "Verifies that changes touching rendered UI files have a review/verification screenshot attached to the task."},
		{ID: "targeted_tests", Label: "Targeted Test Evidence", DefaultMode: ModeWarn,
			Description: "Verifies that passing tests (not empty or failed) were recorded on the shipped commit covering changed code packages."},
		{ID: "test_coverage_delta", Label: "Test Coverage Delta", DefaultMode: ModeWarn,
			Description: "Flags new production files or substantial code additions shipped without accompanying test file changes."},
		{ID: "tdd_transcript", Label: "Transcript TDD Check", DefaultMode: ModeWarn,
			Description: "Checks the shipping session's archived transcript for a failing test run (red phase) before tests passed when production code changed. Advisory: it warns, and never blocks a ship."},
	}
}

var knownCheckSet = func() map[string]CheckMeta {
	m := make(map[string]CheckMeta)
	for _, c := range KnownChecks() {
		m[c.ID] = c
	}
	return m
}()

var knownDeterministicSet = func() map[string]DeterministicMeta {
	m := make(map[string]DeterministicMeta)
	for _, d := range KnownDeterministicChecks() {
		m[d.ID] = d
	}
	return m
}()

// CheckMetaByID returns the catalog metadata for check ID, if known.
func CheckMetaByID(id string) (CheckMeta, bool) {
	m, ok := knownCheckSet[id]
	return m, ok
}

// AppliesToDiff reports whether a check applies to the given DiffType.
// Unknown/empty diff types always return true (safe fallback).
func (m CheckMeta) AppliesToDiff(diffType string) bool {
	if len(m.DiffTypes) == 0 || diffType == "" {
		return true
	}
	return slices.Contains(m.DiffTypes, diffType)
}

// SystemDefaults returns Waypoint's baseline quality pipeline configuration when
// neither the user nor the project/repo has customized anything.
func SystemDefaults() Config {
	checks := make(map[string]CheckConfig, len(knownCheckSet))
	for _, c := range KnownChecks() {
		checks[c.ID] = CheckConfig{
			Enabled:    true,
			Runs:       !c.Expanded,
			Model:      c.DefaultModel,
			JudgeModel: c.DefaultJudgeModel,
		}
	}
	det := make(map[string]DeterministicConfig, len(knownDeterministicSet))
	for _, d := range KnownDeterministicChecks() {
		det[d.ID] = DeterministicConfig{
			Mode: d.DefaultMode,
		}
	}
	return Config{
		ExpandedChecks: false,
		Checks:         checks,
		Deterministic:  det,
		Loop: LoopPolicy{
			MaxRounds:     DefaultLoopMaxRounds,
			YieldFloor:    DefaultLoopYieldFloor,
			NeedBase:      DefaultLoopNeedBase,
			NeedGrowth:    DefaultLoopNeedGrowth,
			DisableProbes: false,
		},
		Aggregator: AggregatorConfig{
			MaxFindings: DefaultAggregatorMaxFindings,
		},
		MultiModel: MultiModelConfig{
			Enabled:              false,
			Families:             slices.Clone(DefaultCouncilFamilies),
			TriggerStakes:        []string{"high", "elevated"},
			FirstRoundOnly:       true,
			MaxConcurrentGateway: DefaultMultiModelMaxConcurrentGateway,
			ReportOpenLLMs:       true,
		},
		PreTask: DefaultPreTaskBlocks(),
	}
}

// NormalizeRepo canonicalizes a repository slug ("Owner/Repo.git" -> "owner/repo")
// so case or suffix variations never create duplicate pipeline rows (audit H16).
func NormalizeRepo(repo string) string {
	r := strings.TrimSpace(repo)
	r = strings.Trim(r, "/")
	r = strings.TrimSuffix(r, ".git")
	r = strings.ToLower(r)
	return r
}

// ValidateOverride validates a sparse override before persisting it at project
// or repository scope.
func ValidateOverride(ov ConfigOverride) error {
	return validateOverrideScope(ov, true)
}

// ValidateUserOverride validates a sparse override persisted at user-default scope.
func ValidateUserOverride(ov ConfigOverride) error {
	if err := validateOverrideScope(ov, false); err != nil {
		return err
	}
	return validateUserOverride(ov)
}

func validateOverrideScope(ov ConfigOverride, allowCustomPreTask bool) error {
	if len(ov.Checks) > 64 {
		return kernel.Invalid("too many check overrides (%d; max 64)", len(ov.Checks))
	}
	for id, c := range ov.Checks {
		if _, ok := knownCheckSet[id]; !ok {
			return kernel.Invalid("unknown check %q", id)
		}
		if c.Model != nil {
			m := strings.TrimSpace(*c.Model)
			if m != "" && !ValidModelSlug(m) {
				return kernel.Invalid("invalid model %q for check %q: must start with alphanumeric and contain only letters, digits, '.', '_', ':', '/', '-'", m, id)
			}
		}
		if c.JudgeModel != nil {
			m := strings.TrimSpace(*c.JudgeModel)
			if m != "" && !ValidModelSlug(m) {
				return kernel.Invalid("invalid judge_model %q for check %q: must start with alphanumeric and contain only letters, digits, '.', '_', ':', '/', '-'", m, id)
			}
		}
	}
	if len(ov.Deterministic) > 32 {
		return kernel.Invalid("too many deterministic overrides (%d; max 32)", len(ov.Deterministic))
	}
	for id, d := range ov.Deterministic {
		if _, ok := knownDeterministicSet[id]; !ok {
			return kernel.Invalid("unknown deterministic check %q", id)
		}
		if d.Mode != nil {
			mode := strings.ToLower(strings.TrimSpace(*d.Mode))
			if mode != "" && mode != ModeOff && mode != ModeWarn && mode != ModeBlock {
				return kernel.Invalid("invalid mode %q for deterministic check %q: must be off, warn, or block", *d.Mode, id)
			}
		}
		if d.UIGlobs != nil {
			if id != "ui_screenshots" {
				return kernel.Invalid("ui_globs is only supported on ui_screenshots, not %q", id)
			}
			if len(*d.UIGlobs) > 32 {
				return kernel.Invalid("ui_globs may have at most 32 patterns")
			}
			for _, g := range *d.UIGlobs {
				if len(strings.TrimSpace(g)) > 200 {
					return kernel.Invalid("ui_globs pattern is too long (max 200 chars)")
				}
			}
		}
	}
	if ov.Loop != nil {
		if ov.Loop.MaxRounds != nil && (*ov.Loop.MaxRounds < 1 || *ov.Loop.MaxRounds > MaxLoopRounds) {
			return kernel.Invalid("loop.max_rounds must be between 1 and %d", MaxLoopRounds)
		}
		if ov.Loop.YieldFloor != nil {
			yf := *ov.Loop.YieldFloor
			if math.IsNaN(yf) || math.IsInf(yf, 0) || yf < 0 || yf > 1 {
				return kernel.Invalid("loop.yield_floor must be between 0 and 1")
			}
		}
		if ov.Loop.NeedBase != nil && (*ov.Loop.NeedBase < 1 || *ov.Loop.NeedBase > 10) {
			return kernel.Invalid("loop.need_base must be between 1 and 10")
		}
		if ov.Loop.NeedGrowth != nil && (*ov.Loop.NeedGrowth < 1 || *ov.Loop.NeedGrowth > 5) {
			return kernel.Invalid("loop.need_growth must be between 1 and 5")
		}
	}
	if ov.Aggregator != nil {
		if ov.Aggregator.MaxFindings != nil && (*ov.Aggregator.MaxFindings < 1 || *ov.Aggregator.MaxFindings > 100) {
			return kernel.Invalid("aggregator.max_findings must be between 1 and 100")
		}
	}
	if ov.MultiModel != nil {
		if ov.MultiModel.Families != nil {
			if len(*ov.MultiModel.Families) > 10 {
				return kernel.Invalid("multi_model.families may have at most 10 entries")
			}
			for _, raw := range *ov.MultiModel.Families {
				fam := strings.ToLower(strings.TrimSpace(raw))
				if !knownModelFamilies[fam] {
					return kernel.Invalid("unknown model family %q in multi_model.families", raw)
				}
			}
		}
		if len(ov.MultiModel.FamilyTargets) > 16 {
			return kernel.Invalid("too many multi_model.family_targets entries (max 16)")
		}
		for rawFam, rawTarget := range ov.MultiModel.FamilyTargets {
			fam := strings.ToLower(strings.TrimSpace(rawFam))
			if !knownModelFamilies[fam] {
				return kernel.Invalid("unknown model family %q in multi_model.family_targets", rawFam)
			}
			if rawTarget != nil {
				t := strings.TrimSpace(*rawTarget)
				if t != "" {
					cli, mod, ok := strings.Cut(t, "/")
					if !ok || cli == "" || mod == "" || !ValidModelSlug(cli) || !ValidModelSlug(mod) {
						return kernel.Invalid("invalid target %q for family %q: expected cli/model", t, rawFam)
					}
					if !knownAuditCLIs[strings.ToLower(cli)] {
						return kernel.Invalid("unknown CLI %q in target %q for family %q: must be gateway, openllms, claude, codex, opencode, cursor, or antigravity", cli, t, rawFam)
					}
					if strings.EqualFold(cli, "opencode") && opencode.DirectZen(mod) {
						return kernel.Invalid("direct OpenCode Zen target %q for family %q isn't allowed; use gateway/audit or opencode/openllms/<model> instead", t, rawFam)
					}
				}
			}
		}
		if ov.MultiModel.TriggerStakes != nil {
			if len(*ov.MultiModel.TriggerStakes) > 8 {
				return kernel.Invalid("too many multi_model.trigger_stakes entries (max 8)")
			}
			for _, raw := range *ov.MultiModel.TriggerStakes {
				s := strings.ToLower(strings.TrimSpace(raw))
				if !knownTriggerStakes[s] {
					return kernel.Invalid("unknown stakes tier %q in multi_model.trigger_stakes", raw)
				}
			}
		}
		if ov.MultiModel.MaxConcurrentGateway != nil && (*ov.MultiModel.MaxConcurrentGateway < 1 || *ov.MultiModel.MaxConcurrentGateway > MaxMultiModelConcurrentGateway) {
			return kernel.Invalid("multi_model.max_concurrent_gateway must be between 1 and %d", MaxMultiModelConcurrentGateway)
		}
	}
	return ValidatePreTaskOverrides(ov, allowCustomPreTask)
}

// CleanOverride trims strings and drops completely empty override entries so
// stored JSON stays minimal and clean.
func CleanOverride(ov ConfigOverride) ConfigOverride {
	out := ConfigOverride{
		ExpandedChecks: ov.ExpandedChecks,
	}
	if len(ov.Checks) > 0 {
		cleaned := make(map[string]CheckOverride)
		for id, c := range ov.Checks {
			var entry CheckOverride
			if c.Enabled != nil {
				v := *c.Enabled
				entry.Enabled = &v
			}
			if c.Model != nil {
				m := strings.TrimSpace(*c.Model)
				if m != "" {
					entry.Model = &m
				}
			}
			if c.JudgeModel != nil {
				m := strings.TrimSpace(*c.JudgeModel)
				if m != "" {
					entry.JudgeModel = &m
				}
			}
			if entry.Enabled != nil || entry.Model != nil || entry.JudgeModel != nil {
				cleaned[id] = entry
			}
		}
		if len(cleaned) > 0 {
			out.Checks = cleaned
		}
	}
	if len(ov.Deterministic) > 0 {
		cleaned := make(map[string]DeterministicOverride)
		for id, d := range ov.Deterministic {
			var entry DeterministicOverride
			if d.Mode != nil {
				m := strings.ToLower(strings.TrimSpace(*d.Mode))
				if m != "" {
					entry.Mode = &m
				}
			}
			if d.UIGlobs != nil {
				globs := make([]string, 0, len(*d.UIGlobs))
				for _, g := range *d.UIGlobs {
					g = strings.TrimSpace(g)
					if g != "" && !slices.Contains(globs, g) {
						globs = append(globs, g)
					}
				}
				entry.UIGlobs = &globs
			}
			if entry.Mode != nil || entry.UIGlobs != nil {
				cleaned[id] = entry
			}
		}
		if len(cleaned) > 0 {
			out.Deterministic = cleaned
		}
	}
	if !ov.Loop.IsEmpty() {
		lp := *ov.Loop
		out.Loop = &lp
	}
	if !ov.Aggregator.IsEmpty() {
		ag := *ov.Aggregator
		out.Aggregator = &ag
	}
	if !ov.MultiModel.IsEmpty() {
		var mm MultiModelOverride
		if ov.MultiModel.Enabled != nil {
			v := *ov.MultiModel.Enabled
			mm.Enabled = &v
		}
		if ov.MultiModel.Families != nil {
			fams := make([]string, 0, len(*ov.MultiModel.Families))
			for _, raw := range *ov.MultiModel.Families {
				f := strings.ToLower(strings.TrimSpace(raw))
				if f != "" && !slices.Contains(fams, f) {
					fams = append(fams, f)
				}
			}
			mm.Families = &fams
		}
		if len(ov.MultiModel.FamilyTargets) > 0 {
			targets := make(map[string]*string)
			for rawFam, rawTarget := range ov.MultiModel.FamilyTargets {
				if rawTarget == nil {
					continue
				}
				f := strings.ToLower(strings.TrimSpace(rawFam))
				t := strings.TrimSpace(*rawTarget)
				if f != "" {
					targets[f] = &t
				}
			}
			if len(targets) > 0 {
				mm.FamilyTargets = targets
			}
		}
		if ov.MultiModel.TriggerStakes != nil {
			stakes := make([]string, 0, len(*ov.MultiModel.TriggerStakes))
			for _, raw := range *ov.MultiModel.TriggerStakes {
				s := strings.ToLower(strings.TrimSpace(raw))
				if s != "" && !slices.Contains(stakes, s) {
					stakes = append(stakes, s)
				}
			}
			mm.TriggerStakes = &stakes
		}
		if ov.MultiModel.FirstRoundOnly != nil {
			v := *ov.MultiModel.FirstRoundOnly
			mm.FirstRoundOnly = &v
		}
		if ov.MultiModel.MaxConcurrentGateway != nil {
			v := *ov.MultiModel.MaxConcurrentGateway
			mm.MaxConcurrentGateway = &v
		}
		if ov.MultiModel.ReportOpenLLMs != nil {
			v := *ov.MultiModel.ReportOpenLLMs
			mm.ReportOpenLLMs = &v
		}
		if !mm.IsEmpty() {
			out.MultiModel = &mm
		}
	}
	out.PreTask, out.CustomPreTask = cleanPreTaskOverrides(ov)
	return out
}

// modeStrength orders the gate modes from the weakest.
var modeStrength = map[string]int{ModeOff: 0, ModeWarn: 1, ModeBlock: 2}

// tightenOnly is what of a user's account defaults applies over base: a
// shipper's own settings apply in projects other people own, so they may make
// a deterministic gate stricter but never weaker, set no UI globs (which
// replace the built-in ones) and not touch the review loop. Those are the
// project's and repository's to set (audit 2467.5).
func tightenOnly(ov ConfigOverride, base Config) ConfigOverride {
	det := make(map[string]DeterministicOverride, len(ov.Deterministic))
	for id, d := range ov.Deterministic {
		if d.Mode == nil {
			continue
		}
		m := strings.ToLower(strings.TrimSpace(*d.Mode))
		if n, ok := modeStrength[m]; ok && n >= modeStrength[base.Deterministic[id].Mode] {
			det[id] = DeterministicOverride{Mode: &m}
		}
	}
	ov.Deterministic = det
	ov.Loop = nil
	// Account defaults may only opt in to multi-model councils (tightening over
	// SystemDefaults().MultiModel.Enabled == false), never override families,
	// trigger stakes, targets, or OpenLLMs reporting in another owner's project.
	if ov.MultiModel != nil {
		if ov.MultiModel.Enabled != nil && *ov.MultiModel.Enabled {
			t := true
			ov.MultiModel = &MultiModelOverride{Enabled: &t}
		} else {
			ov.MultiModel = nil
		}
	}
	// Account defaults may only tighten built-in pre-task steps (enabling an
	// opt-in step, upgrading advisory -> blocking, or shortening stale_hours),
	// never disable default-on steps or add custom shell commands in another
	// owner's project (WP-2075 + audit 2467.5).
	ov.CustomPreTask = nil
	if len(ov.PreTask) > 0 {
		pre := make(map[string]PreTaskBlockOverride, len(ov.PreTask))
		for id, p := range ov.PreTask {
			def, ok := knownPreTaskSet[id]
			if !ok {
				continue
			}
			var entry PreTaskBlockOverride
			if p.Enabled != nil && *p.Enabled {
				v := true
				entry.Enabled = &v
			}
			if p.Blocking != nil && *p.Blocking {
				v := true
				entry.Blocking = &v
			}
			if p.StaleHours != nil && def.DefaultStaleHours > 0 && *p.StaleHours > 0 && *p.StaleHours <= def.DefaultStaleHours {
				v := *p.StaleHours
				entry.StaleHours = &v
			}
			if entry.Enabled != nil || entry.Blocking != nil || entry.StaleHours != nil {
				pre[id] = entry
			}
		}
		if len(pre) > 0 {
			ov.PreTask = pre
		} else {
			ov.PreTask = nil
		}
	}
	return ov
}

// validateUserOverride refuses account defaults Merge would not apply, so
// none is saved to no effect.
func validateUserOverride(ov ConfigOverride) error {
	if !ov.Loop.IsEmpty() {
		return kernel.Invalid("account defaults can't set the review loop: set it on a project or repository")
	}
	if mm := ov.MultiModel; mm != nil {
		if mm.Families != nil || mm.TriggerStakes != nil || mm.FirstRoundOnly != nil ||
			mm.MaxConcurrentGateway != nil || mm.ReportOpenLLMs != nil || len(mm.FamilyTargets) > 0 {
			return kernel.Invalid("account defaults can only toggle multi_model.enabled: configure families, stakes, targets, and reporting on a project or repository")
		}
	}
	base := SystemDefaults()
	for id, d := range ov.Deterministic {
		if d.UIGlobs != nil {
			return kernel.Invalid("account defaults can't set ui_globs: set them on a project or repository")
		}
		if d.Mode == nil {
			continue
		}
		if m := strings.ToLower(strings.TrimSpace(*d.Mode)); m != "" && modeStrength[m] < modeStrength[base.Deterministic[id].Mode] {
			return kernel.Invalid("account defaults can only make %s stricter than %s: weaken it on a project or repository", id, base.Deterministic[id].Mode)
		}
	}
	for id, p := range ov.PreTask {
		def, ok := knownPreTaskSet[id]
		if !ok {
			continue
		}
		if p.Enabled != nil && !*p.Enabled {
			return kernel.Invalid("account defaults can only enable pre-task steps: disable %s on a project or repository", id)
		}
		if p.Blocking != nil && !*p.Blocking {
			return kernel.Invalid("account defaults can only make pre-task steps blocking: weaken %s on a project or repository", id)
		}
		if p.StaleHours != nil && def.DefaultStaleHours > 0 && *p.StaleHours > def.DefaultStaleHours {
			return kernel.Invalid("account defaults can only make %s stale_hours stricter than %dh: loosen it on a project or repository", id, def.DefaultStaleHours)
		}
		if p.TimeoutSec != nil {
			return kernel.Invalid("account defaults can't set pre-task timeout_sec: set it on a project or repository")
		}
	}
	return nil
}

// Merge computes the effective Config and its LayerProvenance from
// SystemDefaults -> UserDefaults -> ProjectOverride -> RepoOverride.
//
// Because every override field is a pointer, nil inherits cleanly while an
// explicit false (e.g. opting a single repo out of expanded checks) wins.
func Merge(user UserDefaults, projectOv, repoOv ConfigOverride) (Config, LayerProvenance) {
	eff := SystemDefaults()
	prov := LayerProvenance{
		ExpandedChecks: SourceSystem,
		Checks:         make(map[string]string, len(eff.Checks)),
		Deterministic:  make(map[string]string, len(eff.Deterministic)),
		Loop:           SourceSystem,
		Aggregator:     SourceSystem,
		MultiModel:     SourceSystem,
	}
	for id := range eff.Checks {
		prov.Checks[id] = SourceSystem
	}
	for id := range eff.Deterministic {
		prov.Deterministic[id] = SourceSystem
	}

	apply := func(source string, ov ConfigOverride) {
		if ov.ExpandedChecks != nil {
			eff.ExpandedChecks = *ov.ExpandedChecks
			prov.ExpandedChecks = source
		}
		for id, c := range ov.Checks {
			cur, ok := eff.Checks[id]
			if !ok {
				continue
			}
			changed := false
			if c.Enabled != nil {
				cur.Enabled = *c.Enabled
				changed = true
			}
			if c.Model != nil && strings.TrimSpace(*c.Model) != "" {
				cur.Model = strings.TrimSpace(*c.Model)
				changed = true
			}
			if c.JudgeModel != nil && strings.TrimSpace(*c.JudgeModel) != "" {
				cur.JudgeModel = strings.TrimSpace(*c.JudgeModel)
				changed = true
			}
			if changed {
				eff.Checks[id] = cur
				prov.Checks[id] = source
			}
		}
		for id, d := range ov.Deterministic {
			cur, ok := eff.Deterministic[id]
			if !ok {
				continue
			}
			changed := false
			if d.Mode != nil {
				m := strings.ToLower(strings.TrimSpace(*d.Mode))
				if m == ModeOff || m == ModeWarn || m == ModeBlock {
					cur.Mode = m
					changed = true
				}
			}
			if d.UIGlobs != nil {
				cur.UIGlobs = slices.Clone(*d.UIGlobs)
				changed = true
			}
			if changed {
				eff.Deterministic[id] = cur
				prov.Deterministic[id] = source
			}
		}
		if !ov.Loop.IsEmpty() {
			if ov.Loop.MaxRounds != nil {
				eff.Loop.MaxRounds = *ov.Loop.MaxRounds
			}
			if ov.Loop.YieldFloor != nil {
				eff.Loop.YieldFloor = *ov.Loop.YieldFloor
			}
			if ov.Loop.NeedBase != nil {
				eff.Loop.NeedBase = *ov.Loop.NeedBase
			}
			if ov.Loop.NeedGrowth != nil {
				eff.Loop.NeedGrowth = *ov.Loop.NeedGrowth
			}
			if ov.Loop.DisableProbes != nil {
				eff.Loop.DisableProbes = *ov.Loop.DisableProbes
			}
			prov.Loop = source
		}
		if !ov.Aggregator.IsEmpty() {
			if ov.Aggregator.MaxFindings != nil {
				eff.Aggregator.MaxFindings = *ov.Aggregator.MaxFindings
			}
			prov.Aggregator = source
		}
		if !ov.MultiModel.IsEmpty() {
			if ov.MultiModel.Enabled != nil {
				eff.MultiModel.Enabled = *ov.MultiModel.Enabled
			}
			if ov.MultiModel.Families != nil {
				eff.MultiModel.Families = slices.Clone(*ov.MultiModel.Families)
			}
			if len(ov.MultiModel.FamilyTargets) > 0 {
				for fam, target := range ov.MultiModel.FamilyTargets {
					if target == nil {
						continue
					}
					f := strings.ToLower(strings.TrimSpace(fam))
					t := strings.TrimSpace(*target)
					if t == "" {
						delete(eff.MultiModel.FamilyTargets, f)
					} else {
						if eff.MultiModel.FamilyTargets == nil {
							eff.MultiModel.FamilyTargets = make(map[string]string)
						}
						eff.MultiModel.FamilyTargets[f] = t
					}
				}
			}
			if ov.MultiModel.TriggerStakes != nil {
				eff.MultiModel.TriggerStakes = slices.Clone(*ov.MultiModel.TriggerStakes)
			}
			if ov.MultiModel.FirstRoundOnly != nil {
				eff.MultiModel.FirstRoundOnly = *ov.MultiModel.FirstRoundOnly
			}
			if ov.MultiModel.MaxConcurrentGateway != nil {
				eff.MultiModel.MaxConcurrentGateway = *ov.MultiModel.MaxConcurrentGateway
			}
			if ov.MultiModel.ReportOpenLLMs != nil {
				eff.MultiModel.ReportOpenLLMs = *ov.MultiModel.ReportOpenLLMs
			}
			prov.MultiModel = source
		}
	}

	// User layer: account-level expanded_checks column is the single source of
	// truth for user ExpandedChecks; overrides_json carries sparse check tweaks.
	var userPreOv ConfigOverride
	if user.UserID > 0 {
		uOv := user.Overrides
		uOv.ExpandedChecks = nil
		if user.ExpandedChecks {
			t := true
			uOv.ExpandedChecks = &t
		}
		uTight := tightenOnly(uOv, eff)
		apply(SourceUser, uTight)
		userPreOv = uTight
	}
	apply(SourceProject, projectOv)
	apply(SourceRepo, repoOv)

	eff.PreTask, prov.PreTask = mergePreTask(userPreOv, projectOv, repoOv)

	for id, chk := range eff.Checks {
		chk.Runs = eff.Runs(id)
		eff.Checks[id] = chk
	}

	return eff, prov
}

// Runs reports whether check id runs under c: it is enabled and, if it is an
// expanded check, expanded checks are on. An enabled expanded check doesn't
// run while they are off (core's roundHelpers), so a listing of what runs
// must not call it on (2463.2).
func (c Config) Runs(id string) bool {
	chk, ok := c.Checks[id]
	return ok && chk.Enabled && (c.ExpandedChecks || !knownCheckSet[id].Expanded)
}

// GatedOff reports whether check id is enabled but doesn't run because it is
// an expanded check and expanded checks are off.
func (c Config) GatedOff(id string) bool {
	return c.Checks[id].Enabled && !c.Runs(id)
}

// FormatSummary returns a compact human-readable summary of a resolved config:
// checks counts the ones that run.
func (c Config) FormatSummary() string {
	enabled := 0
	for id := range c.Checks {
		if c.Runs(id) {
			enabled++
		}
	}
	detOn := 0
	for _, d := range c.Deterministic {
		if d.Mode != ModeOff {
			detOn++
		}
	}
	exp := "off"
	if c.ExpandedChecks {
		exp = "on"
	}
	mm := "off"
	if c.MultiModel.Enabled {
		mm = fmt.Sprintf("on(%d families)", len(c.MultiModel.Families))
	}
	return fmt.Sprintf("expanded=%s multi_model=%s checks=%d/%d deterministic=%d/%d max_rounds=%d max_findings=%d",
		exp, mm, enabled, len(c.Checks), detOn, len(c.Deterministic), c.Loop.MaxRounds, c.Aggregator.MaxFindings)
}
