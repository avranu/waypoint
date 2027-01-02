//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// newTestProc is a runner that allows the given directories.
func newTestProc(t *testing.T, allow ...string) *runnerProc {
	t.Helper()
	var dirs []string
	for _, d := range allow {
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, real)
	}
	return &runnerProc{c: &cli{out: &bytes.Buffer{}}, allowed: dirs, jobs: map[int64]*activeJob{}, freed: make(chan struct{}, 1),
		opts: runnerOpts{AllowLocalRepos: true, CacheDir: filepath.Join(t.TempDir(), "cache")}}
}

func newRun(timeout time.Duration) *jobRun {
	return &jobRun{id: 7, timeout: timeout, out: newLogSink()}
}

func (l *logSink) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.raw)
}

func TestCommandJobRunsAndStreamsOutput(t *testing.T) {
	dir := t.TempDir()
	p := newTestProc(t, dir)
	run := newRun(time.Minute)
	o := p.execCommand(context.Background(), run, commandJob{Command: "echo out; echo err >&2; pwd", Dir: dir})
	if o.State != "done" || o.ExitCode == nil || *o.ExitCode != 0 {
		t.Fatalf("outcome = %+v", o)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if got := run.out.text(); !strings.Contains(got, "out\n") || !strings.Contains(got, "err\n") || !strings.Contains(got, real) {
		t.Errorf("log = %q", got)
	}
	o = p.execCommand(context.Background(), newRun(time.Minute), commandJob{Command: "exit 3", Dir: dir})
	if o.State != "failed" || *o.ExitCode != 3 || !strings.Contains(o.Error, "code 3") {
		t.Errorf("exit 3 = %+v", o)
	}
}

func TestCommandJobTimeoutKillsTheProcessGroup(t *testing.T) {
	dir := t.TempDir()
	p := newTestProc(t, dir)
	start := time.Now()
	o := p.execCommand(context.Background(), newRun(500*time.Millisecond), commandJob{Command: "sleep 60 & echo $! > child.pid; wait", Dir: dir})
	if o.State != "failed" || !strings.Contains(o.Error, "timed out") {
		t.Fatalf("outcome = %+v", o)
	}
	if time.Since(start) > 15*time.Second {
		t.Errorf("took %v", time.Since(start))
	}
	b, err := os.ReadFile(filepath.Join(dir, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("the child process %d outlived its job", pid)
}

func TestCommandJobCancel(t *testing.T) {
	dir := t.TempDir()
	p := newTestProc(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	o := p.execCommand(ctx, newRun(time.Minute), commandJob{Command: "sleep 60", Dir: dir})
	if o.State != "cancelled" {
		t.Errorf("outcome = %+v", o)
	}
}

func TestCommandJobOutputIsCapped(t *testing.T) {
	dir := t.TempDir()
	p := newTestProc(t, dir)
	run := newRun(time.Minute)
	o := p.execCommand(context.Background(), run, commandJob{Command: "yes 0123456789 | head -c 3000000; echo THE-END", Dir: dir})
	if o.State != "done" {
		t.Fatalf("outcome = %+v", o)
	}
	run.out.mu.Lock()
	held := len(run.out.raw)
	run.out.mu.Unlock()
	if held > logPending {
		t.Errorf("held %d bytes", held)
	}
	res := o.Result.(map[string]any)
	if res["truncated"] != true || !strings.Contains(res["tail"].(string), "THE-END") {
		t.Errorf("result = %v", res)
	}
}

// A job's environment comes from an allowlist (WP-418): the runner's SSH
// agent, desktop bus, forge tokens and Waypoint token stay behind; a
// variable the runner passes with --env goes; API keys go only when the job
// keeps them.
func TestCommandJobEnvironment(t *testing.T) {
	dir := t.TempDir()
	p := newTestProc(t, dir)
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
	t.Setenv("OPENAI_API_KEY", "sk-other")
	t.Setenv("LLM_GATEWAY_API_KEY", "sk-gw")
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")
	t.Setenv("SSH_AUTH_SOCK", "/run/agent.sock")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/bus")
	t.Setenv("FORGEJO_TOKEN", "forge-secret")
	t.Setenv("LC_TIME", "C")
	t.Setenv("KEEP_ME", "yes")
	passTestEnv(t, "KEEP_ME")
	show := `echo "a=$ANTHROPIC_API_KEY o=$OPENAI_API_KEY g=$LLM_GATEWAY_API_KEY t=$WAYPOINT_TOKEN s=$SSH_AUTH_SOCK d=$DBUS_SESSION_BUS_ADDRESS f=$FORGEJO_TOKEN l=$LC_TIME k=$KEEP_ME j=$JOB_VAR"`
	run := newRun(time.Minute)
	p.execCommand(context.Background(), run, commandJob{Command: show, Dir: dir, Env: map[string]string{"JOB_VAR": "1"}})
	if got := strings.TrimSpace(run.out.text()); got != "a= o= g= t= s= d= f= l=C k=yes j=1" {
		t.Errorf("env = %q", got)
	}
	run = newRun(time.Minute)
	p.execCommand(context.Background(), run, commandJob{Command: show, Dir: dir, KeepKeys: true})
	if got := strings.TrimSpace(run.out.text()); got != "a=sk-secret o=sk-other g=sk-gw t= s= d= f= l=C k=yes j=" {
		t.Errorf("env with keep_api_keys = %q (the runner's own token never goes)", got)
	}
}

func TestRunnerEnvFlag(t *testing.T) {
	t.Cleanup(func() { clear(runnerEnvPass) })
	if err := passJobEnv([]string{"waypoint_token"}); err == nil {
		t.Error("--env passed the runner's token")
	}
	if err := passJobEnv([]string{"A=B"}); err == nil {
		t.Error("--env took a value")
	}
	if err := passJobEnv([]string{"aws_profile", "none"}); err != nil || !runnerEnvPass["AWS_PROFILE"] {
		t.Errorf("--env aws_profile: %v %v", err, runnerEnvPass)
	}
	if w := runnerArgs(runnerOpts{Env: []string{"AWS_PROFILE"}}); strings.Join(w, " ") != "runner --env AWS_PROFILE" {
		t.Errorf("install args = %v", w)
	}
	if r := parseRunnerArgs([]string{"wp", "runner", "--env", "AWS_PROFILE", "--env=GH_HOST"}); r == nil || strings.Join(r.Env, ",") != "AWS_PROFILE,GH_HOST" {
		t.Errorf("parsed = %+v", r)
	}
}

func TestJobsStayInTheAllowedDirectories(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "proj")
	outside := filepath.Join(root, "secret")
	for _, d := range []string{allowed, outside, filepath.Join(allowed, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(allowed, "link")); err != nil {
		t.Fatal(err)
	}
	p := newTestProc(t, allowed)
	for name, dir := range map[string]string{
		"outside":            outside,
		"sibling by prefix":  allowed + "-x",
		"dot dot":            filepath.Join(allowed, "sub", "..", "..", "secret"),
		"symlink out":        filepath.Join(allowed, "link"),
		"relative":           "proj",
		"missing":            filepath.Join(allowed, "nope"),
		"parent of allowed":  root,
		"through a symlink2": filepath.Join(allowed, "link", "."),
	} {
		o := p.execCommand(context.Background(), newRun(time.Minute), commandJob{Command: "touch pwned", Dir: dir})
		if o.State != "failed" {
			t.Errorf("%s: ran (%+v)", name, o)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
		t.Error("a command ran outside the allowed directories")
	}
	if o := p.execCommand(context.Background(), newRun(time.Minute), commandJob{Command: "true", Dir: filepath.Join(allowed, "sub")}); o.State != "done" {
		t.Errorf("a sub directory should work: %+v", o)
	}
	none := newTestProc(t)
	if o := none.execCommand(context.Background(), newRun(time.Minute), commandJob{Command: "true", Dir: allowed}); o.State != "failed" || !strings.Contains(o.Error, "allows no directories") {
		t.Errorf("a runner with no --allow: %+v", o)
	}
}

func TestParseAllowed(t *testing.T) {
	d := t.TempDir()
	got, err := parseAllowed([]string{d})
	real, _ := filepath.EvalSymlinks(d)
	if err != nil || len(got) != 1 || got[0] != real {
		t.Errorf("parseAllowed = %v %v", got, err)
	}
	if _, err := parseAllowed([]string{filepath.Join(d, "missing")}); err == nil {
		t.Error("accepted a missing directory")
	}
	if _, err := parseAllowed([]string{"/"}); err == nil {
		t.Error("accepted the root")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, err := parseAllowed([]string{"~"}); err != nil || len(got) != 1 {
		t.Errorf("~ = %v %v", got, err)
	}
}

func newGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "Repo Owner")
	run("config", "user.email", "owner@example.com")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "b.txt"), []byte("bee\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	return dir
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func blob(t *testing.T, dir, path string) string { return gitOut(t, dir, "rev-parse", "HEAD:"+path) }

func TestApplyJobWritesStagesAndCommits(t *testing.T) {
	repo := newGitRepo(t)
	p := newTestProc(t, repo)
	run := newRun(time.Minute)
	o := p.execApply(context.Background(), run, applyJob{Dir: repo, Commit: "Change a, add c, delete b", Files: []fileChange{
		{Path: "a.txt", BaseSHA: blob(t, repo, "a.txt"), Content: "uno\n"},
		{Path: "docs/c.txt", Content: "new\n"},
		{Path: "src/b.txt", BaseSHA: blob(t, repo, "src/b.txt"), Delete: true},
	}})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog: %s", o, run.out.text())
	}
	res := o.Result.(map[string]any)
	sha, _ := res["commit"].(string)
	if sha == "" || sha != gitOut(t, repo, "rev-parse", "HEAD") {
		t.Errorf("result = %v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(b) != "uno\n" {
		t.Errorf("a.txt = %q", b)
	}
	if _, err := os.Stat(filepath.Join(repo, "src", "b.txt")); err == nil {
		t.Error("b.txt still there")
	}
	if got := gitOut(t, repo, "log", "-1", "--format=%an <%ae>|%s"); got != "Repo Owner <owner@example.com>|Change a, add c, delete b" {
		t.Errorf("commit = %q (author comes from the repo's git config)", got)
	}
	if got := gitOut(t, repo, "status", "--porcelain"); got != "" {
		t.Errorf("work tree not clean: %q", got)
	}
	o = p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: repo, Files: []fileChange{{Path: "a.txt", BaseSHA: "0000000000000000000000000000000000000000", Content: "uno\n"}}})
	if o.State != "done" {
		t.Errorf("re-apply = %+v", o)
	}
	head := gitOut(t, repo, "rev-parse", "HEAD")
	o = p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: repo, Commit: "Change a again", Files: []fileChange{{Path: "a.txt", BaseSHA: blob(t, repo, "a.txt"), Content: "uno\n"}}})
	if o.State != "done" || gitOut(t, repo, "rev-parse", "HEAD") != head {
		t.Errorf("re-apply with a commit = %+v", o)
	}
}

func TestAgentJobRefusesRefsGitWouldTakeForOptions(t *testing.T) {
	p := newTestProc(t)
	remote := newGitRepo(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	for name, in := range map[string]agentJob{
		"base":              {Base: "--upload-pack=touch " + marker},
		"branch":            {Branch: "-x"},
		"branch with ..":    {Branch: "a..b"},
		"branch with ~":     {Branch: "a~b"},
		"branch with .lock": {Branch: "a.lock"},
	} {
		in.CLI, in.Prompt, in.Repo = "claude", "x", remote
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", in)
		if o.State != "failed" || !strings.Contains(o.Error, "valid git") {
			t.Errorf("%s: %+v", name, o)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("an option in a ref reached git")
	}
}

func TestCancelledCommandSettlesItsDelayedKill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cmd := procCommand(ctx, "sleep", "30")
	if err := runProc(cmd); err == nil {
		t.Fatal("sleep 30 ended by itself")
	}
	left := 0
	killTimers.Range(func(k, _ any) bool {
		if k == cmd {
			left++
		}
		return true
	})
	if left != 0 {
		t.Error("the SIGKILL timer outlived the process, to land on a reused pid")
	}
}

func TestSchtasksCommandQuotesPathsWithSpaces(t *testing.T) {
	got := schtasksCommand(`C:\Program Files\wp\wp.exe`, []string{"runner", "--dir", `C:\My Projects`})
	want := `\"C:\Program Files\wp\wp.exe\" runner --dir \"C:\My Projects\"`
	if got != want {
		t.Errorf("got %s", got)
	}
}

func TestApplyJobRefusesWhenAFileChanged(t *testing.T) {
	repo := newGitRepo(t)
	p := newTestProc(t, repo)
	base := blob(t, repo, "a.txt")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("edited meanwhile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: repo, Commit: "x", Files: []fileChange{
		{Path: "src/b.txt", BaseSHA: blob(t, repo, "src/b.txt"), Content: "bee two\n"},
		{Path: "a.txt", BaseSHA: base, Content: "uno\n"},
		{Path: "src/b.txt.new", Content: "x"},
		{Path: "a.txt.orig", BaseSHA: base, Content: "missing base file"},
	}})
	if o.State != "failed" || !strings.Contains(o.Error, "a.txt (changed)") || !strings.Contains(o.Error, "nothing was written") {
		t.Fatalf("outcome = %+v", o)
	}
	conflicts := o.Result.(map[string]any)["conflicts"].([]applyConflict)
	if len(conflicts) != 2 || conflicts[0].Path != "a.txt" || conflicts[1].Reason != "was deleted" {
		t.Errorf("conflicts = %+v", conflicts)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "src", "b.txt")); string(b) != "bee\n" {
		t.Errorf("b.txt was written: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(b) != "edited meanwhile\n" {
		t.Errorf("a.txt = %q", b)
	}
	if _, err := os.Stat(filepath.Join(repo, "src", "b.txt.new")); err == nil {
		t.Error("a new file was written")
	}
	o = p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: repo, Files: []fileChange{{Path: "src/b.txt", Content: "overwrite"}}})
	if o.State != "failed" || !strings.Contains(o.Error, "exists already") {
		t.Errorf("new over existing = %+v", o)
	}
}

