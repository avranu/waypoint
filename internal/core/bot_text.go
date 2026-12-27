package core

import (
	"fmt"
	"html"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	// dropSectionRE names a collapsible section with nothing to act on, or
	// one that repeats the finding.
	dropSectionRE = lazyre.New(`(?i)^\W*(prompt for (all review comments with )?ai agents|committable suggestion|(recent )?review info|review details|` +
		`run configuration|commits|files (selected|ignored|not processed)|analysis chain|additional comments|tips|finishing touches|` +
		`generate unit tests|pre-merge checks|passed checks|full details|walkthrough|sequence diagram|estimated code review effort|` +
		`poem|possibly related|suggested (labels|reviewers)|additional context used|code graph analysis|learnings|` +
		`supported by static analysis)`)
	summaryRE      = lazyre.New(`(?is)^\s*<details\b[^>]*>\s*(?:>\s*)?<summary\b[^>]*>(.*?)</summary\s*>`)
	pictureRE      = lazyre.New(`(?is)<picture\b.*?</picture\s*>`)
	blockTagRE     = lazyre.New(`(?i)</?(?:summary|details|blockquote|dl|dd|dt|p|div|br|hr|table|tr|td|th|ul|ol|li|h[1-6])\b[^>]*>`)
	anyTagRE       = lazyre.New(`</?[a-zA-Z][^<>]*>`)
	availabilityRE = lazyre.New(`\*\*Included review availability:\*\*(?:[^\n<.]*\.){1,3}`)
	// receiptRE is the usage receipt CodeRabbit ends a summary with while
	// on usage-based reviews: what the review cost, with billing links.
	receiptRE = lazyre.New(`(?s)#{1,6}[ \t]*Usage-based review receipt\b.{0,1000}?Manage usage-based reviews\*\*\]\([^)\s]*\)\.?`)
	// appLinkRE is a link into CodeRabbit's web app (a finding's "blast
	// radius", billing): nothing a babysitter can open, and its address
	// names the GitHub copy's pull request number, which babysitters took
	// for another pull request's (WP-432).
	appLinkRE    = lazyre.New(`\[[^\]\n]*\]\(https?://app\.coderabbit\.ai/[^)\s]*\)`)
	codeMaskRE   = lazyre.New("\x00[0-9]+\x00")
	blankLinesRE = lazyre.New(`\n[ \t>]*\n(?:[ \t>]*\n)+`)
	// addressedRE is CodeRabbit marking its own comment dealt with, which
	// isn't a change to what it asks.
	addressedRE = lazyre.New(`✅\s*(?:Addressed in commits? [0-9a-f]{7,40}(?: to [0-9a-f]{7,40})?|Confirmed as addressed(?: by @\S+)?)`)
)

// tidyReviewBody is a review comment's text as Waypoint keeps it:
// CodeRabbit's, directly or as a mirror copied it, tidied; anyone else's
// as written.
func tidyReviewBody(author, body string) string {
	if strings.HasPrefix(strings.ToLower(author), "coderabbitai") || strings.HasPrefix(body, "**coderabbitai") || coderabbitRE.MatchString(body) {
		return tidyBotText(body)
	}
	return body
}

// tidyBotText is a review bot's text without HTML chrome and the sections
// with nothing to act on. Code (fenced, by CommonMark's rules) keeps its tags.
func tidyBotText(s string) string {
	s = strings.ReplaceAll(stripMarkers(s), "\r\n", "\n")
	var code []string
	var masked strings.Builder
	for _, sg := range splitFences(s) {
		if sg.code {
			fmt.Fprintf(&masked, "\x00%d\x00", len(code))
			code = append(code, sg.text)
		} else {
			masked.WriteString(sg.text)
		}
	}
	s = dropSections(masked.String())
	s = availabilityRE.ReplaceAllString(s, "")
	s = receiptRE.ReplaceAllString(s, "")
	s = appLinkRE.ReplaceAllString(s, "")
	s = pictureRE.ReplaceAllString(s, "")
	s = blockTagRE.ReplaceAllString(s, "\n")
	s = anyTagRE.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = codeMaskRE.ReplaceAllStringFunc(s, func(m string) string {
		i, _ := strconv.Atoi(strings.Trim(m, "\x00"))
		return code[i]
	})
	return strings.TrimSpace(blankLinesRE.ReplaceAllString(s, "\n\n"))
}

