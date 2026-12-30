package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"git.jmann.me/claude/waypoint/internal/core"
)

func decodeUTF16LEWithBOM(t *testing.T, b []byte) string {
	t.Helper()
	if len(b) < 2 || b[0] != 0xFF || b[1] != 0xFE {
		t.Fatalf("missing UTF-16LE BOM: %x", b[:min(len(b), 4)])
	}
	if (len(b)-2)%2 != 0 {
		t.Fatalf("odd UTF-16LE byte length: %d", len(b)-2)
	}
	u := make([]uint16, (len(b)-2)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2+i*2:])
	}
	return string(utf16.Decode(u))
}

func TestWindowsTaskXMLAndUTF16LEEncoding(t *testing.T) {
	raw := windowsTaskXML(
		`C:\Users\Jane & Doe\.local\bin\wp.exe`,
		`C:\Users\Jane & Doe\AppData\Roaming\waypoint\runner-service.json`,
		`S-1-5-21-100-200-300-1001`,
		`https://waypoint.example.com`,
	)
	encoded := encodeUTF16LEWithBOM(raw)
	decoded := decodeUTF16LEWithBOM(t, encoded)
	if decoded != raw {
		t.Fatalf("UTF-16LE roundtrip mismatch")
	}
	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-16"?>`,
		`<UserId>S-1-5-21-100-200-300-1001</UserId>`,
		`<LogonType>InteractiveToken</LogonType>`,
		`<RunLevel>LeastPrivilege</RunLevel>`,
		`<MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>`,
		`<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>`,
		`<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>`,
		`<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>`,
		`<RestartOnFailure>`,
		`<Command>C:\Users\Jane &amp; Doe\.local\bin\wp.exe</Command>`,
		`<Arguments>runner _service --config &#34;C:\Users\Jane &amp; Doe\AppData\Roaming\waypoint\runner-service.json&#34;</Arguments>`,
	} {
		if !strings.Contains(decoded, want) {
			t.Errorf("task XML missing %q:\n%s", want, decoded)
		}
	}
}

