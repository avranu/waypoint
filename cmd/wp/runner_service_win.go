package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

const (
	windowsTaskName       = "WaypointRunner"
	runnerRestartExitCode = 75
	runnerSupervisedEnv   = "WAYPOINT_RUNNER_SUPERVISED"
	serviceLogMaxBytes    = 10 << 20 // 10 MiB
)

var (
	windowsStopWait        = 30 * time.Second
	windowsStopPoll        = 250 * time.Millisecond
	windowsGraceBeforeKill = 3 * time.Second
	serviceRestartDelay    = 10 * time.Second
	serviceRapidRestartMin = 5 * time.Second
	pidStartTimeFn         = processStartTime
	killPidGroupFn         = killPidGroup
	windowsUserIDFn        = defaultWindowsUserID
	newServiceJobFn        = newServiceJob
)

// windowsServiceConfig is written next to waypoint-runner-task.xml so the
// Task Scheduler action stays short and fixed while preserving install-time
// environment (PATH, WAYPOINT_CONFIG_DIR), log redirection, and flags.
type windowsServiceConfig struct {
	Exe     string            `json:"exe"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
	LogPath string            `json:"log_path"`
	Server  string            `json:"server,omitempty"`
}

// windowsServicePID records the supervisor and active child runner PIDs along
// with their OS creation timestamps so status and stop/restart work reliably
// across all Windows locales and never mistake a reused PID (or an elevated
// process) for our runner.
type windowsServicePID struct {
	Supervisor        int   `json:"supervisor,omitempty"`
	SupervisorStarted int64 `json:"supervisor_started,omitempty"`
	Runner            int   `json:"runner,omitempty"`
	RunnerStarted     int64 `json:"runner_started,omitempty"`
}

func windowsTaskXMLPath() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "waypoint-runner-task.xml"), nil
}

func windowsServiceConfigPath() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "runner-service.json"), nil
}

func windowsServicePIDPath(cfgPath string) string {
	return filepath.Join(filepath.Dir(cfgPath), "runner-service.pid")
}

func windowsLogPath() (string, error) {
	if d := os.Getenv("WAYPOINT_CONFIG_DIR"); d != "" {
		return filepath.Join(d, "runner.log"), nil
	}
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return filepath.Join(d, "waypoint", "runner.log"), nil
	}
	if d, err := os.UserCacheDir(); err == nil && d != "" {
		return filepath.Join(d, "waypoint", "runner.log"), nil
	}
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "runner.log"), nil
}

// defaultWindowsUserID returns the current user's Windows SID (preferred by
// Task Scheduler XML for non-admin LogonTrigger tasks) or DOMAIN\User fallback.
func defaultWindowsUserID() string {
	if u, err := user.Current(); err == nil {
		if strings.HasPrefix(u.Uid, "S-1-") {
			return u.Uid
		}
		if u.Username != "" {
			return u.Username
		}
	}
	if d, u := os.Getenv("USERDOMAIN"), os.Getenv("USERNAME"); d != "" && u != "" {
		return d + `\` + u
	}
	return os.Getenv("USERNAME")
}

// windowsTaskXML builds a Windows Task Scheduler 1.2 XML definition that runs
// at logon for userID using InteractiveToken + LeastPrivilege (no admin rights
// and no stored password required).
func windowsTaskXML(exe, cfgPath, userID, server string) string {
	desc := "Waypoint runner for " + strings.NewReplacer("\r", " ", "\n", " ").Replace(server)
	args := `runner _service --config "` + strings.ReplaceAll(cfgPath, `"`, `\"`) + `"`
	var b strings.Builder
	w := func(s string) {
		b.WriteString(s)
		b.WriteString("\r\n")
	}
	w(`<?xml version="1.0" encoding="UTF-16"?>`)
	w(`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">`)
	w(`  <RegistrationInfo>`)
	w(`    <Description>` + xmlEsc(desc) + `</Description>`)
	w(`  </RegistrationInfo>`)
	w(`  <Triggers>`)
	w(`    <LogonTrigger>`)
	w(`      <Enabled>true</Enabled>`)
	if userID != "" {
		w(`      <UserId>` + xmlEsc(userID) + `</UserId>`)
	}
	w(`    </LogonTrigger>`)
	w(`  </Triggers>`)
	w(`  <Principals>`)
	w(`    <Principal id="Author">`)
	if userID != "" {
		w(`      <UserId>` + xmlEsc(userID) + `</UserId>`)
	}
	w(`      <LogonType>InteractiveToken</LogonType>`)
	w(`      <RunLevel>LeastPrivilege</RunLevel>`)
	w(`    </Principal>`)
	w(`  </Principals>`)
	w(`  <Settings>`)
	w(`    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>`)
	w(`    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>`)
	w(`    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>`)
	w(`    <AllowHardTerminate>true</AllowHardTerminate>`)
	w(`    <StartWhenAvailable>true</StartWhenAvailable>`)
	w(`    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>`)
	w(`    <IdleSettings>`)
	w(`      <StopOnIdleEnd>false</StopOnIdleEnd>`)
	w(`      <RestartOnIdle>false</RestartOnIdle>`)
	w(`    </IdleSettings>`)
	w(`    <AllowStartOnDemand>true</AllowStartOnDemand>`)
	w(`    <Enabled>true</Enabled>`)
	w(`    <Hidden>true</Hidden>`)
	w(`    <RunOnlyIfIdle>false</RunOnlyIfIdle>`)
	w(`    <WakeToRun>false</WakeToRun>`)
	w(`    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>`)
	w(`    <Priority>7</Priority>`)
	w(`    <RestartOnFailure>`)
	w(`      <Interval>PT1M</Interval>`)
	w(`      <Count>999</Count>`)
	w(`    </RestartOnFailure>`)
	w(`  </Settings>`)
	w(`  <Actions Context="Author">`)
	w(`    <Exec>`)
	w(`      <Command>` + xmlEsc(exe) + `</Command>`)
	w(`      <Arguments>` + xmlEsc(args) + `</Arguments>`)
	w(`    </Exec>`)
	w(`  </Actions>`)
	w(`</Task>`)
	return b.String()
}

