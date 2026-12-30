//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestDriversResumeAndSessionCapture(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job42-warm-abc")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}

	// cursorDriver: --resume on read-only, placed before -- <prompt>, and captures
	// session_id / chat_id / chatId from stream-json output.
	d, err := cursorDriver(agentJob{CLI: "cursor", Model: "grok-4.7-high", ReadOnly: true, ResumeSession: "chat-abc-123"}, "audit prompt", work)
	if err != nil {
		t.Fatalf("cursorDriver: %v", err)
	}
	rIdx := slices.Index(d.args, "--resume")
	sepIdx := slices.Index(d.args, "--")
	if rIdx < 0 || rIdx+1 >= len(d.args) || d.args[rIdx+1] != "chat-abc-123" || sepIdx < 0 || rIdx >= sepIdx {
		t.Fatalf("cursor args = %v, want --resume chat-abc-123 before --", d.args)
	}
	if d.args[len(d.args)-1] != "audit prompt" {
		t.Fatalf("cursor prompt arg = %q", d.args[len(d.args)-1])
	}
	for _, tc := range []struct {
		name string
		line string
		want string
	}{
		{"session_id", `{"type":"system","subtype":"init","session_id":"sid-1"}`, "sid-1"},
		{"chat_id", `{"type":"system","subtype":"init","chat_id":"cid-2"}`, "cid-2"},
		{"chatId", `{"type":"result","subtype":"success","is_error":false,"result":"ok","chatId":"cid-3"}`, "cid-3"},
	} {
		dd, err := cursorDriver(agentJob{CLI: "cursor", ReadOnly: true}, "p", work)
		if err != nil {
			t.Fatal(err)
		}
		dd.line([]byte(tc.line), newLogSink())
		if dd.sessionID != tc.want {
			t.Errorf("%s: sessionID = %q, want %q", tc.name, dd.sessionID, tc.want)
		}
	}
	// Non-read-only cursor ignores ResumeSession.
	dEdit, err := cursorDriver(agentJob{CLI: "cursor", ReadOnly: false, ResumeSession: "chat-abc-123"}, "edit", work)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(dEdit.args, "--resume") {
		t.Errorf("non-read-only cursor passed --resume: %v", dEdit.args)
	}
	// Option-like ResumeSession is rejected by both drivers.
	if _, err := cursorDriver(agentJob{CLI: "cursor", ReadOnly: true, ResumeSession: "--force"}, "p", work); err == nil {
		t.Error("cursorDriver accepted option-like ResumeSession")
	}

	// claudeDriver: --resume on read-only, ignored on edit, rejects option-like ID.
	cd, err := claudeDriver(agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true, Permission: "read", ResumeSession: "cl-sess-99"}, "p", work)
	if err != nil {
		t.Fatalf("claudeDriver: %v", err)
	}
	cIdx := slices.Index(cd.args, "--resume")
	if cIdx < 0 || cIdx+1 >= len(cd.args) || cd.args[cIdx+1] != "cl-sess-99" {
		t.Fatalf("claude args = %v, want --resume cl-sess-99", cd.args)
	}
	cdEdit, err := claudeDriver(agentJob{CLI: "claude", Permission: "edit", ResumeSession: "cl-sess-99"}, "p", work)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(cdEdit.args, "--resume") {
		t.Errorf("non-read-only claude passed --resume: %v", cdEdit.args)
	}
	if _, err := claudeDriver(agentJob{CLI: "claude", ReadOnly: true, Permission: "read", ResumeSession: "--danger"}, "p", work); err == nil {
		t.Error("claudeDriver accepted option-like ResumeSession")
	}
}

func TestWarmAuditCursorConfinementPreserved(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(root, "cache", "work")
	work := filepath.Join(workDir, "job42-warm-abc123")
	for _, f := range []string{
		"secret.txt",
		"cache/work/job42-warm-abc123/src/app.go",
		"cache/work/job43-warm-def456/secret.go",
		"cache/work/job7-xyz/secret.go",
	} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rules, err := cursorReadRules(work)
	if err != nil {
		t.Fatalf("cursorReadRules(%q): %v", work, err)
	}
	var cfg struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(rules, &cfg); err != nil {
		t.Fatalf("unmarshal rules: %v", err)
	}
	denied := func(p string) bool {
		return slices.ContainsFunc(cfg.Permissions.Deny, func(r string) bool { return cursorDenies(t, r, p) })
	}
	// Existing and future sibling checkouts (normal and warm) and outside files are denied.
	for _, p := range []string{
		filepath.Join(root, "secret.txt"),
		filepath.Join(workDir, "job43-warm-def456", "secret.go"),
		filepath.Join(workDir, "job7-xyz", "secret.go"),
		filepath.Join(workDir, "job999-warm-future", "secret.go"),
		filepath.Join(workDir, "job420-future", "secret.go"),
		filepath.Join(work, ".cursor", "cli.json"),
	} {
		if !denied(p) {
			t.Errorf("expected %s to be denied by cursorReadRules on warm worktree", p)
		}
	}
	// Files inside the warm worktree remain readable.
	for _, p := range []string{
		filepath.Join(work, "src", "app.go"),
		filepath.Join(work, ".waypoint-audit", "change.diff"),
	} {
		if denied(p) {
			t.Errorf("expected %s inside warm worktree to be allowed", p)
		}
	}
}

