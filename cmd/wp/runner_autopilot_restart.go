package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// relaunch is how a session's process is started again.
type relaunch struct {
	respawn        bool
	shell          string
	dir            string
	bin            string
	args           []string
	env            []string
	shellDir, cdTo string
	root           string
	worktree       bool
	ended          string
}

// procInfo is what the restart reads about a process.
type procInfo struct {
	PPID int
	Comm string
	Args []string
	Dir  string
}

// Seams for tests: /proc and whether a process still runs.
var (
	procOf = func(pid int) (procInfo, error) {
		base := filepath.Join("/proc", strconv.Itoa(pid))
		var p procInfo
		stat, err := os.ReadFile(filepath.Join(base, "stat")) // #nosec G304 -- a process of this user's, found through Claude Code's registry or tmux
		if err != nil {
			return p, err
		}
		at := bytes.LastIndexByte(stat, ')')
		if at < 0 {
			return p, fmt.Errorf("can't read /proc/%d/stat", pid)
		}
		if f := strings.Fields(string(stat[at+1:])); len(f) > 1 {
			p.PPID, _ = strconv.Atoi(f[1])
		}
		comm, _ := os.ReadFile(filepath.Join(base, "comm")) // #nosec G304 -- as above
		p.Comm = strings.TrimSpace(string(comm))
		cmdline, _ := os.ReadFile(filepath.Join(base, "cmdline")) // #nosec G304 -- as above
		for _, a := range bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0}) {
			p.Args = append(p.Args, string(a))
		}
		p.Dir, _ = os.Readlink(filepath.Join(base, "cwd"))
		return p, nil
	}
	pidAlive = processAlive
)

// paneShells are the shells that take a typed command line.
var paneShells = map[string]bool{"bash": true, "zsh": true, "fish": true, "sh": true, "dash": true, "ksh": true, "mksh": true}

// planRelaunch says how the session process pid in pane can be started
// again, or why it can't (then it is left alone).
func planRelaunch(ctx context.Context, socket, pane string, pid int) (*relaunch, string) {
	me, err := procOf(pid)
	if err != nil {
		return nil, "its process can't be read"
	}
	if len(me.Args) == 0 || filepath.Base(me.Args[0]) != "claude" {
		return nil, "it wasn't started as claude"
	}
	out, err := runTmux(ctx, socket, nil, "display-message", "-p", "-t", pane, "#{pane_pid}")
	if err != nil {
		return nil, "tmux doesn't name the pane's process"
	}
	panePID, _ := strconv.Atoi(strings.TrimSpace(out))
	rl := &relaunch{dir: me.Dir, bin: me.Args[0], args: withUnattendedSettings(withRemoteControl(relaunchArgs(me.Args[1:])))}
	switch panePID {
	case pid:
		rl.respawn = true
		if !filepath.IsAbs(rl.bin) {
			rl.bin = claudeOnPath(rl.bin)
		}
	case me.PPID:
		sh, err := procOf(panePID)
		if err != nil || !paneShells[sh.Comm] {
			return nil, "it runs under " + cmpStr(sh.Comm, "a program") + ", not a shell"
		}
		rl.shell, rl.shellDir = sh.Comm, sh.Dir
	default:
		return nil, "it doesn't run straight in its pane"
	}
	if rl.dir == "" {
		return nil, "its folder can't be read"
	}
	return rl, ""
}

// claudeOnPath is the claude a respawned pane runs: tmux starts it with its
// own environment, whose PATH may not have it.
func claudeOnPath(name string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if p := filepath.Join(home, ".local", "bin", name); fileExists(p) {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

// relaunchFlags are the flags a restarted session keeps, with whether each
// takes a value. Everything else is dropped: a prompt, a session to resume or
// a name belong to the old session, and an unknown flag might take a value
// that can't be told from a prompt.
var relaunchFlags = map[string]bool{
	"--rc": false, "--remote-control": false, "--remote-control-session-name-prefix": true,
	"--dangerously-skip-permissions": false, "--allow-dangerously-skip-permissions": false,
	"--model": true, "--permission-mode": true, "--effort": true, "--agent": true, "--fallback-model": true,
	"--add-dir": true, "--settings": true, "--setting-sources": true, "--mcp-config": true, "--strict-mcp-config": false,
	"--chrome": false, "--no-chrome": false, "--ide": false, "--verbose": false,
}

// relaunchArgs keeps args' flags that a restart passes on (relaunchFlags).
// --remote-control's optional name is dropped: the new session gets its own.
func relaunchArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		name, _, inline := strings.Cut(args[i], "=")
		takes, ok := relaunchFlags[name]
		switch {
		case !ok:
		case name == "--rc" || name == "--remote-control":
			out = append(out, name)
		case !takes || inline:
			out = append(out, args[i])
		case i+1 < len(args):
			out = append(out, args[i], args[i+1])
			i++
		}
	}
	return out
}

