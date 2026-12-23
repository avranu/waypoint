package main

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func slotEnv(t *testing.T) {
	t.Helper()
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", "https://waypoint.example.com")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())
	t.Setenv(slotSendEnv, "off")
}

func TestSlotSerializesWithOneSlot(t *testing.T) {
	slotEnv(t)
	ctx := context.Background()
	first, err := acquireSlot(ctx, "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := slotWaitNotice
	slotWaitNotice = 50 * time.Millisecond
	t.Cleanup(func() { slotWaitNotice = old })

	var notices atomic.Int32
	got := make(chan *slotHold, 1)
	go func() {
		h, err := acquireSlot(ctx, "tests", 1, func() { notices.Add(1) })
		if err != nil {
			t.Error(err)
		}
		got <- h
	}()
	select {
	case <-got:
		t.Fatal("second holder got the only slot while the first held it")
	case <-time.After(300 * time.Millisecond):
	}
	if n := notices.Load(); n != 1 {
		t.Errorf("waiting notice printed %d times, want once", n)
	}
	first.release()
	select {
	case h := <-got:
		h.release()
	case <-time.After(5 * time.Second):
		t.Fatal("second holder never got the slot after release")
	}
	a, _ := acquireSlot(ctx, "pair", 2, nil)
	b, err := acquireSlot(ctx, "pair", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.release()
	b.release()
}

func TestSlotRunPassesExitCodeAndFreesSlot(t *testing.T) {
	slotEnv(t)
	for _, tc := range []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"slot", "run", "t", "-n", "1", "--", "sh", "-c", "echo hi"}, 0, "hi"},
		{[]string{"slot", "run", "t", "-n", "1", "--", "sh", "-c", "exit 7"}, 7, ""},
		{[]string{"slot", "run", "t", "-n", "1", "--", "sh", "-c", "kill -9 $$"}, 137, ""},
	} {
		var out, errb bytes.Buffer
		if code := run(tc.args, &out, &errb); code != tc.code || !strings.Contains(out.String(), tc.out) {
			t.Errorf("%v: code %d out %q err %q", tc.args, code, out.String(), errb.String())
		}
	}
	h, err := acquireSlot(context.Background(), "t", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"slot", "ls"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "t.0") {
		t.Errorf("slot ls: %d %q %q", code, out.String(), errb.String())
	}
	if hs := slotHolders(os.Getenv("WAYPOINT_SLOT_DIR"), "t"); len(hs) != 1 || hs[0].Pid != os.Getpid() {
		t.Errorf("slotHolders while held: %+v, want pid %d", hs, os.Getpid())
	}
	h.release()
	if hs := slotHolders(os.Getenv("WAYPOINT_SLOT_DIR"), "t"); len(hs) != 0 {
		t.Errorf("slotHolders after release: %+v, want none", hs)
	}
	out.Reset()
	if code := run([]string{"slot", "ls"}, &out, &errb); code != 0 {
		t.Errorf("slot ls after release: %d %q", code, out.String())
	}
	if run([]string{"slot", "run", "t", "sh"}, &out, &errb) == 0 {
		t.Error("slot run without -- should fail")
	}
}

