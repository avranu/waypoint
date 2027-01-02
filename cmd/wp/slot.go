package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// slotWaitNotice is how long run waits before saying it is waiting.
var slotWaitNotice = 5 * time.Second

// slotPoll is the initial interval a waiting run sleeps between lock retries.
// Waits back off exponentially up to slotPollCeiling() (20*slotPoll = 2s by
// default, or slotPollMax when overridden) so long-queued waiters stay well
// under slotWaiterStale (10s) without spinning 10 times/second (WP-2548).
var (
	slotPoll    = 100 * time.Millisecond
	slotPollMax time.Duration // 0 => 20*slotPoll (2s at default 100ms)
)

const defaultSlotPollMaxRatio = 20

func slotPollCeiling() time.Duration {
	ceil := slotPollMax
	if ceil <= 0 {
		ceil = slotPoll * defaultSlotPollMaxRatio
	}
	return max(slotPoll, ceil)
}

// nextSlotPoll doubles cur up to slotPollCeiling().
func nextSlotPoll(cur time.Duration) time.Duration {
	ceil := slotPollCeiling()
	if cur <= 0 {
		return slotPoll
	}
	if cur >= ceil {
		return ceil
	}
	return min(cur*2, ceil)
}

// waitSlotPoll sleeps for d or returns ctx.Err() immediately on cancellation.
func waitSlotPoll(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// slotKillGrace is how long waitSlotCmd waits after SIGTERM before sending
// SIGKILL to the command's process group (WP-2040). Kept well below the
// runner's 3s killOnCancel delay so wp finishes reaping children before the
// runner escalates to SIGKILL on wp itself.
var slotKillGrace = 1500 * time.Millisecond

// slotHeartbeatInitial and slotHeartbeatInterval control how often `wp slot`
// / `wp test` heartbeats the calling agent session while queued or running
// locally, so agent_sessions.last_seen_at stays fresh during long local test
// runs (WP-2458). slotHeartbeatRequest bounds one heartbeat's request.
// Overridden in tests.
var (
	slotHeartbeatInitial  = 15 * time.Second
	slotHeartbeatInterval = 2 * time.Minute
	slotHeartbeatRequest  = 5 * time.Second
)

const slotHeartbeatEnv = "WAYPOINT_SLOT_HEARTBEAT"

var slotCmd = &command{
	name: "slot", group: "Code and CI", args: "run NAME [-n N] [--all] -- CMD… | ls | send | replay",
	summary: "run a command once a per-machine slot is free",
	about: `Per-host semaphore so concurrent test suites take turns. Waits for a free slot
of NAME (default half the CPU cores), runs CMD with a CPU bound
(WAYPOINT_SLOT_CPU, default 150%), and passes its exit code through. Long runs
(>=5m median across at least 3 runs) stay in the lower half of slots so short
runs don't queue behind them; each worktree runs one long run and one short run
at a time, repos without a running slot get priority over repos that already
hold one, and nested runs of the same NAME reuse their slot.

In the tests slot, whole-package go tests in repos with .waypoint/heavy-tests
automatically scope to changed files unless --all or WP_TEST_ALL=1 is set.
Credential-named env vars are stripped (--keep-env NAME keeps one).`,
	examples: []string{"wp slot run tests -- go test -run '^TestSlot' ./cmd/wp", "wp slot ls"},
}

func init() {
	slotCmd.subs = []*command{
		{name: "run", args: "NAME [-n N] [--all] -- CMD…", summary: "wait for a free slot, run CMD, pass its exit code through",
			examples: []string{"wp slot run tests -- go test ./cmd/wp", "wp slot run tests --all -- go test ./..."},
			run:      cmdSlotRun},
		{name: "send", summary: "send the recorded slot holds to the server now",
			examples: []string{"wp slot send"},
			run:      cmdSlotSend},
		{name: "replay", args: "[--days 7] [--threshold 5m] [--long-share 0.5] [--slots N] [--machine NAME] [--local]",
			summary:  "replay recorded slot holds under the policy and under another one",
			examples: []string{"wp slot replay --days 7", "wp slot replay --slots 6 --local"},
			run:      cmdSlotReplay},
		{name: "ls", aliases: []string{"list", "status"}, summary: "show the slots, who holds and awaits them, and recent waits",
			examples: []string{"wp slot ls", "wp slot status"},
			run:      cmdSlotLs},
	}
}

func slotDir() (string, error) {
	if d := os.Getenv("WAYPOINT_SLOT_DIR"); d != "" {
		return filepath.Abs(d)
	}
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "waypoint", "slots"), nil
}

