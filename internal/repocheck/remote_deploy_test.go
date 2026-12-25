package repocheck

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func setupRemoteDeployFixture(t *testing.T, fakeDockerBody string) (script, root, callsLog string) {
	t.Helper()
	for _, tool := range []string{"bash", "flock"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	var err error
	script, err = filepath.Abs("../../deploy/remote-deploy.sh")
	if err != nil {
		t.Fatal(err)
	}
	root = t.TempDir()
	for _, sub := range []string{"waypoint/deploy", "waypoint.new/deploy"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		"waypoint/deploy/.env",
		"waypoint/deploy/compose.yaml",
		"waypoint/deploy/Dockerfile",
		"waypoint.new/deploy/compose.yaml",
		"waypoint.new/deploy/Dockerfile",
	} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("WAYPOINT_PORT=18080\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "waypoint/.deployed-version"), []byte("v0.162.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	callsLog = filepath.Join(root, "docker.calls")
	fakeDocker := filepath.Join(root, "fake-docker")
	body := "#!/usr/bin/env bash\nset -euo pipefail\nprintf '%s\\n' \"$*\" >>" + callsLog + "\n" + fakeDockerBody
	if err := os.WriteFile(fakeDocker, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_DEPLOY_ROOT", root)
	t.Setenv("WAYPOINT_DEPLOY_DOCKER", fakeDocker)
	t.Setenv("WAYPOINT_DEPLOY_HEALTH_WAIT", "1")
	return script, root, callsLog
}

// A failed pre-deploy backup (for example, disk full) must abort the deploy
// with exit 1 BEFORE moving ~/waypoint to ~/waypoint.prev or starting the new
// version's migrations.
func TestRemoteDeployAbortsOnBackupFailure(t *testing.T) {
	script, root, callsLog := setupRemoteDeployFixture(t, `
case "$*" in
  *"ps --status running --services"*)
    echo "waypoint"
    exit 0
    ;;
  *"exec -T waypoint /waypoint backup"*)
    echo "waypoint: not enough free space in /data/backups for backup: 81.0 MiB free, need at least 3.6 GiB" >&2
    exit 1
    ;;
esac
echo "unexpected docker call: $*" >&2
exit 99
`)
	cmd := exec.Command("bash", script, "deploy", "v0.162.2", "--staged")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected deploy to abort when backup fails, output:\n%s", out)
	}
	var exitErr *exec.ExitError
	if !strings.Contains(string(out), "not enough free space") || !strings.Contains(string(out), "aborting deploy before changing anything") {
		t.Errorf("output missing clear backup abort reason:\n%s", out)
	}
	if ok := func() bool {
		if e, ok := err.(*exec.ExitError); ok {
			exitErr = e
			return e.ExitCode() == 1
		}
		return false
	}(); !ok {
		t.Errorf("exit code = %v, want 1", exitErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "waypoint.prev")); !os.IsNotExist(statErr) {
		t.Errorf("waypoint.prev was created despite aborted backup")
	}
	liveVer, err := os.ReadFile(filepath.Join(root, "waypoint/.deployed-version"))
	if err != nil || strings.TrimSpace(string(liveVer)) != "v0.162.1" {
		t.Errorf("live tree was modified: %q %v", liveVer, err)
	}
	calls, _ := os.ReadFile(callsLog)
	if !strings.Contains(string(calls), "--check-space --prune-prefix pre-deploy- --keep 3 --unique /data/backups/pre-deploy-v0.162.2.db") {
		t.Errorf("backup invocation missing expected flags:\n%s", calls)
	}
}

// Deploying with the new script against an older running container whose
// /waypoint backup does not accept flags yet falls back to the plain single-arg
// backup, and still aborts if that backup fails with a real error.
func TestRemoteDeployOldContainerFallback(t *testing.T) {
	script, root, callsLog := setupRemoteDeployFixture(t, `
case "$*" in
  *"ps --status running --services"*)
    echo "waypoint"
    exit 0
    ;;
  *"/waypoint backup --check-space"*)
    echo "waypoint: usage: waypoint backup <file>" >&2
    exit 1
    ;;
  *"/waypoint backup /data/backups/pre-deploy-v0.162.2.db"*)
    echo "waypoint: database or disk is full" >&2
    exit 1
    ;;
esac
exit 99
`)
	cmd := exec.Command("bash", script, "deploy", "v0.162.2", "--staged")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected fallback disk-full failure to abort deploy, output:\n%s", out)
	}
	if !strings.Contains(string(out), "running container predates backup pruning") || !strings.Contains(string(out), "database or disk is full") {
		t.Errorf("unexpected output:\n%s", out)
	}
	if _, statErr := os.Stat(filepath.Join(root, "waypoint.prev")); !os.IsNotExist(statErr) {
		t.Errorf("waypoint.prev was created despite fallback backup failure")
	}
	calls, _ := os.ReadFile(callsLog)
	if !strings.Contains(string(calls), "/waypoint backup /data/backups/pre-deploy-v0.162.2.db") {
		t.Errorf("fallback plain backup not called:\n%s", calls)
	}
}

// WAYPOINT_DEPLOY_BACKUP_KEEP in deploy/.env, which compose hands the server,
// is what the deploy prunes by too; the environment wins over it.
func TestRemoteDeployBackupKeep(t *testing.T) {
	for _, tc := range []struct{ name, env, want string }{
		{"from deploy/.env", "", "--keep 7 "},
		{"environment first", "5", "--keep 5 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script, root, callsLog := setupRemoteDeployFixture(t, `
case "$*" in
  *"ps --status running --services"*)
    echo "waypoint"
    exit 0
    ;;
esac
exit 1
`)
			if err := os.WriteFile(filepath.Join(root, "waypoint/deploy/.env"), []byte("WAYPOINT_DEPLOY_BACKUP_KEEP=7\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WAYPOINT_DEPLOY_BACKUP_KEEP", tc.env)
			cmd := exec.Command("bash", script, "deploy", "v0.162.2", "--staged")
			cmd.Env = os.Environ()
			out, _ := cmd.CombinedOutput() // the fake docker fails the backup
			calls, _ := os.ReadFile(callsLog)
			if !strings.Contains(string(calls), tc.want) {
				t.Errorf("backup not run with %q:\n%s\noutput:\n%s", tc.want, calls, out)
			}
		})
	}
}

// If docker can't say whether waypoint is running, the deploy must stop rather
// than skip the pre-deploy copy and go on to the migrations.
func TestRemoteDeployAbortsWhenPsFails(t *testing.T) {
	script, root, callsLog := setupRemoteDeployFixture(t, `
case "$*" in
  *"ps --status running --services"*)
    echo "Cannot connect to the Docker daemon" >&2
    exit 1
    ;;
esac
exit 99
`)
	cmd := exec.Command("bash", script, "deploy", "v0.162.2", "--staged")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("err = %v, want exit 1, output:\n%s", err, out)
	}
	if !strings.Contains(string(out), "Cannot connect to the Docker daemon") || !strings.Contains(string(out), "aborting deploy before changing anything") {
		t.Errorf("output missing the abort reason:\n%s", out)
	}
	if _, statErr := os.Stat(filepath.Join(root, "waypoint.prev")); !os.IsNotExist(statErr) {
		t.Errorf("waypoint.prev was created despite aborted deploy")
	}
	calls, _ := os.ReadFile(callsLog)
	if strings.Contains(string(calls), " up ") {
		t.Errorf("new version was started:\n%s", calls)
	}
}

// A first deploy finds only deploy/.env in the live tree. Compose can't be
// asked about that, which must not stop the deploy.
func TestRemoteDeployFirstDeploySkipsBackup(t *testing.T) {
	script, root, callsLog := setupRemoteDeployFixture(t, `exit 1`)
	if err := os.Remove(filepath.Join(root, "waypoint/deploy/compose.yaml")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script, "deploy", "v0.162.2", "--staged")
	cmd.Env = os.Environ()
	out, _ := cmd.CombinedOutput() // the fake docker fails the deploy itself
	if !strings.Contains(string(out), "skipping pre-deploy database copy") || !strings.Contains(string(out), "deploying v0.162.2") {
		t.Errorf("first deploy did not get past the backup step:\n%s", out)
	}
	calls, _ := os.ReadFile(callsLog)
	if strings.Contains(string(calls), "ps --status running") {
		t.Errorf("compose was asked about a tree with no compose file:\n%s", calls)
	}
}