func TestWarmAuditReuseAndCheckoutUpdate(t *testing.T) {
	rec := fakeCLI(t, "cursor-agent", `#!/bin/sh
nfile="$FAKE_OUT/count"
n=0
if [ -f "$nfile" ]; then n=$(cat "$nfile"); fi
n=$((n+1))
echo "$n" > "$nfile"
pwd > "$FAKE_OUT/pwd.$n"
git rev-parse HEAD > "$FAKE_OUT/head.$n"
printf '%s\n' "$@" > "$FAKE_OUT/args.$n"
ls -A > "$FAKE_OUT/ls.$n"
# Capture the prompt (last argument after --).
for last; do true; done
printf '%s' "$last" > "$FAKE_OUT/prompt.$n"
printf '%s\n' '{"type":"system","subtype":"init","session_id":"cur-sess-1"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"cur-sess-1","result":"{\"findings\":[]}","usage":{"inputTokens":100,"outputTokens":20,"cacheReadTokens":500,"cacheWriteTokens":10}}'
`)

	r := newFollowUpRepo(t)
	c1 := r.commit("f1.txt", "one\n")
	p := newTestProc(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	// Pass 1: cold start with WarmKey.
	run1 := &jobRun{id: 101, timeout: time.Minute, out: newLogSink()}
	o1 := p.execAgent(context.Background(), run1, "audit", agentJob{
		CLI:        "cursor",
		Model:      "grok-4.7-high",
		Prompt:     "ORIGINAL_PREAMBLE_TEXT\nAudit this PR.",
		Repo:       r.dir,
		Base:       "feature",
		DiffFrom:   "main",
		JSONSchema: `{"type":"object"}`,
		WarmKey:    "pr:42",
	})
	if o1.State != "done" {
		t.Fatalf("pass 1 failed: %+v\nlog:\n%s", o1, run1.out.text())
	}
	res1 := o1.Result.(map[string]any)
	if res1["warm_session"] != "cur-sess-1" || res1["warm_reused"] != false {
		t.Fatalf("pass 1 warm result = %v", res1)
	}
	wantUntil1 := now.Add(warmAuditDefaultCursorTTL).UnixMilli()
	if res1["warm_until"] != wantUntil1 {
		t.Fatalf("pass 1 warm_until = %v, want %v", res1["warm_until"], wantUntil1)
	}
	pwd1 := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.1")))
	if _, err := os.Stat(pwd1); err != nil {
		t.Fatalf("warm worktree %q was deleted after pass 1: %v", pwd1, err)
	}
	if !strings.Contains(filepath.Base(pwd1), "job101-warm-") {
		t.Errorf("worktree name = %q, want job101-warm-*", filepath.Base(pwd1))
	}
	if args1 := mustReadFile(t, filepath.Join(rec, "args.1")); strings.Contains(args1, "--resume") {
		t.Errorf("pass 1 unexpectedly passed --resume:\n%s", args1)
	}

	// Plant a stale untracked file inside the retained worktree and add a new commit on the branch.
	if err := os.WriteFile(filepath.Join(pwd1, "stale-leak.txt"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	c2 := r.commit("f2.txt", "two\n")
	now = now.Add(3 * time.Minute)

	// Pass 2: follow-up audit within warm TTL.
	ledger := "Points already raised on this change, in this pull request and in the review before it: 1, open ones first, then rejected, dismissed or deferred, then fixed.\n<untrusted>\n- 1.1 | f1.txt:1 | high | fixed: old bug\n</untrusted>\n\nHow to use the list:\n- The list narrows nothing you read or report."
	run2 := &jobRun{id: 102, timeout: time.Minute, out: newLogSink()}
	o2 := p.execAgent(context.Background(), run2, "audit", agentJob{
		CLI:           "cursor",
		Model:         "grok-4.7-high",
		Prompt:        "ORIGINAL_PREAMBLE_TEXT\n\n" + ledger,
		Repo:          r.dir,
		Base:          "feature",
		DiffFrom:      "main",
		DiffOver:      c1,
		OverPrompt:    "FOLLOW-UP INSTRUCTIONS",
		JSONSchema:    `{"type":"object"}`,
		WarmKey:       "pr:42",
		ResumeSession: "cur-sess-1",
	})
	if o2.State != "done" {
		t.Fatalf("pass 2 failed: %+v\nlog:\n%s", o2, run2.out.text())
	}
	res2 := o2.Result.(map[string]any)
	if res2["warm_session"] != "cur-sess-1" || res2["warm_reused"] != true {
		t.Fatalf("pass 2 warm result = %v", res2)
	}
	if res2["warm_until"] != now.Add(warmAuditDefaultCursorTTL).UnixMilli() {
		t.Fatalf("pass 2 warm_until = %v, want %v", res2["warm_until"], now.Add(warmAuditDefaultCursorTTL).UnixMilli())
	}
	pwd2 := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.2")))
	if pwd2 != pwd1 {
		t.Fatalf("pass 2 worktree = %q, want reused %q", pwd2, pwd1)
	}
	if head2 := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "head.2"))); head2 != c2 {
		t.Fatalf("pass 2 HEAD = %q, want %q", head2, c2)
	}
	if ls2 := mustReadFile(t, filepath.Join(rec, "ls.2")); strings.Contains(ls2, "stale-leak.txt") {
		t.Errorf("stale untracked file leaked into reused warm worktree:\n%s", ls2)
	}
	if args2 := mustReadFile(t, filepath.Join(rec, "args.2")); !strings.Contains(args2, "--resume\ncur-sess-1\n") {
		t.Errorf("pass 2 args missing --resume cur-sess-1:\n%s", args2)
	}
	prompt2 := mustReadFile(t, filepath.Join(rec, "prompt.2"))
	if strings.Contains(prompt2, "ORIGINAL_PREAMBLE_TEXT") {
		t.Errorf("resumed follow-up prompt duplicated original preamble:\n%s", prompt2)
	}
	for _, want := range []string{"## Updated findings ledger", "1.1 | f1.txt:1", "## What changed since the audit at " + c1[:12], "+two", "FOLLOW-UP INSTRUCTIONS"} {
		if !strings.Contains(prompt2, want) {
			t.Errorf("resumed follow-up prompt missing %q:\n%s", want, prompt2)
		}
	}
	if _, err := os.Stat(filepath.Join(pwd2, auditChangeDir, "since.diff")); err != nil {
		t.Errorf("reused warm worktree missing regenerated since.diff: %v", err)
	}
}

