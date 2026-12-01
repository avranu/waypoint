package pipeline

import (
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// defaultHelperModel matches core's helperModel.
const defaultHelperModel = "haiku"

// modelSlugRE rejects whitespace, shell metacharacters, and leading hyphens
// so model strings can never be interpreted as CLI flags (audit M3).
var modelSlugRE = lazyre.New(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,79}$`)

// KnownChecks returns the catalog of live quality checks enforced by the runtime.
// Every check listed here corresponds to a live check in internal/core/review_helpers.go.
func KnownChecks() []CheckMeta {
	return []CheckMeta{
		{ID: "goals", Label: "Goals & Intent", EveryRound: false, DefaultModel: defaultHelperModel, Description: "Checks the change against the task's stated goals and requirements."},
		{ID: "assumptions", Label: "Codebase Assumptions", EveryRound: true, DefaultModel: defaultHelperModel, Description: "Verifies assumptions the change makes about callers, callees, schemas, and invariants."},
		{ID: "claims", Label: "Author Claims", EveryRound: true, DefaultModel: defaultHelperModel, Description: "Verifies claims in commit messages, summaries, and comments against the actual code."},
		{ID: "regressions", Label: "Regressions & Rewrites", EveryRound: true, DefaultModel: defaultHelperModel, Description: "Checks whether the change breaks callers, existing features, stored data, or rewrites prior fixes."},
		{ID: "complete", Label: "Completeness", EveryRound: true, DefaultModel: defaultHelperModel, Description: "Checks for dropped requirements, stubs, skipped cases, or deferred steps."},
		{ID: "tests", Label: "Test Coverage", EveryRound: true, DefaultModel: defaultHelperModel, Description: "Checks whether new and changed behavior is actually exercised by meaningful tests."},
		{ID: "efficacy", Label: "Efficacy & Real Impact", EveryRound: false, DefaultModel: defaultHelperModel, Description: "Checks whether the change genuinely solves the underlying problem rather than symptoms."},
		{ID: "design", Label: "Design & Architecture", EveryRound: false, DefaultModel: defaultHelperModel, Description: "Checks alignment with repository architecture, ADRs, and domain boundaries."},
		{ID: "quality", Label: "Code Quality & Bugs", EveryRound: true, DefaultModel: defaultHelperModel, Description: "Checks for logic errors, off-by-ones, nil/empty cases, dropped errors, races, and repo rules."},
		{ID: "security", Label: "Security & Boundaries", EveryRound: true, Expanded: true, DefaultModel: defaultHelperModel, Description: "Expanded check: auth, permissions, injection, secret handling, and boundary checks across callers."},
		{ID: "concurrency", Label: "Concurrency & Lifecycle", EveryRound: true, Expanded: true, DefaultModel: defaultHelperModel, Description: "Expanded check: races, lock ordering, shared mutable state, cancellation, retries, and cleanup."},
		{ID: "error_handling", Label: "Error Handling & Recovery", EveryRound: true, Expanded: true, DefaultModel: defaultHelperModel, Description: "Expanded check: swallowed errors, partial writes, transaction boundaries, and surfaced failure states."},
	}
}

var knownCheckSet = func() map[string]CheckMeta {
	m := make(map[string]CheckMeta)
	for _, c := range KnownChecks() {
		m[c.ID] = c
	}
	return m
}()

// SystemDefaults returns Waypoint's baseline quality pipeline configuration when
// neither the user nor the project/repo has customized anything.
func SystemDefaults() Config {
	checks := make(map[string]CheckConfig, len(knownCheckSet))
	for _, c := range KnownChecks() {
		checks[c.ID] = CheckConfig{
			Enabled: true,
			Runs:    !c.Expanded,
			Model:   c.DefaultModel,
		}
	}
	return Config{
		ExpandedChecks: false,
		Checks:         checks,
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

// ValidateOverride validates a sparse override before persisting it.
func ValidateOverride(ov ConfigOverride) error {
	if len(ov.Checks) > 64 {
		return kernel.Invalid("too many check overrides (%d; max 64)", len(ov.Checks))
	}
	for id, c := range ov.Checks {
		if _, ok := knownCheckSet[id]; !ok {
			return kernel.Invalid("unknown check %q", id)
		}
		if c.Model != nil {
			m := strings.TrimSpace(*c.Model)
			if m != "" && !modelSlugRE.MatchString(m) {
				return kernel.Invalid("invalid model %q for check %q: must start with alphanumeric and contain only letters, digits, '.', '_', ':', '/', '-'", m, id)
			}
		}
	}
	return nil
}

// CleanOverride trims model strings and drops completely empty check entries so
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
			if entry.Enabled != nil || entry.Model != nil {
				cleaned[id] = entry
			}
		}
		if len(cleaned) > 0 {
			out.Checks = cleaned
		}
	}
	return out
}

// Merge computes the effective Config and its LayerProvenance from
// SystemDefaults -> UserDefaults -> ProjectOverride -> RepoOverride.
// Provenance is per check, not per field: a check's source is the most
// specific layer that set any of its fields (enabled or model), which is what
// the settings page's per-check Source column shows.
//
// Because every override field is a pointer, nil inherits cleanly while an
// explicit false (e.g. opting a single repo out of expanded checks) wins.
func Merge(user UserDefaults, projectOv, repoOv ConfigOverride) (Config, LayerProvenance) {
	eff := SystemDefaults()
	prov := LayerProvenance{
		ExpandedChecks: SourceSystem,
		Checks:         make(map[string]string, len(eff.Checks)),
	}
	for id := range eff.Checks {
		prov.Checks[id] = SourceSystem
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
			if changed {
				eff.Checks[id] = cur
				prov.Checks[id] = source
			}
		}
	}

	// User layer: account-level expanded_checks column is the single source of
	// truth for user ExpandedChecks; overrides_json carries sparse check tweaks.
	if user.UserID > 0 {
		uOv := user.Overrides
		uOv.ExpandedChecks = nil
		if user.ExpandedChecks {
			t := true
			uOv.ExpandedChecks = &t
		}
		apply(SourceUser, uOv)
	}
	apply(SourceProject, projectOv)
	apply(SourceRepo, repoOv)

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
	exp := "off"
	if c.ExpandedChecks {
		exp = "on"
	}
	return fmt.Sprintf("expanded=%s checks=%d/%d", exp, enabled, len(c.Checks))
}
