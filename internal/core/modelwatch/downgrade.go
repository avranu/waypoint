package modelwatch

import (
	"fmt"
	"path"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// DowngradeAssessment describes whether a model transition constitutes a
// downgrade and whether it looks provider-forced rather than intentional.
type DowngradeAssessment struct {
	IsDowngrade    bool
	Kind           string // major_version, tier_drop, minor_version, effort_drop, silent_mismatch
	ProviderForced bool
	Reason         string
}

// AssessDowngrade evaluates whether transitioning from fromModel (with optional
// requestedModel) to toModel is a capability downgrade.
//
// Examples:
//   - claude-opus-5-6 -> claude-opus-4-8 => IsDowngrade=true, Kind=major_version, ProviderForced=true
//   - claude-opus-5-6 -> claude-sonnet-5-5 => IsDowngrade=true, Kind=tier_drop
//   - requested=claude-opus-5-6, served=claude-opus-4-8 => IsDowngrade=true, Kind=silent_mismatch, ProviderForced=true
//   - claude-sonnet-5-5 -> claude-opus-5-6 => IsDowngrade=false (upgrade)
func AssessDowngrade(fromModel, toModel, requestedModel string) DowngradeAssessment {
	from := strings.TrimSpace(fromModel)
	to := strings.TrimSpace(toModel)
	req := strings.TrimSpace(requestedModel)
	if to == "" || strings.EqualFold(to, "auto") || strings.HasPrefix(to, "<") {
		return DowngradeAssessment{}
	}

	// Check silent provider mismatch first: requested model vs actual served model.
	if req != "" && !strings.EqualFold(req, "auto") && !sameCanonicalModel(req, to) {
		reqParsed := strength.Parse(req, "")
		toParsed := strength.Parse(to, "")
		if d := compareModels(reqParsed, toParsed, true); d.IsDowngrade {
			if from == "" || sameCanonicalModel(from, req) {
				d.Kind = DowngradeSilentMismatch
			}
			d.ProviderForced = true
			d.Reason = fmt.Sprintf("requested %s but provider served weaker model %s (%s)", req, to, d.Reason)
			return d
		}
	}

	if from == "" || strings.EqualFold(from, "auto") || strings.HasPrefix(from, "<") {
		return DowngradeAssessment{}
	}
	if sameCanonicalModel(from, to) {
		return DowngradeAssessment{}
	}

	fromParsed := strength.Parse(from, "")
	toParsed := strength.Parse(to, "")
	d := compareModels(fromParsed, toParsed, false)
	if !d.IsDowngrade {
		return DowngradeAssessment{}
	}

	// Provider-forced heuristic:
	// 1. Requested model explicitly differs from served toModel (handled above or still matches fromModel).
	// 2. Same family dropping a major version (e.g. opus 5.6 -> opus 4.8): users almost never
	//    manually switch to an older major generation of the same tier mid-session; Anthropic's
	//    safety/capacity fallback does.
	if req != "" && sameCanonicalModel(req, from) && !sameCanonicalModel(req, to) {
		d.ProviderForced = true
	} else if d.Kind == DowngradeMajorVersion && fromParsed.Family == toParsed.Family {
		d.ProviderForced = true
	}
	return d
}

func compareModels(from, to strength.Model, fromRequested bool) DowngradeAssessment {
	if !from.Known() || !to.Known() {
		return DowngradeAssessment{}
	}
	fromTier := from.Tier()
	toTier := to.Tier()
	if toTier < fromTier {
		return DowngradeAssessment{
			IsDowngrade: true,
			Kind:        DowngradeTierDrop,
			Reason:      fmt.Sprintf("%s (tier %d) downgraded to %s (tier %d)", from.Name, fromTier, to.Name, toTier),
		}
	}
	if toTier > fromTier {
		return DowngradeAssessment{}
	}

	// Same tier: compare version within same family/provider lineage.
	if sameProviderLineage(from, to) && from.Major > 0 && to.Major > 0 {
		if to.Major < from.Major {
			return DowngradeAssessment{
				IsDowngrade:    true,
				Kind:           DowngradeMajorVersion,
				ProviderForced: fromRequested || from.Family == to.Family,
				Reason:         fmt.Sprintf("%s (%d.%d) downgraded to older major generation %s (%d.%d)", from.Name, from.Major, from.Minor, to.Name, to.Major, to.Minor),
			}
		}
		if to.Major == from.Major && to.Minor < from.Minor {
			return DowngradeAssessment{
				IsDowngrade:    true,
				Kind:           DowngradeMinorVersion,
				ProviderForced: fromRequested,
				Reason:         fmt.Sprintf("%s (%d.%d) downgraded to older version %s (%d.%d)", from.Name, from.Major, from.Minor, to.Name, to.Major, to.Minor),
			}
		}
		if to.Major > from.Major || (to.Major == from.Major && to.Minor > from.Minor) {
			return DowngradeAssessment{}
		}
	}

	// Same tier and version: check effort downgrade if both are explicit.
	if from.Effort != "" && to.Effort != "" {
		fi, ti := effortIndex(from.Effort), effortIndex(to.Effort)
		if fi >= 0 && ti >= 0 && ti < fi {
			return DowngradeAssessment{
				IsDowngrade:    true,
				Kind:           DowngradeEffortDrop,
				ProviderForced: fromRequested,
				Reason:         fmt.Sprintf("%s effort downgraded from %s to %s", to.Name, from.Effort, to.Effort),
			}
		}
	}
	return DowngradeAssessment{}
}

func sameProviderLineage(a, b strength.Model) bool {
	if a.Family == b.Family {
		return true
	}
	fa, fb := ProviderFamily(a.Name), ProviderFamily(b.Name)
	return fa != "" && fa == fb
}

func effortIndex(e string) int {
	for i, x := range strength.Efforts {
		if x == e {
			return i
		}
	}
	return -1
}

var bracketSuffixRE = lazyre.New(`\[[^\]]*\]$`)

func sameCanonicalModel(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.TrimSpace(bracketSuffixRE.ReplaceAllString(s, ""))
		return strength.StripProviderPrefixes(s)
	}
	return norm(a) == norm(b)
}