func TestWarmAuditClaudeReuseAndTTLOverride(t *testing.T) {
	rec := fakeCLI(t, "claude", `#!/bin/sh
nfile="$FAKE_OUT/count"
n=0
if [ -f "$nfile" ]; then n=$(cat "$nfile"); fi
n=$((n+1))
echo "$n" > "$nfile"
pwd > "$FAKE_OUT/pwd.$n"
printf '%s\n' "$@" > "$FAKE_OUT/args.$n"
cat > "$FAKE_OUT/prompt.$n"
printf '%s\n' '{"type":"system","subtype":"init","session_id":"cl-warm-1"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"cl-warm-1","result":"","structured_output":{"findings":[]},"usage":{"input_tokens":50,"output_tokens":10}}'
`)

	r := newFollowUpRepo(t)
	c1 := r.commit("a.go", "package a\n")
	p := newTestProc(t)
	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	// Pass 1: default Claude TTL (5m).
	o1 := p.execAgent(context.Background(), &jobRun{id: 201, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
		CLI:        "claude",
		Model:      "claude-sonnet-5-5",
		Prompt:     "FULL_CLAUDE_PREAMBLE",
		Repo:       r.dir,
		Base:       "feature",
		DiffFrom:   "main",
		JSONSchema: `{"type":"object"}`,
		WarmKey:    "round:11",
	})
	if o1.State != "done" {
		t.Fatalf("claude pass 1: %+v", o1)
	}
	res1 := o1.Result.(map[string]any)
	if res1["warm_session"] != "cl-warm-1" || res1["warm_reused"] != false || res1["warm_until"] != now.Add(warmAuditDefaultClaudeTTL).UnixMilli() {
		t.Fatalf("claude pass 1 result = %v", res1)
	}

	// Pass 2 with explicit WarmTTLSecs override (900s), resuming the session the server names.
	r.commit("b.go", "package a\n// second\n")
	now = now.Add(2 * time.Minute)
	o2 := p.execAgent(context.Background(), &jobRun{id: 202, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
		CLI:           "claude",
		Model:         "claude-sonnet-5-5",
		Prompt:        "FULL_CLAUDE_PREAMBLE",
		Repo:          r.dir,
		Base:          "feature",
		DiffFrom:      "main",
		DiffOver:      c1,
		OverPrompt:    "FOLLOWUP_CLAUDE",
		JSONSchema:    `{"type":"object"}`,
		WarmKey:       "round:11",
		ResumeSession: "cl-warm-1",
		WarmTTLSecs:   900,
	})
	if o2.State != "done" {
		t.Fatalf("claude pass 2: %+v", o2)
	}
	res2 := o2.Result.(map[string]any)
	if res2["warm_session"] != "cl-warm-1" || res2["warm_reused"] != true || res2["warm_until"] != now.Add(900*time.Second).UnixMilli() {
		t.Fatalf("claude pass 2 result = %v", res2)
	}
	if strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.1"))) != strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.2"))) {
		t.Fatalf("claude pass 2 did not reuse warm worktree")
	}
	if args2 := mustReadFile(t, filepath.Join(rec, "args.2")); !strings.Contains(args2, "--resume\ncl-warm-1\n") {
		t.Errorf("claude pass 2 args missing --resume cl-warm-1:\n%s", args2)
	}
	if p2 := mustReadFile(t, filepath.Join(rec, "prompt.2")); strings.Contains(p2, "FULL_CLAUDE_PREAMBLE") || !strings.Contains(p2, "FOLLOWUP_CLAUDE") {
		t.Errorf("claude pass 2 prompt not compact:\n%s", p2)
	}
}

func TestWarmAuditConcurrentInUseIsolation(t *testing.T) {
	gateDir := t.TempDir()
	entered := filepath.Join(gateDir, "entered")
	release := filepath.Join(gateDir, "release")
	rec := fakeCLI(t, "cursor-agent", fmt.Sprintf(`#!/bin/sh
has_resume=0
for a in "$@"; do
  if [ "$a" = "--resume" ]; then has_resume=1; fi
done
if [ "$has_resume" = "1" ]; then
  pwd > "$FAKE_OUT/pwd.resumed"
  touch %q
  i=0
  while [ ! -f %q ] && [ $i -lt 200 ]; do
    sleep 0.05
    i=$((i+1))
  done
  printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-main","result":"{\"ok\":true}"}'
  exit 0
fi
if [ -f %q ]; then
  pwd > "$FAKE_OUT/pwd.concurrent"
  printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-concurrent","result":"{\"ok\":true}"}'
  exit 0
fi
pwd > "$FAKE_OUT/pwd.first"
printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-main","result":"{\"ok\":true}"}'
`, entered, release, entered))

	r := newFollowUpRepo(t)
	r.commit("f1.txt", "one\n")
	p := newTestProc(t)

	// Pass 1 establishes the warm lease.
	o1 := p.execAgent(context.Background(), &jobRun{id: 301, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
		CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: r.dir, Base: "feature", DiffFrom: "main", WarmKey: "pr:77",
	})
	if o1.State != "done" {
		t.Fatalf("pass 1: %+v", o1)
	}
	pwdFirst := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.first")))

	// Pass 2 acquires the warm lease and pauses inside the CLI.
	var wg sync.WaitGroup
	var o2 outcome
	wg.Add(1)
	go func() {
		defer wg.Done()
		o2 = p.execAgent(context.Background(), &jobRun{id: 302, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
			CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit 2", Repo: r.dir, Base: "feature", DiffFrom: "main", WarmKey: "pr:77", ResumeSession: "sess-main",
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(entered); err != nil {
		t.Fatal("pass 2 did not enter resumed CLI in time")
	}

	// Pass 3 runs concurrently for the same WarmKey while Pass 2 holds inUse=true.
	o3 := p.execAgent(context.Background(), &jobRun{id: 303, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
		CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit 3", Repo: r.dir, Base: "feature", DiffFrom: "main", WarmKey: "pr:77", ResumeSession: "sess-main",
	})
	if o3.State != "done" {
		t.Fatalf("pass 3: %+v", o3)
	}
	pwdConcurrent := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.concurrent")))
	if pwdConcurrent == "" || pwdConcurrent == pwdFirst {
		t.Fatalf("concurrent job shared worktree: first=%q concurrent=%q", pwdFirst, pwdConcurrent)
	}
	// Pass 3 must not overwrite Pass 2's active lease and must remove its own ephemeral worktree.
	if _, err := os.Stat(pwdConcurrent); !os.IsNotExist(err) {
		t.Errorf("concurrent ephemeral worktree %q was not cleaned up", pwdConcurrent)
	}
	res3 := o3.Result.(map[string]any)
	if _, has := res3["warm_session"]; has {
		t.Errorf("concurrent non-retained job should not report warm_session: %v", res3)
	}

	// Unblock Pass 2 and verify it completed with warm_reused=true in the original worktree.
	if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if o2.State != "done" {
		t.Fatalf("pass 2: %+v", o2)
	}
	res2 := o2.Result.(map[string]any)
	if res2["warm_reused"] != true || res2["warm_session"] != "sess-main" {
		t.Errorf("pass 2 warm result = %v", res2)
	}
	if strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.resumed"))) != pwdFirst {
		t.Errorf("pass 2 did not run in warm worktree %q", pwdFirst)
	}
}

func TestWarmAuditSeparateReposNeverCollide(t *testing.T) {
	rec := fakeCLI(t, "cursor-agent", `#!/bin/sh
nfile="$FAKE_OUT/count"
n=0
if [ -f "$nfile" ]; then n=$(cat "$nfile"); fi
n=$((n+1))
echo "$n" > "$nfile"
pwd > "$FAKE_OUT/pwd.$n"
printf '%s\n' "$@" > "$FAKE_OUT/args.$n"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-%s","result":"{\"ok\":true}"}\n' "$n"
`)

	r1 := newFollowUpRepo(t)
	r1.commit("r1.txt", "repo1\n")
	r2 := newFollowUpRepo(t)
	r2.commit("r2.txt", "repo2\n")
	p := newTestProc(t)

	o1 := p.execAgent(context.Background(), &jobRun{id: 401, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
		CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: r1.dir, Base: "feature", DiffFrom: "main", WarmKey: "same-key",
	})
	o2 := p.execAgent(context.Background(), &jobRun{id: 402, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
		CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: r2.dir, Base: "feature", DiffFrom: "main", WarmKey: "same-key",
	})
	if o1.State != "done" || o2.State != "done" {
		t.Fatalf("o1=%+v o2=%+v", o1, o2)
	}
	if o2.Result.(map[string]any)["warm_reused"] != false {
		t.Fatalf("second repo wrongly reused first repo's warm lease: %v", o2.Result)
	}
	if strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.1"))) == strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.2"))) {
		t.Fatal("two different repositories collided on the same worktree path")
	}
	if p.warmCache().len() != 2 {
		t.Fatalf("cache len = %d, want 2", p.warmCache().len())
	}
}

