package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// A run in the tests slot gets exactly one CPU bound (WP-ADR161, WP-1876): the
// slot counts runs, but one go test uses every core.
const (
	// slotCPUEnv is the quota of a run as a percent of one core, or "off".
	slotCPUEnv = "WAYPOINT_SLOT_CPU"
	// slotCPUDefault is the cap on the default quota: 1.5 cores. Under cgroup
	// and systemd scope enforcement (and Go builds under the env fallback, which
	// caps Go at max(1, quota/100) cores; non-Go commands have no OS-level cap
	// on the env fallback path), defaultSlotsFor(cores) * defaultSlotCPUQuota(cores)
	// <= cores * slotHostCPUShare%, reserving at least 25% host CPU headroom across all core
	// counts including single-core hosts (WP-2414); set it with WAYPOINT_SLOT_CPU.
	slotCPUDefault = 150
	// slotHostCPUShare is the percent of the host's CPU the default slots may
	// claim together; the rest is headroom for agents, hooks and the OS.
	slotHostCPUShare = 75
	// slotCPUSlice holds every scope this makes.
	slotCPUSlice = "waypoint-tests.slice"
)

// The kinds of bound a run had (waitRec.Bound).
const (
	slotBoundCgroup = "cgroup" // its own cgroup already has a cpu.max quota
	slotBoundScope  = "scope"  // a systemd user scope with CPUQuota
	slotBoundEnv    = "env"    // GOMAXPROCS and GOFLAGS -p: Go only
	slotBoundNone   = "none"   // WAYPOINT_SLOT_CPU=off
)

// slotCPUWarn is where a bad WAYPOINT_SLOT_CPU is said.
var slotCPUWarn io.Writer = os.Stderr

// slotCPUWarned holds the bad values already said (with where they were
// said), so a run that asks for its bound twice says one once.
var slotCPUWarned sync.Map

// defaultSlotCPUQuota returns the default per-slot CPU quota (percent of one
// core) for a host with cores CPU cores so defaultSlotsFor(cores) * quota <=
// cores * slotHostCPUShare% across all core counts including single-core hosts
// (WP-2414). It does not know a caller's -n: more slots than the default, or a
// WAYPOINT_SLOT_CPU above this, is the caller's choice of a bigger share.
func defaultSlotCPUQuota(cores int) int {
	if cores <= 0 {
		return slotCPUDefault
	}
	slots := defaultSlotsFor(cores)
	return min(slotCPUDefault, cores*slotHostCPUShare/slots)
}

// slotCPUQuota is the quota in percent of one core; on false means off. A
// value that is not a number is said once on stderr and the default is used:
// the run is not refused over a setting.
func slotCPUQuota() (quota int, on bool) {
	def := defaultSlotCPUQuota(runtime.NumCPU())
	v := strings.TrimSpace(os.Getenv(slotCPUEnv))
	switch strings.ToLower(v) {
	case "":
		return def, true
	case "off":
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(v, "%"))
	if err != nil || n <= 0 {
		type said struct {
			w io.Writer
			v string
		}
		if _, again := slotCPUWarned.LoadOrStore(said{slotCPUWarn, v}, true); again {
			return def, true
		}
		_, _ = fmt.Fprintf(slotCPUWarn, "wp slot: %s=%q is not a percent of one core (for example 150) or off; using %d\n", slotCPUEnv, v, def)
		return def, true
	}
	return n, true
}

// slotCPUProbes are the facts the choice of bound depends on, so tests can
// give them.
type slotCPUProbes struct {
	goos    string
	cgroup  func() bool // the process's cgroup is limited by cpu.max
	userBus func() bool // systemd-run is there and a user bus is reachable
}

// slotCPUProbeFn is where the probes come from; a variable for the tests.
var slotCPUProbeFn = realSlotCPUProbes

func realSlotCPUProbes() slotCPUProbes {
	return slotCPUProbes{goos: runtime.GOOS, cgroup: ownCgroupBounded, userBus: userBusReachable}
}

