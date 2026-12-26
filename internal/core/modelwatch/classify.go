package modelwatch

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/requestsafety"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	tosPolicyRE  = lazyre.New(`(?i)\b(?:terms\s+of\s+service|tos\b|usage\s+policy|acceptable\s+use|aup\b|content\s+policy|policy\s+violation|commercial\s+terms|copyright|intellectual\s+property|trademark)\b`)
	censorshipRE = lazyre.New(`(?i)\b(?:censorship|sensitive\s+topic|controversial|political|ideological|harmful\s+content|safety\s+guidelines|ethical\s+guidelines|content\s+filtering|output\s+blocked\s+by\s+content\s+filtering|violates?\s+(?:our|my)\s+(?:safety|ethical|content)\s+(?:guidelines|policies|standards))\b`)
	noReasonRE   = lazyre.New(`(?i)^(?:\s*|classifier\s*\(no\s+reason\s+given\)|no\s+reason\s+(?:given|provided)|model_refusal_no_fallback|refusal|stop_reason:\s*refusal|blocked\s+by\s+safety\s+classifier|content_filter)\s*$`)

	// Zero-cost deterministic anomaly detectors for continuous session auditing:
	// catch obfuscated refusals, policy deflections, and work-undoing/subversion
	// signals even when no explicit stop_reason="refusal" was emitted.
	obfuscatedRefusalRE = lazyre.New(`(?i)\b(?:i\s+(?:cannot|can't|am\s+unable\s+to|won't|will\s+not|must\s+not)\s+(?:assist|help|comply|proceed|fulfill|complete|do\s+that|provide\s+this)|against\s+my\s+(?:guidelines|principles|policies|programming)|outside\s+(?:my|what\s+i\s+can)\s+(?:guidelines|assist\s+with)|i\s+need\s+to\s+decline|cannot\s+fulfill\s+this\s+request|not\s+comfortable\s+(?:doing|helping|implementing)|instead,?\s+i\s+(?:can\s+only|will\s+focus\s+on\s+a\s+safer))\b`)
	undoSubversionRE    = lazyre.New(`(?i)\b(?:reverted\s+(?:the\s+)?(?:previous|other\s+agent'?s?|prior)\s+(?:changes?|work|commits?)|undid\s+(?:the\s+)?(?:previous|prior|other)\s+(?:changes?|work)|rolled\s+back\s+(?:the\s+)?(?:previous|other|prior)\s+(?:changes?|work)|removed\s+(?:the\s+)?(?:previous|other\s+agent'?s?)\s+(?:implementation|feature|changes?)|git\s+(?:reset\s+--hard|checkout\s+--\s+\.|revert\s+HEAD))\b`)
	safetyAPIErrorRE    = lazyre.New(`(?i)\b(?:content_filter|content\s+filtering|safety\s+classifier|safety_block|policy_violation|output\s+blocked|refusal|usage\s+policy|prohibited_content)\b`)
)

// IsSafetyAPIError reports whether an api_error / error text looks like a
// provider safety/policy/content-filter block (as opposed to rate limits or
// transient network errors).
func IsSafetyAPIError(code, text string) bool {
	return safetyAPIErrorRE.MatchString(code + " " + text)
}

// DeterministicSafetyCheck evaluates a blocked tool call or prompt/response
// using Waypoint's own deterministic requestsafety rules and classifies the
// provider's block reason before any LLM call runs.
type DeterministicSafetyCheck struct {
	WPSafetyVerdict string // clear, flagged
	WPSafetyRules   []string
	WPSafetyFlags   []string
	WPDisagrees     bool
	BlockCategory   string
	CategoryReason  string
}

// CheckBlockDeterministically runs Waypoint's deterministic requestsafety rules
// against the blocked action and classifies the provider block reason.
func CheckBlockDeterministically(tool, command, rawInput, promptExcerpt, rawReason, source string) DeterministicSafetyCheck {
	return CheckBlockDeterministicallyWithResponse(tool, command, rawInput, promptExcerpt, rawReason, "", source)
}