func TestApplyJobRefusesPathsOutsideTheDirectory(t *testing.T) {
	root := t.TempDir()
	repo := newGitRepoIn(t, filepath.Join(root, "repo"))
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "target.txt"), filepath.Join(repo, "filelink")); err != nil {
		t.Fatal(err)
	}
	p := newTestProc(t, repo)
	for name, path := range map[string]string{
		"parent":        "../outside/x.txt",
		"deep parent":   "src/../../outside/x.txt",
		"absolute":      filepath.Join(outside, "x.txt"),
		"git dir":       ".git/hooks/pre-commit",
		"through link":  "escape/x.txt",
		"onto a link":   "filelink",
		"empty segment": "src//x.txt",
		"backslash":     `src\x.txt`,
	} {
		o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: repo, Files: []fileChange{{Path: path, Content: "pwned"}}})
		if o.State != "failed" {
			t.Errorf("%s: applied (%+v)", name, o)
		}
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Errorf("files appeared outside: %v", entries)
	}
	other := newGitRepo(t)
	if o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: other, Files: []fileChange{{Path: "z.txt", Content: "z"}}}); o.State != "failed" {
		t.Errorf("applied in a directory the runner doesn't allow: %+v", o)
	}
}

// A request for a file outside any repo (WP-115) arrives as an apply job in
// the file's own directory: a plain directory the runner allows. The same
// rules hold: the base is checked, nothing is committed, a directory that
// isn't allowed is refused, and the job can't reach beyond its named file.
func TestApplyJobInAPlainAllowedDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("# Org\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, base := outsideBase(filepath.Join(dir, "CLAUDE.md"))
	p := newTestProc(t, dir)
	o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: dir, Files: []fileChange{{Path: "CLAUDE.md", BaseSHA: base, Content: "# Org\nbe nice\n"}}})
	if o.State != "done" {
		t.Fatalf("apply: %+v", o)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "CLAUDE.md")); string(b) != "# Org\nbe nice\n" {
		t.Errorf("file: %q", b)
	}
	o = p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: dir, Files: []fileChange{{Path: "CLAUDE.md", BaseSHA: base, Content: "other\n"}}})
	if o.State != "failed" {
		t.Errorf("stale base applied: %+v", o)
	}
	elsewhere := t.TempDir()
	if o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: elsewhere, Files: []fileChange{{Path: "x.md", Content: "x"}}}); o.State != "failed" {
		t.Errorf("applied in a directory the runner doesn't allow: %+v", o)
	}
	if o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: dir, Files: []fileChange{{Path: "../x.md", Content: "x"}}}); o.State != "failed" {
		t.Errorf("escaped the directory: %+v", o)
	}
}