// chooseCPUBound is the kind of bound a run gets, in order: off, a quota the
// process already sits under, a systemd user scope, the environment. Runner
// jobs follow the same order (WP-2040): the runner governor no longer paces
// agent jobs on CPU or load (WP-1915), relying on test slots to bound them.
func chooseCPUBound(p slotCPUProbes, on bool) string {
	switch {
	case !on:
		return slotBoundNone
	case p.goos == "linux" && p.cgroup():
		return slotBoundCgroup
	case p.goos == "linux" && p.userBus():
		return slotBoundScope
	}
	return slotBoundEnv
}

// slotBoundKind is the bound a run started now gets and its quota.
func slotBoundKind() (kind string, quota int) {
	q, on := slotCPUQuota()
	return chooseCPUBound(slotCPUProbeFn(), on), q
}

// inRunnerJob says whether this is a command of a runner's agent job: the
// runner marks its agent jobs (runnerJobEnv) and gives an agent job its
// slot-waits file (slotWaitsEnv).
func inRunnerJob() bool {
	return os.Getenv(runnerJobEnv) != "" || os.Getenv(slotWaitsEnv) != ""
}

// userBusDir returns the directory containing the systemd user bus socket:
// XDG_RUNTIME_DIR when set, else /run/user/<uid> on Linux when a runner job
// stripped XDG_RUNTIME_DIR (WP-418, WP-2040).
func userBusDir() string {
	hasBus := func(dir string) bool {
		st, err := os.Stat(filepath.Join(dir, "bus")) // #nosec G703 -- the user's own runtime folder, only whether the socket is there
		return err == nil && st.Mode()&os.ModeSocket != 0
	}
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		if hasBus(rt) {
			return rt
		}
		return ""
	}
	if runtime.GOOS != "linux" {
		return ""
	}
	rt := filepath.Join(runtimeDirBase, strconv.Itoa(os.Getuid()))
	if hasBus(rt) {
		return rt
	}
	return ""
}

// userBusReachable says whether systemd-run can reach a user bus: it is on
// PATH and the user's bus socket is present.
func userBusReachable() bool {
	if userBusDir() == "" {
		return false
	}
	_, err := exec.LookPath("systemd-run")
	return err == nil
}

// ownCgroupBounded says whether the process's cgroup, or one above it, has a
// cpu.max quota (cgroup v2).
func ownCgroupBounded() bool {
	return cgroupBounded("/proc/self/cgroup", "/sys/fs/cgroup")
}

// cgroupBounded reads the process's cgroup from procCgroup and walks up from
// it under root looking for a cpu.max whose quota is not "max".
func cgroupBounded(procCgroup, root string) bool {
	b, err := os.ReadFile(procCgroup) // #nosec G304 -- /proc/self/cgroup
	if err != nil {
		return false
	}
	rel := ""
	for _, l := range strings.Split(string(b), "\n") {
		if p, ok := strings.CutPrefix(l, "0::"); ok {
			rel = p
		}
	}
	if rel == "" {
		return false
	}
	for p := filepath.Clean("/" + rel); ; p = filepath.Dir(p) {
		if b, err := os.ReadFile(filepath.Join(root, p, "cpu.max")); err == nil { // #nosec G304 G703 -- a cgroup file
			if f := strings.Fields(string(b)); len(f) > 0 && f[0] != "max" {
				return true
			}
		}
		if p == "/" {
			return false
		}
	}
}

