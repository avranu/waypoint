// Package strength orders the models an agent can run as across supported
// providers (Claude, Gemini/Antigravity, Grok, OpenAI/Codex, DeepSeek Flash),
// so one agent's verdict on another's finding can be held to the finder's
// strength (WP:R-569, WP-1825, WP-2228). It needs nothing from package core.
package strength

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// Efforts are the reasoning levels, weakest first.
var Efforts = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// Tier ranks for ranked model families, weakest first.
const (
	TierUnknown  = 0
	TierFast     = 1
	TierMid      = 2
	TierFlagship = 3
	TierApex     = 4
)

// Tiers and ranked families, weakest first; families within a tier are
// treated as comparable in capability (with version compared only within the
// same provider lineage, and reasoning effort compared across any pair in the
// same tier).
//
// Tier 1 (fast/small):  haiku, gemini-flash, gpt-mini, gpt-oss, grok-mini, o-mini, deepseek-flash
// Tier 2 (mid/pro):     sonnet, gemini-helium, gemini-carbon, gemini-argon, gemini-orchestrator, gemini-pro, grok, gpt-4
// Tier 3 (flagship):    opus, gemini-neon, gemini-hydrogen, gpt (GPT-5+ / Codex), o-series (o3/o4)
// Tier 4 (apex):        fable, mythos
var tiers = [][]string{
	{"haiku", "gemini-flash", "gpt-mini", "gpt-oss", "grok-mini", "o-mini", "deepseek-flash"},
	{"sonnet", "gemini-helium", "gemini-carbon", "gemini-argon", "gemini-orchestrator", "gemini-pro", "grok", "gpt-4"},
	{"opus", "gemini-neon", "gemini-hydrogen", "gpt", "o-series"},
	{"fable", "mythos"},
}

// claudeFamilies are the Claude model lines matched by substring.
var claudeFamilies = []string{"haiku", "sonnet", "opus", "fable", "mythos"}

// rankedRepresentatives names one plain model id per ranked family that
// Parse reads back as that family (WP-6118.1). "o-mini" parses via "o1-mini"
// (the o-series matcher keys on the o1/o3/o4 tokens), and "gpt-5"/"gpt-4"
// pin the version-refined OpenAI tiers.
var rankedRepresentatives = map[string]string{
	"haiku":               "claude-haiku",
	"sonnet":              "claude-sonnet",
	"opus":                "claude-opus",
	"fable":               "claude-fable",
	"mythos":              "claude-mythos",
	"gemini-flash":        "gemini-flash",
	"gemini-helium":       "gemini-helium",
	"gemini-carbon":       "gemini-carbon",
	"gemini-argon":        "gemini-argon",
	"gemini-orchestrator": "gemini-orchestrator",
	"gemini-pro":          "gemini-pro",
	"gemini-neon":         "gemini-neon",
	"gemini-hydrogen":     "gemini-hydrogen",
	"grok":                "grok",
	"grok-mini":           "grok-mini",
	"gpt":                 "gpt-5",
	"gpt-4":               "gpt-4",
	"gpt-mini":            "gpt-mini",
	"gpt-oss":             "gpt-oss",
	"o-series":            "o3",
	"o-mini":              "o1-mini",
	"deepseek-flash":      "deepseek-flash",
}

// RankedFamilyModels returns one parsed Model per ranked family, weakest
// tier first. Versions are stripped from every candidate (WP-6124.1): a
// versioned representative ("gpt-5", "o3") would compare weaker than a
// newer same-lineage finder and poison satisfiability, so tier alone
// decides comparisons against candidates — exactly the existence question
// cross-family verification satisfiability asks (WP-6118.1). Names are
// kept for gateway-family derivation by callers.
func RankedFamilyModels() []Model {
	out := make([]Model, 0, len(rankedRepresentatives))
	for _, tier := range tiers {
		for _, fam := range tier {
			m := Parse(rankedRepresentatives[fam], "")
			m.Major, m.Minor = 0, 0
			out = append(out, m)
		}
	}
	return out
}

