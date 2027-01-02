package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// slotRunRec is one finished successful run, projected from waits.jsonl
// (WP-2040 consolidated runs.jsonl into waits.jsonl).
type slotRunRec struct {
	Name string  `json:"name"` // the slot
	Cmd  string  `json:"cmd"`  // normalized command key
	Repo string  `json:"repo"` // slotRepoKey
	At   int64   `json:"at"`   // unix seconds, when it ended
	Secs float64 `json:"secs"`
}

// slotHolder is a command holding a slot.
type slotHolder struct {
	Slot    int // slot index from NAME.IDX.lock
	Pid     int // the wp holding it; 0 when the lock file doesn't say
	WD      string
	Cmd     string
	Session string // the Claude Code session it runs in; "" when the lock file doesn't say
	Repo    string // the repo key (git common dir); "" when the lock file doesn't say
	Since   time.Time
	Elapsed time.Duration
}

const (
	slotRunsRecent = 10
	slotETAPad     = 1.2
)

// Variables so tests can shorten overrun detection thresholds.
var (
	slotOverrunFloor     = 10 * time.Minute
	slotOverrunMinMargin = 10 * time.Minute
)

// slotCmdKey is the command as the record knows it: what follows "--" in wp's
// arguments (as the lock file has them), else all of them.
func slotCmdKey(args string) string {
	if _, after, ok := strings.Cut(args, " -- "); ok {
		return strings.TrimSpace(after)
	}
	return strings.TrimSpace(args)
}

// slotRunKey is the command as a run records it: the command argv itself when
// provided (without the -json that goTestJSON adds, so ship check, testsum,
// and slot run share one history even when the command contains "--"), else
// what follows "--" in wp's arguments.
func slotRunKey(osArgs, argv []string) string {
	if len(argv) > 0 {
		if len(argv) > 2 && argv[0] == "go" && argv[1] == "test" && argv[2] == "-json" {
			argv = append([]string{"go", "test"}, argv[3:]...)
		}
		return slotHistoryKey(strings.Join(argv, " "))
	}
	if len(osArgs) > 1 {
		for i, a := range osArgs[1:] {
			if a == "--" {
				return slotHistoryKey(strings.Join(osArgs[1:][i+1:], " "))
			}
		}
	}
	return ""
}

// slotRepoKey names the repository the command runs in, the same for all its
// worktrees: git's common directory, else the working directory.
func slotRepoKey() string { return slotRepoKeyIn("") }

// slotRepoKeyIn is slotRepoKey for the folder dir ("": this process's).
func slotRepoKeyIn(dir string) string {
	return slotRepoKeyInCtx(context.Background(), dir)
}

// slotRepoKeyInCtx is slotRepoKeyIn bounded by ctx (used by hooks that must
// stay within a short deadline, WP-1158).
func slotRepoKeyInCtx(ctx context.Context, dir string) string {
	args := []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	if out, err := exec.CommandContext(ctx, "git", args...).Output(); err == nil { // #nosec G204 -- fixed arguments
		if s := strings.TrimSpace(string(out)); s != "" {
			return s
		}
	}
	if ctx.Err() != nil {
		return ""
	}
	if dir != "" {
		return dir
	}
	wd, _ := os.Getwd()
	return wd
}

// slotRunStats is the median, 95th percentile and count of the latest
// completed successful runs of the command in the repo (repo "": anywhere).
func slotRunStats(recs []slotRunRec, name, cmd, repo string) (median, p95 time.Duration, count int) {
	want := slotHistoryKey(cmd)
	var secs []float64
	for _, r := range recs {
		if r.Name == name && slotHistoryKey(r.Cmd) == want && (repo == "" || r.Repo == repo) {
			secs = append(secs, r.Secs)
		}
	}
	return runSliceStats(secs)
}

