// Package prtitle holds pure helpers for deriving human-readable pull request
// titles from branch names, ship messages, and commit subjects (WP-2286).
package prtitle

import (
	"strings"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// MaxRunes caps derived pull request titles comfortably below forge title limits.
const MaxRunes = 200

// IsOpaqueBranch reports whether branch is a generated or non-descriptive
// branch name (such as t3/<hex>, a pure hex/numeric hash or UUID, worktree-*,
// or agent-*) that should not be turned into a pull request title (WP-2286).
func IsOpaqueBranch(branch string) bool {
	b := strings.TrimSpace(branch)
	b = strings.TrimPrefix(b, "refs/heads/")
	b = strings.TrimPrefix(b, "origin/")
	if b == "" {
		return true
	}
	lower := strings.ToLower(b)
	slash := strings.LastIndex(lower, "/")
	leaf := lower[slash+1:]
	if leaf == "" {
		return true
	}
	hasAlnum := false
	for _, r := range leaf {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlnum = true
			break
		}
	}
	if !hasAlnum {
		return true
	}
	// Root-level generated worktree-* / agent-* branches (no slash prefix):
	// e.g. worktree-abc123, worktree-wp-12, worktree-agent-a1b2c3d4, agent-a1b2c3d4.
	// Slashed branches with descriptive leaves (e.g. feat/agent-dashboard,
	// fix/worktree-cleanup, agent-queue/fix-starvation) are not flagged unless
	// their leaf suffix is generated/ID-like (e.g. claude/agent-a1b2c3d4).
	if slash < 0 {
		if strings.HasPrefix(lower, "worktree-") || strings.HasPrefix(lower, "agent-") {
			return true
		}
	} else {
		if rest, ok := strings.CutPrefix(leaf, "worktree-"); ok {
			rest = strings.TrimPrefix(rest, "agent-")
			if isGeneratedSuffix(rest) {
				return true
			}
		}
		if rest, ok := strings.CutPrefix(leaf, "agent-"); ok {
			if isGeneratedSuffix(rest) {
				return true
			}
		}
	}
	// T3 generated branches: t3/<hex>, t3/<hex-uuid>, or t3-1f5b7da3-...
	if rest, ok := strings.CutPrefix(lower, "t3/"); ok {
		rest = strings.TrimPrefix(rest, "t3-")
		if isGeneratedSuffix(rest) {
			return true
		}
	}
	if rest, ok := strings.CutPrefix(leaf, "t3-"); ok {
		if isGeneratedSuffix(rest) {
			return true
		}
	}
	if isAllDigits(leaf) {
		return true
	}
	// Pure hex leaf: 8+ chars always (e.g. 89eb73d0, deadbeef), or 6-7 chars
	// with at least one digit (avoids English words like "facade", "decade").
	if isPureHex(leaf) {
		if len(leaf) >= 8 || (len(leaf) >= 6 && hasDigit(leaf)) {
			return true
		}
	}
	// Hyphen/underscore-separated hex segments (e.g. UUIDs, t3 worktree IDs):
	// require at least one digit and >= 8 hex chars total.
	if isHexishToken(leaf, 8, true) && segmentsLookGenerated(leaf) {
		return true
	}
	// Generated name ending in a mixed letter+digit hex token, e.g.
	// claude/happy-turing-1a2b3c or codex/task-1a2b3c.
	if i := strings.LastIndexAny(leaf, "-_"); i >= 0 {
		last := leaf[i+1:]
		if len(last) >= 6 && isPureHex(last) && hasDigit(last) && !isAllDigits(last) {
			return true
		}
	}
	return false
}

// segmentsLookGenerated reports whether every -/_ separated segment of a
// hexish leaf is a digit run or a hex token of >= 4 chars, with at least one
// such hex token containing a digit (so "add-cafe-2" stays descriptive).
func segmentsLookGenerated(leaf string) bool {
	anyDigitHex := false
	for _, seg := range strings.FieldsFunc(leaf, func(r rune) bool { return r == '-' || r == '_' }) {
		switch {
		case isAllDigits(seg):
		case len(seg) >= 4 && isPureHex(seg):
			if hasDigit(seg) {
				anyDigitHex = true
			}
		default:
			return false
		}
	}
	return anyDigitHex
}

