package coremap

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The files TestNoNewUpwardReferences reads, as paths from the repository root.
const (
	defaultDir    = "internal/core"
	defaultGroups = "internal/coremap/groups.txt"
	defaultUpward = "internal/coremap/upward.txt"
)

// Run is the command: it parses args, type-checks the package once and writes
// the report (or the queries asked for) to stdout; timings go to stderr. When
// the package has type errors it writes the same and then returns an error,
// since the map is incomplete.
func Run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("coremap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", defaultDir, "the package `directory` to map")
	groupsFile := fs.String("groups", defaultGroups, "the grouping `file`")
	asJSON := fs.Bool("json", false, "write JSON instead of text")
	top := fs.Int("top", 5, "how many of the heaviest upward edges the report lists")
	edge := fs.String("edge", "", "list every reference on the edge `A>B` (groups)")
	group := fs.String("group", "", "list what `G` needs from other groups and what they need from it")
	kc := fs.Bool("kernel-candidates", false, "list symbols referenced from at least -min-groups groups")
	suggest := fs.Bool("suggest-order", false, "order the groups to reduce upward references (kernel first) and report under that order")
	affinity := fs.Bool("affinity", false, "list each group with the groups it exchanges the most references with")
	perFile := fs.Bool("per-file", false, "make every file its own group, in the suggested order (file-level affinity and order)")
	writeUpward := fs.Bool("write-upward", false, "write the group pairs that refer upward to -upward and print nothing else")
	allowNewUpward := fs.Bool("allow-new-upward", false, "with -write-upward, allow adding pairs not listed in the existing -upward file (for groups.txt order changes)")
	upward := fs.String("upward", defaultUpward, "the baseline `file` -write-upward writes")
	minGroups := fs.Int("min-groups", 10, "the group count -kernel-candidates needs")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	writesDefaultBaseline := *writeUpward && matchesDefault(*upward, defaultUpward)
	if writesDefaultBaseline && (!matchesDefault(*dir, defaultDir) || !matchesDefault(*groupsFile, defaultGroups)) {
		return fmt.Errorf("-write-upward writes %s from %s and %s, the ones TestNoNewUpwardReferences reads: for another -dir or -groups, name another -upward", defaultUpward, defaultDir, defaultGroups)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	var from, to string
	if *edge != "" {
		var ok bool
		if from, to, ok = strings.Cut(*edge, ">"); !ok || from == "" || to == "" {
			return fmt.Errorf("-edge wants A>B, got %q (quote it: a bare > is a shell redirect)", *edge)
		}
	}
	queries := 0
	for _, q := range []bool{*affinity, *edge != "", *group != "", *kc} {
		if q {
			queries++
		}
	}
	if *asJSON && queries > 1 {
		return errors.New("-json takes one query at a time")
	}

	f, err := os.Open(*groupsFile) // #nosec G304 -- the grouping file named by this tool's flag
	if err != nil {
		return err
	}
	groups, err := ParseGroups(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("%s: %w", *groupsFile, err)
	}
	groups.PerFile = *perFile
	ld, err := Load(*dir, groups, stderr)
	if err != nil {
		return err
	}
	a := Analyze(ld, groups)
	if *suggest {
		a = a.SuggestOrder()
	}
	if len(a.kernel) == 0 {
		fmt.Fprintf(stderr, "coremap: warning: no file is in a %q group: nothing is pinned first or counted apart\n", kernelGroup)
	}

	if *writeUpward {
		return writeBaseline(*upward, a, *suggest || *perFile, writesDefaultBaseline, *allowNewUpward, stderr)
	}

	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	emit := func(v any, text func()) error {
		if *asJSON {
			return enc.Encode(v)
		}
		text()
		return nil
	}
	// write answers the queries, or writes the report when there are none.
	write := func() error {
		if *affinity {
			af := a.Affinities()
			if err := emit(af, func() { WriteAffinity(stdout, af) }); err != nil {
				return err
			}
		}
		if *edge != "" {
			refs, err := a.EdgeRefs(from, to)
			if err != nil {
				return err
			}
			if err := emit(refs, func() { WriteEdge(stdout, from, to, refs) }); err != nil {
				return err
			}
		}
		if *group != "" {
			u, err := a.Group(*group)
			if err != nil {
				return err
			}
			if err := emit(u, func() { WriteGroup(stdout, u) }); err != nil {
				return err
			}
		}
		if *kc {
			cs := a.KernelCandidates(*minGroups)
			if err := emit(cs, func() { WriteCandidates(stdout, *minGroups, cs) }); err != nil {
				return err
			}
		}
		if queries > 0 {
			return nil
		}
		r := a.Report(*top)
		if *suggest {
			return emit(r, func() { WriteOrder(stdout, r) })
		}
		return emit(r, func() { WriteReport(stdout, r) })
	}
	if err := write(); err != nil {
		return err
	}
	if ld.TypeErrors > 0 {
		return fmt.Errorf("%d type errors: the map is incomplete", ld.TypeErrors)
	}
	return nil
}

func matchesDefault(p, defaultRel string) bool {
	if samePath(p, defaultRel) {
		return true
	}
	if root, ok := repoRoot(); ok {
		return samePath(p, filepath.Join(root, defaultRel))
	}
	return false
}

func repoRoot() (string, bool) {
	dir, err := os.Getwd()
	if err != nil {
		return "", false
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func samePath(a, b string) bool {
	return canonicalPath(a) == canonicalPath(b)
}

func canonicalPath(p string) string {
	cur, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	// Follow dangling symlinks so a symlink to a not-yet-created file resolves
	// to its target path rather than the symlink's own name.
	for range 40 {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return resolved
		}
		target, err := os.Readlink(cur)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		cur = filepath.Clean(target)
	}
	// Target does not exist yet: resolve symlinks in its parent directory.
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(cur)); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(cur))
	}
	return cur
}
