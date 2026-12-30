package kernel

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Kinds of text Waypoint types into a session.
const (
	TypedReview   = "review"
	TypedCompact  = "compact"
	TypedKeepWarm = "keep_warm"
	TypedMessage  = "message"
	TypedInbox    = "inbox"
	TypedKickoff  = "kickoff"
	TypedStart    = "start"
	TypedExit     = "exit"
)

// typedKinds is the one table of who owns the words of each kind of text
// Waypoint types: true carries a person's words (a message or decision a
// person wrote, or the text a session was started with, which a person may
// have composed), false is Waypoint's own. A kind not in it is read as a
// person's, so a new kind has to be put here to count as Waypoint's.
var typedKinds = map[string]bool{
	TypedReview:   false,
	TypedCompact:  false,
	TypedKeepWarm: false,
	TypedKickoff:  false,
	TypedExit:     false,
	TypedMessage:  true,
	TypedInbox:    true,
	TypedStart:    true,
}

// TypedCarriesPerson: Waypoint typed it, but the words are a person's.
func TypedCarriesPerson(kind string) bool {
	carries, known := typedKinds[kind]
	return kind != "" && (carries || !known)
}

// TypedWaypointAlone: Waypoint typed it and no person's words are in it.
func TypedWaypointAlone(kind string) bool {
	carries, known := typedKinds[kind]
	return known && !carries
}

var (
	pastedOpenRE    = lazyre.New(`^<pasted_content(\s[^>\n]*)?>`)
	pastedIDRE      = lazyre.New(`\bid="([^"]*)"`)
	pastedTagsRE    = lazyre.New(`</?pasted_content(?:\s[^>\n]*)?>`)
	pasteOpen       = lazyre.New(`^<pasted_content(?:\s[^>]*)?>`)
	pasteEnd        = lazyre.New(`</pasted_content(?:\s[^>]*)?>$`)
	t3UserRequestRE = lazyre.New(`^(?:<t3_code_instructions>.*?</t3_code_instructions>\s*)?<user_request>(.*?)</user_request>(?:\s*<runtime_info>.*?</runtime_info>)?$`)
	ansiSeq         = lazyre.New("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[ -/]*[0-~]?)")
	ansiEscape      = "\x1b"
)

// UnwrapPasted is the text a prompt that is one paste holds.
func UnwrapPasted(prompt string) string {
	if inner, ok := UnwrapPastedCheck(prompt); ok {
		return inner
	}
	return prompt
}

// UnwrapPastedCheck is the one unwrapper: UnwrapPasted, PasteText and
// NormalisePrompt all go through it.
func UnwrapPastedCheck(text string) (inner string, ok bool) {
	p := strings.TrimSpace(text)
	open := pastedOpenRE.FindStringSubmatch(p)
	if open == nil {
		return "", false
	}
	if id := pastedIDRE.FindStringSubmatch(open[1]); id != nil {
		if end := `</pasted_content id="` + id[1] + `">`; strings.HasSuffix(p, end) {
			if len(p) < len(open[0])+len(end) || strings.Count(p, end) != 1 {
				return "", false
			}
			return strings.TrimSpace(p[len(open[0]) : len(p)-len(end)]), true
		}
	}
	const end = "</pasted_content>"
	if !strings.HasSuffix(p, end) {
		return "", false
	}
	depth := 0
	for _, loc := range pastedTagsRE.FindAllStringIndex(p, -1) {
		if p[loc[0]+1] == '/' {
			depth--
		} else {
			depth++
		}
		if depth <= 0 && loc[1] != len(p) {
			return "", false
		}
	}
	if depth != 0 || len(p) < len(open[0])+len(end) {
		return "", false
	}
	return strings.TrimSpace(p[len(open[0]) : len(p)-len(end)]), true
}

// PasteText is a stored prompt's text for reading its marks: rows written
// before WP-1562 kept Claude Code's wrapper, in an excerpt that may have
// lost its closing tag, so an opening tag alone is dropped too.
func PasteText(prompt string) string {
	p := strings.TrimSpace(UnwrapPasted(prompt))
	if open := pastedOpenRE.FindString(p); open != "" && !strings.Contains(p, "</pasted_content") {
		return strings.TrimSpace(p[len(open):])
	}
	return p
}

// NormalisePrompt is a prompt as Waypoint compares it, the one function both
// sides use (recording what is typed, and recognising what a hook reports),
// so they can't disagree: paste wrappers round the whole text (every layer)
// are removed, escape sequences (CSI, OSC, bracketed-paste markers), byte
// order marks and every other format character (Unicode Cf, zero-width
// ones among them) are dropped, invalid UTF-8 becomes a space, every run of
// whitespace becomes one space, and the ends are trimmed. Idempotent.
func NormalisePrompt(text string) string {
	for {
		n := normalisePromptOnce(text)
		if n == text {
			return n
		}
		text = n
	}
}

func normalisePromptOnce(text string) string {
	if !utf8.ValidString(text) {
		var b strings.Builder
		for i := 0; i < len(text); {
			r, size := utf8.DecodeRuneInString(text[i:])
			if r == utf8.RuneError && size == 1 {
				b.WriteByte(' ')
			} else {
				b.WriteString(text[i : i+size])
			}
			i += size
		}
		text = b.String()
	}
	text = ansiSeq.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, ansiEscape, "")
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	for {
		inner, ok := UnwrapPastedCheck(text)
		if !ok {
			return text
		}
		text = inner
	}
}

// PromptSum is the SHA-256 (hex) of a prompt's whole normalised text; "" for
// text that normalises to nothing.
func PromptSum(text string) string {
	n := NormalisePrompt(text)
	if n == "" {
		return ""
	}
	h := sha256.Sum256([]byte(n))
	return hex.EncodeToString(h[:])
}

// PromptSums are the digests a prompt may be recorded under: its own
// (PromptSum) first, then those of the text with its paste wrappers taken
// off layer by layer without checking that they balance, plus the inner
// <user_request> body when wrapped by T3 Code.
func PromptSums(text string) []string {
	n := NormalisePrompt(text)
	if n == "" {
		return nil
	}
	sum := func(x string) string { h := sha256.Sum256([]byte(x)); return hex.EncodeToString(h[:]) }
	out := []string{sum(n)}
	addPasted := func(start string) {
		for cur := start; ; {
			open, end := pasteOpen.FindString(cur), pasteEnd.FindStringIndex(cur)
			if open == "" || end == nil || end[0] < len(open) {
				return
			}
			cur = NormalisePrompt(cur[len(open):end[0]])
			if cur == "" {
				return
			}
			if x := sum(cur); !slices.Contains(out, x) {
				out = append(out, x)
			}
		}
	}
	addPasted(n)
	if m := t3UserRequestRE.FindStringSubmatch(n); len(m) == 2 {
		if inner := NormalisePrompt(m[1]); inner != "" {
			if x := sum(inner); !slices.Contains(out, x) {
				out = append(out, x)
			}
			addPasted(inner)
		}
	}
	return out
}
