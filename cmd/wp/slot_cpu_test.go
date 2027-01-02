package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSlotCPUQuota(t *testing.T) {
	var warn bytes.Buffer
	old := slotCPUWarn
	slotCPUWarn = &warn
	t.Cleanup(func() { slotCPUWarn = old })
	def := defaultSlotCPUQuota(runtime.NumCPU())
	for _, c := range []struct {
		env   string
		quota int
		on    bool
		warn  bool
	}{
		{"", def, true, false}, {"300", 300, true, false}, {"150%", 150, true, false},
		{"off", 0, false, false}, {"OFF", 0, false, false},
		{"lots", def, true, true}, {"-5", def, true, true}, {"0", def, true, true},
	} {
		warn.Reset()
		t.Setenv(slotCPUEnv, c.env)
		q, on := slotCPUQuota()
		if q != c.quota || on != c.on || (warn.Len() > 0) != c.warn {
			t.Errorf("%s=%q: quota %d on %v warn %q, want %d %v warn %v", slotCPUEnv, c.env, q, on, warn.String(), c.quota, c.on, c.warn)
		}
		// A run asks twice (to hold the slot, then to run): a bad value is said once.
		warn.Reset()
		if q, on := slotCPUQuota(); q != c.quota || on != c.on || warn.Len() > 0 {
			t.Errorf("%s=%q asked again: quota %d on %v warn %q", slotCPUEnv, c.env, q, on, warn.String())
		}
	}
}

func TestChooseCPUBound(t *testing.T) {
	p := func(goos string, cgroup, bus bool) slotCPUProbes {
		return slotCPUProbes{goos: goos, cgroup: func() bool { return cgroup }, userBus: func() bool { return bus }}
	}
	for _, c := range []struct {
		name string
		p    slotCPUProbes
		on   bool
		want string
	}{
		{"off beats everything", p("linux", true, true), false, slotBoundNone},
		{"cgroup quota beats the bus", p("linux", true, true), true, slotBoundCgroup},
		{"bus on linux", p("linux", false, true), true, slotBoundScope},
		{"no bus on linux", p("linux", false, false), true, slotBoundEnv},
		{"macOS has no scope", p("darwin", false, true), true, slotBoundEnv},
		{"macOS has no cgroup", p("darwin", true, false), true, slotBoundEnv},
		{"windows", p("windows", false, true), true, slotBoundEnv},
	} {
		if got := chooseCPUBound(c.p, c.on); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestInRunnerJob(t *testing.T) {
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotWaitsEnv, "")
	if inRunnerJob() {
		t.Error("plain shell is not a runner job")
	}
	t.Setenv(runnerJobEnv, "1")
	if !inRunnerJob() {
		t.Error("a Claude job is")
	}
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotWaitsEnv, "/tmp/waits")
	if !inRunnerJob() {
		t.Error("an agent job with a waits file is")
	}
}

