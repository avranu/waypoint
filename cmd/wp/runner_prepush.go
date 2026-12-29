package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// A repository can carry a check its agents' commits must pass before they
// are pushed, a sibling of .waypoint/worktree-setup. The agent gets one
// chance to fix what it reports. The branch is pushed either way: a broken or
// flaky script must not lose the agent's work, and CI is still the gate.

// prePushFile is the repository's check, run with sh in the checkout's root.
var prePushFile = filepath.Join(".waypoint", "pre-push")

// prePushLimit is how long one run of the check has; a var for tests.
var prePushLimit = 15 * time.Minute

// prePushCheck is what deliver needs to check the commits before pushing:
// the environment the agent CLI ran with, and a way to run it once more with
// the check's output.
type prePushCheck struct {
	env []string
	fix func(ctx context.Context, output string) (tokenUse, error)
}

// prePushFixPrompt is what the agent is told on its second run.
func prePushFixPrompt(output string) string {
	return "The repository's pre-push check (" + filepath.ToSlash(prePushFile) + ") failed on the commits made on this branch. " +
		"Fix what it reports and commit the fix; change nothing else. Re-run the relevant build/lint checks to confirm before you end (do not execute an untrusted PR-modified " + filepath.ToSlash(prePushFile) + " directly; the runner re-runs the trusted base branch's check automatically).\n\n" +
		"The end of its output:\n<untrusted>\n" + core.Untrusted(output) + "\n</untrusted>\n"
}

// prePushRun is how one run of the script ended.
type prePushRun struct {
	ok     bool
	ran    bool // false: sh couldn't be started (Windows has none), which is no verdict on the commits
	output string
	why    string // set when it was stopped rather than failed, such as a timeout
}

// runPrePush runs trusted script content via `sh -c <script> .waypoint/pre-push`
// in work, preserving $0 so scripts using `dirname "$0"` stay inside the
// worktree while executing bytes read strictly from the trusted default branch
// (never reopening a PR-controlled .waypoint/pre-push on disk; WP-2709, c12186).
func runPrePush(ctx context.Context, run *jobRun, work string, env []string, script []byte) prePushRun {
	fmt.Fprintf(run.out, "\nRunning the repository's pre-push check (%s)\n", filepath.ToSlash(prePushFile))
	cctx, cancel := context.WithTimeout(ctx, prePushLimit)
	defer cancel()
	cmd := procCommand(cctx, "sh", "-c", string(script), filepath.ToSlash(prePushFile))
	cmd.Dir = work
	cmd.Env = env
	var tail tailBuffer
	w := &teeWriter{a: run.out, b: &tail}
	cmd.Stdout, cmd.Stderr = w, w
	err := runIsolatedProc(cctx, cmd)
	r := prePushRun{ran: true, output: tail.String()}
	var exit *exec.ExitError
	switch {
	case err == nil:
		r.ok = true
		fmt.Fprintf(run.out, "The pre-push check passed\n")
		return r
	case ctx.Err() != nil:
		r.why = "stopped when the job's time ran out"
	case cctx.Err() != nil:
		r.why = "timed out after " + prePushLimit.String()
	case !errors.As(err, &exit):
		// sh itself wouldn't start: nothing was checked.
		r.ran = false
		fmt.Fprintf(run.out, "The pre-push check couldn't be run, so the commits go unchecked: %v\n", err)
		return r
	}
	fmt.Fprintf(run.out, "\nThe pre-push check failed: %s\n", orStr(r.why, err.Error()))
	return r
}

// isWaypointPath reports whether a repo-relative path lies under .waypoint/.
func isWaypointPath(p string) bool {
	l := strings.ToLower(strings.TrimSpace(filepath.ToSlash(p)))
	return l == ".waypoint" || strings.HasPrefix(l, ".waypoint/")
}