// slotRepoFallbackMax returns the longest completed non-narrowed run recorded
// in repo under slot name across all retained history. Using the repo-wide
// non-narrowed max (instead of pooling the latest 10 arbitrary/narrowed runs)
// ensures a burst of quick targeted or narrowed runs never produces an unsafe
// short timeout for a slower command that lacks its own history (WP-1158).
func slotRepoFallbackMax(recs []slotRunRec, name, repo string) (time.Duration, bool) {
	if repo == "" {
		return 0, false
	}
	var maxSecs float64
	found := false
	for _, r := range recs {
		if r.Name != name || r.Repo != repo || strings.HasSuffix(r.Cmd, narrowedMark) {
			continue
		}
		if !found || r.Secs > maxSecs {
			maxSecs = r.Secs
			found = true
		}
	}
	if !found {
		return 0, false
	}
	return time.Duration(maxSecs * float64(time.Second)), true
}

func runSliceStats(secs []float64) (median, p95 time.Duration, count int) {
	if len(secs) == 0 {
		return 0, 0, 0
	}
	if len(secs) > slotRunsRecent {
		secs = secs[len(secs)-slotRunsRecent:]
	}
	sort.Float64s(secs)
	n := len(secs)
	m := secs[n/2]
	if n%2 == 0 {
		m = (secs[n/2-1] + secs[n/2]) / 2
	}
	pIdx := min(max(int(math.Ceil(0.95*float64(n)))-1, 0), n-1)
	return time.Duration(m * float64(time.Second)), time.Duration(secs[pIdx] * float64(time.Second)), n
}

// slotMedianRun is the median duration of the latest runs of the command in
// the repo (repo "": anywhere); ok says there are any.
func slotMedianRun(recs []slotRunRec, name, cmd, repo string) (time.Duration, bool) {
	m, _, n := slotRunStats(recs, name, cmd, repo)
	return m, n > 0
}

// slotOverrunThreshold is how long a command may run past its typical history
// before it is flagged as overrunning (WP-1158): at least 3× median, 1.5× p95,
// median + margin, and the floor, so busy-host variance never false-alarms
// while multi-hour hangs are caught promptly.
func slotOverrunThreshold(median, p95 time.Duration) time.Duration {
	return max(median*3, p95*3/2, median+slotOverrunMinMargin, slotOverrunFloor)
}

// slotSuggestedTimeout is an appropriate shell timeout(1) duration for a
// suggested test command based on its typical runtime (WP-1158), rounded up to
// whole minutes (at least 5 minutes).
func slotSuggestedTimeout(median, p95 time.Duration) time.Duration {
	d := max(median*3, p95*2, median+5*time.Minute, 5*time.Minute)
	mins := max(int((d+time.Minute-1)/time.Minute), 5)
	return time.Duration(mins) * time.Minute
}

// formatTimeoutArg formats a positive timeout duration for timeout(1), e.g. "16m".
func formatTimeoutArg(d time.Duration) string {
	mins := max(int((d+time.Minute-1)/time.Minute), 1)
	return fmt.Sprintf("%dm", mins)
}

// slotCommandTimeout returns a history-based timeout for running cmd in repo
// (exact command history first, then repo-wide test history); 0 without history.
func slotCommandTimeout(dir, name, cmd, repo string) time.Duration {
	if dir == "" {
		return 0
	}
	recs := slotRuns(dir)
	if len(recs) == 0 {
		return 0
	}
	if cmd != "" {
		if m, p95, n := slotRunStats(recs, name, cmd, repo); n > 0 {
			return slotSuggestedTimeout(m, p95)
		}
	}
	if maxDur, ok := slotRepoFallbackMax(recs, name, repo); ok {
		return slotSuggestedTimeout(maxDur, maxDur)
	}
	return 0
}

// slotCommandTimeoutHere is slotCommandTimeout for the current working repo.
func slotCommandTimeoutHere(name, cmd string) time.Duration {
	return slotCommandTimeoutIn("", name, cmd)
}