// defaultSlotsFor is how many runs share a slot name on a host with cores CPU
// cores: half the cores, at least 1.
func defaultSlotsFor(cores int) int { return max(1, cores/2) }

// defaultSlots is how many runs share a slot name: half the cores. The CPU
// quota of a run (slot_cpu.go) does not change it: replaying the recorded
// holds with fewer slots made waits much longer, and changing both at once
// would hide what the quota does (WP-1876).
func defaultSlots() int { return defaultSlotsFor(runtime.NumCPU()) }

// slotHold is a held slot (plus an optional host heavy-slot lock).
type slotHold struct {
	f        *os.File
	idx      int
	hostFile *os.File
	since    int64
	ctxKey   string
	repo     string
	freed    func() // notes the release for the runner (noteSlotWait)
}

// slotHostPoolName is the shared host-wide heavy-slot pool coordinated across
// distinct slot names (tests, lint, build, e2e, etc.) so separate slot names
// cannot oversubscribe the host together (WP-2551).
const (
	slotHostPoolName = "host"
	slotHostMaxEnv   = "WAYPOINT_SLOT_HOST_MAX"
)

// slotUsesHostPool reports whether slot name draws from the shared host-wide
// heavy-slot budget. Lightweight non-CPU mutexes such as autopush do not.
func slotUsesHostPool(name string) bool {
	if name == "" || name == slotHostPoolName || name == "autopush" {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(os.Getenv(slotHostMaxEnv)), "off")
}

// hostSlotLimit returns the host-wide heavy-slot concurrency budget. An
// explicit positive WAYPOINT_SLOT_HOST_MAX wins; otherwise it defaults to at
// least defaultSlots() (and honors an explicit larger per-call n).
func hostSlotLimit(n int) int {
	if v := strings.TrimSpace(os.Getenv(slotHostMaxEnv)); v != "" && !strings.EqualFold(v, "off") {
		if m, err := strconv.Atoi(v); err == nil && m > 0 {
			return m
		}
	}
	return max(defaultSlots(), n)
}

// hostSlotHeld reports whether this process tree already holds a host heavy
// slot in the active slotDir() (or, for backwards compatibility with older
// parent wp binaries, any live heavy slot in the same slotDir()).
func hostSlotHeld() bool {
	dir, err := slotDir()
	if err != nil {
		return false
	}
	escapedDir := url.PathEscape(dir)
	for _, h := range strings.Split(os.Getenv(slotHeldEnv), ",") {
		base, pidStr, ok := strings.Cut(h, "@")
		if !ok {
			continue
		}
		heldName, heldDir, ok := strings.Cut(base, "=")
		if !ok || heldDir != escapedDir {
			continue
		}
		if heldName != slotHostPoolName && !slotUsesHostPool(heldName) {
			continue
		}
		if pid, err := strconv.Atoi(pidStr); err == nil && pid > 0 && slotPidAlive(pid) {
			return true
		}
	}
	return false
}

// write puts the holder line in the lock file (and host lock file, if any):
// pid, start, folder, arguments, session, run key, the CPU bound the run has
// ("" until known), and (when set) the repo key.
func (h *slotHold) write(bound string) {
	wd, _ := os.Getwd()
	line := fmt.Sprintf("%d\t%d\t%s\t%s\t%s\t%s\t%s", os.Getpid(), h.since, slotField(wd), slotField(strings.Join(os.Args[1:], " ")), slotField(slotSession()), slotField(h.ctxKey), bound)
	if h.repo != "" {
		line += "\t" + slotField(h.repo)
	}
	data := []byte(line + "\n")
	_ = h.f.Truncate(0)
	_, _ = h.f.WriteAt(data, 0)
	if h.hostFile != nil {
		_ = h.hostFile.Truncate(0)
		_, _ = h.hostFile.WriteAt(data, 0)
	}
}

func (h *slotHold) release() {
	_ = h.f.Close()
	if h.hostFile != nil {
		_ = h.hostFile.Close()
	}
	if h.freed != nil {
		h.freed()
	}
}

// acquireSlot waits for one of n slots called name. notify gets called once
// if the wait passes slotWaitNotice. Inside an agent job the wait is noted
// for the runner (WP-1618): its work clock leaves slot waits out.
func acquireSlot(ctx context.Context, name string, n int, notify func()) (*slotHold, error) {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	return acquireSlotIn(ctx, name, order, notify)
}