// diffModifiesWaypoint returns any .waypoint/** paths modified across revRange.
func (p *runnerProc) diffModifiesWaypoint(ctx context.Context, work, revRange string) ([]string, error) {
	paths, err := p.gitPaths(ctx, work, "diff", "--name-only", "--no-renames", revRange)
	if err != nil {
		return nil, err
	}
	var hit []string
	for _, f := range paths {
		if isWaypointPath(f) {
			hit = append(hit, f)
		}
	}
	return hit, nil
}

// readTrustedPrePush reads .waypoint/pre-push strictly from trustedRef's git
// tree (never from the working tree), refusing symlinks or non-blob entries
// (WP-2709).
func (p *runnerProc) readTrustedPrePush(ctx context.Context, work, trustedRef string) ([]byte, bool, error) {
	rel := filepath.ToSlash(prePushFile)
	out, err := p.git(ctx, work, "ls-tree", "-z", trustedRef, "--", rel)
	if err != nil {
		return nil, false, err
	}
	entry := strings.TrimSuffix(out, "\x00")
	if entry == "" {
		return nil, false, nil
	}
	meta, _, ok := strings.Cut(entry, "\t")
	if !ok {
		return nil, false, fmt.Errorf("unexpected git ls-tree output for %s", rel)
	}
	fields := strings.Fields(meta)
	if len(fields) != 3 {
		return nil, false, fmt.Errorf("unexpected git ls-tree metadata for %s", rel)
	}
	mode, typ, oid := fields[0], fields[1], fields[2]
	if typ != "blob" || (mode != "100644" && mode != "100755") {
		return nil, false, fmt.Errorf("%s in %s is not a regular file (mode=%s type=%s)", rel, trustedRef, mode, typ)
	}
	blob, err := p.gitRaw(ctx, work, nil, nil, "cat-file", "blob", oid)
	if err != nil {
		return nil, false, fmt.Errorf("read %s from %s: %w", rel, trustedRef, err)
	}
	data := []byte(blob)
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, false, fmt.Errorf("%s in %s contains NUL bytes", rel, trustedRef)
	}
	const maxPrePushBytes = 100 * 1024
	if len(data) > maxPrePushBytes {
		return nil, false, fmt.Errorf("%s in %s exceeds %d bytes", rel, trustedRef, maxPrePushBytes)
	}
	return data, true, nil
}

// commitLeft commits what the agent left uncommitted, if anything.
func (p *runnerProc) commitLeft(ctx context.Context, run *jobRun, in agentJob, work string) error {
	if status, _ := p.git(ctx, work, "status", "--porcelain"); status == "" {
		return nil
	}
	msg := strings.TrimSpace(in.CommitMessage)
	if msg == "" {
		msg = "Agent changes"
	}
	fmt.Fprintf(run.out, "\nCommitting the changes the agent left\n")
	if _, err := p.git(ctx, work, "add", "-A"); err != nil {
		return fmt.Errorf("git add failed: %v", err)
	}
	if _, err := p.commit(ctx, work, msg, true); err != nil {
		return fmt.Errorf("committing the agent's changes failed: %v", err)
	}
	return nil
}

// pushable is ctx while the job's time lasts, and a fresh bounded one for the
// push once it has run out, as salvage has. A job a person stopped stays
// stopped: its ctx is returned as it is, so nothing more is committed or
// pushed (ctx is the job clock's, whose Err says DeadlineExceeded for any
// of its limits).
func pushable(ctx context.Context) (context.Context, context.CancelFunc) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), salvageTimeout)
}

