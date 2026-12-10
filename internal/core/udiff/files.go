package udiff

import (
	"slices"
	"strconv"
	"strings"
)

// FilterFiles keeps the sections of a git diff ("diff --git " headers) whose
// file, old or new path, is one of files, in order, and drops the rest and
// anything before the first header. "" when none is kept. A babysitting
// round's whole change held for a protected file is shown to its check as
// the protected files' sections only (WP-ADR169), not the round's other
// files.
func FilterFiles(diff string, files []string) string {
	kept, _ := FilterFilesMatched(diff, files)
	return kept
}

// FilterFilesMatched is FilterFiles and also returns which names from files
// matched at least one section header, so callers can fail closed when a
// required file had no section in the diff.
func FilterFilesMatched(diff string, files []string) (string, []string) {
	var out strings.Builder
	var matched []string
	keep := false
	for _, l := range strings.SplitAfter(diff, "\n") {
		if h, ok := strings.CutPrefix(l, "diff --git "); ok {
			body := strings.TrimRight(h, "\r\n")
			keep = false
			if hit := matchHeaderFiles(body, files); len(hit) > 0 {
				keep = true
				for _, f := range hit {
					if !slices.Contains(matched, f) {
						matched = append(matched, f)
					}
				}
			}
		}
		if keep {
			out.WriteString(l)
		}
	}
	return out.String(), matched
}

// matchHeaderFiles returns the names in files that the body of a
// "diff --git <body>" header refers to. It checks exact unquoted "a/<f> b/<f>"
// first so paths containing " b/" match unambiguously, then parses both
// git-quoted and unquoted two-path headers.
func matchHeaderFiles(body string, files []string) []string {
	var hit []string
	for _, f := range files {
		if body == "a/"+f+" b/"+f {
			hit = append(hit, f)
		}
	}
	if len(hit) > 0 {
		return hit
	}
	// An unquoted rename header with " b/" in a path splits more than one
	// way: a split whose old or new path is a listed name is the one meant
	// (review c9510).
	if strings.HasPrefix(body, "a/") {
		for i := 0; ; {
			j := strings.Index(body[i:], " b/")
			if j < 0 {
				break
			}
			i += j
			a, b := body[2:i], body[i+3:]
			for _, f := range files {
				if (f == a || f == b) && !slices.Contains(hit, f) {
					hit = append(hit, f)
				}
			}
			i++
		}
		if len(hit) > 0 {
			return hit
		}
	}
	a, b := HeaderPaths(body)
	for _, f := range files {
		if f == a || f == b {
			hit = append(hit, f)
		}
	}
	return hit
}

// HeaderPaths parses the old and new paths from the text after "diff --git ",
// handling both git C-quoted paths ("a/..." "b/...") and unquoted paths
// (including paths that contain " b/" when old and new paths are identical).
func HeaderPaths(body string) (a, b string) {
	body = strings.TrimRight(body, "\r\n")
	if strings.HasPrefix(body, `"`) {
		p1, rest, ok := unquoteGitPath(body)
		if !ok {
			return "", ""
		}
		rest = strings.TrimPrefix(rest, " ")
		var p2 string
		if strings.HasPrefix(rest, `"`) {
			p2, _, ok = unquoteGitPath(rest)
			if !ok {
				return "", ""
			}
		} else {
			p2 = rest
		}
		return strings.TrimPrefix(p1, "a/"), strings.TrimPrefix(p2, "b/")
	}
	// When old and new paths are identical ("a/<p> b/<p>"), the line has odd
	// length 2*len(p)+5 and splits cleanly at the middle even if <p> contains " b/".
	if strings.HasPrefix(body, "a/") && len(body) >= 5 && (len(body)-5)%2 == 0 {
		half := (len(body) - 5) / 2
		p := body[2 : 2+half]
		if body[2+half:] == " b/"+p {
			return p, p
		}
	}
	// Mixed unquoted old path + quoted new path ("a/foo "b/bar"").
	if i := strings.Index(body, ` "b/`); i >= 0 {
		if p2, _, ok := unquoteGitPath(body[i+1:]); ok {
			return strings.TrimPrefix(body[:i], "a/"), strings.TrimPrefix(p2, "b/")
		}
	}
	i := strings.LastIndex(body, " b/")
	if i < 0 {
		return "", ""
	}
	return strings.TrimPrefix(body[:i], "a/"), body[i+3:]
}

// unquoteGitPath decodes one git C-style double-quoted path (with octal byte
// escapes like \303\251 and standard C escapes) from the start of s.
func unquoteGitPath(s string) (path, rest string, ok bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", s, false
	}
	var out []byte
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			return string(out), s[i+1:], true
		case '\\':
			if i+1 >= len(s) {
				return "", s, false
			}
			i++
			switch s[i] {
			case 'a':
				out = append(out, '\a')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'v':
				out = append(out, '\v')
			case '\\', '"':
				out = append(out, s[i])
			default:
				if i+2 < len(s) && isOctal(s[i]) && isOctal(s[i+1]) && isOctal(s[i+2]) {
					v, err := strconv.ParseUint(s[i:i+3], 8, 8)
					if err != nil {
						return "", s, false
					}
					out = append(out, byte(v))
					i += 2
				} else {
					out = append(out, s[i])
				}
			}
		default:
			out = append(out, s[i])
		}
	}
	return "", s, false
}

func isOctal(b byte) bool { return b >= '0' && b <= '7' }