// acquireSlotIn is acquireSlot trying only the slots in order, in that order.
// For heavy slot names (slotUsesHostPool), it also atomically acquires a slot
// from the shared host-wide heavy-slot pool (host.*.lock) via try-lock-both
// with immediate release on partial failure, preventing cross-name CPU
// oversubscription without deadlock or head-of-line blocking (WP-2551).
func acquireSlotIn(ctx context.Context, name string, order []int, notify func()) (*slotHold, error) {
	ended, free := noteSlotWait(name)
	held := false
	defer func() { ended(held) }() // a failed acquire holds nothing
	dir, err := slotDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	start := time.Now()
	notified := false
	me := slotArrival(ctx, start)
	needHost := slotUsesHostPool(name) && !hostSlotHeld()
	var hostOrder []int
	// Registered before the first try, so a run that comes later can't take a
	// slot this one may use (WP-1876).
	var wf *slotWaiterFile
	var q queueRec
	myRepo := ""
	if st, ok := ctx.Value(slotWaiterKeyT{}).(*slotWaiterState); ok && st != nil {
		q = st.q
		myRepo = q.Repo
		q.BehindOwn = false
		q.Order = order
		q.Session = slotSession()
		if needHost {
			hostN := hostSlotLimit(slotNFromCtx(ctx, order))
			hostOrder = slotOrder(q.Class, hostN)
			q.HostOrder = hostOrder
			q.HostWaiting = false
		}
		if st.wf != nil {
			st.wf.replace(q)
			wf = st.wf
		} else {
			wf = slotOpenWaiter(dir, name, q)
		}
	} else {
		if r, ok := ctx.Value(slotRepoKeyT{}).(string); ok {
			myRepo = slotField(r)
		}
		wd, _ := os.Getwd()
		if needHost {
			hostN := hostSlotLimit(slotNFromCtx(ctx, order))
			hostOrder = slotOrder(slotClassShort, hostN)
		}
		q = queueRec{
			Since:     me.Unix(),
			SinceNS:   me.UnixNano(),
			WD:        slotField(wd),
			Cmd:       slotField(strings.Join(slotOSArgs[1:], " ")),
			Repo:      myRepo,
			Session:   slotSession(),
			Order:     order,
			HostOrder: hostOrder,
		}
		wf = slotOpenWaiter(dir, name, q)
	}
	defer wf.close()
	setHostWaiting := func(v bool) {
		if !needHost || q.HostWaiting == v {
			return
		}
		q.HostWaiting = v
		wf.replace(q)
	}
	poll := slotPoll
	for {
		slotTouchWaiter(dir, name)
		now := time.Now()
		blocked := slotBlockedSlotsFor(dir, name, myRepo, me.UnixNano(), now)
		var hostBlocked func(int) bool
		if needHost {
			hostBlocked = slotBlockedHostSlotsFor(dir, myRepo, me.UnixNano(), now)
		}
		hostStarved := false
		for _, i := range order {
			if blocked(i) {
				continue
			}
			f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%s.%d.lock", name, i)), os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- name is validated
			if err != nil {
				return nil, err
			}
			ok, err := slotTryLock(f)
			if err != nil {
				_ = f.Close()
				return nil, err
			}
			if !ok {
				_ = f.Close()
				continue
			}
			if !needHost {
				h := &slotHold{f: f, idx: i, since: time.Now().Unix(), ctxKey: slotCtxKey(ctx), repo: myRepo, freed: free}
				h.write(slotBoundOf(ctx))
				held = true
				return h, nil
			}
			var hf *os.File
			for _, j := range hostOrder {
				if hostBlocked(j) {
					continue
				}
				cand, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%s.%d.lock", slotHostPoolName, j)), os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- fixed pool name
				if err != nil {
					_ = f.Close()
					return nil, err
				}
				hok, herr := slotTryLock(cand)
				if herr != nil {
					_ = cand.Close()
					_ = f.Close()
					return nil, herr
				}
				if hok {
					hf = cand
					break
				}
				_ = cand.Close()
			}
			if hf != nil {
				h := &slotHold{f: f, idx: i, hostFile: hf, since: time.Now().Unix(), ctxKey: slotCtxKey(ctx), repo: myRepo, freed: free}
				h.write(slotBoundOf(ctx))
				held = true
				return h, nil
			}
			// Release the named slot immediately so we never hold NAME.i
			// while waiting on the shared host pool (deadlock-free).
			_ = f.Close()
			hostStarved = true
			break
		}
		setHostWaiting(hostStarved)
		if !notified && time.Since(start) > slotWaitNotice {
			notified = true
			if notify != nil {
				notify()
			}
		}
		if err := waitSlotPoll(ctx, poll); err != nil {
			return nil, err
		}
		poll = nextSlotPoll(poll)
	}
}