// ProviderFamily returns the canonical provider/model family name ("claude",
// "gemini", "gpt", "grok", "deepseek", "mistral", "muse", "qwen", "llama",
// or "") for a model or agent string.
func ProviderFamily(model string) string {
	low := strings.ToLower(strings.TrimSpace(model))
	if low == "" {
		return ""
	}
	switch {
	case strings.Contains(low, "claude") || strings.Contains(low, "anthropic") ||
		hasWord(low, "opus") || hasWord(low, "sonnet") || hasWord(low, "haiku") ||
		hasWord(low, "fable") || hasWord(low, "mythos"):
		return "claude"
	case strings.Contains(low, "gemini") || strings.Contains(low, "antigravity") ||
		hasWord(low, "neon") || hasWord(low, "carbon"):
		return "gemini"
	case strings.Contains(low, "deepseek"):
		return "deepseek"
	case strings.Contains(low, "grok") || strings.Contains(low, "xai"):
		return "grok"
	case strings.Contains(low, "mistral") || strings.Contains(low, "codestral") ||
		strings.Contains(low, "devstral") || strings.Contains(low, "mixtral"):
		return "mistral"
	case strings.Contains(low, "muse"):
		return "muse"
	case strings.Contains(low, "qwen"):
		return "qwen"
	case strings.Contains(low, "llama"):
		return "llama"
	case strings.Contains(low, "nemotron"):
		return "nemotron"
	case strings.Contains(low, "mimo"):
		return "mimo"
	case strings.Contains(low, "gpt") || strings.Contains(low, "codex") || strings.Contains(low, "openai") ||
		hasWord(low, "o1") || hasWord(low, "o3") || hasWord(low, "o4"):
		return "gpt"
	}
	return ""
}

