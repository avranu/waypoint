package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Variables so tests can shorten liveness and polling cadences cleanly.
var (
	// clockEvery is how often the clock checks slot waits, work limits, and liveness.
	clockEvery = time.Second
	// procSampleEvery is how often the clock samples /proc and worktree git state
	// for a running agent job.
	procSampleEvery = 30 * time.Second
	// hangQuietTimeout is how long a streaming agent with no open tool call or
	// background child may show no output, no git progress, and no meaningful
	// process CPU/IO (while not waiting) before the runner stops it as hung.
	hangQuietTimeout = stallQuiet
	// hangToolQuietTimeout is the quiet limit while a tool call or background
	// child process is running (covering slow silent builds/commands on any OS).
	hangToolQuietTimeout = 30 * time.Minute
	// hangNonStreamQuietTimeout is the quiet limit for non-streaming CLIs (whose
	// stdout is buffered until exit) when /proc is readable and shows no activity.
	hangNonStreamQuietTimeout = 20 * time.Minute
	// activeWorkGrace is how recently an agent must have shown real progress to
	// keep working past its soft WorkTimeout toward the hard wall ceiling.
	activeWorkGrace = 5 * time.Minute
	// hangCPUTicks and hangIOBytes are the minimum /proc deltas in a sample
	// interval that count as real process work (reusing stallWorkCPU from
	// stalled.go to filter idle timer noise).
	hangCPUTicks uint64 = stallWorkCPU
	hangIOBytes  uint64 = 4096

	sampleWorkdirProcsFn = sampleWorkdirProcs
)

var (
	errWorkLimit = errors.New("the agent used up its time to work")
	errJobHung   = errors.New("the agent appeared hung")
	errPollLoop  = errors.New("the agent entered a polling loop")
)

const (
	stopReasonWallTimeout = "wall_timeout"
	stopReasonWorkLimit   = "work_limit"
	stopReasonHung        = "hung"
	stopReasonSpinLoop    = "spin_loop"
	stopReasonPollLoop    = "poll_loop"
)

// workdirProcSample summarizes live non-zombie processes owned by this user
// inside (or descending from) a job's worktree.
type workdirProcSample struct {
	procs    map[procKey]uint64 // pid+start -> cpu ticks (own + reaped children)
	io       map[procKey]uint64 // pid+start -> rchar+wchar (only when /proc/<pid>/io is readable)
	cpu      uint64             // sum of cpu ticks across matched procs
	ioSum    uint64             // sum of io bytes across matched procs
	waiting  bool               // any process in the job tree is an explicit wp waiter (pr/ci/request wait, slot, test)
	hasChild bool               // more than one live process in the job tree (e.g. backgrounded Bash child)
}

// procSampleActive reports whether cur shows meaningful CPU or I/O work
// compared to prev: either any persistent process advanced meaningfully, or
// total CPU/I/O (which folds reaped short-lived children into their parent's
// cutime+cstime) advanced meaningfully. Raw PID churn without CPU or I/O
// (such as a `while :; do sleep 2; done` loop) does not count as progress.
func procSampleActive(prev, cur workdirProcSample) bool {
	for k, cpu := range cur.procs {
		if was, ok := prev.procs[k]; ok && cpu >= was+hangCPUTicks {
			return true
		}
	}
	for k, n := range cur.io {
		if was, ok := prev.io[k]; ok && n >= was+hangIOBytes {
			return true
		}
	}
	if cur.cpu >= prev.cpu+hangCPUTicks {
		return true
	}
	if len(cur.io) > 0 && len(prev.io) > 0 && cur.ioSum >= prev.ioSum+hangIOBytes {
		return true
	}
	return false
}

// clockCtx reports context.DeadlineExceeded when the work limit or hang
// detector ended it, as the wall limit does, so a check of this context for a
// timeout holds for all three. Use context.Cause to distinguish errJobHung,
// errWorkLimit, and the wall deadline.
type clockCtx struct{ context.Context }

func (c clockCtx) Err() error {
	err := c.Context.Err()
	if err != nil {
		cause := context.Cause(c.Context)
		if errors.Is(cause, errWorkLimit) || errors.Is(cause, errJobHung) || errors.Is(cause, errPollLoop) {
			return context.DeadlineExceeded
		}
	}
	return err
}

type clockPhase int

const (
	clockIdle clockPhase = iota
	clockRunning
	clockFinished
)