// commandLine is the line that starts the session again.
func (rl *relaunch) commandLine() string {
	var parts []string
	if len(rl.env) > 0 {
		parts = append(parts, "env")
		for _, kv := range rl.env {
			parts = append(parts, shellWord(kv))
		}
	}
	parts = append(parts, shellWord(rl.bin))
	for _, a := range rl.args {
		parts = append(parts, shellWord(a))
	}
	line := strings.Join(parts, " ")
	if rl.cdTo != "" {
		line = "cd " + shellWord(rl.cdTo) + " && " + line
	}
	return line
}

// shellWord quotes s for sh, bash, zsh and fish alike, unless it needs none.
func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:@%+,") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// restartSession exits session s, starts Claude Code again in its pane and
// gives the new session the next task's prompt. The step's last word and the
// screen checks have passed.
func (p *runnerProc) restartSession(ctx context.Context, run *jobRun, in autopilotJob, dir string, s *ccSession, socket, pane string, rl *relaunch) outcome {
	say := func(format string, a ...any) { fmt.Fprintf(run.out, format+"\n", a...) }
	held := func(reason, format string, a ...any) outcome {
		d := fmt.Sprintf(format, a...)
		say("held: %s", d)
		return outcome{State: "done", Result: autopilotResult{Outcome: "held", Reason: reason, Detail: d}}
	}
	base := autopilotResult{Via: "restart", Warning: p.planWorktree(ctx, rl)}
	if base.Warning != "" {
		say("%s", base.Warning)
	}
	jobStart := time.Now()
	projKey, _, _ := strings.Cut(in.Key, "-")
	// Track pre-task budget separately from worktree-setup time so a slow
	// .waypoint/worktree-setup never starves a blocking 600s post_worktree
	// custom command (audit 2530.1).
	preLaunchStart := time.Now()
	preLaunchCtx, preLaunchCancel := context.WithTimeout(ctx, maxPreTaskPhaseBudget)
	// Always resolve the pre-task plan even when rl.root is empty so blocking
	// pre-task gates and server errors fail closed before /exit (audit 2472.2).
	preLaunch := p.runPreTaskPreLaunch(preLaunchCtx, rl.root, projKey, in.Key, say)
	preLaunchCancel()
	preTaskSpent := time.Since(preLaunchStart)
	// preparedSinceIdle: pre-task steps or worktree preparation ran since the
	// session was seen idle, so it is looked at again before /exit (audit
	// 2540.46).
	preparedSinceIdle := preLaunch.Plan != nil
	if w := preLaunch.warningText(); w != "" {
		base.Warning = strings.TrimSpace(base.Warning + " " + w)
	}
	if preLaunch.Blocked {
		return held(preLaunch.holdReason(), "%s", preLaunch.BlockReason)
	}
	preNotes := append([]string{}, preLaunch.Notes...)

	// Prepare the new task's worktree and run setup + ALL post_worktree
	// pre-task blocks BEFORE typing /exit (including when reusing the idle
	// session's own worktree) so any blocking failure or slow setup holds
	// without killing the running session (audit 2455.4, 2455.5, 2472.1).
	worktree := ""
	worktreeNamePicked := ""
	setupRan := false
	if !rl.worktree && hasBlockingPostWorktree(preLaunch.Plan) {
		return held("pre_task_blocked", "blocking post_worktree pre-task step requires a worktree")
	}
	if !rl.worktree && preLaunch.StackBase != "" && hasBlockingStackBase(preLaunch.Plan) {
		return held("pre_task_blocked", "blocking stack_base_detect requires a worktree to stack onto %s", preLaunch.StackBase)
	}
	pinnedWorktree := false
	if rl.worktree {
		// Reuse a pinned structured stage worktree when it already exists under
		// .claude/worktrees/ so clean-session transitions stay on the same branch
		// without clobbering unpushed stage commits (WP-2076 + WP-2075).
		if in.Worktree != "" {
			picked, fallbackReason := resolvePinnedWorktreeNameForPID(ctx, rl.root, in.Worktree, s.PID, say)
			if picked != "" {
				worktreeNamePicked = picked
				pinnedWorktree = true
			} else if fallbackReason != "" {
				base.Warning = strings.TrimSpace(base.Warning + " " + fallbackReason)
				preNotes = append(preNotes, fallbackReason)
			}
		}
		if worktreeNamePicked == "" {
			// Allow reusing the idle session's own locked worktree before /exit (audit 2481.4).
			worktreeNamePicked = worktreeNameForPID(ctx, rl.root, in.Key, s.PID)
		}
		if worktreeNamePicked == "" {
			return held("no_worktree", "no worktree for this session: every name for %s is taken", in.Key)
		}
		worktree = filepath.Join(rl.root, autopilotWorktrees, worktreeNamePicked)
		// Always clear dead-owner locks and missing-folder records before
		// preparing; freeStaleLocks only unlocks locks whose owner PID is gone
		// so s.PID's own live lock is never disturbed here.
		freeStaleLocks(ctx, rl.root, in.Key, say)
		if pinnedWorktree {
			freeStaleWorktreeLock(ctx, rl.root, worktree, say)
		}
		prepOpts := worktreePrepOpts{
			StackBase:     preLaunch.StackBase,
			BlockingStack: hasBlockingStackBase(preLaunch.Plan),
			FetchIfNew:    !preLaunch.GitSynced,
			Pinned:        pinnedWorktree,
		}
		if wt, created, stacked, prepWarn, prepErr := p.prepareAutopilotWorktree(ctx, rl.root, worktreeNamePicked, prepOpts, say); prepErr != nil {
			if hasBlockingPostWorktree(preLaunch.Plan) || (!pinnedWorktree && preLaunch.StackBase != "" && hasBlockingStackBase(preLaunch.Plan)) {
				return held("pre_task_blocked", "couldn't prepare worktree for blocking pre-task step: %v", prepErr)
			}
			say("pre-launch worktree prepare skipped (%v); Claude Code will create %s", prepErr, worktree)
		} else if wt != "" {
			worktree = wt
			if prepWarn != "" {
				base.Warning = strings.TrimSpace(base.Warning + " " + prepWarn)
				preNotes = append(preNotes, prepWarn)
			}
			if !pinnedWorktree && preLaunch.StackBase != "" && !stacked && hasBlockingStackBase(preLaunch.Plan) {
				return held("pre_task_blocked", "worktree %s is not based on blocking stack base %s", worktree, preLaunch.StackBase)
			}
			effectiveStackBase := ""
			if stacked {
				effectiveStackBase = preLaunch.StackBase
			}
			if note := stackNoteForWorktree(preLaunch.Plan, stacked); note != "" {
				preNotes = append(preNotes, note)
			}
			// Run worktree setup under the job's ctx (not preTaskCtx) so it
			// keeps its full 10m autopilotSetupLimit, and only mark setupRan
			// on success so failed setups are retried (audit 2516.1).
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
		preparedSinceIdle = true
	}

	// Refuse to type /exit if pre-task/setup work left too little time before
	// the server's 30m autopilotRunningJobMax cutoff (leaving 9m for ~8m05s
	// post-/exit waits when setup already ran, or 19m when setup still needs
	// to run after /exit; audit 2481.2, 2503.1, 2516.9).
	preExitLimit := restartPreExitMaxElapsed
	if setupStillToRun(rl.root, worktree, setupRan) {
		preExitLimit = restartPreExitMaxNoSetup
	}
	if time.Since(jobStart) >= preExitLimit {
		return held("pre_task_timeout", "pre-task preparation left too little time before the autopilot job deadline to restart safely")
	}

	// Re-verify session idle status, empty input box, and stepWanted right
	// before sending /exit whenever pre-task/worktree preparation ran above
	// (audit 2455.3).
	if preparedSinceIdle {
		if cur, err := readCCSession(claudeConfigDir(), s.PID); err != nil {
			return held("gone", "the session exited while pre-task steps ran")
		} else if cur.Status != "idle" {
			return held("busy", "the session became %s while pre-task steps ran", cmpStr(cur.Status, "busy"))
		}
		if box, err := readPenBox(ctx, socket, pane); err != nil {
			return held("screen", "can't read its tmux pane after pre-task steps: %v", err)
		} else if !box.found {
			return held("screen", "its input box isn't on the screen after pre-task steps")
		} else if box.text != "" {
			return held("draft", "%s: it waits until that is sent or cleared", draftHeldWhy(box.text, ""))
		}
		if !p.stepWanted(ctx, in.Step, run.id) {
			say("the step no longer wants this job: nothing typed")
			return outcome{State: "done", Result: autopilotResult{Outcome: "unwanted"}}
		}
	}
	var unshipped chan []string
	ended := func(format string, a ...any) outcome {
		d := fmt.Sprintf(format, a...)
		say("ended, but %s", d)
		r := base
		r.Outcome, r.Detail = "cleared", d
		if unshipped != nil {
			r.Unshipped = <-unshipped
		}
		return outcome{State: "done", Result: r}
	}
	keepPane := false
	if rl.respawn {
		out, _ := runTmux(ctx, socket, nil, "show-options", "-p", "-v", "-t", pane, "remain-on-exit")
		if keepPane = strings.TrimSpace(out) != "on"; keepPane {
			if _, err := runTmux(ctx, socket, nil, "set-option", "-p", "-t", pane, "remain-on-exit", "on"); err != nil {
				return failed("can't keep its pane open across the restart: %v", err)
			}
			defer func() {
				_, _ = runTmux(context.WithoutCancel(ctx), socket, nil, "set-option", "-p", "-u", "-t", pane, "remain-on-exit")
			}()
		}
	}
	say("restarting session %s in tmux pane %s", in.CLIID, pane)
	if _, err := runTmux(ctx, socket, nil, "send-keys", "-t", pane, "-l", "/exit"); err != nil {
		return failed("%v", err)
	}
	if _, err := runTmux(ctx, socket, nil, "send-keys", "-t", pane, "Enter"); err != nil {
		return failed("%v", err)
	}
	var pressed time.Time
	gone := func() bool {
		if !pidAlive(s.PID) {
			return true
		}
		if time.Since(pressed) > 3*time.Second {
			if screen, err := runTmux(ctx, socket, nil, "capture-pane", "-p", "-t", pane); err == nil && keepWorktreeDialog(screen) {
				say("keeping the worktree at Claude Code's question")
				pressed = time.Now()
				_, _ = runTmux(ctx, socket, nil, "send-keys", "-t", pane, "Enter")
			}
		}
		return false
	}
	if !waitUntil(ctx, 30*time.Second, gone) {
		return failed("typed /exit, but Claude Code was still running 30 s later")
	}
	// Always lift stale locks after the old session has exited (including any
	// lock left by s.PID or a crashed earlier stage on a pinned worktree) so
	// Claude Code's --worktree never meets an orphaned lock.
	if rl.root != "" {
		freeStaleLocks(ctx, rl.root, in.Key, say)
		if pinnedWorktree && worktree != "" {
			freeStaleWorktreeLock(ctx, rl.root, worktree, say)
		}
	}
	if rl.worktree && worktreeNamePicked != "" {
		rl.args = append([]string{"--worktree", worktreeNamePicked}, rl.args...)
	}
	if rl.root != "" {
		spare := worktree
		if !rl.worktree {
			spare = rl.dir
		}
		base.Kept = p.sweepWorktrees(ctx, run, in, rl, spare)
		unshipped = make(chan []string, 1)
		go func() { unshipped <- p.noteUnshipped(ctx, run, in, rl) }()
	}
	line := rl.commandLine()
	if rl.respawn {
		dead := func() bool {
			out, _ := runTmux(ctx, socket, nil, "display-message", "-p", "-t", pane, "#{pane_dead}")
			return strings.TrimSpace(out) == "1"
		}
		if !waitUntil(ctx, 10*time.Second, dead) {
			return ended("its pane didn't come free to start Claude Code again")
		}
		if _, err := runTmux(ctx, socket, nil, "respawn-pane", "-t", pane, "-c", rl.dir, line); err != nil {
			return ended("Claude Code couldn't be started again in its pane: %v", err)
		}
	} else {
		atShell := func() bool {
			out, _ := runTmux(ctx, socket, nil, "display-message", "-p", "-t", pane, "#{pane_current_command}")
			return strings.TrimSpace(out) == rl.shell
		}
		if !waitUntil(ctx, 10*time.Second, atShell) {
			return ended("its pane didn't come back to %s to start Claude Code again", rl.shell)
		}
		if _, err := runTmux(ctx, socket, nil, "send-keys", "-t", pane, "-l", " "+line); err != nil {
			return ended("Claude Code couldn't be started again: %v", err)
		}
		if _, err := runTmux(ctx, socket, nil, "send-keys", "-t", pane, "Enter"); err != nil {
			return ended("its command line was typed and not sent (press Enter there): %v", err)
		}
	}
	ccDir := claudeConfigDir()
	var next *ccSession
	if !waitUntil(ctx, time.Minute, func() bool { next = findPaneSession(ccDir, pane, s.PID); return next != nil }) {
		return ended("Claude Code was started again and no session showed up in its pane within a minute")
	}
	say("new session %s", next.SessionID)
	if rl.worktree {
		dir = rl.root
	}
	if worktree != "" {
		if waitUntil(ctx, 10*time.Second, func() bool { return dirExists(worktree) }) {
			dir = worktree
			if !setupRan {
				if w := runWorktreeSetup(ctx, run, worktree, next.SessionID, in.Agent); w != "" {
					base.Warning = strings.TrimSpace(base.Warning + " " + w)
				}
			}
		} else {
			return ended("the new session's worktree didn't appear at %s, so it isn't prompted from the checkout", worktree)
		}
	}
	done := p.promptSession(ctx, run, in, dir, socket, pane, next.PID, next.SessionID, base, dedupeStrings(preNotes))
	if r, ok := done.Result.(autopilotResult); ok && unshipped != nil {
		r.Unshipped = <-unshipped
		done.Result = r
	}
	return done
}

// findPaneSession is the running session in pane other than process not's.
func findPaneSession(dir, pane string, not int) *ccSession {
	files, _ := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- Claude Code's own session registry
		if err != nil {
			continue
		}
		var s ccSession
		if json.Unmarshal(b, &s) != nil || s.SessionID == "" || s.PID == not || !strings.HasSuffix(s.Tmux, "."+pane) || !pidAlive(s.PID) {
			continue
		}
		return &s
	}
	return nil
}