// A run inside a run of the same NAME uses the slot it is in: with one slot,
// waiting for a second would never end.
func TestSlotNestedRunReusesTheSlot(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_TEST_MAIN", "1")
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"slot", "run", "tests", "-n", "1", "--", bin, "slot", "run", "tests", "-n", "1", "--", "sh", "-c", "echo inner $WAYPOINT_SLOTS_HELD"}, &out, &errb)
	}()
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(out.String(), "inner tests") {
			t.Fatalf("nested run: %d %q %q", code, out.String(), errb.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nested run waited on its own slot")
	}
	dir, _ := slotDir()
	if _, err := os.Stat(filepath.Join(dir, "runs.jsonl")); !os.IsNotExist(err) {
		t.Errorf("runs.jsonl must not be created (consolidated into waits.jsonl): %v", err)
	}
	recs := readWaitRecs(dir)
	if len(recs) != 1 || recs[0].Name != "tests" || !strings.HasPrefix(recs[0].Cmd, bin+" slot run") {
		t.Errorf("waits.jsonl after a nested run: %+v", recs)
	}
	t.Setenv(slotHeldEnv, "other="+url.PathEscape(dir)+"@"+strconv.Itoa(os.Getpid()))
	if !slotHeld("other") || slotHeld("tests") {
		t.Fatal("slotHeld misreads the list")
	}
	t.Setenv(slotHeldEnv, "other="+url.PathEscape(dir)+"@2147483646")
	if slotHeld("other") {
		t.Fatal("a marker with a dead holder counted")
	}
	t.Setenv(slotHeldEnv, "other="+url.PathEscape(dir)+"@"+strconv.Itoa(os.Getpid()))
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())
	if slotHeld("other") {
		t.Fatal("a slot held in another directory counted")
	}
}

func TestSlotFieldStaysOneField(t *testing.T) {
	got := slotField("go test\t-run\nX\r" + strings.Repeat("a", 300))
	if strings.ContainsAny(got, "\t\n\r") || len(got) > 210 || !strings.HasPrefix(got, "go test -run X ") {
		t.Fatalf("slotField = %q", got)
	}
}

// WP-2040 item 3: cancelling a plain slot command terminates its entire
// process group (including grandchildren), escalating to SIGKILL after
// slotKillGrace when SIGTERM is ignored.
func TestRunSlotPlainCancelKillsChildProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	for _, tc := range []struct {
		name   string
		script string
		grace  time.Duration
	}{
		{"sigterm reaches child", "sleep 60 & echo $! > %s; wait", 3 * time.Second},
		{"sigterm ignored escalates to sigkill", "trap '' TERM; sleep 60 & echo $! > %s; wait", 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldGrace := slotKillGrace
			slotKillGrace = tc.grace
			t.Cleanup(func() { slotKillGrace = oldGrace })

			pidFile := filepath.Join(t.TempDir(), "child.pid")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan int, 1)
			var out bytes.Buffer
			go func() {
				code, _ := runSlotPlain(ctx, "", os.Environ(), []string{"sh", "-c", strings.Replace(tc.script, "%s", pidFile, 1)}, nil, &out, &out)
				done <- code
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
			case code := <-done:
				if code != 128+15 && code != 128+9 {
					t.Errorf("code %d, want 143 or 137", code)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("runSlotPlain hung after cancel")
			}
			for i := 0; i < 20 && slotPidRunning(childPID); i++ {
				time.Sleep(25 * time.Millisecond)
			}
			if slotPidRunning(childPID) {
				t.Errorf("child pid %d survived slot cancellation", childPID)
			}
		})
	}
	// slotKillGrace must be strictly shorter than runner_proc_unix.go's 3s
	// killOnCancel delay so wp escalates before the runner SIGKILLs wp.
	if slotKillGrace >= 3*time.Second {
		t.Errorf("slotKillGrace = %v, must be < 3s (runner killOnCancel delay)", slotKillGrace)
	}
}

// slotPidRunning reports whether pid is alive and not a zombie/dead process
// (in containers without a reaping PID 1, kill(pid, 0) still succeeds on a
// zombie child; c8234).
func slotPidRunning(pid int) bool {
	if !slotPidAlive(pid) {
		return false
	}
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat") // #nosec G304 -- test pid check
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) {
				return false
			}
			return slotPidAlive(pid)
		}
		s := string(b)
		if i := strings.LastIndexByte(s, ')'); i >= 0 {
			if f := strings.Fields(s[i+1:]); len(f) > 0 && (f[0] == "Z" || f[0] == "X") {
				return false
			}
		}
	}
	return true
}