// rank maps each ranked family to its 1-based tier rank, and lineage maps
// families whose version numbers are directly comparable (e.g. fable 5.2 vs
// mythos 5.0). Version numbers are never compared across different providers
// (e.g. gemini 4 vs opus 5.5).
var rank, lineage = func() (map[string]int, map[string]string) {
	r := map[string]int{}
	l := map[string]string{}
	for i, tier := range tiers {
		for _, f := range tier {
			r[f] = i + 1
			l[f] = f
		}
	}
	// Versions are comparable within one provider, not just one family.
	for _, f := range []string{"gemini-flash", "gemini-helium", "gemini-carbon", "gemini-argon", "gemini-orchestrator", "gemini-pro", "gemini-neon", "gemini-hydrogen"} {
		l[f] = "gemini"
	}
	for _, f := range []string{"gpt-mini", "gpt-oss", "o-mini", "gpt-4", "gpt", "o-series"} {
		l[f] = "openai"
	}
	l["fable"] = "claude-apex"
	l["mythos"] = "claude-apex"
	return r, l
}()

// Model is what is known of a model: its ranked family ("" when not one of the
// ordered families), version (Major 0 when unknown) and effort ("" when
// unknown).
type Model struct {
	Name   string
	Family string
	Major  int
	Minor  int
	Effort string
}

var (
	after       = lazyre.New(`^[\s._-]*v?(\d{1,2})(?:[\s._-](\d{1,2}))?(?:[^\d]|$)`)
	before      = lazyre.New(`(\d+)[._-](\d{1,2})[\s._-]*$`)
	dated       = lazyre.New(`[\s._-]\d{8}$`)
	lone        = lazyre.New(`(?:^|[^\d])(\d{1,2})[\s._-]*$`)
	bracketSuff = lazyre.New(`\[[^\]]*\]$`)
	effortSuff  = lazyre.New(`(?:[\s._:-]+)(minimal|low|medium|high|xhigh|max)(?:[\s._-]+fast)?$`)
)

// SplitEffort strips trailing context-window brackets and reasoning-effort
// suffixes (such as -high, -medium, -low, -xhigh, -max, optionally followed
// by -fast) from a model name, returning the lowercased base name and the
// extracted effort ("" when none). "-max" after "codex" (gpt-5.1-codex-max)
// is preserved as a model variant, not treated as an effort.
func SplitEffort(name string) (base, effort string) {
	low := strings.ToLower(strings.TrimSpace(name))
	low = strings.TrimSpace(bracketSuff.ReplaceAllString(low, ""))
	if g := effortSuff.FindStringSubmatchIndex(low); g != nil && (low[g[2]:g[3]] != "max" || !strings.HasSuffix(low[:g[0]], "codex")) {
		// "-max" after "codex" (gpt-5.1-codex-max) is a model variant, not an effort.
		return low[:g[0]], low[g[2]:g[3]]
	}
	return low, ""
}

// Parse reads a model name ("claude-sonnet-5-5", "anthropic/claude-code
// sonnet 5.5", "gemini-4-neon-high", "cursor/grok-4.7-high", "gpt-5.2-codex")
// and the effort it runs at, "" when not known. When effort is empty or
// invalid, Parse also extracts a trailing effort suffix from the model name
// (such as -high, -medium, -low, -xhigh, -max, optionally followed by -fast).
func Parse(name, effort string) Model {
	m := Model{Name: strings.TrimSpace(name)}
	if e := strings.ToLower(strings.TrimSpace(effort)); slices.Contains(Efforts, e) {
		m.Effort = e
	}
	low, suffEff := SplitEffort(m.Name)
	if m.Effort == "" {
		m.Effort = suffEff
	}
	fam, at, kwLen := matchFamily(low)
	if fam == "" {
		return m
	}
	m.Family = fam
	m.Major, m.Minor = parseVersion(low, at, kwLen)
	// Refine version-dependent OpenAI families: gpt-4* sits in the mid tier
	// while gpt-5+ / codex sits in the flagship tier; bare "gpt" without a
	// version or "codex" stays unranked.
	if fam == "gpt" {
		switch {
		case m.Major > 0 && m.Major < 4:
			m.Family = "gpt-mini" // gpt-3.x and older are weak models
		case m.Major > 0 && m.Major < 5:
			m.Family = "gpt-4"
		case m.Major == 0 && !hasWord(low, "codex"):
			m.Family = ""
		}
	}
	return m
}