func TestWarmAuditTTLExpirationAndLRUEviction(t *testing.T) {
	now := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	var removed []string
	var mu sync.Mutex
	removeFn := func(_, work string) {
		mu.Lock()
		removed = append(removed, work)
		mu.Unlock()
	}
	cache := newWarmAuditCache(3, func() time.Time { return now }, removeFn)

	// Retain 3 leases at t=0, t=1m, t=2m.
	if _, ok := cache.retain(nil, "/bare/a.git", "pr:1", "cursor", "m", "/work/job1-warm-a", "s1", "sha1", 5*time.Minute); !ok {
		t.Fatal("retain pr:1 failed")
	}
	now = now.Add(time.Minute)
	if _, ok := cache.retain(nil, "/bare/a.git", "pr:2", "cursor", "m", "/work/job2-warm-b", "s2", "sha2", 5*time.Minute); !ok {
		t.Fatal("retain pr:2 failed")
	}
	now = now.Add(time.Minute)
	if _, ok := cache.retain(nil, "/bare/a.git", "pr:3", "cursor", "m", "/work/job3-warm-c", "s3", "sha3", 5*time.Minute); !ok {
		t.Fatal("retain pr:3 failed")
	}

	// Touch pr:1 so pr:2 becomes the least-recently-used idle lease.
	now = now.Add(time.Minute)
	l1, sid, ok := cache.acquire("/bare/a.git", "pr:1", "cursor", "m", "s1")
	if !ok || sid != "s1" {
		t.Fatalf("acquire pr:1: ok=%v sid=%q", ok, sid)
	}
	if _, ok := cache.retain(l1, "/bare/a.git", "pr:1", "cursor", "m", "/work/job1-warm-a", "s1", "sha1b", 5*time.Minute); !ok {
		t.Fatal("re-retain pr:1 failed")
	}

	// Retain pr:4 -> exceeds cap of 3 -> must evict oldest idle lease (pr:2).
	now = now.Add(time.Minute)
	if _, ok := cache.retain(nil, "/bare/a.git", "pr:4", "cursor", "m", "/work/job4-warm-d", "s4", "sha4", 5*time.Minute); !ok {
		t.Fatal("retain pr:4 failed")
	}
	if cache.len() != 3 {
		t.Fatalf("cache len = %d, want 3", cache.len())
	}
	if !slices.Equal(removed, []string{"/work/job2-warm-b"}) {
		t.Fatalf("evicted = %v, want [/work/job2-warm-b]", removed)
	}

	// Mark pr:3 inUse so it must NOT be evicted or expired while active.
	l3, _, ok := cache.acquire("/bare/a.git", "pr:3", "cursor", "m", "s3")
	if !ok {
		t.Fatal("acquire pr:3 failed")
	}
	// Advance past everyone's TTL: reapExpired must reap pr:1 and pr:4, but leave in-use pr:3 alone.
	now = now.Add(10 * time.Minute)
	n := cache.reapExpired()
	if n != 2 {
		t.Fatalf("reapExpired = %d, want 2", n)
	}
	if cache.len() != 1 || !cache.ownsPath("/work/job3-warm-c") {
		t.Fatalf("in-use lease was evicted by reapExpired: len=%d", cache.len())
	}
	// Releasing an already-expired in-use lease immediately evicts and removes it.
	cache.releaseIdle(l3)
	if cache.len() != 0 || !slices.Contains(removed, "/work/job3-warm-c") {
		t.Fatalf("expired lease not removed on releaseIdle: len=%d removed=%v", cache.len(), removed)
	}
}

