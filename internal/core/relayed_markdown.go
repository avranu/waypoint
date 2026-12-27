package core

import "strings"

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