func newGitRepoIn(t *testing.T, dir string) string {
	t.Helper()
	made := newGitRepo(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(made, dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestApplyJobWontSweepUpStagedWork(t *testing.T) {
	repo := newGitRepo(t)
	p := newTestProc(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "mine.txt"), []byte("wip"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", "mine.txt")
	o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: repo, Commit: "x", Files: []fileChange{{Path: "n.txt", Content: "n"}}})
	if o.State != "failed" || !strings.Contains(o.Error, "staged") {
		t.Errorf("outcome = %+v", o)
	}
	if _, err := os.Stat(filepath.Join(repo, "n.txt")); err == nil {
		t.Error("wrote anyway")
	}
}

func TestApplyJobPushes(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitOut(t, t.TempDir(), "init", "-q", "--bare", "-b", "main", remote)
	repo := newGitRepo(t)
	gitOut(t, repo, "remote", "add", "origin", remote)
	gitOut(t, repo, "push", "-q", "-u", "origin", "main")
	p := newTestProc(t, repo)
	o := p.execApply(context.Background(), newRun(time.Minute), applyJob{Dir: repo, Commit: "add d", Push: true, Files: []fileChange{{Path: "d.txt", Content: "d"}}})
	if o.State != "done" || o.Result.(map[string]any)["pushed"] != true {
		t.Fatalf("outcome = %+v", o)
	}
	if got := gitOut(t, remote, "log", "-1", "--format=%s", "main"); got != "add d" {
		t.Errorf("remote head = %q", got)
	}
}

const fakeClaude = `#!/bin/sh
# A stand-in for claude: records how it was run, edits the checkout, answers.
out="$FAKE_OUT"
echo "$@" > "$out/args"
cat > "$out/stdin"
env | grep -c '^ANTHROPIC_API_KEY=' > "$out/key" || true
env | grep '^WAYPOINT_TOKEN=' > "$out/token" || true
pwd > "$out/cwd"
case "$*" in
  *--allowedTools*) ;;
  *) echo "made by claude" > made-by-claude.txt ;;
esac
printf '%s\n' '{"type":"system","subtype":"init","session_id":"s1"}'
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"Writing the file"},{"type":"tool_use","name":"Write","input":{"file_path":"made-by-claude.txt"}}]}}'
printf '%s\n' '{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"All done: wrote the file","structured_output":{"verdict":"fine"},"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000},"total_cost_usd":0.0123}'
`

// fakeCLI puts a script called name on PATH and returns the directory it
// records into.
func fakeCLI(t *testing.T, name, script string) string {
	t.Helper()
	bin := t.TempDir()
	rec := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil { // #nosec G306 -- a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_OUT", rec)
	passTestEnv(t, "FAKE_OUT")
	return rec
}

// passTestEnv lets jobs see a test's variable, as a runner started with
// --env NAME does (WP-418).
func passTestEnv(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if runnerEnvPass[n] {
			continue
		}
		runnerEnvPass[n] = true
		t.Cleanup(func() { delete(runnerEnvPass, n) })
	}
}

func TestAgentJobWithClaude(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaude)
	t.Setenv("ANTHROPIC_API_KEY", "sk-must-not-reach-claude")
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Model: "sonnet", Prompt: "Add a file.", Repo: remote, Branch: "agent/add-file", Push: true,
		JSONSchema: `{"type":"object"}`, CommitMessage: "Add the file",
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	res := o.Result.(map[string]any)
	if res["answer"] != "All done: wrote the file" || res["branch"] != "agent/add-file" || res["pushed"] != true {
		t.Errorf("result = %v", res)
	}
	commits := res["commits"].([]string)
	if len(commits) != 1 || res["commit"] != commits[0] {
		t.Errorf("commits = %v", commits)
	}
	if d, _ := res["diff"].(string); !strings.Contains(d, "+made by claude") {
		t.Errorf("diff = %q", d)
	}
	if string(res["structured"].(json.RawMessage)) != `{"verdict":"fine"}` {
		t.Errorf("structured = %s", res["structured"])
	}
	tok := res["tokens"].(tokenUse)
	if tok.Input != 110 || tok.Output != 5 || tok.CacheRead != 1000 || tok.CostUSD != 0.0123 {
		t.Errorf("tokens = %+v", tok)
	}
	args, _ := os.ReadFile(filepath.Join(rec, "args"))
	const wantSettings = `{"autoCompactWindow":500000,"autoMemoryEnabled":false,"modelSettings":{"claude-haiku-5-5":{"autoCompactWindow":100000}},"permissions":{"deny":["Artifact","Workflow","AskUserQuestion","ScheduleWakeup"]}}`
	for _, want := range []string{"-p", "--output-format stream-json", "--model sonnet", "--json-schema", "--tools " + claudeEditTools, "--permission-mode acceptEdits", "--setting-sources user", "--strict-mcp-config", "--disable-slash-commands", "--settings " + wantSettings} {
		if !strings.Contains(string(args), want) {
			t.Errorf("claude was run with %q, missing %q", args, want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(rec, "stdin")); string(b) != "Add a file." {
		t.Errorf("prompt on stdin = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(rec, "key")); strings.TrimSpace(string(b)) != "0" {
		t.Error("ANTHROPIC_API_KEY reached claude")
	}
	if got := gitOut(t, remote, "log", "-1", "--format=%s", "agent/add-file"); got != "Add the file" {
		t.Errorf("pushed commit = %q", got)
	}
	if got := gitOut(t, remote, "show", "agent/add-file:made-by-claude.txt"); got != "made by claude" {
		t.Errorf("pushed file = %q", got)
	}
	if l := run.out.text(); !strings.Contains(l, "Writing the file") || !strings.Contains(l, "→ Write made-by-claude.txt") || strings.Contains(l, "tool_result") {
		t.Errorf("log = %q", l)
	}
	if left, _ := os.ReadDir(filepath.Join(p.cacheDir(), "work")); len(left) != 0 {
		t.Errorf("work trees left: %v", left)
	}
	if _, err := os.Stat(filepath.Join(p.cacheDir(), "local")); err != nil {
		t.Errorf("no cached clone: %v", err)
	}
}

func TestReviewJobIsReadOnly(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaude)
	remote := newGitRepo(t)
	p := newTestProc(t)
	o := p.execAgent(context.Background(), newRun(time.Minute), "review", agentJob{CLI: "claude", Prompt: "Review it.", Repo: remote, Branch: "x", Push: true, JSONSchema: `{"type":"object"}`})
	if o.State != "done" {
		t.Fatalf("outcome = %+v", o)
	}
	res := o.Result.(map[string]any)
	if len(res["commits"].([]string)) != 0 || res["pushed"] != nil || res["branch"] != nil {
		t.Errorf("a review changed something: %v", res)
	}
	args, _ := os.ReadFile(filepath.Join(rec, "args"))
	if !strings.Contains(string(args), "--tools Read,Grep,Glob --permission-mode dontAsk --allowedTools Read(//") || strings.Contains(string(args), "acceptEdits") {
		t.Errorf("review args = %s", args)
	}
	if got := gitOut(t, remote, "branch", "--list", "x"); got != "" {
		t.Errorf("branch pushed: %q", got)
	}
}

// WP-2862: a review job carrying ReviewDiff writes `.waypoint-review/`
// (files.txt, change.diff, and diff/<path>.diff) inside the confined checkout
// so a single agentic review session can read arbitrarily large PR diffs, and
// runnerFeatureList advertises core.FeatureReviewDiff.
func TestReviewJobWritesReviewDiffIntoCheckout(t *testing.T) {
	if !slices.Contains(runnerFeatureList(), core.FeatureReviewDiff) {
		t.Fatalf("runnerFeatureList missing %q: %v", core.FeatureReviewDiff, runnerFeatureList())
	}
	remote := newGitRepo(t)
	p := newTestProc(t)
	fakeCLI(t, "claude", `#!/bin/sh
cat >/dev/null
if [ ! -f .waypoint-review/files.txt ] || [ ! -f .waypoint-review/change.diff ] || [ ! -f .waypoint-review/diff/pkg/foo.go.diff ]; then
  echo '{"type":"result","subtype":"error","is_error":true,"result":"missing .waypoint-review files"}'
  exit 1
fi
grep -q '+ 2| func Foo()' .waypoint-review/diff/pkg/foo.go.diff || {
  echo '{"type":"result","subtype":"error","is_error":true,"result":"diff content mismatch"}'
  exit 1
}
echo '{"type":"result","subtype":"success","is_error":false,"result":"ok","structured_output":{"findings":[]}}'
`)
	o := p.execAgent(context.Background(), newRun(time.Minute), "review", agentJob{
		CLI:        "claude",
		Prompt:     "Review full PR.",
		Repo:       remote,
		JSONSchema: `{"type":"object"}`,
		ReviewDiff: []reviewDiffFile{
			{Path: "pkg/foo.go", Diff: "diff --git a/pkg/foo.go b/pkg/foo.go\n@@ -1,1 +1,2 @@\n+ 2| func Foo() {}\n"},
			{Path: "pkg/bar.go", Diff: "diff --git a/pkg/bar.go b/pkg/bar.go\n@@ -1,1 +1,2 @@\n+ 2| func Bar() {}\n"},
		},
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v, want done", o)
	}

	// Hostile traversal and newline paths are rejected without escaping the checkout.
	for _, badPath := range []string{"../escape.go", "pkg/a.go\nb.go"} {
		bad := p.execAgent(context.Background(), newRun(time.Minute), "review", agentJob{
			CLI:    "claude",
			Prompt: "Review full PR.",
			Repo:   remote,
			ReviewDiff: []reviewDiffFile{
				{Path: badPath, Diff: "+ 1| bad\n"},
			},
		})
		if bad.State != "failed" || !strings.Contains(bad.Error, "safe repository path") {
			t.Fatalf("bad path %q ReviewDiff outcome = %+v, want failed", badPath, bad)
		}
	}

	// Per-file write failure (NAME_MAX > 255 bytes after ".diff") falls back
	// cleanly to change.diff + files.txt and tells the model in the prompt.
	fakeCLI(t, "claude", `#!/bin/sh
prompt=$(cat)
if [ ! -f .waypoint-review/files.txt ] || [ ! -f .waypoint-review/change.diff ] || [ -d .waypoint-review/diff ]; then
  echo '{"type":"result","subtype":"error","is_error":true,"result":"unexpected .waypoint-review layout on perFile fallback"}'
  exit 1
fi
echo "$prompt" | grep -q "per-file diff files under .waypoint-review/diff/ could not be written" || {
  echo '{"type":"result","subtype":"error","is_error":true,"result":"missing perFile fallback prompt note"}'
  exit 1
}
echo '{"type":"result","subtype":"success","is_error":false,"result":"ok","structured_output":{"findings":[]}}'
`)
	longName := "pkg/" + strings.Repeat("a", 252) + ".go"
	fb := p.execAgent(context.Background(), newRun(time.Minute), "review", agentJob{
		CLI:        "claude",
		Prompt:     "Review full PR.",
		Repo:       remote,
		JSONSchema: `{"type":"object"}`,
		ReviewDiff: []reviewDiffFile{
			{Path: longName, Diff: "+ 1| long\n"},
		},
	})
	if fb.State != "done" {
		t.Fatalf("perFile fallback outcome = %+v, want done", fb)
	}
}

func TestAgentJobFailures(t *testing.T) {
	p := newTestProc(t)
	remote := newGitRepo(t)
	gitPath, _ := exec.LookPath("git")
	t.Setenv("PATH", t.TempDir()+string(os.PathListSeparator)+filepath.Dir(gitPath))
	if o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "claude", Prompt: "x", Repo: remote}); o.State != "failed" || !strings.Contains(o.Error, "isn't installed") {
		t.Errorf("not installed: %+v", o)
	}
	fakeCLI(t, "claude", fakeClaude)
	no := false
	p.clis = []runnerCLI{{Name: "claude", SignedIn: &no}}
	if o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "claude", Prompt: "x", Repo: remote}); o.State != "failed" || !strings.Contains(o.Error, "claude auth login") {
		t.Errorf("signed out: %+v", o)
	}
	p.clis = nil
	prod := newTestProc(t)
	prod.opts.AllowLocalRepos = false
	for _, repo := range []string{"ext::sh -c touch /tmp/pwned", "--upload-pack=x", remote, "file:///etc"} {
		if o := prod.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "claude", Prompt: "x", Repo: repo}); o.State != "failed" {
			t.Errorf("cloned %q: %+v", repo, o)
		}
	}
	if o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "claude", Prompt: "x", Repo: remote, Base: "no-such-branch"}); o.State != "failed" || !strings.Contains(o.Error, "no-such-branch") {
		t.Errorf("missing base: %+v", o)
	}
}