// slotScopeMarker runs first in the scope: it says on fd 3 that the scope
// started, "x" when the scope's cgroup has a cpu.max quota and "n" when it
// has none (unreadable counts as none), closes fd 3 so the command doesn't
// have it, and becomes the command at lower scheduling priority (nice -n 10
// when available, WP-2551). A scope with no quota bounds nothing, so there it
// first sets the Go limits runInScope handed it (slotNoQuota…), and in either
// case drops them. systemd-run exits 1 when it can't start the scope, as a
// command may, so without the marker the two can't be told apart.
const slotScopeMarker = `q=; { read q _ < /sys/fs/cgroup$(sed -n 's/^0:://p' /proc/self/cgroup)/cpu.max; } 2>/dev/null; m=n; [ -n "$q" ] && [ "$q" != max ] && m=x; if [ $m = n ]; then [ -n "${WP_SLOT_NOQUOTA_GOMAXPROCS:-}" ] && export GOMAXPROCS="$WP_SLOT_NOQUOTA_GOMAXPROCS"; [ -n "${WP_SLOT_NOQUOTA_GOFLAGS:-}" ] && export GOFLAGS="$WP_SLOT_NOQUOTA_GOFLAGS"; fi; [ -n "${WP_SLOT_UNSET_XDG_RUNTIME_DIR:-}" ] && unset XDG_RUNTIME_DIR; unset WP_SLOT_NOQUOTA_GOMAXPROCS WP_SLOT_NOQUOTA_GOFLAGS WP_SLOT_UNSET_XDG_RUNTIME_DIR; printf %s "$m" >&3; exec 3>&-; if command -v nice >/dev/null 2>&1; then exec nice -n 10 -- "$@"; fi; exec "$@"`

// slotNoQuotaPrefix names the variables that carry the Go limits into a
// scope, for slotScopeMarker to apply should the scope have no quota.
const slotNoQuotaPrefix = "WP_SLOT_NOQUOTA_"

// slotUnsetXDGEnv tells slotScopeMarker to unset XDG_RUNTIME_DIR before
// execing the command, when wp added it only so systemd-run could reach the
// user bus inside a runner job whose environment stripped it.
const slotUnsetXDGEnv = "WP_SLOT_UNSET_XDG_RUNTIME_DIR"

// noQuotaEnv is env (nil: this process's) with what goBoundEnv would add to
// it carried beside, under slotNoQuotaPrefix.
func noQuotaEnv(env []string, quota int) []string {
	if env == nil {
		env = os.Environ()
	}
	out := slices.Clone(env)
	for _, e := range goBoundEnv(env, quota, slotSavedGoFlagsFn) {
		if (strings.HasPrefix(e, "GOMAXPROCS=") || strings.HasPrefix(e, "GOFLAGS=")) && !slices.Contains(env, e) {
			out = append(out, slotNoQuotaPrefix+e)
		}
	}
	return out
}

// envLookup returns the last value of key in env (nil: os.Getenv).
func envLookup(env []string, key string) (string, bool) {
	if env == nil {
		return os.LookupEnv(key)
	}
	prefix := key + "="
	val, found := "", false
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, prefix); ok {
			val, found = v, true
		}
	}
	return val, found
}

// slotQuotaCores is the whole-core concurrency count for a percent quota:
// max(1, quota/100) so the env fallback never exceeds the quota (WP-2414).
func slotQuotaCores(quota int) int {
	return max(1, quota/100)
}

// cargoBoundEnv sets CARGO_BUILD_JOBS to the quota's core count when the
// caller has not set a non-empty one: unlike Go 1.25+, Cargo ignores cgroup
// cpu.max and would otherwise spawn NumCPU() rustc jobs inside a bounded scope
// (WP-2551).
func cargoBoundEnv(env []string, quota int) []string {
	if v, ok := envLookup(env, "CARGO_BUILD_JOBS"); ok && strings.TrimSpace(v) != "" {
		return env
	}
	out := slices.DeleteFunc(slices.Clone(env), func(e string) bool { return strings.HasPrefix(e, "CARGO_BUILD_JOBS=") })
	return append(out, "CARGO_BUILD_JOBS="+strconv.Itoa(slotQuotaCores(quota)))
}

