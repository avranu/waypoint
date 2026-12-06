package udiff

import (
	"slices"
	"strings"
)

// FilterFiles keeps the sections of a git diff ("diff --git " headers) whose
// file, old or new path, is one of files, in order, and drops the rest and
// anything before the first header. "" when none is kept. A babysitting
// round's whole change held for a protected file is shown to its check as
// the protected files' sections only (WP-ADR169), not the round's other
// files.
func FilterFiles(diff string, files []string) string {
	var out strings.Builder
	keep := false
	for _, l := range strings.SplitAfter(diff, "\n") {
		if h, ok := strings.CutPrefix(l, "diff --git "); ok {
			a, b := headerPaths(strings.TrimRight(h, "\r\n"))
			keep = slices.Contains(files, a) || slices.Contains(files, b)
		}
		if keep {
			out.WriteString(l)
		}
	}
	return out.String()
}

// headerPaths are the old and new paths a "diff --git a/X b/Y" header names.
// A path with " b/" in it is ambiguous there; the new path is read from the
// last " b/", as git's own header does when old and new are the same.
func headerPaths(h string) (a, b string) {
	i := strings.LastIndex(h, " b/")
	if i < 0 {
		return "", ""
	}
	return strings.TrimPrefix(h[:i], "a/"), h[i+3:]
}
