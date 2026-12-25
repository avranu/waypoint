package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

var errNoT3 = errors.New("t3 (T3 Code CLI) isn't installed on this machine")

// lookPathT3 finds the `t3` binary; swapped in tests.
var lookPathT3 = func() (string, error) { return exec.LookPath("t3") }

// runT3 invokes the `t3` CLI; swapped in tests.
var runT3 = func(ctx context.Context, dir string, env []string, stdin []byte, args ...string) (string, error) {
	bin, err := lookPathT3()
	if err != nil {
		return "", errNoT3
	}
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- t3 with fixed subcommands and validated model/task arguments
	cmd.Dir = dir
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("t3 %s: %v: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// t3Env is the environment for invoking the `t3` CLI: keeps runner vars T3
// needs (HOME, PATH, T3CODE_HOME, XDG_RUNTIME_DIR) without leaking Waypoint
// tokens or API keys.
func t3Env() []string {
	return withRunnerVars(autopilotStartEnv(), "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "T3CODE_HOME")
}

// t3WorktreeBase picks the base git ref for a new T3 worktree: stack base if
// provided, else the remote's default branch (origin/HEAD -> origin/main),
// else HEAD.
func t3WorktreeBase(ctx context.Context, root, stackBase string) string {
	if s := strings.TrimSpace(stackBase); s != "" {
		return s
	}
	if out, err := tidyGit(ctx, root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if ref := strings.TrimSpace(out); ref != "" {
			return ref
		}
	}
	for _, ref := range []string{"origin/main", "origin/master", "main", "master"} {
		if _, err := tidyGit(ctx, root, "rev-parse", "--verify", "--quiet", ref); err == nil {
			return ref
		}
	}
	return "HEAD"
}

// t3BranchName picks an unused local branch name for task key: autopilot-wp-12,
// autopilot-wp-12-2, …
func t3BranchName(ctx context.Context, root, key string) string {
	slug := strings.ToLower(key)
	for i := 1; i <= 50; i++ {
		name := "autopilot-" + slug
		if i > 1 {
			name = fmt.Sprintf("autopilot-%s-%d", slug, i)
		}
		if _, err := tidyGit(ctx, root, "show-ref", "--verify", "--quiet", "refs/heads/"+name); err != nil {
			return name
		}
	}
	return fmt.Sprintf("autopilot-%s-%d", slug, time.Now().Unix())
}

// parseT3ThreadStart extracts threadId and worktreePath from `t3 thread start --json` output.
func parseT3ThreadStart(raw string) (threadID, worktreePath string) {
	id, wt, _ := parseT3ThreadStartFull(raw)
	return id, wt
}

func parseT3ThreadStartFull(raw string) (threadID, worktreePath, branch string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", ""
	}
	// Find the JSON object in case stderr/warnings preceded it.
	if i := strings.IndexByte(s, '{'); i >= 0 {
		s = s[i:]
	}
	var flat struct {
		ThreadID     string `json:"threadId"`
		WorktreePath string `json:"worktreePath"`
		Branch       string `json:"branch"`
		Thread       *struct {
			ThreadID     string `json:"threadId"`
			WorktreePath string `json:"worktreePath"`
			Branch       string `json:"branch"`
		} `json:"thread"`
	}
	if json.Unmarshal([]byte(s), &flat) == nil {
		if flat.Thread != nil {
			return cmpStr(flat.Thread.ThreadID, flat.ThreadID), cmpStr(flat.Thread.WorktreePath, flat.WorktreePath), cmpStr(flat.Thread.Branch, flat.Branch)
		}
		return flat.ThreadID, flat.WorktreePath, flat.Branch
	}
	// Fallback: plain thread ID on last non-empty line.
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" && !strings.ContainsAny(line, " \t") {
			return line, "", ""
		}
	}
	return "", "", ""
}

// t3WorktreeForBranch finds the checked-out worktree path for branch via git
// when `t3 thread start --json` omitted worktreePath.
func t3WorktreeForBranch(ctx context.Context, root, branch string) string {
	if branch == "" {
		return ""
	}
	wtOut, err := tidyGit(ctx, root, "worktree", "list", "--porcelain")
	if err != nil {
		return ""
	}
	wantRef := "refs/heads/" + branch
	for _, w := range parseWorktrees(wtOut) {
		if w.branch == wantRef || w.branch == branch {
			return w.path
		}
	}
	return ""
}