func TestCgroupBounded(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(t.TempDir(), "cgroup")
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setProc := func(s string) {
		t.Helper()
		if err := os.WriteFile(proc, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if cgroupBounded(filepath.Join(root, "missing"), root) {
		t.Error("no /proc file: not bounded")
	}
	setProc("0::/a/b/c.scope\n")
	write("a/b/c.scope/cpu.max", "max 100000\n")
	write("a/cpu.max", "max 100000\n")
	if cgroupBounded(proc, root) {
		t.Error("only max everywhere: not bounded")
	}
	write("a/cpu.max", "600000 100000\n")
	if !cgroupBounded(proc, root) {
		t.Error("a quota on an ancestor bounds it")
	}
	write("a/cpu.max", "max 100000\n")
	write("a/b/c.scope/cpu.max", "200000 100000\n")
	if !cgroupBounded(proc, root) {
		t.Error("a quota on its own cgroup bounds it")
	}
	setProc("12:cpu:/legacy\n0::/a/b/c.scope\n")
	if !cgroupBounded(proc, root) {
		t.Error("v2 line among v1 lines")
	}
	setProc("12:cpu:/legacy\n")
	if cgroupBounded(proc, root) {
		t.Error("cgroup v1 only: unknown, not bounded")
	}
}

func TestScopeArgv(t *testing.T) {
	got := scopeArgv("/usr/bin/systemd-run", "waypoint-slot-1-1.scope", 200, []string{"go", "test", "./x"})
	want := []string{"/usr/bin/systemd-run", "--user", "--scope", "--quiet", "--collect", "--slice=waypoint-tests.slice",
		"--unit=waypoint-slot-1-1.scope", "-p", "CPUQuota=200%", "-p", "CPUWeight=20", "--", "/bin/sh", "-c", slotScopeMarker, "sh", "go", "test", "./x"}
	if !slices.Equal(got, want) {
		t.Errorf("argv\n got %q\nwant %q", got, want)
	}
	if got := scopeArgv("s", "", 350, []string{"x"}); !slices.Contains(got, "CPUQuota=350%") || !slices.Contains(got, "CPUWeight=20") || slices.Contains(got, "--unit=") {
		t.Errorf("quota/weight not used: %q", got)
	}
}

func TestGoBoundEnv(t *testing.T) {
	has := func(env []string, kv string) bool { return slices.Contains(env, kv) }
	base := []string{"PATH=/bin", "HOME=/h"}
	got := goBoundEnv(base, 200, nil)
	if !has(got, "GOMAXPROCS=2") || !has(got, "GOFLAGS=-p=2") || !has(got, "PATH=/bin") {
		t.Errorf("plain: %q", got)
	}
	if got := goBoundEnv(base, 50, nil); !has(got, "GOMAXPROCS=1") || !has(got, "GOFLAGS=-p=1") {
		t.Errorf("under one core still gets one: %q", got)
	}
	got = goBoundEnv(append(slices.Clone(base), "GOMAXPROCS=6", "GOFLAGS=-p=5"), 200, nil)
	if !has(got, "GOMAXPROCS=6") || !has(got, "GOFLAGS=-p=5") || has(got, "GOMAXPROCS=2") || has(got, "GOFLAGS=-p=2") {
		t.Errorf("the caller's settings were overridden: %q", got)
	}
	got = goBoundEnv(append(slices.Clone(base), "GOFLAGS=-mod=mod -p 7"), 200, nil)
	if !has(got, "GOFLAGS=-mod=mod -p 7") {
		t.Errorf("a -p with a separate value is the caller's: %q", got)
	}
	got = goBoundEnv(append(slices.Clone(base), "GOFLAGS=-mod=mod -race"), 300, nil)
	if !has(got, "GOFLAGS=-mod=mod -race -p=3") {
		t.Errorf("-p is added after the caller's other flags: %q", got)
	}
	n := 0
	for _, e := range got {
		if strings.HasPrefix(e, "GOFLAGS=") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("GOFLAGS appears %d times: %q", n, got)
	}
}

// fakeSystemdRun puts a systemd-run on PATH that logs its arguments to the
// returned file and then, when ok, becomes the command after "--" as the
// real one does for --scope; otherwise it fails as it does without a bus.
// The scope has a cpu.max quota.
func fakeSystemdRun(t *testing.T, ok bool) (log string) {
	t.Helper()
	if !ok {
		return fakeSystemdScope(t, false, "")
	}
	return fakeSystemdScope(t, true, "200000 100000")
}

// fakeSystemdScope is fakeSystemdRun for a scope whose cgroup has the cpu.max
// content cpuMax ("": no such file). The scope's wrapper is run as written,
// with the cgroup files it reads pointed at a fixture.
func fakeSystemdScope(t *testing.T, ok bool, cpuMax string) (log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	dir := t.TempDir()
	log = filepath.Join(dir, "args")
	root := filepath.Join(dir, "cg")
	if err := os.MkdirAll(filepath.Join(root, "scope"), 0o755); err != nil { // #nosec G301 -- a test fixture
		t.Fatal(err)
	}
	proc := filepath.Join(dir, "proc")
	if err := os.WriteFile(proc, []byte("0::/scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cpuMax != "" {
		if err := os.WriteFile(filepath.Join(root, "scope", "cpu.max"), []byte(cpuMax+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\necho \"$@\" > " + log + "\necho 'Failed to connect to bus' >&2\nexit 1\n"
	if ok {
		script = "#!/bin/sh\necho \"$@\" > " + log + "\nwhile [ \"$1\" != -- ]; do shift; done; shift\n" +
			"s=$(printf %s \"$3\" | sed -e 's#/sys/fs/cgroup#" + root + "#' -e 's#/proc/self/cgroup#" + proc + "#')\n" +
			"shift 3\nexec /bin/sh -c \"$s\" \"$@\"\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte(script), 0o755); err != nil { // #nosec G306 -- a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	oldStop := stopScopeUnitFn
	stopScopeUnitFn = func(context.Context, string, string, string) {}
	t.Cleanup(func() { stopScopeUnitFn = oldStop })
	return log
}

func probesAre(t *testing.T, cgroup, _ bool, bus bool) {
	t.Helper()
	stubSavedGoFlags(t, "")
	old := slotCPUProbeFn
	slotCPUProbeFn = func() slotCPUProbes {
		return slotCPUProbes{goos: "linux", cgroup: func() bool { return cgroup }, userBus: func() bool { return bus }}
	}
	t.Cleanup(func() { slotCPUProbeFn = old })
}

// stubSavedGoFlags stands in for what go env GOFLAGS prints, so no test reads the
// developer's go env file.
func stubSavedGoFlags(t *testing.T, flags string) {
	t.Helper()
	old := slotSavedGoFlagsFn
	slotSavedGoFlagsFn = func() string { return flags }
	t.Cleanup(func() { slotSavedGoFlagsFn = old })
}

func runBound(t *testing.T, ctx context.Context, dir string, env []string, argv ...string) (code int, kind, out string) {
	t.Helper()
	var buf bytes.Buffer
	code, kind, err := runSlotBound(ctx, dir, env, argv, nil, &buf, &buf)
	if err != nil {
		t.Fatal(err)
	}
	return code, kind, buf.String()
}

func TestRunSlotBoundScope(t *testing.T) {
	log := fakeSystemdRun(t, true)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "250")
	dir := t.TempDir()
	// The test may itself run under an env bound, which sets GOMAXPROCS.
	env := slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "GOMAXPROCS=") })
	env = append(env, "WAYPOINT_SLOTS_HELD=tests=x@1", "MY_VAR=kept")
	code, kind, out := runBound(t, context.Background(), dir, env, "sh", "-c", "echo $MY_VAR $WAYPOINT_SLOTS_HELD; pwd; echo $GOMAXPROCS; exit 3")
	if code != 3 || kind != slotBoundScope {
		t.Fatalf("code %d kind %q out %q", code, kind, out)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if want := "kept tests=x@1\n" + real + "\n\n"; out != want {
		t.Errorf("env, working folder and Go's settings in the scope:\n got %q\nwant %q", out, want)
	}
	b, _ := os.ReadFile(log)
	for _, w := range []string{"--user", "--scope", "--collect", "--slice=waypoint-tests.slice", "CPUQuota=250%"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("systemd-run was given %q, want %q", b, w)
		}
	}
}

func TestRunSlotBoundScopeFailureRunsTheCommandOnce(t *testing.T) {
	fakeSystemdRun(t, false)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")
	count := filepath.Join(t.TempDir(), "count")
	code, kind, out := runBound(t, context.Background(), "", os.Environ(), "sh", "-c", "echo ran >> "+count+"; echo $GOMAXPROCS $GOFLAGS")
	if code != 0 || kind != slotBoundEnv {
		t.Fatalf("code %d kind %q out %q", code, kind, out)
	}
	if b, _ := os.ReadFile(count); string(b) != "ran\n" {
		t.Errorf("the command ran %q, want once", b)
	}
	if !strings.Contains(out, "2 ") || !strings.Contains(out, "-p=2") {
		t.Errorf("fell back without the env bound: %q", out)
	}
}

func TestRunSlotBoundCommandFailureIsNotAScopeFailure(t *testing.T) {
	fakeSystemdRun(t, true)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")
	count := filepath.Join(t.TempDir(), "count")
	code, kind, _ := runBound(t, context.Background(), "", os.Environ(), "sh", "-c", "echo ran >> "+count+"; exit 1")
	if code != 1 || kind != slotBoundScope {
		t.Errorf("code %d kind %q", code, kind)
	}
	if b, _ := os.ReadFile(count); string(b) != "ran\n" {
		t.Errorf("a command that exits 1 ran %q, want once and no fallback", b)
	}
}

func TestRunSlotBoundMissingCommandIsReportedAsBefore(t *testing.T) {
	fakeSystemdRun(t, true)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")
	var buf bytes.Buffer
	code, _, err := runSlotBound(context.Background(), "", os.Environ(), []string{"/nonexistent/wp-no-such-command"}, nil, &buf, &buf)
	if err == nil || code != 127 {
		t.Errorf("code %d err %v, want 127 and an error", code, err)
	}
}

func TestRunSlotBoundStopReachesTheCommandInTheScope(t *testing.T) {
	fakeSystemdRun(t, true)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	code, kind, _ := runBound(t, ctx, "", os.Environ(), "sleep", "30")
	if code != 128+15 || kind != slotBoundScope || time.Since(start) > 10*time.Second {
		t.Errorf("code %d kind %q after %v, want SIGTERM's 143 soon", code, kind, time.Since(start))
	}
}

// A scope with no quota bounds nothing, so the command gets the Go limits
// there; neither gets the variables that carried them.
func TestRunSlotBoundScopeWithoutQuotaGetsTheEnvBound(t *testing.T) {
	for _, c := range []struct{ name, cpuMax, kind, procs string }{
		{"quota", "150000 100000", slotBoundScope, ""},
		{"max", "max 100000", slotBoundEnv, "2"},
		{"unreadable", "", slotBoundEnv, "2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeSystemdScope(t, true, c.cpuMax)
			probesAre(t, false, false, true)
			t.Setenv(slotCPUEnv, "200")
			count := filepath.Join(t.TempDir(), "count")
			env := slices.DeleteFunc(os.Environ(), func(e string) bool {
				return strings.HasPrefix(e, "GOMAXPROCS=") || strings.HasPrefix(e, "GOFLAGS=")
			})
			code, kind, _ := runBound(t, context.Background(), "", env, "sh", "-c", `echo "ran ${GOMAXPROCS:-} ${GOFLAGS:-} $(env | grep -c '^WP_SLOT_NOQUOTA_')" >> `+count+`; exit 4`)
			if code != 4 || kind != c.kind {
				t.Errorf("code %d kind %q, want 4 and %q", code, kind, c.kind)
			}
			want := "ran   0\n"
			if c.procs != "" {
				want = "ran " + c.procs + " -p=" + c.procs + " 0\n"
			}
			if b, _ := os.ReadFile(count); string(b) != want {
				t.Errorf("the command ran %q, want once: %q", b, want)
			}
		})
	}
}

func TestRunSlotBoundCancelledBeforeTheScopeStartsRunsNothing(t *testing.T) {
	fakeSystemdRun(t, false)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count := filepath.Join(t.TempDir(), "count")
	code, _, _ := runBound(t, ctx, "", os.Environ(), "sh", "-c", "echo ran >> "+count)
	if code != 128+15 {
		t.Errorf("code %d, want 143", code)
	}
	if _, err := os.Stat(count); err == nil {
		t.Error("the command ran after the cancel")
	}
}

func TestRunSlotBoundKinds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GOMAXPROCS=") && !strings.HasPrefix(e, "GOFLAGS=") {
			env = append(env, e)
		}
	}
	for _, c := range []struct {
		name        string
		cgroup, bus bool
		quota, kind string
		seen        string
	}{
		{"cgroup adds nothing", true, true, "200", slotBoundCgroup, "[][]"},
		{"no bus holds Go", false, false, "200", slotBoundEnv, "[2][-p=2]"},
		{"off adds nothing", false, true, "off", slotBoundNone, "[][]"},
	} {
		probesAre(t, c.cgroup, false, c.bus)
		t.Setenv(slotCPUEnv, c.quota)
		_, kind, out := runBound(t, context.Background(), "", env, "sh", "-c", `echo "[$GOMAXPROCS][$GOFLAGS]"`)
		if kind != c.kind || strings.TrimSpace(out) != c.seen {
			t.Errorf("%s: kind %q saw %q, want %q %q", c.name, kind, strings.TrimSpace(out), c.kind, c.seen)
		}
	}
}

