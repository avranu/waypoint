// Package modelselect picks which models can take a piece of work, by the role
// the caller has in mind (scout, worker, reasoning, background), and orders
// them by how much room their quota pool has (WP-PL38, WP-2722). It is pure:
// the caller supplies the pool states, the policy and, optionally, a catalog of
// discovered models. Its results carry no quota figures, so they are safe to
// hand to an agent. It needs nothing from package core (WP-ADR151).
package modelselect

import (
	"math"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// The roles a caller can ask for.
const (
	RoleScout      = "scout"
	RoleWorker     = "worker"
	RoleReasoning  = "reasoning"
	RoleBackground = "background"
)

// The surfaces a candidate can be launched from.
const (
	SurfaceCLI = "cli"
	SurfaceT3  = "t3"
)

// DefaultInFlightPenalty is what each run already in flight takes off a pool's
// headroom when the policy doesn't say, so concurrent callers spread out.
const DefaultInFlightPenalty = 5.0

// MaxResolveCount caps ResolveInput.Count so callers cannot request absurdly
// large result slices.
const MaxResolveCount = 16

// The CLIs and provider instances the default policy names.
const (
	cliClaude      = "claude"
	cliOpenCode    = "opencode"
	cliAntigravity = "antigravity"
	cliCursor      = "cursor"
	providerClaude = "claudeAgent"
)

// The quota pools the default policy names. "" and PoolOpenCodeGo are unmetered
// (no Waypoint quota meter, though in-flight counts and backoffs still apply).
const (
	poolClaude            = "claude"
	poolAntigravityGemini = "antigravity:gemini"
	poolAntigravity3P     = "antigravity:3p"
	poolCursor            = "cursor"
	PoolOpenCodeGo        = "opencode-go"
)

// IsUnmeteredPool reports whether pool has no Waypoint quota meter ("" for
// OpenLLMs/unpooled routes, or "opencode-go" for flat-rate OpenCode Go).
// Unmetered pools never degrade to QuotaUnknown; their in-flight counts and
// explicit holds/backoffs are still honored.
func IsUnmeteredPool(pool string) bool {
	p := normalize(pool)
	return p == "" || p == PoolOpenCodeGo
}

const (
	familyClaude   = "claude"
	familyGemini   = "gemini"
	familyOpenAI   = "openai"
	familyGrok     = "grok"
	familyDeepSeek = "deepseek"
	familyOpenLLMs = "openllms"
)

var roles = []string{RoleScout, RoleWorker, RoleReasoning, RoleBackground}

// PoolState is what the caller knows about one quota pool right now.
type PoolState struct {
	Pool string `json:"pool"`
	// Held pools are never offered.
	Held bool `json:"held"`
	// Headroom is how far behind an even pace the pool is; negative is ahead.
	Headroom float64 `json:"headroom"`
	// Unknown says the meter is missing or stale, so Headroom means nothing.
	Unknown  bool `json:"unknown"`
	InFlight int  `json:"in_flight"`
}

// ModelEntry describes one model as a catalog knows it.
type ModelEntry struct {
	CLI                string   `json:"cli"`
	ProviderInstanceID string   `json:"provider_instance_id,omitempty"`
	Model              string   `json:"model"`
	Effort             string   `json:"effort,omitempty"`
	Pool               string   `json:"pool"`
	Family             string   `json:"family"`
	DisplayName        string   `json:"display_name,omitempty"`
	Surfaces           []string `json:"surfaces,omitempty"`
	Confinable         bool     `json:"confinable"`
	Roles              []string `json:"roles,omitempty"`
	GatewayWeakest     string   `json:"gateway_weakest,omitempty"`
	GatewayPaid        string   `json:"gateway_paid,omitempty"`
}

// ModelCatalog lists discovered models.
type ModelCatalog interface {
	Models() []ModelEntry
}

// StaticCatalog is a fixed ModelCatalog.
type StaticCatalog []ModelEntry

// Models returns the catalog's entries.
func (c StaticCatalog) Models() []ModelEntry { return c }

// ExclusionRule keeps matching models out of every role. In Pattern "*" matches
// any run of characters, "/" included; case is ignored.
type ExclusionRule struct {
	Pattern string `json:"pattern"`
	Reason  string `json:"reason"`
}

// CandidateSpec is one model a role may use. No Surfaces means every surface;
// a nil Confinable is decided by the catalog, else by the CLI.
type CandidateSpec struct {
	CLI                string   `json:"cli"`
	ProviderInstanceID string   `json:"provider_instance_id,omitempty"`
	Model              string   `json:"model"`
	Effort             string   `json:"effort,omitempty"`
	Pool               string   `json:"pool"`
	Family             string   `json:"family,omitempty"`
	DisplayName        string   `json:"display_name,omitempty"`
	Surfaces           []string `json:"surfaces,omitempty"`
	Confinable         *bool    `json:"confinable,omitempty"`
	GatewayWeakest     string   `json:"gateway_weakest,omitempty"`
	GatewayPaid        string   `json:"gateway_paid,omitempty"`
}

// RoleConfig is a role's candidates, in order of preference, along with optional
// routing metadata inherited by its candidates.
type RoleConfig struct {
	Candidates      []CandidateSpec `json:"candidates"`
	Purpose         string          `json:"purpose,omitempty"`
	Weakest         string          `json:"weakest,omitempty"`
	Effort          string          `json:"effort,omitempty"`
	GatewayPaid     string          `json:"gateway_paid,omitempty"`
	PreferUnmetered bool            `json:"prefer_unmetered,omitempty"`
}

// Policy is the editable configuration of the selector. A missing (nil) field
// takes its default; an empty list stays empty.
type Policy struct {
	Version    int                   `json:"version"`
	Roles      map[string]RoleConfig `json:"roles"`
	Exclusions []ExclusionRule       `json:"exclusions"`
	// BlockDirectOpenCodeZen refuses opencode's own Zen models; nil is true.
	BlockDirectOpenCodeZen *bool `json:"block_direct_opencode_zen,omitempty"`
	// InFlightPenalty of 0 means DefaultInFlightPenalty.
	InFlightPenalty float64 `json:"in_flight_penalty,omitempty"`
}

// DefaultPolicy is the policy a server starts with. Each call builds a fresh
// one, so the caller may change it.
func DefaultPolicy() Policy {
	block := true
	return Policy{
		Version: 1,
		Roles: map[string]RoleConfig{
			RoleScout:      {Candidates: defaultScouts(), PreferUnmetered: true},
			RoleWorker:     {Candidates: defaultWorkers()},
			RoleReasoning:  {Candidates: defaultReasoners()},
			RoleBackground: {Candidates: defaultReasoners()},
		},
		Exclusions:             defaultExclusions(),
		BlockDirectOpenCodeZen: &block,
		InFlightPenalty:        DefaultInFlightPenalty,
	}
}

// defaultExclusions is empty: plan and burn-rate exclusions belong in operator
// settings (server_settings), never hardcoded in Go. Only the structural
// opencode.DirectZen boundary lives in code (WP-PL38, WP-2722).
func defaultExclusions() []ExclusionRule {
	return []ExclusionRule{}
}

func spec(surface, cli, provider, model, effort, pool, family string, confinable bool) CandidateSpec {
	return CandidateSpec{
		CLI: cli, ProviderInstanceID: provider, Model: model, Effort: effort,
		Pool: pool, Family: family, Surfaces: []string{surface}, Confinable: &confinable,
	}
}

func defaultScouts() []CandidateSpec {
	return []CandidateSpec{
		spec(SurfaceCLI, cliClaude, providerClaude, "haiku", "", poolClaude, familyClaude, true),
		spec(SurfaceCLI, cliOpenCode, cliOpenCode, opencode.OpenLLMsFree, "", "", familyOpenLLMs, true),
		spec(SurfaceCLI, cliAntigravity, cliAntigravity, "gemini-4-hydrogen", "", poolAntigravityGemini, familyGemini, false),
		spec(SurfaceT3, cliClaude, providerClaude, "claude-haiku-5-5", "medium", poolClaude, familyClaude, true),
		spec(SurfaceT3, cliAntigravity, cliAntigravity, "gemini-4-hydrogen", "medium", poolAntigravityGemini, familyGemini, false),
	}
}

// Workers are the mid tier: no flagship reasoning models.
func defaultWorkers() []CandidateSpec {
	return []CandidateSpec{
		spec(SurfaceT3, cliAntigravity, cliAntigravity, "gemini-helium", "high", poolAntigravityGemini, familyGemini, false),
		spec(SurfaceT3, cliClaude, providerClaude, "claude-sonnet-5-6", "high", poolClaude, familyClaude, true),
		spec(SurfaceT3, cliAntigravity, cliAntigravity, "claude-sonnet-5-5", "high", poolAntigravity3P, familyClaude, false),
		spec(SurfaceCLI, cliAntigravity, cliAntigravity, "gemini-helium-high", "high", poolAntigravityGemini, familyGemini, false),
		spec(SurfaceCLI, cliClaude, providerClaude, "sonnet", "high", poolClaude, familyClaude, true),
		spec(SurfaceCLI, cliAntigravity, cliAntigravity, "claude-sonnet-5-5-high", "high", poolAntigravity3P, familyClaude, false),
	}
}

// Reasoning and background work never goes to a standalone Helium.
func defaultReasoners() []CandidateSpec {
	return []CandidateSpec{
		spec(SurfaceT3, cliAntigravity, cliAntigravity, "gemini-4-neon", "high", poolAntigravityGemini, familyGemini, false),
		spec(SurfaceT3, cliClaude, providerClaude, "claude-sonnet-5-6", "high", poolClaude, familyClaude, true),
		spec(SurfaceT3, cliAntigravity, cliAntigravity, "claude-sonnet-5-5", "high", poolAntigravity3P, familyClaude, false),
		spec(SurfaceCLI, cliAntigravity, cliAntigravity, "gemini-4-neon-high", "high", poolAntigravityGemini, familyGemini, false),
		spec(SurfaceCLI, cliClaude, providerClaude, "sonnet", "high", poolClaude, familyClaude, true),
		spec(SurfaceCLI, cliAntigravity, cliAntigravity, "claude-sonnet-5-5-high", "high", poolAntigravity3P, familyClaude, false),
	}
}

// NormalizePolicy fills what p leaves out from DefaultPolicy: nil lists, absent
// built-in roles and a zero penalty. Empty lists and custom roles are kept.
// p is not changed.
func NormalizePolicy(p Policy) Policy {
	def := DefaultPolicy()
	if p.Version == 0 {
		p.Version = def.Version
	}
	merged := make(map[string]RoleConfig, max(len(def.Roles), len(p.Roles)))
	for role, cfg := range p.Roles {
		merged[role] = normalizeRoleConfig(cfg)
	}
	for role, cfg := range def.Roles {
		cur, exists := merged[role]
		if !exists {
			merged[role] = normalizeRoleConfig(cfg)
		} else if cur.Candidates == nil {
			cur.Candidates = slices.Clone(cfg.Candidates)
			merged[role] = normalizeRoleConfig(cur)
		}
	}
	p.Roles = merged
	if p.Exclusions == nil {
		p.Exclusions = def.Exclusions
	}
	if p.BlockDirectOpenCodeZen == nil {
		p.BlockDirectOpenCodeZen = def.BlockDirectOpenCodeZen
	}
	if p.InFlightPenalty == 0 {
		p.InFlightPenalty = def.InFlightPenalty
	}
	return p
}

func normalizeRoleConfig(cfg RoleConfig) RoleConfig {
	cfg.Weakest = strings.TrimSpace(cfg.Weakest)
	cfg.Effort = normalize(cfg.Effort)
	cfg.GatewayPaid = normalize(cfg.GatewayPaid)
	if cfg.Candidates != nil {
		cands := slices.Clone(cfg.Candidates)
		for i := range cands {
			cands[i].Effort = normalize(cands[i].Effort)
			cands[i].GatewayWeakest = strings.TrimSpace(cands[i].GatewayWeakest)
			cands[i].GatewayPaid = normalize(cands[i].GatewayPaid)
		}
		cfg.Candidates = cands
	}
	return cfg
}

// IsValidRoleSlug reports whether name is a valid role or purpose slug
// (lowercase ASCII letter/digit start, followed by up to 47 letters, digits,
// hyphens, or underscores).
func IsValidRoleSlug(name string) bool {
	if len(name) == 0 || len(name) > 48 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// IsValidWeakestName reports whether name matches OpenLLMs' gateway_weakest
// model-name rule (ASCII alphanumeric start, up to 100 safe identifier chars).
func IsValidWeakestName(name string) bool {
	if len(name) == 0 || len(name) > 100 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if isAlphaNum {
			continue
		}
		switch c {
		case '.', '_', ':', '/', '@', '+', ' ', '-':
		default:
			return false
		}
	}
	return true
}

func validGatewayPaid(v string) bool {
	switch normalize(v) {
	case "", "never", "fallback":
		return true
	default:
		return false
	}
}

func validEffort(v string) bool {
	if strings.TrimSpace(v) == "" {
		return true
	}
	return slices.Contains(strength.Efforts, normalize(v))
}

// ValidatePolicy refuses a policy that could not mean what it says. Its errors
// are kernel.InvalidError, with messages safe to show.
func ValidatePolicy(p Policy) error {
	if p.Version < 0 {
		return kernel.Invalid("policy version must not be negative")
	}
	if p.InFlightPenalty < 0 || math.IsNaN(p.InFlightPenalty) || math.IsInf(p.InFlightPenalty, 0) {
		return kernel.Invalid("in_flight_penalty must be a number of 0 or more")
	}
	for i, r := range p.Exclusions {
		if strings.TrimSpace(r.Pattern) == "" {
			return kernel.Invalid("exclusion %d has no pattern", i+1)
		}
	}
	for role, cfg := range p.Roles {
		if !IsValidRoleSlug(role) {
			return kernel.Invalid("invalid role %q: use lowercase letters, digits, hyphens or underscores (max 48 chars)", role)
		}
		if cfg.Purpose != "" && !IsValidRoleSlug(cfg.Purpose) {
			return kernel.Invalid("role %s has invalid purpose %q", role, cfg.Purpose)
		}
		if cfg.Weakest != "" && !IsValidWeakestName(strings.TrimSpace(cfg.Weakest)) {
			return kernel.Invalid("role %s has invalid weakest model %q", role, cfg.Weakest)
		}
		if !validEffort(cfg.Effort) {
			return kernel.Invalid("role %s has unknown effort %q: use one of %s", role, cfg.Effort, strings.Join(strength.Efforts, ", "))
		}
		if !validGatewayPaid(cfg.GatewayPaid) {
			return kernel.Invalid("role %s has unknown gateway_paid %q: use never or fallback", role, cfg.GatewayPaid)
		}
		for i, c := range cfg.Candidates {
			if strings.TrimSpace(c.CLI) == "" || strings.TrimSpace(c.Model) == "" {
				return kernel.Invalid("role %s candidate %d needs a cli and a model", role, i+1)
			}
			if !validEffort(c.Effort) {
				return kernel.Invalid("role %s candidate %d has unknown effort %q: use one of %s", role, i+1, c.Effort, strings.Join(strength.Efforts, ", "))
			}
			if c.GatewayWeakest != "" && !IsValidWeakestName(strings.TrimSpace(c.GatewayWeakest)) {
				return kernel.Invalid("role %s candidate %d has invalid gateway_weakest %q", role, i+1, c.GatewayWeakest)
			}
			if !validGatewayPaid(c.GatewayPaid) {
				return kernel.Invalid("role %s candidate %d has unknown gateway_paid %q: use never or fallback", role, i+1, c.GatewayPaid)
			}
			for _, s := range c.Surfaces {
				if s != SurfaceCLI && s != SurfaceT3 {
					return kernel.Invalid("role %s candidate %d has unknown surface %q: use cli or t3", role, i+1, s)
				}
			}
		}
	}
	return nil
}

// IsExcluded reports whether the policy keeps entry out of every role, and why.
// A nil Exclusions or BlockDirectOpenCodeZen means the default.
func IsExcluded(policy Policy, entry ModelEntry) (bool, string) {
	rules := policy.Exclusions
	if rules == nil {
		rules = defaultExclusions()
	}
	keys := matchKeys(entry)
	for _, r := range rules {
		pattern := normalize(r.Pattern)
		if pattern == "" {
			continue
		}
		for _, k := range keys {
			if glob(pattern, k) {
				if r.Reason != "" {
					return true, r.Reason
				}
				return true, "matches " + r.Pattern
			}
		}
	}
	block := policy.BlockDirectOpenCodeZen == nil || *policy.BlockDirectOpenCodeZen
	viaOpenCode := normalize(entry.CLI) == cliOpenCode || normalize(entry.ProviderInstanceID) == cliOpenCode
	if block && viaOpenCode && opencode.DirectZen(entry.Model) {
		return true, "direct OpenCode Zen model"
	}
	return false, ""
}

// matchKeys are the strings an exclusion pattern is tried against. The model is
// also tried without its effort suffix, so that "<model>-high" is no way round
// an exact pattern.
func matchKeys(e ModelEntry) []string {
	cli, provider, pool := normalize(e.CLI), normalize(e.ProviderInstanceID), normalize(e.Pool)
	models := []string{normalize(e.Model)}
	if bare, _ := strength.SplitEffort(models[0]); bare != models[0] {
		models = append(models, bare)
	}
	keys := []string{cli, provider, pool, normalize(e.DisplayName)}
	for _, m := range models {
		keys = append(keys, m)
		for _, prefix := range []string{cli, provider, pool} {
			if prefix != "" && m != "" {
				keys = append(keys, prefix+"/"+m)
			}
		}
	}
	return slices.DeleteFunc(keys, func(k string) bool { return k == "" })
}

// DefaultPool returns the canonical quota pool for a known CLI/provider and
// model, PoolOpenCodeGo for opencode-go/* models, or "" for unpooled/OpenLLMs
// routes or when an antigravity model is empty (antigravity splits between
// gemini and 3p by model).
func DefaultPool(cli, provider, model string) string {
	c, p := normalize(cli), normalize(provider)
	m := normalize(model)
	switch {
	case c == cliClaude || p == normalize(providerClaude):
		return poolClaude
	case c == cliCursor || p == cliCursor:
		return poolCursor
	case c == cliOpenCode || p == cliOpenCode || p == PoolOpenCodeGo:
		if p == PoolOpenCodeGo {
			return PoolOpenCodeGo
		}
		trimmed := strings.TrimPrefix(m, "t3/")
		trimmed = strings.TrimPrefix(trimmed, cliOpenCode+"/")
		if strings.HasPrefix(trimmed, PoolOpenCodeGo+"/") {
			return PoolOpenCodeGo
		}
	case c == cliAntigravity || p == cliAntigravity:
		if m == "" {
			return ""
		}
		if fam := FamilyOf(m); fam == familyClaude || fam == familyOpenAI {
			return poolAntigravity3P
		}
		return poolAntigravityGemini
	}
	return ""
}

// glob matches s against pattern, where "*" stands for any run of characters.
// path.Match's "*" stops at "/", which would let a nested route past.
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	rest, ok := strings.CutPrefix(s, parts[0])
	if !ok {
		return false
	}
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(rest, part)
		if i < 0 {
			return false
		}
		rest = rest[i+len(part):]
	}
	return strings.HasSuffix(rest, parts[len(parts)-1])
}

// DefaultConfinable reports whether cli can run confined to a checkout when
// neither the policy nor the catalog overrides it.
func DefaultConfinable(cli string) bool {
	c := normalize(cli)
	return c == cliClaude || c == cliOpenCode
}

func normalize(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