func TestAgentJobStartsFromTheBaseRef(t *testing.T) {
	fakeCLI(t, "claude", fakeClaude)
	remote := newGitRepo(t)
	gitOut(t, remote, "checkout", "-q", "-b", "feature")
	if err := os.WriteFile(filepath.Join(remote, "feature.txt"), []byte("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "feature work")
	gitOut(t, remote, "checkout", "-q", "main")
	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "review", agentJob{CLI: "claude", Prompt: "look", Repo: remote, Base: "feature"})
	if o.State != "done" {
		t.Fatalf("outcome = %+v", o)
	}
	if o.Result.(map[string]any)["base"] != gitOut(t, remote, "rev-parse", "feature") {
		t.Errorf("base = %v", o.Result.(map[string]any)["base"])
	}
	if err := os.WriteFile(filepath.Join(remote, "later.txt"), []byte("l"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "later")
	run2 := newRun(time.Minute)
	o = p.execAgent(context.Background(), run2, "review", agentJob{CLI: "claude", Prompt: "look", Repo: remote})
	if o.State != "done" || o.Result.(map[string]any)["base"] != gitOut(t, remote, "rev-parse", "main") {
		t.Fatalf("second job = %+v", o)
	}
	if strings.Contains(run2.out.text(), "Cloning") {
		t.Errorf("cloned again: %s", run2.out.text())
	}
}

// OpenCode Zen's "Free usage limit reached" prints no event: opencode waits
// silently, so the runner reads its log on standard error and stops it at
// once, saying why, instead of at the job's time limit (WP-861).
func TestOpencodeStopsOnSpentModel(t *testing.T) {
	remote := newGitRepo(t)
	p := newTestProc(t)
	fakeCLI(t, "opencode", `#!/bin/sh
case "$*" in *"--help"*) echo "  --print-logs  print logs to stderr"; echo "  --format  format: default or json"; exit 0;; esac
echo "$@" > "$FAKE_OUT/args"
echo 'timestamp=2026-11-10T21:23:20.903Z level=ERROR run=5db2b547 message="stream error" providerID=opencode modelID=deepseek-v4.1-flash-free small=true agent=title mode=primary error.error="AI_RetryError: Failed after 3 attempts. Last error: Free usage limit reached."' >&2
echo 'timestamp=2026-11-10T21:23:16.360Z level=ERROR run=5db2b547 message="stream error" providerID=opencode modelID=deepseek-v4.1-flash-free small=false agent=plan mode=primary error.error="AI_APICallError: Free usage limit reached. Free models work in OpenCode (https://opencode.ai); subscribe to OpenCode Go to keep going: https://opencode.ai/go"' >&2
exec sleep 60
`)
	run := newRun(time.Minute)
	start := time.Now()
	o := p.execAgent(context.Background(), run, "audit", agentJob{CLI: "opencode", Model: "openrouter/deepseek/deepseek-v4.1-flash", Prompt: "Audit", Repo: remote})
	if o.State != "failed" || !strings.Contains(o.Error, "Free usage limit reached. Free models work in OpenCode") || strings.Contains(o.Error, "timed out") {
		t.Fatalf("opencode = %+v\n%s", o, run.out.text())
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("stopped after %s, not at once", d)
	}
	if a, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_OUT"), "args")); !strings.Contains(string(a), "--print-logs --log-level WARN") {
		t.Errorf("opencode args = %s", a)
	}
}

func TestOpencodeOutOfUsage(t *testing.T) {
	for line, want := range map[string]bool{
		`level=ERROR message="stream error" small=false error.error="AI_APICallError: Free usage limit reached. Subscribe."`: true,
		`level=ERROR message="stream error" small=true error.error="AI_RetryError: Free usage limit reached."`:               false,
		`level=ERROR message="stream error" small=false error.error="AI_APICallError: 429 Too Many Requests"`:                false,
		`level=WARN message="stream error" small=false error.error="quota exceeded"`:                                         false,
		`level=ERROR message="stream error" small=false error.error="You exceeded your current quota"`:                       true,
	} {
		if got := opencodeOutOfUsage([]byte(line)) != nil; got != want {
			t.Errorf("opencodeOutOfUsage(%s) = %v, want %v", line, got, want)
		}
	}
}

func TestOpencodeAndCodexOutput(t *testing.T) {
	remote := newGitRepo(t)
	p := newTestProc(t)

	fakeCLI(t, "opencode", `#!/bin/sh
case "$*" in *"--help"*) echo "  --format  format: default or json"; exit 0;; esac
cat > "$FAKE_OUT/stdin"
echo "$@" > "$FAKE_OUT/args"
echo '{"type":"step_start"}'
echo '{"type":"text","part":{"text":"Looking around"}}'
echo '{"type":"tool_use","part":{"tool":"read","state":{"input":{"filePath":"a.txt"}}}}'
echo '{"type":"text","part":{"text":"The answer is {\"ok\":true}"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":7,"output":3,"cache":{"read":2}},"cost":0}}'
`)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{CLI: "opencode", Model: "openrouter/muse/muse-spark-1.3", Prompt: "Hello", Repo: remote, ReadOnly: true})
	if o.State != "done" {
		t.Fatalf("opencode = %+v\n%s", o, run.out.text())
	}
	res := o.Result.(map[string]any)
	if res["answer"] != `The answer is {"ok":true}` || res["tokens"].(tokenUse).Input != 7 {
		t.Errorf("result = %v", res)
	}
	rec := os.Getenv("FAKE_OUT")
	if a, _ := os.ReadFile(filepath.Join(rec, "args")); !strings.Contains(string(a), "--model openrouter/muse/muse-spark-1.3 --agent plan --format json") || !strings.Contains(string(a), "run --dir ") {
		t.Errorf("opencode args = %s", a)
	}

	fakeCLI(t, "codex", `#!/bin/sh
cat > "$FAKE_OUT/stdin"
echo "$@" > "$FAKE_OUT/args"
env > "$FAKE_OUT/env"
echo '{"type":"item.completed","item":{"type":"command_execution","command":"ls"}}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"n\":1}"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":50,"cached_input_tokens":40,"output_tokens":9}}'
`)
	p2 := newTestProc(t)
	o = p2.execAgent(context.Background(), newRun(time.Minute), "review", agentJob{CLI: "codex", Prompt: "Review", Repo: remote, Unreported: true, JSONSchema: `{"type":"object"}`})
	if o.State != "done" {
		t.Fatalf("codex = %+v", o)
	}
	res = o.Result.(map[string]any)
	if res["answer"] != `{"n":1}` || string(res["structured"].(json.RawMessage)) != `{"n":1}` || res["tokens"].(tokenUse).Input != 10 || res["tokens"].(tokenUse).CacheRead != 40 {
		t.Errorf("codex result = %v", res)
	}
	rec = os.Getenv("FAKE_OUT")
	if a, _ := os.ReadFile(filepath.Join(rec, "args")); !strings.Contains(string(a), "exec --json") || !strings.Contains(string(a), "--sandbox read-only") || !strings.Contains(string(a), "--output-schema") {
		t.Errorf("codex args = %s", a)
	}
	if e, _ := os.ReadFile(filepath.Join(rec, "env")); !strings.Contains(string(e), runnerJobEnv+"=1\n") {
		t.Errorf("codex child missing %s=1 in env:\n%s", runnerJobEnv, e)
	}
	if e, _ := os.ReadFile(filepath.Join(rec, "env")); !strings.Contains(string(e), runnerReadJobEnv+"=1\n") {
		t.Errorf("read-only codex child missing %s=1 in env:\n%s", runnerReadJobEnv, e)
	}
	if e, _ := os.ReadFile(filepath.Join(rec, "env")); !strings.Contains(string(e), runnerUnreportedEnv+"=1\n") {
		t.Errorf("unreported codex child missing %s=1 in env:\n%s", runnerUnreportedEnv, e)
	}
}

