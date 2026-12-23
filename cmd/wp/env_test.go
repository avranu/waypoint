package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestParseTTL(t *testing.T) {
	for in, want := range map[string]int{"": 0, "90": 90, "90m": 5400, "12h": 43200, "3d": 259200, "2w": 1209600, "1.5h": 5400} {
		if got, err := parseTTL(in); err != nil || got != want {
			t.Errorf("parseTTL(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"soon", "-3d", "3x", "d"} {
		if _, err := parseTTL(in); err == nil {
			t.Errorf("parseTTL(%q) accepted", in)
		}
	}
}

// gitRepoWithCommit makes a checkout with one commit and goes into it.
func gitRepoWithCommit(t *testing.T) {
	t.Helper()
	gitRepo(t, "git@example.com:nobody/nothing.git")
	cmd := exec.Command("git", "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-q", "-m", "first")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v %s", err, out)
	}
}

func TestCLIEnvironments(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	ctx := context.Background()
	name := "Harbor"
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: &name, Settings: &core.ProjectSettings{DevEnvURL: "https://{name}.dev.harbor.org"}})
	if err != nil {
		t.Fatal(err)
	}
	if out, code := e.run("env", "ls"); code == 0 {
		t.Errorf("env ls without a project should say which: %s", out)
	}
	if out := strings.TrimSpace(e.wp("env", "ls", "-p", p.Key, "--json")); out != "[]" {
		t.Errorf("empty ls --json: %s", out)
	}

	out := e.wp("env", "deploy", "staging", "-p", p.Key, "--commit", "3fa9c1e5b7d2", "--branch", "main", "--status", "started", "--url", "https://ci.example.com/runs/7")
	if !strings.Contains(out, "started: 3fa9c1e to "+p.Key+"/staging") {
		t.Errorf("deploy started: %s", out)
	}
	out = e.wp("env", "deploy", "staging", "-p", p.Key, "--commit", "3fa9c1e5b7d2", "--version", "1.4.0")
	if !strings.Contains(out, "succeeded: 3fa9c1e") {
		t.Errorf("deploy: %s", out)
	}
	if out, code := e.run("env", "deploy", "staging", "-p", p.Key, "--commit", "zzz"); code == 0 {
		t.Errorf("bad commit accepted: %s", out)
	}

	out = e.wp("env", "up", "a23x42s", "-p", p.Key, "--branch", "fix/login", "--commit", "abc1234", "--ttl", "3d")
	if !strings.Contains(out, "a23x42s is up at https://a23x42s.dev.harbor.org") || !strings.Contains(out, "until") {
		t.Errorf("up: %s", out)
	}
	if out, code := e.run("env", "up", "x", "-p", p.Key, "--ttl", "soon"); code == 0 {
		t.Errorf("bad ttl accepted: %s", out)
	}

	var envs []cliEnv
	if err := json.Unmarshal([]byte(e.wp("env", "ls", "-p", p.Key, "--json")), &envs); err != nil || len(envs) != 2 {
		t.Fatalf("json: %v %+v", err, envs)
	}
	byName := map[string]cliEnv{}
	for _, ev := range envs {
		byName[ev.Name] = ev
	}
	if st := byName["staging"]; st.Branch != "main" || !strings.HasPrefix(st.Commit, "3fa9c1e") || st.Version != "1.4.0" {
		t.Errorf("staging = %+v", st)
	}
	if ep := byName["a23x42s"]; ep.Branch != "fix/login" || !strings.HasPrefix(ep.Commit, "abc1234") || ep.URL != "https://a23x42s.dev.harbor.org" || ep.ExpiresAt == nil {
		t.Errorf("a23x42s = %+v", ep)
	}
	out = e.wp("env", "show", "staging", "-p", p.Key)
	for _, want := range []string{p.Key + "/staging", "succeeded", "anthropic/claude-opus-5-5"} {
		if !strings.Contains(out, want) {
			t.Errorf("show missing %q:\n%s", want, out)
		}
	}

	e.wp("env", "down", "a23x42s", "-p", p.Key)
	var live []cliEnv
	if err := json.Unmarshal([]byte(e.wp("env", "ls", "-p", p.Key, "--json")), &live); err != nil || len(live) != 1 || live[0].Name != "staging" {
		t.Errorf("live after down: %v %+v", err, live)
	}
	var withStopped []cliEnv
	if err := json.Unmarshal([]byte(e.wp("env", "ls", "-p", p.Key, "--stopped", "--json")), &withStopped); err != nil {
		t.Fatalf("--stopped --json: %v", err)
	}
	var foundStopped bool
	for _, ev := range withStopped {
		if ev.Name == "a23x42s" && ev.Stopped {
			foundStopped = true
		}
	}
	if !foundStopped {
		t.Errorf("--stopped --json missing stopped a23x42s: %+v", withStopped)
	}
	var all []cliEnv
	if err := json.Unmarshal([]byte(e.wp("env", "ls", "-A", "--json")), &all); err != nil || len(all) == 0 || all[0].Project != p.Key {
		t.Errorf("ls -A --json: %v %+v", err, all)
	}

	gitRepoWithCommit(t)
	out = e.wp("env", "deploy", "preview-1", "-p", p.Key)
	if !strings.Contains(out, "succeeded:") {
		t.Errorf("deploy from a checkout: %s", out)
	}
}
