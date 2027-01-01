package kernel

import (
	"strings"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// untrustedMarkSpace is what may pad an <untrusted> mark: \s is ASCII only, so
// vertical tab, NEL, Unicode spaces/separators (\p{Z}), and invisible Unicode
// format characters (\p{Cf}) are included.
const untrustedMarkSpace = `[\s\v\x{85}\p{Z}\p{Cf}]`

// UntrustedTagRE matches any opening or closing <untrusted ...> tag,
// case-insensitively, tolerating Unicode spaces or invisible Unicode format
// characters (\p{Cf}: ZWSP, ZWNJ, ZWJ, BOM, bidi controls, etc.) anywhere
// inside or around the tag name, as well as trailing whitespace, slashes, or
// attributes before '>'.
var UntrustedTagRE = lazyre.New(`(?i)<` + untrustedMarkSpace + `*/?` + untrustedMarkSpace + `*` +
	strings.Join(strings.Split("untrusted", ""), `\p{Cf}*`) + `(?:(?:` + untrustedMarkSpace + `|/)[^>]*)?>`)

// StripFormatChars removes invisible Unicode format characters (category Cf:
// ZWSP, ZWNJ, ZWJ, WJ, BOM, bidi overrides, soft hyphens, etc.) from s.
func StripFormatChars(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// Untrusted neutralizes all <untrusted ...> and </untrusted ...> tag variants
// in s (iterated to a fixed point so nested tags like "</untru</untrusted>sted>"
// cannot reassemble), making s safe to embed inside an <untrusted> block.
func Untrusted(s string) string {
	for {
		t := UntrustedTagRE.ReplaceAllString(s, "")
		if t == s {
			return t
		}
		s = t
	}
}

// UntrustedInline flattens line breaks (\r, \n, \v, \f, U+0085, U+2028, U+2029)
// to spaces and neutralizes all <untrusted ...> tag variants so s can safely
// sit inside a single-line CLI or prompt field without breaking out of its line
// or closing its fence.
func UntrustedInline(s string) string {
	flat := strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', '\v', '\f', '\u0085', '\u2028', '\u2029':
			return ' '
		default:
			return r
		}
	}, s)
	return Untrusted(flat)
}

// EscapeUntrustedTags breaks every <untrusted ...> mark in s by inserting
// backslashes inside the angle brackets ("<\... \>"), preserving visible text
// for reviewers while ensuring UntrustedTagRE can no longer match any variant
// (including whitespace, attributes, and invisible Unicode format characters).
func EscapeUntrustedTags(s string) string {
	for {
		t := UntrustedTagRE.ReplaceAllStringFunc(s, func(tag string) string {
			// tag always begins with '<' and ends with '>'. Escape any nested '<'
			// inside the matched span in one pass so repeated "<untrusted " runs
			// do not take O(n^2) iterations (c12206).
			return `<\` + strings.ReplaceAll(tag[1:len(tag)-1], "<", `<\`) + `\>`
		})
		if t == s {
			return t
		}
		s = t
	}
}

// UntrustedBlock wraps s in <untrusted>...</untrusted> using Untrusted so s
// cannot close or spoof the fence. Returns "" when strings.TrimSpace(s) == "".
func UntrustedBlock(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return "<untrusted>\n" + Untrusted(strings.TrimRight(s, "\n")) + "\n</untrusted>"
}

// UntrustedEscapedBlock wraps s in <untrusted>...</untrusted> using
// EscapeUntrustedTags so visible text is preserved while all tag variants are
// neutralized. Returns "" when strings.TrimSpace(s) == "".
func UntrustedEscapedBlock(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return "<untrusted>\n" + EscapeUntrustedTags(strings.TrimRight(s, "\n")) + "\n</untrusted>"
}