func TestCursorOutput(t *testing.T) {
	remote := newGitRepo(t)
	if err := os.MkdirAll(filepath.Join(remote, ".cursor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, ".cursor", "cli.json"), []byte(`{"permissions":{"allow":["Shell(*)"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "cursor config")
	fakeCLI(t, "cursor-agent", `#!/bin/sh
echo "$@" > "$FAKE_OUT/args"
cp .cursor/cli.json "$FAKE_OUT/cli.json"
echo '{"type":"result","subtype":"success","is_error":false,"result":"### 1. A finding","session_id":"s1","usage":{"inputTokens":120,"outputTokens":30,"cacheReadTokens":900,"cacheWriteTokens":80}}'
`)
	p := newTestProc(t)
	o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: remote, ReadOnly: true})
	if o.State != "done" {
		t.Fatalf("cursor = %+v", o)
	}
	res := o.Result.(map[string]any)
	if tk := res["tokens"].(tokenUse); res["answer"] != "### 1. A finding" || tk.Input != 200 || tk.Output != 30 || tk.CacheRead != 900 {
		t.Errorf("cursor result = %v", res)
	}
	a, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_OUT"), "args"))
	if !strings.Contains(string(a), "-p --output-format stream-json --trust --model grok-4.7-high --mode ask -- Audit") || strings.Contains(string(a), "--force") {
		t.Errorf("cursor args = %s", a)
	}
	c, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_OUT"), "cli.json"))
	if !strings.Contains(string(c), `"Shell(*)"`) || !strings.Contains(string(c), `"deny":[`) {
		t.Errorf("cursor tool rules do not deny Shell: %s", c)
	}

	fakeCLI(t, "cursor-agent", `#!/bin/sh
echo "$@" > "$FAKE_OUT/args"
cp .cursor/cli.json "$FAKE_OUT/cli.json"
echo '{"type":"result","subtype":"error","is_error":true,"result":"You have hit your usage limit"}'
`)
	p2 := newTestProc(t)
	o = p2.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "cursor", Prompt: "Fix it", Repo: remote, Permission: "edit"})
	if o.State != "failed" || !strings.Contains(o.Error, "usage limit") {
		t.Errorf("cursor error = %+v", o)
	}
	if a, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_OUT"), "args")); !strings.Contains(string(a), "--trust --force -- Fix it") {
		t.Errorf("cursor edit args = %s", a)
	}
	if c, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_OUT"), "cli.json")); string(c) != `{"permissions":{"allow":["Shell(*)"]}}` {
		t.Errorf("edit job changed the repository Cursor config: %s", c)
	}
}

func TestLogSinkBatchesAndKeepsOffsets(t *testing.T) {
	l := newLogSink()
	_, _ = l.Write([]byte("héllo "))
	_, _ = l.Write([]byte{0xe2, 0x82})
	off, text, n, _ := l.chunk()
	if off != 0 || text != "héllo " || n != 7 {
		t.Errorf("first chunk = %d %q %d (the half character waits)", off, text, n)
	}
	l.acked(n, text, false)
	_, _ = l.Write([]byte{0xac, 'x', 0xff, 'y'})
	l.close()
	off, text, n, last := l.chunk()
	if off != int64(len("héllo ")) || text != "€x\uFFFDy" || !last {
		t.Errorf("second chunk = %d %q %d %v", off, text, n, last)
	}
	l.acked(n, text, false)
	if l.sent != int64(len("héllo €x\uFFFDy")) {
		t.Errorf("sent = %d", l.sent)
	}
}

func TestRunnerServiceFiles(t *testing.T) {
	o := runnerOpts{Name: "my laptop", Labels: []string{"gpu"}, Allow: []string{"/home/me/my projects", "/srv/ci"}, MaxJobs: 2}
	args := runnerArgs(o)
	unit := systemdUnit("/home/me/.local/bin/wp", args, map[string]string{"PATH": "/home/me/.local/bin:/usr/bin", "WAYPOINT_CONFIG_DIR": ""}, "https://wp.example.com")
	for _, want := range []string{
		`ExecStart=/home/me/.local/bin/wp runner --name "my laptop" --label gpu --allow "/home/me/my projects" --allow /srv/ci --max-jobs 2`,
		`Environment=PATH=/home/me/.local/bin:/usr/bin`, "Restart=on-failure", "WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "WAYPOINT_CONFIG_DIR") {
		t.Error("empty config dir written")
	}
	plist := launchdPlist("/usr/local/bin/wp", []string{"runner", "--name", "a&b"}, map[string]string{"PATH": "/usr/bin"}, "/tmp/log")
	for _, want := range []string{"<string>/usr/local/bin/wp</string>", "<string>a&amp;b</string>", "<key>SuccessfulExit</key><false/>", "<key>PATH</key><string>/usr/bin</string>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}
	if systemdQuote(`a"b%c$d`) != `"a\"b%%c$$d"` {
		t.Errorf("quote = %s", systemdQuote(`a"b%c$d`))
	}
}

func TestInstallWritesTheUnitAndStartsIt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd is Linux")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("no systemctl")
	}
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_RUNTIME_DIR", cfg)
	var calls []string
	old, oldWait := sysRun, onlineWait
	sysRun = func(name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == "loginctl" {
			return "Linger=no", nil
		}
		return "", nil
	}
	onlineWait = 0
	defer func() { sysRun, onlineWait = old, oldWait }()
	var out bytes.Buffer
	c := &cli{out: &out}
	t.Setenv("WAYPOINT_SERVER", "http://127.0.0.1:1")
	if err := installSystemd(c, "/usr/local/bin/wp", runnerOpts{Name: "box", MaxJobs: 1, Allow: []string{"/srv"}}, map[string]string{"PATH": "/usr/bin"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(cfg, "systemd", "user", unitName))
	if err != nil || !strings.Contains(string(b), "ExecStart=/usr/local/bin/wp runner --name box --allow /srv") {
		t.Errorf("unit = %s (%v)", b, err)
	}
	want := []string{"systemctl --user daemon-reload", "systemctl --user enable --now " + unitName, "systemctl --user restart " + unitName}
	if strings.Join(calls[:3], "|") != strings.Join(want, "|") {
		t.Errorf("calls = %v", calls)
	}
	if !strings.Contains(out.String(), "sudo loginctl enable-linger") || !strings.Contains(out.String(), "journalctl --user -u waypoint-runner") {
		t.Errorf("output = %s", out.String())
	}
	out.Reset()
	if err := cmdRunnerUninstall(c, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg, "systemd", "user", unitName)); err == nil {
		t.Error("unit still there")
	}
	if !strings.Contains(out.String(), "removed") {
		t.Errorf("uninstall said %q", out.String())
	}
}

// alive: the process exists and isn't a zombie. In a container whose PID 1
// doesn't reap orphans, a killed child stays a zombie, which signal 0 still
// reaches.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) {
		return b[i+2] != 'Z'
	}
	return true
}

func TestCapDiffCutsAtALine(t *testing.T) {
	if got := capDiff("+a\n+b\n", 100); got != "+a\n+b\n" {
		t.Errorf("short diff changed: %q", got)
	}
	if got := capDiff("+aaa\n+bbb\n+ccc\n", 8); got != "+aaa\n… (10 more bytes of diff)\n" {
		t.Errorf("capped = %q", got)
	}
}

func TestInstallKeepsTheInstalledRunnersSettings(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd is Linux")
	}
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	unit := systemdUnit("/usr/local/bin/wp", []string{"runner", "--name", "devhost", "--allow", "/projects", "--allow", "/srv/my dir", "--no-prep"}, nil, "http://x")
	if err := os.MkdirAll(filepath.Join(cfg, "systemd", "user"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "systemd", "user", unitName), []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c := &cli{out: &out}
	o := runnerOpts{MaxJobs: 3, given: map[string]bool{"max-jobs": true}}
	keepInstalled(c, &o)
	if o.Name != "devhost" || strings.Join(o.Allow, "|") != "/projects|/srv/my dir" || o.MaxJobs != 3 || !o.NoPrep {
		t.Errorf("opts = %+v", o)
	}
	if !strings.Contains(out.String(), "--name, --allow") {
		t.Errorf("said %q", out.String())
	}

	c.state.Runner = &runnerInstalled{Name: "saved", Allow: []string{"/a"}, MaxJobs: 2}
	o = runnerOpts{MaxJobs: 1, Name: "new", Allow: []string{"none"}, given: map[string]bool{"name": true, "allow": true}}
	keepInstalled(c, &o)
	if o.Name != "new" || o.Allow != nil || o.MaxJobs != 2 {
		t.Errorf("opts = %+v", o)
	}
}

