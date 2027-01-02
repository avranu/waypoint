package coremap

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
)

// UpwardPairs groups the upward references (to a group later in the order) by
// the ordered pair "from>to". References within a group and references to the
// kernel group never count. Groups in a cycle have no order of their own: they
// are judged by their lines in groups.txt, like everywhere else in the tool, so
// a cycle always has some pairs here, and they are the ones recorded in
// upward.txt. Only non-test files are mapped: cross-domain integration
// *_test.go files stay in internal/core until their domain extracts (WP-ADR151
// section 5). Each pair's references are sorted by file, line and symbol.
func (a *Analysis) UpwardPairs() map[string][]Ref {
	out := map[string][]Ref{}
	for _, r := range a.ld.Refs {
		if r.FromGroup == r.ToGroup || a.kernel[r.ToGroup] || !a.up(r) {
			continue
		}
		k := r.FromGroup + ">" + r.ToGroup
		out[k] = append(out[k], r)
	}
	return out
}

// AllPairs counts the ordered group pairs with at least one reference between
// different groups (the kernel included).
func (a *Analysis) AllPairs() int {
	seen := map[[2]string]bool{}
	for _, r := range a.ld.Refs {
		if r.FromGroup != r.ToGroup {
			seen[[2]string{r.FromGroup, r.ToGroup}] = true
		}
	}
	return len(seen)
}