// slotCommandTimeoutIn is slotCommandTimeout for dir ("": cwd).
func slotCommandTimeoutIn(cwd, name, cmd string) time.Duration {
	dir, err := slotDir()
	if err != nil {
		return 0
	}
	return slotCommandTimeout(dir, name, cmd, slotRepoKeyIn(cwd))
}

// wrapWithTimeout prefixes command with `timeout <N>m ` when d > 0 and command
// does not already begin with a timeout wrapper.
func wrapWithTimeout(command string, d time.Duration) string {
	trimmed := strings.TrimSpace(command)
	if d <= 0 || trimmed == "" || strings.HasPrefix(trimmed, "timeout ") {
		return command
	}
	return "timeout " + formatTimeoutArg(d) + " " + trimmed
}

// slotWaitETA is how long until a slot is free for a new arrival: holders
// free their slots after the rest of their usual run, each of the queued
// ahead takes the earliest and holds it for run (ok: unknown).
func slotWaitETA(recs []slotRunRec, name string, holders []slotHolder, queued int, run time.Duration) (time.Duration, bool) {
	if len(holders) == 0 {
		return 0, false
	}
	var free []time.Duration
	for _, h := range holders {
		usual, ok := slotMedianRun(recs, name, h.Cmd, "")
		if !ok {
			return 0, false
		}
		free = append(free, max(0, usual-h.Elapsed))
	}
	for range queued {
		sort.Slice(free, func(i, j int) bool { return free[i] < free[j] })
		free[0] += run
	}
	sort.Slice(free, func(i, j int) bool { return free[i] < free[j] })
	return free[0], true
}

// slotHoldersIn returns the holders currently occupying a slot index in allowed.
func slotHoldersIn(holders []slotHolder, allowed []int) []slotHolder {
	var out []slotHolder
	for _, h := range holders {
		if slices.Contains(allowed, h.Slot) {
			out = append(out, h)
		}
	}
	return out
}

// slotWaitETAFor estimates how long a new arrival that may use any slot in
// allowed (out of n slots) will wait, accounting for short/long slot
// partitioning and each earlier waiter's allowed slots (WP-2040).
func slotWaitETAFor(recs []slotRunRec, name string, n int, holders []slotHolder, waiters []slotWaiter, allowed []int, run time.Duration) (time.Duration, bool) {
	if len(allowed) == 0 || n <= 0 || len(slotHoldersIn(holders, allowed)) == 0 {
		return 0, false
	}
	held := make(map[int]slotHolder, len(holders))
	for _, h := range holders {
		held[h.Slot] = h
	}
	freeAt := make([]time.Duration, n)
	known := make([]bool, n)
	for s := range n {
		h, ok := held[s]
		if !ok {
			known[s] = true
			continue
		}
		if usual, ok := slotMedianRun(recs, name, h.Cmd, ""); ok {
			freeAt[s] = max(0, usual-h.Elapsed)
			known[s] = true
		}
	}
	for _, s := range allowed {
		if s < 0 || s >= n || !known[s] {
			return 0, false
		}
	}
	allSlots := make([]int, n)
	for i := range n {
		allSlots[i] = i
	}
	for _, w := range waiters {
		wSlots := w.q.Order
		if len(wSlots) == 0 {
			wSlots = allSlots
		}
		best := -1
		for _, s := range wSlots {
			if s < 0 || s >= n || !known[s] {
				continue
			}
			if best < 0 || freeAt[s] < freeAt[best] {
				best = s
			}
		}
		if best < 0 {
			continue
		}
		dur := run
		if w.q.Cmd != "" {
			if m, ok := slotMedianRun(recs, name, w.q.Cmd, ""); ok {
				dur = m
			}
		}
		freeAt[best] += dur
	}
	wait := freeAt[allowed[0]]
	for _, s := range allowed[1:] {
		if freeAt[s] < wait {
			wait = freeAt[s]
		}
	}
	return wait, true
}