func TestSlotRecordsTheBound(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	sqRepo(t)
	sqArgs(t)
	probesAre(t, false, false, false)
	t.Setenv(slotCPUEnv, "200")
	c, _, _ := sqCLI()
	var out, errb bytes.Buffer
	if code, err := c.runInSlotThen("tests", 2, []string{"sh", "-c", "sleep 0.5"}, &out, &errb, nil, nil); err != nil || code != 0 {
		t.Fatalf("code %d err %v", code, err)
	}
	dir, _ := slotDir()
	recs := readWaitRecs(dir)
	if len(recs) != 1 || recs[0].Bound != slotBoundEnv {
		t.Errorf("records %+v, want one with bound %q", recs, slotBoundEnv)
	}
}

func TestSlotLsShowsTheBoundOfARunningHoldAndUnboundRuns(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	sqRepo(t)
	sqArgs(t)
	probesAre(t, false, false, false)
	t.Setenv(slotCPUEnv, "200")
	c, _, _ := sqCLI()
	started := make(chan struct{})
	stopDir := t.TempDir()
	stop := filepath.Join(stopDir, "stop")
	done := make(chan struct{})
	go func() {
		defer close(done)
		var out, errb bytes.Buffer
		_, _ = c.runInSlotThen("tests", 2, []string{"sh", "-c", "while [ -d " + stopDir + " ] && [ ! -e " + stop + " ]; do sleep 0.05; done"}, &out, &errb, func() { close(started) }, nil)
	}()
	t.Cleanup(func() {
		_ = os.WriteFile(stop, nil, 0o600)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("slot child did not stop during cleanup")
		}
	})
	<-started
	ctxLs, ls, _ := sqCLI()
	var got string
	for i := 0; i < 50 && !strings.Contains(got, "[cpu bound: "); i++ {
		ls.Reset()
		if err := cmdSlotLs(ctxLs, nil); err != nil {
			t.Fatal(err)
		}
		got = ls.String()
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(got, "[cpu bound: env]") {
		t.Errorf("a running hold shows its bound:\n%s", got)
	}
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-done

	dir, _ := slotDir()
	now := time.Now().Unix()
	appendWaitRec(dir, waitRec{Name: "tests", Repo: "/r/.git", Cmd: "a", Class: slotClassShort, At: now, Bound: slotBoundNone})
	appendWaitRec(dir, waitRec{Name: "tests", Repo: "/r/.git", Cmd: "b", Class: slotClassShort, At: now, Bound: slotBoundScope})
	appendWaitRec(dir, waitRec{Name: "tests", Repo: "/r/.git", Cmd: "c", Class: slotClassShort, At: now, GaveUp: true})
	ls.Reset()
	if err := cmdSlotLs(ctxLs, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ls.String(), "runs with no CPU bound (WAYPOINT_SLOT_CPU=off): 1 of 3") {
		t.Errorf("summary:\n%s", ls.String())
	}
}

