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
// the package has type errors it writes nothing to stdout and returns an error,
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
	baseRoot, writesDefaultBaseline := "", false
	if *writeUpward {
		baseRoot, writesDefaultBaseline = defaultBaselineRoot(*upward)
	}
	if writesDefaultBaseline && (!samePath(*dir, filepath.Join(baseRoot, defaultDir)) || !samePath(*groupsFile, filepath.Join(baseRoot, defaultGroups))) {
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
	if err := checkComplete(a, false); err != nil {
		return err
	}
	if len(ld.IgnoredNonTestFiles) > 0 {
		fmt.Fprintf(stderr, "coremap: warning: %d non-test file(s) skipped by linux/amd64 CGO_ENABLED=0 build constraints: %s\n", len(ld.IgnoredNonTestFiles), strings.Join(ld.IgnoredNonTestFiles, ", "))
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
	return write()
}

// defaultBaselineRoot reports whether upwardPath points to a repository's
// committed upward.txt baseline (relative to cwd, relative to the cwd's
// repository root, or relative to the target path's own repository root so
// invocations from outside the checkout or inside a nested module still match),
// returning that repository root when it does.
func defaultBaselineRoot(upwardPath string) (string, bool) {
	if cwd, err := os.Getwd(); err == nil {
		if samePath(upwardPath, filepath.Join(cwd, defaultUpward)) {
			return cwd, true
		}
		if root, ok := repoRootFrom(cwd); ok && samePath(upwardPath, filepath.Join(root, defaultUpward)) {
			return root, true
		}
	}
	if root, ok := repoRootFrom(filepath.Dir(canonicalPath(upwardPath))); ok && samePath(upwardPath, filepath.Join(root, defaultUpward)) {
		return root, true
	}
	return "", false
}

// repoRootFrom walks up from startDir and returns the git repository root
// (`.git` entry, handling nested go.mod files), falling back to the outermost
// go.mod directory for standalone module trees without .git.
func repoRootFrom(startDir string) (string, bool) {
	dir := canonicalPath(startDir)
	goModRoot := ""
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			goModRoot = dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return goModRoot, goModRoot != ""
		}
		dir = parent
	}
}

func samePath(a, b string) bool {
	return canonicalPath(a) == canonicalPath(b)
}

// canonicalPath resolves p component by component without cleaning it lexically
// first, so ".." immediately after a symlink resolves against the symlink
// target's parent (POSIX semantics) and dangling symlinks or not-yet-created
// targets still resolve to their canonical destination path.
func canonicalPath(p string) string {
	sep := string(os.PathSeparator)
	p = filepath.FromSlash(p)
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return filepath.Clean(p)
		}
		p = wd + sep + p
	}
	vol := filepath.VolumeName(p)
	cur := vol + sep
	rest := strings.TrimPrefix(p[len(vol):], sep)
	parts := strings.Split(rest, sep)
	const maxSymlinks = 40 // matches Linux MAXSYMLINKS / SYMLOOP_MAX
	links := 0
	for len(parts) > 0 {
		seg := parts[0]
		parts = parts[1:]
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, seg)
		if links < maxSymlinks {
			if info, err := os.Lstat(next); err == nil && info.Mode()&os.ModeSymlink != 0 {
				if target, err := os.Readlink(next); err == nil {
					links++
					target = filepath.FromSlash(target)
					var targetParts []string
					if filepath.IsAbs(target) {
						tvol := filepath.VolumeName(target)
						cur = tvol + sep
						trest := strings.TrimPrefix(target[len(tvol):], sep)
						targetParts = strings.Split(trest, sep)
					} else {
						targetParts = strings.Split(target, sep)
					}
					parts = append(targetParts, parts...)
					continue
				}
			}
		}
		cur = next
	}
	return cur
}