type slotCtxKeyT struct{}

type (
	slotArrivalKeyT struct{}
	slotBoundKeyT   struct{}
	slotWaiterKeyT  struct{}
	slotRepoKeyT    struct{}
	slotHostNKeyT   struct{}
)

// slotNFromCtx returns the caller's configured slot count n (when supplied on
// ctx), else derives it from order so direct acquireSlot/acquireSlotIn callers
// still size the host pool cleanly.
func slotNFromCtx(ctx context.Context, order []int) int {
	if n, ok := ctx.Value(slotHostNKeyT{}).(int); ok && n > 0 {
		return n
	}
	n := len(order)
	for _, idx := range order {
		if idx+1 > n {
			n = idx + 1
		}
	}
	return max(1, n)
}

// withSlotRepo attaches repo to ctx so direct acquireSlot callers (such as
// escapes.go) record their repo on the lock and queue files for per-repo
// fairness (WP-2414).
func withSlotRepo(ctx context.Context, repo string) context.Context {
	return context.WithValue(ctx, slotRepoKeyT{}, repo)
}

// slotWaiterState passes acquireQueued's waiter handle and queue metadata into
// acquireSlotIn so both phases share one flock'd NAME.PID.queue file (WP-2040).
type slotWaiterState struct {
	wf *slotWaiterFile
	q  queueRec
}

// slotArrival is when the run asking for the slot came: the time its caller
// gave on ctx (a run that waited behind its worktree's long run came before
// that wait), else now.
func slotArrival(ctx context.Context, now time.Time) time.Time {
	if t, ok := ctx.Value(slotArrivalKeyT{}).(time.Time); ok {
		return t
	}
	return now
}

// slotBoundOf is the CPU bound the run on ctx is about to have, "" when not told.
func slotBoundOf(ctx context.Context) string {
	k, _ := ctx.Value(slotBoundKeyT{}).(string)
	return k
}

// slotCtxKey is the run key (slotRunKey) the slot is taken for, "" when none.
func slotCtxKey(ctx context.Context) string {
	k, _ := ctx.Value(slotCtxKeyT{}).(string)
	return k
}

// slotField flattens s onto one tab-free line of at most 200 bytes, so a
// lock file always parses as four fields.
func slotField(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func validSlotName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// splitDashes splits args at the first "--": flags before it are wp's, what
// follows is a command whose own flags must not be parsed.
func splitDashes(args []string) (before, cmd []string, found bool) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:], true
		}
	}
	return args, nil, false
}

// slotHeldEnv names the slots the current process tree already holds,
// comma-separated, so a nested run of the same NAME doesn't wait on itself.
const slotHeldEnv = "WAYPOINT_SLOTS_HELD"

// Each entry is NAME=DIR@PID (PID is the wp holding the slot), so a child that points WAYPOINT_SLOT_DIR somewhere
// else still has to take that directory's slot.
func slotHeld(name string) bool {
	dir, err := slotDir()
	if err != nil {
		return false
	}
	want := name + "=" + url.PathEscape(dir)
	for _, h := range strings.Split(os.Getenv(slotHeldEnv), ",") {
		base, pidStr, ok := strings.Cut(h, "@")
		if !ok || base != want {
			continue
		}
		if pid, err := strconv.Atoi(pidStr); err == nil && pid > 0 && slotPidAlive(pid) {
			return true
		}
	}
	return false
}

// wrapSyncWriter wraps non-file writers in syncWriter so an overrun warning
// goroutine can safely share them with a running child without replacing an
// *os.File (which is already concurrency-safe and must keep direct fd
// inheritance for isatty(2) and detached grandchildren, WP-1158).
func wrapSyncWriter(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	if _, ok := w.(*os.File); ok {
		return w
	}
	if _, ok := w.(*syncWriter); ok {
		return w
	}
	return &syncWriter{w: w}
}

// syncWriter serializes concurrent writes to a shared io.Writer (e.g. a
// running command's stderr and the slot overrun watchdog).
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// runInSlotDo holds a slot of NAME while do runs, and records the hold and
// (when do exits 0) the run's time under cmd, the key its history is kept by
// ("" when this process tree already held the slot). started is called once
// the slot is held, before do.
func (c *cli) runInSlotDo(name string, n int, run slotRun, cmd string, started func(), do func(ctx context.Context, env []string) (int, error)) (int, error) {
	return c.runInSlotDoWith(name, n, run, cmd, started, nil, do)
}