// An environment GOFLAGS overrides the go env file, so the bound starts from
// the saved flags when the environment has none.
func TestGoBoundEnvKeepsFlagsSavedWithGoEnvW(t *testing.T) {
	has := func(env []string, kv string) bool { return slices.Contains(env, kv) }
	base := []string{"PATH=/bin"}
	saved := func(s string) func() string { return func() string { return s } }
	if got := goBoundEnv(base, 200, saved("-tags=x")); !has(got, "GOFLAGS=-tags=x -p=2") {
		t.Errorf("saved flags dropped: %q", got)
	}
	// A saved -p is the user's: GOFLAGS is not set, so go reads the file as it would.
	if got := goBoundEnv(base, 200, saved("-tags=x -p=7")); slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, "GOFLAGS=") }) {
		t.Errorf("a saved -p is the user's: %q", got)
	}
	// The environment's GOFLAGS wins, as it does for go: the saved ones are not asked.
	asked := false
	got := goBoundEnv(append(slices.Clone(base), "GOFLAGS=-mod=mod"), 200, func() string { asked = true; return "-tags=x" })
	if asked || !has(got, "GOFLAGS=-mod=mod -p=2") {
		t.Errorf("asked %v: %q", asked, got)
	}
	// Nothing saved (or go not found): as before.
	if got := goBoundEnv(base, 200, saved("")); !has(got, "GOFLAGS=-p=2") {
		t.Errorf("nothing saved: %q", got)
	}
}