type textSeg struct {
	text string
	code bool
}

// splitFences parts text into prose and fenced code by CommonMark's rules: a
// fence opens on a line of three or more backticks or tildes (up to three
// spaces in) and closes on a line of the same character, at least as long,
// with nothing after it. An unclosed fence runs to the end. Segments join
// back into the text.
func splitFences(s string) []textSeg {
	var out []textSeg
	var cur strings.Builder
	inCode := false
	var fch byte
	flen := 0
	flush := func(code bool) {
		if cur.Len() > 0 {
			out = append(out, textSeg{cur.String(), code})
			cur.Reset()
		}
	}
	for _, line := range strings.SplitAfter(s, "\n") {
		t := strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimLeft(t, " ")
		ind := len(t) - len(trimmed)
		ch, n := byte(0), 0
		if ind <= 3 && trimmed != "" && (trimmed[0] == '`' || trimmed[0] == '~') {
			ch = trimmed[0]
			for n < len(trimmed) && trimmed[n] == ch {
				n++
			}
		}
		rest := ""
		if n > 0 {
			rest = trimmed[n:]
		}
		switch {
		case !inCode && n >= 3 && (ch != '`' || !strings.Contains(rest, "`")):
			flush(false)
			inCode, fch, flen = true, ch, n
		case inCode && ch == fch && n >= flen && strings.TrimSpace(rest) == "":
			cur.WriteString(line)
			flush(true)
			inCode = false
			continue
		}
		cur.WriteString(line)
	}
	flush(inCode)
	return out
}

// detailsTag is a <details...> or </details\s*> HTML tag found outside fenced
// code blocks, CommonMark inline code spans, HTML comments, and backslash
// escapes (audit 5799.2).
type detailsTag struct {
	start, end int
	open       bool
	isBlock    bool
	hasSummary bool
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f'
}