// encodeUTF16LEWithBOM encodes s as UTF-16 Little Endian with a BOM, which
// schtasks /Create /XML expects on Windows.
func encodeUTF16LEWithBOM(s string) []byte {
	u := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(u)*2)
	out[0], out[1] = 0xFF, 0xFE
	for i, r := range u {
		binary.LittleEndian.PutUint16(out[2+i*2:], r)
	}
	return out
}

func readWindowsServicePID(path string) windowsServicePID {
	var p windowsServicePID
	b, err := os.ReadFile(path) // #nosec G304 -- our own pid file in configDir
	if err != nil {
		return p
	}
	_ = json.Unmarshal(b, &p)
	return p
}

func writeWindowsServicePID(path string, p windowsServicePID) {
	b, err := json.Marshal(p)
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0o600) // #nosec G306 -- pid file in configDir
}

func windowsPIDEntryAlive(pid int, started int64) bool {
	if pid <= 0 || started <= 0 {
		return false
	}
	return pidStartTimeFn(pid) == started
}

func windowsPIDAlive(path string) bool {
	p := readWindowsServicePID(path)
	return windowsPIDEntryAlive(p.Supervisor, p.SupervisorStarted) ||
		windowsPIDEntryAlive(p.Runner, p.RunnerStarted)
}

// schtasksStatusRunning reports whether `schtasks /Query /FO LIST /V` output
// shows Status: Running.
func schtasksStatusRunning(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "Status") && strings.EqualFold(strings.TrimSpace(v), "Running") {
			return true
		}
	}
	return false
}