// waitUntil polls ok until it holds or limit passes.
func waitUntil(ctx context.Context, limit time.Duration, ok func() bool) bool {
	end := time.Now().Add(limit)
	for {
		if ok() {
			return true
		}
		if !time.Now().Before(end) || !sleepCtx(ctx, autopilotPoll) {
			return false
		}
	}
}

// resolvePinnedWorktreeNameForPID validates a pinned structured stage worktree
// path against <root>/.claude/worktrees/<single-child> and returns its name if
// it is a registered git worktree unlocked by other processes (ignoring
// allowPID, the restarting session itself). When it falls back, fallbackReason
// explains why so both the run log and the next stage's prompt record it
// (WP-2076, WP-2075).
func resolvePinnedWorktreeNameForPID(ctx context.Context, root, pinned string, allowPID int, say func(string, ...any)) (name, fallbackReason string) {
	if pinned == "" {
		return "", ""
	}
	fallback := func(format string, a ...any) (string, string) {
		msg := fmt.Sprintf(format, a...)
		if say != nil {
			say("%s", msg)
		}
		return "", msg
	}
	if !dirExists(pinned) {
		return fallback("pinned worktree %s does not exist; falling back to a fresh worktree", pinned)
	}
	wtBase := filepath.Join(root, autopilotWorktrees)
	rel, err := filepath.Rel(tidyReal(wtBase), tidyReal(pinned))
	if err != nil || rel == "" || rel == "." || strings.HasPrefix(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		return fallback("pinned worktree %s is outside %s; falling back to a fresh worktree", pinned, wtBase)
	}
	if !isRegisteredWorktree(ctx, root, pinned) {
		return fallback("pinned worktree %s is not a registered git worktree; falling back to a fresh worktree", pinned)
	}
	if lockedByOtherExcept(ctx, root, pinned, allowPID) {
		return fallback("pinned worktree %s is locked by another process; falling back to a fresh worktree", pinned)
	}
	return rel, ""
}

