package strength

import (
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	// bedrockClaudePrefixRE matches AWS Bedrock Claude deployment prefixes
	// ("anthropic." or "<region>.anthropic.") ahead of "claude-". Restricting
	// to Bedrock's "anthropic." namespace prevents third-party distilled models
	// (e.g. "qwen3.claude-opus-5-7-distilled") from spoofing Anthropic IDs.
	bedrockClaudePrefixRE = lazyre.New(`^(?:(?:us|eu|ap|apac|au|ca|jp|cn|global|us-gov)(?:-[a-z0-9-]+)?\.)?anthropic\.(claude-.+)$`)
	bedrockVersionRE      = lazyre.New(`-v\d+:\d+$`)
)

// StripBedrockClaude removes a Bedrock Claude deployment prefix ("anthropic."
// or "<region>.anthropic.") and optional trailing Bedrock version tag
// ("-v1:0") from a single model segment (already stripped of slash provider
// prefixes). Non-Bedrock strings are returned unchanged.
func StripBedrockClaude(id string) string {
	s := strings.TrimSpace(id)
	if m := bedrockClaudePrefixRE.FindStringSubmatch(strings.ToLower(s)); m != nil {
		s = s[len(s)-len(m[1]):]
	}
	return bedrockVersionRE.ReplaceAllString(s, "")
}

// NormalizeClaudeDots maps Claude's dot version spelling ("claude-opus-5.6")
// to Anthropic's canonical dash spelling ("claude-opus-5-6") so gateway,
// runner, trust, alias, and price paths share one identity. Any slash provider
// prefix and any trailing variant/snapshot suffix starting with ':', '@', or
// '[' are preserved.
func NormalizeClaudeDots(model string) string {
	s := strings.TrimSpace(model)
	prefix, tail := "", s
	if i := strings.LastIndex(s, "/"); i >= 0 {
		prefix, tail = s[:i+1], s[i+1:]
	}
	if !strings.HasPrefix(strings.ToLower(tail), "claude-") {
		return s
	}
	base, suffix := tail, ""
	if i := strings.IndexAny(tail, ":@["); i >= 0 {
		base, suffix = tail[:i], tail[i:]
	}
	return prefix + strings.ReplaceAll(base, ".", "-") + suffix
}