func isT3MissingProjectError(err error, out string) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error() + " " + out)
	return strings.Contains(low, "project not found") ||
		strings.Contains(low, "no project") ||
		strings.Contains(low, "unknown project") ||
		strings.Contains(low, "not a registered project")
}

// execAutopilotStartT3 starts a T3 Code thread in a fresh git worktree for an
// autopilot task (WP-2241).
func (p *runnerProc) execAutopilotStartT3(ctx context.Context, run *jobRun, in autopilotJob, dir string, spec core.AutopilotModelSpec) outcome {
	say := func(format string, a ...any) { fmt.Fprintf(run.out, format+"\n", a...) }
	held := func(reason, format string, a ...any) outcome {
		d := fmt.Sprintf(format, a...)
		say("held: %s", d)
		return outcome{State: "done", Result: autopilotResult{Outcome: "held", Reason: reason, Detail: d}}
	}
	if _, err := lookPathT3(); err != nil {
		return held("no_t3", "%v", errNoT3)
	}
	// Find the main checkout root without requiring Claude Code's trust dialog.
	wtOut, err := tidyGit(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return held("no_worktree", "no worktree for this session: %s isn't in a git repository", dir)
	}
	wts := parseWorktrees(wtOut)
	if len(wts) == 0 || wts[0].bare {
		return held("no_worktree", "no worktree for this session: the repository has no main checkout to start from")
	}
	root, err := resolveDir(wts[0].path, p.allowed)
	if err != nil {
		return held("no_worktree", "no worktree for this session: %v", err)
	}
	base := autopilotResult{Via: "t3"}
	projKey, _, _ := strings.Cut(in.Key, "-")
	preLaunchCtx, preLaunchCancel := context.WithTimeout(ctx, maxPreTaskPhaseBudget)
	preLaunch := p.runPreTaskPreLaunch(preLaunchCtx, root, projKey, in.Key, say)
	preLaunchCancel()
	if w := preLaunch.warningText(); w != "" {
		base.Warning = strings.TrimSpace(base.Warning + " " + w)
	}
	if preLaunch.Blocked {
		return held(preLaunch.holdReason(), "%s", preLaunch.BlockReason)
	}
	// T3 makes the worktree and starts the agent in one call, and a started
	// thread can't be stopped, so a blocking post_worktree step could only run
	// once the agent is already at work and could never hold it. Hold here,
	// before the task is claimed, rather than launch past the gate.
	if gates := postWorktreeSteps(preLaunch.Plan, true); len(gates) > 0 {
		return held("pre_task_blocked", "T3 starts the agent as soon as it makes the worktree, so the blocking post-worktree pre-task steps (%s) can't run first; pick a Claude Code model for this project (wp autopilot set --model claude) or make those steps non-blocking", strings.Join(gates, ", "))
	}
	preNotes := append([]string{}, preLaunch.Notes...)
	if wanted, err := p.stepWantedStrict(ctx, in.Step, run.id); err != nil {
		return held("server_unreachable", "couldn't confirm with Waypoint that this step is still wanted, so no T3 thread was started: %v", err)
	} else if !wanted {
		say("the step no longer wants this job: nothing started")
		return outcome{State: "done", Result: autopilotResult{Outcome: "unwanted"}}
	}
	// Without git_sync the new worktree would branch from stale refs, as the
	// tmux path's FetchIfNew guards against (audit 2540.14).
	if !preLaunch.GitSynced {
		fctx, fcancel := context.WithTimeout(ctx, fetchTimeout)
		if _, err := tidyGit(fctx, root, "fetch", "--quiet", "origin"); err != nil {
			say("note: fetch failed (%v); starting from the refs as they are", err)
		}
		fcancel()
	}
	worktreeBase := t3WorktreeBase(ctx, root, preLaunch.StackBase)
	branch := t3BranchName(ctx, root, in.Key)

	// Claim the task via prestart wp next so the prompt carries the full task
	// brief and Waypoint holds the claim for the new session's agent identity.
	// Fail closed: if claiming fails (e.g. another session already took it),
	// never launch a duplicate T3 thread.
	env := append(autopilotEnv(os.Environ(), "", in.Agent, p.c.server(), run.token), "WAYPOINT_PRESTART=1")
	nctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	answer, nextErr := runWpNext(nctx, root, env, in.Key, "--assigned")
	cancel()
	if nextErr != nil {
		w := "wp next " + in.Key + " failed: " + firstLine(strings.TrimSpace(answer)+" "+nextErr.Error())
		return held("claim_failed", "couldn't claim %s before starting T3 thread: %s", in.Key, w)
	}
	prompt := promptWithPreTaskNotes(in, answer, nil, dedupeStrings(preNotes))
	if err := p.noteTyped(ctx, in.Step, run.id, "", prompt); err != nil {
		return held("typed", "its prompt couldn't be recorded with Waypoint, so the T3 thread wasn't started: %v", err)
	}
	if wanted, err := p.stepWantedStrict(ctx, in.Step, run.id); err != nil {
		return held("server_unreachable", "couldn't confirm with Waypoint before launching T3 thread: %v", err)
	} else if !wanted {
		say("the step no longer wants this job: nothing started")
		return outcome{State: "done", Result: autopilotResult{Outcome: "unwanted"}}
	}
	title := strings.TrimSpace(in.Key + " " + truncRunes(in.Title, 80))
	launchModel := resolveT3ModelForProvider(spec.Provider, spec.Model)
	args := []string{
		"thread", "start",
		"--provider", spec.Provider,
		"--model", launchModel,
		"--title", title,
		"--worktree", worktreeBase,
		"--branch", branch,
		"--json",
		root, "-",
	}
	tEnv := t3Env()
	tctx, tcancel := context.WithTimeout(ctx, 2*time.Minute)
	out, startErr := runT3(tctx, root, tEnv, []byte(prompt), args...)
	if startErr != nil && isT3MissingProjectError(startErr, out) {
		say("registering %s as a T3 project and retrying", root)
		if addOut, addErr := runT3(tctx, root, tEnv, nil, "project", "add", root); addErr != nil {
			tcancel()
			return failed("couldn't register %s in T3: %v (%s)", root, addErr, strings.TrimSpace(addOut))
		}
		out, startErr = runT3(tctx, root, tEnv, []byte(prompt), args...)
	}
	tcancel()
	if startErr != nil {
		return failed("couldn't start T3 thread: %v", startErr)
	}
	threadID, wtPath, reportedBranch := parseT3ThreadStartFull(out)
	actualBranch := cmpStr(reportedBranch, branch)
	if wtPath == "" {
		wtPath = t3WorktreeForBranch(ctx, root, actualBranch)
	}
	say("started T3 thread %s (%s) on branch %s from %s", cmpStr(threadID, "(unknown id)"), spec.Label, actualBranch, worktreeBase)
	// T3 makes the worktree itself and the agent starts at once, so setup and
	// the post_worktree pre-task steps (none of them blocking: those held the
	// launch above) can only follow it here, alongside the agent.
	if wtPath == "" {
		if len(postWorktreeSteps(preLaunch.Plan, false)) > 0 || fileExists(filepath.Join(root, autopilotSetupFile)) {
			w := "T3 didn't report the worktree path, so worktree setup and post-worktree pre-task steps were skipped"
			base.Warning = strings.TrimSpace(base.Warning + " " + w)
			say("%s", w)
		}
	} else {
		if fileExists(filepath.Join(wtPath, autopilotSetupFile)) {
			if w := runWorktreeSetup(ctx, run, wtPath, "", in.Agent); w != "" {
				base.Warning = strings.TrimSpace(base.Warning + " " + w)
			}
		}
		postCtx, postCancel := context.WithTimeout(ctx, maxPreTaskPhaseBudget)
		postOut := p.runPreTaskPostWorktree(postCtx, preLaunch.Plan, preLaunch.LocalRepo, wtPath, projKey, in.Key, "", say)
		postCancel()
		if w := postOut.warningText(); w != "" {
			base.Warning = strings.TrimSpace(base.Warning + " " + w)
		}
		if postOut.Blocked {
			w := "a blocking post-worktree step failed after the T3 thread had started: " + postOut.BlockReason
			base.Warning = strings.TrimSpace(base.Warning + " " + w)
			say("%s", w)
		}
	}
	base.Outcome = "started"
	base.Branch = actualBranch
	base.T3ThreadID = threadID
	base.Worktree = wtPath
	if threadID != "" {
		base.Detail = fmt.Sprintf("%s · thread %s", spec.Label, truncRunes(threadID, 12))
	} else {
		base.Detail = spec.Label
	}
	return outcome{State: "done", Result: base}
}
