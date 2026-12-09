package main

import (
	"context"
	"errors"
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
// through, the package manager's own checks that it matches its manifest,
// run in order in the lockfile's directory; each must pass. A lockfile with
// none here (npm's and pnpm's checks don't verify where a lockfile points)
// is never verified (review c8366). go.sum needs `go mod tidy -diff`: `go
// mod verify` only checks the module cache against the hashes go.sum
// already has, so a go.sum missing go.mod's lines passes it (audit 3094.1).
var lockfileChecks = map[string][][]string{
	"uv.lock":    {{"uv", "lock", "--check"}},
	"Cargo.lock": {{"cargo", "metadata", "--locked", "--format-version", "1"}},
	"go.sum":     {{"go", "mod", "tidy", "-diff"}, {"go", "mod", "verify"}},
}

// lockfileVerdicts is what unverifiedLockfiles found of the exempted
// dependency lockfiles among a round's files (exemptedLockfiles): Unverified
// are held like any protected file rather than pushed; Failed, a subset of
// them, are the ones a check failed on or the round deleted, which the
// server never lets a model's judgment land (review c8378), unlike one that
// merely went unchecked (no check exists, or its tool isn't on the runner).
type lockfileVerdicts struct {
	Unverified []string
	Failed     map[string]string // file: what failed
}

// unverifiedLockfiles runs each exempted lockfile's package-manager checks
// before the push (WP-2219). What failed is written to the job's output.
func unverifiedLockfiles(ctx context.Context, run *jobRun, work string, env []string, globs, files []string) lockfileVerdicts {
	var v lockfileVerdicts
	for _, rel := range exemptedLockfiles(globs, files) {
		failed, err := verifyLockfile(ctx, run, work, env, rel)
		if err == nil {
			continue
		}
		if run != nil && run.out != nil {
			fmt.Fprintf(run.out, "Holding %s: %v\n", rel, err)
		}
		v.Unverified = append(v.Unverified, rel)
		if failed {
			if v.Failed == nil {
				v.Failed = map[string]string{}
			}
			v.Failed[rel] = err.Error()
		}
	}
	return v
}

// verifyLockfile runs rel's package-manager checks in work. failed says the
// error is evidence against the lockfile (a check failed, or the round
// deleted it) rather than that nothing could check it.
func verifyLockfile(ctx context.Context, run *jobRun, work string, env []string, rel string) (failed bool, err error) {
	if strings.HasPrefix(rel, "/") || slices.Contains(strings.Split(rel, "/"), "..") {
		return false, fmt.Errorf("%s is outside the checkout", rel)
	}
	full := filepath.Join(work, filepath.FromSlash(rel))
	if _, err := os.Stat(full); err != nil {
		if os.IsNotExist(err) {
			// The deletion is in the round's commits and would be pushed:
			// regenerating a lockfile never deletes it (audit 3094.2).
			return true, fmt.Errorf("the round deleted %s", rel)
		}
		return false, fmt.Errorf("lockfile check for %s: %v", rel, err)
	}
	checks, ok := lockfileChecks[filepath.Base(rel)]
	if !ok {
		return false, fmt.Errorf("no package-manager check verifies %s against its manifest", filepath.Base(rel))
	}
	for _, check := range checks {
		if _, err := exec.LookPath(check[0]); err != nil {
			return false, fmt.Errorf("%s isn't installed on this runner to check %s", check[0], rel)
		}
	}
	for _, check := range checks {
		if err := runLockfileCheck(ctx, run, filepath.Dir(full), env, rel, check[0], check[1:]...); err != nil {
			// One that timed out or was stopped says nothing of the lockfile.
			return !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled), err
		}
	}
	return false, nil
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
	if err := runIsolatedProc(cctx, cmd); err != nil {
		if cerr := cctx.Err(); cerr != nil {
			return fmt.Errorf("lockfile check for %s (%s %s) didn't finish: %w", rel, bin, strings.Join(args, " "), cerr)
		}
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