// startSlotHeartbeat periodically heartbeats the calling agent session while a
// slot command waits for a local slot and runs, so long local test/slot runs do
// not let agent_sessions.last_seen_at go stale past liveSessionFresh (WP-2458).
func (c *cli) startSlotHeartbeat(ctx context.Context) func() {
	if c == nil || c.server() == "" || c.token() == "" ||
		strings.TrimSpace(os.Getenv(runnerJobEnv)) != "" ||
		strings.EqualFold(strings.TrimSpace(os.Getenv(slotHeartbeatEnv)), "off") {
		return func() {}
	}
	cwd, _ := os.Getwd()
	if id, _ := c.resolveSession(cwd, true); id == "" {
		return func() {}
	}
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	initial := slotHeartbeatInitial
	interval := slotHeartbeatInterval
	go func() {
		defer close(done)
		send := func() bool {
			// The git read has its own bound (sessionGitTimeout). It must not
			// come out of the request's: a slow git would then leave no time to
			// say the session is alive.
			repo, branch := c.refreshSessionGitHeaders(hbCtx, cwd)
			rctx, rcancel := context.WithTimeout(hbCtx, slotHeartbeatRequest)
			defer rcancel()
			_, err := c.callCtx(rctx, "POST", "/api/v1/sessions/heartbeat", map[string]any{
				"branch": branch,
				"repo":   repo,
			})
			if err != nil {
				var ae *apiError
				if errors.As(err, &ae) {
					switch ae.status {
					case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
						return false
					}
				}
			}
			return true
		}
		if initial > 0 {
			t := time.NewTimer(initial)
			select {
			case <-hbCtx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
		if !send() {
			return
		}
		if interval <= 0 {
			return
		}
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-tk.C:
				if !send() {
					return
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// runInSlotDoWith is runInSlotDo with an optional overrun diagnostic callback
// invoked if the command runs past its historical overrun threshold (WP-1158).
func (c *cli) runInSlotDoWith(name string, n int, run slotRun, cmd string, started func(), onOverrun func() string, do func(ctx context.Context, env []string) (int, error)) (int, error) {
	ctx, stop := signal.NotifyContext(context.Background(), slotStopSignals...)
	defer stop()
	stopHB := c.startSlotHeartbeat(ctx)
	defer stopHB()
	bound, _ := slotBoundKind()
	// ran is the bound the command had, told by runSlotBound as soon as it
	// is known (a scope that can't start falls back to the env bound), and
	// passed on to the lock file once the slot is held.
	ran := &slotRan{}
	ctx = context.WithValue(ctx, slotRanKeyT{}, ran)
	taken, err := c.takeSlotRun(context.WithValue(ctx, slotBoundKeyT{}, bound), name, n, run, cmd)
	if err != nil {
		return 0, err
	}
	env, setExit := taken.env, taken.setExit
	ran.set = taken.setBound
	defer taken.release()
	origErr := c.err
	if sw := wrapSyncWriter(origErr); sw != origErr {
		c.err = sw
		defer func() { c.err = origErr }()
	}
	errOut := c.err
	var warnAfter, median, p95 time.Duration
	var runs int
	dir, derr := slotDir()
	if cmd != "" && derr == nil {
		median, p95, runs = slotRunStats(slotRuns(dir), name, cmd, slotRepoKey())
		if runs > 0 {
			if note := slotETAMessage(name, false, 0, median, false); note != "" {
				_, _ = fmt.Fprintln(errOut, note)
			}
			warnAfter = slotOverrunThreshold(median, p95)
		}
	}
	if started != nil {
		started()
	}
	var stopOverrun func()
	if runs > 0 && warnAfter > 0 {
		runStart := time.Now()
		done := make(chan struct{})
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			t := time.NewTimer(warnAfter)
			defer t.Stop()
			select {
			case <-done:
				return
			case <-t.C:
			}
			elapsed := time.Since(runStart).Round(time.Second)
			msg := fmt.Sprintf("wp slot: %s has been running for %s (typical %s, p95 %s across %s); it may be stalled.",
				excerpt(cmd, 120), elapsed, approxDur(max(median, time.Second)), approxDur(max(p95, time.Second)), plural1(runs, "run"))
			if onOverrun != nil {
				if detail := strings.TrimSpace(onOverrun()); detail != "" {
					msg += "\n  " + detail
				}
			}
			_, _ = fmt.Fprintln(errOut, msg)
		}()
		stopOverrun = func() {
			close(done)
			<-exited
		}
	}
	code, err := do(ctx, env)
	if stopOverrun != nil {
		stopOverrun()
	}
	if ran.kind != "" {
		taken.setBound(ran.kind)
	}
	if err == nil {
		setExit(code)
	} else {
		taken.setFailed()
	}
	return code, err
}

// runSlotCmd runs argv with env and returns its exit code (128+N when a
// signal ended it). A stop on ctx signals the command's process group (and
// scope, when in one) so child processes do not outlive slot release.
func runSlotCmd(ctx context.Context, env, argv []string, in io.Reader, out, errw io.Writer) (int, error) {
	return runSlotCmdIn(ctx, "", env, argv, in, out, errw)
}

// runSlotCmdIn is runSlotCmd in folder dir ("" for this one), under the CPU
// bound slotBoundKind picks (slot_cpu.go).
func runSlotCmdIn(ctx context.Context, dir string, env, argv []string, in io.Reader, out, errw io.Writer) (int, error) {
	code, _, err := runSlotBound(ctx, dir, env, argv, in, out, errw)
	return code, err
}

// runSlotPlain runs argv as it is, without a scope, isolating non-TTY
// commands in their own process group so cancellation reaps child processes.
func runSlotPlain(ctx context.Context, dir string, env, argv []string, in io.Reader, out, errw io.Writer) (int, error) {
	if len(argv) == 0 {
		return 127, errors.New("no command")
	}
	var cmd *exec.Cmd
	if runtime.GOOS != "windows" {
		resolved, err := lookPathIn(argv[0], dir, env)
		if err != nil {
			return 127, fmt.Errorf("%s: %w", argv[0], err)
		}
		cmd = exec.Command(resolved, argv[1:]...) // #nosec G204 G702 -- running the command is the point
		cmd.Args[0] = argv[0]
	} else {
		cmd = exec.Command(argv[0], argv[1:]...) // #nosec G204 G702 -- running the command is the point
	}
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = in
	cmd.Stdout, cmd.Stderr = out, errw
	setSlotWaitDelay(cmd, out, errw)
	grouped := !isTerminalReader(in)
	defer slotLockOSThread(grouped)()
	setSlotProcGroup(cmd, grouped)
	if err := cmd.Start(); err != nil {
		return 127, fmt.Errorf("%s: %w", argv[0], err)
	}
	return waitSlotCmd(ctx, cmd, grouped, nil)
}

// waitSlotCmd waits for a started cmd and returns its exit code (128+N when a
// signal ended it). A stop on ctx sends SIGTERM to the process group (when
// grouped) or process (and calls onCancel when non-nil), escalating to SIGKILL
// after slotKillGrace. After Wait returns on cancellation it kills any
// stragglers left in the group (and calls onCancel again) so child processes
// don't outlive slot release (WP-2040); the reaped pid itself is not signalled,
// since it may already be another process's.
func waitSlotCmd(ctx context.Context, cmd *exec.Cmd, grouped bool, onCancel func(context.Context, string)) (int, error) {
	pid := cmd.Process.Pid
	done := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() { // #nosec G118 -- ctx is already cancelled when cleanup runs; stopScopeUnit bounds its own context
		defer close(cancelDone)
		select {
		case <-ctx.Done():
			signalSlotProc(cmd, pid, grouped, syscall.SIGTERM)
			t := time.NewTimer(slotKillGrace)
			defer t.Stop()
			var termDone chan struct{}
			var termCancel context.CancelFunc
			if onCancel != nil {
				var termCtx context.Context
				termCtx, termCancel = context.WithCancel(context.Background())
				termDone = make(chan struct{})
				go func() {
					defer close(termDone)
					onCancel(termCtx, "TERM")
				}()
			}
			select {
			case <-t.C:
				if termCancel != nil {
					termCancel()
				}
				signalSlotProc(cmd, pid, grouped, syscall.SIGKILL)
				if onCancel != nil {
					onCancel(context.Background(), "KILL")
				}
			case <-done:
				// Let an in-flight scope TERM complete (bounded by the
				// remaining grace timer) before KILL runs after Wait.
				if termDone != nil {
					select {
					case <-termDone:
					case <-t.C:
						termCancel()
					}
				}
			}
			if termCancel != nil {
				termCancel()
			}
			if termDone != nil {
				<-termDone
			}
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	<-cancelDone
	if ctx.Err() != nil {
		// Windows' taskkill names the pid, not a group, so it is left out too.
		if grouped && runtime.GOOS != "windows" {
			signalSlotProc(cmd, pid, grouped, syscall.SIGKILL)
		}
		if onCancel != nil {
			onCancel(context.Background(), "KILL")
		}
	}
	var ee *exec.ExitError
	switch {
	case err == nil || errors.Is(err, exec.ErrWaitDelay):
		// On WaitDelay expiry the command already exited 0, only a detached
		// grandchild kept the output pipe open; reap any group stragglers.
		if errors.Is(err, exec.ErrWaitDelay) && grouped && runtime.GOOS != "windows" {
			signalSlotProc(cmd, pid, grouped, syscall.SIGKILL)
		}
		return 0, nil
	case errors.As(err, &ee):
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return ee.ExitCode(), nil
	}
	return 1, err
}

// setSlotWaitDelay bounds how long Wait waits for leaked grandchildren to
// close stdout/stderr pipes after the command itself exits (matching
// codeindex.goTest's 10s WaitDelay, WP-2541), only when at least one stream
// is a non-*os.File pipe writer.
func setSlotWaitDelay(cmd *exec.Cmd, out, errw io.Writer) {
	isPipe := func(w io.Writer) bool {
		if w == nil {
			return false
		}
		_, isFile := w.(*os.File)
		return !isFile
	}
	if isPipe(out) || isPipe(errw) {
		cmd.WaitDelay = 10 * time.Second
	}
}

func cmdSlotRun(c *cli, args []string) error {
	before, argv, found := splitDashes(args)
	fs := c.flags()
	n := fs.Int("n", 0, "slots to share (default: half the cores)")
	all := fs.Bool("all", false, "with the tests slot, run a whole-suite go test whole: without it the slot runs the tests beside your changes (WP-1877)")
	var keep keepEnvFlag
	fs.Var(&keep, "keep-env", "with the tests slot, pass the credential-named variable `NAME` through (repeatable)")
	pos, err := c.parse(fs, before)
	if err != nil {
		return err
	}
	if len(pos) != 1 || !found || len(argv) == 0 {
		return c.usage("need NAME and a command after --")
	}
	if !validSlotName(pos[0]) {
		return c.usage("NAME is letters, digits, - and _")
	}
	if pos[0] == slotHostPoolName {
		return c.usage("%q is reserved for the shared host heavy-slot pool; pick another slot name", slotHostPoolName)
	}
	if *n < 0 {
		return c.usage("-n must be positive")
	}
	if *n == 0 {
		*n = defaultSlots()
	}
	if len(keep) > 0 && pos[0] != "tests" {
		return c.usage("--keep-env is for the tests slot; other slots run with the whole environment")
	}
	var envf func([]string) []string
	var dropped []string
	if pos[0] == "tests" {
		envf = func(env []string) []string {
			env, dropped = testEnv(env, keep)
			return env
		}
	}
	code, err := c.runInSlotWith(pos[0], *n, argv, c.out, c.err, nil, envf, slotOpts{all: *all, who: "wp slot", allCmd: "wp slot run tests --all --"})
	if err != nil {
		return err
	}
	if code != 0 {
		if note := withheldNote(dropped); note != "" {
			_, _ = fmt.Fprintln(c.err, note)
		}
		return exitCode(code)
	}
	return nil
}

func cmdSlotLs(c *cli, args []string) error {
	fs := c.flags()
	if pos, err := c.parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return c.usage("wp slot ls takes no arguments")
	}
	dir, err := slotDir()
	if err != nil {
		return err
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.lock"))
	sort.Strings(files)
	if len(files) == 0 {
		if c.slotQueueLs(dir) {
			return nil
		}
		_, _ = fmt.Fprintf(c.out, "no slots in use yet (%d per name by default; %s)\n", defaultSlots(), dir)
		return nil
	}
	hostHeld, hostSeen := 0, 0
	for _, p := range files {
		label := strings.TrimSuffix(filepath.Base(p), ".lock")
		f, err := os.OpenFile(p, os.O_RDWR, 0o600) // #nosec G304 -- from our own directory
		if err != nil {
			continue
		}
		if strings.HasPrefix(label, slotHostPoolName+".") {
			hostSeen++
			ok, err := slotTryLock(f)
			if err != nil || !ok {
				hostHeld++
			}
			_ = f.Close()
			continue
		}
		ok, err := slotTryLock(f)
		if err == nil && ok {
			_, _ = fmt.Fprintf(c.out, "%-12s free\n", label)
			_ = f.Close()
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(f, 4096))
		_ = f.Close()
		parts := strings.SplitN(strings.TrimSpace(string(b)), "\t", 8)
		if len(parts) < 4 {
			_, _ = fmt.Fprintf(c.out, "%-12s held\n", label)
			continue
		}
		since := ""
		if ts, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
			since = time.Since(time.Unix(ts, 0)).Round(time.Second).String()
		}
		bound := ""
		if len(parts) >= 7 && parts[6] != "" {
			bound = " [cpu bound: " + parts[6] + "]"
		}
		_, _ = fmt.Fprintf(c.out, "%-12s held pid %s for %s in %s: wp %s%s\n", label, parts[0], since, parts[2], parts[3], bound)
	}
	if hostSeen > 0 {
		budget := max(hostSlotLimit(defaultSlots()), hostHeld)
		_, _ = fmt.Fprintf(c.out, "host heavy slots: %d/%d in use\n", hostHeld, budget)
	}
	c.slotQueueLs(dir)
	return nil
}

// takeSlot waits for a slot of NAME unless this process tree already holds
// one, and returns the environment for commands run in it (marking the slot
// held, so a nested run doesn't wait on itself) and what lets it go.
func (c *cli) takeSlot(ctx context.Context, name string, n int) (env []string, release func(), err error) {
	return c.takeSlotFor(ctx, name, n, slotRunOfArgs(slotOSArgs[1:]))
}

// takeSlotFor is takeSlot for a run, whose key the wait history is kept by
// (so one command has one key however wp was asked to run it).
func (c *cli) takeSlotFor(ctx context.Context, name string, n int, run slotRun) (env []string, release func(), err error) {
	env, release, _, err = c.takeSlotExit(ctx, name, n, run, "")
	return env, release, err
}

// takeSlotBound is takeSlotFor for a caller that runs its commands with
// runSlotCmd under ctx: the hold and its wait record carry the CPU bound the
// run is about to have, and the returned ctx lets runSlotBound tell the hold
// the bound each command actually ran under (a scope that can't start falls
// back to the env bound).
func (c *cli) takeSlotBound(ctx context.Context, name string, n int, run slotRun) (context.Context, []string, func(), error) {
	bound, _ := slotBoundKind()
	t, err := c.takeSlotRun(context.WithValue(ctx, slotBoundKeyT{}, bound), name, n, run, "")
	if err != nil {
		return ctx, nil, nil, err
	}
	return context.WithValue(ctx, slotRanKeyT{}, &slotRan{set: t.setBound}), t.env, t.release, nil
}

// takeSlotExit is takeSlotFor that also returns setExit, which tells the hold
// what the command run in the slot exited with before release (WP-1646). A
// caller that doesn't call it leaves the exit unknown. While it waits it also
// says when it expects to finish if it knows how long etaCmd (slotCmdKey)
// runs; "" says nothing (WP-1571).
func (c *cli) takeSlotExit(ctx context.Context, name string, n int, run slotRun, etaCmd string) (env []string, release func(), setExit func(int), err error) {
	t, err := c.takeSlotRun(ctx, name, n, run, etaCmd)
	if err != nil {
		return nil, nil, nil, err
	}
	return t.env, t.release, t.setExit, nil
}

// slotTaken is a slot taken (or one this process tree already holds) and what
// the run in it tells the hold: setExit what the command exited with, setBound
// the CPU bound it ran under (slot_cpu.go).
type slotTaken struct {
	env       []string
	release   func()
	setExit   func(int)
	setFailed func()
	setBound  func(string)
}

func (c *cli) takeSlotRun(ctx context.Context, name string, n int, run slotRun, etaCmd string) (slotTaken, error) {
	env := os.Environ()
	if slotHeld(name) {
		return slotTaken{env, func() {}, func(int) {}, func() {}, func(string) {}}, nil
	}
	hold, err := c.acquireQueued(ctx, name, n, run, etaCmd)
	if err != nil {
		return slotTaken{}, err
	}
	dir, dirErr := slotDir()
	pidStr := strconv.Itoa(os.Getpid())
	entry := func(slotName string) string {
		e := slotName
		if dirErr == nil {
			e += "=" + url.PathEscape(dir)
		}
		return e + "@" + pidStr
	}
	held := entry(name)
	if hold.slot != nil && hold.slot.hostFile != nil {
		held += "," + entry(slotHostPoolName)
	}
	if prev := os.Getenv(slotHeldEnv); prev != "" {
		held = prev + "," + held
	}
	kept := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, slotHeldEnv+"=") {
			kept = append(kept, e)
		}
	}
	return slotTaken{append(kept, slotHeldEnv+"="+held), hold.release, hold.setExit, hold.setFailed, hold.setBound}, nil
}