// The lock file wp slot ls reads shows the bound the command runs under from
// the moment it starts, not only after it returns: a scope that did not start
// ran under the env bound, and so did one with no quota, as its marker set the
// Go limits.
func TestSlotLsShowsTheBoundOfARunThatDiffersFromTheOneDecidedWhileItRuns(t *testing.T) {
	for _, c := range []struct {
		name string
		fake func(t *testing.T)
		want string
	}{
		{"scope did not start", func(t *testing.T) { fakeSystemdRun(t, false) }, "env"},
		{"scope without a quota", func(t *testing.T) { fakeSystemdScope(t, true, "max 100000") }, "env"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.fake(t)
			slotEnv(t)
			t.Setenv(slotHeldEnv, "")
			sqRepo(t)
			sqArgs(t)
			probesAre(t, false, false, true) // decided before the run: scope
			t.Setenv(slotCPUEnv, "200")
			cl, _, _ := sqCLI()
			dir := t.TempDir()
			running, stop := filepath.Join(dir, "running"), filepath.Join(dir, "stop")
			done := make(chan struct{})
			go func() {
				defer close(done)
				var out, errb bytes.Buffer
				_, _ = cl.runInSlotThen("tests", 2, []string{"sh", "-c", "touch " + running + "; while [ -d " + dir + " ] && [ ! -e " + stop + " ]; do sleep 0.05; done"}, &out, &errb, nil, nil)
			}()
			t.Cleanup(func() {
				_ = os.WriteFile(stop, nil, 0o600)
				select {
				case <-done:
				case <-time.After(15 * time.Second):
					t.Errorf("slot child did not stop during cleanup")
				}
			})
			for i := 0; i < 200; i++ {
				if _, err := os.Stat(running); err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			ctxLs, ls, _ := sqCLI()
			if err := cmdSlotLs(ctxLs, nil); err != nil {
				t.Fatal(err)
			}
			got := ls.String()
			if err := os.WriteFile(stop, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			<-done
			if !strings.Contains(got, "[cpu bound: "+c.want+"]") || strings.Contains(got, "[cpu bound: scope]") {
				t.Errorf("a running hold shows the bound it runs under (%s):\n%s", c.want, got)
			}
		})
	}
}

// A slot taken for commands its caller runs (wp testsum --base and --repeat)
// carries the bound they run under, in the lock file while they run and in
// the wait record (audit 1896.31).
func TestTakeSlotBoundRecordsTheBound(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	sqRepo(t)
	sqArgs(t)
	probesAre(t, false, false, false) // env
	t.Setenv(slotCPUEnv, "200")
	cl, _, _ := sqCLI()
	held, env, release, err := cl.takeSlotBound(t.Context(), "tests", 2, slotRunFor("wp testsum --base", []string{"true"}))
	if err != nil {
		t.Fatal(err)
	}
	ctxLs, ls, _ := sqCLI()
	if code, err := runSlotCmd(held, env, []string{"true"}, nil, io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("run: %d %v", code, err)
	}
	if err := cmdSlotLs(ctxLs, nil); err != nil {
		t.Fatal(err)
	}
	release()
	if !strings.Contains(ls.String(), "[cpu bound: env]") {
		t.Errorf("the hold shows no bound:\n%s", ls.String())
	}
	dir, _ := slotDir()
	recs := readWaitRecs(dir)
	if len(recs) == 0 || recs[len(recs)-1].Bound != slotBoundEnv {
		t.Errorf("wait record: %+v", recs)
	}
}

// WP-2040 item 1: runner agent jobs are not paced on CPU/load by the runner
// governor (WP-1915), so slot runs inside a runner job must use a systemd user
// scope (CPUQuota) when available, even after jobEnv stripped XDG_RUNTIME_DIR,
// without leaking XDG_RUNTIME_DIR into the child command.
func TestRunSlotBoundRunnerJobUsesScopeAndHidesInjectedXDG(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux user bus fallback")
	}
	log := fakeSystemdRun(t, true)
	stubSavedGoFlags(t, "")
	base, err := os.MkdirTemp("/tmp", "wp-bus-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	oldBase := runtimeDirBase
	runtimeDirBase = base
	t.Cleanup(func() { runtimeDirBase = oldBase })
	rtDir := filepath.Join(base, strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(rtDir, "bus"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	t.Setenv(runnerJobEnv, "1")
	t.Setenv(slotWaitsEnv, filepath.Join(t.TempDir(), "waits"))
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv(slotCPUEnv, "200")
	oldProbe := slotCPUProbeFn
	slotCPUProbeFn = func() slotCPUProbes {
		return slotCPUProbes{goos: "linux", cgroup: func() bool { return false }, userBus: userBusReachable}
	}
	t.Cleanup(func() { slotCPUProbeFn = oldProbe })

	env := slices.DeleteFunc(os.Environ(), func(e string) bool {
		return strings.HasPrefix(e, "XDG_RUNTIME_DIR=") || strings.HasPrefix(e, "GOMAXPROCS=") || strings.HasPrefix(e, "GOFLAGS=")
	})
	code, kind, out := runBound(t, context.Background(), "", env, "sh", "-c", `echo "xdg=${XDG_RUNTIME_DIR:-UNSET} marker=${WP_SLOT_UNSET_XDG_RUNTIME_DIR:-UNSET}"`)
	if code != 0 || kind != slotBoundScope {
		t.Fatalf("runner job bound: code %d kind %q out %q, want 0 and %q", code, kind, out, slotBoundScope)
	}
	if strings.TrimSpace(out) != "xdg=UNSET marker=UNSET" {
		t.Errorf("injected XDG_RUNTIME_DIR leaked into command: %q", out)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "CPUQuota=200%") {
		t.Errorf("systemd-run args lacked CPUQuota=200%%: %q", b)
	}

	// When the caller's env already has XDG_RUNTIME_DIR, the command keeps it.
	keptEnv := append(slices.Clone(env), "XDG_RUNTIME_DIR="+rtDir)
	_, kind, out = runBound(t, context.Background(), "", keptEnv, "sh", "-c", `echo "${XDG_RUNTIME_DIR:-UNSET}"`)
	if kind != slotBoundScope || strings.TrimSpace(out) != rtDir {
		t.Errorf("caller XDG_RUNTIME_DIR not preserved: kind %q out %q", kind, out)
	}
}

// WP-2040 item 2: runInScope resolves relative commands against dir and bare
// commands against env's PATH instead of falling back to slotBoundEnv.
func TestRunSlotBoundScopeResolvesRelativeAndCustomPathCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	fakeSystemdRun(t, true)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")

	work := t.TempDir()
	sub := filepath.Join(work, "scripts")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(sub, "run-tests.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ok-rel\n"), 0o755); err != nil { // #nosec G306 -- executable test fixture
		t.Fatal(err)
	}
	code, kind, out := runBound(t, context.Background(), work, os.Environ(), "./scripts/run-tests.sh")
	if code != 0 || kind != slotBoundScope || strings.TrimSpace(out) != "ok-rel" {
		t.Errorf("relative command in dir: code %d kind %q out %q, want 0 %q ok-rel", code, kind, out, slotBoundScope)
	}

	customBin := t.TempDir()
	tool := filepath.Join(customBin, "wp-custom-path-tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho ok-path\n"), 0o755); err != nil { // #nosec G306 -- executable test fixture
		t.Fatal(err)
	}
	env := slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "PATH=") })
	env = append(env, "PATH="+customBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, kind, out = runBound(t, context.Background(), "", env, "wp-custom-path-tool")
	if code != 0 || kind != slotBoundScope || strings.TrimSpace(out) != "ok-path" {
		t.Errorf("custom PATH command in scope: code %d kind %q out %q, want 0 %q ok-path", code, kind, out, slotBoundScope)
	}

	// Plain runs (e.g. WAYPOINT_SLOT_CPU=off or without a bus) must resolve
	// relative commands in dir and custom PATH tools the same way.
	t.Setenv(slotCPUEnv, "off")
	code, kind, out = runBound(t, context.Background(), work, os.Environ(), "./scripts/run-tests.sh")
	if code != 0 || kind != slotBoundNone || strings.TrimSpace(out) != "ok-rel" {
		t.Errorf("relative command in plain run: code %d kind %q out %q", code, kind, out)
	}
	code, kind, out = runBound(t, context.Background(), "", env, "wp-custom-path-tool")
	if code != 0 || kind != slotBoundNone || strings.TrimSpace(out) != "ok-path" {
		t.Errorf("custom PATH command in plain run: code %d kind %q out %q", code, kind, out)
	}

	// Relative PATH entries (like "." or "") are rejected, matching exec.LookPath.
	relPathEnv := append(slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "PATH=") }), "PATH=.:scripts")
	if _, err := lookPathIn("run-tests.sh", work, relPathEnv); err == nil {
		t.Errorf("lookPathIn accepted relative PATH entry")
	}
}