type jobClock struct {
	start       time.Time
	wall        time.Duration
	work        time.Duration
	path        string
	r           *slotWaitReader
	ctx         context.Context
	stop        context.CancelCauseFunc
	now         func() time.Time
	sampleProcs func(string) (workdirProcSample, bool)

	mu                sync.Mutex
	phase             clockPhase
	workDir           string
	gitDir            string
	commonDir         string
	streaming         bool
	calls             *callClock
	quietSince        time.Time
	lastActivity      time.Time
	lastSampleAt      time.Time
	hasProcSample     bool
	procReadable      bool
	procWaiting       bool
	procHasChild      bool
	prevProc          workdirProcSample
	prevGitStamp      string
	pollBaselineSet   bool
	pollBaselineOK    bool
	pollBaselineDirty string
	extended          bool
	delivering        bool
	hungWhy           string
	stopKind          string
	pollTripKind      pollKind
}

// jobClock starts the clock of an agent job: the returned context ends at
// the wall limit run.timeout, when the agent appears hung (no output, git
// progress, or process CPU/IO while not waiting on a test slot, or a
// degenerate identical-tool-call loop), or when the agent reaches workTimeout
// without ongoing active progress (active work continues up to run.timeout).
// cancel ends it and the clock's watcher, logs how long the job waited, and
// removes the waits file.
func (p *runnerProc) jobClock(ctx context.Context, run *jobRun, workTimeout int) (context.Context, context.CancelFunc, *jobClock) {
	wctx, wcancel := context.WithTimeout(ctx, run.timeout)
	cctx, stop := context.WithCancelCause(wctx)
	c := &jobClock{
		start:       time.Now(),
		wall:        run.timeout,
		ctx:         cctx,
		stop:        stop,
		now:         time.Now,
		sampleProcs: sampleWorkdirProcsFn,
	}
	if w := time.Duration(workTimeout) * time.Second; w > 0 && w < run.timeout {
		c.work = w
	}
	err := os.MkdirAll(filepath.Join(p.cacheDir(), "work"), 0o750)
	if err == nil {
		c.path = filepath.Join(p.cacheDir(), "work", fmt.Sprintf("job%d.slotwaits", run.id))
		if err = os.WriteFile(c.path, nil, 0o600); err == nil {
			_ = os.Chmod(c.path, 0o666) // #nosec G302 -- holds only wait and got lines
			c.r = newSlotWaitReader(c.path)
			c.r.start = c.start
		}
	}
	if err != nil {
		c.path = ""
		fmt.Fprintf(run.out, "Couldn't make the file its commands note their waits for a test slot in, so those waits count as work in this job, and the runner counts it as holding a slot all along: %v\n", err)
	}
	aj := run.job
	p.setSlotState(aj, c.r == nil)
	var once sync.Once
	end, watched := make(chan struct{}), make(chan struct{})
	cancel := func() {
		once.Do(func() {
			close(end)
			stop(nil)
			wcancel()
			<-watched
			if c.r != nil {
				if total, _ := c.r.read(c.now()); total >= time.Minute {
					if c.work > 0 {
						fmt.Fprintf(run.out, "Waited %s for a test slot; that time didn't count against its %s of work.\n", total.Round(time.Minute), c.work.Round(time.Second))
					} else {
						fmt.Fprintf(run.out, "Waited %s for a test slot, inside its %s limit.\n", total.Round(time.Minute), c.wall.Round(time.Second))
					}
				}
				_ = os.Remove(c.path)
			}
			p.setSlotState(aj, false)
		})
	}
	go func() {
		defer close(watched)
		c.watch(p, run, end)
	}()
	return clockCtx{cctx}, cancel, c
}

// attach enables liveness, progress, and hang monitoring while the CLI
// subprocess runs in work. Starting the CLI counts as activity, so a job that
// reaches attach already past its soft work target (a long setup, or the
// pre-push fix run) isn't stopped on the first tick before it can print.
// A run attached after detach (the pre-push fix run) is part of delivery: it
// keeps hang detection and the wall limit but not the soft work limit.
func (c *jobClock) attach(work string, streaming bool, calls *callClock) {
	if c == nil {
		return
	}
	gitDir, commonDir := resolveWorktreeGitDirs(work)
	stamp := worktreeGitStamp(gitDir, commonDir)
	now := c.now()
	c.mu.Lock()
	c.phase = clockRunning
	c.workDir = work
	c.gitDir = gitDir
	c.commonDir = commonDir
	c.streaming = streaming
	c.calls = calls
	c.quietSince = now
	c.lastActivity = now
	c.lastSampleAt = time.Time{}
	c.hasProcSample = false
	c.procReadable = false
	c.procWaiting = false
	c.procHasChild = false
	c.prevProc = workdirProcSample{}
	c.prevGitStamp = stamp
	c.clearPollBaselineLocked()
	c.stopKind = ""
	c.pollTripKind = pollNone
	c.mu.Unlock()
}