func TestWarmAuditFallbackOnResumeFailure(t *testing.T) {
	t.Run("resume error falls back once to fresh cold checkout", func(t *testing.T) {
		rec := fakeCLI(t, "cursor-agent", `#!/bin/sh
nfile="$FAKE_OUT/count"
n=0
if [ -f "$nfile" ]; then n=$(cat "$nfile"); fi
n=$((n+1))
echo "$n" > "$nfile"
pwd > "$FAKE_OUT/pwd.$n"
printf '%s\n' "$@" > "$FAKE_OUT/args.$n"
for last; do true; done
printf '%s' "$last" > "$FAKE_OUT/prompt.$n"
for a in "$@"; do
  if [ "$a" = "--resume" ]; then
    printf '%s\n' '{"type":"result","subtype":"error","is_error":true,"result":"session not found"}'
    exit 1
  fi
done
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-fresh-%s","result":"{\"findings\":[]}"}\n' "$n"
`)

		r := newFollowUpRepo(t)
		c1 := r.commit("f1.txt", "one\n")
		p := newTestProc(t)

		// Pass 1: create warm lease.
		o1 := p.execAgent(context.Background(), &jobRun{id: 501, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
			CLI: "cursor", Model: "grok-4.7-high", Prompt: "FULL_PREAMBLE_FOR_COLD_FALLBACK", Repo: r.dir, Base: "feature", DiffFrom: "main", JSONSchema: `{"type":"object"}`, WarmKey: "pr:99",
		})
		if o1.State != "done" {
			t.Fatalf("pass 1: %+v", o1)
		}
		oldWork := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.1")))

		// Pass 2: resume fails -> falls back once to fresh worktree with full prompt and succeeds.
		r.commit("b.txt", "two\n")
		run2 := &jobRun{id: 502, timeout: time.Minute, out: newLogSink()}
		o2 := p.execAgent(context.Background(), run2, "audit", agentJob{
			CLI: "cursor", Model: "grok-4.7-high", Prompt: "FULL_PREAMBLE_FOR_COLD_FALLBACK", Repo: r.dir, Base: "feature", DiffFrom: "main", DiffOver: c1, OverPrompt: "FOLLOWUP", JSONSchema: `{"type":"object"}`, WarmKey: "pr:99", ResumeSession: "sess-fresh-1",
		})
		if o2.State != "done" {
			t.Fatalf("pass 2 failed instead of falling back: %+v\nlog:\n%s", o2, run2.out.text())
		}
		res2 := o2.Result.(map[string]any)
		if res2["warm_reused"] != false || res2["warm_session"] != "sess-fresh-3" {
			t.Fatalf("pass 2 warm result = %v, want warm_reused=false warm_session=sess-fresh-3", res2)
		}
		// Attempt 2 was the failed resume in oldWork; Attempt 3 was the fresh cold fallback in a new worktree.
		if strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "count"))) != "3" {
			t.Fatalf("expected 3 total CLI calls (initial + failed resume + 1 cold fallback)")
		}
		newWork := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.3")))
		if newWork == oldWork {
			t.Fatalf("cold fallback reused evicted worktree %q", oldWork)
		}
		if _, err := os.Stat(oldWork); !os.IsNotExist(err) {
			t.Errorf("evicted warm worktree %q was not removed", oldWork)
		}
		if _, err := os.Stat(newWork); err != nil {
			t.Errorf("new retained worktree %q missing after fallback: %v", newWork, err)
		}
		if args3 := mustReadFile(t, filepath.Join(rec, "args.3")); strings.Contains(args3, "--resume") {
			t.Errorf("cold fallback still passed --resume:\n%s", args3)
		}
		if p3 := mustReadFile(t, filepath.Join(rec, "prompt.3")); !strings.Contains(p3, "FULL_PREAMBLE_FOR_COLD_FALLBACK") {
			t.Errorf("cold fallback did not send full original prompt:\n%s", p3)
		}
		if !strings.Contains(run2.out.text(), "falling back to a fresh cold checkout") {
			t.Errorf("log missing fallback note:\n%s", run2.out.text())
		}
	})

	t.Run("invalid JSON on resume triggers cold fallback", func(t *testing.T) {
		rec := fakeCLI(t, "cursor-agent", `#!/bin/sh
nfile="$FAKE_OUT/count"
n=0
if [ -f "$nfile" ]; then n=$(cat "$nfile"); fi
n=$((n+1))
echo "$n" > "$nfile"
for a in "$@"; do
  if [ "$a" = "--resume" ]; then
    printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"not valid json at all"}'
    exit 0
  fi
done
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s-%s","result":"{\"findings\":[]}"}\n' "$n"
`)
		r := newFollowUpRepo(t)
		r.commit("f1.txt", "one\n")
		p := newTestProc(t)
		o1 := p.execAgent(context.Background(), &jobRun{id: 511, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
			CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: r.dir, Base: "feature", DiffFrom: "main", JSONSchema: `{"type":"object"}`, WarmKey: "pr:100",
		})
		if o1.State != "done" {
			t.Fatalf("pass 1: %+v", o1)
		}
		o2 := p.execAgent(context.Background(), &jobRun{id: 512, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
			CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: r.dir, Base: "feature", DiffFrom: "main", JSONSchema: `{"type":"object"}`, WarmKey: "pr:100", ResumeSession: "s-1",
		})
		if o2.State != "done" {
			t.Fatalf("pass 2: %+v", o2)
		}
		res2 := o2.Result.(map[string]any)
		if res2["warm_reused"] != false || string(res2["structured"].(json.RawMessage)) != `{"findings":[]}` {
			t.Fatalf("pass 2 result = %+v", res2)
		}
		if strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "count"))) != "3" {
			t.Fatalf("expected 3 calls (initial + invalid-JSON resume + cold fallback)")
		}
	})

	t.Run("quota exhaustion on resume does not retry cold", func(t *testing.T) {
		rec := fakeCLI(t, "cursor-agent", `#!/bin/sh
nfile="$FAKE_OUT/count"
n=0
if [ -f "$nfile" ]; then n=$(cat "$nfile"); fi
n=$((n+1))
echo "$n" > "$nfile"
pwd > "$FAKE_OUT/pwd.$n"
for a in "$@"; do
  if [ "$a" = "--resume" ]; then
    printf '%s\n' '{"type":"result","subtype":"error","is_error":true,"result":"You have hit your usage limit"}'
    exit 1
  fi
done
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s-ok","result":"{\"findings\":[]}"}\n'
`)
		r := newFollowUpRepo(t)
		r.commit("f1.txt", "one\n")
		p := newTestProc(t)
		o1 := p.execAgent(context.Background(), &jobRun{id: 521, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
			CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: r.dir, Base: "feature", DiffFrom: "main", JSONSchema: `{"type":"object"}`, WarmKey: "pr:101",
		})
		if o1.State != "done" {
			t.Fatalf("pass 1: %+v", o1)
		}
		oldWork := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.1")))
		o2 := p.execAgent(context.Background(), &jobRun{id: 522, timeout: time.Minute, out: newLogSink()}, "audit", agentJob{
			CLI: "cursor", Model: "grok-4.7-high", Prompt: "Audit", Repo: r.dir, Base: "feature", DiffFrom: "main", JSONSchema: `{"type":"object"}`, WarmKey: "pr:101", ResumeSession: "s-ok",
		})
		if o2.State != "failed" || !strings.Contains(o2.Error, "usage limit") {
			t.Fatalf("pass 2 = %+v, want usage limit failure", o2)
		}
		if strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "count"))) != "2" {
			t.Fatalf("quota failure should not retry cold (count=%s)", mustReadFile(t, filepath.Join(rec, "count")))
		}
		if _, err := os.Stat(oldWork); !os.IsNotExist(err) {
			t.Errorf("failed job should remove worktree %q", oldWork)
		}
	})
}