func matchFamily(low string) (fam string, at, kwLen int) {
	// 1. Claude families (preserving earliest match order).
	bestAt, bestFam := -1, ""
	for _, f := range claudeFamilies {
		if i := strings.Index(low, f); i >= 0 && (bestAt < 0 || i < bestAt) {
			bestAt, bestFam = i, f
		}
	}
	if bestFam != "" {
		return bestFam, bestAt, len(bestFam)
	}
	// 2. Gemini / Antigravity families.
	if i := wordIndex(low, "gemini"); i >= 0 {
		switch {
		case hasWord(low, "neon"):
			return "gemini-neon", i, len("gemini")
		case hasWord(low, "hydrogen"):
			return "gemini-hydrogen", i, len("gemini")
		case hasWord(low, "flash"):
			return "gemini-flash", i, len("gemini")
		case hasWord(low, "helium"):
			return "gemini-helium", i, len("gemini")
		case hasWord(low, "carbon"):
			return "gemini-carbon", i, len("gemini")
		case hasWord(low, "argon"):
			return "gemini-argon", i, len("gemini")
		case hasWord(low, "orchestrator"):
			return "gemini-orchestrator", i, len("gemini")
		case hasWord(low, "pro"):
			return "gemini-pro", i, len("gemini")
		}
		return "", -1, 0
	}
	// 3. Grok families (Cursor / xAI).
	if i := wordIndex(low, "grok"); i >= 0 {
		if hasWord(low, "mini") {
			return "grok-mini", i, len("grok")
		}
		return "grok", i, len("grok")
	}
	// 4. OpenAI GPT / Codex families.
	if i := wordIndex(low, "gpt"); i >= 0 {
		switch {
		case hasWord(low, "oss"):
			return "gpt-oss", i, len("gpt")
		case hasWord(low, "mini") || hasWord(low, "nano"):
			return "gpt-mini", i, len("gpt")
		default:
			return "gpt", i, len("gpt")
		}
	}
	if i := wordIndex(low, "codex"); i >= 0 {
		if hasWord(low, "mini") || hasWord(low, "nano") {
			return "gpt-mini", i, len("codex")
		}
		return "gpt", i, len("codex")
	}
	// 5. OpenAI o-series reasoning models (word-bounded so "nemo3" won't match).
	for _, tok := range []string{"o4", "o3", "o1"} {
		if i := wordIndex(low, tok); i >= 0 {
			if hasWord(low, "mini") {
				return "o-mini", i, len(tok) - 1 // leave the digit for parseVersion
			}
			if tok == "o3" || tok == "o4" {
				return "o-series", i, len(tok) - 1
			}
		}
	}
	// 6. DeepSeek Flash (the review floor bar model).
	if i := wordIndex(low, "deepseek"); i >= 0 && hasWord(low, "flash") {
		return "deepseek-flash", i, len("deepseek")
	}
	return "", -1, 0
}

func parseVersion(low string, at, kwLen int) (major, minor int) {
	// A date after the family (claude-3-opus-20240229) isn't a version.
	tail := low[at+kwLen:]
	if d := dated.FindString(tail); d != "" {
		tail = tail[:len(tail)-len(d)]
	}
	if g := after.FindStringSubmatch(tail); g != nil {
		major, _ = strconv.Atoi(g[1])
		minor, _ = strconv.Atoi(g[2])
		return major, minor
	}
	head := strings.TrimRight(low[:at], " -_.")
	if g := before.FindStringSubmatch(head); g != nil {
		major, _ = strconv.Atoi(g[1])
		minor, _ = strconv.Atoi(g[2])
		return major, minor
	}
	if g := lone.FindStringSubmatch(head); g != nil {
		major, _ = strconv.Atoi(g[1])
	}
	return major, minor
}