// WP-2040 review finding 1: a command whose stdin is /dev/null is NOT treated
// as a controlling terminal (still isolated in a process group), whereas a
// real TTY is detected so interactive commands aren't stopped by SIGTTIN.
func TestIsTerminalReaderDistinguishesDevNullAndPipes(t *testing.T) {
	if isTerminalReader(nil) {
		t.Error("nil is not a terminal")
	}
	if isTerminalReader(strings.NewReader("hi")) {
		t.Error("strings.Reader is not a terminal")
	}
	if devNull, err := os.Open(os.DevNull); err == nil {
		defer func() { _ = devNull.Close() }()
		if isTerminalReader(devNull) {
			t.Error("/dev/null is not a controlling terminal")
		}
	}
	r, w, err := os.Pipe()
	if err == nil {
		defer func() { _ = r.Close(); _ = w.Close() }()
		if isTerminalReader(r) {
			t.Error("pipe is not a controlling terminal")
		}
	}
}

// WP-2414 (audit 4592.17): a legacy 7-field holder line (no 8th repo field)
// still parses cleanly in slotHolders (Repo == "", Cmd and Session intact) and
// displays its CPU bound in wp slot ls.
func TestSlotLegacy7FieldHolderLine(t *testing.T) {
	slotEnv(t)
	dir, err := slotDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "tests.0.lock")
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if ok, err := slotTryLock(f); !ok || err != nil {
		t.Fatalf("lock %s: ok=%v err=%v", p, ok, err)
	}
	since := time.Now().Add(-30 * time.Second).Unix()
	line := strconv.Itoa(os.Getpid()) + "\t" + strconv.FormatInt(since, 10) + "\t/work/repo\tslot run tests -- go test ./x\tsess-legacy\tgo test ./x\tscope\n"
	if _, err := f.WriteAt([]byte(line), 0); err != nil {
		t.Fatal(err)
	}

	holders := slotHolders(dir, "tests")
	if len(holders) != 1 {
		t.Fatalf("slotHolders = %+v, want 1 holder", holders)
	}
	h := holders[0]
	if h.Slot != 0 || h.Pid != os.Getpid() || h.WD != "/work/repo" || h.Cmd != "go test ./x" || h.Session != "sess-legacy" || h.Repo != "" {
		t.Errorf("legacy 7-field holder = %+v, want Cmd=%q Session=%q Repo=%q", h, "go test ./x", "sess-legacy", "")
	}

	c, out, _ := sqCLI()
	if err := cmdSlotLs(c, nil); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "tests.0") || !strings.Contains(got, "scope") {
		t.Errorf("cmdSlotLs output missing legacy holder or bound:\n%s", got)
	}
}