// freeStaleWorktreeLock unlocks path if it is a registered worktree whose lock
// owner PID is dead (WP-1370, WP-2076), without touching live locks.
func freeStaleWorktreeLock(ctx context.Context, root, path string, say func(format string, a ...any)) {
	if root == "" || path == "" {
		return
	}
	repo, err := worktreeRepoAt(ctx, root)
	if err != nil {
		return
	}
	want := tidyReal(path)
	_, held := reclaimWhere(ctx, repo, root, func(w tidyWorktree) bool {
		return tidyReal(w.path) == want
	}, "")
	for _, t := range held.taken {
		if say != nil {
			say("took over %s: the agent that locked it is gone", t)
		}
	}
}

// pickRestartWorktree chooses the worktree name for an autopilot restart and
// reports whether it is reusing an existing pinned structured-stage worktree
// (reusedPinned=true) vs. picking/creating a fresh worktree (reusedPinned=false).
// Callers (including pre-task worktree preparation) must preserve the existing
// checkout and commits without recreating or re-stacking when reusedPinned is true.
func pickRestartWorktree(ctx context.Context, root, key, pinned string, say func(string, ...any)) (name string, reusedPinned bool) {
	return pickRestartWorktreeWith(ctx, root, key, pinned, lockedByOther, worktreeName, say)
}

