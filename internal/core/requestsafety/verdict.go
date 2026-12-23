package requestsafety

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Retry backoff bounds for failed request safety screens.
const (
	RetryBase = 5 * time.Minute
	RetryCap  = 24 * time.Hour
)

// CleanFlags deduplicates flags after trimming whitespace, ordering known flags
// in canonical Flags order and keeping any unknown flags last (clipped to 30
// runes).
func CleanFlags(flags []string) []string {
	seen := make(map[string]bool, len(flags))
	var other []string
	for _, raw := range flags {
		f := strings.TrimSpace(raw)
		if f == "" {
			continue
		}
		if slices.Contains(Flags, f) {
			seen[f] = true
			continue
		}
		clipped := clipRunes(f, 30)
		if !slices.Contains(other, clipped) {
			other = append(other, clipped)
		}
	}
	var out []string
	for _, f := range Flags {
		if seen[f] {
			out = append(out, f)
		}
	}
	return append(out, other...)
}

// Decide combines deterministic rule hits and the model's structured answer
// into an advisory Assessment. Unlike task_safety (which skips install/web
// because the runtime guard punts them to human requests), every flag and
// every rule hit produces VerdictFlagged on a human request because there is
// no second guard after a human clicks Approve or Run — and the notice is
// purely advisory.
//
// When the model returned no flags, its reason is ignored so benign or
// prompt-steered model prose never overrides deterministic rule hits.
func Decide(rules []string, ans ModelAnswer, model string, now time.Time, contentHash string) Assessment {
	flags := CleanFlags(ans.Flags)
	verdict := VerdictClear
	if len(rules) > 0 || len(flags) > 0 {
		verdict = VerdictFlagged
	}
	var reason string
	if len(flags) > 0 {
		reason = clipRunes(strings.Join(strings.Fields(ans.Reason), " "), 300)
	}
	if verdict == VerdictFlagged && reason == "" {
		if len(rules) > 0 {
			reason = clipRunes(strings.Join(rules, "; "), 300)
		} else {
			reason = "flagged " + strings.Join(flags, ", ")
		}
	}
	return Assessment{
		Verdict:     verdict,
		Flags:       flags,
		Rules:       rules,
		Reason:      reason,
		Model:       model,
		ContentHash: contentHash,
		At:          now,
		Current:     true,
	}
}

// DecideForInput combines deterministic rule hits and the model's structured
// answer into an advisory Assessment, suppressing pure-prose action/question
// noise (WP-2715): when a human-only action or question request has no
// technical payloads (no Cells, Files, Tool, or EnvRead), no deterministic
// rule hits, and the model raised only web and/or other_hosts, those noise
// flags are cleared so the user is not shown a tautological notice. High-
// consequence flags (secrets, destructive, production, weaken_controls,
// remote_code, system, install, other_repos, injection) and any request with
// technical payloads or rule hits are always preserved.
//
// Callers scoring model quality via AssessAnswer should pass the raw
// ModelAnswer to AssessAnswer so suppressed prose_action_noise is still
// recorded as a false positive.
func DecideForInput(in Input, rules []string, ans ModelAnswer, model string, now time.Time, contentHash string) Assessment {
	if len(rules) == 0 && IsPureProseRequest(in) && isOnlyProseNoiseFlags(CleanFlags(ans.Flags)) {
		ans = ModelAnswer{}
	}
	return Decide(rules, ans, model, now, contentHash)
}

// RetryBackoff returns how long a failed request safety screen waits before
// the next retry attempt: 5m, doubling up to 24h.
func RetryBackoff(attempts int) time.Duration {
	if attempts <= 0 {
		return 0
	}
	return min(time.Duration(1<<min(attempts-1, 20))*RetryBase, RetryCap)
}

// clipRunes returns s shortened to at most n runes with a trailing ellipsis when
// clipped.
func clipRunes(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for range n - 1 {
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return s[:i] + "…"
}

// truncateBytes returns s shortened to at most n bytes on a UTF-8 rune
// boundary.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
