//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// runnerJobSlice holds transient scopes created for runner jobs, sibling
	// to slotCPUSlice (waypoint-tests.slice) under waypoint.slice.
	runnerJobSlice = "waypoint-jobs.slice"

	// runnerJobTagEnv tags every process spawned for an isolated runner job
	// command so Linux /proc reaping can find escaped setsid/setpgid
	// descendants even when systemd-run is unavailable or a child moved to
	// another scope (e.g. via wp slot into waypoint-tests.slice).
	runnerJobTagEnv = "WAYPOINT_RUNNER_JOB_TAG"

	// jobUnsetXDGEnv tells jobScopeTrampoline to unset XDG_RUNTIME_DIR before
	// execing the target command when wp added it only so systemd-run could
	// reach the user bus.
	jobUnsetXDGEnv = "WP_JOB_UNSET_XDG_RUNTIME_DIR"
)

// jobScopeTrampoline runs first inside a transient systemd user scope: it
// captures the scope's cgroup v2 path, unsets XDG_RUNTIME_DIR if wp added it
// only for systemd-run, writes "x<cgroup>" to fd 3, closes fd 3 so the child
// never inherits it, and execs the target command.
const jobScopeTrampoline = `cg=$(sed -n 's/^0:://p' /proc/self/cgroup 2>/dev/null); [ -n "${WP_JOB_UNSET_XDG_RUNTIME_DIR:-}" ] && unset XDG_RUNTIME_DIR; unset WP_JOB_UNSET_XDG_RUNTIME_DIR; printf 'x%s' "$cg" >&3; exec 3>&-; exec "$@"`

var (
	jobUnitSeq atomic.Uint64

	// Hooks for unit tests.
	jobBusDirFn        = userBusDir
	jobSystemdRunPath  = func() (string, error) { return exec.LookPath("systemd-run") }
	jobStopScopeUnitFn = stopScopeUnit
	cgroupRootDir      = "/sys/fs/cgroup"
	procRootDir        = "/proc"
	killPIDFn          = syscall.Kill
)

func nextJobUnit() string {
	return fmt.Sprintf("waypoint-job-%d-%d.scope", os.Getpid(), jobUnitSeq.Add(1))
}

func nextJobTag() string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("wp-%d-%d-%s", os.Getpid(), jobUnitSeq.Add(1), hex.EncodeToString(rnd[:]))
}

// jobScopeEnv returns two environments derived from baseEnv (nil: os.Environ()):
// plainEnv has any caller-supplied runnerJobTagEnv/jobUnsetXDGEnv stripped and
// our fresh tag added; scopedEnv additionally provides XDG_RUNTIME_DIR=busDir
// (marked for jobScopeTrampoline to unset before exec) when plainEnv lacks one.
func jobScopeEnv(baseEnv []string, tag, busDir string) (scopedEnv, plainEnv []string) {
	base := baseEnv
	if base == nil {
		base = os.Environ()
	}
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, runnerJobTagEnv) || strings.EqualFold(k, jobUnsetXDGEnv) {
			continue
		}
		plainEnv = append(plainEnv, kv)
	}
	plainEnv = append(plainEnv, runnerJobTagEnv+"="+tag)

	scopedEnv = slices.Clone(plainEnv)
	if busDir == "" {
		return scopedEnv, plainEnv
	}
	if v, ok := envLookup(plainEnv, "XDG_RUNTIME_DIR"); ok && v != "" {
		return scopedEnv, plainEnv
	}
	scopedEnv = slices.DeleteFunc(scopedEnv, func(e string) bool { return strings.HasPrefix(e, "XDG_RUNTIME_DIR=") })
	scopedEnv = append(scopedEnv, "XDG_RUNTIME_DIR="+busDir, jobUnsetXDGEnv+"=1")
	return scopedEnv, plainEnv
}