func windowsServiceStatus() (installed, running bool, desc string) {
	xmlPath, err := windowsTaskXMLPath()
	if err != nil {
		return false, false, "not installed (wp runner install)"
	}
	cfgPath, err := windowsServiceConfigPath()
	if err != nil {
		return false, false, "not installed (wp runner install)"
	}
	if _, err := os.Stat(xmlPath); err != nil {
		return false, false, "not installed (wp runner install)"
	}
	pidRunning := windowsPIDAlive(windowsServicePIDPath(cfgPath))
	out, qerr := sysRun("schtasks", "/Query", "/TN", windowsTaskName, "/FO", "LIST", "/V")
	if pidRunning || (qerr == nil && schtasksStatusRunning(out)) {
		return true, true, "Windows scheduled task " + windowsTaskName + ": running"
	}
	if qerr != nil {
		return true, false, "Windows scheduled task " + windowsTaskName + ": not registered"
	}
	return true, false, "Windows scheduled task " + windowsTaskName + ": stopped"
}

func installedWindowsService() *runnerInstalled {
	cfgPath, err := windowsServiceConfigPath()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(cfgPath) // #nosec G304 -- our own service config in configDir
	if err != nil {
		return nil
	}
	var cfg windowsServiceConfig
	if json.Unmarshal(b, &cfg) != nil || len(cfg.Args) == 0 {
		return nil
	}
	return parseRunnerArgs(append([]string{cfg.Exe}, cfg.Args...))
}