// scopeEnv builds the environment passed to systemd-run: noQuotaEnv plus
// CARGO_BUILD_JOBS (when unset) and XDG_RUNTIME_DIR=busDir (marked for
// slotScopeMarker to unset before exec) when the caller's environment has no
// XDG_RUNTIME_DIR.
func scopeEnv(env []string, quota int, busDir string) []string {
	out := cargoBoundEnv(noQuotaEnv(env, quota), quota)
	if busDir == "" {
		return out
	}
	if v, ok := envLookup(env, "XDG_RUNTIME_DIR"); ok && v != "" {
		return out
	}
	out = slices.DeleteFunc(out, func(e string) bool { return strings.HasPrefix(e, "XDG_RUNTIME_DIR=") })
	return append(out, "XDG_RUNTIME_DIR="+busDir, slotUnsetXDGEnv+"=1")
}

// scopeUnitSeq distinguishes scopes started by the same wp process.
var scopeUnitSeq atomic.Uint64

func nextScopeUnit() string {
	return fmt.Sprintf("waypoint-slot-%d-%d.scope", os.Getpid(), scopeUnitSeq.Add(1))
}

// slotScopeCPUWeight is the cgroup v2 cpu.weight (default 100) assigned to
// heavy slot scopes so interactive shells, harnesses, and local services stay
// responsive under contention (WP-2551).
const slotScopeCPUWeight = "20"

// scopeArgv is the command line that runs argv in a systemd user scope with
// the quota (percent) and low CPUWeight; bin is systemd-run and unit (when
// non-empty) names the scope so cancellation can stop every process inside it.
func scopeArgv(bin, unit string, quota int, argv []string) []string {
	out := []string{bin, "--user", "--scope", "--quiet", "--collect", "--slice=" + slotCPUSlice}
	if unit != "" {
		out = append(out, "--unit="+unit)
	}
	out = append(out, "-p", "CPUQuota="+strconv.Itoa(quota)+"%", "-p", "CPUWeight="+slotScopeCPUWeight,
		"--", "/bin/sh", "-c", slotScopeMarker, "sh")
	return append(out, argv...)
}

// slotSavedGoFlagsFn is what go env GOFLAGS prints, the flags saved with go
// env -w; a variable for the tests.
var slotSavedGoFlagsFn = savedGoFlags

// savedGoFlags asks go for its GOFLAGS setting; "" when go is not found or
// fails, which leaves the bound as it was without this.
func savedGoFlags() string {
	bin, err := exec.LookPath("go")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "env", "GOFLAGS").Output() // #nosec G204 -- a fixed argument
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// goBoundEnv is env with Go and Cargo held to the cores of the quota:
// GOMAXPROCS, a -p in GOFLAGS, and CARGO_BUILD_JOBS, each only when the caller
// hasn't set one. An environment GOFLAGS overrides the flags saved with go env
// -w, so when the environment has none the -p is added to the saved ones
// (saved, nil for none), and left out when they have a -p of their own.
func goBoundEnv(env []string, quota int, saved func() string) []string {
	k := strconv.Itoa(slotQuotaCores(quota))
	procsVal, procsOK := envLookup(env, "GOMAXPROCS")
	hasProcs := procsOK && strings.TrimSpace(procsVal) != ""
	cargoVal, cargoOK := envLookup(env, "CARGO_BUILD_JOBS")
	hasCargo := cargoOK && strings.TrimSpace(cargoVal) != ""
	flags, fromEnv := "", false
	out := make([]string, 0, len(env)+3)
	for _, e := range env {
		switch {
		case strings.HasPrefix(e, "GOMAXPROCS="):
			if !hasProcs {
				continue
			}
		case strings.HasPrefix(e, "CARGO_BUILD_JOBS="):
			if !hasCargo {
				continue
			}
		case strings.HasPrefix(e, "GOFLAGS="):
			flags, fromEnv = strings.TrimPrefix(e, "GOFLAGS="), true
			continue
		}
		out = append(out, e)
	}
	if !hasProcs {
		out = append(out, "GOMAXPROCS="+k)
	}
	if !hasCargo {
		out = append(out, "CARGO_BUILD_JOBS="+k)
	}
	if !fromEnv && saved != nil {
		flags = saved()
	}
	hasP := false
	for _, f := range strings.Fields(flags) {
		if f == "-p" || f == "--p" || strings.HasPrefix(f, "-p=") || strings.HasPrefix(f, "--p=") {
			hasP = true
		}
	}
	if !hasP {
		flags = strings.TrimSpace(flags + " -p=" + k)
	}
	if flags != "" && (fromEnv || !hasP) {
		out = append(out, "GOFLAGS="+flags)
	}
	return out
}