// isGeneratedSuffix matches a generated ID-like suffix after a prefix such as
// t3/, t3-, or a namespaced worktree-/agent- leaf: pure digits, a single
// pure-hex token of >= 4 chars (e.g. 89eb73d0, deadbeef, abcd), or
// hyphen/underscore-separated hex segments of >= 4 hex chars containing at
// least one digit (e.g. 1f5b7da3-92fda71c, 89eb73d0-2), excluding hyphenated
// English phrases made of a-f letters like "add-fee".
func isGeneratedSuffix(s string) bool {
	if isAllDigits(s) {
		return true
	}
	if isPureHex(s) && len(s) >= 4 {
		return true
	}
	return isHexishToken(s, 4, true)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPureHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func hasDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

// isHexishToken reports whether s consists exclusively of hex characters and
// '-'/'_' separators, with at least minHex hex characters (and at least one
// digit when requireDigit is true).
func isHexishToken(s string, minHex int, requireDigit bool) bool {
	if s == "" {
		return false
	}
	hexCount := 0
	digit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hexCount++
			digit = true
		case c >= 'a' && c <= 'f':
			hexCount++
		case c == '-' || c == '_':
		default:
			return false
		}
	}
	if hexCount < minHex {
		return false
	}
	if requireDigit && !digit {
		return false
	}
	return true
}

// HumanBranch turns a descriptive branch name into a sentence-case title.
func HumanBranch(b string) string {
	b = strings.TrimSpace(b)
	b = b[strings.LastIndex(b, "/")+1:]
	b = strings.Join(strings.Fields(strings.NewReplacer("-", " ", "_", " ").Replace(b)), " ")
	if b == "" {
		return "Changes"
	}
	r := []rune(b)
	return strings.ToUpper(string(r[:1])) + string(r[1:])
}

// FirstTitleLine returns the first non-empty line of s, collapsed to a single
// line and capped to MaxRunes for pull request titles.
func FirstTitleLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return kernel.Excerpt(line, MaxRunes)
		}
	}
	return ""
}

// IsMergeCommitSubject reports whether subject looks like a git-generated merge
// commit subject (rather than a regular feature commit such as "Merge configs").
func IsMergeCommitSubject(subject string) bool {
	low := strings.ToLower(strings.TrimSpace(subject))
	for _, p := range []string{
		"merge branch ",
		"merge remote-tracking branch ",
		"merge pull request ",
		"merge tag ",
		"merge commit ",
		"merge '",
		`merge "`,
		"merged in ",
	} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

// IsNoiseCommitSubject reports whether subject is an automated merge or
// placeholder commit message that should be skipped when choosing a PR title
// if a more descriptive commit exists.
func IsNoiseCommitSubject(subject string) bool {
	s := strings.TrimSpace(subject)
	if s == "" || IsMergeCommitSubject(s) {
		return true
	}
	low := strings.ToLower(s)
	if low == "wip" || low == "wip:" || strings.HasPrefix(low, "fixup!") || strings.HasPrefix(low, "squash!") {
		return true
	}
	return false
}

// FirstCommitTitle returns the first meaningful non-merge commit subject from
// commit messages (oldest first, as stored in PRBodyInputs.Commits), falling
// back to the first placeholder subject if there is nothing better. A merge
// subject is never returned: it is "" when all commits are merges.
func FirstCommitTitle(commits []string) string {
	fallback := ""
	for _, cm := range commits {
		subj := FirstTitleLine(cm)
		if subj == "" || IsMergeCommitSubject(subj) {
			continue
		}
		if fallback == "" {
			fallback = subj
		}
		if !IsNoiseCommitSubject(subj) {
			return subj
		}
	}
	return fallback
}