// slotETAMessage is what the command tells the agent: "" when there is no
// estimate. wait < 0: unknown; queued: it is waiting for a slot; advice: add
// what to do meanwhile, which is only true of a run that went to the
// background (a foreground run's stderr is read after it has ended).
func slotETAMessage(name string, queued bool, wait, run time.Duration, advice bool) string {
	if run <= 0 {
		return ""
	}
	total := run
	if queued && wait > 0 {
		total += wait
	}
	mins := int((time.Duration(float64(total)*slotETAPad) + 30*time.Second) / time.Minute)
	if mins < 1 {
		return ""
	}
	n := strconv.Itoa(mins) + " minutes"
	if mins == 1 {
		n = "1 minute"
	}
	what := "command"
	if name == "tests" {
		what = "test"
	}
	var head string
	switch {
	case queued && wait < 0:
		head = fmt.Sprintf("The %s is queued, and once it starts is expected to take about %s.", what, n)
	case queued:
		head = fmt.Sprintf("The %s is queued, and is expected to complete in %s.", what, n)
	default:
		head = fmt.Sprintf("The %s is running, and is expected to complete in %s.", what, n)
	}
	if !advice {
		return head
	}
	return fmt.Sprintf("%s If you have other work to do in the meantime, handle it while you wait. Otherwise, end your turn and you'll be notified when the %s concludes.", head, what)
}

// slotRunsFrom projects completed, non-failed waitRec entries into slotRunRecs
// for ETA estimation.
func slotRunsFrom(recs []waitRec) []slotRunRec {
	var out []slotRunRec
	for _, r := range recs {
		if r.GaveUp || r.Failed || r.Secs < 0 || (r.Exit != nil && *r.Exit != 0) {
			continue
		}
		out = append(out, slotRunRec{
			Name: r.Name,
			Cmd:  slotHistoryKey(r.Cmd),
			Repo: r.Repo,
			At:   r.At,
			Secs: float64(r.Secs),
		})
	}
	return out
}

// slotRuns reads the record of finished successful runs from waits.jsonl
// (none when it can't be read), including older records from a legacy
// runs.jsonl predating waits.jsonl so upgrades keep existing ETA history.
func slotRuns(dir string) []slotRunRec {
	out := slotRunsFrom(readWaitRecs(dir))
	legacy := readLegacyRuns(dir)
	if len(legacy) == 0 {
		return out
	}
	if len(out) == 0 {
		return legacy
	}
	earliest := out[0].At
	for _, r := range out[1:] {
		if r.At < earliest {
			earliest = r.At
		}
	}
	var merged []slotRunRec
	for _, r := range legacy {
		if r.At < earliest {
			merged = append(merged, r)
		}
	}
	return append(merged, out...)
}

// readLegacyRuns reads a pre-WP-2040 runs.jsonl file read-only for upgrade
// continuity.
func readLegacyRuns(dir string) []slotRunRec {
	f, err := os.Open(filepath.Join(dir, "runs.jsonl")) // #nosec G304 -- our own directory
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var out []slotRunRec
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r slotRunRec
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Secs >= 0 {
			r.Cmd = slotHistoryKey(r.Cmd)
			out = append(out, r)
		}
	}
	return out
}

// slotHolders are the commands holding slots called name.
func slotHolders(dir, name string) []slotHolder {
	files, _ := filepath.Glob(filepath.Join(dir, name+".*.lock"))
	var out []slotHolder
	for _, p := range files {
		idx, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), name+"."), ".lock"))
		if err != nil {
			continue
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0o600) // #nosec G304 -- from our own directory
		if err != nil {
			continue
		}
		ok, err := slotTryLock(f)
		if err == nil && ok {
			_ = f.Close()
			continue
		}
		buf := make([]byte, 4096)
		n, _ := f.Read(buf)
		_ = f.Close()
		parts := strings.SplitN(strings.TrimSpace(string(buf[:n])), "\t", 8)
		if len(parts) < 4 {
			continue
		}
		session := ""
		if len(parts) >= 5 {
			session = parts[4]
		}
		cmd := slotCmdKey(parts[3])
		if len(parts) >= 6 && parts[5] != "" {
			cmd = parts[5]
		}
		repo := ""
		if len(parts) >= 8 {
			repo = parts[7]
		}
		ts, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(parts[0])
		since := time.Unix(ts, 0)
		out = append(out, slotHolder{Slot: idx, Pid: pid, WD: parts[2], Cmd: cmd, Session: session, Repo: repo, Since: since, Elapsed: time.Since(since)})
	}
	return out
}