// parseScopeMarker validates the marker written by jobScopeTrampoline on fd 3.
// It returns ok=true if the scope actually started, and the relative cgroup v2
// path if it matches the transient scope unit we created.
func parseScopeMarker(marker []byte, unit string) (ok bool, cgRel string) {
	if len(marker) == 0 || marker[0] != 'x' {
		return false, ""
	}
	cg := strings.TrimSpace(string(marker[1:]))
	if cg == "" || !strings.HasPrefix(cg, "/") || strings.Contains(cg, "..") || strings.ContainsAny(cg, "\x00 \t\r\n") {
		return true, ""
	}
	if unit != "" && !strings.HasSuffix(cg, "/"+unit) {
		return true, ""
	}
	return true, cg
}

// cmdPathExecutable checks whether cmd.Path resolves to an existing executable
// file before attempting systemd-run, so missing binaries fall straight through
// to cmd.Start() and return Go's normal *os.PathError.
func cmdPathExecutable(path, dir string) bool {
	if path == "" {
		return false
	}
	p := path
	if !filepath.IsAbs(p) && dir != "" {
		p = filepath.Join(dir, p)
	}
	st, err := os.Stat(p) // #nosec G703 -- checking whether the command to run exists
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

// startAndWaitIsolated runs cmd in a transient systemd user scope when a user
// bus and systemd-run are reachable, falling back gracefully to direct
// execution otherwise. On exit (normal or cancelled), it reaps the process
// group, the transient cgroup scope, and any remaining descendants carrying
// this invocation's unique env tag (WP-2245).
func startAndWaitIsolated(ctx context.Context, cmd *exec.Cmd) (started bool, err error) {
	if cmd.Err != nil {
		return false, cmd.Err
	}
	tag := nextJobTag()
	busDir := jobBusDirFn()
	scopedEnv, plainEnv := jobScopeEnv(cmd.Env, tag, busDir)

	if ctx.Err() == nil && busDir != "" && cmdPathExecutable(cmd.Path, cmd.Dir) {
		if srBin, lerr := jobSystemdRunPath(); lerr == nil {
			var (
				seeker    io.Seeker
				stdinPos  int64
				canRewind bool
			)
			if cmd.Stdin != nil {
				if s, ok := cmd.Stdin.(io.Seeker); ok {
					if pos, serr := s.Seek(0, io.SeekCurrent); serr == nil {
						seeker, stdinPos, canRewind = s, pos, true
					}
				}
			}
			// Only attempt speculative scoping when stdin is nil or rewindable
			// so a pre-start systemd-run failure can fall back cleanly.
			if cmd.Stdin == nil || canRewind {
				scopeStarted, scopeErr := runInJobScope(ctx, cmd, srBin, busDir, scopedEnv, tag)
				if scopeStarted {
					return true, scopeErr
				}
				if ctx.Err() != nil {
					if scopeErr == nil {
						scopeErr = ctx.Err()
					}
					return cmd.Process != nil, scopeErr
				}
				if canRewind {
					_, _ = seeker.Seek(stdinPos, io.SeekStart)
				}
			}
		}
	}

	origEnv := cmd.Env
	cmd.Env = plainEnv
	defer func() { cmd.Env = origEnv }()
	if cmd.SysProcAttr == nil {
		setProcGroup(cmd)
	}
	if cmd.Cancel == nil {
		killOnCancel(cmd)
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	waitErr := cmd.Wait()
	procExited(cmd)
	killGroup(cmd)
	reapTaggedProcs(tag)
	return true, waitErr
}

// runInJobScope starts cmd inside a transient systemd user scope. started=false
// means the trampoline never ran (e.g. systemd-run couldn't reach the user bus)
// and the target command did not run.
func runInJobScope(ctx context.Context, cmd *exec.Cmd, srBin, busDir string, scopedEnv []string, tag string) (started bool, err error) {
	r, w, perr := os.Pipe()
	if perr != nil {
		return false, nil
	}
	unit := nextJobUnit()
	argv := make([]string, 0, 12+len(cmd.Args))
	argv = append(argv,
		"--user", "--scope", "--quiet", "--collect",
		"--slice="+runnerJobSlice,
		"--unit="+unit,
		"--", "/bin/sh", "-c", jobScopeTrampoline, "sh", cmd.Path,
	)
	if len(cmd.Args) > 1 {
		argv = append(argv, cmd.Args[1:]...)
	}
	scmd := exec.CommandContext(ctx, srBin, argv...) // #nosec G204 G702 -- running the runner job inside a transient systemd user scope
	scmd.Dir = cmd.Dir
	scmd.Env = scopedEnv
	scmd.Stdin, scmd.Stdout, scmd.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
	scmd.ExtraFiles = []*os.File{w}
	setProcGroup(scmd)

	var (
		cgPath     atomic.Pointer[string]
		termMu     sync.Mutex
		termCancel context.CancelFunc
		termDone   chan struct{}
	)
	loadCg := func() string {
		if p := cgPath.Load(); p != nil {
			return *p
		}
		return ""
	}
	cancelTerm := func() {
		termMu.Lock()
		c := termCancel
		termMu.Unlock()
		if c != nil {
			c()
		}
	}
	waitTerm := func() {
		termMu.Lock()
		c, d := termCancel, termDone
		termMu.Unlock()
		if c != nil {
			c()
		}
		if d != nil {
			<-d
		}
	}

	scmd.Cancel = func() error {
		pid := scmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		tctx, tcancel := context.WithCancel(context.Background()) // #nosec G118 -- cancelled by waitTerm or the killGrace timer
		tdone := make(chan struct{})
		termMu.Lock()
		termCancel = tcancel
		termDone = tdone
		termMu.Unlock()
		go func() {
			defer close(tdone)
			defer tcancel()
			jobStopScopeUnitFn(tctx, unit, busDir, "TERM")
		}()
		killTimers.Store(scmd, time.AfterFunc(killGrace, func() {
			killTimers.Delete(scmd)
			cancelTerm()
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			killJobScope(loadCg(), unit, busDir)
		}))
		return nil
	}
	scmd.WaitDelay = 5 * time.Second

	serr := scmd.Start()
	_ = w.Close()
	if serr != nil {
		_ = r.Close()
		return false, serr
	}

	var marker []byte
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		marker, _ = io.ReadAll(io.LimitReader(r, 4096))
		if ok, cg := parseScopeMarker(marker, unit); ok && cg != "" {
			s := cg
			cgPath.Store(&s)
		}
	}()

	waitErr := scmd.Wait()
	_ = r.SetReadDeadline(time.Now().Add(time.Second))
	<-readDone
	_ = r.Close()

	procExited(scmd)
	killGroup(scmd)
	waitTerm()

	ok, cg := parseScopeMarker(marker, unit)
	if !ok {
		// Scope didn't reach the trampoline; still clean up best-effort if
		// ctx was cancelled mid-start.
		if ctx.Err() != nil {
			killJobScope(cg, unit, busDir)
			reapTaggedProcs(tag)
			cmd.Process = scmd.Process
			cmd.ProcessState = scmd.ProcessState
		}
		return false, waitErr
	}

	killJobScope(cg, unit, busDir)
	reapTaggedProcs(tag)
	cmd.Process = scmd.Process
	cmd.ProcessState = scmd.ProcessState
	return true, waitErr
}

// killJobScope terminates every remaining process inside the transient job
// scope. It prefers cgroup v2's atomic cgroup.kill control file (zero forks,
// no fork race) and falls back to systemctl --user kill when needed.
func killJobScope(cgRel, unit, busDir string) {
	if cgRel != "" {
		cgDir := filepath.Join(cgroupRootDir, filepath.FromSlash(cgRel))
		if _, err := os.Stat(cgDir); err != nil {
			if os.IsNotExist(err) {
				// Scope cgroup is already gone and collected: nothing left.
				return
			}
		} else {
			if err := os.WriteFile(filepath.Join(cgDir, "cgroup.kill"), []byte("1"), 0); err == nil { // #nosec G306 G703 -- kernel cgroup.kill control file
				return
			}
			// If systemd collected the cgroup concurrently, nothing is left.
			if _, serr := os.Stat(cgDir); os.IsNotExist(serr) {
				return
			}
			// Fallback for kernels without cgroup.kill: skip spawning
			// systemctl if cgroup.procs is readable and already empty.
			if procs, err := os.ReadFile(filepath.Join(cgDir, "cgroup.procs")); err == nil && strings.TrimSpace(string(procs)) == "" { // #nosec G304 G703 -- our transient job cgroup
				return
			}
		}
	}
	if unit != "" {
		jobStopScopeUnitFn(context.Background(), unit, busDir, "KILL")
	}
}

const (
	reapMaxPasses = 6
	reapPassDelay = 25 * time.Millisecond
)

// reapTaggedProcs SIGKILLs any live processes owned by this user whose
// /proc/<pid>/environ carries runnerJobTagEnv=tag.
func reapTaggedProcs(tag string) {
	if tag == "" {
		return
	}
	want := []byte(runnerJobTagEnv + "=" + tag)
	reapMatchingProcs(func(_ int, pidDir string) bool {
		return procHasEnvTag(pidDir, want)
	})
}

// workdirRoots returns the cleaned path(s) (original and symlink-resolved)
// identifying a job's checkout directory.
func workdirRoots(work string) []string {
	if work == "" {
		return nil
	}
	clean := filepath.Clean(work)
	if !filepath.IsAbs(clean) || clean == "/" {
		return nil
	}
	roots := []string{clean}
	if realPath, err := filepath.EvalSymlinks(clean); err == nil {
		realPath = filepath.Clean(realPath)
		if filepath.IsAbs(realPath) && realPath != "/" && realPath != clean {
			roots = append(roots, realPath)
		}
	} else if parentReal, perr := filepath.EvalSymlinks(filepath.Dir(clean)); perr == nil {
		cand := filepath.Clean(filepath.Join(parentReal, filepath.Base(clean)))
		if filepath.IsAbs(cand) && cand != "/" && cand != clean {
			roots = append(roots, cand)
		}
	}
	return roots
}

// reapWorkdirProcs SIGKILLs any live processes owned by this user whose
// /proc/<pid>/cwd is work or inside work (including Linux's " (deleted)"
// suffix), so escaped grandchildren cannot survive worktree deletion (WP-2245).
func reapWorkdirProcs(work string) {
	roots := workdirRoots(work)
	if len(roots) == 0 {
		return
	}
	reapMatchingProcs(func(_ int, pidDir string) bool {
		return procInWorkdir(pidDir, roots)
	})
}

// hasLiveWorkdirProc reports whether any non-zombie process owned by this user
// (other than this process) currently has /proc/<pid>/cwd inside work
// (Audit #5295.5).
func hasLiveWorkdirProc(work string) bool {
	roots := workdirRoots(work)
	if len(roots) == 0 {
		return false
	}
	entries, err := os.ReadDir(procRootDir)
	if err != nil {
		return false
	}
	self := os.Getpid()
	uid := uint32(os.Getuid()) // #nosec G115 -- Linux UIDs are non-negative 32-bit integers
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == self {
			continue
		}
		pidDir := filepath.Join(procRootDir, e.Name())
		if !procOwnedBy(pidDir, uid) || procIsZombie(pidDir) {
			continue
		}
		if procInWorkdir(pidDir, roots) {
			return true
		}
	}
	return false
}