func TestEnsureUserBus(t *testing.T) {
	base := t.TempDir()
	old := runtimeDirBase
	runtimeDirBase = base
	defer func() { runtimeDirBase = old }()
	t.Setenv("XDG_RUNTIME_DIR", "")
	ensureUserBus()
	if v := os.Getenv("XDG_RUNTIME_DIR"); v != "" {
		t.Fatalf("set to %q with no bus", v)
	}
	dir := filepath.Join(base, fmt.Sprint(os.Getuid()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ensureUserBus()
	if v := os.Getenv("XDG_RUNTIME_DIR"); v != dir {
		t.Errorf("XDG_RUNTIME_DIR = %q", v)
	}
}

// An agent that may run commands reaches Waypoint with the job's own token;
// one that can't run commands, or is confined, gets no token, and none ever
// gets the runner's (WP-418).
func TestAgentJobToken(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaude)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")
	remote := newGitRepo(t)
	p := newTestProc(t)
	token := func(job agentJob) string {
		t.Helper()
		run := newRun(time.Minute)
		run.token = "wpt_job"
		job.CLI, job.Prompt, job.Repo = "claude", "x", remote
		if o := p.execAgent(context.Background(), run, "agent", job); o.State != "done" {
			t.Fatalf("%+v: %+v\n%s", job, o, run.out.text())
		}
		b, _ := os.ReadFile(filepath.Join(rec, "token"))
		return strings.TrimSpace(string(b))
	}
	if got := token(agentJob{Permission: "edit_run"}); got != "WAYPOINT_TOKEN=wpt_job" {
		t.Errorf("edit_run: %q", got)
	}
	if got := token(agentJob{Permission: "edit"}); got != "" {
		t.Errorf("edit: %q", got)
	}
	if got := token(agentJob{Permission: "read", ReadOnly: true, Confine: true}); got != "" {
		t.Errorf("confined read: %q", got)
	}
	// Non-read Confine fails closed at driver construction and never runs or
	// receives a token (Audit #5903.2).
	_ = os.Remove(filepath.Join(rec, "token"))
	run := newRun(time.Minute)
	run.token = "wpt_job"
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "x", Repo: remote, Permission: "edit_run", Confine: true,
	})
	if o.State != "failed" || !strings.Contains(o.Error, "can't be confined") {
		t.Fatalf("confined edit_run: got %+v, want fail-closed confinement error", o)
	}
	if b, err := os.ReadFile(filepath.Join(rec, "token")); err == nil && strings.TrimSpace(string(b)) != "" {
		t.Errorf("confined edit_run leaked token: %q", string(b))
	}
}

func TestRunnerRestartSystemd(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_RUNTIME_DIR", cfg)
	t.Setenv(runnerJobEnv, "")
	t.Setenv(headlessJobEnv, "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")

	var calls []string
	var sysOut string
	var sysErr error
	var onSysRun func(cmd string)
	oldRun, oldWait, oldLook := sysRun, onlineWait, lookPath
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	sysRun = func(name string, args ...string) (string, error) {
		cmd := name + " " + strings.Join(args, " ")
		calls = append(calls, cmd)
		if sysErr == nil && onSysRun != nil {
			onSysRun(cmd)
		}
		return sysOut, sysErr
	}
	onlineWait = 0
	t.Cleanup(func() { sysRun, onlineWait, lookPath = oldRun, oldWait, oldLook })

	// Fails cleanly when the unit is not installed.
	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb}
	if err := restartSystemd(c); err == nil || !strings.Contains(err.Error(), "isn't installed") {
		t.Fatalf("uninstalled restart: got %v, want isn't installed", err)
	}
	if len(calls) != 0 {
		t.Fatalf("uninstalled restart ran sysRun: %v", calls)
	}

	// Fails cleanly when systemctl is missing.
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	if err := restartSystemd(c); err == nil || !strings.Contains(err.Error(), "isn't available") {
		t.Fatalf("missing systemctl: got %v, want isn't available", err)
	}
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }

	// Write an installed unit and register runner "runner1" with a running job so we
	// test flag rejection, self-kill refusal, running-job warning, stale vs fresh
	// heartbeat, and error paths.
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	reg := core.RunnerRegistration{Name: "runner1", Hostname: "runner1", OS: "linux", Arch: "amd64", Version: "test", AllowedDirs: []string{"/srv"}}
	runner, err := e.svc.RegisterRunner(ctx, me, reg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", "/srv")}); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if w, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: runner.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("claim running job: %v %+v", err, w)
	}

	unit := systemdUnit("/usr/local/bin/wp", []string{"runner", "--name", "runner1", "--allow", "/srv"}, nil, e.url)
	unitFile := filepath.Join(cfg, "systemd", "user", "waypoint-runner.service")
	if err := os.MkdirAll(filepath.Dir(unitFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitFile, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, bad := range [][]string{
		{"--allow", "/tmp"},
		{"--env", "FOO"},
		{"--unit", "sshd.service"},
		{"other.service"},
	} {
		out.Reset()
		errb.Reset()
		c := &cli{dir: e.dir, out: &out, err: &errb}
		if err := cmdRunnerRestart(c, bad); err == nil {
			t.Errorf("wp runner restart %v succeeded, want usage error", bad)
		} else if strings.Contains(err.Error(), "isn't installed") {
			t.Errorf("wp runner restart %v failed with uninstalled error instead of flag rejection: %v", bad, err)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("rejected args still ran sysRun: %v", calls)
	}

	// Refuses to run from inside any runner job or runner-started session
	// (agent job, command job, followup session, or autopilot_start tmux env)
	// to prevent self-cancel (3352.1, 3378.1).
	for _, env := range []struct{ k, v string }{
		{runnerJobEnv, "1"},
		{headlessJobEnv, "1"},
		{"WAYPOINT_FOLLOWUP", "42"},
		{"WAYPOINT_UNATTENDED", "1"},
	} {
		t.Setenv(env.k, env.v)
		if err := cmdRunnerRestart(&cli{dir: e.dir, out: &out, err: &errb}, nil); err == nil || !strings.Contains(err.Error(), "inside a runner job") {
			t.Fatalf("inside runner job (%s=%s): got %v, want refusal", env.k, env.v, err)
		}
		t.Setenv(env.k, "")
	}
	// Verify applying every variable from autopilotStartEnv() triggers the guard.
	t.Run("autopilotStartEnv triggers guard", func(t *testing.T) {
		for _, kv := range autopilotStartEnv() {
			if k, v, ok := strings.Cut(kv, "="); ok {
				t.Setenv(k, v)
			}
		}
		if !inRunnerChildProcess() {
			t.Fatal("inRunnerChildProcess() = false for autopilotStartEnv()")
		}
		if err := cmdRunnerRestart(&cli{dir: e.dir, out: &out, err: &errb}, nil); err == nil || !strings.Contains(err.Error(), "inside a runner job") {
			t.Fatalf("autopilotStartEnv restart: got %v, want refusal", err)
		}
	})
	if len(calls) != 0 {
		t.Fatalf("refused runner-job calls still ran sysRun: %v", calls)
	}

	// Outgoing runner polling right before stop finishes must NOT fool the
	// post-stop heartbeat check into reporting "Online in Waypoint" when the
	// new process fails to register, and must warn about the running job (3434.4).
	onSysRun = func(cmd string) {
		if cmd == "systemctl --user stop waypoint-runner.service" {
			time.Sleep(5 * time.Millisecond)
			_, _ = e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: runner.ID, Wait: &zero})
		}
	}
	out.Reset()
	errb.Reset()
	c = &cli{dir: e.dir, out: &out, err: &errb}
	if err := restartSystemd(c); err != nil {
		t.Fatalf("restartSystemd (outgoing poll race): %v\n%s", err, out.String())
	}
	onSysRun = nil
	wantCalls := "systemctl --user stop waypoint-runner.service|systemctl --user start waypoint-runner.service"
	if strings.Join(calls, "|") != wantCalls {
		t.Errorf("calls = %v, want [%s]", calls, wantCalls)
	}
	if gotUnit, err := os.ReadFile(unitFile); err != nil || string(gotUnit) != unit {
		t.Errorf("unit file was modified by restart")
	}
	if !strings.Contains(out.String(), "Warning: runner1 currently has 1 running job") {
		t.Errorf("expected running-job warning, got %q", out.String())
	}
	if strings.Contains(out.String(), "Online in Waypoint as runner1.") || !strings.Contains(out.String(), "Not online in Waypoint yet") {
		t.Errorf("outgoing pre-stop heartbeat falsely reported online: %q", out.String())
	}

	// Fresh post-start heartbeat DOES report "Online in Waypoint as runner1.".
	calls = nil
	onSysRun = func(cmd string) {
		if cmd == "systemctl --user start waypoint-runner.service" {
			time.Sleep(5 * time.Millisecond)
			_, _ = e.svc.RegisterRunner(ctx, me, reg)
		}
	}
	out.Reset()
	if err := restartSystemd(&cli{dir: e.dir, out: &out, err: &errb}); err != nil {
		t.Fatalf("restartSystemd (fresh heartbeat): %v\n%s", err, out.String())
	}
	onSysRun = nil
	if !strings.Contains(out.String(), "Restarted the runner") || !strings.Contains(out.String(), "Online in Waypoint as runner1.") {
		t.Errorf("fresh heartbeat output = %q", out.String())
	}

	// Failed pre-stop and post-stop status calls must warn AND fail CLOSED
	// (never report a stale heartbeat as "Online in Waypoint", 3352.2).
	targetURL, _ := url.Parse(e.url)
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	var listAttempts atomic.Int32
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runners" && listAttempts.Add(1) <= 2 {
			http.Error(w, "temporary outage", http.StatusBadGateway)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	defer flaky.Close()
	t.Setenv("WAYPOINT_SERVER", flaky.URL)
	out.Reset()
	if err := restartSystemd(&cli{dir: e.dir, out: &out, err: &errb}); err != nil {
		t.Fatalf("restartSystemd (failed status snapshot): %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "could not check Waypoint for running jobs") {
		t.Errorf("failed status snapshot missed interruption warning: %q", out.String())
	}
	if strings.Contains(out.String(), "Online in Waypoint") || !strings.Contains(out.String(), "Could not verify fresh heartbeat") {
		t.Errorf("failed status snapshot failed open: %q", out.String())
	}
	t.Setenv("WAYPOINT_SERVER", e.url)

	// Error paths: generic systemctl error and bus-connection linger hint.
	sysOut, sysErr = "Unit failed", errors.New("exit 1")
	out.Reset()
	if err := restartSystemd(&cli{dir: e.dir, out: &out, err: &errb}); err == nil || !strings.Contains(err.Error(), "Unit failed") {
		t.Errorf("systemctl failure: got %v", err)
	}
	if strings.Contains(out.String(), "Restarted the runner") {
		t.Errorf("printed success despite systemctl failure: %q", out.String())
	}
	sysOut, sysErr = "Failed to connect to bus: No medium found", errors.New("exit 1")
	if err := restartSystemd(&cli{dir: e.dir, out: &out, err: &errb}); err == nil || !strings.Contains(err.Error(), "enable-linger") {
		t.Errorf("bus failure: got %v, want linger hint", err)
	}
	sysOut, sysErr = "", nil

	// Guard allows wp runner restart; help text documents literal service names & job interruption.
	if h := wpHit([]string{"runner", "restart"}); h != nil {
		t.Errorf("guard refused wp runner restart: %+v", h)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"runner", "restart", "-h"}, &out, &errb); code != 0 {
		t.Errorf("wp runner restart -h exited %d: %s %s", code, out.String(), errb.String())
	} else if !strings.Contains(out.String(), "waypoint-runner.service") || !strings.Contains(out.String(), "org.waypoint.runner") || !strings.Contains(out.String(), "interrupts any jobs") {
		t.Errorf("help text missing expected details: %s", out.String())
	}
}