func slotWaiterPath(dir, name string) string {
	return filepath.Join(dir, fmt.Sprintf("%s.%d.queue", name, os.Getpid()))
}

// slotSession is the Claude Code session this process runs in ("" outside
// one), recorded in its slot files: another process can't read it on darwin
// (audit #1382.1).
func slotSession() string { return os.Getenv("CLAUDE_CODE_SESSION_ID") }

// slotOwn says whether a slot file's process is session's: by the session
// it recorded, else by its environment, else (a wp from before sessions were
// recorded, on darwin) whether it began just now.
func slotOwn(recorded string, pid int, session string, young bool) bool {
	if recorded != "" {
		return recorded == session
	}
	if s := slotPidSession(pid); s != "" {
		return s == session
	}
	return young
}

// slotWaiterFile holds this process's locked NAME.PID.queue file.
type slotWaiterFile struct {
	path string
	f    *os.File
}

// slotOpenWaiter atomically writes and locks NAME.PID.queue under a temp name
// before renaming it into place, so no reader ever sees an unlocked or half-
// written file (WP-1876, WP-2040).
func slotOpenWaiter(dir, name string, q queueRec) *slotWaiterFile {
	p := slotWaiterPath(dir, name)
	f := writeLockedWaiter(p, q)
	if f == nil {
		return nil
	}
	return &slotWaiterFile{path: p, f: f}
}

func writeLockedWaiter(p string, q queueRec) *os.File {
	q.Locked = true
	b, err := json.Marshal(q)
	if err != nil {
		return nil
	}
	tmp := p + ".new"
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304 -- our own directory
	if err != nil {
		return nil
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return nil
	}
	if ok, err := slotTryLock(f); !ok || err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return nil
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return nil
	}
	return f
}

// replace atomically swaps the waiter file's content for q while keeping the
// path locked continuously (no torn read or unlocked window).
func (w *slotWaiterFile) replace(q queueRec) {
	if w == nil || w.path == "" {
		return
	}
	nf := writeLockedWaiter(w.path, q)
	if nf == nil {
		return
	}
	old := w.f
	w.f = nf
	if old != nil {
		_ = old.Close()
	}
}