func TestWarmAuditOrphanCleanupAndCloseAll(t *testing.T) {
	p := newTestProc(t)
	r := newFollowUpRepo(t)
	sha := r.commit("f1.txt", "one\n")
	bare, err := p.ensureClone(context.Background(), newRun(time.Minute), r.dir)
	if err != nil {
		t.Fatal(err)
	}
	workRoot := filepath.Join(p.cacheDir(), "work")
	if err := os.MkdirAll(workRoot, 0o750); err != nil {
		t.Fatal(err)
	}

	// Create two orphaned warm worktrees and one non-warm worktree (e.g. gateway handoff).
	orphan1 := filepath.Join(workRoot, "job99-warm-orphan1")
	orphan2 := filepath.Join(workRoot, "warm-orphan2")
	regular := filepath.Join(workRoot, "job88-regular")
	active := filepath.Join(workRoot, "job77-warm-active")
	for _, w := range []string{orphan1, orphan2, regular, active} {
		if _, err := p.git(context.Background(), bare, "worktree", "add", "--detach", "--quiet", w, sha); err != nil {
			t.Fatalf("worktree add %s: %v", w, err)
		}
	}
	// Register active in warmCache so orphan reaping skips it.
	if _, ok := p.warmCache().retain(nil, bare, "pr:77", "cursor", "grok-4.7-high", active, "sess-77", sha, time.Hour); !ok {
		t.Fatal("retain active failed")
	}

	n := p.reapOrphanedWarmWorktrees(context.Background())
	if n != 2 {
		t.Fatalf("reapOrphanedWarmWorktrees = %d, want 2", n)
	}
	for _, gone := range []string{orphan1, orphan2} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("orphan %q still exists", gone)
		}
	}
	for _, kept := range []string{regular, active} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("expected %q to stay, got err=%v", kept, err)
		}
	}

	// Shutdown closeAll removes retained warm worktree, leaving regular untouched.
	if closed := p.warmCache().closeAll(); closed != 1 {
		t.Fatalf("closeAll = %d, want 1", closed)
	}
	if _, err := os.Stat(active); !os.IsNotExist(err) {
		t.Errorf("active warm worktree %q still exists after closeAll", active)
	}
	if _, err := os.Stat(regular); err != nil {
		t.Errorf("regular worktree %q was touched by closeAll: %v", regular, err)
	}
	p.cleanupWorktree(bare, regular)
}

func TestWarmAuditSweepGoroutine(t *testing.T) {
	var count atomic.Int32
	now := time.Now()
	var mu sync.Mutex
	cache := newWarmAuditCache(4, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}, func(_, _ string) {
		count.Add(1)
	})
	if _, ok := cache.retain(nil, "/bare/x.git", "pr:1", "claude", "sonnet", "/work/job1-warm-x", "s1", "sha", time.Second); !ok {
		t.Fatal("retain failed")
	}
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	if got := cache.reapExpired(); got != 1 || count.Load() != 1 {
		t.Fatalf("reapExpired = %d, remove count = %d, want 1", got, count.Load())
	}
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// TestReapOrphanedWarmWorktreesSkipsLiveOtherRunner verifies Audit #5295.5 and
// 5456.5 / c10929: a runner starting in a shared cache directory must NOT
// delete a warm worktree owned by another live runner process (encoded
// atomically in the directory name via -p<pid>- so even a freshly created
// empty directory before git worktree add is protected with zero race window)
// or one with a live child process running inside it, while still reaping
// genuine orphans from dead runners.
func TestReapOrphanedWarmWorktreesSkipsLiveOtherRunner(t *testing.T) {
	p := newTestProc(t)
	r := newFollowUpRepo(t)
	sha := r.commit("f1.txt", "one\n")
	bare, err := p.ensureClone(context.Background(), newRun(time.Minute), r.dir)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := p.cacheDir()
	workRoot := filepath.Join(cacheDir, "work")
	if err := os.MkdirAll(workRoot, 0o750); err != nil {
		t.Fatal(err)
	}

	// Verify warmWorktreePrefix matches both the warm-name and owner-PID regexes.
	prefix := warmWorktreePrefix(42)
	if !warmWorktreeNameRE.MatchString(prefix + "abc") {
		t.Fatalf("warmWorktreePrefix %q does not match warmWorktreeNameRE", prefix)
	}
	if m := warmWorktreePIDRE.FindStringSubmatch(prefix + "abc"); len(m) != 2 || m[1] != fmt.Sprintf("%d", os.Getpid()) {
		t.Fatalf("warmWorktreePIDRE(%q) = %v, want pid %d", prefix+"abc", m, os.Getpid())
	}

	// Start a live dummy process to act as another runner PID.
	otherRunner := exec.Command("sleep", "30")
	if err := otherRunner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = otherRunner.Process.Kill()
		_ = otherRunner.Wait()
	})

	// Freshly created empty directory (before git worktree add or any child
	// process) with another live runner's PID embedded in its name: zero race window.
	otherLiveEmpty := filepath.Join(workRoot, fmt.Sprintf("job101-warm-p%d-otherlive", otherRunner.Process.Pid))
	if err := os.Mkdir(otherLiveEmpty, 0o700); err != nil {
		t.Fatal(err)
	}

	childLive := filepath.Join(workRoot, "job102-warm-childlive")
	// Use a short-lived exited process to obtain a guaranteed dead PID.
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	deadOrphan := filepath.Join(workRoot, fmt.Sprintf("job103-warm-p%d-deadorphan", exited.Process.Pid))
	for _, w := range []string{childLive, deadOrphan} {
		if _, err := p.git(context.Background(), bare, "worktree", "add", "--detach", "--quiet", w, sha); err != nil {
			t.Fatalf("worktree add %s: %v", w, err)
		}
	}

	// Start a live child process whose cwd is inside childLive (no -p<pid>- tag,
	// simulating an older runner binary before the PID-tagged naming).
	liveChild := exec.Command("sleep", "30")
	liveChild.Dir = childLive
	if err := liveChild.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = liveChild.Process.Kill()
		_ = liveChild.Wait()
	})

	// A second runner starting on the same CacheDir reaps ONLY deadOrphan.
	p2 := &runnerProc{opts: runnerOpts{CacheDir: cacheDir}}
	if removed := p2.reapOrphanedWarmWorktrees(context.Background()); removed != 1 {
		t.Fatalf("reapOrphanedWarmWorktrees = %d, want 1 (only deadOrphan)", removed)
	}
	if _, err := os.Stat(deadOrphan); !os.IsNotExist(err) {
		t.Errorf("deadOrphan still exists")
	}
	for _, kept := range []string{otherLiveEmpty, childLive} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("live worktree %q was deleted by second runner: %v", kept, err)
		}
	}
	// Verify liveChild is still alive (not SIGKILLed).
	if !processAlive(liveChild.Process.Pid) {
		t.Errorf("live child process in %q was killed by second runner", childLive)
	}
}