func TestRunnerRestartLaunchd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")

	var calls []string
	printLoaded := true
	// unloadLag: how many prints after a bootout still find the agent loaded
	// (launchd finishing the unload); -1 means bootout never unloads it.
	unloadLag, lagLeft := 0, 0
	var actionErr, bootoutErr error
	oldRun, oldWait, oldUnloadWait, oldUnloadPoll := sysRun, onlineWait, launchdUnloadWait, launchdUnloadPoll
	sysRun = func(name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == "launchctl" && len(args) > 0 && args[0] == "print" {
			if printLoaded && lagLeft > 0 {
				lagLeft--
				if lagLeft == 0 {
					printLoaded = false
				}
				return "", nil
			}
			if !printLoaded {
				return "Could not find service", errors.New("exit 113")
			}
			return "", nil
		}
		if name == "launchctl" && len(args) > 0 && args[0] == "bootout" {
			switch {
			case unloadLag == 0 && actionErr == nil:
				printLoaded = false
			case unloadLag > 0:
				lagLeft = unloadLag
			}
			if bootoutErr != nil {
				return "Boot-out failed: 36: Operation now in progress", bootoutErr
			}
		}
		if actionErr != nil {
			return "launchctl failed", actionErr
		}
		return "", nil
	}
	onlineWait, launchdUnloadWait, launchdUnloadPoll = 0, 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() {
		sysRun, onlineWait, launchdUnloadWait, launchdUnloadPoll = oldRun, oldWait, oldUnloadWait, oldUnloadPoll
	})

	var out bytes.Buffer
	c := &cli{out: &out}
	if err := restartLaunchd(c); err == nil || !strings.Contains(err.Error(), "isn't installed") {
		t.Fatalf("uninstalled launchd restart: got %v", err)
	}

	plistFile := filepath.Join(home, "Library", "LaunchAgents", "org.waypoint.runner.plist")
	if err := os.MkdirAll(filepath.Dir(plistFile), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := launchdPlist("/usr/local/bin/wp", []string{"runner", "--name", "macbox"}, nil, filepath.Join(home, "Library", "Logs", "waypoint-runner.log"))
	if err := os.WriteFile(plistFile, []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}

	// Loaded agent -> launchctl print + bootout + bootstrap with literal label.
	target := launchdDomain() + "/org.waypoint.runner"
	if err := restartLaunchd(c); err != nil {
		t.Fatalf("restartLaunchd (loaded): %v", err)
	}
	wantLoaded := []string{"launchctl print " + target, "launchctl bootout " + target, "launchctl print " + target, "launchctl bootstrap " + launchdDomain() + " " + plistFile}
	if strings.Join(calls, "|") != strings.Join(wantLoaded, "|") {
		t.Errorf("loaded calls = %v, want %v", calls, wantLoaded)
	}

	// 3505.2: bootout returns "in progress" while launchd is still unloading
	// the agent; restart waits for the unload before bootstrapping.
	calls = nil
	printLoaded, unloadLag, bootoutErr = true, 2, errors.New("exit 36")
	if err := restartLaunchd(c); err != nil {
		t.Fatalf("restartLaunchd (slow unload): %v", err)
	}
	wantSlow := []string{"launchctl print " + target, "launchctl bootout " + target, "launchctl print " + target, "launchctl print " + target, "launchctl print " + target, "launchctl bootstrap " + launchdDomain() + " " + plistFile}
	if strings.Join(calls, "|") != strings.Join(wantSlow, "|") {
		t.Errorf("slow unload calls = %v, want %v", calls, wantSlow)
	}
	unloadLag, bootoutErr = 0, nil

	// Unloaded agent -> launchctl print + bootstrap.
	calls = nil
	printLoaded = false
	if err := restartLaunchd(c); err != nil {
		t.Fatalf("restartLaunchd (unloaded): %v", err)
	}
	wantUnloaded := []string{"launchctl print " + target, "launchctl bootstrap " + launchdDomain() + " " + plistFile}
	if strings.Join(calls, "|") != strings.Join(wantUnloaded, "|") {
		t.Errorf("unloaded calls = %v, want %v", calls, wantUnloaded)
	}

	// Error paths: bootout failure and bootstrap failure.
	actionErr = errors.New("exit 5")
	printLoaded = true
	out.Reset()
	if err := restartLaunchd(c); err == nil || !strings.Contains(err.Error(), "bootout") {
		t.Errorf("bootout failure: got %v", err)
	}
	if strings.Contains(out.String(), "Restarted the runner") {
		t.Errorf("printed success despite bootout failure: %q", out.String())
	}
	actionErr, unloadLag = nil, -1
	calls = nil
	if err := restartLaunchd(c); err == nil || !strings.Contains(err.Error(), "still loaded") {
		t.Errorf("agent never unloading: got %v", err)
	}
	for _, call := range calls {
		if strings.Contains(call, "bootstrap") {
			t.Errorf("bootstrapped while the old agent was still loaded: %v", calls)
		}
	}
	actionErr, unloadLag = errors.New("exit 5"), 0
	printLoaded = false
	out.Reset()
	if err := restartLaunchd(c); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Errorf("bootstrap failure: got %v", err)
	}
	actionErr = nil

	// Plist file must never be altered by restart.
	if got, err := os.ReadFile(plistFile); err != nil || string(got) != plist {
		t.Errorf("plist was modified by restart")
	}

	// Connected launchd restart: exercises 2+ running jobs plural warning
	// ("2 running jobs ... interrupt them.") and stale-heartbeat check (3415.6).
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	reg := core.RunnerRegistration{Name: "macbox", Hostname: "macbox", OS: "darwin", Arch: "arm64", Version: "test", AllowedDirs: []string{"/srv"}, MaxJobs: 2}
	r, err := e.svc.RegisterRunner(ctx, me, reg)
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	for range 2 {
		if _, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", "/srv")}); err != nil {
			t.Fatal(err)
		}
		if w, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: r.ID, Wait: &zero}); err != nil || w.Job == nil {
			t.Fatalf("claim job on macbox: %v %+v", err, w)
		}
	}
	printLoaded = true
	out.Reset()
	lc := &cli{dir: e.dir, out: &out}
	lc.state.Runner = &runnerInstalled{Name: "macbox"}
	if err := restartLaunchd(lc); err != nil {
		t.Fatalf("restartLaunchd (connected): %v", err)
	}
	if !strings.Contains(out.String(), "Warning: macbox currently has 2 running jobs; restarting will interrupt them.") {
		t.Errorf("expected plural running-job warning on launchd, got %q", out.String())
	}
	if strings.Contains(out.String(), "Online in Waypoint") || !strings.Contains(out.String(), "Not online in Waypoint yet") {
		t.Errorf("launchd stale heartbeat failed open: %q", out.String())
	}
}

