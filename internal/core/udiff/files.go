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
// matched at least one section, so callers can fail closed when a required
// file had no section in the diff.
func FilterFilesMatched(diff string, files []string) (string, []string) {
	var out strings.Builder
	var matched []string
	for _, sec := range Sections(diff) {
		keep := false
		for _, f := range files {
			if f != "" && (f == sec.Old || f == sec.New) {
				keep = true
				if !slices.Contains(matched, f) {
					matched = append(matched, f)
				}
			}
		}
		if keep {
			out.WriteString(sec.Text)
		}
	}
	return out.String(), matched
}

// Section is one file's part of a git diff: its text from its "diff --git "
// line on, and its old and new paths. A path is "" on the side the file
// doesn't exist (/dev/null), and both are "" when the section doesn't say
// which file it is unambiguously; such a section matches no name.
type Section struct {
	Old, New string
	Text     string
	// Added and Removed count the lines its hunks add and remove.
	Added, Removed int
}

// Sections splits a git diff into its files' sections, dropping anything
// before the first "diff --git " line.
//
// The paths are read from the lines git writes one path on: "rename
// from/to", "copy from/to", and "--- "/"+++ " before the first hunk. The
// "diff --git a/X b/Y" line itself is ambiguous once a path holds " b/"
// ("a/x b/y b/z" is x -> "y b/z" or "x b/y" -> z), so it is only read when
// it can be split one way: both paths quoted, or the same path twice. git
// gives every section whose two paths differ (a rename or copy) its own
// from/to lines, and every one with text hunks ---/+++ lines (review c9510).
func Sections(diff string) []Section {
	var out []Section
	var cur *Section
	var header string
	inHunk := false
	oldSet, newSet := false, false
	finish := func() {
		if cur == nil {
			return
		}
		if !oldSet && !newSet {
			cur.Old, cur.New = headerPaths(header)
		}
		out = append(out, *cur)
	}
	for _, l := range strings.SplitAfter(diff, "\n") {
		if l == "" {
			continue
		}
		if h, ok := strings.CutPrefix(l, "diff --git "); ok {
			finish()
			cur, header, inHunk, oldSet, newSet = &Section{}, strings.TrimRight(h, "\r\n"), false, false, false
		}
		if cur == nil {
			continue
		}
		cur.Text += l
		t := strings.TrimRight(l, "\r\n")
		if inHunk {
			switch {
			case strings.HasPrefix(t, "+"):
				cur.Added++
			case strings.HasPrefix(t, "-"):
				cur.Removed++
			}
			continue
		}
		if strings.HasPrefix(t, "@@") {
			inHunk = true
			continue
		}
		for _, k := range []struct {
			prefix, strip string
			old           bool
		}{
			{"rename from ", "", true}, {"copy from ", "", true}, {"--- ", "a/", true},
			{"rename to ", "", false}, {"copy to ", "", false}, {"+++ ", "b/", false},
		} {
			v, ok := strings.CutPrefix(t, k.prefix)
			if !ok {
				continue
			}
			p, ok := linePath(v, k.strip)
			if !ok {
				break
			}
			if k.old {
				cur.Old, oldSet = p, true
			} else {
				cur.New, newSet = p, true
			}
			break
		}
	}
	finish()
	return out
}

// linePath is the path on a "--- ", "+++ ", "rename from " or similar line,
// unquoted, less prefix ("a/" or "b/" on ---/+++), and "" for /dev/null. git
// ends a ---/+++ path holding a space with a tab, which is dropped.
func linePath(v, prefix string) (string, bool) {
	if strings.HasPrefix(v, `"`) {
		p, _, ok := unquoteGitPath(v)
		if !ok {
			return "", false
		}
		v = p
	} else {
		v = strings.TrimSuffix(v, "\t")
	}
	if v == "/dev/null" && prefix != "" {
		return "", true
	}
	if prefix != "" {
		var ok bool
		if v, ok = strings.CutPrefix(v, prefix); !ok {
			return "", false
		}
	}
	return v, v != ""
}

// headerPaths reads the old and new paths from the text after "diff --git "
// when it splits only one way: both paths git C-quoted, one quoted and one
// not, or the same unquoted path twice ("a/<p> b/<p>", which splits at its
// middle even when <p> holds " b/"). Anything else is ambiguous: "", "".
func headerPaths(body string) (a, b string) {
	if strings.HasPrefix(body, `"`) {
		p1, rest, ok := unquoteGitPath(body)
		if !ok {
			return "", ""
		}
		rest = strings.TrimPrefix(rest, " ")
		var p2 string
		if strings.HasPrefix(rest, `"`) {
			if p2, rest, ok = unquoteGitPath(rest); !ok || rest != "" {
				return "", ""
			}
		} else {
			p2 = rest
		}
		if !strings.HasPrefix(p1, "a/") || !strings.HasPrefix(p2, "b/") {
			return "", ""
		}
		return p1[2:], p2[2:]
	}
	if strings.HasPrefix(body, "a/") && len(body) >= 5 && (len(body)-5)%2 == 0 {
		half := (len(body) - 5) / 2
		p := body[2 : 2+half]
		if body[2+half:] == " b/"+p {
			return p, p
		}
	}
	// An unquoted old path and a quoted new one ("a/foo "b/bar"").
	if i := strings.Index(body, ` "b/`); i >= 0 && strings.HasPrefix(body, "a/") {
		if p2, rest, ok := unquoteGitPath(body[i+1:]); ok && rest == "" {
			return body[2:i], p2[2:]
		}
	}
	return "", ""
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