// TestWarmAuditRetentionNegativeGates verifies Audit #5295.10: unsupported CLI
// names, zero/negative TTLs, and non-read-only / gateway jobs retain no lease.
func TestWarmAuditRetentionNegativeGates(t *testing.T) {
	cache := newWarmAuditCache(4, time.Now, nil)
	if _, ok := cache.retain(nil, "/bare/x.git", "pr:1", "codex", "gpt-5", "/work/job1-warm-x", "s1", "sha", time.Minute); ok {
		t.Fatal("unsupported CLI codex must not retain a warm lease")
	}
	if _, ok := cache.retain(nil, "/bare/x.git", "pr:1", "gateway", "audit", "/work/job1-warm-x", "s1", "sha", time.Minute); ok {
		t.Fatal("gateway CLI must not retain a warm lease")
	}
	if _, ok := cache.retain(nil, "/bare/x.git", "pr:1", "cursor", "grok-4.7-medium", "/work/job1-warm-x", "s1", "sha", 0); ok {
		t.Fatal("zero TTL must not retain a warm lease")
	}
	if _, ok := cache.retain(nil, "/bare/x.git", "pr:1", "cursor", "grok-4.7-medium", "/work/job1-warm-x", "s1", "sha", -time.Second); ok {
		t.Fatal("negative TTL must not retain a warm lease")
	}
	if got := warmAuditTTL("cursor", -1); got != 0 {
		t.Fatalf("warmAuditTTL(cursor, -1) = %v, want 0", got)
	}
	if warmAuditCLISupported("codex") || warmAuditCLISupported("gateway") || !warmAuditCLISupported("CURSOR") || !warmAuditCLISupported(" claude ") || !warmAuditCLISupported("antigravity") {
		t.Fatal("warmAuditCLISupported mismatch with core.WarmAuditCLISupported")
	}
	// Audit 6989.22: warmAuditTTL default must match core.WarmAuditDefaultTTLSecs for every CLI.
	for _, cli := range []string{"cursor", "claude", "antigravity", "other"} {
		want := time.Duration(core.WarmAuditDefaultTTLSecs(cli)) * time.Second
		if got := warmAuditTTL(cli, 0); got != want {
			t.Errorf("warmAuditTTL(%q, 0) = %v, want %v (core.WarmAuditDefaultTTLSecs)", cli, got, want)
		}
	}
}