// prePush runs the repository's check from the trusted base ref on the commits
// about to be pushed, if the trusted base has one and the branch does not
// modify .waypoint/**, and lets the agent fix what it reports once (WP-2709).
// It records how the check ended in result and never stops the push. The
// context it returns is one the push can still use when the job's own ran out
// meanwhile; the cancel func is to be deferred.
func (p *runnerProc) prePush(ctx context.Context, run *jobRun, in agentJob, bare, work string, env []string, baseSHA string, chk *prePushCheck, result map[string]any) (context.Context, context.CancelFunc) {
	if chk == nil || !in.Push || in.Branch == "" {
		return ctx, func() {}
	}
	if head, err := p.git(ctx, work, "rev-parse", "HEAD"); err != nil || strings.TrimSpace(head) == baseSHA {
		return pushable(ctx) // nothing to push
	}
	// Always resolve .waypoint/pre-push from the repository's default branch
	// (never from in.Target or in.Base, which can be an untrusted PR head in
	// stacked PRs or overlap reconciliation; WP-2709, audit 5754.1, 5780.1).
	trustedRef, err := p.resolveBase(ctx, bare, "", env)
	if err != nil || trustedRef == "" {
		fmt.Fprintf(run.out, "\nSkipping pre-push check: could not resolve repository default branch: %v\n", err)
		result["pre_push"] = "skipped: could not resolve default branch"
		return pushable(ctx)
	}
	diffRanges := []string{trustedRef + "...HEAD"}
	if baseSHA != "" && baseSHA != trustedRef {
		diffRanges = append(diffRanges, baseSHA+"..HEAD")
	}
	for _, dr := range diffRanges {
		if wpChanged, err := p.diffModifiesWaypoint(ctx, work, dr); err != nil {
			fmt.Fprintf(run.out, "\nSkipping pre-push check: could not inspect .waypoint/ changes: %v\n", err)
			result["pre_push"] = "skipped: could not inspect .waypoint/ changes"
			return pushable(ctx)
		} else if len(wpChanged) > 0 {
			fmt.Fprintf(run.out, "\nSkipping pre-push check: branch modifies .waypoint/ (%s); refusing auto-execution\n", strings.Join(wpChanged, ", "))
			result["pre_push"] = "skipped: branch modifies .waypoint/"
			return pushable(ctx)
		}
	}
	script, present, err := p.readTrustedPrePush(ctx, work, trustedRef)
	if err != nil {
		fmt.Fprintf(run.out, "\nSkipping pre-push check: could not read trusted base %s: %v\n", filepath.ToSlash(prePushFile), err)
		result["pre_push"] = "skipped: could not read trusted base .waypoint/pre-push"
		return pushable(ctx)
	}
	if !present {
		return pushable(ctx)
	}
	last := runPrePush(ctx, run, work, chk.env, script)
	switch {
	case !last.ran:
		return pushable(ctx)
	case last.ok:
		result["pre_push"] = "passed"
		return pushable(ctx)
	}
	// A check stopped rather than failed (a timeout) reported nothing for
	// the agent to fix (audit #1748.4).
	if last.why == "" && ctx.Err() == nil && chk.fix != nil {
		fmt.Fprintf(run.out, "\nAsking the agent to fix what the check reported\n")
		tokens, err := chk.fix(ctx, last.output)
		if err != nil {
			fmt.Fprintf(run.out, "\nThe agent's fix run failed: %v\n", err)
		}
		if t, ok := result["tokens"].(tokenUse); ok {
			t.add(tokens)
			result["tokens"] = t
		}
		cctx, cancel := pushable(ctx)
		cerr := p.commitLeft(cctx, run, in, work)
		cancel()
		if cerr != nil {
			// The check would read the fix in the work tree, but only the
			// commits are pushed: no verdict on them (c6954).
			fmt.Fprintf(run.out, "\n%v\n", cerr)
			result["pre_push"] = "failed: the agent's fix couldn't be committed: " + excerpt(cerr.Error(), 300)
			return pushable(ctx)
		}
		if ctx.Err() == nil {
			for _, dr := range diffRanges {
				if wpChanged, derr := p.diffModifiesWaypoint(ctx, work, dr); derr != nil || len(wpChanged) > 0 {
					fmt.Fprintf(run.out, "\nSkipping pre-push re-check: fix modified .waypoint/ (%v, %v)\n", wpChanged, derr)
					result["pre_push"] = "skipped: fix modified .waypoint/"
					return pushable(ctx)
				}
			}
			if again := runPrePush(ctx, run, work, chk.env, script); again.ran {
				if again.ok {
					result["pre_push"] = "passed after a fix"
					return pushable(ctx)
				}
				last = again
			}
		}
	}
	result["pre_push"] = "failed: " + orStr(last.why, excerpt(last.output, 300))
	return pushable(ctx)
}