// WP-2548: queued slot waiters back off their lock polling from slotPoll up to
// slotPollMax instead of spinning at a fixed 100ms cadence, while keeping short
// waits responsive, refreshing waiter files well under slotWaiterStale, and
// honouring immediate cancellation.
func TestSlotPollBackoffReducesWaiterPolling(t *testing.T) {
	if ceil := slotPollCeiling(); ceil <= slotPoll {
		t.Fatalf("slotPollCeiling() (%v) must exceed slotPoll (%v)", ceil, slotPoll)
	}
	if ceil := slotPollCeiling(); ceil*4 > slotWaiterStale {
		t.Fatalf("slotPollCeiling() (%v) leaves too little headroom under slotWaiterStale (%v)", ceil, slotWaiterStale)
	}
	// Lowering slotPoll in tests without setting slotPollMax scales the ceiling
	// proportionally so short-poll tests stay fast.
	oldPoll, oldMax := slotPoll, slotPollMax
	slotPoll, slotPollMax = 10*time.Millisecond, 0
	if got := slotPollCeiling(); got != 200*time.Millisecond {
		slotPoll, slotPollMax = oldPoll, oldMax
		t.Fatalf("slotPollCeiling() with slotPoll=10ms = %v, want 200ms", got)
	}
	slotPoll, slotPollMax = oldPoll, oldMax

	t.Run("backs off waiter refreshes during sustained contention", func(t *testing.T) {
		slotEnv(t)
		oldPoll, oldMax, oldNotice := slotPoll, slotPollMax, slotWaitNotice
		slotPoll, slotPollMax, slotWaitNotice = 15*time.Millisecond, 240*time.Millisecond, time.Hour
		t.Cleanup(func() { slotPoll, slotPollMax, slotWaitNotice = oldPoll, oldMax, oldNotice })

		first, err := acquireSlot(context.Background(), "tests", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer first.release()

		dir, err := slotDir()
		if err != nil {
			t.Fatal(err)
		}
		waiterPath := slotWaiterPath(dir, "tests")

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := acquireSlot(ctx, "tests", 1, nil)
			done <- err
		}()

		// Observe distinct mtime refreshes of the waiter file over 600ms.
		// At a fixed 15ms poll this would refresh ~40 times; with exponential
		// backoff (15->30->60->120->240->240ms) it refreshes <= 8 times.
		seen := map[int64]bool{}
		deadline := time.Now().Add(600 * time.Millisecond)
		for time.Now().Before(deadline) {
			if st, err := os.Stat(waiterPath); err == nil {
				seen[st.ModTime().UnixNano()] = true
			}
			time.Sleep(4 * time.Millisecond)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("acquireSlot err = %v, want context.Canceled", err)
		}
		if len(seen) < 2 {
			t.Fatalf("waiter file refreshed only %d times, want >= 2 (liveness)", len(seen))
		}
		if len(seen) > 12 {
			t.Errorf("waiter file refreshed %d times in 600ms (slotPoll=15ms, max=240ms), want <= 12 (backoff not active)", len(seen))
		}
	})

	t.Run("short wait acquires quickly and cancel interrupts long backoff", func(t *testing.T) {
		slotEnv(t)
		oldPoll, oldMax, oldNotice := slotPoll, slotPollMax, slotWaitNotice
		slotPoll, slotPollMax, slotWaitNotice = 15*time.Millisecond, 5*time.Second, time.Hour
		t.Cleanup(func() { slotPoll, slotPollMax, slotWaitNotice = oldPoll, oldMax, oldNotice })

		// Short wait: release after 25ms, waiter should acquire promptly.
		first, err := acquireSlot(context.Background(), "tests", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan *slotHold, 1)
		go func() {
			h, err := acquireSlot(context.Background(), "tests", 1, nil)
			if err != nil {
				t.Error(err)
			}
			got <- h
		}()
		time.Sleep(25 * time.Millisecond)
		relAt := time.Now()
		first.release()
		select {
		case h := <-got:
			if h == nil {
				t.Fatal("nil hold")
			}
			h.release()
			if d := time.Since(relAt); d > 500*time.Millisecond {
				t.Errorf("short wait took %v after release, want < 500ms", d)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out on short wait")
		}

		// Cancellation during a 5s backed-off sleep must return immediately.
		slotPoll = 5 * time.Second
		hold, err := acquireSlot(context.Background(), "tests", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.release()
		dir, _ := slotDir()
		waiterPath := slotWaiterPath(dir, "tests")

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := acquireSlot(ctx, "tests", 1, nil)
			errCh <- err
		}()
		waitDeadline := time.After(2 * time.Second)
		for {
			if _, err := os.Stat(waiterPath); err == nil {
				break
			}
			select {
			case <-waitDeadline:
				t.Fatal("waiter file never appeared")
			case <-time.After(5 * time.Millisecond):
			}
		}
		cancelAt := time.Now()
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if d := time.Since(cancelAt); d > 500*time.Millisecond {
				t.Errorf("cancel took %v while backed off at 5s, want immediate", d)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cancel blocked on 5s poll sleep")
		}
	})
}