// detach stops liveness monitoring once the CLI subprocess has exited.
// It transitions the clock to clockFinished and marks the job delivering, so
// the soft work limit cannot cancel post-exit commit, pre-push (including the
// agent's fix run, which attaches again) or push while the hard wall limit
// still holds.
func (c *jobClock) detach() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.phase = clockFinished
	c.delivering = true
	c.mu.Unlock()
}

// noteOutput records observed output or stream activity from the running CLI.
func (c *jobClock) noteOutput() {
	if c == nil {
		return
	}
	now := c.now()
	c.mu.Lock()
	c.lastActivity = now
	c.quietSince = now
	c.mu.Unlock()
}

// activityWriter wraps w so any non-whitespace write records CLI activity.
func (c *jobClock) activityWriter(w io.Writer) io.Writer {
	return &clockActivityWriter{w: w, clock: c}
}

type clockActivityWriter struct {
	w     io.Writer
	clock *jobClock
}

func (a *clockActivityWriter) Write(p []byte) (int, error) {
	if len(bytes.TrimSpace(p)) > 0 && a.clock != nil {
		a.clock.noteOutput()
	}
	return a.w.Write(p)
}

// hungReason returns why the hang or polling-loop detector stopped the job, or "".
func (c *jobClock) hungReason() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hungWhy
}