// close removes the waiter file and releases its lock. Safe to call twice.
func (w *slotWaiterFile) close() {
	if w == nil {
		return
	}
	if w.path != "" {
		_ = os.Remove(w.path)
		w.path = ""
	}
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

// slotAddWaiter registers this process as waiting from now, for any slot.
func slotAddWaiter(dir, name string) (remove func()) {
	return slotAddWaiterFor(dir, name, time.Now(), nil)
}

// slotAddWaiterFor registers this process as waiting since arrival for the
// slots in order (nil: none is recorded); the result removes it.
func slotAddWaiterFor(dir, name string, arrival time.Time, order []int) (remove func()) {
	wf := slotOpenWaiter(dir, name, queueRec{
		Since:   arrival.Unix(),
		SinceNS: arrival.UnixNano(),
		Session: slotSession(),
		Order:   order,
	})
	if wf == nil {
		return func() {}
	}
	return wf.close
}

// slotWaiter is a live waiter of a slot name.
type slotWaiter struct {
	name string
	pid  int
	at   int64 // unix ns
	q    queueRec
	seen time.Time // when its file was last refreshed (its last poll)
}

// slotLiveWaiters are the live waiters of name.
func slotLiveWaiters(dir, name string) []slotWaiter {
	return slotLiveWaitersAll(dir, name)
}

// slotLiveWaitersAll reads live NAME.PID.queue files (for one name, or all
// names when name == ""). Files written with Locked:true are verified via
// flock (the lock goes with the process, however it died); legacy unlocked
// .queue files fall back to slotPidAlive. Dead files are removed.
func slotLiveWaitersAll(dir, name string) []slotWaiter {
	var ws []slotWaiter
	pat := "*.queue"
	if name != "" {
		pat = name + ".*.queue"
	}
	files, _ := filepath.Glob(filepath.Join(dir, pat))
	for _, p := range files {
		base := strings.TrimSuffix(filepath.Base(p), ".queue")
		i := strings.LastIndex(base, ".")
		if i <= 0 {
			continue
		}
		wName := base[:i]
		if name != "" && wName != name {
			continue
		}
		pid, err := strconv.Atoi(base[i+1:])
		if err != nil {
			continue
		}
		if w, ok := readLiveWaiterFile(p, wName, pid, true); ok {
			ws = append(ws, w)
		}
	}
	return ws
}

// readLiveWaiterFile reads one NAME.PID.queue file and checks liveness. Before
// removing an unlocked file, it verifies with os.SameFile that path p still
// refers to the same inode so a concurrent replace() cannot have its newly
// renamed waiter file unlinked by a reader holding the old fd (WP-2040).
func readLiveWaiterFile(p, wName string, pid int, retry bool) (slotWaiter, bool) {
	f, err := os.Open(p) // #nosec G304 -- our own directory
	if err != nil {
		return slotWaiter{}, false
	}
	unlocked, lerr := slotTryLock(f)
	b, rerr := io.ReadAll(io.LimitReader(f, 8192))
	st, serr := f.Stat()
	var seen time.Time
	if serr == nil {
		seen = st.ModTime()
	}
	var q queueRec
	parsed := rerr == nil && json.Unmarshal(b, &q) == nil
	if lerr == nil && unlocked {
		if !parsed || q.Locked || !slotPidAlive(pid) {
			cur, cerr := os.Stat(p)
			replaced := cerr == nil && serr == nil && !os.SameFile(st, cur)
			if cerr == nil && serr == nil && os.SameFile(st, cur) {
				_ = os.Remove(p)
			}
			_ = f.Close()
			if replaced && retry {
				return readLiveWaiterFile(p, wName, pid, false)
			}
			return slotWaiter{}, false
		}
	}
	_ = f.Close()
	if !parsed {
		return slotWaiter{}, false
	}
	at := q.SinceNS
	if at == 0 {
		at = q.Since * int64(time.Second)
	}
	return slotWaiter{name: wName, pid: pid, at: at, q: q, seen: seen}, true
}

// slotWaiterStale is how long another process's waiter file may go without a
// refresh before it blocks nobody: a waiter that is alive but not polling
// (stopped with Ctrl-Z, hung) must not hold up the ones behind it. A waiter
// refreshes its file on every poll of its wait loop (backing off from slotPoll
// up to slotPollCeiling(), 2s; WP-2548), leaving ~8s of scheduling slack on
// loaded machines while a stopped waiter being passed 10 seconds late costs
// nearly nothing.
const slotWaiterStale = 10 * time.Second

// slotTouchWaiter refreshes this process's waiter file of name: its poll is
// the sign that it is still waiting. Best effort.
func slotTouchWaiter(dir, name string) {
	now := time.Now()
	_ = os.Chtimes(slotWaiterPath(dir, name), now, now)
}

// slotBlockedSlots are the slots a waiter that came at arrival (unix ns) may
// not try yet: those an earlier live waiter may take. Ties go to the lower
// pid. A waiter held back behind its worktree's long run has BehindOwn set
// (and no Order), so it blocks nobody, and one that can't use a slot doesn't
// block it: a long waiter at the head leaves the upper slots to the short ones
// (WP-1876, WP-ADR150). A waiter of an older wp that recorded no slots blocks
// none, and neither does another process's waiter whose file was not refreshed
// within slotWaiterStale.
func slotBlockedSlots(dir, name string, arrival int64) (blocked func(slot int) bool) {
	return slotBlockedSlotsAt(dir, name, arrival, time.Now())
}

// slotBlockedSlotsAt is slotBlockedSlots as of now.
func slotBlockedSlotsAt(dir, name string, arrival int64, now time.Time) (blocked func(slot int) bool) {
	return slotBlockedSlotsFor(dir, name, "", arrival, now)
}

// slotRepoFairMaxAge bounds overtaking in per-repo fairness (WP-2414): a
// waiter from an active repo is demoted behind slot-less repos only while it
// has waited less than slotRepoFairMaxAge. Once it has waited >=
// slotRepoFairMaxAge, it joins tier 0 at its original arrival time so no
// later-arriving repo can pass it indefinitely, preserving the strict total
// order (demoted(w, now), w.at, w.pid).
const slotRepoFairMaxAge = 2 * time.Minute

// slotBlockedSlotsFor is slotBlockedSlotsAt with bounded per-repo fairness
// (WP-2414): waiters from repos that currently hold no slot of name have
// priority over waiters from repos that already hold one, while the
// active-repo waiter has waited less than slotRepoFairMaxAge. Within each
// tier, arrival time and pid break ties, giving a strict total order
// (demoted(w, now), w.at, w.pid) across all waiters (including legacy
// empty-repo waiters, which sit in tier false).
func slotBlockedSlotsFor(dir, name, myRepo string, arrival int64, now time.Time) (blocked func(slot int) bool) {
	me := os.Getpid()
	var live []slotWaiter
	needRepos := false
	for _, w := range slotLiveWaiters(dir, name) {
		if w.pid != me && !w.q.BehindOwn && len(w.q.Order) > 0 && now.Sub(w.seen) <= slotWaiterStale {
			live = append(live, w)
			if w.q.Repo != myRepo {
				needRepos = true
			}
		}
	}
	var activeRepos map[string]bool
	if needRepos {
		for _, h := range slotHolders(dir, name) {
			if h.Repo != "" {
				if activeRepos == nil {
					activeRepos = make(map[string]bool)
				}
				activeRepos[h.Repo] = true
			}
		}
	}
	demoted := func(repo string, at int64) bool {
		return repo != "" && activeRepos[repo] && now.Sub(time.Unix(0, at)) < slotRepoFairMaxAge
	}
	meDemoted := demoted(myRepo, arrival)
	var ahead []slotWaiter
	for _, w := range live {
		wDemoted := demoted(w.q.Repo, w.at)
		if (!wDemoted && meDemoted) || (wDemoted == meDemoted && (w.at < arrival || (w.at == arrival && w.pid < me))) {
			ahead = append(ahead, w)
		}
	}
	return func(slot int) bool {
		for _, w := range ahead {
			if slices.Contains(w.q.Order, slot) {
				return true
			}
		}
		return false
	}
}

// slotBlockedHostSlotsFor enforces cross-name FCFS + bounded per-repo fairness
// on the shared host heavy-slot pool (WP-2551). Only live waiters actively
// contending for the host pool (HostWaiting==true) block host slots, so a
// waiter blocked on its own named pool (e.g. lint -n 1) never head-of-line
// blocks an unrelated slot name (e.g. tests) from taking a free host slot.
func slotBlockedHostSlotsFor(dir, myRepo string, arrival int64, now time.Time) (blocked func(slot int) bool) {
	me := os.Getpid()
	var live []slotWaiter
	needRepos := false
	for _, w := range slotLiveWaitersAll(dir, "") {
		if w.pid != me && !w.q.BehindOwn && w.q.HostWaiting && len(w.q.HostOrder) > 0 && now.Sub(w.seen) <= slotWaiterStale {
			live = append(live, w)
			if w.q.Repo != myRepo {
				needRepos = true
			}
		}
	}
	var activeRepos map[string]bool
	if needRepos {
		for _, h := range slotHolders(dir, slotHostPoolName) {
			if h.Repo != "" {
				if activeRepos == nil {
					activeRepos = make(map[string]bool)
				}
				activeRepos[h.Repo] = true
			}
		}
	}
	demoted := func(repo string, at int64) bool {
		return repo != "" && activeRepos[repo] && now.Sub(time.Unix(0, at)) < slotRepoFairMaxAge
	}
	meDemoted := demoted(myRepo, arrival)
	var ahead []slotWaiter
	for _, w := range live {
		wDemoted := demoted(w.q.Repo, w.at)
		if (!wDemoted && meDemoted) || (wDemoted == meDemoted && (w.at < arrival || (w.at == arrival && w.pid < me))) {
			ahead = append(ahead, w)
		}
	}
	return func(slot int) bool {
		for _, w := range ahead {
			if slices.Contains(w.q.HostOrder, slot) {
				return true
			}
		}
		return false
	}
}

// slotWaitersAheadOf returns the live slot waiters (excluding runs still
// behind their own worktree) that began before this process (session == "") or
// before session's latest waiter, ordered earliest first.
func slotWaitersAheadOf(dir, name, session string) []slotWaiter {
	mine, minePid := time.Now().UnixNano(), os.Getpid()
	if session == "" {
		if b, err := os.ReadFile(slotWaiterPath(dir, name)); err == nil { // #nosec G304 -- our own directory
			var q queueRec
			if json.Unmarshal(b, &q) == nil {
				if q.SinceNS != 0 {
					mine = q.SinceNS
				} else if q.Since != 0 {
					mine = q.Since * int64(time.Second)
				}
			}
		}
	}
	type entry struct {
		w   slotWaiter
		own bool
	}
	var ws []entry
	for _, w := range slotLiveWaiters(dir, name) {
		if w.q.BehindOwn {
			continue
		}
		if session == "" && w.pid == os.Getpid() {
			continue
		}
		own := false
		if session != "" {
			own = slotOwn(w.q.Session, w.pid, session, time.Since(time.Unix(0, w.at)) < 15*time.Second)
		}
		ws = append(ws, entry{w, own})
	}
	if session != "" {
		first := true
		for _, e := range ws {
			if e.own && (first || e.w.at > mine) {
				mine, minePid, first = e.w.at, e.w.pid, false
			}
		}
	}
	var ahead []slotWaiter
	for _, e := range ws {
		if !e.own && (e.w.at < mine || (e.w.at == mine && e.w.pid < minePid)) {
			ahead = append(ahead, e.w)
		}
	}
	sort.Slice(ahead, func(i, j int) bool {
		if ahead[i].at != ahead[j].at {
			return ahead[i].at < ahead[j].at
		}
		return ahead[i].pid < ahead[j].pid
	})
	return ahead
}

// slotQueuedAhead counts the live waiters that began before this process.
func slotQueuedAhead(dir, name string) int { return slotQueuedAheadOf(dir, name, "") }

// slotQueuedAheadOf is slotQueuedAhead for a command that isn't this process
// but one of session's (the wait hook asks about the command it is told of).
func slotQueuedAheadOf(dir, name, session string) int {
	return len(slotWaitersAheadOf(dir, name, session))
}

// slotQueuedNoteFor is the ETA line for a command that has to wait, using the
// known slot count and allowed slot order (short/long partitioning, WP-2040).
func slotQueuedNoteFor(dir, name, cmd string, n int, allowed []int) string {
	recs := slotRuns(dir)
	run, ok := slotMedianRun(recs, name, cmd, slotRepoKey())
	if !ok {
		return ""
	}
	wait, ok := slotWaitETAFor(recs, name, n, slotHolders(dir, name), slotWaitersAheadOf(dir, name, ""), allowed, run)
	if !ok {
		wait = -1
	}
	return slotETAMessage(name, true, wait, run, false)
}
