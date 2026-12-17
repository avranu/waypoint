//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WP-904 / Audit 4897.6, 4897.13: updating allowed dirs edits only ExecStart=
// in-place (preserving custom Environment=, MemoryMax=, etc.), runs
// daemon-reload without restarting or sending SIGHUP, and emptying the allow
// list does not resurrect old dirs from the unit file.
func TestRunnerAllowUpdatesSystemdUnitInPlaceWithoutSignals(t *testing.T) {
	cfgDir := t.TempDir()
	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("CLAUDECODE", "")

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()

	uPath, err := unitPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(uPath), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := "[Unit]\nDescription=Waypoint runner\n\n[Service]\n" +
		"ExecStart=/usr/local/bin/wp runner --name runner1 --allow " + dirA + " --allow " + dirB + " --max-jobs 2\n" +
		"Environment=PATH=/usr/bin\n" +
		"Environment=CUSTOM_API_URL=https://internal.local\n" +
		"MemoryMax=4G\n" +
		"Restart=on-failure\n\n[Install]\nWantedBy=default.target\n"
	if err := os.WriteFile(uPath, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls [][]string
	oldRun, oldLook := sysRun, lookPath
	t.Cleanup(func() { sysRun, lookPath = oldRun, oldLook })
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	sysRun = func(name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		return "", nil
	}

	var out bytes.Buffer
	c := &cli{dir: cfgDir, out: &out, err: &out, cfg: Config{Server: "https://wp.example"}}

	if err := cmdRunnerAllow(c, []string{dirC}); err != nil {
		t.Fatalf("cmdRunnerAllow: %v", err)
	}
	rawUnit, err := os.ReadFile(uPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(rawUnit)
	for _, want := range []string{dirA, dirB, dirC, "Environment=CUSTOM_API_URL=https://internal.local", "MemoryMax=4G", "--max-jobs 2"} {
		if !strings.Contains(text, want) {
			t.Errorf("unit missing %q:\n%s", want, text)
		}
	}
	sawReload := false
	for _, cmd := range calls {
		joined := strings.Join(cmd, " ")
		if strings.Contains(joined, "daemon-reload") {
			sawReload = true
		}
		if strings.Contains(joined, "kill") || strings.Contains(joined, "restart") {
			t.Fatalf("must never send kill/HUP or restart: %v", calls)
		}
	}
	if !sawReload {
		t.Fatalf("expected daemon-reload, got %v", calls)
	}

	// Disallow all three dirs, then allow dirC: dirA and dirB must NOT resurrect from unit (4897.13).
	if err := cmdRunnerDisallow(c, []string{dirA, dirB, dirC}); err != nil {
		t.Fatalf("cmdRunnerDisallow all: %v", err)
	}
	if err := cmdRunnerAllow(c, []string{dirC}); err != nil {
		t.Fatalf("cmdRunnerAllow dirC: %v", err)
	}
	rawUnit, _ = os.ReadFile(uPath)
	text = string(rawUnit)
	if strings.Contains(text, dirA) || strings.Contains(text, dirB) || !strings.Contains(text, dirC) {
		t.Errorf("unit resurrected removed dirs:\n%s", text)
	}
}