// pollKind returns the typed polling-loop category when errPollLoop stopped
// the job, or pollNone.
func (c *jobClock) pollKind() pollKind {
	if c == nil {
		return pollNone
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pollTripKind
}

// stopReason returns the structured stop reason recorded by the clock for cause.
func (c *jobClock) stopReason(cause error) string {
	if c != nil {
		c.mu.Lock()
		k := c.stopKind
		c.mu.Unlock()
		if k != "" {
			return k
		}
	}
	switch {
	case errors.Is(cause, errPollLoop):
		return stopReasonPollLoop
	case errors.Is(cause, errJobHung):
		return stopReasonHung
	case errors.Is(cause, errWorkLimit):
		return stopReasonWorkLimit
	default:
		return stopReasonWallTimeout
	}
}

// env is what puts the waits file in the agent's environment.
func (c *jobClock) env() []string {
	if c.path == "" {
		return nil
	}
	return []string{slotWaitsEnv + "=" + c.path}
}

// watch looks at the waits file and running-process liveness every clockEvery:
// it tells the runner whether the job holds a slot (WP-1915), stops hung or
// spin-looping agents early, and lets actively progressing agents continue
// past their soft work target toward the wall safety ceiling.
func (c *jobClock) watch(p *runnerProc, run *jobRun, end <-chan struct{}) {
	aj := run.job
	t := time.NewTicker(clockEvery)
	defer t.Stop()
	holding := c.r == nil
	for {
		select {
		case <-end:
			return
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		now := c.now()
		var waited time.Duration
		var waitingSince time.Time
		held := c.r == nil
		if c.r != nil {
			waited, waitingSince, held = c.r.scan(now)
		}
		p.setSlotState(aj, held)
		if held != holding {
			holding = held
			p.wake()
		}
		if c.stepLiveness(run, now, waited, !waitingSince.IsZero()) {
			return
		}
	}
}

// noteGitProgressLocked updates activity and resets spin state when the
// worktree git stamp changed. Only a new commit or branch move (the stamp's
// HEAD and ref parts) also ends a polling streak and its working-tree
// baseline: the index's stat changes whenever something refreshes it, a
// `git status` in the polling loop included, which is no progress. Caller
// must hold c.mu.
func (c *jobClock) noteGitProgressLocked(stamp string, now time.Time) bool {
	if stamp == "" || stamp == c.prevGitStamp {
		return false
	}
	committed := gitStampCommitPart(stamp) != gitStampCommitPart(c.prevGitStamp)
	c.prevGitStamp = stamp
	c.lastActivity = now
	c.quietSince = now
	if c.calls != nil {
		c.calls.resetSpin()
		if committed {
			c.calls.resetPoll()
			c.clearPollBaselineLocked()
		}
	}
	return true
}

// clearPollBaselineLocked forgets the polling streak's working-tree baseline.
// Caller must hold c.mu.
func (c *jobClock) clearPollBaselineLocked() {
	c.pollBaselineSet = false
	c.pollBaselineOK = false
	c.pollBaselineDirty = ""
}

// gitStampCommitPart is the HEAD and branch-ref part of a worktreeGitStamp,
// without the index's stat.
func gitStampCommitPart(stamp string) string {
	if i := strings.LastIndexByte(stamp, '|'); i >= 0 {
		return stamp[:i]
	}
	return stamp
}

// stepLiveness evaluates hang detection, polling/spin-loop circuit breakers,
// and the soft work limit for one tick. Returns true when it stopped the job context.
func (c *jobClock) stepLiveness(run *jobRun, now time.Time, waited time.Duration, slotWaiting bool) bool {
	c.mu.Lock()
	running := c.phase == clockRunning
	workDir := c.workDir
	gitDir := c.gitDir
	commonDir := c.commonDir
	calls := c.calls
	pollBaselineSet := c.pollBaselineSet
	needSample := running && (c.lastSampleAt.IsZero() || now.Sub(c.lastSampleAt) >= procSampleEvery)
	if running && slotWaiting {
		c.quietSince = now
	}
	c.mu.Unlock()

	if running && calls != nil && gitDir != "" {
		active := calls.pollActive()
		if !active && pollBaselineSet {
			c.mu.Lock()
			if c.phase == clockRunning {
				c.clearPollBaselineLocked()
			}
			c.mu.Unlock()
		} else if active && !pollBaselineSet {
			// Record working-tree dirty state once when a polling streak begins,
			// so earlier uncommitted edits don't falsely reset the breaker while
			// new shell-driven edits made during the streak DO reset it.
			// A failed read is recorded too (not OK), so it isn't retried
			// every tick; without a baseline only a commit or an edit tool
			// ends the streak.
			dirty, ok := worktreeDirtyStamp(workDir)
			c.mu.Lock()
			if c.phase == clockRunning && !c.pollBaselineSet {
				c.pollBaselineSet = true
				c.pollBaselineOK = ok
				c.pollBaselineDirty = dirty
			}
			c.mu.Unlock()
		}
	}

	if running && !slotWaiting && calls != nil {
		if what := calls.spun(); what != "" {
			// Check git state immediately before stopping so a commit made
			// between periodic samples clears the spin counter rather than
			// being beaten by the 1s tick.
			stamp := worktreeGitStamp(gitDir, commonDir)
			c.mu.Lock()
			if c.phase == clockRunning {
				if !c.noteGitProgressLocked(stamp, now) {
					if curWhat := calls.spun(); curWhat != "" {
						c.hungWhy = fmt.Sprintf("repeated the same tool call %d times in a row: `%s`", spinLoopLimit, curWhat)
						c.stopKind = stopReasonSpinLoop
						c.stop(errJobHung)
						c.mu.Unlock()
						return true
					}
				}
			}
			c.mu.Unlock()
		}
		if reason, _ := calls.pollTripped(); reason != "" {
			stamp := worktreeGitStamp(gitDir, commonDir)
			dirty, dirtyOK := "", false
			if gitDir != "" {
				dirty, dirtyOK = worktreeDirtyStamp(workDir)
			}
			c.mu.Lock()
			if c.phase == clockRunning {
				// A commit made since the last sample ends the streak (and with it
				// the trip); an index refresh alone doesn't.
				c.noteGitProgressLocked(stamp, now)
				if curReason, curKind := calls.pollTripped(); curReason != "" {
					if gitDir != "" && dirtyOK && c.pollBaselineSet && c.pollBaselineOK && dirty != c.pollBaselineDirty {
						// A shell command edited tracked files in the worktree during
						// the polling streak; treat that as real progress and reset.
						c.pollBaselineDirty = dirty
						c.lastActivity = now
						c.quietSince = now
						calls.resetPoll()
					} else {
						c.hungWhy = curReason
						c.stopKind = stopReasonPollLoop
						c.pollTripKind = curKind
						c.stop(errPollLoop)
						c.mu.Unlock()
						return true
					}
				}
			}
			c.mu.Unlock()
		}
	}

	if needSample {
		stamp := worktreeGitStamp(gitDir, commonDir)
		sampleFn := c.sampleProcs
		if sampleFn == nil {
			sampleFn = sampleWorkdirProcsFn
		}
		ps, ok := sampleFn(workDir)
		c.mu.Lock()
		if c.phase == clockRunning {
			c.lastSampleAt = now
			c.noteGitProgressLocked(stamp, now)
			if ok && len(ps.procs) > 0 {
				c.procReadable = true
				c.procWaiting = ps.waiting
				c.procHasChild = ps.hasChild
				if ps.waiting {
					c.quietSince = now
				}
				if c.hasProcSample && procSampleActive(c.prevProc, ps) {
					c.lastActivity = now
					c.quietSince = now
				}
				c.prevProc = ps
				c.hasProcSample = true
			} else {
				// No matched processes in worktree subtree (or /proc unreadable):
				// do not treat an empty sample as proof of zero CPU/I/O.
				c.procReadable = false
				c.procWaiting = false
				c.procHasChild = false
				c.hasProcSample = false
				c.prevProc = workdirProcSample{}
			}
		}
		c.mu.Unlock()
	}

	var logExtended string
	c.mu.Lock()
	if c.phase == clockRunning {
		explicitWait := slotWaiting || c.procWaiting || (c.calls != nil && c.calls.hasWaiter())
		if explicitWait {
			c.quietSince = now
		} else {
			quiet := now.Sub(c.quietSince)
			openOrChild := c.procHasChild || (c.calls != nil && c.calls.openCount() > 0)
			var limit time.Duration
			var sigDesc string
			switch {
			case c.streaming && c.procReadable:
				sigDesc = "no output, CPU, or I/O"
				if openOrChild {
					limit = hangToolQuietTimeout
				} else {
					limit = hangQuietTimeout
				}
			case c.streaming:
				sigDesc = "no output"
				if openOrChild {
					limit = hangToolQuietTimeout
				} else {
					limit = hangQuietTimeout
				}
			case c.procReadable:
				limit, sigDesc = hangNonStreamQuietTimeout, "no stderr, CPU, or I/O"
			}
			if limit > 0 && quiet >= limit {
				reason := fmt.Sprintf("%s for %s", sigDesc, quiet.Round(time.Second))
				if c.calls != nil {
					if what := c.calls.activeWhat(); what != "" {
						reason += " while running " + what
					}
				}
				c.hungWhy = reason
				c.stopKind = stopReasonHung
				c.stop(errJobHung)
				c.mu.Unlock()
				return true
			}
		}
	}
	if c.phase != clockFinished && !c.delivering && c.work > 0 && now.Sub(c.start)-waited >= c.work {
		// Waiting on a PR, CI or a request (procWaiting, hasWaiter) or sitting
		// in a polling streak keeps the hang detector off or emits stream
		// lines, but isn't progress: it counts as work and does not extend the
		// soft work target. Only test-slot waits, already subtracted in waited,
		// extend it.
		polling := c.calls != nil && c.calls.inPollStreak()
		active := slotWaiting || (!polling && !c.lastActivity.IsZero() && now.Sub(c.lastActivity) < activeWorkGrace)
		if active {
			if !c.extended {
				c.extended = true
				logExtended = fmt.Sprintf("\nReached %s of work, but the agent is still actively working; letting it continue toward the %s safety ceiling.\n",
					c.work.Round(time.Second), c.wall.Round(time.Second))
			}
		} else {
			c.stopKind = stopReasonWorkLimit
			c.stop(errWorkLimit)
			c.mu.Unlock()
			return true
		}
	}
	c.mu.Unlock()
	if logExtended != "" && run != nil && run.out != nil {
		_, _ = fmt.Fprint(run.out, logExtended)
	}
	return false
}

// resolveWorktreeGitDirs resolves the gitdir and commondir of a checkout
// without spawning git.
func resolveWorktreeGitDirs(work string) (gitDir, commonDir string) {
	if work == "" {
		return "", ""
	}
	dotGit := filepath.Join(work, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return "", ""
	}
	if fi.IsDir() {
		return dotGit, dotGit
	}
	b, err := os.ReadFile(dotGit) // #nosec G304 -- worktree .git pointer inside runner checkout
	if err != nil {
		return "", ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	raw, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return "", ""
	}
	gitDir = strings.TrimSpace(raw)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Clean(filepath.Join(work, gitDir))
	}
	commonDir = gitDir
	if cb, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil { // #nosec G304 G703 -- worktree commondir pointer inside runner checkout
		cd := strings.TrimSpace(string(cb))
		if cd != "" {
			if !filepath.IsAbs(cd) {
				cd = filepath.Clean(filepath.Join(gitDir, cd))
			}
			commonDir = cd
		}
	}
	return gitDir, commonDir
}

// worktreeGitStamp returns a cheap fingerprint of git staging/commit state
// (index + HEAD + active branch ref) using only stat and small file reads.
func worktreeGitStamp(gitDir, commonDir string) string {
	if gitDir == "" {
		return ""
	}
	statPart := func(p string) string {
		if fi, err := os.Stat(p); err == nil { // #nosec G703 -- git metadata file inside runner checkout
			return fmt.Sprintf("%d:%d", fi.ModTime().UnixNano(), fi.Size())
		}
		return "-"
	}
	headBytes, _ := os.ReadFile(filepath.Join(gitDir, "HEAD")) // #nosec G304 G703 -- worktree HEAD inside runner checkout
	head := strings.TrimSpace(string(headBytes))
	refPart := "-"
	if ref, ok := strings.CutPrefix(head, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		rel := filepath.FromSlash(ref)
		if ref != "" && filepath.IsLocal(rel) {
			refPart = statPart(filepath.Join(commonDir, rel))
		}
	}
	return head + "|" + refPart + "|" + statPart(filepath.Join(gitDir, "index"))
}

// worktreeDirtyStamp fingerprints the tracked content that differs from HEAD
// in work (staged and unstaged): a hash of `git diff --binary HEAD`. Hashing
// tracked diffs rather than untracked files keeps a polling loop that appends
// to a log from resetting the poll breaker, while still recognizing
// shell-driven edits to tracked files (`sed -i`, `gofmt -w`); mtimes are left
// out, so a touch doesn't pass for progress. Git runs as the runner runs it
// elsewhere (its own process group, the sanitised environment) with the
// fsmonitor hook, external diff and textconv drivers off, as the checkout's
// config is the agent's to write. Called only when a polling streak starts or
// is about to trip (never on every 1s tick), with a 3s timeout so it can
// never block the clock.
func worktreeDirtyStamp(work string) (string, bool) {
	if work == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := procCommand(ctx, "git", "--no-optional-locks", "-c", "core.fsmonitor=false", "-C", work,
		"diff", "--no-ext-diff", "--no-textconv", "--binary", "--no-color", "HEAD", "--")
	cmd.Env = append(runnerGitEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_PAGER=cat")
	h := sha256.New()
	cmd.Stdout = h
	if err := runProc(cmd); err != nil || ctx.Err() != nil {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// timedOutAfter is what the timeout message says the job ran for.
func (c *jobClock) timedOutAfter() string {
	var waited time.Duration
	if c.r != nil {
		waited, _ = c.r.read(c.now())
	}
	waited = waited.Round(time.Second)
	if errors.Is(context.Cause(c.ctx), errWorkLimit) {
		c.mu.Lock()
		extended := c.extended
		c.mu.Unlock()
		var s string
		if extended {
			worked := max((c.now().Sub(c.start) - waited).Round(time.Second), c.work.Round(time.Second))
			s = fmt.Sprintf("%s of work (past its %s target)", worked, c.work.Round(time.Second))
		} else {
			s = c.work.Round(time.Second).String() + " of work"
		}
		if waited > 0 {
			s += fmt.Sprintf(" (and %s waiting for a test slot)", waited)
		}
		return s
	}
	s := c.wall.Round(time.Second).String()
	if waited > 0 {
		s += fmt.Sprintf(" (%s of it waiting for a test slot)", waited)
	}
	return s
}

// setSlotState records whether the job holds a slot; a job that has no
// activeJob (a test) has nowhere to.
func (p *runnerProc) setSlotState(aj *activeJob, holding bool) {
	if aj == nil {
		return
	}
	p.mu.Lock()
	took := holding && !aj.slotHolding && aj.lane == laneAgent
	aj.slotHolding = holding
	p.mu.Unlock()
	// It is a heavy job from now, and its load comes later.
	if took && p.gov != nil {
		p.gov.heavyStarted(time.Now())
	}
}

// wake ends a heartbeat poll, so the runner asks for work at once.
func (p *runnerProc) wake() {
	select {
	case p.freed <- struct{}{}:
	default:
	}
}
