package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func recs(name, cmd, repo string, mins ...float64) []slotRunRec {
	var out []slotRunRec
	for i, m := range mins {
		out = append(out, slotRunRec{Name: name, Cmd: cmd, Repo: repo, At: int64(1000 + i), Secs: m * 60})
	}
	return out
}

func min2(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }

func TestSlotMedianRunUsesRecentRunsOfThisCommandHere(t *testing.T) {
	h := append(recs("tests", "make check", "/r", 100, 100, 100), recs("tests", "make check", "/other", 1)...)
	h = append(h, recs("tests", "go vet", "/r", 2)...)
	h = append(h, recs("tests", "make check", "/r", 10, 10, 10, 10, 20, 40, 40, 40, 40, 40)...)
	if got, ok := slotMedianRun(h, "tests", "make check", "/r"); !ok || got != min2(30) {
		t.Errorf("median = %v %v, want 30m", got, ok)
	}
	if _, ok := slotMedianRun(h, "tests", "make check", "/nowhere"); ok {
		t.Error("an estimate for a repo with no runs")
	}
	if _, ok := slotMedianRun(nil, "tests", "make check", "/r"); ok {
		t.Error("an estimate with no history")
	}
}

func TestSlotWaitETA(t *testing.T) {
	h := recs("tests", "make check", "/r", 30, 30, 30)
	holders := []slotHolder{{Cmd: "make check", Elapsed: min2(10)}}
	if w, ok := slotWaitETA(h, "tests", holders, 0, min2(30)); !ok || w != min2(20) {
		t.Errorf("one holder, nobody ahead: %v %v", w, ok)
	}
	if w, ok := slotWaitETA(h, "tests", holders, 1, min2(30)); !ok || w != min2(50) {
		t.Errorf("one holder, one ahead: %v %v", w, ok)
	}
	two := []slotHolder{{Cmd: "make check", Elapsed: min2(25)}, {Cmd: "make check", Elapsed: min2(5)}}
	if w, ok := slotWaitETA(h, "tests", two, 0, min2(30)); !ok || w != min2(5) {
		t.Errorf("two holders: %v %v", w, ok)
	}
	late := []slotHolder{{Cmd: "make check", Elapsed: min2(45)}}
	if w, ok := slotWaitETA(h, "tests", late, 0, min2(30)); !ok || w != 0 {
		t.Errorf("a late holder: %v %v", w, ok)
	}
	if w, ok := slotWaitETA(h, "tests", holders, 2, min2(30)); !ok || w != min2(80) {
		t.Errorf("one holder, two ahead: %v %v", w, ok)
	}
	if _, ok := slotWaitETA(h, "tests", nil, 0, min2(30)); ok {
		t.Error("an estimate with no holders")
	}
	if _, ok := slotWaitETA(h, "tests", []slotHolder{{Cmd: "pytest", Elapsed: min2(1)}}, 0, min2(30)); ok {
		t.Error("an estimate from a holder nobody has timed")
	}
}

func TestSlotETAMessage(t *testing.T) {
	got := slotETAMessage("tests", true, min2(20), min2(30), true)
	noAdvice := slotETAMessage("tests", true, min2(20), min2(30), false)
	if !strings.Contains(got, "queued") || !strings.Contains(got, "60 minutes") || !strings.HasPrefix(got, noAdvice) || !strings.Contains(got, "end your turn") {
		t.Errorf("queued with advice:\n%s\nwithout:\n%s", got, noAdvice)
	}
	if !strings.Contains(noAdvice, "queued") || !strings.Contains(noAdvice, "60 minutes") || strings.Contains(noAdvice, "end your turn") {
		t.Errorf("no advice: %q", noAdvice)
	}
	if got := slotETAMessage("tests", false, 0, min2(10), true); !strings.Contains(got, "running") || !strings.Contains(got, "12 minutes") {
		t.Errorf("running: %s", got)
	}
	if got := slotETAMessage("build", false, 0, min2(10), true); !strings.Contains(got, "The command is running") || !strings.Contains(got, "when the command concludes") {
		t.Errorf("another slot's command: %s", got)
	}
	if got := slotETAMessage("tests", false, 0, min2(1), true); !strings.Contains(got, "1 minute") || strings.Contains(got, "1 minutes") {
		t.Errorf("singular: %s", got)
	}
	if got := slotETAMessage("tests", true, -1, min2(10), true); !strings.Contains(got, "queued") || !strings.Contains(got, "once it starts") || !strings.Contains(got, "12 minutes") {
		t.Errorf("unknown wait: %s", got)
	}
	if got := slotETAMessage("tests", true, min2(5), 0, true); got != "" {
		t.Errorf("no run history: %q", got)
	}
	if got := slotETAMessage("tests", false, 0, 5*time.Second, true); got != "" {
		t.Errorf("a few seconds: %q", got)
	}
}