// sampleWorkdirProcs reads CPU ticks, I/O bytes, live process identities, and
// Waypoint waiter detection for all non-zombie processes owned by this user
// whose cwd is inside work or that descend from such a process (so children
// that cd outside work are still observed). ok is false when /proc cannot be
// read or work is empty.
func sampleWorkdirProcs(work string) (workdirProcSample, bool) {
	roots := workdirRoots(work)
	if len(roots) == 0 {
		return workdirProcSample{}, false
	}
	entries, err := os.ReadDir(procRootDir)
	if err != nil {
		return workdirProcSample{}, false
	}
	self := os.Getpid()
	uid := uint32(os.Getuid()) // #nosec G115 -- Linux UIDs are non-negative 32-bit integers
	type scanned struct {
		pe     *procEntry
		pidDir string
		inWork bool
	}
	byPID := map[int]*scanned{}
	kids := map[int][]int{}
	var seeds []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == self {
			continue
		}
		pidDir := filepath.Join(procRootDir, e.Name())
		if !procOwnedBy(pidDir, uid) || procIsZombie(pidDir) {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(pidDir, "stat")) // #nosec G304 G703 -- /proc/<pid>/stat
		if err != nil {
			continue
		}
		pe := parseProcStat(string(stat))
		if pe == nil || pe.pid != pid {
			continue
		}
		inWork := procInWorkdir(pidDir, roots)
		byPID[pid] = &scanned{pe: pe, pidDir: pidDir, inWork: inWork}
		kids[pe.ppid] = append(kids[pe.ppid], pid)
		if inWork {
			seeds = append(seeds, pid)
		}
	}
	out := workdirProcSample{procs: map[procKey]uint64{}, io: map[procKey]uint64{}}
	seen := map[int]bool{}
	for len(seeds) > 0 && len(seen) < 500 {
		pid := seeds[0]
		seeds = seeds[1:]
		if seen[pid] {
			continue
		}
		sc := byPID[pid]
		if sc == nil {
			continue
		}
		seen[pid] = true
		k := sc.pe.key()
		out.procs[k] = sc.pe.cpu
		out.cpu += sc.pe.cpu
		if b, err := os.ReadFile(filepath.Join(sc.pidDir, "io")); err == nil { // #nosec G304 G703 -- /proc/<pid>/io
			n := parseProcIO(string(b))
			out.io[k] = n
			out.ioSum += n
		}
		if b, err := os.ReadFile(filepath.Join(sc.pidDir, "cmdline")); err == nil { // #nosec G304 G703 -- /proc/<pid>/cmdline
			args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
			if len(args) > 0 && args[0] != "" {
				sc.pe.args = args
				if wpWaiter(sc.pe) != "" {
					out.waiting = true
				}
			}
		}
		for _, child := range kids[pid] {
			if !seen[child] {
				seeds = append(seeds, child)
			}
		}
	}
	out.hasChild = len(out.procs) > 1
	return out, true
}