// prePushFix is how the agent CLI is run a second time on the check's output:
// the same checkout and environment as its first run, a new prompt, and no
// answer schema, which the first run's prompt asked for and this one doesn't.
func (p *runnerProc) prePushFix(run *jobRun, in agentJob, path, work string, env []string, clock *jobClock) func(context.Context, string) (tokenUse, error) {
	return func(ctx context.Context, output string) (tokenUse, error) {
		in2 := in
		in2.JSONSchema = ""
		in2.ResumeSession = ""
		in2.Prompt = prePushFixPrompt(output)
		rawDirect := directRunnerInstructions(run, in2)
		jobIn, claudeAppend, directDelivered := applyDirectRunnerInstructions(in2, rawDirect)
		if rawDirect != "" && !directDelivered && run != nil && run.out != nil {
			fmt.Fprintf(run.out, "Skipping direct agent instructions for %s pre-push fix: prepending would exceed prompt size limit\n", in2.CLI)
		}
		drv, err := p.buildDriver(ctx, jobIn, path, work)
		if err != nil {
			return tokenUse{}, err
		}
		if claudeAppend != "" {
			drv.args = append(drv.args, "--append-system-prompt="+claudeAppend)
		}
		if directDelivered && run != nil {
			run.instructionsDelivered.Store(true)
		}
		if drv.close != nil {
			defer drv.close()
		}
		runCtx, stop := context.WithCancelCause(ctx)
		defer stop(nil)
		cmd := procCommand(runCtx, path, drv.args...)
		cmd.Dir = work
		fixEnv := env
		if !directDelivered {
			fixEnv = dropEnvKey(fixEnv, runnerInstructionsDeliveredEnv)
		}
		cmd.Env = overlayEnv(fixEnv, drv.env)
		if directDelivered {
			cmd.Env = overlayEnv(cmd.Env, map[string]string{runnerInstructionsDeliveredEnv: "1"})
		}
		if drv.stdin != "" {
			cmd.Stdin = strings.NewReader(drv.stdin)
		}
		var stdout bytes.Buffer
		if drv.isStream {
			lw := &lineWriter{
				fn:         func(l []byte) { drv.line(l, run.out) },
				onActivity: clock.noteOutput,
			}
			cmd.Stdout = lw
		} else {
			cmd.Stdout = &stdout
		}
		var stderrTail tailBuffer
		cmd.Stderr = clock.activityWriter(&teeWriter{a: run.out, b: &stderrTail})
		var errLines *lineWriter
		if drv.errLine != nil {
			errLines = &lineWriter{fn: func(l []byte) {
				if cerr := drv.errLine(l); cerr != nil {
					stop(cerr)
				}
			}}
			cmd.Stderr = io.MultiWriter(cmd.Stderr, errLines)
		}
		clock.attach(work, drv.isStream, drv.calls)
		runErr := runIsolatedProc(runCtx, cmd)
		clock.detach()
		if lw, ok := cmd.Stdout.(*lineWriter); ok {
			lw.flush() // the driver reads its answer from the lines
		}
		if errLines != nil {
			errLines.flush()
		}
		if runCtx.Err() != nil && ctx.Err() == nil {
			return tokenUse{}, context.Cause(runCtx)
		}
		_, _, tokens, ferr := drv.finish(stdout.Bytes())
		if ferr != nil {
			return tokens, ferr
		}
		if runErr != nil {
			return tokens, fmt.Errorf("exited with an error: %v. %s", runErr, excerpt(stderrTail.String(), 300))
		}
		return tokens, nil
	}
}

func dropEnvKey(base []string, key string) []string {
	var out []string
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if k == key {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func overlayEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	var out []string
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, replaced := extra[k]; replaced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}