// A run records how long it took; the next run of the same command says how
// long it expects; and a command with no history says nothing.
func TestSlotRunSaysItsETAFromTheRecordedRuns(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	args := []string{"slot", "run", "tests", "-n", "1", "--", "sh", "-c", "true"}

	var out, errb bytes.Buffer
	if code := run(args, &out, &errb); code != 0 || strings.Contains(errb.String(), "expected to complete") {
		t.Fatalf("first run: %d %q", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "runs.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("runs.jsonl must not be created: %v", err)
	}
	wrecs := readWaitRecs(dir)
	if len(wrecs) != 1 || wrecs[0].Name != "tests" || wrecs[0].Cmd != "sh -c true" || wrecs[0].Secs < 0 || wrecs[0].Secs > 30 || wrecs[0].Exit == nil || *wrecs[0].Exit != 0 {
		t.Fatalf("waits.jsonl record = %+v", wrecs)
	}

	var seeded strings.Builder
	for range 3 {
		rec := wrecs[0]
		rec.Secs = 600
		line, _ := json.Marshal(rec)
		seeded.Write(line)
		seeded.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, slotWaitsFile), []byte(seeded.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	if code := run(args, &out, &errb); code != 0 || !strings.Contains(errb.String(), "The test is running, and is expected to complete in 12 minutes.") {
		t.Fatalf("second run: %d %q", code, errb.String())
	}
	if strings.Contains(errb.String(), "end your turn") {
		t.Errorf("a foreground run's stderr gave the advice for a backgrounded one: %q", errb.String())
	}
	if code := run([]string{"slot", "run", "tests", "-n", "1", "--", "sh", "-c", "exit 3"}, &out, &errb); code != 3 {
		t.Fatal(code)
	}
	for _, r := range slotRuns(dir) {
		if strings.Contains(r.Cmd, "exit 3") {
			t.Errorf("a failed run entered ETA history: %+v", r)
		}
	}
}

// A run that has to wait says when it expects to finish, from the holder's
// time so far and its own usual time.
func TestSlotRunQueuedSaysItsETA(t *testing.T) {
	slotEnv(t)
	oldNotice, oldPoll := slotWaitNotice, slotPoll
	slotWaitNotice, slotPoll = 20*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { slotWaitNotice, slotPoll = oldNotice, oldPoll })
	dir, _ := slotDir()

	hold, err := acquireSlot(t.Context(), "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, "tests.0.lock")
	f, _ := os.OpenFile(lock, os.O_RDWR, 0o600)
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte("1\t"+strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)+"\t/r\tslot run tests -- sh -c true\n"), 0)
	_ = f.Close()
	repo := slotRepoKey()
	for i := range 3 {
		appendWaitRec(dir, waitRec{Name: "tests", Cmd: "sh -c true", Repo: repo, Class: slotClassLong, At: int64(1000 + i), Secs: 30 * 60})
	}

	var out bytes.Buffer
	eb := &lockedBuf{}
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"slot", "run", "tests", "-n", "1", "--", "sh", "-c", "true"}, &out, eb)
	}()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(eb.String(), "queued") {
		select {
		case <-deadline:
			t.Fatalf("no ETA while queued: %q", eb.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	hold.release()
	<-done
	if got := eb.String(); !strings.Contains(got, "The test is queued, and is expected to complete in 60 minutes.") || strings.Contains(got, "end your turn") {
		t.Errorf("stderr:\n%s", got)
	}
}

// lockedBuf is a buffer a goroutine writes while the test reads it.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestSlotQueuedAheadCountsLiveEarlierWaiters(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	_ = os.MkdirAll(dir, 0o700)
	now := time.Now().UnixNano()
	writeWaiter(t, dir, os.Getppid(), now-1e9)
	writeWaiter(t, dir, os.Getpid()+1, now+1e12)
	dead1, _ := json.Marshal(queueRec{Since: (now - 2e9) / 1e9, SinceNS: now - 2e9, Locked: true})
	dead2, _ := json.Marshal(queueRec{Since: (now - 3e9) / 1e9, SinceNS: now - 3e9, Locked: true})
	_ = os.WriteFile(filepath.Join(dir, "tests.4194999.queue"), dead1, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tests.1.queue"), dead2, 0o600)
	remove := slotAddWaiter(dir, "tests")
	defer remove()
	if got := slotQueuedAhead(dir, "tests"); got != 1 {
		t.Errorf("ahead = %d, want 1", got)
	}
	for _, pid := range []string{"1", "4194999"} {
		if _, err := os.Stat(filepath.Join(dir, "tests."+pid+".queue")); !os.IsNotExist(err) {
			t.Errorf("the left-over waiter file of %s is still there: %v", pid, err)
		}
	}
}

// stubPidSessions makes slotPidSession read from m (pid to session id).
func stubPidSessions(t *testing.T, m map[int]string) {
	t.Helper()
	old := slotPidSession
	slotPidSession = func(pid int) string { return m[pid] }
	t.Cleanup(func() { slotPidSession = old })
}

// writeWaiter is a waiter of pid that began at ts, waiting (it holds the
// file's lock) until the test ends.
func writeWaiter(t *testing.T, dir string, pid int, ts int64) {
	writeWaiterAs(t, dir, pid, ts, "")
}

// writeWaiterAs is writeWaiter recording the waiter's session.
func writeWaiterAs(t *testing.T, dir string, pid int, ts int64, session string) {
	t.Helper()
	p := filepath.Join(dir, "tests."+strconv.Itoa(pid)+".queue")
	b, err := json.Marshal(queueRec{Since: ts / 1e9, SinceNS: ts, Session: session, Locked: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0o600) // #nosec G304 -- the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := slotTryLock(f); !ok || err != nil {
		t.Fatalf("lock %s: %v %v", p, ok, err)
	}
	t.Cleanup(func() { _ = f.Close() })
}

func TestSlotQueuedAheadTieBreaksOnPid(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	_ = os.MkdirAll(dir, 0o700)
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Skip("no sleep:", err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	const ts = int64(5e18)
	writeWaiter(t, dir, os.Getpid(), ts)
	writeWaiter(t, dir, 1, ts)
	writeWaiter(t, dir, child.Process.Pid, ts)
	want := 1
	if child.Process.Pid < os.Getpid() {
		want = 2
	}
	if got := slotQueuedAhead(dir, "tests"); got != want {
		t.Errorf("ahead = %d, want %d (pids %d, %d)", got, want, os.Getpid(), child.Process.Pid)
	}
}

func TestSlotQueuedAheadForASession(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	_ = os.MkdirAll(dir, 0o700)
	now := time.Now().UnixNano()
	own, other := os.Getppid(), 1
	stubPidSessions(t, map[int]string{own: "s1", other: "s2", os.Getpid(): "s2"})
	writeWaiter(t, dir, own, now-60e9)
	if got := slotQueuedAheadOf(dir, "tests", "s1"); got != 0 {
		t.Errorf("own waiter counted: %d", got)
	}
	writeWaiter(t, dir, other, now-300e9)
	writeWaiter(t, dir, os.Getpid(), now-10e9)
	if got := slotQueuedAheadOf(dir, "tests", "s1"); got != 1 {
		t.Errorf("ahead = %d, want 1", got)
	}
	if got := slotQueuedAheadOf(dir, "tests", "s9"); got != 3 {
		t.Errorf("a session with no waiter: ahead = %d, want 3", got)
	}
}

// A run that fails to get a slot at once is a waiter from then on, not only
// once it says it is waiting.
func TestSlotWaiterIsRegisteredWhenTheWaitBegins(t *testing.T) {
	slotEnv(t)
	oldNotice, oldPoll := slotWaitNotice, slotPoll
	slotWaitNotice, slotPoll = time.Hour, 10*time.Millisecond
	t.Cleanup(func() { slotWaitNotice, slotPoll = oldNotice, oldPoll })
	dir, _ := slotDir()
	first, err := acquireSlot(t.Context(), "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *slotHold, 1)
	go func() {
		h, _ := acquireSlot(t.Context(), "tests", 1, nil)
		got <- h
	}()
	stubPidSessions(t, map[int]string{os.Getpid(): "waiter"})
	deadline := time.After(5 * time.Second)
	for slotQueuedAheadOf(dir, "tests", "newcomer") != 1 {
		select {
		case <-deadline:
			t.Fatal("the waiter is not visible before slotWaitNotice")
		case <-time.After(10 * time.Millisecond):
		}
	}
	first.release()
	h := <-got
	h.release()
	if files, _ := filepath.Glob(filepath.Join(dir, "*.queue")); len(files) != 0 {
		t.Errorf("waiter files left: %v", files)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*.wait")); len(files) != 0 {
		t.Errorf("legacy .wait files created: %v", files)
	}
}

// A waiter and a holder record the session they run in, so the wait hook
// knows its own where a process's session can't be read (darwin, audit
// #1382.1).
func TestSlotWaiterAndHolderRecordTheirSession(t *testing.T) {
	slotEnv(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-x")
	stubPidSessions(t, map[int]string{})
	dir, _ := slotDir()
	h, err := acquireSlot(t.Context(), "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.release()
	if hs := slotHolders(dir, "tests"); len(hs) != 1 || hs[0].Session != "sess-x" {
		t.Errorf("holders = %+v", hs)
	}
	remove := slotAddWaiter(dir, "tests")
	defer remove()
	b, _ := os.ReadFile(slotWaiterPath(dir, "tests"))
	var q queueRec
	if err := json.Unmarshal(b, &q); err != nil || q.Session != "sess-x" {
		t.Errorf("waiter file = %q (%v)", b, err)
	}
	stubPidSessions(t, map[int]string{})
	if got := slotQueuedAheadOf(dir, "tests", "sess-x"); got != 0 {
		t.Errorf("own waiter ahead: %d", got)
	}
	if got := slotQueuedAheadOf(dir, "tests", "sess-y"); got != 1 {
		t.Errorf("another session's waiter: ahead = %d, want 1", got)
	}
}

// A waiter whose wait is cancelled leaves no waiter file (audit #1372.25).
func TestSlotWaiterCancelledLeavesNoFile(t *testing.T) {
	slotEnv(t)
	oldPoll := slotPoll
	slotPoll = 10 * time.Millisecond
	t.Cleanup(func() { slotPoll = oldPoll })
	dir, _ := slotDir()
	first, err := acquireSlot(t.Context(), "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := acquireSlot(ctx, "tests", 1, nil)
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	for files, _ := filepath.Glob(filepath.Join(dir, "*.queue")); len(files) == 0; files, _ = filepath.Glob(filepath.Join(dir, "*.queue")) {
		select {
		case <-deadline:
			t.Fatal("no waiter file")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*.queue")); len(files) != 0 {
		t.Errorf("waiter files left: %v", files)
	}
}

// Without the record's lock a wait record is still appended, but waits.jsonl
// isn't trimmed: a trim then could drop a line another process appends
// (audit #1372.10).
func TestSlotRecordRunWithoutTheLockDoesntTrim(t *testing.T) {
	dir := t.TempDir()
	old := fileLock
	fileLock = func(*os.File) (func(), error) { return nil, errors.New("no lock") }
	t.Cleanup(func() { fileLock = old })
	pad := strings.Repeat("x", 300)
	var sb strings.Builder
	for i := range slotWaitsKeep + 50 {
		b, _ := json.Marshal(waitRec{Name: "tests", Cmd: pad, At: int64(i), Secs: 1})
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, slotWaitsFile), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	appendWaitRec(dir, waitRec{Name: "tests", Cmd: "new", At: 9999, Secs: 1})
	if got := len(slotRuns(dir)); got != slotWaitsKeep+51 {
		t.Errorf("runs = %d, want %d", got, slotWaitsKeep+51)
	}
}

func TestSlotRunsSkipsBadLines(t *testing.T) {
	dir := t.TempDir()
	good := `{"name":"tests","cmd":"a","repo":"/r","at":1,"secs":3}`
	body := good + "\nnot json\n" + `{"name":"tests","cmd":"b","repo":"/r","at":2,"secs":-4}` + "\n" + `{"name":"tests","cmd":"c","repo":"/r","at":3,"secs":5,"exit":2}` + "\n" + `{"name":"tests","cmd":"d","repo":"/r","at":4,"secs":0,"gave_up":true}` + "\n" + good + "\n"
	if err := os.WriteFile(filepath.Join(dir, slotWaitsFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := slotRuns(dir); len(got) != 2 || got[0].Cmd != "a" || got[1].Cmd != "a" {
		t.Errorf("slotRuns = %+v", got)
	}
}

func TestSlotRecordRunTrimsByRename(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, slotWaitsFile)
	var sb strings.Builder
	for i := range 3500 {
		b, _ := json.Marshal(waitRec{Name: "tests", Cmd: "c" + strconv.Itoa(i) + strings.Repeat("x", 150), Repo: "/r", At: int64(i), Secs: 1})
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(p)
	appendWaitRec(dir, waitRec{Name: "tests", Cmd: "last", Repo: "/r", At: 9999, Secs: 1})
	got := slotRuns(dir)
	if len(got) != slotWaitsKeep || got[len(got)-1].Cmd != "last" {
		t.Fatalf("kept %d lines, last %+v", len(got), got[len(got)-1])
	}
	if after, _ := os.Stat(p); os.SameFile(before, after) {
		t.Error("the file was rewritten in place")
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(files) != 0 {
		t.Errorf("temp files left: %v", files)
	}
}

// A run is recorded under waits.jsonl's lock, so a trim (read, then rename)
// by one process can't drop a line another appends meanwhile (audit #1357.2):
// with the lock held elsewhere, the append waits for it.
func TestSlotRecordRunWaitsForTheRecordLock(t *testing.T) {
	dir := t.TempDir()
	lf, err := os.OpenFile(filepath.Join(dir, slotWaitsFile+".flock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lf.Close() }()
	unlock, err := fileLock(lf)
	if err != nil {
		t.Skip("no flock here:", err)
	}
	done := make(chan struct{})
	go func() {
		appendWaitRec(dir, waitRec{Name: "tests", Cmd: "c", Repo: "/r", At: 1, Secs: 1})
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("recorded a run while another process held the record's lock")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the run was never recorded after the lock was released")
	}
	if got := slotRuns(dir); len(got) != 1 {
		t.Fatalf("runs = %+v", got)
	}
}

func TestSlotRunKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		os   []string
		argv []string
		want string
	}{
		{"testsum", []string{"wp", "testsum", "--", "make", "check"}, nil, "make check"},
		{"a dashes word inside one argument", []string{"wp", "ship", "WP-1", "--check", "cargo test -- --nocapture"}, []string{"cargo", "test", "--", "--nocapture"}, "cargo test -- --nocapture"},
		{"ship check of go test", []string{"wp", "ship", "WP-1", "--check", "go test ./..."}, []string{"go", "test", "-json", "./..."}, "go test ./..."},
		{"testsum without dashes", []string{"wp", "testsum", "go", "test", "./..."}, []string{"go", "test", "-json", "./..."}, "go test ./..."},
		{"slot run", []string{"wp", "slot", "run", "tests", "-n", "1", "--", "sh", "-c", "true"}, []string{"sh", "-c", "true"}, "sh -c true"},
	} {
		if got := slotRunKey(tc.os, tc.argv); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got, _, _, _ := waitETACommand("wp testsum -- make check"); got != "tests" {
		t.Fatal(got)
	}
	_, cmd, _, _ := waitETACommand("wp testsum -- make check")
	if want := slotRunKey([]string{"wp", "testsum", "--", "make", "check"}, nil); cmd != want {
		t.Errorf("hook key %q, command key %q", cmd, want)
	}
}

// A holder records the run key it was taken for, so a wp started without
// "--" (or a go test -json) still finds its history.
func TestSlotHolderRecordsItsRunKey(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	ctx := context.WithValue(t.Context(), slotCtxKeyT{}, "go test ./...")
	h, err := acquireSlot(ctx, "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.release()
	if hs := slotHolders(dir, "tests"); len(hs) != 1 || hs[0].Cmd != "go test ./..." || hs[0].Slot != 0 {
		t.Errorf("holders = %+v", hs)
	}
}

// WP-2040 item 4: slotWaitETAFor respects short/long slot partitioning and
// per-waiter allowed slots.
func TestSlotWaitETAForRespectsShortLongPartitioning(t *testing.T) {
	h := append(recs("tests", "make check", "/r", 30, 30, 30), recs("tests", "go test -run X", "/r", 2, 2, 2)...)
	holders := []slotHolder{
		{Slot: 0, Cmd: "make check", Elapsed: min2(10)},
		{Slot: 1, Cmd: "make check", Elapsed: min2(5)},
		{Slot: 2, Cmd: "go test -run X", Elapsed: min2(1)},
		{Slot: 3, Cmd: "go test -run X", Elapsed: min2(1)},
	}
	// Long run can only take slots 0 or 1: ignores the 1m short runs in 2 and 3.
	if w, ok := slotWaitETAFor(h, "tests", 4, holders, nil, slotOrder(slotClassLong, 4), min2(30)); !ok || w != min2(20) {
		t.Errorf("long run behind all 4 holders: %v %v, want 20m true", w, ok)
	}
	// Short run behind an earlier long waiter still takes slot 2/3 in 1m.
	longWaiter := []slotWaiter{{pid: 1, q: queueRec{Cmd: "make check", Order: slotOrder(slotClassLong, 4)}}}
	if w, ok := slotWaitETAFor(h, "tests", 4, holders, longWaiter, slotOrder(slotClassShort, 4), min2(2)); !ok || w != min2(1) {
		t.Errorf("short run behind long waiter: %v %v, want 1m true", w, ok)
	}
	// Long run behind an earlier long waiter waits for slot 1 (25m), since
	// the earlier long waiter takes slot 0 (20m -> 50m).
	if w, ok := slotWaitETAFor(h, "tests", 4, holders, longWaiter, slotOrder(slotClassLong, 4), min2(30)); !ok || w != min2(25) {
		t.Errorf("long run behind long waiter: %v %v, want 25m true", w, ok)
	}
}

// WP-2040 review findings 3 & 6: long go test commands (>200 bytes), long
// narrowed commands, and commands containing "--" (like `wp testsum npm test
// -- --run`) match between waits.jsonl storage and ETA lookups; failed starts
// (command could not exec) do not enter ETA history.
func TestSlotHistoryKeysAndFailedStartFiltering(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	_ = os.MkdirAll(dir, 0o700)

	longPkg := "./pkg/" + strings.Repeat("a", 220)
	longArgv := []string{"go", "test", longPkg}
	stored := slotStoreKey(slotRunOf(longArgv).key)
	lookup := slotRunKey([]string{"wp", "testsum", "--", "go", "test", longPkg}, goTestJSON(longArgv))
	if slotHistoryKey(stored) != slotHistoryKey(lookup) {
		t.Errorf("long go test mismatch:\n stored=%q\n lookup=%q", slotHistoryKey(stored), slotHistoryKey(lookup))
	}

	storedNarrow := slotStoreKey(slotRunOf(longArgv).key + narrowedMark)
	lookupNarrow := lookup + narrowedMark
	if !strings.HasSuffix(storedNarrow, narrowedMark) || slotHistoryKey(storedNarrow) != slotHistoryKey(lookupNarrow) {
		t.Errorf("long narrowed mismatch:\n stored=%q\n lookup=%q", storedNarrow, lookupNarrow)
	}

	npmArgv := []string{"npm", "test", "--", "--run"}
	npmStored := slotStoreKey(slotRunOf(npmArgv).key)
	npmLookup := slotRunKey([]string{"wp", "testsum", "npm", "test", "--", "--run"}, npmArgv)
	if npmLookup != "npm test -- --run" || slotHistoryKey(npmStored) != slotHistoryKey(npmLookup) {
		t.Errorf("command with -- mismatch: stored=%q lookup=%q", npmStored, npmLookup)
	}

	// Failed starts (do returns an error) must not pollute ETA history.
	c, _, _ := sqCLI()
	var out, errb bytes.Buffer
	if _, err := c.runInSlotThen("tests", 2, []string{"/nonexistent/wp-no-such-command"}, &out, &errb, nil, nil); err == nil {
		t.Fatal("missing command succeeded")
	}
	if runs := slotRuns(dir); len(runs) != 0 {
		t.Errorf("failed start entered ETA history: %+v", runs)
	}
}

// WP-2040 review finding 7: concurrent readers during slotWaiterFile.replace()
// must never unlink the newly renamed live waiter file.
func TestSlotLiveWaitersDoesNotUnlinkReplacedWaiter(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	_ = os.MkdirAll(dir, 0o700)

	q := queueRec{Since: time.Now().Unix(), SinceNS: time.Now().UnixNano(), Class: slotClassLong, BehindOwn: true}
	wf := slotOpenWaiter(dir, "tests", q)
	if wf == nil {
		t.Fatal("slotOpenWaiter failed")
	}
	defer wf.close()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = slotLiveWaiters(dir, "tests")
				}
			}
		}()
	}
	for i := range 200 {
		q.BehindOwn = i%2 == 0
		if !q.BehindOwn {
			q.Order = []int{0, 1}
		} else {
			q.Order = nil
		}
		wf.replace(q)
	}
	close(stop)
	wg.Wait()

	if _, err := os.Stat(slotWaiterPath(dir, "tests")); err != nil {
		t.Fatalf("live waiter file was deleted during concurrent reads: %v", err)
	}
	if ws := slotLiveWaiters(dir, "tests"); len(ws) != 1 || ws[0].pid != os.Getpid() {
		t.Errorf("live waiters after replace stress = %+v", ws)
	}
}

// c8235: upgrading from pre-WP-2040 preserves legacy runs.jsonl history
// read-only without duplicating runs already recorded in waits.jsonl.
func TestSlotRunsFallsBackToLegacyRunsJSONL(t *testing.T) {
	dir := t.TempDir()
	legacy := strings.Join([]string{
		`{"name":"tests","cmd":"old cmd","repo":"/r","at":100,"secs":600}`,
		`{"name":"tests","cmd":"shared cmd","repo":"/r","at":200,"secs":300}`,
		`{"name":"tests","cmd":"shared cmd","repo":"/r","at":250,"secs":300}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "runs.jsonl"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	// Before any waits.jsonl exists, all legacy runs are visible.
	got := slotRuns(dir)
	if len(got) != 3 || got[0].Cmd != "old cmd" {
		t.Fatalf("legacy-only slotRuns = %+v", got)
	}
	// Once waits.jsonl starts at At=200, only legacy runs strictly older than
	// 200 are prepended so overlapping runs are not double-counted.
	zero := 0
	appendWaitRec(dir, waitRec{Name: "tests", Cmd: "shared cmd", Repo: "/r", Class: slotClassLong, At: 200, Secs: 360, Exit: &zero})
	got = slotRuns(dir)
	if len(got) != 2 || got[0].Cmd != "old cmd" || got[0].At != 100 || got[1].Cmd != "shared cmd" || got[1].Secs != 360 {
		t.Errorf("merged slotRuns = %+v, want [old cmd@100, shared cmd@200(360s)]", got)
	}
}

func TestSlotOverrunAndSuggestedTimeout(t *testing.T) {
	dir := t.TempDir()
	zero := 0
	for _, secs := range []int64{310, 313, 472} {
		appendWaitRec(dir, waitRec{Name: "tests", Repo: "/r/jobhunt/.git", Cmd: "uv run pytest -q", Class: slotClassLong, At: secs, Secs: secs, Exit: &zero})
	}
	recs := slotRuns(dir)
	med, p95, n := slotRunStats(recs, "tests", "uv run pytest -q", "/r/jobhunt/.git")
	if n != 3 || med != 313*time.Second || p95 != 472*time.Second {
		t.Fatalf("stats = (%v, %v, %d), want (313s, 472s, 3)", med, p95, n)
	}
	if got := slotOverrunThreshold(med, p95); got != 939*time.Second {
		t.Errorf("overrun threshold = %v, want 939s", got)
	}
	// Exact command history: max(3*313s=939s, 2*472s=944s, 313+300=613s) = 944s -> 16m.
	if got := slotCommandTimeout(dir, "tests", "uv run pytest -q", "/r/jobhunt/.git"); got != 16*time.Minute {
		t.Errorf("exact timeout = %v, want 16m", got)
	}
	// Unknown command in the same repo falls back to the repo's slowest
	// non-narrowed run (472s -> 3*472s = 1416s -> 24m).
	if got := slotCommandTimeout(dir, "tests", "uv run pytest tests/test_new.py", "/r/jobhunt/.git"); got != 24*time.Minute {
		t.Errorf("repo fallback timeout = %v, want 24m", got)
	}
	// Repo with no history gets 0 (no invented timeout).
	if got := slotCommandTimeout(dir, "tests", "pytest", "/r/other/.git"); got != 0 {
		t.Errorf("no history timeout = %v, want 0", got)
	}
	if got := wrapWithTimeout("wp testsum -- pytest -q", 16*time.Minute); got != "timeout 16m wp testsum -- pytest -q" {
		t.Errorf("wrapWithTimeout = %q", got)
	}
	if got := wrapWithTimeout("timeout 10m wp testsum -- pytest -q", 16*time.Minute); got != "timeout 10m wp testsum -- pytest -q" {
		t.Errorf("double-wrapped timeout: %q", got)
	}
}

// Regression test for audit #3111.1: ten quick package runs or narrowed runs
// in a repo must not shrink the repo-level fallback timeout for an unseen
// command below what a real full suite run takes.
func TestSlotRepoFallbackIgnoresNarrowedAndShortBursts(t *testing.T) {
	dir := t.TempDir()
	zero := 0
	repo := "/r/big/.git"
	appendWaitRec(dir, waitRec{Name: "tests", Repo: repo, Cmd: "go test ./...", Class: slotClassLong, At: 1, Secs: 20 * 60, Exit: &zero})
	for i := range 10 {
		appendWaitRec(dir, waitRec{Name: "tests", Repo: repo, Cmd: "go test ./a/", Class: slotClassShort, At: int64(10 + i), Secs: 3, Exit: &zero})
	}
	appendWaitRec(dir, waitRec{Name: "tests", Repo: repo, Cmd: "go test ./c/" + narrowedMark, Class: slotClassShort, At: 30, Secs: 5, Exit: &zero})

	// Unseen command falls back to the 20m full suite run (3*20m = 60m), not 5m.
	if got := slotCommandTimeout(dir, "tests", "go test ./b/", repo); got != 60*time.Minute {
		t.Errorf("repo fallback after 10 quick runs = %v, want 60m", got)
	}

	// A repo whose only recorded runs are narrowed produces no fallback timeout.
	narrowOnly := "/r/narrow-only/.git"
	appendWaitRec(dir, waitRec{Name: "tests", Repo: narrowOnly, Cmd: "go test ./c/" + narrowedMark, Class: slotClassShort, At: 40, Secs: 5, Exit: &zero})
	if got := slotCommandTimeout(dir, "tests", "go test ./d/", narrowOnly); got != 0 {
		t.Errorf("narrow-only repo fallback = %v, want 0", got)
	}
}

// End-to-end behavioral test: when a command run through `wp testsum` far
// exceeds its recorded runtime, wp testsum emits a live overrun diagnostic to
// stderr naming the last started test and any faulthandler dump in buffered
// output (WP-1158).
func TestTestsumOverrunWarningInProcess(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAYPOINT_SLOT_DIR", dir)
	t.Setenv("WAYPOINT_SLOT_CPU", "off")
	t.Setenv("WAYPOINT_SLOT_SEND", "off")
	repo := slotRepoKey()
	script := "printf '%s\\n%s\\n' '=== RUN TestStuck' 'Current thread 0x00007f (most recent call first):'; sleep 1.2; printf '%s\\n%s\\n%s\\n' '--- PASS: TestStuck (1.20s)' 'PASS' 'ok  \tm\t1.20s'"
	cmdKey := slotRunKey(nil, []string{"sh", "-c", script})
	zero := 0
	appendWaitRec(dir, waitRec{Name: "tests", Repo: repo, Cmd: cmdKey, Class: slotClassShort, At: 1, Secs: 0, Exit: &zero})

	origFloor, origMargin := slotOverrunFloor, slotOverrunMinMargin
	slotOverrunFloor = 400 * time.Millisecond
	slotOverrunMinMargin = 400 * time.Millisecond
	t.Cleanup(func() {
		slotOverrunFloor, slotOverrunMinMargin = origFloor, origMargin
	})

	var out, errb strings.Builder
	code := run([]string{"testsum", "--", "sh", "-c", script}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d\nout:\n%s\nerr:\n%s", code, out.String(), errb.String())
	}
	gotErr := errb.String()
	for _, want := range []string{
		"wp slot:",
		"it may be stalled.",
		"faulthandler dump seen in buffered output",
		"last test started: TestStuck",
	} {
		if !strings.Contains(gotErr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, gotErr)
		}
	}
}

// Behavioral test: passing an *os.File as stderr keeps direct fd inheritance
// (not wrapped in syncWriter -> no OS pipe), so a detached grandchild that
// keeps stderr open does not stall cmd.Wait() after the direct child exits.
func TestSlotRunPreservesFileStderrInheritance(t *testing.T) {
	slotEnv(t)
	f, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if wrapSyncWriter(f) != f {
		t.Fatal("wrapSyncWriter wrapped an *os.File")
	}
	if _, ok := wrapSyncWriter(&bytes.Buffer{}).(*syncWriter); !ok {
		t.Fatal("wrapSyncWriter did not wrap a *bytes.Buffer")
	}
	c := &cli{out: f, err: f}
	start := time.Now()
	code, err := c.runInSlotWith("tests", 1, []string{"sh", "-c", "(sleep 5 </dev/null >/dev/null &) ; exit 0"}, f, f, nil, nil, slotOpts{who: "wp slot"})
	elapsed := time.Since(start)
	if err != nil || code != 0 {
		t.Fatalf("runInSlotWith: code=%d err=%v", code, err)
	}
	if elapsed >= 3*time.Second {
		t.Errorf("runInSlotWith blocked %v waiting on detached grandchild stderr pipe", elapsed)
	}
}