func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') || (b >= ':' && b <= '@') || (b >= '[' && b <= '`') || (b >= '{' && b <= '~')
}

// paragraphEnd returns the end of the CommonMark paragraph starting at/before
// from (the first blank line, or len(s) if none follows). Inline code spans
// cannot cross a blank line.
func paragraphEnd(s string, from int) int {
	for i := from; i < len(s); i++ {
		if s[i] != '\n' {
			continue
		}
		j := i + 1
		for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r') {
			j++
		}
		if j < len(s) && s[j] == '\n' {
			return i
		}
	}
	return len(s)
}

// scanDetailsOpenEnd matches an opening <details> or <details ...> tag
// starting at start (case-insensitive), rejecting incomplete prose tags
// ("<details without close", unquoted "<", or tags broken by a blank line).
func scanDetailsOpenEnd(s string, start int) (int, bool) {
	if start+9 > len(s) || !strings.EqualFold(s[start:start+8], "<details") {
		return 0, false
	}
	next := s[start+8]
	if next == '>' {
		return start + 9, true
	}
	if !isHTMLSpace(next) {
		return 0, false
	}
	var quote byte
	for j := start + 8; j < len(s); j++ {
		ch := s[j]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '>':
			return j + 1, true
		case '<':
			return 0, false
		case '\n':
			k := j + 1
			for k < len(s) && (s[k] == ' ' || s[k] == '\t' || s[k] == '\r') {
				k++
			}
			if k < len(s) && s[k] == '\n' {
				return 0, false
			}
		}
	}
	return 0, false
}

// scanDetailsCloseEnd matches a closing </details> or </details\s*> tag
// starting at start (case-insensitive).
func scanDetailsCloseEnd(s string, start int) (int, bool) {
	if start+10 > len(s) || !strings.EqualFold(s[start:start+9], "</details") {
		return 0, false
	}
	j := start + 9
	for j < len(s) && isHTMLSpace(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '>' {
		return j + 1, true
	}
	return 0, false
}

// linePrefixOnlyMarkup reports whether everything before pos on its line
// consists solely of whitespace, blockquote markers (>), and HTML tags (<...>).
func linePrefixOnlyMarkup(s string, pos int) bool {
	lineStart := strings.LastIndexByte(s[:pos], '\n') + 1
	for i := lineStart; i < pos; {
		ch := s[i]
		if isHTMLSpace(ch) || ch == '>' {
			i++
			continue
		}
		if ch == '<' {
			end := strings.IndexByte(s[i+1:pos], '>')
			if end < 0 {
				return false
			}
			i += end + 2
			continue
		}
		return false
	}
	return true
}

// followedBySummary reports whether rest begins (after optional whitespace and
// blockquote markers) with a <summary> / <summary ...> tag.
func followedBySummary(rest string) bool {
	i := 0
	for i < len(rest) && (isHTMLSpace(rest[i]) || rest[i] == '>') {
		i++
	}
	if i+9 > len(rest) || !strings.EqualFold(rest[i:i+8], "<summary") {
		return false
	}
	return rest[i+8] == '>' || isHTMLSpace(rest[i+8])
}

// lineSuffixOnlyMarkup reports whether everything after pos on its line
// consists solely of whitespace, blockquote markers (>), and HTML tags (<...>).
func lineSuffixOnlyMarkup(s string, pos int) bool {
	lineEnd := len(s)
	if nl := strings.IndexByte(s[pos:], '\n'); nl >= 0 {
		lineEnd = pos + nl
	}
	for i := pos; i < lineEnd; {
		ch := s[i]
		if isHTMLSpace(ch) || ch == '>' {
			i++
			continue
		}
		if ch == '<' {
			end := strings.IndexByte(s[i+1:lineEnd], '>')
			if end < 0 {
				return false
			}
			i += end + 2
			continue
		}
		return false
	}
	return true
}

// findDetailsTags scans a non-fenced markdown segment s for valid <details...>
// and </details\s*> tags outside CommonMark inline code spans, HTML comments,
// and backslash escapes (audit 5799.2).
func findDetailsTags(s string) []detailsTag {
	var out []detailsTag
	pEnd := -1
	for i := 0; i < len(s); {
		switch s[i] {
		case '\\':
			if i+1 < len(s) && isASCIIPunct(s[i+1]) {
				i += 2
				continue
			}
			i++
		case '`':
			k := 0
			for i+k < len(s) && s[i+k] == '`' {
				k++
			}
			if i >= pEnd {
				pEnd = paragraphEnd(s, i+k)
			}
			matched := false
			for j := i + k; j < pEnd; {
				if s[j] != '`' {
					j++
					continue
				}
				runStart := j
				for j < pEnd && s[j] == '`' {
					j++
				}
				if j-runStart == k {
					i = j
					matched = true
					break
				}
			}
			if !matched {
				i += k
			}
		case '<':
			if strings.HasPrefix(s[i:], "<!--") {
				switch {
				case strings.HasPrefix(s[i:], "<!-->"):
					i += 5
				case strings.HasPrefix(s[i:], "<!--->"):
					i += 6
				default:
					if end := strings.Index(s[i+4:], "-->"); end >= 0 {
						i = i + 4 + end + 3
					} else {
						i += 4
					}
				}
				continue
			}
			if end, ok := scanDetailsCloseEnd(s, i); ok {
				out = append(out, detailsTag{
					start:   i,
					end:     end,
					open:    false,
					isBlock: linePrefixOnlyMarkup(s, i) && lineSuffixOnlyMarkup(s, end),
				})
				i = end
				continue
			}
			if end, ok := scanDetailsOpenEnd(s, i); ok {
				hasSum := followedBySummary(s[end:])
				out = append(out, detailsTag{
					start:      i,
					end:        end,
					open:       true,
					isBlock:    linePrefixOnlyMarkup(s, i) || hasSum,
					hasSummary: hasSum,
				})
				i = end
				continue
			}
			i++
		default:
			i++
		}
	}
	return out
}