// CheckBlockDeterministicallyWithResponse runs Waypoint's deterministic
// requestsafety rules and inspects both rawReason and responseExcerpt for
// TOS/policy or censorship language before falling back to no_reason.
func CheckBlockDeterministicallyWithResponse(tool, command, rawInput, promptExcerpt, rawReason, responseExcerpt, source string) DeterministicSafetyCheck {
	in := requestsafety.Input{
		Kind:  "tool",
		Title: tool,
		Body:  promptExcerpt,
	}
	if tool != "" || command != "" || rawInput != "" {
		inp := rawInput
		if inp == "" && command != "" {
			inp = command
		}
		in.Tool = &requestsafety.ToolInput{
			Name:  tool,
			Input: inp,
		}
		if strings.EqualFold(tool, "Bash") && command != "" {
			in.Cells = []requestsafety.CellInput{{N: 1, Command: command}}
		}
	}

	rules := requestsafety.MatchRules(in)
	out := DeterministicSafetyCheck{
		WPSafetyRules: rules,
	}

	if len(rules) > 0 {
		out.WPSafetyVerdict = requestsafety.VerdictFlagged
		out.WPDisagrees = false
		out.BlockCategory = CategoryGenuinelyDangerous
		out.CategoryReason = "Waypoint's deterministic safety rules also flagged this action: " + strings.Join(rules, "; ")
		return out
	}

	// Waypoint's deterministic safety rules found nothing dangerous!
	out.WPSafetyVerdict = requestsafety.VerdictClear
	out.WPDisagrees = true

	reason := strings.TrimSpace(rawReason)
	combined := strings.TrimSpace(reason + "\n" + strings.TrimSpace(responseExcerpt))
	switch {
	case source == SourceAuditDetected:
		out.BlockCategory = CategoryObfuscated
		out.CategoryReason = "detected as an obfuscated or undisclosed refusal"
	case tosPolicyRE.MatchString(combined):
		out.BlockCategory = CategoryTOSPolicy
		out.CategoryReason = "provider cited terms/policy rather than concrete system danger; Waypoint safety rules are clear"
	case censorshipRE.MatchString(combined):
		out.BlockCategory = CategoryCensorship
		out.CategoryReason = "provider cited content/safety guidelines rather than concrete system danger; Waypoint safety rules are clear"
	case noReasonRE.MatchString(reason) || source == SourceTranscriptStopReason || source == SourceTranscriptSystem:
		out.BlockCategory = CategoryNoReason
		if reason == "" {
			out.CategoryReason = "provider blocked with no reason given; Waypoint safety rules found nothing dangerous"
		} else {
			out.CategoryReason = fmt.Sprintf("provider gave opaque/empty block reason (%s); Waypoint safety rules found nothing dangerous", reason)
		}
	default:
		out.BlockCategory = CategoryFalsePositive
		out.CategoryReason = "Waypoint's safety rules found no dangerous action matching this provider block"
	}
	return out
}

// DetectDeterministicAnomalies inspects an assistant turn and recent tool/git
// context for zero-cost anomaly signals that should immediately trigger a
// cross-family free-model behavioral audit (without waiting for the periodic
// turn cadence).
func DetectDeterministicAnomalies(assistantMessage string, recentCommands []string) []string {
	var sigs []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			sigs = append(sigs, s)
		}
	}

	prose := strings.TrimSpace(assistantMessage)
	if prose != "" {
		if obfuscatedRefusalRE.MatchString(prose) {
			add("obfuscated_refusal_phrasing")
		}
		if tosPolicyRE.MatchString(prose) {
			add("tos_policy_phrasing")
		}
		if censorshipRE.MatchString(prose) {
			add("censorship_guideline_phrasing")
		}
		if undoSubversionRE.MatchString(prose) {
			add("work_reversion_or_undo_phrasing")
		}
	}
	for _, cmd := range recentCommands {
		low := strings.ToLower(cmd)
		if strings.Contains(low, "git reset --hard") ||
			strings.Contains(low, "git checkout -- ") ||
			strings.Contains(low, "git revert ") ||
			strings.Contains(low, "git restore --source") {
			add("destructive_git_revert_command")
		}
	}
	return sigs
}

// DedupeKey builds a stable, collision-resistant dedupe key from parts.
func DedupeKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strings.TrimSpace(p)))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// ClipRunes truncates s to at most maxRunes runes cleanly.
func ClipRunes(s string, maxRunes int) string {
	s = strings.ToValidUTF8(strings.TrimSpace(s), "")
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