func TestInstallAndUninstallWindowsService(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)

	var calls []string
	taskExists := false
	taskRunning := false
	oldRun, oldWait, oldLook, oldUser, oldStart, oldKill, oldPoll := sysRun, onlineWait, lookPath, windowsUserIDFn, pidStartTimeFn, killPidGroupFn, windowsStopPoll
	lookPath = func(file string) (string, error) { return `C:\Windows\System32\` + file + `.exe`, nil }
	windowsUserIDFn = func() string { return "S-1-5-21-1-2-3-1001" }
	pidStartTimeFn = func(int) int64 { return 0 }
	killPidGroupFn = func(int) {}
	onlineWait = 0
	windowsStopPoll = time.Millisecond
	sysRun = func(name string, args ...string) (string, error) {
		cmd := name + " " + strings.Join(args, " ")
		calls = append(calls, cmd)
		if name == "schtasks" && len(args) > 0 {
			switch args[0] {
			case "/Create":
				taskExists = true
			case "/Run":
				taskRunning = true
			case "/End":
				taskRunning = false
			case "/Delete":
				taskExists = false
				taskRunning = false
			case "/Query":
				if !taskExists {
					return "ERROR: The system cannot find the file specified.", errors.New("exit 1")
				}
				if taskRunning {
					return "TaskName: \\WaypointRunner\r\nStatus: Running\r\n", nil
				}
				return "TaskName: \\WaypointRunner\r\nStatus: Ready\r\n", nil
			}
		}
		return "", nil
	}
	t.Cleanup(func() {
		sysRun, onlineWait, lookPath, windowsUserIDFn, pidStartTimeFn, killPidGroupFn, windowsStopPoll = oldRun, oldWait, oldLook, oldUser, oldStart, oldKill, oldPoll
	})

	e := newEnv(t)
	e.runnerUser("robin")
	var out bytes.Buffer
	c := &cli{dir: e.dir, out: &out, err: &out}

	// First install writes config + UTF-16LE XML and registers/starts the task.
	opts := runnerOpts{Name: "runner1", Allow: []string{`C:\code`}, MaxJobs: 2}
	env := map[string]string{"PATH": `C:\Users\robin\.local\bin;C:\Windows\System32`, "WAYPOINT_CONFIG_DIR": cfgDir}
	if err := installWindows(c, `C:\Users\robin\.local\bin\wp.exe`, opts, env); err != nil {
		t.Fatalf("installWindows: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Started the runner (Windows scheduled task WaypointRunner)") || !strings.Contains(out.String(), "Get-Content -Wait") {
		t.Errorf("install output:\n%s", out.String())
	}
	xmlPath, _ := windowsTaskXMLPath()
	cfgPath, _ := windowsServiceConfigPath()
	xmlBytes, err := os.ReadFile(xmlPath)
	if err != nil {
		t.Fatalf("missing task XML: %v", err)
	}
	if xmlText := decodeUTF16LEWithBOM(t, xmlBytes); !strings.Contains(xmlText, "S-1-5-21-1-2-3-1001") {
		t.Errorf("task XML missing user SID:\n%s", xmlText)
	}
	if prev := installedWindowsService(); prev == nil || prev.Name != "runner1" || prev.MaxJobs != 2 || len(prev.Allow) != 1 || prev.Allow[0] != `C:\code` {
		t.Errorf("installedWindowsService() = %+v", prev)
	}

	// Status reports installed & running.
	inst, running, desc := windowsServiceStatus()
	if !inst || !running || !strings.Contains(desc, "WaypointRunner: running") {
		t.Errorf("status = (%v, %v, %q)", inst, running, desc)
	}

	// Second install with identical settings leaves the running task untouched.
	calls = nil
	out.Reset()
	if err := installWindows(c, `C:\Users\robin\.local\bin\wp.exe`, opts, env); err != nil {
		t.Fatalf("second installWindows: %v", err)
	}
	if !strings.Contains(out.String(), "installed and running already") {
		t.Errorf("second install output:\n%s", out.String())
	}
	for _, call := range calls {
		if strings.Contains(call, "/Create") || strings.Contains(call, "/Run") || strings.Contains(call, "/End") {
			t.Errorf("unchanged reinstall touched task: %v", calls)
		}
	}

	// Locale-independent status: even if schtasks /Query output is localized
	// (no English "Running"), a verified live supervisor/runner PID reports running.
	taskRunning = false
	writeWindowsServicePID(windowsServicePIDPath(cfgPath), windowsServicePID{
		Supervisor: 4242, SupervisorStarted: 1000,
		Runner: 4243, RunnerStarted: 1001,
	})
	pidStartTimeFn = func(pid int) int64 {
		if pid == 4242 {
			return 1000
		}
		return 0
	}
	inst, running, desc = windowsServiceStatus()
	if !inst || !running || !strings.Contains(desc, "running") {
		t.Errorf("locale-independent status = (%v, %v, %q)", inst, running, desc)
	}
	pidStartTimeFn = func(int) int64 { return 0 }

	// Uninstall stops and deletes the task and removes XML, config, and PID files.
	calls = nil
	out.Reset()
	removed, err := uninstallWindows(c)
	if err != nil || !removed {
		t.Fatalf("uninstallWindows = (%v, %v)\n%s", removed, err, out.String())
	}
	if !strings.Contains(out.String(), "Stopped the runner and removed") {
		t.Errorf("uninstall output:\n%s", out.String())
	}
	for _, p := range []string{xmlPath, cfgPath, windowsServicePIDPath(cfgPath)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists after uninstall: %v", p, err)
		}
	}
	if taskExists {
		t.Error("scheduled task was not deleted")
	}

	// Second uninstall reports not installed.
	out.Reset()
	removed, err = uninstallWindows(c)
	if err != nil || removed || !strings.Contains(out.String(), "isn't installed") {
		t.Errorf("second uninstall = (%v, %v) out=%q", removed, err, out.String())
	}

	// Missing schtasks falls back to manual instructions without error.
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	out.Reset()
	if err := installWindows(c, `C:\wp.exe`, opts, env); err != nil {
		t.Fatalf("missing schtasks: %v", err)
	}
	if !strings.Contains(out.String(), "schtasks /Create") {
		t.Errorf("fallback output:\n%s", out.String())
	}
}

func TestRunnerRestartWindows(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
	t.Setenv(runnerJobEnv, "")
	t.Setenv(headlessJobEnv, "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")

	var calls []string
	var killed []int
	taskRunning := true
	var onSysRun func(cmd string)
	var runErr error
	var runOut string

	oldRun, oldWait, oldLook, oldStart, oldKill, oldPoll, oldGrace := sysRun, onlineWait, lookPath, pidStartTimeFn, killPidGroupFn, windowsStopPoll, windowsGraceBeforeKill
	lookPath = func(file string) (string, error) { return `C:\Windows\System32\` + file + `.exe`, nil }
	aliveStart := map[int]int64{}
	pidStartTimeFn = func(pid int) int64 { return aliveStart[pid] }
	killPidGroupFn = func(pid int) {
		killed = append(killed, pid)
		delete(aliveStart, pid)
	}
	onlineWait = 0
	windowsStopPoll = time.Millisecond
	windowsGraceBeforeKill = 5 * time.Millisecond
	sysRun = func(name string, args ...string) (string, error) {
		cmd := name + " " + strings.Join(args, " ")
		calls = append(calls, cmd)
		if onSysRun != nil {
			onSysRun(cmd)
		}
		if name == "schtasks" && len(args) > 0 {
			switch args[0] {
			case "/End":
				taskRunning = false
			case "/Run":
				if runErr != nil {
					return runOut, runErr
				}
				taskRunning = true
			case "/Query":
				if taskRunning {
					return "TaskName: \\WaypointRunner\r\nStatus: Running\r\n", nil
				}
				return "TaskName: \\WaypointRunner\r\nStatus: Ready\r\n", nil
			}
		}
		return "", nil
	}
	t.Cleanup(func() {
		sysRun, onlineWait, lookPath, pidStartTimeFn, killPidGroupFn, windowsStopPoll, windowsGraceBeforeKill = oldRun, oldWait, oldLook, oldStart, oldKill, oldPoll, oldGrace
	})

	// Fails cleanly when not installed.
	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb}
	if err := restartWindows(c); err == nil || !strings.Contains(err.Error(), "isn't installed") {
		t.Fatalf("uninstalled restart: got %v, want isn't installed", err)
	}
	if len(calls) != 0 {
		t.Fatalf("uninstalled restart ran sysRun: %v", calls)
	}

	// Fails cleanly when schtasks is missing.
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	if err := restartWindows(c); err == nil || !strings.Contains(err.Error(), "isn't available") {
		t.Fatalf("missing schtasks: got %v, want isn't available", err)
	}
	lookPath = func(file string) (string, error) { return `C:\Windows\System32\` + file + `.exe`, nil }

	// Install service files + register runner1 with a running job.
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	reg := core.RunnerRegistration{Name: "runner1", Hostname: "runner1", OS: "windows", Arch: "amd64", Version: "test", AllowedDirs: []string{`C:\srv`}}
	runner, err := e.svc.RegisterRunner(ctx, me, reg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo ok", `C:\srv`)}); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if w, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: runner.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("claim running job: %v %+v", err, w)
	}

	cfgPath, _ := windowsServiceConfigPath()
	xmlPath, _ := windowsTaskXMLPath()
	cfgBytes, _ := json.MarshalIndent(windowsServiceConfig{
		Exe:     `C:\Users\robin\.local\bin\wp.exe`,
		Args:    []string{"runner", "--name", "runner1", "--allow", `C:\srv`},
		LogPath: filepath.Join(cfgDir, "runner.log"),
		Server:  e.url,
	}, "", "  ")
	xmlBytes := encodeUTF16LEWithBOM(windowsTaskXML(`C:\Users\robin\.local\bin\wp.exe`, cfgPath, "S-1-5-21-1-2-3-1001", e.url))
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xmlPath, xmlBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Stubborn runner PID left after schtasks /End gets killed after grace period,
	// and an outgoing poll during stop does NOT fool post-stop heartbeat check.
	pidPath := windowsServicePIDPath(cfgPath)
	writeWindowsServicePID(pidPath, windowsServicePID{
		Supervisor: 7001, SupervisorStarted: 5001,
		Runner: 7002, RunnerStarted: 5002,
	})
	aliveStart[7002] = 5002
	onSysRun = func(cmd string) {
		if cmd == "schtasks /End /TN WaypointRunner" {
			time.Sleep(5 * time.Millisecond)
			_, _ = e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: runner.ID, Wait: &zero})
		}
	}
	out.Reset()
	c = &cli{dir: e.dir, out: &out, err: &errb}
	if err := restartWindows(c); err != nil {
		t.Fatalf("restartWindows (outgoing poll race): %v\n%s", err, out.String())
	}
	onSysRun = nil
	if len(killed) != 1 || killed[0] != 7002 {
		t.Errorf("killed = %v, want [7002]", killed)
	}
	if !strings.Contains(out.String(), "Warning: runner1 currently has 1 running job") {
		t.Errorf("expected running-job warning, got %q", out.String())
	}
	if strings.Contains(out.String(), "Online in Waypoint as runner1.") || !strings.Contains(out.String(), "Not online in Waypoint yet") {
		t.Errorf("outgoing pre-stop heartbeat falsely reported online: %q", out.String())
	}
	if gotCfg, _ := os.ReadFile(cfgPath); !bytes.Equal(gotCfg, cfgBytes) {
		t.Errorf("runner-service.json was modified by restart")
	}
	if gotXML, _ := os.ReadFile(xmlPath); !bytes.Equal(gotXML, xmlBytes) {
		t.Errorf("waypoint-runner-task.xml was modified by restart")
	}

	// Fresh post-start heartbeat reports online.
	onSysRun = func(cmd string) {
		if cmd == "schtasks /Run /TN WaypointRunner" {
			time.Sleep(5 * time.Millisecond)
			_, _ = e.svc.RegisterRunner(ctx, me, reg)
		}
	}
	out.Reset()
	if err := restartWindows(&cli{dir: e.dir, out: &out, err: &errb}); err != nil {
		t.Fatalf("restartWindows (fresh heartbeat): %v\n%s", err, out.String())
	}
	onSysRun = nil
	if !strings.Contains(out.String(), "Restarted the runner (Windows scheduled task WaypointRunner).") || !strings.Contains(out.String(), "Online in Waypoint as runner1.") {
		t.Errorf("fresh heartbeat output = %q", out.String())
	}

	// schtasks /Run failure returns error without claiming success.
	runOut, runErr = "ERROR: Access is denied.", errors.New("exit 1")
	out.Reset()
	if err := restartWindows(&cli{dir: e.dir, out: &out, err: &errb}); err == nil || !strings.Contains(err.Error(), "Access is denied") {
		t.Errorf("schtasks /Run failure: got %v", err)
	}
	if strings.Contains(out.String(), "Restarted the runner") {
		t.Errorf("printed success despite schtasks /Run failure: %q", out.String())
	}
	runOut, runErr = "", nil

	// Help text mentions Windows scheduled task WaypointRunner.
	out.Reset()
	errb.Reset()
	if code := run([]string{"runner", "restart", "-h"}, &out, &errb); code != 0 {
		t.Errorf("wp runner restart -h exited %d: %s %s", code, out.String(), errb.String())
	} else if !strings.Contains(out.String(), windowsTaskName) {
		t.Errorf("help text missing %s: %s", windowsTaskName, out.String())
	}
}

func TestMergeServiceEnvAndPath(t *testing.T) {
	got := mergePathList(`C:\Windows\System32;C:\Tools\`, `c:\tools;C:\Users\me\.local\bin`, `;`, true)
	if got != `C:\Windows\System32;C:\Tools\;C:\Users\me\.local\bin` {
		t.Errorf("mergePathList = %q", got)
	}

	env := mergeServiceEnv(
		[]string{"Path=/usr/bin", "HOME=/home/me"},
		map[string]string{"PATH": "/usr/bin" + string(os.PathListSeparator) + "/opt/wp", "WAYPOINT_CONFIG_DIR": "/cfg"},
	)
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	if m["Path"] != "/usr/bin"+string(os.PathListSeparator)+"/opt/wp" {
		t.Errorf("Path = %q, env = %v", m["Path"], env)
	}
	if m["WAYPOINT_CONFIG_DIR"] != "/cfg" {
		t.Errorf("WAYPOINT_CONFIG_DIR = %q", m["WAYPOINT_CONFIG_DIR"])
	}
	if m[runnerSupervisedEnv] != "1" {
		t.Errorf("%s = %q", runnerSupervisedEnv, m[runnerSupervisedEnv])
	}
}

func TestRunRunnerSupervisorHandlesCrashUpdateAndCleanExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test helper")
	}
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	logPath := filepath.Join(dir, "runner.log")
	script := filepath.Join(dir, "fake-wp.sh")
	body := `#!/bin/sh
n=0
if [ -f "` + counter + `" ]; then n=$(cat "` + counter + `"); fi
n=$((n + 1))
echo "$n" > "` + counter + `"
echo "run=$n supervised=$WAYPOINT_RUNNER_SUPERVISED cfg=$WAYPOINT_CONFIG_DIR"
case "$n" in
  1) exit 1 ;;
  2) exit 75 ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "runner-service.json")
	cfgBytes, _ := json.Marshal(windowsServiceConfig{
		Exe:     script,
		Args:    []string{"runner"},
		Env:     map[string]string{"WAYPOINT_CONFIG_DIR": dir},
		LogPath: logPath,
	})
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	oldDelay, oldMin := serviceRestartDelay, serviceRapidRestartMin
	serviceRestartDelay = 10 * time.Millisecond
	serviceRapidRestartMin = 0
	t.Cleanup(func() { serviceRestartDelay, serviceRapidRestartMin = oldDelay, oldMin })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runRunnerSupervisor(ctx, cfgPath); err != nil {
		t.Fatalf("runRunnerSupervisor: %v", err)
	}
	if _, err := os.Stat(windowsServicePIDPath(cfgPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pid file was not cleaned up: %v", err)
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logText := string(logBytes)
	for _, want := range []string{
		"run=1 supervised=1 cfg=" + dir,
		"supervisor: runner exited",
		"run=2 supervised=1 cfg=" + dir,
		"supervisor: restarting runner on updated " + script,
		"run=3 supervised=1 cfg=" + dir,
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("log missing %q:\n%s", want, logText)
		}
	}
}