// stopWindowsTask stops the scheduled task and waits until both Task Scheduler
// and the recorded supervisor/runner PIDs have exited so a restart never races
// an outgoing poll or gets ignored by MultipleInstancesPolicy=IgnoreNew.
func stopWindowsTask(pidPath string) error {
	prev := readWindowsServicePID(pidPath)
	_, _ = sysRun("schtasks", "/End", "/TN", windowsTaskName)
	deadline := time.Now().Add(windowsStopWait)
	killAt := time.Now().Add(windowsGraceBeforeKill)
	killed := false
	for {
		cur := readWindowsServicePID(pidPath)
		supAlive := windowsPIDEntryAlive(prev.Supervisor, prev.SupervisorStarted) ||
			windowsPIDEntryAlive(cur.Supervisor, cur.SupervisorStarted)
		runAlive := windowsPIDEntryAlive(prev.Runner, prev.RunnerStarted) ||
			windowsPIDEntryAlive(cur.Runner, cur.RunnerStarted)
		out, err := sysRun("schtasks", "/Query", "/TN", windowsTaskName, "/FO", "LIST", "/V")
		taskRunning := err == nil && schtasksStatusRunning(out)
		if !supAlive && !runAlive && !taskRunning {
			_ = os.Remove(pidPath)
			return nil
		}
		if !killed && !time.Now().Before(killAt) {
			killed = true
			seen := map[int]bool{}
			for _, target := range []struct {
				pid     int
				started int64
			}{
				{cur.Supervisor, cur.SupervisorStarted},
				{prev.Supervisor, prev.SupervisorStarted},
				{cur.Runner, cur.RunnerStarted},
				{prev.Runner, prev.RunnerStarted},
			} {
				if target.pid <= 0 || seen[target.pid] {
					continue
				}
				if windowsPIDEntryAlive(target.pid, target.started) {
					seen[target.pid] = true
					killPidGroupFn(target.pid)
				}
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("scheduled task %s was still running %s after stop", windowsTaskName, windowsStopWait)
		}
		time.Sleep(windowsStopPoll)
	}
}

func installWindows(c *cli, exe string, o runnerOpts, env map[string]string) error {
	if _, err := lookPath("schtasks"); err != nil {
		printManualRunner(c, exe, o)
		return nil
	}
	xmlPath, err := windowsTaskXMLPath()
	if err != nil {
		return err
	}
	cfgPath, err := windowsServiceConfigPath()
	if err != nil {
		return err
	}
	logPath, err := windowsLogPath()
	if err != nil {
		return err
	}
	svcEnv := map[string]string{}
	for _, k := range []string{"PATH", "WAYPOINT_CONFIG_DIR"} {
		if v := env[k]; v != "" {
			svcEnv[k] = v
		}
	}
	cfg := windowsServiceConfig{
		Exe:     exe,
		Args:    runnerArgs(o),
		Env:     svcEnv,
		LogPath: logPath,
		Server:  c.server(),
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	cfgBytes = append(cfgBytes, '\n')
	xmlBytes := encodeUTF16LEWithBOM(windowsTaskXML(exe, cfgPath, windowsUserIDFn(), c.server()))

	if oldCfg, err := os.ReadFile(cfgPath); err == nil && bytes.Equal(oldCfg, cfgBytes) { // #nosec G304 -- our own config file
		if oldXML, err := os.ReadFile(xmlPath); err == nil && bytes.Equal(oldXML, xmlBytes) { // #nosec G304 -- our own task XML
			if _, running, _ := windowsServiceStatus(); running {
				c.println("The runner is installed and running already (Windows scheduled task " + windowsTaskName + ", unchanged).")
				return nil
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	pidPath := windowsServicePIDPath(cfgPath)
	if err := stopWindowsTask(pidPath); err != nil {
		return fmt.Errorf("stopping existing runner before install: %w", err)
	}

	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil { // #nosec G306 -- runner config in user dir
		return err
	}
	if err := os.WriteFile(xmlPath, xmlBytes, 0o600); err != nil { // #nosec G306 -- task XML in user dir
		return err
	}
	c.println("Wrote", xmlPath)
	if out, err := sysRun("schtasks", "/Create", "/TN", windowsTaskName, "/XML", xmlPath, "/F"); err != nil {
		return fmt.Errorf("schtasks /Create %s: %v %s", windowsTaskName, err, out)
	}
	if out, err := sysRun("schtasks", "/Run", "/TN", windowsTaskName); err != nil {
		return fmt.Errorf("schtasks /Run %s: %v %s", windowsTaskName, err, out)
	}
	c.println("Started the runner (Windows scheduled task " + windowsTaskName + "), and it starts at login.")
	c.println()
	c.println(`Logs:   Get-Content -Wait "` + logPath + `"`)
	c.println("Status: wp runner status")
	c.println("Remove: wp runner uninstall")
	awaitOnline(c, o)
	return nil
}

// restartWindows restarts (or starts, if stopped) the already-installed
// WaypointRunner scheduled task without modifying its configuration (WP-2227).
func restartWindows(c *cli) error {
	if _, err := lookPath("schtasks"); err != nil {
		return errors.New("task scheduler (schtasks) isn't available here")
	}
	xmlPath, err := windowsTaskXMLPath()
	if err != nil {
		return err
	}
	if err := requireInstalled(xmlPath); err != nil {
		return err
	}
	cfgPath, err := windowsServiceConfigPath()
	if err != nil {
		return err
	}
	if err := requireInstalled(cfgPath); err != nil {
		return err
	}
	name := installedRunnerName(c)
	if name == "" {
		if prev := installedWindowsService(); prev != nil {
			name = prev.Name
		}
	}
	warnRunningBeforeRestart(c, name)
	if err := stopWindowsTask(windowsServicePIDPath(cfgPath)); err != nil {
		return err
	}
	prevSeen, snapshotOK := postStopSnapshot(c, name)
	if out, err := sysRun("schtasks", "/Run", "/TN", windowsTaskName); err != nil {
		return fmt.Errorf("schtasks /Run %s: %v %s", windowsTaskName, err, out)
	}
	c.println("Restarted the runner (Windows scheduled task " + windowsTaskName + ").")
	if logPath, err := windowsLogPath(); err == nil {
		c.println(`Logs:   Get-Content -Wait "` + logPath + `"`)
	}
	finishRestartOnlineCheck(c, name, prevSeen, snapshotOK)
	return nil
}

func uninstallWindows(c *cli) (bool, error) {
	xmlPath, err := windowsTaskXMLPath()
	if err != nil {
		return false, err
	}
	cfgPath, err := windowsServiceConfigPath()
	if err != nil {
		return false, err
	}
	_, xmlErr := os.Stat(xmlPath)
	_, cfgErr := os.Stat(cfgPath)
	_, qErr := sysRun("schtasks", "/Query", "/TN", windowsTaskName)
	if errors.Is(xmlErr, os.ErrNotExist) && errors.Is(cfgErr, os.ErrNotExist) && qErr != nil {
		c.println("The runner isn't installed.")
		return false, nil
	}
	pidPath := windowsServicePIDPath(cfgPath)
	if err := stopWindowsTask(pidPath); err != nil {
		return false, fmt.Errorf("stopping runner before uninstall: %w", err)
	}
	if qErr == nil {
		if out, err := sysRun("schtasks", "/Delete", "/TN", windowsTaskName, "/F"); err != nil {
			return false, fmt.Errorf("schtasks /Delete %s: %v %s", windowsTaskName, err, out)
		}
	}
	for _, p := range []string{xmlPath, cfgPath, pidPath} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	c.println("Stopped the runner and removed", xmlPath)
	return true, nil
}

// mergeServiceEnv merges saved PATH and WAYPOINT_CONFIG_DIR into base while
// keeping live system/user environment variables fresh and marking the child
// as supervised for clean auto-update restarts.
func mergeServiceEnv(base []string, saved map[string]string) []string {
	out := make([]string, 0, len(base)+3)
	pathIdx := -1
	pathKey := "PATH"
	cfgIdx := -1
	supIdx := -1
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case strings.EqualFold(k, "PATH"):
			pathIdx = len(out)
			pathKey = k
		case strings.EqualFold(k, "WAYPOINT_CONFIG_DIR"):
			cfgIdx = len(out)
		case strings.EqualFold(k, runnerSupervisedEnv):
			supIdx = len(out)
		}
		out = append(out, kv)
	}
	if extraPath := saved["PATH"]; extraPath != "" {
		curVal := ""
		if pathIdx >= 0 {
			_, curVal, _ = strings.Cut(out[pathIdx], "=")
		}
		merged := mergePathList(curVal, extraPath, string(os.PathListSeparator), runtime.GOOS == "windows")
		if pathIdx >= 0 {
			out[pathIdx] = pathKey + "=" + merged
		} else {
			out = append(out, pathKey+"="+merged)
		}
	}
	if cfgDir := saved["WAYPOINT_CONFIG_DIR"]; cfgDir != "" {
		if cfgIdx >= 0 {
			out[cfgIdx] = "WAYPOINT_CONFIG_DIR=" + cfgDir
		} else {
			out = append(out, "WAYPOINT_CONFIG_DIR="+cfgDir)
		}
	}
	if supIdx >= 0 {
		out[supIdx] = runnerSupervisedEnv + "=1"
	} else {
		out = append(out, runnerSupervisedEnv+"=1")
	}
	return out
}

func mergePathList(live, saved, sep string, caseInsensitive bool) string {
	var entries []string
	seen := map[string]bool{}
	add := func(list string) {
		for _, p := range strings.Split(list, sep) {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			key := strings.TrimRight(p, `/\`)
			if caseInsensitive {
				key = strings.ToLower(key)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			entries = append(entries, p)
		}
	}
	add(live)
	add(saved)
	return strings.Join(entries, sep)
}

func openServiceLog(path string) (*os.File, error) {
	if path == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() >= serviceLogMaxBytes {
		backup := path + ".1"
		_ = os.Remove(backup)
		_ = os.Rename(path, backup)
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- our own runner log path
}

// cmdRunnerServiceRun supervises `wp runner …` for the Windows scheduled task:
// hides the console window, redirects output to runner.log, tracks PIDs and a
// kill-on-close Job Object, immediately re-launches on auto-update (exit 75),
// and restarts after 10s on unexpected failure (matching systemd Restart=on-failure).
func cmdRunnerServiceRun(c *cli, args []string) error {
	fs := c.flags()
	cfgPath := fs.String("config", "", "path to runner-service.json")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 || *cfgPath == "" {
		return c.usage("missing --config PATH")
	}
	hideConsoleWindow()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runRunnerSupervisor(ctx, *cfgPath)
}

func runRunnerSupervisor(ctx context.Context, cfgPath string) error {
	b, err := os.ReadFile(cfgPath) // #nosec G304 -- our own runner-service.json
	if err != nil {
		return err
	}
	var cfg windowsServiceConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("reading %s: %w", cfgPath, err)
	}
	if cfg.Exe == "" || len(cfg.Args) == 0 {
		return fmt.Errorf("%s: missing exe or args", cfgPath)
	}
	pidPath := windowsServicePIDPath(cfgPath)
	supPID := os.Getpid()
	supStarted := pidStartTimeFn(supPID)
	writeWindowsServicePID(pidPath, windowsServicePID{Supervisor: supPID, SupervisorStarted: supStarted})
	defer func() { _ = os.Remove(pidPath) }()

	job, jobErr := newServiceJobFn()
	if jobErr == nil && job != nil {
		defer job.Close()
	}
	jobErrLogged := false

	childEnv := mergeServiceEnv(os.Environ(), cfg.Env)

	for {
		logFile, err := openServiceLog(cfg.LogPath)
		var out io.Writer = os.Stderr
		if err == nil && logFile != nil {
			out = logFile
		}
		if jobErr != nil && !jobErrLogged {
			jobErrLogged = true
			_, _ = fmt.Fprintf(out, "%s supervisor: warning: kill-on-close Job Object unavailable (%v)\n", time.Now().Format("15:04:05"), jobErr)
		}

		started := time.Now()
		cmd := exec.CommandContext(ctx, cfg.Exe, cfg.Args...) // #nosec G204 -- installed wp binary and saved runner flags
		cmd.Env = childEnv
		cmd.Stdout = out
		cmd.Stderr = out
		setServiceChildProcAttr(cmd)

		startErr := cmd.Start()
		var runErr error
		if startErr != nil {
			runErr = startErr
		} else {
			// Assign immediately after Start; putting the supervisor itself in a
			// KILL_ON_JOB_CLOSE job would kill the supervisor on Close(), and the
			// child (wp runner) does not spawn job processes before Go init and
			// server registration/polling complete.
			if err := job.Assign(cmd.Process.Pid); err != nil {
				_, _ = fmt.Fprintf(out, "%s supervisor: warning: failed to assign runner pid %d to Job Object (%v)\n", time.Now().Format("15:04:05"), cmd.Process.Pid, err)
			}
			runPID := cmd.Process.Pid
			writeWindowsServicePID(pidPath, windowsServicePID{
				Supervisor:        supPID,
				SupervisorStarted: supStarted,
				Runner:            runPID,
				RunnerStarted:     pidStartTimeFn(runPID),
			})
			runErr = cmd.Wait()
			writeWindowsServicePID(pidPath, windowsServicePID{
				Supervisor:        supPID,
				SupervisorStarted: supStarted,
			})
		}

		if ctx.Err() != nil {
			if logFile != nil {
				_ = logFile.Close()
			}
			return nil
		}
		if runErr == nil {
			if logFile != nil {
				_ = logFile.Close()
			}
			return nil
		}

		var ee *exec.ExitError
		if errors.As(runErr, &ee) && ee.ExitCode() == runnerRestartExitCode {
			if time.Since(started) >= serviceRapidRestartMin {
				_, _ = fmt.Fprintf(out, "%s supervisor: restarting runner on updated %s\n", time.Now().Format("15:04:05"), cfg.Exe)
				if logFile != nil {
					_ = logFile.Close()
				}
				continue
			}
			_, _ = fmt.Fprintf(out, "%s supervisor: rapid update restart; waiting %s before restarting %s\n", time.Now().Format("15:04:05"), serviceRestartDelay, cfg.Exe)
		} else {
			_, _ = fmt.Fprintf(out, "%s supervisor: runner exited (%v); restarting in %s\n", time.Now().Format("15:04:05"), runErr, serviceRestartDelay)
		}
		if logFile != nil {
			_ = logFile.Close()
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(serviceRestartDelay):
		}
	}
}