// isWordChar reports whether b is ASCII alphanumeric.
func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// wordIndex returns the last index where word appears in low bounded by
// non-alphanumeric characters or string ends, or -1. Taking the last match
// ensures provider prefixes like "gateway/deepseek/deepseek-v4.1-flash" anchor
// version parsing on the model segment rather than the provider prefix.
func wordIndex(low, word string) int {
	best := -1
	for start := 0; start <= len(low)-len(word); {
		i := strings.Index(low[start:], word)
		if i < 0 {
			break
		}
		pos := start + i
		leftOK := pos == 0 || !isWordChar(low[pos-1])
		rightOK := pos+len(word) == len(low) || !isWordChar(low[pos+len(word)])
		if leftOK && rightOK {
			best = pos
		}
		start = pos + 1
	}
	return best
}

func hasWord(low, word string) bool { return wordIndex(low, word) >= 0 }

// SameLineage reports whether two families share a version lineage (for
// example gemini-carbon and gemini-pro both belong to gemini), which is what
// Compare uses to decide whether versions are comparable. Unranked families
// never share a lineage.
func SameLineage(a, b string) bool {
	la, lb := lineage[a], lineage[b]
	return la != "" && la == lb
}

// Known says whether the family is one of the ordered ones.
func (m Model) Known() bool { return m.Family != "" }

// Tier returns the 1-based tier rank (TierFast..TierApex), or TierUnknown (0)
// when m is unranked.
func (m Model) Tier() int {
	if !m.Known() {
		return TierUnknown
	}
	return rank[m.Family]
}

// IsFreeModel reports whether name identifies a free-tier model by its
// standard ":free" or "-free" suffix (after stripping trailing effort/context
// suffixes).
func IsFreeModel(name string) bool {
	base, _ := SplitEffort(name)
	return strings.HasSuffix(base, ":free") || strings.HasSuffix(base, "-free")
}

// IsUnrecorded reports whether name carries no concrete finder model identity
// (empty string or a generic/virtual route placeholder such as "audit",
// "review", "review-verify", "verify", "code", "free", "unknown",
// "gateway/audit", or "opencode/openllms/review-verify").
func IsUnrecorded(name string) bool {
	low := strings.ToLower(strings.TrimSpace(StripProviderPrefixes(name)))
	switch low {
	case "", "audit", "review", "review-verify", "verify", "code", "free", "unknown":
		return true
	}
	return false
}

// StripProviderPrefixes removes leading CLI, gateway, and vendor routing
// prefixes (such as "gateway/", "opencode/openllms/", "cursor/", "anthropic/")
// from a recorded model string, returning the bare model segment.
func StripProviderPrefixes(model string) string {
	s := strings.TrimSpace(model)
	for {
		head, rest, ok := strings.Cut(s, "/")
		if !ok {
			break
		}
		switch strings.ToLower(strings.TrimSpace(head)) {
		case "gateway", "openllms", "cursor", "claude", "anthropic", "anthropic-credits", "bedrock", "google", "openai", "opencode", "openrouter", "antigravity", "codex", "xai", "deepseek", "mistral", "meta":
			s = strings.TrimSpace(rest)
			continue
		}
		break
	}
	return s
}

// EffectiveFinderTier returns the tier baseline required to unilaterally reject
// a finding from m (given optional recorded audit capability bar):
//   - Known ranked model: m.Tier()
//   - Unrecorded finder ("", "audit", "unknown"): TierApex
//   - Unranked free model, or unranked model with a known recorded bar: max(TierMid, bar.Tier())
//   - Other recorded unranked model without a known bar: TierFlagship
func (m Model) EffectiveFinderTier(bar Model) int {
	if m.Known() {
		return m.Tier()
	}
	if IsUnrecorded(m.Name) {
		return TierApex
	}
	if IsFreeModel(m.Name) || bar.Known() {
		t := TierMid
		if bar.Known() && bar.Tier() > t {
			t = bar.Tier()
		}
		return t
	}
	return TierFlagship
}