// pickRestartWorktreeWith is pickRestartWorktree with injectable lock and
// fresh-worktree pickers so callers picking a worktree before /exit (e.g.
// pre-task worktree prep) can ignore the idle session's own PID.
func pickRestartWorktreeWith(
	ctx context.Context,
	root, key, pinned string,
	isLocked func(context.Context, string, string) bool,
	freshPick func(context.Context, string, string) string,
	say func(string, ...any),
) (name string, reusedPinned bool) {
	if pinned != "" {
		if name = resolvePinnedWorktreeNameWith(ctx, root, pinned, isLocked, say); name != "" {
			return name, true
		}
	}
	if freshPick == nil {
		freshPick = worktreeName
	}
	return freshPick(ctx, root, key), false
}

// resolvePinnedWorktreeName validates a pinned structured stage worktree path
// against <root>/.claude/worktrees/<single-child> and returns its name if it
// exists, is a registered non-main git worktree (when root is a git repo), and
// is unlocked, logging why it falls back otherwise (2465.26, 2465.27).
func resolvePinnedWorktreeName(ctx context.Context, root, pinned string, say func(string, ...any)) string {
	return resolvePinnedWorktreeNameWith(ctx, root, pinned, lockedByOther, say)
}

// resolvePinnedWorktreeNameWith is resolvePinnedWorktreeName with an injectable
// lock predicate (e.g. ignoring the idle session's own PID when picking a
// worktree before /exit).
func resolvePinnedWorktreeNameWith(ctx context.Context, root, pinned string, isLocked func(context.Context, string, string) bool, say func(string, ...any)) string {
	if pinned == "" {
		return ""
	}
	if !dirExists(pinned) {
		if say != nil {
			say("pinned worktree %s does not exist; creating a fresh worktree", pinned)
		}
		return ""
	}
	wtBase := tidyReal(filepath.Join(root, autopilotWorktrees))
	realPinned := tidyReal(pinned)
	rel, err := filepath.Rel(wtBase, realPinned)
	if err != nil || rel == "" || rel == "." || strings.HasPrefix(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		if say != nil {
			say("pinned worktree %s is outside %s; creating a fresh worktree", pinned, wtBase)
		}
		return ""
	}
	// When root is a git repository, require pinned to be a registered non-main
	// git worktree so git commands cannot silently walk up to the main checkout.
	if repo, rerr := worktreeRepoAt(ctx, root); rerr == nil {
		w := repo.find(realPinned)
		if w == nil || w.main {
			if say != nil {
				say("pinned worktree %s is not a registered git worktree; creating a fresh worktree", pinned)
			}
			return ""
		}
	}
	if isLocked != nil && isLocked(ctx, root, realPinned) {
		if say != nil {
			say("pinned worktree %s is locked by another process; creating a fresh worktree", pinned)
		}
		return ""
	}
	return rel
}