// runSlotBound runs argv in dir ("" for this one) with env under the one CPU
// bound slotBoundKind picks, and returns its exit code and the bound it had.
// A scope that can't start falls back to the env bound; the command runs once.
func runSlotBound(ctx context.Context, dir string, env, argv []string, in io.Reader, out, errw io.Writer) (int, string, error) {
	kind, quota := slotBoundKind()
	tell := func() {
		if p, ok := ctx.Value(slotRanKeyT{}).(*slotRan); ok {
			p.kind = kind
			if p.set != nil {
				p.set(kind)
			}
		}
	}
	if kind == slotBoundScope {
		code, started, _, err := runInScope(ctx, dir, env, argv, quota, in, out, errw, func(bounded bool) {
			// The marker says the scope started: from here the command runs
			// under it, and the lock file says so before its work begins.
			if !bounded {
				kind = slotBoundEnv // no quota: the marker set the Go limits
			}
			tell()
		})
		if started {
			return code, kind, err
		}
		if ctx.Err() != nil {
			// Cancelled before the scope started: the next command does not run.
			return 128 + int(syscall.SIGTERM), kind, nil
		}
		kind = slotBoundEnv
	}
	niced := false
	if kind == slotBoundEnv {
		env = goBoundEnv(env, quota, slotSavedGoFlagsFn)
		niced = true
	}
	tell()
	code, err := runSlotPlainMaybeNice(ctx, dir, env, argv, in, out, errw, niced)
	return code, kind, err
}

// runSlotPlainMaybeNice runs argv via runSlotPlain, lowering scheduling
// priority with `nice -n 10` on Unix when niced is true and nice is available
// (WP-2551). Resolves argv[0] against dir and env's PATH first so missing
// commands report the same 127 error and custom PATH entries work.
func runSlotPlainMaybeNice(ctx context.Context, dir string, env, argv []string, in io.Reader, out, errw io.Writer, niced bool) (int, error) {
	if !niced || runtime.GOOS == "windows" || len(argv) == 0 {
		return runSlotPlain(ctx, dir, env, argv, in, out, errw)
	}
	resolved, err := lookPathIn(argv[0], dir, env)
	if err != nil {
		return 127, fmt.Errorf("%s: %w", argv[0], err)
	}
	niceBin, err := exec.LookPath("nice")
	if err != nil {
		return runSlotPlain(ctx, dir, env, argv, in, out, errw)
	}
	niceArgv := make([]string, 0, len(argv)+4)
	niceArgv = append(niceArgv, niceBin, "-n", "10", "--", resolved)
	niceArgv = append(niceArgv, argv[1:]...)
	return runSlotPlain(ctx, dir, env, niceArgv, in, out, errw)
}

// slotRanKeyT is the context key of a *slotRan runSlotBound tells the bound
// it runs under, for a hold whose commands are run by its caller (runInSlotDo).
type slotRanKeyT struct{}

// slotRan is the bound the command ran under, and set (when not nil) is told
// it the moment it is known, before the command's work starts, so the lock
// file wp slot ls reads is right for the whole run.
type slotRan struct {
	kind string
	set  func(string)
}

// stopScopeUnitFn signals every process in a systemd user scope on cancel; a
// variable for the tests.
var stopScopeUnitFn = stopScopeUnit