// GatewayExcludePatterns returns OpenLLMs gateway exclude globs for the model's
// provider family, covering both council families and non-council open-weight
// families (qwen, llama, nemotron, mimo, mistral, muse) as well as Antigravity
// aliases so a model family never audits itself.
func GatewayExcludePatterns(model string) []string {
	switch ProviderFamily(model) {
	case "claude":
		return []string{"*claude*", "*anthropic*"}
	case "gemini":
		return []string{"*gemini*", "*antigravity*", "*neon*", "*carbon*"}
	case "gpt":
		return []string{"*gpt*", "*codex*", "*openai*"}
	case "deepseek":
		return []string{"*deepseek*"}
	case "grok":
		return []string{"*grok*", "*xai*"}
	case "mistral":
		return []string{"*mistral*", "*codestral*", "*devstral*", "*mixtral*"}
	case "muse":
		return []string{"*muse*"}
	case "qwen":
		return []string{"*qwen*"}
	case "llama":
		return []string{"*llama*"}
	case "nemotron":
		return []string{"*nemotron*"}
	case "mimo":
		return []string{"*mimo*"}
	default:
		return nil
	}
}

func hasWord(s, w string) bool {
	for start := 0; start <= len(s)-len(w); {
		i := strings.Index(s[start:], w)
		if i < 0 {
			return false
		}
		at := start + i
		beforeOK := at == 0 || !isAlnum(s[at-1])
		afterOK := at+len(w) == len(s) || !isAlnum(s[at+len(w)])
		if beforeOK && afterOK {
			return true
		}
		start = at + 1
	}
	return false
}

func isAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// PolicyDecision is the resolved action and target takeover model for a
// downgrade event under a UserPolicy.
type PolicyDecision struct {
	Matched       bool
	Action        string // observe, stop, takeover
	TakeoverModel string
	Reason        string
}

// EvaluatePolicy evaluates policy against a detected downgrade assessment.
func EvaluatePolicy(policy UserPolicy, fromModel, toModel string, assess DowngradeAssessment) PolicyDecision {
	if !assess.IsDowngrade {
		return PolicyDecision{}
	}
	if !policy.Enabled {
		return PolicyDecision{Matched: false, Action: ActionObserve, Reason: "policy disabled"}
	}

	// Check trigger sensitivity.
	switch policy.TriggerMode {
	case TriggerProviderOnly:
		if !assess.ProviderForced {
			return PolicyDecision{Matched: false, Action: ActionObserve, Reason: "not provider-forced"}
		}
	case TriggerMajorOrTier:
		if assess.Kind != DowngradeMajorVersion && assess.Kind != DowngradeTierDrop && assess.Kind != DowngradeSilentMismatch {
			return PolicyDecision{Matched: false, Action: ActionObserve, Reason: "minor/effort downgrade below trigger threshold"}
		}
	case TriggerAnyDowngrade:
		// Matches all downgrade kinds.
	default:
		if assess.Kind != DowngradeMajorVersion && assess.Kind != DowngradeTierDrop && assess.Kind != DowngradeSilentMismatch {
			return PolicyDecision{Matched: false, Action: ActionObserve, Reason: "below default major_or_tier trigger"}
		}
	}

	action := policy.Action
	if action == "" {
		action = ActionObserve
	}
	target := strings.TrimSpace(policy.DefaultTakeoverModel)
	if target == "" {
		target = DefaultTakeoverModel
	}

	// Evaluate ordered custom rules (first match wins).
	for _, r := range policy.Rules {
		if matchModelPattern(r.FromPattern, fromModel) &&
			(strings.TrimSpace(r.ToPattern) == "" || matchModelPattern(r.ToPattern, toModel)) {
			if strings.TrimSpace(r.Action) != "" {
				action = strings.TrimSpace(r.Action)
			}
			if strings.TrimSpace(r.TakeoverModel) != "" {
				target = strings.TrimSpace(r.TakeoverModel)
			}
			return PolicyDecision{
				Matched:       true,
				Action:        action,
				TakeoverModel: target,
				Reason:        fmt.Sprintf("matched rule %q -> %s", r.FromPattern, target),
			}
		}
	}

	return PolicyDecision{
		Matched:       true,
		Action:        action,
		TakeoverModel: target,
		Reason:        assess.Reason,
	}
}

func matchModelPattern(pattern, model string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	m := strings.ToLower(strings.TrimSpace(model))
	if p == "" || p == "*" {
		return true
	}
	if m == "" {
		return false
	}
	if strings.ContainsAny(p, "*?[") {
		if ok, err := path.Match(p, m); err == nil && ok {
			return true
		}
		if ok, err := path.Match(p, strength.StripProviderPrefixes(m)); err == nil && ok {
			return true
		}
		return false
	}
	return m == p || strings.Contains(m, p)
}