// WP-2840: JSONSchema-required agent jobs that exit 0 / status=SUCCESS with
// empty output and no structured JSON must fail cleanly (preserving tokens)
// rather than returning State="done" with an empty answer.
func TestJSONSchemaJobFailsOnEmptyOutput(t *testing.T) {
	const schema = `{"type":"object","required":["summary"],"properties":{"summary":{"type":"string"}}}`

	t.Run("antigravity_empty_output_fails", func(t *testing.T) {
		fakeCLI(t, "agy", `#!/bin/sh
printf '%s\n' '{"event":"init","conversation_id":"conv-empty-1","init":{"model":"gemini-4-neon"}}'
printf '%s\n' '{"event":"result","result":{"conversation_id":"conv-empty-1","status":"SUCCESS","response":"","structured_output":null,"usage":{"input_tokens":200,"output_tokens":12,"thinking_tokens":8,"cache_read_tokens":50}}}'
`)
		remote := newGitRepo(t)
		p := newTestProc(t)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "antigravity", Model: "gemini-4-neon", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o.State != "failed" || !strings.Contains(o.Error, "ended without an answer") {
			t.Fatalf("outcome = %+v, want failed with ended without an answer", o)
		}
		res, _ := o.Result.(map[string]any)
		if res["empty_output"] != true {
			t.Errorf("empty_output = %v, want true", res["empty_output"])
		}
		tok, _ := res["tokens"].(tokenUse)
		if tok.Input != 200 || tok.Output != 20 || tok.CacheRead != 50 {
			t.Errorf("tokens = %+v, want preserved usage", tok)
		}
	})

	t.Run("claude_empty_output_fails", func(t *testing.T) {
		fakeCLI(t, "claude", `#!/bin/sh
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"","usage":{"input_tokens":90,"output_tokens":4},"total_cost_usd":0.002}'
`)
		remote := newGitRepo(t)
		p := newTestProc(t)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "claude", Model: "sonnet", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o.State != "failed" || !strings.Contains(o.Error, "ended without an answer") {
			t.Fatalf("outcome = %+v, want failed with ended without an answer", o)
		}
		res, _ := o.Result.(map[string]any)
		tok, _ := res["tokens"].(tokenUse)
		if tok.Input != 90 || tok.Output != 4 {
			t.Errorf("tokens = %+v, want preserved usage", tok)
		}
	})

	t.Run("antigravity_structured_output_with_empty_text_succeeds", func(t *testing.T) {
		fakeCLI(t, "agy", `#!/bin/sh
printf '%s\n' '{"event":"result","result":{"conversation_id":"conv-ok-1","status":"SUCCESS","response":"","structured_output":{"summary":"healthy"},"usage":{"input_tokens":50,"output_tokens":10}}}'
`)
		remote := newGitRepo(t)
		p := newTestProc(t)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "antigravity", Model: "gemini-4-neon", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o.State != "done" {
			t.Fatalf("outcome = %+v, want done", o)
		}
		res, _ := o.Result.(map[string]any)
		if got, _ := res["structured"].(json.RawMessage); string(got) != `{"summary":"healthy"}` {
			t.Errorf("structured = %s, want {\"summary\":\"healthy\"}", got)
		}
	})

	t.Run("non_schema_edit_job_with_empty_response_still_delivers_commits", func(t *testing.T) {
		fakeCLI(t, "agy", `#!/bin/sh
echo "edited" > edited-by-agy.txt
printf '%s\n' '{"event":"result","result":{"conversation_id":"conv-edit-1","status":"SUCCESS","response":"","usage":{"input_tokens":50,"output_tokens":10}}}'
`)
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		p := newTestProc(t)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "antigravity", Model: "gemini-4-neon", Prompt: "Edit a file.", Repo: remote,
			Branch: "agent/empty-summary", Push: true, Permission: "edit_run", CommitMessage: "Edit file",
		})
		if o.State != "done" {
			t.Fatalf("outcome = %+v, want done so committed work is delivered", o)
		}
		res, _ := o.Result.(map[string]any)
		if res["pushed"] != true {
			t.Fatalf("expected pushed=true, got %+v", res)
		}
		if got := gitOut(t, remote, "show", "agent/empty-summary:edited-by-agy.txt"); strings.TrimSpace(got) != "edited" {
			t.Errorf("pushed file = %q, want edited", got)
		}
	})

	t.Run("codex_whitespace_output_fails_and_preserves_cli_error", func(t *testing.T) {
		fakeCLI(t, "codex", `#!/bin/sh
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"   \n\t "}}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":140,"cached_input_tokens":20,"output_tokens":6}}'
`)
		remote := newGitRepo(t)
		p := newTestProc(t)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "codex", Model: "gpt-5", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o.State != "failed" || !strings.Contains(o.Error, "codex ended without an answer") {
			t.Fatalf("outcome = %+v, want codex ended without an answer", o)
		}
		res, _ := o.Result.(map[string]any)
		if res["empty_output"] != true {
			t.Errorf("empty_output = %v, want true", res["empty_output"])
		}
		tok, _ := res["tokens"].(tokenUse)
		if tok.Input != 120 || tok.CacheRead != 20 || tok.Output != 6 {
			t.Errorf("tokens = %+v, want preserved codex usage (Input=120, CacheRead=20, Output=6)", tok)
		}

		// When turn.failed accompanies a whitespace-only message, the CLI/quota error must win.
		fakeCLI(t, "codex", `#!/bin/sh
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"   "}}'
printf '%s\n' '{"type":"turn.failed","error":{"message":"weekly usage limit reached"}}'
`)
		o2 := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "codex", Model: "gpt-5", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o2.State != "failed" || !strings.Contains(o2.Error, "weekly usage limit reached") {
			t.Fatalf("outcome = %+v, want CLI/quota failure preserved", o2)
		}
		if res2, _ := o2.Result.(map[string]any); res2["empty_output"] == true {
			t.Errorf("turn.failed error unexpectedly tagged empty_output=true")
		}
	})

	t.Run("cursor_whitespace_output_fails_and_preserves_tokens", func(t *testing.T) {
		fakeCLI(t, "cursor-agent", `#!/bin/sh
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"  \n\t ","usage":{"inputTokens":111,"outputTokens":7,"cacheReadTokens":3,"cacheWriteTokens":2}}'
`)
		remote := newGitRepo(t)
		p := newTestProc(t)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "cursor", Model: "auto", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o.State != "failed" || !strings.Contains(o.Error, "cursor-agent ended without an answer") {
			t.Fatalf("outcome = %+v, want cursor-agent ended without an answer", o)
		}
		res, _ := o.Result.(map[string]any)
		if res["empty_output"] != true {
			t.Errorf("empty_output = %v, want true", res["empty_output"])
		}
		tok, _ := res["tokens"].(tokenUse)
		if tok.Input != 113 || tok.Output != 7 || tok.CacheRead != 3 {
			t.Errorf("tokens = %+v, want preserved cursor usage (Input=113, Output=7, CacheRead=3)", tok)
		}
	})

	t.Run("claude_empty_json_string_structured_output_fails", func(t *testing.T) {
		fakeCLI(t, "claude", `#!/bin/sh
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"  ","structured_output":"","usage":{"input_tokens":80,"output_tokens":3}}'
`)
		remote := newGitRepo(t)
		p := newTestProc(t)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "claude", Model: "sonnet", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o.State != "failed" || !strings.Contains(o.Error, "claude ended without an answer") {
			t.Fatalf("outcome = %+v, want claude ended without an answer", o)
		}
		if res, _ := o.Result.(map[string]any); res["empty_output"] != true {
			t.Errorf("empty_output = %v, want true", res["empty_output"])
		}
	})

	t.Run("claude_whitespace_json_string_structured_output_fails_and_falls_back_to_text", func(t *testing.T) {
		remote := newGitRepo(t)
		p := newTestProc(t)

		fakeCLI(t, "claude", `#!/bin/sh
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"  ","structured_output":" \n\t ","usage":{"input_tokens":80,"output_tokens":3}}'
`)
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "claude", Model: "sonnet", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o.State != "failed" || !strings.Contains(o.Error, "claude ended without an answer") {
			t.Fatalf("whitespace structured_output empty text: outcome = %+v, want failed", o)
		}
		if res, _ := o.Result.(map[string]any); res["empty_output"] != true {
			t.Errorf("empty_output = %v, want true", res["empty_output"])
		}

		fakeCLI(t, "claude", `#!/bin/sh
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"{\"summary\":\"from-claude-text\"}","structured_output":" \n ","usage":{"input_tokens":80,"output_tokens":3}}'
`)
		o2 := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			CLI: "claude", Model: "sonnet", Prompt: "Check health.", Repo: remote, Permission: "edit_run", JSONSchema: schema,
		})
		if o2.State != "done" {
			t.Fatalf("whitespace structured_output text fallback: outcome = %+v, want done", o2)
		}
		res2, _ := o2.Result.(map[string]any)
		if got, _ := res2["structured"].(json.RawMessage); string(got) != `{"summary":"from-claude-text"}` {
			t.Errorf("structured = %s, want {\"summary\":\"from-claude-text\"}", got)
		}
	})
}