// String is "sonnet 5.5 (high)", leaving out what is unknown; a model of no
// known family is its name.
func (m Model) String() string {
	if m.Family == "" {
		return cmpStr(m.Name, "unknown")
	}
	s := m.Family
	if m.Major > 0 {
		s += fmt.Sprintf(" %d.%d", m.Major, m.Minor)
	}
	if m.Effort != "" {
		s += " (" + m.Effort + ")"
	}
	return s
}

func cmpStr(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

// Verdict is how a rejecter compares with a finder.
type Verdict string

const (
	AtLeast Verdict = "at_least"
	Weaker  Verdict = "weaker"
)

// Compare says whether rejecter is as strong as finder, and why. Equivalent to
// CompareWithBar(rejecter, finder, Model{}).
func Compare(rejecter, finder Model) (Verdict, string) {
	return CompareWithBar(rejecter, finder, Model{})
}

// CompareWithBar says whether rejecter is as strong as finder (optionally
// bounded by the audit's recorded capability bar), and why.
//
// Tier rank decides first, then version (when both belong to the same
// lineage), then effort; a version or effort unknown on either side counts as
// equal for that part. An unranked or unknown rejecter is always weaker (never
// self-certified). For an unranked finder:
//   - Unrecorded ("", "audit", "unknown"): requires TierApex unilaterally.
//   - Free-tier suffix (":free", "-free"): requires at least TierMid and >= bar.
//   - Recorded unranked model with a known audit bar: requires at least TierMid and >= bar.
//   - Other recorded unranked model without a known bar: requires TierFlagship+.
func CompareWithBar(rejecter, finder, bar Model) (Verdict, string) {
	if !rejecter.Known() {
		if rejecter.Name != "" {
			return Weaker, fmt.Sprintf("%s isn't a model Waypoint ranks", rejecter.Name)
		}
		return Weaker, "Waypoint doesn't know which model this session runs"
	}
	if !finder.Known() {
		if IsUnrecorded(finder.Name) {
			top := strings.Join(tiers[len(tiers)-1], " or ")
			if rank[rejecter.Family] < TierApex {
				return Weaker, fmt.Sprintf("%s has no recorded model, so unilateral rejection requires %s", finder, top)
			}
			return AtLeast, fmt.Sprintf("%s has no recorded model, and %s is the strongest family", finder, rejecter.Family)
		}
		if IsFreeModel(finder.Name) {
			if bar.Known() {
				if v, reason := Compare(rejecter, bar); v == Weaker {
					return Weaker, fmt.Sprintf("%s is below audit bar %s (%s)", rejecter, bar, reason)
				}
			}
			if rank[rejecter.Family] < TierMid {
				return Weaker, fmt.Sprintf("%s is below trusted tier for unranked free model %s", rejecter.Family, finder)
			}
			return AtLeast, fmt.Sprintf("%s is a trusted ranked model rejecting unranked free model %s", rejecter, finder)
		}
		if bar.Known() {
			if v, reason := Compare(rejecter, bar); v == Weaker {
				return Weaker, fmt.Sprintf("%s is below audit bar %s (%s)", rejecter, bar, reason)
			}
			if rank[rejecter.Family] < TierMid {
				return Weaker, fmt.Sprintf("%s is below trusted tier for unranked model %s (audit bar %s)", rejecter.Family, finder, bar)
			}
			return AtLeast, fmt.Sprintf("%s meets audit bar %s for unranked model %s", rejecter, bar, finder)
		}
		if rank[rejecter.Family] < TierFlagship {
			return Weaker, fmt.Sprintf("%s isn't a model Waypoint ranks, so unilateral rejection requires a flagship model", finder)
		}
		return AtLeast, fmt.Sprintf("%s is a flagship model rejecting unranked model %s", rejecter, finder)
	}
	if r, f := rank[rejecter.Family], rank[finder.Family]; r != f {
		if r < f {
			return Weaker, fmt.Sprintf("%s is a weaker family than %s", rejecter.Family, finder.Family)
		}
		return AtLeast, fmt.Sprintf("%s is a stronger family than %s", rejecter.Family, finder.Family)
	}
	if lineage[rejecter.Family] == lineage[finder.Family] && rejecter.Major > 0 && finder.Major > 0 {
		r, f := rejecter.Major*100+rejecter.Minor, finder.Major*100+finder.Minor
		if r < f {
			return Weaker, fmt.Sprintf("%s is an older version than %s", rejecter, finder)
		}
		if r > f {
			return AtLeast, fmt.Sprintf("%s is a newer version than %s", rejecter, finder)
		}
	}
	if rejecter.Effort != "" && finder.Effort != "" {
		r, f := slices.Index(Efforts, rejecter.Effort), slices.Index(Efforts, finder.Effort)
		if r < f {
			return Weaker, fmt.Sprintf("%s effort is below %s", rejecter.Effort, finder.Effort)
		}
	}
	return AtLeast, fmt.Sprintf("%s is as strong as %s", rejecter, finder)
}

// bareModelWithEffort resolves an effort-bearing model to a concrete
// gateway-safe id that keeps the effort. When the effort-suffixed candidate
// cannot be constructed (e.g. provider tags/versions containing ':', '@', or
// '[') or is rejected by bareModel (e.g. by IsValidWeakestModel), the
// effort-less bare name would silently drop the observed effort, so report
// failure instead and let the caller fall through to the flagship-with-effort
// path. An effort-less model (or one whose effort does not exceed bare's
// effective effort) still returns the bare name as before.
func bareModelWithEffort(m Model, bareModel func(string) string) string {
	if bareModel == nil {
		return ""
	}
	bare := bareModel(m.Name)
	if bare == "" {
		return ""
	}
	if m.Effort != "" {
		base, suff := SplitEffort(bare)
		mIdx := slices.Index(Efforts, m.Effort)
		sIdx := slices.Index(Efforts, suff)
		medIdx := slices.Index(Efforts, "medium")
		if (suff != "" && sIdx < mIdx) || (suff == "" && mIdx > medIdx) {
			if strings.ContainsAny(base, "[:@") {
				return ""
			}
			if withEff := bareModel(base + "-" + m.Effort); withEff != "" {
				return withEff
			}
			return ""
		}
	}
	return bare
}

func flagshipBarWithEffort(flagshipBar string, m Model, bareModel func(string) string) string {
	if flagshipBar == "" {
		return ""
	}
	if m.Tier() >= TierFlagship && m.Effort != "" {
		base, suff := SplitEffort(flagshipBar)
		mIdx := slices.Index(Efforts, m.Effort)
		sIdx := slices.Index(Efforts, suff)
		medIdx := slices.Index(Efforts, "medium")
		if (suff != "" && sIdx < mIdx) || (suff == "" && mIdx > medIdx) {
			if !strings.ContainsAny(base, "[:@") {
				cand := base + "-" + m.Effort
				if bareModel == nil {
					return cand
				}
				if valid := bareModel(cand); valid != "" {
					return valid
				}
			}
		}
	}
	return flagshipBar
}

// parseBarModels parses a single model name or comma-separated weakest bar list
// via opencode.ParseWeakest (the single weakest-list syntax parser) and parses
// each entry individually so family-match precedence and trailing effort
// suffixes never bleed across entries (WP-3053). Empty or malformed specs
// return nil so VerifierBar fails closed instead of diverging from wire
// validation.
func parseBarModels(bar string) []Model {
	names, ok := opencode.ParseWeakest(bar)
	if !ok || len(names) == 0 {
		return nil
	}
	out := make([]Model, 0, len(names))
	for _, name := range names {
		out = append(out, Parse(name, ""))
	}
	return out
}

// barEntryEffortIndex returns the effective minimum reasoning effort enforced
// by a gateway routing.weakest bar entry: its explicit effort when named, or
// "medium" when omitted (effort-less bar entries like "claude-sonnet-5-5" or
// "gemini-helium" admit medium-effort models on OpenLLMs).
func barEntryEffortIndex(e string) int {
	if idx := slices.Index(Efforts, e); idx >= 0 {
		return idx
	}
	return slices.Index(Efforts, "medium")
}

// barWeakerThan reports whether any entry in trustedModels could admit a
// verifier that Compare(verifier, target) would reject as Weaker: either the
// entry itself compares Weaker than target, or it sits in target's tier with a
// lower effective effort floor than target (even if a newer same-lineage
// version in m short-circuited Compare, because OpenLLMs can still serve a
// cross-lineage model at m's tier and effort).
func barWeakerThan(trustedModels []Model, target Model) bool {
	if len(trustedModels) == 0 {
		v, _ := Compare(Model{}, target)
		return v == Weaker
	}
	targetEff := slices.Index(Efforts, target.Effort)
	for _, m := range trustedModels {
		if v, _ := Compare(m, target); v == Weaker {
			return true
		}
		if target.Known() && m.Known() && m.Tier() == target.Tier() && targetEff >= 0 && barEntryEffortIndex(m.Effort) < targetEff {
			return true
		}
	}
	return false
}

// strongerThanTrustedBar returns a gateway weakest bar for target when
// trustedBar is weaker than target: target's concrete effort-preserving id
// when available, else flagshipBar (with effort when target is flagship+) so
// VerifierBar never falls back to an under-bar trustedBar.
func strongerThanTrustedBar(target Model, trustedBar, flagshipBar string, bareModel func(string) string) string {
	if bare := bareModelWithEffort(target, bareModel); bare != "" {
		return bare
	}
	if flagshipBar != "" {
		if target.Tier() >= TierFlagship {
			return flagshipBarWithEffort(flagshipBar, target, bareModel)
		}
		return flagshipBar
	}
	return trustedBar
}

// targetWeakerThanBar reports whether target is strictly weaker than every
// entry in trustedModels (so a lower floorBar can stand in safely).
func targetWeakerThanBar(target Model, trustedModels []Model) bool {
	if len(trustedModels) == 0 {
		v, _ := Compare(target, Model{})
		return v == Weaker
	}
	for _, m := range trustedModels {
		if v, _ := Compare(target, m); v != Weaker {
			return false
		}
	}
	return true
}

// minBarTier returns the lowest known tier among models, or TierUnknown when
// models is empty or contains an unranked entry.
func minBarTier(models []Model) int {
	minTier := TierUnknown
	for _, m := range models {
		t := m.Tier()
		if t == TierUnknown {
			return TierUnknown
		}
		if minTier == TierUnknown || t < minTier {
			minTier = t
		}
	}
	return minTier
}

// VerifierBar chooses the gateway routing.weakest model bar needed for an
// independent verifier or stage arbiter to be at least as strong as finder
// (given optional recorded audit bar). bareModel turns a model name into a
// concrete gateway-safe model identifier (or "" when none applies).
func VerifierBar(finder, bar Model, trustedBar, floorBar, flagshipBar string, bareModel func(string) string) string {
	trustedModels := parseBarModels(trustedBar)
	medIdx := slices.Index(Efforts, "medium")
	if finder.Known() {
		if barWeakerThan(trustedModels, finder) {
			return strongerThanTrustedBar(finder, trustedBar, flagshipBar, bareModel)
		}
		if targetWeakerThanBar(finder, trustedModels) {
			// A finder weaker than every bar entry only by effort/version while
			// still in the lowest bar entry's tier (e.g. sonnet at low effort
			// against a Tier-2 trustedBar) stays at trustedBar rather than
			// dropping to a lower-tier floorBar.
			if minTier := minBarTier(trustedModels); minTier > TierUnknown && finder.Tier() >= minTier {
				return trustedBar
			}
			// Tier-1 high/xhigh/max finders ask for trustedBar (Tier 2),
			// which outranks Tier 1 at any effort without sending unrated
			// effort-suffixed Tier-1 names to the gateway.
			if slices.Index(Efforts, finder.Effort) > medIdx {
				return trustedBar
			}
			if floorBar != "" {
				return floorBar
			}
			return trustedBar
		}
		return trustedBar
	}
	if IsUnrecorded(finder.Name) {
		if flagshipBar != "" {
			return flagshipBar
		}
		return trustedBar
	}
	if IsFreeModel(finder.Name) || bar.Known() {
		if bar.Known() && barWeakerThan(trustedModels, bar) {
			return strongerThanTrustedBar(bar, trustedBar, flagshipBar, bareModel)
		}
		return trustedBar
	}
	if flagshipBar != "" {
		return flagshipBar
	}
	return trustedBar
}

// Bar is a compact serialized finder bar (structural model name and optional
// effort) used to persist the rejection strength bar of a set of finders across
// pruning without losing comparability across lineages, versions, efforts, or
// unranked tiers.
type Bar struct {
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
}

// effortFloor returns the effective effort constraint level of e (0 when e is
// empty or "minimal", since no valid effort in Efforts ranks below index 0).
func effortFloor(e string) int {
	if e == "" {
		return 0
	}
	return max(slices.Index(Efforts, e), 0)
}

// FinderDominates reports whether finder a is at least as strict a rejection
// bar as finder b under Compare(rejecter, finder): for every rejecter r,
// Compare(r, a) == AtLeast implies Compare(r, b) == AtLeast.
func FinderDominates(a, b Model) bool {
	ta := a.EffectiveFinderTier(Model{})
	tb := b.EffectiveFinderTier(Model{})
	if ta != tb {
		return ta > tb
	}
	// Same effective tier: an unranked finder imposes only rejecter.Tier() >= T,
	// so every finder at tier T dominates it.
	if !b.Known() {
		return true
	}
	// An unranked finder dominates a known finder at the same tier only when
	// the known finder imposes no version or effort constraint.
	if !a.Known() {
		return b.Major == 0 && effortFloor(b.Effort) == 0
	}
	// Both are known at the same tier.
	ea, eb := effortFloor(a.Effort), effortFloor(b.Effort)
	if ea < eb {
		return false
	}
	if b.Major == 0 {
		// Unversioned b with no effort constraint imposes only tier T;
		// unversioned b with an effort constraint is dominated only by
		// unversioned a (a versioned a can be bypassed on effort by a newer
		// same-lineage rejecter).
		return eb == 0 || a.Major == 0
	}
	return a.Major > 0 &&
		lineage[a.Family] == lineage[b.Family] &&
		a.Major*100+a.Minor >= b.Major*100+b.Minor
}

// AddFinderBar merges cand into the minimal non-dominated set of finder bars,
// preserving exact Compare equivalence against every rejecter. Unrecorded
// finders (IsUnrecorded(cand.Name)) are canonicalized to Model "unknown" with
// empty effort so they round-trip unambiguously as a TierApex bar.
func AddFinderBar(bars []Bar, cand Model) []Bar {
	var entry Bar
	switch {
	case !cand.Known() && IsUnrecorded(cand.Name):
		cand = Model{Name: "unknown"}
		entry = Bar{Model: "unknown"}
	case !cand.Known():
		cand = Model{Name: cand.Name}
		entry = Bar{Model: cand.Name}
	default:
		entry = Bar{Model: cand.Name, Effort: cand.Effort}
	}
	for _, b := range bars {
		if FinderDominates(Parse(b.Model, b.Effort), cand) {
			return bars
		}
	}
	out := make([]Bar, 0, len(bars)+1)
	for _, b := range bars {
		if !FinderDominates(cand, Parse(b.Model, b.Effort)) {
			out = append(out, b)
		}
	}
	return append(out, entry)
}

// CheckFinderBars reports whether rejecter is at least as strong as every bar
// in bars under Compare. Returns (Weaker, reason) for the first failing bar.
func CheckFinderBars(rejecter Model, bars []Bar) (Verdict, string) {
	for _, b := range bars {
		if v, reason := Compare(rejecter, Parse(b.Model, b.Effort)); v == Weaker {
			return Weaker, reason
		}
	}
	return AtLeast, ""
}