// WP-2040 item 3: cancelling a scoped slot command kills child processes in
// its process group and stops its named systemd scope unit.
func TestRunSlotBoundScopeCancelKillsChildrenAndStopsUnit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	log := fakeSystemdRun(t, true)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")

	var mu sync.Mutex
	var stoppedUnits []string
	var stoppedSigs []string
	oldStop := stopScopeUnitFn
	stopScopeUnitFn = func(_ context.Context, unit, _ string, sig string) {
		mu.Lock()
		stoppedUnits = append(stoppedUnits, unit)
		stoppedSigs = append(stoppedSigs, sig)
		mu.Unlock()
	}
	t.Cleanup(func() { stopScopeUnitFn = oldStop })

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var code int
	var kind string
	go func() {
		defer close(done)
		code, kind, _ = runBound(t, ctx, "", os.Environ(), "sh", "-c", "sleep 60 & echo $! > "+pidFile+"; wait")
	}()
	var childPID int
	deadline := time.After(5 * time.Second)
	for childPID == 0 {
		if b, err := os.ReadFile(pidFile); err == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if childPID == 0 {
			select {
			case <-deadline:
				t.Fatal("child pid file never written")
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("scoped run did not exit on cancel")
	}
	if kind != slotBoundScope || (code != 128+15 && code != 128+9) {
		t.Errorf("code %d kind %q", code, kind)
	}
	for i := 0; i < 20 && slotPidRunning(childPID); i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if slotPidRunning(childPID) {
		t.Errorf("child pid %d survived scoped slot cancellation", childPID)
	}
	b, _ := os.ReadFile(log)
	mu.Lock()
	defer mu.Unlock()
	if len(stoppedUnits) == 0 || !strings.Contains(string(b), "--unit="+stoppedUnits[0]) {
		t.Errorf("stopScopeUnitFn called with %v (sigs %v), systemd-run args: %q", stoppedUnits, stoppedSigs, b)
	}
}

// c8233: when the leader exits quickly on group SIGTERM, waitSlotCmd must let
// an in-flight scope TERM call complete (within slotKillGrace) instead of
// cancelling it immediately before sending KILL.
func TestRunSlotBoundScopeCancelDeliversTermBeforeKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	fakeSystemdRun(t, true)
	probesAre(t, false, false, true)
	t.Setenv(slotCPUEnv, "200")

	var mu sync.Mutex
	var events []string
	var termErr error
	oldStop := stopScopeUnitFn
	stopScopeUnitFn = func(stopCtx context.Context, _, _ string, sig string) {
		if sig == "TERM" {
			select {
			case <-time.After(80 * time.Millisecond):
			case <-stopCtx.Done():
			}
			mu.Lock()
			termErr = stopCtx.Err()
			events = append(events, "TERM-done")
			mu.Unlock()
			return
		}
		mu.Lock()
		events = append(events, sig)
		mu.Unlock()
	}
	t.Cleanup(func() { stopScopeUnitFn = oldStop })

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	code, kind, _ := runBound(t, ctx, "", os.Environ(), "sleep", "30")
	if kind != slotBoundScope || code != 128+15 {
		t.Fatalf("code %d kind %q, want 143 %q", code, kind, slotBoundScope)
	}
	mu.Lock()
	defer mu.Unlock()
	if termErr != nil {
		t.Errorf("in-flight TERM scope stop was cancelled early: %v", termErr)
	}
	if len(events) < 2 || events[0] != "TERM-done" || events[1] != "KILL" {
		t.Errorf("scope stop order = %v, want [TERM-done KILL]", events)
	}
}

