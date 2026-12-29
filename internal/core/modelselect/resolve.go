package modelselect

import (
	"cmp"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// Candidate is one model the caller may launch.
type Candidate struct {
	CLI                string `json:"cli"`
	ProviderInstanceID string `json:"provider_instance_id,omitempty"`
	Model              string `json:"model"`
	Effort             string `json:"effort,omitempty"`
	Pool               string `json:"pool"`
	Family             string `json:"family"`
	GatewayWeakest     string `json:"gateway_weakest,omitempty"`
	GatewayPaid        string `json:"gateway_paid,omitempty"`
}

// ResolveInput is everything Resolve decides from.
type ResolveInput struct {
	Role string
	// Surface is "cli" (the default) or "t3".
	Surface string
	// ParentModel's family is softly deprioritized for a cross-family opinion,
	// falling back to it when no other eligible family is available.
	ParentModel string
	// ExcludeFamily softly deprioritizes one or more comma-separated families,
	// overriding ParentModel's family, while still falling back when no other
	// eligible family is available.
	ExcludeFamily string
	// PrimaryPool is preferred for reasoning while it isn't held; "" means the
	// pool of the policy's first reasoning candidate.
	PrimaryPool string
	// Confined keeps only CLIs that can be confined.
	Confined bool
	// Count caps the returned candidates (0 returns all eligible; max MaxResolveCount).
	Count int
	// DistinctFamilies keeps at most one candidate per distinct model family
	// in ranked order, never padding with duplicate families.
	DistinctFamilies bool
	Pools            []PoolState
	// Policy of nil is DefaultPolicy.
	Policy  *Policy
	Catalog ModelCatalog
}

// The reason codes, for logs and telemetry only.
const (
	reasonResolved           = "resolved"
	reasonPrimaryPreferred   = "primary_preferred"
	reasonShiftedOnHold      = "shifted_on_hold"
	reasonSameFamilyFallback = "same_family_fallback"
	reasonAllPoolsHeld       = "all_pools_held"
	reasonNoCandidates       = "no_matching_candidates"
)

// ResolveResult is the candidates, best first. It carries no quota figures, and
// must not: agents see it.
type ResolveResult struct {
	Role       string      `json:"role"`
	Surface    string      `json:"surface"`
	Candidates []Candidate `json:"candidates"`
	ReasonCode string      `json:"reason_code"`
}

// The ranking tiers, best first.
const (
	tierPrimary = iota
	tierUnmeteredPreferred
	tierHasRoom
	tierUnmeteredFallback
	tierUnknown
	tierOverPace
)

type ranked struct {
	Candidate
	// sameFamily is true when the candidate belongs to a softly avoided family;
	// cross-family candidates always rank ahead of same-family fallbacks.
	sameFamily bool
	tier       int
	// order sorts within a tier, lowest first.
	order float64
}

// Resolve returns the candidates for a role that may be used now, best first:
// cross-family candidates ahead of softly avoided families (falling back to
// same-family rather than returning empty when no other family is eligible);
// within each group, for reasoning the primary pool, then pools with room,
// most first, then pools whose meter is unknown, least busy first, then pools
// over pace, least over first. Ties keep the policy's order. Held pools are
// left out. A bad role or surface is a kernel.InvalidError.
func Resolve(in ResolveInput) (ResolveResult, error) {
	surface := cmp.Or(in.Surface, SurfaceCLI)
	if surface != SurfaceCLI && surface != SurfaceT3 {
		return ResolveResult{}, kernel.Invalid("unknown surface %q: use cli or t3", in.Surface)
	}
	if in.Count < 0 || in.Count > MaxResolveCount {
		return ResolveResult{}, kernel.Invalid("count must be between 0 and %d", MaxResolveCount)
	}
	var policy Policy
	if in.Policy != nil {
		policy = *in.Policy
	}
	policy = NormalizePolicy(policy)
	roleCfg, ok := policy.Roles[in.Role]
	if !ok || !IsValidRoleSlug(in.Role) {
		return ResolveResult{}, kernel.Invalid("unknown role %q: configured roles are %s", in.Role, strings.Join(sortedRoleNames(policy.Roles), ", "))
	}

	avoidFamilies := parseFamilies(in.ExcludeFamily)
	if len(avoidFamilies) == 0 && in.ParentModel != "" {
		if fam := FamilyOf(in.ParentModel); fam != "" {
			avoidFamilies = []string{fam}
		}
	}
	pools := poolStates(in.Pools)

	var entries []ModelEntry
	for _, e := range roleEntries(policy, in.Catalog, in.Role, surface) {
		if out, _ := IsExcluded(policy, e); !out {
			entries = append(entries, e)
		}
	}
	primary := ""
	if in.Role == RoleReasoning {
		primary = normalize(in.PrimaryPool)
		if primary == "" && len(entries) > 0 {
			primary = normalize(entries[0].Pool)
		}
	}

	var eligible []ranked
	matched, primaryHeld := 0, false
	for _, e := range entries {
		if in.Confined && !e.Confinable {
			continue
		}
		matched++
		pool := normalize(e.Pool)
		unmetered := IsUnmeteredPool(pool)
		state, known := pools[pool]
		if !known {
			// Unmetered pools have no quota meter; a named metered pool with no
			// reading is unknown.
			state = PoolState{Unknown: !unmetered}
		} else if unmetered {
			state.Unknown = false
		}
		isPrimary := primary != "" && pool == primary
		if state.Held {
			primaryHeld = primaryHeld || isPrimary
			continue
		}
		r := ranked{
			Candidate: Candidate{
				CLI: e.CLI, ProviderInstanceID: e.ProviderInstanceID, Model: e.Model,
				Effort: e.Effort, Pool: e.Pool, Family: e.Family,
				GatewayWeakest: e.GatewayWeakest, GatewayPaid: e.GatewayPaid,
			},
			sameFamily: len(avoidFamilies) > 0 && slices.Contains(avoidFamilies, e.Family),
		}
		room := state.Headroom - policy.InFlightPenalty*float64(state.InFlight)
		switch {
		case isPrimary:
			r.tier = tierPrimary
		case unmetered:
			if roleCfg.PreferUnmetered {
				r.tier, r.order = tierUnmeteredPreferred, float64(state.InFlight)
			} else {
				r.tier, r.order = tierUnmeteredFallback, float64(state.InFlight)
			}
		case state.Unknown:
			r.tier, r.order = tierUnknown, float64(state.InFlight)
		case room >= 0:
			r.tier, r.order = tierHasRoom, -room
		default:
			r.tier, r.order = tierOverPace, -room
		}
		eligible = append(eligible, r)
	}
	slices.SortStableFunc(eligible, func(a, b ranked) int {
		if a.sameFamily != b.sameFamily {
			if a.sameFamily {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(a.tier, b.tier), cmp.Compare(a.order, b.order))
	})

	selected := eligible
	if in.DistinctFamilies {
		seen := make(map[string]bool, len(eligible))
		distinct := make([]ranked, 0, len(eligible))
		for _, r := range eligible {
			famKey := cmp.Or(normalize(r.Family), normalize(r.CLI)+"/"+normalize(r.Model))
			if seen[famKey] {
				continue
			}
			seen[famKey] = true
			distinct = append(distinct, r)
		}
		selected = distinct
	}
	if in.Count > 0 && len(selected) > in.Count {
		selected = selected[:in.Count]
	}

	res := ResolveResult{Role: in.Role, Surface: surface, Candidates: make([]Candidate, 0, len(selected))}
	for _, r := range selected {
		res.Candidates = append(res.Candidates, r.Candidate)
	}
	switch {
	case matched == 0:
		res.ReasonCode = reasonNoCandidates
	case len(selected) == 0:
		res.ReasonCode = reasonAllPoolsHeld
	case selected[0].sameFamily:
		res.ReasonCode = reasonSameFamilyFallback
	case selected[0].tier == tierPrimary:
		res.ReasonCode = reasonPrimaryPreferred
	case primaryHeld:
		res.ReasonCode = reasonShiftedOnHold
	default:
		res.ReasonCode = reasonResolved
	}
	return res, nil
}

func sortedRoleNames(roleMap map[string]RoleConfig) []string {
	out := make([]string, 0, len(roleMap))
	for _, r := range roles {
		if _, ok := roleMap[r]; ok {
			out = append(out, r)
		}
	}
	var custom []string
	for r := range roleMap {
		if !slices.Contains(roles, r) {
			custom = append(custom, r)
		}
	}
	slices.Sort(custom)
	return append(out, custom...)
}

func parseFamilies(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if f := normalize(part); f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// poolStates indexes the states by pool. A hold stands whatever else is said
// about the same pool.
func poolStates(states []PoolState) map[string]PoolState {
	out := make(map[string]PoolState, len(states))
	for _, s := range states {
		key := normalize(s.Pool)
		if !out[key].Held {
			out[key] = s
		}
	}
	return out
}

// roleEntries are the role's models on a surface: the policy's candidates,
// filled in from the catalog, then those the catalog alone gives the role.
func roleEntries(policy Policy, catalog ModelCatalog, role, surface string) []ModelEntry {
	var discovered []ModelEntry
	if catalog != nil {
		discovered = catalog.Models()
	}
	onSurface := func(surfaces []string) bool {
		return len(surfaces) == 0 || slices.Contains(surfaces, surface)
	}
	key := func(cli, provider, model string) string {
		return normalize(cli) + "\x00" + normalize(provider) + "\x00" + normalize(model)
	}
	known := map[string]ModelEntry{}
	knownBase := map[string]ModelEntry{}
	byCLIModel := map[string]ModelEntry{}
	ambiguousCLIModel := map[string]bool{}
	byCLIModelBase := map[string]ModelEntry{}
	ambiguousCLIModelBase := map[string]bool{}
	mergeEntry := func(dst *ModelEntry, src ModelEntry) {
		if dst.DisplayName == "" && src.DisplayName != "" {
			dst.DisplayName = src.DisplayName
		}
		if dst.Pool == "" && src.Pool != "" {
			dst.Pool = src.Pool
		}
		if dst.Family == "" && src.Family != "" {
			dst.Family = src.Family
		}
	}
	for _, m := range discovered {
		if !onSurface(m.Surfaces) {
			continue
		}
		k := key(m.CLI, m.ProviderInstanceID, m.Model)
		if prev, ok := known[k]; !ok {
			known[k] = m
		} else {
			mergeEntry(&prev, m)
			known[k] = prev
		}
		base, _ := strength.SplitEffort(m.Model)
		bk := key(m.CLI, m.ProviderInstanceID, base)
		if prev, ok := knownBase[bk]; !ok {
			knownBase[bk] = m
		} else {
			// Prefer an unsuffixed exact entry as the base representative while
			// still filling any missing metadata from effort-suffixed variants.
			if normalize(m.Model) == base && normalize(prev.Model) != base {
				cur := m
				mergeEntry(&cur, prev)
				knownBase[bk] = cur
			} else {
				mergeEntry(&prev, m)
				knownBase[bk] = prev
			}
		}

		ck := key(m.CLI, "", m.Model)
		if prev, ok := byCLIModel[ck]; !ok {
			byCLIModel[ck] = m
		} else if normalize(prev.ProviderInstanceID) != normalize(m.ProviderInstanceID) {
			ambiguousCLIModel[ck] = true
		} else {
			mergeEntry(&prev, m)
			byCLIModel[ck] = prev
		}

		cbk := key(m.CLI, "", base)
		if prev, ok := byCLIModelBase[cbk]; !ok {
			byCLIModelBase[cbk] = m
		} else if normalize(prev.ProviderInstanceID) != normalize(m.ProviderInstanceID) {
			ambiguousCLIModelBase[cbk] = true
		} else {
			mergeEntry(&prev, m)
			byCLIModelBase[cbk] = prev
		}
	}
	lookup := func(cli, provider, model string) ModelEntry {
		if m, ok := known[key(cli, provider, model)]; ok {
			return m
		}
		bare, _ := strength.SplitEffort(model)
		if bare != normalize(model) {
			if m, ok := known[key(cli, provider, bare)]; ok {
				return m
			}
		}
		if m, ok := knownBase[key(cli, provider, bare)]; ok {
			return m
		}
		if normalize(provider) == "" {
			if ck := key(cli, "", model); !ambiguousCLIModel[ck] {
				if m, ok := byCLIModel[ck]; ok {
					return m
				}
			}
			if bare != normalize(model) {
				if ck := key(cli, "", bare); !ambiguousCLIModel[ck] {
					if m, ok := byCLIModel[ck]; ok {
						return m
					}
				}
			}
			if cbk := key(cli, "", bare); !ambiguousCLIModelBase[cbk] {
				if m, ok := byCLIModelBase[cbk]; ok {
					return m
				}
			}
		}
		return ModelEntry{}
	}

	roleCfg := policy.Roles[role]
	roleEffort := normalize(roleCfg.Effort)
	roleWeakest := strings.TrimSpace(roleCfg.Weakest)
	roleGatewayPaid := normalize(roleCfg.GatewayPaid)
	var out []ModelEntry
	listed := map[string]bool{}
	for _, c := range roleCfg.Candidates {
		if !onSurface(c.Surfaces) {
			continue
		}
		k := key(c.CLI, c.ProviderInstanceID, c.Model)
		m := lookup(c.CLI, c.ProviderInstanceID, c.Model)
		gwWeakest := strings.TrimSpace(c.GatewayWeakest)
		gwPaid := normalize(c.GatewayPaid)
		if opencode.IsOpenLLMs(c.Model) {
			gwWeakest = cmp.Or(gwWeakest, roleWeakest)
			gwPaid = cmp.Or(gwPaid, roleGatewayPaid)
		}
		e := ModelEntry{
			CLI: c.CLI, ProviderInstanceID: c.ProviderInstanceID, Model: c.Model,
			Effort:         cmp.Or(normalize(c.Effort), roleEffort),
			Pool:           cmp.Or(c.Pool, m.Pool, DefaultPool(c.CLI, c.ProviderInstanceID, c.Model)),
			Family:         familyFor(cmp.Or(c.Family, m.Family), c.Model),
			DisplayName:    cmp.Or(c.DisplayName, m.DisplayName),
			Surfaces:       c.Surfaces,
			GatewayWeakest: gwWeakest,
			GatewayPaid:    gwPaid,
		}
		switch {
		case c.Confinable != nil:
			e.Confinable = *c.Confinable
		case m.Model != "":
			e.Confinable = m.Confinable
		default:
			e.Confinable = DefaultConfinable(c.CLI)
		}
		listed[k] = true
		out = append(out, e)
	}
	for _, m := range discovered {
		k := key(m.CLI, m.ProviderInstanceID, m.Model)
		if listed[k] || !onSurface(m.Surfaces) || !slices.Contains(m.Roles, role) {
			continue
		}
		listed[k] = true
		m.Effort = cmp.Or(normalize(m.Effort), roleEffort)
		m.Pool = cmp.Or(m.Pool, DefaultPool(m.CLI, m.ProviderInstanceID, m.Model))
		m.Family = familyFor(m.Family, m.Model)
		if opencode.IsOpenLLMs(m.Model) {
			m.GatewayWeakest = cmp.Or(strings.TrimSpace(m.GatewayWeakest), roleWeakest)
			m.GatewayPaid = cmp.Or(normalize(m.GatewayPaid), roleGatewayPaid)
		} else {
			m.GatewayWeakest = strings.TrimSpace(m.GatewayWeakest)
			m.GatewayPaid = normalize(m.GatewayPaid)
		}
		out = append(out, m)
	}
	return out
}

func familyFor(declared, model string) string {
	return cmp.Or(normalize(declared), FamilyOf(model))
}

var (
	modelPrefixes = []string{"t3/", "antigravity/", "antigravity-gemini/", "antigravity-claude/", "claudeagent/", "claude/", "opencode-go/", "opencode/", "cursor/", "codex/", "orcarouter/"}
	// familyWords are matched as whole tokens (matching internal/core/strength's
	// word-boundary rules) so names like "mistral-flash-small" or "carbonated"
	// are not misclassified.
	familyWords = []struct {
		family string
		words  []string
	}{
		{familyClaude, []string{"claude", "sonnet", "haiku", "opus", "fable", "mythos"}},
		{familyDeepSeek, []string{"deepseek"}},
		{familyGrok, []string{"grok"}},
		{familyOpenAI, []string{"gpt", "codex", "o1", "o3", "o4"}},
		{familyGemini, []string{"gemini", "neon", "helium", "hydrogen", "carbon", "argon"}},
	}
)

// FamilyOf names the model family behind a model name, whichever CLI or
// provider serves it: antigravity/claude-sonnet-5-5 is "claude". An OpenLLMs
// route is "openllms", and a name it can't place is "".
func FamilyOf(model string) string {
	m := normalize(model)
	for stripped := true; stripped; {
		stripped = false
		for _, p := range modelPrefixes {
			if rest, ok := strings.CutPrefix(m, p); ok {
				m, stripped = rest, true
			}
		}
	}
	if strings.HasPrefix(m, familyOpenLLMs+"/") {
		return familyOpenLLMs
	}
	m, _ = strength.SplitEffort(m)
	if m == "flash" {
		return familyGemini
	}
	tokens := strings.FieldsFunc(m, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	for _, f := range familyWords {
		for _, w := range f.words {
			if slices.Contains(tokens, w) {
				return f.family
			}
		}
	}
	return ""
}
