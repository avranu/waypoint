package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var lockfileCheckTimeout = 2 * time.Minute

// exemptedLockfiles returns the files in modified that are recognized
// dependency lockfiles which matched a protect glob in globs and were
// explicitly let through by a "!" exemption (WP-2219).
func exemptedLockfiles(globs, modified []string) []string {
	if len(globs) == 0 || len(modified) == 0 {
		return nil
	}
	var protect, exempt []string
	for _, g := range globs {
		if rest, ok := strings.CutPrefix(g, "!"); ok {
			exempt = append(exempt, rest)
		} else {
			protect = append(protect, g)
		}
	}
	if len(exempt) == 0 {
		return nil
	}
	matches := func(g, f string) bool {
		re, err := protectRE(g)
		return err == nil && re.MatchString(f)
	}
	var out []string
	for _, f := range modified {
		switch filepath.Base(f) {
		case "uv.lock", "package-lock.json", "pnpm-lock.yaml", "go.sum", "Cargo.lock":
		default:
			continue
		}
		wasProtected := false
		stillProtected := false
		for _, g := range protect {
			if !matches(g, f) {
				continue
			}
			wasProtected = true
			if !slices.ContainsFunc(exemptsFrom(g, exempt), func(e string) bool { return matches(e, f) }) {
				stillProtected = true
				break
			}
		}
		if wasProtected && !stillProtected {
			out = append(out, f)
		}
	}
	return out
}

// lockfileChecks is, for each dependency lockfile a "!" exemption can let
// through, the package manager's own check that it matches its manifest,
// run in the lockfile's directory. A lockfile with none here (npm's and
// pnpm's checks don't verify where a lockfile points) is never verified
// (review c8366).
var lockfileChecks = map[string][]string{
	"uv.lock":    {"uv", "lock", "--check"},
	"Cargo.lock": {"cargo", "metadata", "--locked", "--format-version", "1"},
	"go.sum":     {"go", "mod", "verify"},
}

// unverifiedLockfiles is the exempted dependency lockfiles among files
// (exemptedLockfiles) that their package manager's own check doesn't pass
// before the push (WP-2219): they are held like any protected file rather
// than pushed, and so are those with no check, or whose tool isn't on the
// runner. What failed is written to the job's output.
func unverifiedLockfiles(ctx context.Context, run *jobRun, work string, env []string, globs, files []string) []string {
	var out []string
	for _, rel := range exemptedLockfiles(globs, files) {
		if err := verifyLockfile(ctx, run, work, env, rel); err != nil {
			if run != nil && run.out != nil {
				fmt.Fprintf(run.out, "Holding %s: %v\n", rel, err)
			}
			out = append(out, rel)
		}
	}
	return out
}

// verifyLockfile runs rel's package-manager check in work.
func verifyLockfile(ctx context.Context, run *jobRun, work string, env []string, rel string) error {
	if strings.HasPrefix(rel, "/") || slices.Contains(strings.Split(rel, "/"), "..") {
		return fmt.Errorf("%s is outside the checkout", rel)
	}
	full := filepath.Join(work, filepath.FromSlash(rel))
	if _, err := os.Stat(full); err != nil {
		if os.IsNotExist(err) {
			return nil // deleted: nothing of it is pushed
		}
		return fmt.Errorf("lockfile check for %s: %v", rel, err)
	}
	check, ok := lockfileChecks[filepath.Base(rel)]
	if !ok {
		return fmt.Errorf("no package-manager check verifies %s against its manifest", filepath.Base(rel))
	}
	if _, err := exec.LookPath(check[0]); err != nil {
		return fmt.Errorf("%s isn't installed on this runner to check %s", check[0], rel)
	}
	return runLockfileCheck(ctx, run, filepath.Dir(full), env, rel, check[0], check[1:]...)
}

func runLockfileCheck(ctx context.Context, run *jobRun, dir string, env []string, rel, bin string, args ...string) error {
	cctx, cancel := context.WithTimeout(ctx, lockfileCheckTimeout)
	defer cancel()
	cmd := procCommand(cctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	var tail tailBuffer
	cmd.Stdout, cmd.Stderr = &tail, &tail
	if run != nil && run.out != nil {
		fmt.Fprintf(run.out, "Verifying lockfile %s (%s %s)\n", rel, bin, strings.Join(args, " "))
	}
	if err := runProc(cmd); err != nil {
		detail := strings.TrimSpace(tail.String())
		if len(detail) > 300 {
			detail = detail[len(detail)-300:]
		}
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("lockfile check failed for %s (%s %s): %s", rel, bin, strings.Join(args, " "), detail)
	}
	return nil
}