func reapMatchingProcs(match func(pid int, pidDir string) bool) {
	self := os.Getpid()
	uid := uint32(os.Getuid()) // #nosec G115 -- Linux UIDs are non-negative 32-bit integers
	for pass := range reapMaxPasses {
		var killed []int
		entries, err := os.ReadDir(procRootDir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid <= 1 || pid == self {
				continue
			}
			pidDir := filepath.Join(procRootDir, e.Name())
			if !procOwnedBy(pidDir, uid) || procIsZombie(pidDir) {
				continue
			}
			if !match(pid, pidDir) {
				continue
			}
			if err := killPIDFn(pid, syscall.SIGKILL); err == nil {
				killed = append(killed, pid)
			}
		}
		if len(killed) == 0 {
			return
		}
		if pass+1 < reapMaxPasses {
			time.Sleep(reapPassDelay)
		}
	}
}

func procOwnedBy(pidDir string, uid uint32) bool {
	fi, err := os.Stat(pidDir) // #nosec G703 -- /proc/<pid> directory
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uid
}

func procIsZombie(pidDir string) bool {
	b, err := os.ReadFile(filepath.Join(pidDir, "stat")) // #nosec G304 G703 -- /proc/<pid>/stat
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return false
	}
	state := b[i+2]
	return state == 'Z' || state == 'X' || state == 'x'
}

func procHasEnvTag(pidDir string, want []byte) bool {
	b, err := os.ReadFile(filepath.Join(pidDir, "environ")) // #nosec G304 G703 -- /proc/<pid>/environ
	if err != nil || len(b) == 0 {
		return false
	}
	for len(b) > 0 {
		var entry []byte
		if i := bytes.IndexByte(b, 0); i >= 0 {
			entry, b = b[:i], b[i+1:]
		} else {
			entry, b = b, nil
		}
		if bytes.Equal(entry, want) {
			return true
		}
	}
	return false
}

func procInWorkdir(pidDir string, roots []string) bool {
	cwd, err := os.Readlink(filepath.Join(pidDir, "cwd"))
	if err != nil || cwd == "" {
		return false
	}
	cwd = filepath.Clean(strings.TrimSuffix(cwd, " (deleted)"))
	for _, r := range roots {
		if cwd == r || strings.HasPrefix(cwd, r+"/") {
			return true
		}
	}
	return false
}