func stopScopeUnit(ctx context.Context, unit, busDir, sig string) {
	if unit == "" || runtime.GOOS != "linux" {
		return
	}
	sc, err := exec.LookPath("systemctl")
	if err != nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c := exec.CommandContext(cctx, sc, "--user", "kill", "--kill-who=all", "--signal="+sig, unit) // #nosec G204 -- fixed arguments and our own scope unit
	if busDir != "" && os.Getenv("XDG_RUNTIME_DIR") == "" {
		c.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+busDir)
	}
	_ = c.Run()
}

// lookPathIn checks whether file resolves to an executable in dir (for paths
// containing a separator) or along absolute entries of env's PATH (nil: parent
// PATH), matching exec.LookPath's refusal of relative PATH entries while
// honoring dir and custom env PATH for both scoped and plain runs (WP-2040).
func lookPathIn(file, dir string, env []string) (string, error) {
	if file == "" {
		return "", exec.ErrNotFound
	}
	isExec := func(p string) bool {
		st, err := os.Stat(p) // #nosec G703 -- checking whether the command to run exists
		return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
	}
	absOr := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
		return p
	}
	if strings.ContainsRune(file, os.PathSeparator) || strings.ContainsRune(file, '/') {
		p := file
		if !filepath.IsAbs(p) && dir != "" {
			p = filepath.Join(dir, p)
		}
		if isExec(p) {
			return absOr(p), nil
		}
		return "", exec.ErrNotFound
	}
	pathVal, _ := envLookup(env, "PATH")
	if pathVal == "" {
		return "", exec.ErrNotFound
	}
	for _, entry := range filepath.SplitList(pathVal) {
		if entry == "" || !filepath.IsAbs(entry) {
			continue
		}
		p := filepath.Join(entry, file)
		if isExec(p) {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

// runInScope runs argv in a systemd user scope. started false says the scope
// did not start and argv did not run; bounded says the scope has a quota.
// onStart (when not nil) is called with bounded as soon as the marker says the
// scope started, while the command runs.
func runInScope(ctx context.Context, dir string, env, argv []string, quota int, in io.Reader, out, errw io.Writer, onStart func(bounded bool)) (code int, started, bounded bool, err error) {
	if len(argv) == 0 {
		return 0, false, false, nil
	}
	bin, lerr := exec.LookPath("systemd-run")
	if lerr != nil {
		return 0, false, false, nil
	}
	if _, lerr := lookPathIn(argv[0], dir, env); lerr != nil {
		return 0, false, false, nil // the plain run says what is missing
	}
	r, w, perr := os.Pipe()
	if perr != nil {
		return 0, false, false, nil
	}
	defer func() { _ = r.Close() }()
	busDir := userBusDir()
	unit := nextScopeUnit()
	full := scopeArgv(bin, unit, quota, argv)
	cmd := exec.Command(full[0], full[1:]...) // #nosec G204 G702 -- running the command is the point
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, scopeEnv(env, quota, busDir), in, out, errw
	setSlotWaitDelay(cmd, out, errw)
	cmd.ExtraFiles = []*os.File{w}
	grouped := !isTerminalReader(in)
	defer slotLockOSThread(grouped)()
	setSlotProcGroup(cmd, grouped)
	serr := cmd.Start()
	_ = w.Close()
	if serr != nil {
		return 0, false, false, nil
	}
	// The marker writes one byte and closes its end before the command
	// starts, so the read ends then, not when the command does.
	var b []byte
	read := make(chan struct{})
	go func() {
		defer close(read)
		b, _ = io.ReadAll(r)
		if len(b) > 0 && onStart != nil {
			onStart(b[0] == 'x')
		}
	}()
	onCancel := func(stopCtx context.Context, sig string) {
		stopScopeUnitFn(stopCtx, unit, busDir, sig)
	}
	code, err = waitSlotCmd(ctx, cmd, grouped, onCancel)
	_ = r.SetReadDeadline(time.Now().Add(time.Second))
	<-read
	return code, len(b) > 0, len(b) > 0 && b[0] == 'x', err
}
