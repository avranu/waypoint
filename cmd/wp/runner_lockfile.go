package main

import (
	"context"
	"encoding/json"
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

// verifyExemptLockfiles verifies each modified dependency lockfile that was
// exempted from ProtectPaths before pushing (WP-2219): structural checks
// always run offline, and CLI lockfile checks (uv lock --check, cargo
// metadata --locked) run when the tool is installed on the runner.
func verifyExemptLockfiles(ctx context.Context, run *jobRun, work string, env []string, globs, files []string) error {
	locks := exemptedLockfiles(globs, files)
	if len(locks) == 0 {
		return nil
	}
	for _, rel := range locks {
		if strings.HasPrefix(rel, "/") || slices.Contains(strings.Split(rel, "/"), "..") {
			continue
		}
		full := filepath.Join(work, filepath.FromSlash(rel))
		data, err := os.ReadFile(full) // #nosec G304 -- repo-relative path from git diff
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("lockfile check for %s: %v", rel, err)
		}
		dir := filepath.Dir(full)
		switch filepath.Base(rel) {
		case "uv.lock":
			if !strings.Contains(string(data), "version =") {
				return fmt.Errorf("lockfile check failed for %s: file does not look like a valid uv.lock", rel)
			}
			if _, err := exec.LookPath("uv"); err == nil {
				if err := runLockfileCheck(ctx, run, dir, env, rel, "uv", "lock", "--check"); err != nil {
					return err
				}
			}
		case "Cargo.lock":
			s := string(data)
			if !strings.Contains(s, "[[package]]") && !strings.Contains(s, "version =") {
				return fmt.Errorf("lockfile check failed for %s: file does not look like a valid Cargo.lock", rel)
			}
			if _, err := exec.LookPath("cargo"); err == nil {
				if err := runLockfileCheck(ctx, run, dir, env, rel, "cargo", "metadata", "--locked", "--format-version", "1", "--no-deps"); err != nil {
					return err
				}
			}
		case "package-lock.json":
			var parsed struct {
				LockfileVersion int `json:"lockfileVersion"`
			}
			if err := json.Unmarshal(data, &parsed); err != nil || parsed.LockfileVersion <= 0 {
				return fmt.Errorf("lockfile check failed for %s: invalid package-lock.json (missing or invalid lockfileVersion)", rel)
			}
		case "pnpm-lock.yaml":
			if !strings.Contains(string(data), "lockfileVersion:") {
				return fmt.Errorf("lockfile check failed for %s: missing lockfileVersion in pnpm-lock.yaml", rel)
			}
		case "go.sum":
			if err := verifyGoSum(rel, string(data)); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyGoSum(rel, content string) error {
	for i, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || !strings.HasPrefix(fields[2], "h1:") {
			return fmt.Errorf("lockfile check failed for %s: malformed go.sum line %d", rel, i+1)
		}
	}
	return nil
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
