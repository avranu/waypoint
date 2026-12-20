package kernel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Excerpt collapses s's whitespace and cuts it to n characters, ending in
// an ellipsis when it was longer. An n of 0 or less gives "".
func Excerpt(s string, n int) string {
	if n <= 0 {
		return ""
	}
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// TruncateBytes cuts s to at most n bytes without splitting a character,
// ending in an ellipsis when it was longer. It gives "" when s is longer
// than n and n can't hold the ellipsis.
func TruncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - len("…")
	if cut < 0 {
		return ""
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// ClipRunes cuts s to n runes, with an ellipsis. An n of 0 or less gives "".
func ClipRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// ShortSHA is the first 7 characters of a commit SHA, or all of it when shorter.
func ShortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// SameSHA: one is the other, or its abbreviation.
func SameSHA(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = strings.ToLower(a), strings.ToLower(b)
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// PluralS is the "s" that follows a noun counted n, and "" when n is 1.
func PluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// CountNoun is n with its noun, "1 run" or "3 runs"; the plural just adds an s.
func CountNoun(n int, one string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", one)
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// Itoa64 is n in base 10.
func Itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// MarkdownFence is a backtick fence for a Markdown code block holding
// content: longer than any run of backticks in it, and at least three, so
// nothing in content can close the block early and be read as the text
// around it (audit #1100.4).
func MarkdownFence(content string) string {
	longest, run := 0, 0
	for _, r := range content {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

// JSONObjects returns every complete top-level JSON object in text, in order,
// ignoring surrounding prose and code fences. Objects nested inside another
// valid object are not listed separately (WP-2566, WP-2617).
func JSONObjects(text string) [][]byte {
	var all [][]byte
	for i := 0; i < len(text); {
		j := strings.IndexByte(text[i:], '{')
		if j < 0 {
			break
		}
		i += j
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			i++
			continue
		}
		all = append(all, raw)
		off := int(dec.InputOffset())
		if off <= 0 {
			off = 1
		}
		i += off
	}
	return all
}

// LastJSONObject returns the last top-level JSON object in text that contains
// every listed key with a non-null value (or the last object when no keys are
// specified), or nil when none matches (WP-2566, WP-2617).
func LastJSONObject(text string, keys ...string) []byte {
	all := JSONObjects(text)
	for i := len(all) - 1; i >= 0; i-- {
		if len(keys) == 0 {
			return all[i]
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal(all[i], &doc) != nil {
			continue
		}
		has := true
		for _, key := range keys {
			v, ok := doc[key]
			if !ok || string(bytes.TrimSpace(v)) == "null" {
				has = false
				break
			}
		}
		if has {
			return all[i]
		}
	}
	return nil
}