// WP-2414: default per-slot CPU quota leaves at least 25% host CPU headroom
// across all core counts (including single-core hosts) when paired with
// defaultSlotsFor, and slotCPUQuota wires that default into scopeArgv.
func TestSlotCPUDefaultLeavesHostHeadroom(t *testing.T) {
	if slotCPUDefault != 150 {
		t.Fatalf("slotCPUDefault = %d, want 150", slotCPUDefault)
	}
	if got := defaultSlotCPUQuota(0); got != slotCPUDefault {
		t.Errorf("defaultSlotCPUQuota(0) = %d, want %d", got, slotCPUDefault)
	}
	if got := defaultSlotCPUQuota(1); got != 75 {
		t.Errorf("defaultSlotCPUQuota(1) = %d, want 75", got)
	}
	for cores, want := range map[int]int{2: 150, 4: 150, 8: 150, 16: 150} {
		if got := defaultSlotCPUQuota(cores); got != want {
			t.Errorf("defaultSlotCPUQuota(%d) = %d, want %d", cores, got, want)
		}
	}
	for cores := 1; cores <= 32; cores++ {
		slots := defaultSlotsFor(cores)
		quota := defaultSlotCPUQuota(cores)
		if got, maxAllowed := slots*quota, cores*slotHostCPUShare; got > maxAllowed {
			t.Errorf("%d cores: %d slots * %d%% = %d%% > %d%% (75%% cap)", cores, slots, quota, got, maxAllowed)
		}
	}
	t.Setenv(slotCPUEnv, "")
	q, on := slotCPUQuota()
	wantQ := defaultSlotCPUQuota(runtime.NumCPU())
	if !on || q != wantQ {
		t.Fatalf("slotCPUQuota() with unset %s = (%d, %v), want (%d, true)", slotCPUEnv, q, on, wantQ)
	}
	argv := scopeArgv("/usr/bin/systemd-run", "", q, []string{"go", "test", "./..."})
	wantFlag := "CPUQuota=" + strconv.Itoa(wantQ) + "%"
	if !slices.Contains(argv, wantFlag) {
		t.Errorf("scopeArgv missing %q: %q", wantFlag, argv)
	}
}

// WP-2414: on the env fallback the default quota (150%) holds Go to one core,
// as max(1, quota/100) says; that is the trade for the 25% host headroom.
func TestGoBoundEnvDefaultQuotaIsOneCore(t *testing.T) {
	env := goBoundEnv([]string{"PATH=/bin"}, defaultSlotCPUQuota(8), func() string { return "" })
	for _, want := range []string{"GOMAXPROCS=1", "GOFLAGS=-p=1"} {
		if !slices.Contains(env, want) {
			t.Errorf("goBoundEnv with the default quota = %q, missing %q", env, want)
		}
	}
}