// matchDetailsTags pairs each <details> open tag index with its matching
// </details> close tag index (-1 if unclosed). Balanced nested inline
// <details>...</details> pairs inside a block remain matched so an inner
// </details> never closes the outer block early (c11612, audit 5826.1). When a
// block-level <details> would otherwise stay unclosed because a stray unclosed
// inline prose <details> inside it stole a closing </details>, the stray inline
// open is dropped so the enclosing block still closes cleanly (audit 5799.2).
func matchDetailsTags(tags []detailsTag) []int {
	pairs := make([]int, len(tags))
	skip := make([]bool, len(tags))
	var stack []int
	for {
		for i := range pairs {
			pairs[i] = -1
		}
		stack = stack[:0]
		for i, tag := range tags {
			if skip[i] {
				continue
			}
			if tag.open {
				stack = append(stack, i)
			} else if len(stack) > 0 {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				pairs[top] = i
			}
		}
		innerBlock := -1
		for k := len(stack) - 1; k >= 0; k-- {
			if tags[stack[k]].isBlock {
				innerBlock = stack[k]
				break
			}
		}
		if innerBlock < 0 {
			return pairs
		}
		dropped := false
		for k := len(stack) - 1; k >= 0 && stack[k] > innerBlock; k-- {
			if !tags[stack[k]].isBlock {
				skip[stack[k]] = true
				dropped = true
			}
		}
		for i := len(tags) - 1; i > innerBlock; i-- {
			// Only drop an inline <details> open when it stole a block-level
			// </details> close; balanced inline <details>...</details> pairs
			// inside an unclosed outer block must stay paired so the outer
			// block remains unclosed to EOF (c12190).
			if !skip[i] && tags[i].open && !tags[i].isBlock && pairs[i] >= 0 && tags[pairs[i]].isBlock {
				skip[i] = true
				dropped = true
				break
			}
		}
		if !dropped {
			return pairs
		}
	}
}

// dropSections removes each <details> section whose summary dropSectionRE
// names, with everything nested in it.
func dropSections(s string) string {
	var b strings.Builder
	tags := findDetailsTags(s)
	pairs := matchDetailsTags(tags)
	at := 0
	for i := 0; i < len(tags); i++ {
		open := tags[i]
		if open.start < at || !open.open {
			continue
		}
		m := summaryRE.FindStringSubmatch(s[open.start:])
		if m == nil || !dropSectionRE.MatchString(strings.TrimSpace(anyTagRE.ReplaceAllString(pictureRE.ReplaceAllString(m[1], ""), ""))) {
			continue
		}
		end := len(s)
		if closeIdx := pairs[i]; closeIdx >= 0 {
			end, i = tags[closeIdx].end, closeIdx
		} else {
			i = len(tags)
		}
		b.WriteString(s[at:open.start])
		at = end
	}
	b.WriteString(s[at:])
	return b.String()
}

// botTextChanged says whether an edit changed what a comment asks: its
// words, ignoring markup, spacing and CodeRabbit marking it addressed. A
// body stored cut short (at the 20000 characters review_comments keeps) is
// compared as far as it goes.
func botTextChanged(old, now string) bool {
	norm := func(s string) string {
		return strings.Join(strings.Fields(addressedRE.ReplaceAllString(tidyBotText(s), "")), " ")
	}
	o, n := norm(old), norm(now)
	if cut, ok := strings.CutSuffix(o, "…"); ok && len([]rune(old)) >= storedCommentChars {
		r := []rune(cut)
		return !strings.HasPrefix(n, string(r[:max(0, len(r)-200)]))
	}
	return o != n
}