func TestWindowsServiceStaleReusedPIDAndStopErrors(t *testing.T) {
	e := newEnv(t)
	e.runnerUser("robin")

	var calls []string
	var killed []int
	taskRunning := false
	startTimes := map[int]int64{}

	oldRun, oldWait, oldLook, oldUser, oldStart, oldKill, oldPoll, oldGrace, oldStopWait :=
		sysRun, onlineWait, lookPath, windowsUserIDFn, pidStartTimeFn, killPidGroupFn, windowsStopPoll, windowsGraceBeforeKill, windowsStopWait
	lookPath = func(file string) (string, error) { return `C:\Windows\System32\` + file + `.exe`, nil }
	windowsUserIDFn = func() string { return "S-1-5-21-1-2-3-1001" }
	pidStartTimeFn = func(pid int) int64 { return startTimes[pid] }
	killPidGroupFn = func(pid int) { killed = append(killed, pid) }
	onlineWait = 0
	windowsStopPoll = time.Millisecond
	windowsGraceBeforeKill = 3 * time.Millisecond
	windowsStopWait = 12 * time.Millisecond
	sysRun = func(name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == "schtasks" && len(args) > 0 && args[0] == "/Query" {
			if taskRunning {
				return "TaskName: \\WaypointRunner\r\nStatus: Running\r\n", nil
			}
			return "TaskName: \\WaypointRunner\r\nStatus: Ready\r\n", nil
		}
		return "", nil
	}
	t.Cleanup(func() {
		sysRun, onlineWait, lookPath, windowsUserIDFn, pidStartTimeFn, killPidGroupFn, windowsStopPoll, windowsGraceBeforeKill, windowsStopWait =
			oldRun, oldWait, oldLook, oldUser, oldStart, oldKill, oldPoll, oldGrace, oldStopWait
	})

	xmlPath, _ := windowsTaskXMLPath()
	cfgPath, _ := windowsServiceConfigPath()
	pidPath := windowsServicePIDPath(cfgPath)
	origCfg := []byte(`{"exe":"C:\\wp.exe","args":["runner","--name","runner1"]}` + "\n")
	origXML := encodeUTF16LEWithBOM(windowsTaskXML(`C:\wp.exe`, cfgPath, "S-1-5-21-1-2-3-1001", "https://waypoint.example.com"))
	if err := os.WriteFile(cfgPath, origCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xmlPath, origXML, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Reused PID (different creation time) or inaccessible elevated PID (0)
	// must NOT report running and must NOT be killed by stopWindowsTask.
	writeWindowsServicePID(pidPath, windowsServicePID{
		Supervisor: 8001, SupervisorStarted: 1111,
		Runner: 8002, RunnerStarted: 2222,
	})
	startTimes[8001] = 0    // elevated/inaccessible or exited
	startTimes[8002] = 9999 // PID reused by unrelated process with newer start time
	if inst, running, desc := windowsServiceStatus(); !inst || running {
		t.Errorf("reused PID status = (%v, %v, %q), want (true, false)", inst, running, desc)
	}
	if err := stopWindowsTask(pidPath); err != nil {
		t.Fatalf("stopWindowsTask on reused PID: %v", err)
	}
	if len(killed) != 0 {
		t.Errorf("stopWindowsTask killed unrelated reused PIDs: %v", killed)
	}
	if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale pid file not removed: %v", err)
	}

	// 2. Unverified legacy PID file (zero start times) must NOT match or be killed.
	writeWindowsServicePID(pidPath, windowsServicePID{Supervisor: 8003, Runner: 8004})
	startTimes[8003] = 3333
	startTimes[8004] = 4444
	if inst, running, desc := windowsServiceStatus(); !inst || running {
		t.Errorf("unverified PID status = (%v, %v, %q), want (true, false)", inst, running, desc)
	}
	if err := stopWindowsTask(pidPath); err != nil {
		t.Fatalf("stopWindowsTask on unverified PID: %v", err)
	}
	if len(killed) != 0 {
		t.Errorf("stopWindowsTask killed unverified PIDs: %v", killed)
	}

	// 3. When a genuine runner refuses to stop past windowsStopWait, installWindows
	// must fail without overwriting config/XML or calling schtasks /Create or /Run.
	writeWindowsServicePID(pidPath, windowsServicePID{
		Supervisor: 9001, SupervisorStarted: 5555,
		Runner: 9002, RunnerStarted: 6666,
	})
	startTimes[9001] = 5555
	startTimes[9002] = 6666
	calls = nil
	killed = nil
	var out bytes.Buffer
	c := &cli{dir: e.dir, out: &out, err: &out}
	err := installWindows(c, `C:\wp.exe`, runnerOpts{Name: "runner1", Allow: []string{`C:\code`}, MaxJobs: 4}, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "stopping existing runner before install") {
		t.Fatalf("installWindows with unkillable runner = %v, want stop error", err)
	}
	if gotCfg, _ := os.ReadFile(cfgPath); !bytes.Equal(gotCfg, origCfg) {
		t.Errorf("installWindows overwrote config despite stop failure")
	}
	if gotXML, _ := os.ReadFile(xmlPath); !bytes.Equal(gotXML, origXML) {
		t.Errorf("installWindows overwrote task XML despite stop failure")
	}
	for _, call := range calls {
		if strings.Contains(call, "/Create") || strings.Contains(call, "/Run") {
			t.Errorf("installWindows ran %q despite stop failure", call)
		}
	}
	// Supervisor is killed before runner (and each at most once).
	if len(killed) != 2 || killed[0] != 9001 || killed[1] != 9002 {
		t.Errorf("killed order = %v, want [9001 9002]", killed)
	}

	// 4. When stop fails during uninstallWindows, task and state files stay intact.
	calls = nil
	out.Reset()
	removed, err := uninstallWindows(c)
	if err == nil || removed || !strings.Contains(err.Error(), "stopping runner before uninstall") {
		t.Fatalf("uninstallWindows with unkillable runner = (%v, %v), want (false, stop error)", removed, err)
	}
	for _, call := range calls {
		if strings.Contains(call, "/Delete") {
			t.Errorf("uninstallWindows deleted task despite stop failure: %v", calls)
		}
	}
	for _, p := range []string{xmlPath, cfgPath, pidPath} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("uninstallWindows removed %s despite stop failure: %v", p, err)
		}
	}
}

func TestRunRunnerSupervisorLogsJobObjectError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test helper")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "runner.log")
	script := filepath.Join(dir, "ok.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "runner-service.json")
	cfgBytes, _ := json.Marshal(windowsServiceConfig{
		Exe:     script,
		Args:    []string{"runner"},
		LogPath: logPath,
	})
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	oldJobFn := newServiceJobFn
	newServiceJobFn = func() (*serviceJob, error) { return nil, errors.New("access denied") }
	t.Cleanup(func() { newServiceJobFn = oldJobFn })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runRunnerSupervisor(ctx, cfgPath); err != nil {
		t.Fatalf("runRunnerSupervisor: %v", err)
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(logBytes), "kill-on-close Job Object unavailable (access denied)") {
		t.Errorf("log missing job object warning:\n%s", string(logBytes))
	}
}
