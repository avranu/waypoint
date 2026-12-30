package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// autopilotStartWait is how long a new session has to show up.
var autopilotStartWait = time.Minute

// launchTmux runs tmux to start a session. Under systemd the first tmux of a
// machine would be a child of the runner's service and die with it, so it
// starts in a scope of its own. tmux runs with a job's environment, not the
// runner's: the first tmux of a machine keeps what it is started with.
var launchTmux = func(ctx context.Context, args ...string) (string, error) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		return "", errNoTmux
	}
	env := withRunnerVars(autopilotStartEnv(), "TMUX_TMPDIR")
	if os.Getenv("INVOCATION_ID") != "" {
		if sr, err := exec.LookPath("systemd-run"); err == nil {
			argv := append([]string{"--user", "--scope", "--collect", "--quiet", "--", bin}, args...)
			cmd := exec.CommandContext(ctx, sr, argv...) // #nosec G204 -- tmux with a fixed subcommand; the task key is checked against keyRE
			cmd.Env = withRunnerVars(env, "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS")
			if out, err := cmd.CombinedOutput(); err == nil {
				return string(out), nil
			}
			for i, a := range args {
				if a == "-s" && i+1 < len(args) {
					kill := exec.CommandContext(ctx, bin, "kill-session", "-t", args[i+1]) // #nosec G204 -- the session name this start chose
					kill.Env = env
					_ = kill.Run()
					break
				}
			}
		}
	}
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- tmux with a fixed subcommand; the task key is checked against keyRE
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("tmux %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// withRunnerVars is env and the runner's value of each of keys that is set.
func withRunnerVars(env []string, keys ...string) []string {
	out := append([]string{}, env...)
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// autopilotStartEnv is the new session's whole environment, beside what tmux
// gives a pane: a job's (WP-418), so the runner's token, keys and SSH agent
// stay behind and it is unattended (WP-270). Waypoint's config directory
// comes along: it is where the session's hooks find their sign-in. TERM is
// tmux's, not the runner's.
func autopilotStartEnv() []string {
	extra := map[string]string{}
	if v := os.Getenv("WAYPOINT_CONFIG_DIR"); v != "" {
		extra["WAYPOINT_CONFIG_DIR"] = v
	}
	var out []string
	for _, kv := range jobEnv(os.Environ(), extra, false) {
		if k, _, _ := strings.Cut(kv, "="); k != "TERM" && k != "COLORTERM" {
			out = append(out, kv)
		}
	}
	return out
}

// autopilotStartShell replaces the environment of a pane with the arguments
// after it: a tmux server that is already running hands every new session its
// own, so setting variables couldn't remove any. tmux's own stay: they say
// which pane this is.
const autopilotStartShell = `exec env -i TMUX="$TMUX" TMUX_PANE="$TMUX_PANE" TERM="$TERM" "$@"`

// autopilotStartingPrefix names a tmux session while a runner is still
// starting it. Such a session outlives a runner that dies, and Waypoint then
// counts the start as failed and tries another, so a runner that starts up
// ends those it left behind (reapInterruptedStarts). Once the session has its
// task it is renamed. The runner's id keeps a second runner's starts out of it.
func autopilotStartingPrefix(runner int64) string {
	return fmt.Sprintf("wp-start-%d-", runner)
}

// reapInterruptedStarts ends the sessions an earlier run of this runner was
// still starting when it stopped.
func (p *runnerProc) reapInterruptedStarts(ctx context.Context) {
	out, err := runTmux(ctx, "", nil, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		return
	}
	for _, name := range strings.Fields(out) {
		if strings.HasPrefix(name, autopilotStartingPrefix(p.id)) {
			p.logf("Ending %s: this runner stopped while it was starting it", name)
			_, _ = runTmux(ctx, "", nil, "kill-session", "-t", name)
		}
	}
}

// runnerFeatureList is what this wp can do. "autopilot_start" needs tmux on
// the machine, "autopilot_t3" needs the t3 CLI, so autopilot picks a runner
// that can start the requested session kind.
func runnerFeatureList() []string {
	out := []string{core.FeatureWorkClock, "confine", core.FeatureReviewDiff, "autopilot", "audit", "audit-scope", "autopilot_review", "request_lane", "message_lane", "gateway_agent", "gateway_lane", "task_kickoff", core.FeatureAgentLane, core.FeatureLightLane, core.FeatureTieredHelpers, core.FeatureStaggerDrain, core.FeatureEscalatedModel, core.FeatureUnreported, core.FeatureGatewayHelpers}
	if _, err := exec.LookPath("tmux"); err == nil {
		out = append(out, "autopilot_start", core.FeatureTmuxMessage)
	}
	if _, err := exec.LookPath("t3"); err == nil {
		out = append(out, core.FeatureAutopilotT3, core.FeatureT3Message)
	}
	if objectiveFeature() {
		out = append(out, core.FeatureObjective)
	}
	if runtime.GOOS == "linux" {
		out = append(out, "sandbox_drill")
	}
	if _, err := resolveOpenLLMsConfig(); err == nil {
		out = append(out, core.FeatureOpenLLMs)
	}
	if img := strings.TrimSpace(os.Getenv("WP_CODEQL_IMAGE")); img != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := codeqlDockerClient.HasImage(ctx, img)
		cancel()
		if err == nil {
			out = append(out, core.FeatureCodeql)
		} else {
			out = append(out, core.FeatureCodeqlMissingImage)
		}
	}
	return out
}

func (p *runnerProc) execAutopilotStart(ctx context.Context, run *jobRun, in autopilotJob) outcome {
	say := func(format string, a ...any) { fmt.Fprintf(run.out, format+"\n", a...) }
	held := func(reason, format string, a ...any) outcome {
		d := fmt.Sprintf(format, a...)
		say("held: %s", d)
		return outcome{State: "done", Result: autopilotResult{Outcome: "held", Reason: reason, Detail: d}}
	}
	dir, err := resolveDir(in.Dir, p.allowed)
	if err != nil {
		return failed("%v", err)
	}
	if !keyRE.MatchString(in.Key) {
		return failed("bad task key %q", in.Key)
	}
	var tmuxModel string
	if strings.TrimSpace(in.Model) != "" {
		spec, err := core.ParseAutopilotModel(in.Model)
		if err != nil {
			return failed("bad autopilot model %q: %v", in.Model, err)
		}
		if spec.Surface == "t3" {
			return p.execAutopilotStartT3(ctx, run, in, dir, spec)
		}
		tmuxModel = spec.Model
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		return held("no_tmux", "%v", errNoTmux)
	}
	rl := &relaunch{dir: dir, respawn: true}
	if w := p.planWorktree(ctx, rl); w != "" {
		return held("no_worktree", "%s", w)
	} else if !rl.worktree {
		return held("no_worktree", "no worktree can be made in %s", dir)
	}
	rl.ended = ""
	name := worktreeName(ctx, rl.root, in.Key)
	if name == "" {
		return held("no_worktree", "no worktree for this session: every name for %s is taken", in.Key)
	}
	worktree := filepath.Join(rl.root, autopilotWorktrees, name)
	freeStaleLocks(ctx, rl.root, in.Key, say)
	base := autopilotResult{Via: "start", Kept: p.sweepWorktrees(ctx, run, in, rl, worktree)}
	jobStart := time.Now()
	projKey, _, _ := strings.Cut(in.Key, "-")
	// Track pre-task budget separately from worktree-setup time so a slow
	// .waypoint/worktree-setup never starves a blocking 600s post_worktree
	// custom command (audit 2530.1).
	preLaunchStart := time.Now()
	preLaunchCtx, preLaunchCancel := context.WithTimeout(ctx, maxPreTaskPhaseBudget)
	preLaunch := p.runPreTaskPreLaunch(preLaunchCtx, rl.root, projKey, in.Key, say)
	preLaunchCancel()
	preTaskSpent := time.Since(preLaunchStart)
	if w := preLaunch.warningText(); w != "" {
		base.Warning = strings.TrimSpace(base.Warning + " " + w)
	}
	if preLaunch.Blocked {
		return held(preLaunch.holdReason(), "%s", preLaunch.BlockReason)
	}
	preNotes := append([]string{}, preLaunch.Notes...)
	if wanted, err := p.stepWantedStrict(ctx, in.Step, run.id); err != nil {
		return held("server_unreachable", "couldn't confirm with Waypoint that this step is still wanted: %v", err)
	} else if !wanted {
		say("the step no longer wants this job: nothing started")
		return outcome{State: "done", Result: autopilotResult{Outcome: "unwanted"}}
	}
	// Prepare the worktree (using RecommendedBase when stack_base_detect found
	// one) and run worktree setup + post_worktree pre-task blocks BEFORE
	// launching Claude Code so refs, setup, and blocking gates settle first (WP-2075, H10).
	setupRan := false
	prepOpts := worktreePrepOpts{
		StackBase:     preLaunch.StackBase,
		BlockingStack: hasBlockingStackBase(preLaunch.Plan),
		// Without git_sync a new worktree would start from stale refs (audit
		// 2540.14).
		FetchIfNew: !preLaunch.GitSynced,
	}
	if wt, created, stacked, prepWarn, prepErr := p.prepareAutopilotWorktree(ctx, rl.root, name, prepOpts, say); prepErr != nil {
		// Fail closed if any blocking post_worktree or blocking stack_base step
		// depends on the prepared worktree (audit 2455.5).
		if hasBlockingPostWorktree(preLaunch.Plan) || (preLaunch.StackBase != "" && hasBlockingStackBase(preLaunch.Plan)) {
			return held("pre_task_blocked", "couldn't prepare worktree for blocking pre-task step: %v", prepErr)
		}
		say("pre-launch worktree prepare skipped (%v); Claude Code will create %s", prepErr, worktree)
	} else if wt != "" {
		worktree = wt
		if prepWarn != "" {
			base.Warning = strings.TrimSpace(base.Warning + " " + prepWarn)
			preNotes = append(preNotes, prepWarn)
		}
		if preLaunch.StackBase != "" && !stacked && hasBlockingStackBase(preLaunch.Plan) {
			return held("pre_task_blocked", "worktree %s is not based on blocking stack base %s", worktree, preLaunch.StackBase)
		}
		effectiveStackBase := ""
		if stacked {
			effectiveStackBase = preLaunch.StackBase
		}
		if note := stackNoteForWorktree(preLaunch.Plan, stacked); note != "" {
			preNotes = append(preNotes, note)
		}
		// Run worktree setup under the job's ctx (not preTaskCtx) so it keeps
		// its full 10-minute autopilotSetupLimit, and only mark setupRan when
		// it succeeds so retries/post-launch can recover a failed setup (2516.1).
		if created || fileExists(filepath.Join(worktree, autopilotSetupFile)) {
			if w := runWorktreeSetup(ctx, run, worktree, "", in.Agent); w != "" {
				base.Warning = strings.TrimSpace(base.Warning + " " + w)
			} else {
				setupRan = true
			}
		}
		postBudget := max(maxPreTaskPhaseBudget-preTaskSpent, 0)
		postCtx, postCancel := context.WithTimeout(ctx, postBudget)
		postOut := p.runPreTaskPostWorktree(postCtx, preLaunch.Plan, preLaunch.LocalRepo, worktree, projKey, in.Key, effectiveStackBase, say)
		postCancel()
		if w := postOut.warningText(); w != "" {
			base.Warning = strings.TrimSpace(base.Warning + " " + w)
		}
		preNotes = append(preNotes, postOut.Notes...)
		if postOut.Blocked {
			return held(postOut.holdReason(), "%s", postOut.BlockReason)
		}
	}
	// Refuse to launch tmux if pre-task + setup left too little time before the
	// 30m autopilot job deadline (audit 2541.1).
	preLaunchLimit := restartPreExitMaxElapsed
	if setupStillToRun(rl.root, worktree, setupRan) {
		preLaunchLimit = restartPreExitMaxNoSetup
	}
	if time.Since(jobStart) >= preLaunchLimit {
		return held("pre_task_timeout", "pre-task preparation left too little time before the autopilot job deadline to start safely")
	}
	tmuxName := fmt.Sprintf("%s%s-%d", autopilotStartingPrefix(p.id), name, run.id)
	args := []string{"new-session", "-d", "-P", "-F", "#{pane_id}", "-s", tmuxName, "-c", rl.root, "-x", "200", "-y", "50"}
	args = append(args, "--", "/bin/sh", "-c", autopilotStartShell, "sh")
	set := run.launch.forDir(rl.root)
	args = append(args, autopilotStartEnv()...)
	args = append(args, set.env()...)
	args = append(args, claudeOnPath("claude"))
	claudeArgs := set.applyTo([]string{"--worktree", name})
	if tmuxModel != "" {
		claudeArgs = append(claudeArgs, "--model", tmuxModel)
	}
	args = append(args, claudeArgs...)
	args = append(args, "--settings", unattendedSettings)
	out, err := launchTmux(ctx, args...)
	if err != nil {
		return failed("couldn't start tmux: %v", err)
	}
	pane := strings.TrimSpace(out)
	if !strings.HasPrefix(pane, "%") {
		_, _ = runTmux(context.WithoutCancel(ctx), "", nil, "kill-session", "-t", tmuxName)
		return failed("tmux didn't name the new pane (%q)", pane)
	}
	say("started Claude Code in tmux session %s, pane %s", tmuxName, pane)
	giveUp := func(res autopilotResult) outcome {
		bg := context.WithoutCancel(ctx)
		if screen, err := runTmux(bg, "", nil, "capture-pane", "-p", "-t", pane); err == nil {
			say("its screen:\n%s", strings.TrimRight(screen, "\n "))
		}
		_, _ = runTmux(bg, "", nil, "kill-session", "-t", tmuxName)
		return outcome{State: "done", Result: res}
	}
	ended := func(format string, a ...any) outcome {
		d := fmt.Sprintf(format, a...)
		say("gave up: %s", d)
		r := base
		r.Outcome, r.Detail = "cleared", d
		return giveUp(r)
	}
	ccDir := claudeConfigDir()
	var next *ccSession
	if !waitUntil(ctx, autopilotStartWait, func() bool { next = findPaneSession(ccDir, pane, 0); return next != nil }) {
		return ended("Claude Code was started in tmux and no session showed up within a minute")
	}
	say("new session %s", next.SessionID)
	if !waitUntil(ctx, 10*time.Second, func() bool { return dirExists(worktree) }) {
		return ended("the new session's worktree didn't appear at %s", worktree)
	}
	if !setupRan {
		if w := runWorktreeSetup(ctx, run, worktree, next.SessionID, in.Agent); w != "" {
			base.Warning = strings.TrimSpace(base.Warning + " " + w)
		}
	}
	if wanted, err := p.stepWantedStrict(ctx, in.Step, run.id); err != nil {
		return ended("couldn't confirm with Waypoint that this step is still wanted: %v", err)
	} else if !wanted {
		say("the step no longer wants this job: closing the new session")
		return giveUp(autopilotResult{Outcome: "unwanted"})
	}
	o := p.promptSession(ctx, run, in, worktree, "", pane, next.PID, next.SessionID, base, dedupeStrings(preNotes))
	r, ok := o.Result.(autopilotResult)
	if ok && (r.Outcome == "cleared" || r.Outcome == "unwanted") {
		return giveUp(r)
	}
	if _, err := runTmux(context.WithoutCancel(ctx), "", nil, "rename-session", "-t", tmuxName, fmt.Sprintf("wp-%s-%d", name, run.id)); err != nil && ok {
		r.Warning = strings.TrimSpace(r.Warning + fmt.Sprintf(" couldn't rename tmux session %s, so the runner's next restart ends it: %v", tmuxName, err))
		o.Result = r
	}
	return o
}
