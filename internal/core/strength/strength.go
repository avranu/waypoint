// Package strength orders the models an agent can run as across supported
// providers (Claude, Gemini/Antigravity, Grok, OpenAI/Codex, DeepSeek Flash),
// so one agent's verdict on another's finding can be held to the finder's
// strength (WP:R-569, WP-1825, WP-2228). It needs nothing from package core.
package strength

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Efforts are the reasoning levels, weakest first.
var Efforts = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// tiers are the ranked families, weakest first; families within a tier are
// treated as comparable in capability (with version compared only within the
// same provider lineage, and reasoning effort compared across any pair in the
// same tier).
//
// Tier 1 (fast/small):  haiku, gemini-flash, gpt-mini, gpt-oss, grok-mini, o-mini, deepseek-flash
// Tier 2 (mid/pro):     sonnet, gemini-carbon, gemini-argon, gemini-orchestrator, gemini-pro, grok, gpt-4
// Tier 3 (flagship):    opus, gemini-neon, gemini-hydrogen, gpt (GPT-5+ / Codex), o-series (o3/o4)
// Tier 4 (apex):        fable, mythos
var tiers = [][]string{
	{"haiku", "gemini-flash", "gpt-mini", "gpt-oss", "grok-mini", "o-mini", "deepseek-flash"},
	{"sonnet", "gemini-carbon", "gemini-argon", "gemini-orchestrator", "gemini-pro", "grok", "gpt-4"},
	{"opus", "gemini-neon", "gemini-hydrogen", "gpt", "o-series"},
	{"fable", "mythos"},
}

// claudeFamilies are the Claude model lines matched by substring.
var claudeFamilies = []string{"haiku", "sonnet", "opus", "fable", "mythos"}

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
	for _, f := range []string{"gemini-flash", "gemini-carbon", "gemini-argon", "gemini-orchestrator", "gemini-pro", "gemini-neon", "gemini-hydrogen"} {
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
	after       = regexp.MustCompile(`^[\s._-]*v?(\d{1,2})(?:[\s._-](\d{1,2}))?(?:[^\d]|$)`)
	before      = regexp.MustCompile(`(\d+)[._-](\d{1,2})[\s._-]*$`)
	dated       = regexp.MustCompile(`[\s._-]\d{8}$`)
	lone        = regexp.MustCompile(`(?:^|[^\d])(\d{1,2})[\s._-]*$`)
	bracketSuff = regexp.MustCompile(`\[[^\]]*\]$`)
	effortSuff  = regexp.MustCompile(`(?:[\s._:-]+)(minimal|low|medium|high|xhigh|max)(?:[\s._-]+fast)?$`)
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

// Known says whether the family is one of the ordered ones.
func (m Model) Known() bool { return m.Family != "" }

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

// Compare says whether rejecter is as strong as finder, and why. Tier rank
// decides first, then version (when both belong to the same lineage), then
// effort; a version or effort unknown on either side counts as equal for that
// part. Nothing is known of a model outside the ordered families, so neither
// side gets the benefit of it: a rejecter outside them is weaker, and a finder
// outside them (an unranked model, or one whose model wasn't recorded) counts
// as the strongest tier, which only that tier may reject.
func Compare(rejecter, finder Model) (Verdict, string) {
	if !rejecter.Known() {
		if rejecter.Name != "" {
			return Weaker, fmt.Sprintf("%s isn't a model Waypoint ranks", rejecter.Name)
		}
		return Weaker, "Waypoint doesn't know which model this session runs"
	}
	if !finder.Known() {
		top := strings.Join(tiers[len(tiers)-1], " or ")
		if rank[rejecter.Family] < len(tiers) {
			return Weaker, fmt.Sprintf("%s isn't a model Waypoint ranks, so only %s may reject its findings", finder, top)
		}
		return AtLeast, fmt.Sprintf("%s isn't a model Waypoint ranks, and %s is the strongest family", finder, rejecter.Family)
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