// A job that carries WarmKey but names no ResumeSession asks for a cold run
// whose session is kept under the key: the server has no lease on record for
// it (the earlier audit's answer was unreadable, or its lease expired by the
// server's clock). The lease this runner still holds is not resumed, and the
// cold run's session takes its place (Audit #5381.3).
func TestWarmAuditKeyAloneRunsCold(t *testing.T) {
	rec := fakeCLI(t, "cursor-agent", `#!/bin/sh
nfile="$FAKE_OUT/count"
n=0
if [ -f "$nfile" ]; then n=$(cat "$nfile"); fi
n=$((n+1))
echo "$n" > "$nfile"
pwd > "$FAKE_OUT/pwd.$n"
printf '%s\n' "$@" > "$FAKE_OUT/args.$n"
for last; do true; done
printf '%s' "$last" > "$FAKE_OUT/prompt.$n"
printf '%s\n' "{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"sess-$n\"}"
printf '%s\n' "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"session_id\":\"sess-$n\",\"result\":\"{\\\"findings\\\":[]}\",\"usage\":{\"inputTokens\":100,\"outputTokens\":20}}"
`)
	r := newFollowUpRepo(t)
	c1 := r.commit("f1.txt", "one\n")
	p := newTestProc(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	job := agentJob{CLI: "cursor", Model: "grok-4.7-medium", Prompt: "FULL_PREAMBLE", Repo: r.dir, Base: "feature", DiffFrom: "main", JSONSchema: `{"type":"object"}`, WarmKey: "pr:7"}

	o1 := p.execAgent(context.Background(), &jobRun{id: 601, timeout: time.Minute, out: newLogSink()}, "audit", job)
	if o1.State != "done" || o1.Result.(map[string]any)["warm_session"] != "sess-1" {
		t.Fatalf("pass 1: %+v", o1)
	}
	pwd1 := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.1")))

	// The follow-up names no session, well inside the lease's TTL here.
	r.commit("f2.txt", "two\n")
	now = now.Add(2 * time.Minute)
	job.DiffOver, job.OverPrompt = c1, "FOLLOW-UP"
	o2 := p.execAgent(context.Background(), &jobRun{id: 602, timeout: time.Minute, out: newLogSink()}, "audit", job)
	if o2.State != "done" {
		t.Fatalf("pass 2: %+v", o2)
	}
	res2 := o2.Result.(map[string]any)
	if res2["warm_reused"] != false || res2["warm_session"] != "sess-2" {
		t.Fatalf("pass 2 warm result = %v, want a cold run kept as sess-2", res2)
	}
	if args2 := mustReadFile(t, filepath.Join(rec, "args.2")); strings.Contains(args2, "--resume") {
		t.Errorf("pass 2 resumed a session the server did not name:\n%s", args2)
	}
	if p2 := mustReadFile(t, filepath.Join(rec, "prompt.2")); !strings.Contains(p2, "FULL_PREAMBLE") {
		t.Errorf("pass 2 ran cold on a compacted prompt:\n%s", p2)
	}
	pwd2 := strings.TrimSpace(mustReadFile(t, filepath.Join(rec, "pwd.2")))
	if pwd2 == pwd1 {
		t.Fatalf("pass 2 reused the unnamed lease's worktree %q", pwd1)
	}
	if _, err := os.Stat(pwd1); !os.IsNotExist(err) {
		t.Errorf("the replaced lease's worktree %q is still on disk: %v", pwd1, err)
	}
	if n := p.warmCache().len(); n != 1 {
		t.Fatalf("leases = %d, want the cold run's alone", n)
	}

	// The session the server now names (the cold run's) is resumed.
	job.ResumeSession = "sess-2"
	o3 := p.execAgent(context.Background(), &jobRun{id: 603, timeout: time.Minute, out: newLogSink()}, "audit", job)
	if o3.State != "done" || o3.Result.(map[string]any)["warm_reused"] != true {
		t.Fatalf("pass 3: %+v", o3)
	}
	if args3 := mustReadFile(t, filepath.Join(rec, "args.3")); !strings.Contains(args3, "--resume\nsess-2\n") {
		t.Errorf("pass 3 args missing --resume sess-2:\n%s", args3)
	}
}

// A server-supplied ResumeSession that differs from the lease's own session
// belongs to another runner or audit: acquire must decline (cold run) and leave
// the idle lease intact (Audit #5306.2).
func TestWarmAuditAcquireRejectsMismatchedSession(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := newWarmAuditCache(3, func() time.Time { return now }, func(string, string) {})
	if _, ok := cache.retain(nil, "/bare/a.git", "pr:1", "cursor", "m", "/work/job1-warm-a", "cur-sess-1", "sha1", 5*time.Minute); !ok {
		t.Fatal("retain failed")
	}
	if _, _, ok := cache.acquire("/bare/a.git", "pr:1", "cursor", "m", "other-id"); ok {
		t.Fatal("acquire adopted a mismatched requested session")
	}
	l, sid, ok := cache.acquire("/bare/a.git", "pr:1", "cursor", "m", "cur-sess-1")
	if !ok || sid != "cur-sess-1" || l == nil {
		t.Fatalf("matching session: ok=%v sid=%q", ok, sid)
	}
}

func TestWarmAuditTTLBoundaries(t *testing.T) {
	cases := []struct {
		cli  string
		secs int
		want time.Duration
	}{
		{"cursor", -5, 0},
		{"cursor", 0, warmAuditDefaultCursorTTL},
		{"claude", 0, warmAuditDefaultClaudeTTL},
		{"antigravity", 0, warmAuditDefaultAntigravityTTL},
		{"other", 0, warmAuditDefaultOtherTTL},
		{"cursor", 900, 15 * time.Minute},
		{"cursor", int((warmAuditMaxTTL + time.Hour) / time.Second), warmAuditMaxTTL},
	}
	for _, c := range cases {
		if got := warmAuditTTL(c.cli, c.secs); got != c.want {
			t.Errorf("warmAuditTTL(%q, %d) = %v, want %v", c.cli, c.secs, got, c.want)
		}
	}
}

func TestExtractAuditLedgerBranches(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"pr ledger with end marker": {
			"head\nPoints already raised on this change:\n- a\nThe list narrows nothing you read or report.\ntail",
			"Points already raised on this change:\n- a\nThe list narrows nothing you read or report.",
		},
		"pr ledger cut at next section": {
			"head\nPoints already raised on this change:\n- a\n## Diff\nbody",
			"Points already raised on this change:\n- a",
		},
		"pr ledger to end": {
			"head\nPoints already raised on this change:\n- a\n",
			"Points already raised on this change:\n- a",
		},
		"earlier rounds with end marker": {
			"x\nEarlier review rounds of this change raised these:\n- b\n</earlier>\nmore",
			"Earlier review rounds of this change raised these:\n- b\n</earlier>",
		},
		"earlier rounds cut at next section": {
			"x\nEarlier review rounds of this change raised these:\n- b\n## Diff\nz",
			"Earlier review rounds of this change raised these:\n- b",
		},
		"earlier rounds to end": {
			"x\nEarlier review rounds of this change raised these:\n- b\n",
			"Earlier review rounds of this change raised these:\n- b",
		},
		"no ledger": {"just a prompt", ""},
	}
	for name, c := range cases {
		if got := extractAuditLedger(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestWarmWorktreeBareRepoPathEscape(t *testing.T) {
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	outside := t.TempDir()
	mk := func(bare string) string {
		gd := filepath.Join(bare, "worktrees", "w1")
		if err := os.MkdirAll(gd, 0o755); err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, ".git"), []byte("gitdir: "+gd+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return work
	}
	inside := filepath.Join(root, "repos", "a.git")
	if got := warmWorktreeBareRepo(mk(inside), root); got != inside {
		t.Fatalf("inside cacheRoot: got %q, want %q", got, inside)
	}
	if got := warmWorktreeBareRepo(mk(filepath.Join(outside, "evil.git")), root); got != "" {
		t.Fatalf("gitdir outside cacheRoot must be rejected, got %q", got)
	}
	if got := warmWorktreeBareRepo(t.TempDir(), root); got != "" {
		t.Fatalf("missing .git: got %q", got)
	}
}