// WriteUpward writes the upward.txt baseline: a comment header and one sorted
// "from>to" line per pair.
func WriteUpward(w io.Writer, pairs map[string][]Ref) error {
	for _, line := range []string{
		"# Group pairs of internal/core that refer upward today, by the line order of groups.txt (WP-1925, WP-ADR151).",
		"# TestNoNewUpwardReferences fails on a pair that is not listed here; `make coremap-upward` drops pairs that are gone.",
		"# Regenerate with `make coremap-upward`; do not add lines by hand to make a test pass.",
	} {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	for _, k := range sortedKeys(pairs) {
		if _, err := fmt.Fprintln(w, k); err != nil {
			return err
		}
	}
	return nil
}

// ParseUpward reads upward.txt: `from>to` per line, `#` starts a comment.
func ParseUpward(r io.Reader) (map[string]bool, error) {
	out := map[string]bool{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line, ok, valid := parseUpwardLine(sc.Text())
		if !ok {
			continue
		}
		if !valid {
			return nil, fmt.Errorf("line %d: want `from>to`, got %q", n, line)
		}
		out[line] = true
	}
	return out, sc.Err()
}

// parseUpwardLenient collects valid `from>to` lines from a file that failed
// strict parsing (such as one with git merge-conflict markers), so conflict
// recovery can still identify and log pairs absent from both sides.
func parseUpwardLenient(r io.Reader) map[string]bool {
	out := map[string]bool{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if line, ok, valid := parseUpwardLine(sc.Text()); ok && valid {
			out[line] = true
		}
	}
	return out
}

func parseUpwardLine(raw string) (line string, nonEmpty, valid bool) {
	if i := strings.IndexByte(raw, '#'); i >= 0 {
		raw = raw[:i]
	}
	line = strings.TrimSpace(raw)
	if line == "" {
		return "", false, true
	}
	from, to, ok := strings.Cut(line, ">")
	if !ok || from == "" || to == "" || strings.Contains(to, ">") || strings.ContainsAny(line, " \t") {
		return line, true, false
	}
	return line, true, true
}

// CheckIgnoredNonTestFiles reports an error when any non-test .go file was
// skipped by coremap's fixed linux/amd64 CGO_ENABLED=0 build constraints.
// Because coremap type-checks only that build, build-tagged non-linux or cgo
// non-test files in internal/core would otherwise be invisible to upward
// reference checks (WP-1964).
func CheckIgnoredNonTestFiles(files []string) error {
	if len(files) == 0 {
		return nil
	}
	return fmt.Errorf(
		"%d non-test file(s) in internal/core skipped by linux/amd64 CGO_ENABLED=0 build constraints (%s): "+
			"coremap cannot see upward references in build-tagged non-linux or cgo files; "+
			"avoid build tags in internal/core or move OS/build-specific code into a leaf package under internal/core/<domain> or internal/",
		len(files), strings.Join(files, ", "),
	)
}

// checkComplete verifies that the analysis has no type errors and — when
// requirePlaced is set — no non-test files skipped by the linux/amd64
// CGO_ENABLED=0 build constraints, unplaced groups, or stem-placed files. Both
// TestNoNewUpwardReferences and writeBaseline for the committed baseline use
// this so neither can pass or regenerate on an incomplete, partially blind, or
// unplaced map.
func checkComplete(a *Analysis, requirePlaced bool) error {
	if n := a.ld.TypeErrors; n > 0 {
		if a.ld.firstTypeErr != nil {
			return fmt.Errorf("%d type errors (first: %v): the map is incomplete", n, a.ld.firstTypeErr)
		}
		return fmt.Errorf("%d type errors: the map is incomplete", n)
	}
	if requirePlaced {
		if err := CheckIgnoredNonTestFiles(a.ld.IgnoredNonTestFiles); err != nil {
			return err
		}
		if len(a.unplaced) > 0 || len(a.stemPlaced) > 0 {
			return fmt.Errorf("every file must be placed by a line of internal/coremap/groups.txt (unplaced groups: %v, stem-placed files: %v)", a.unplaced, a.stemPlaced)
		}
	}
	return nil
}

// writeBaseline replaces the upward.txt at path with the pairs a finds. It
// refuses to add pairs that were not listed before (including when path is
// missing or unparseable) unless allowNew is set, so running
// `make coremap-upward` to prune stale pairs cannot silently approve a new
// upward reference. With allowNew set, an unparseable file (e.g. git merge
// conflict markers) warns, preserves valid lines from both sides for diff
// logging, and regenerates cleanly. It always refuses another order, an
// incomplete map, or — when requirePlaced is set — unplaced files.
func writeBaseline(path string, a *Analysis, reordered, requirePlaced, allowNew bool, log io.Writer) error {
	if reordered {
		return errors.New("-write-upward judges pairs by the order of groups.txt: it takes neither -suggest-order nor -per-file")
	}
	if err := checkComplete(a, requirePlaced); err != nil {
		return fmt.Errorf("%w, so %s is left as it is", err, path)
	}
	listed := map[string]bool{}
	raw, err := os.ReadFile(path) // #nosec G304 -- the baseline file named by this tool's flag
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		listed, err = ParseUpward(bytes.NewReader(raw))
		if err != nil {
			if !allowNew {
				return fmt.Errorf("existing %s could not be parsed (%v): fix it or run `make coremap-upward CORE_ARGS=-allow-new-upward` to regenerate from current groups.txt", path, err)
			}
			_, _ = fmt.Fprintf(log, "coremap: warning: existing %s could not be parsed (%v); regenerating from current groups.txt\n", path, err)
			listed = parseUpwardLenient(bytes.NewReader(raw))
		}
	}
	pairs := a.UpwardPairs()
	var added []string
	for _, k := range sortedKeys(pairs) {
		if !listed[k] {
			added = append(added, k)
		}
	}
	if len(added) > 0 && !allowNew {
		return fmt.Errorf("%s does not list %d new upward pair(s) (%s): fix the reference, or if groups.txt order changed run `make coremap-upward CORE_ARGS=-allow-new-upward`", path, len(added), strings.Join(added, ", "))
	}
	var b bytes.Buffer
	if err := WriteUpward(&b, pairs); err != nil {
		return err
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil { // #nosec G306 -- a checked-in source file
		return err
	}
	for _, k := range added {
		_, _ = fmt.Fprintf(log, "coremap: added %s, which was not listed: keep it only if the order of groups.txt changed, else fix the reference\n", k)
	}
	_, _ = fmt.Fprintf(log, "wrote %s: %s\n", path, a.upwardCount(pairs))
	return nil
}

// upwardCount says how many pairs refer upward, with how many references, of
// the group pairs with references: the line make coremap-upward prints and
// TestNoNewUpwardReferences logs, so the two report the same number.
func (a *Analysis) upwardCount(pairs map[string][]Ref) string {
	refs := 0
	for _, rs := range pairs {
		refs += len(rs)
	}
	return fmt.Sprintf("%d upward pairs (%d references) of %d group pairs with references", len(pairs), refs, a.AllPairs())
}

// maxListed caps the references named per offending pair.
const maxListed = 10

// CheckUpward compares the upward pairs found with the baseline. It returns
// one message for the pairs that are not listed and one for the listed pairs
// that no longer exist; either is "" when there is nothing to say.
func CheckUpward(found map[string][]Ref, allowed map[string]bool) (added, gone string) {
	var b strings.Builder
	n := 0
	for _, k := range sortedKeys(found) {
		if allowed[k] {
			continue
		}
		n++
		refs := found[k]
		fmt.Fprintf(&b, "%s: %d reference(s); all of them: make coremap CORE_ARGS=\"-edge '%s'\"\n", k, len(refs), k)
		for i, r := range refs {
			if i == maxListed {
				fmt.Fprintf(&b, "  ... and %d more\n", len(refs)-maxListed)
				break
			}
			fmt.Fprintf(&b, "  internal/core/%s:%d %s\n", r.File, r.Line, r.Symbol)
		}
	}
	if n > 0 {
		// The hint comes before the list: a test summary shows only a message's first lines.
		added = fmt.Sprintf("%d new upward group pair(s) in internal/core: a file in a group now refers to a group above it in internal/coremap/groups.txt (WP-ADR151 section 6).\n"+
			"Fix the reference: move the helper to the lower group or to internal/core/kernel, or emit an event and react to it in the higher group; "+
			"if the order itself is wrong, change groups.txt and run `make coremap-upward CORE_ARGS=-allow-new-upward`.\n%s", n, b.String())
	}
	var stale []string
	for k := range allowed {
		if _, ok := found[k]; !ok {
			stale = append(stale, k)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		gone = fmt.Sprintf("%d pair(s) in internal/coremap/upward.txt no longer refer upward: %s. "+
			"Run `make coremap-upward` to drop them.",
			len(stale), strings.Join(stale, ", "))
	}
	return added, gone
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
