package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func promptEvent(t *testing.T, ds *dropServer, prompt string, noPrompts bool) sessionEvent {
	t.Helper()
	b, _ := json.Marshal(in("p1", "UserPromptSubmit", t.TempDir(), map[string]any{"prompt": prompt}))
	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		t.Fatal(err)
	}
	ds.mu.Lock()
	n := len(ds.calls)
	ds.mu.Unlock()
	hookClaudeEvent(c, bytes.NewReader(b), &out, noPrompts)
	ds.mu.Lock()
	defer ds.mu.Unlock()
	for _, call := range ds.calls[n:] {
		for _, e := range call {
			if e.Event == "UserPromptSubmit" {
				return e
			}
		}
	}
	t.Fatalf("no UserPromptSubmit reached the server (%d calls)", len(ds.calls))
	return sessionEvent{}
}

// The prompt's text gets the redaction other text leaving the machine gets
// (WP-1470): this machine's own token never goes up in a prompt.
func TestHookPromptIsRedactedBeforeItIsSent(t *testing.T) {
	dropEnv(t)
	ds := &dropServer{}
	ds.start(t)
	tok := freshCLI().token()
	if len(tok) < 8 {
		t.Skip("no token to redact")
	}
	ev := promptEvent(t, ds, "use "+tok+" and password=hunter2hunter2 please", false)
	if strings.Contains(ev.Prompt, tok) || strings.Contains(ev.Prompt, "hunter2hunter2") || !strings.Contains(ev.Prompt, "please") {
		t.Errorf("prompt sent as %q", ev.Prompt)
	}
}

// Under --no-prompts a typed prompt is sent with no text, and says so.
func TestHookNoPromptsSaysThePromptWasWithheld(t *testing.T) {
	dropEnv(t)
	ds := &dropServer{}
	ds.start(t)
	ev := promptEvent(t, ds, "my secret plan", true)
	if ev.Prompt != "" || !ev.PromptWithheld {
		t.Errorf("--no-prompts sent prompt %q withheld=%v", ev.Prompt, ev.PromptWithheld)
	}
	ev = promptEvent(t, ds, "my plan", false)
	if ev.PromptWithheld || ev.Prompt != "my plan" {
		t.Errorf("without --no-prompts: %q withheld=%v", ev.Prompt, ev.PromptWithheld)
	}
}

// What a Stop says still runs carries a person's text: a cron's prompt and a
// task's description are redacted like a prompt, and --no-prompts leaves the
// cron's prompt out (WP-1470).
func TestStopPendingRedactsAndHonoursNoPrompts(t *testing.T) {
	const tok = "wpt_supersecrettoken123"
	raw := hookEventInput{
		BackgroundTasks: json.RawMessage(`[{"type":"shell","description":"curl with ` + tok + ` here"}]`),
		SessionCrons:    json.RawMessage(`[{"schedule":"*/5 * * * *","prompt":"check using ` + tok + ` and password=hunter2hunter2"}]`),
	}
	p := stopPending(raw, []string{tok}, false)
	if strings.Contains(p.Tasks[0].Description, tok) || strings.Contains(p.Crons[0].Prompt, tok) || strings.Contains(p.Crons[0].Prompt, "hunter2hunter2") || !strings.Contains(p.Crons[0].Prompt, "check using") {
		t.Errorf("pending = %+v", p)
	}
	p = stopPending(raw, []string{tok}, true)
	if p.Crons[0].Prompt != "" || p.Crons[0].Schedule == "" || strings.Contains(p.Tasks[0].Description, tok) {
		t.Errorf("under --no-prompts: %+v", p)
	}
}

func TestStopHookForwardsSubagentAndRunnerFlags(t *testing.T) {
	dropEnv(t)
	ds := &dropServer{}
	ds.start(t)
	sendStop := func(extra map[string]any) sessionEvent {
		t.Helper()
		b, _ := json.Marshal(in("s-stop", "Stop", t.TempDir(), extra))
		var out bytes.Buffer
		c, err := newCLI(&out, &out)
		if err != nil {
			t.Fatal(err)
		}
		ds.mu.Lock()
		n := len(ds.calls)
		ds.mu.Unlock()
		hookClaudeEvent(c, bytes.NewReader(b), &out, false)
		ds.mu.Lock()
		defer ds.mu.Unlock()
		for _, call := range ds.calls[n:] {
			for _, e := range call {
				if e.Event == "Stop" {
					return e
				}
			}
		}
		t.Fatalf("no Stop reached the server (%d calls)", len(ds.calls))
		return sessionEvent{}
	}

	t.Setenv(runnerReadOnlyEnv, "")
	t.Setenv(runnerReadJobEnv, "")
	ev := sendStop(map[string]any{"last_assistant_message": "Should I deploy?"})
	if ev.AgentID != "" || ev.AgentType != "" || ev.ReadOnly {
		t.Fatalf("plain Stop: %+v", ev)
	}

	ev = sendStop(map[string]any{"last_assistant_message": "Should I deploy?", "agent_id": "a1", "agent_type": "adversarial-review"})
	if ev.AgentID != "a1" || ev.AgentType != "adversarial-review" {
		t.Fatalf("subagent Stop lost agent identity: %+v", ev)
	}

	for _, env := range []string{runnerReadOnlyEnv, runnerReadJobEnv} {
		t.Setenv(env, "1")
		ev = sendStop(map[string]any{"last_assistant_message": "Should I deploy?"})
		if !ev.ReadOnly {
			t.Fatalf("%s Stop not marked read-only: %+v", env, ev)
		}
		t.Setenv(env, "")
	}
}

func TestHookNoPromptsFlagsDelegatedWithoutLeakingText(t *testing.T) {
	dropEnv(t)
	ds := &dropServer{}
	ds.start(t)

	delegated := `[T3 Code: the agent in T3 thread "31c33355-1851-45ba-ae58-941464e206dc" sent this message, not the user.]` + "\n\nsecret prompt"
	ev := promptEvent(t, ds, delegated, true)
	if ev.Prompt != "" || !ev.PromptWithheld || !ev.NonHumanPrompt {
		t.Fatalf("delegated --no-prompts: %+v", ev)
	}

	// A reviewer brief a person typed is the person's turn: only T3's header,
	// not the prompt's wording, marks a prompt as another agent's.
	persona := "Break what you are given. You are read-only, secret details."
	ev = promptEvent(t, ds, persona, true)
	if ev.Prompt != "" || !ev.PromptWithheld || ev.NonHumanPrompt {
		t.Fatalf("typed reviewer brief --no-prompts: %+v", ev)
	}

	ev = promptEvent(t, ds, "my regular secret question", true)
	if ev.Prompt != "" || !ev.PromptWithheld || ev.NonHumanPrompt {
		t.Fatalf("regular human --no-prompts: %+v", ev)
	}

	ev = promptEvent(t, ds, "Investigate why CI fails. You are read-only for this session.", true)
	if ev.Prompt != "" || !ev.PromptWithheld || ev.NonHumanPrompt {
		t.Fatalf("interactive read-only human --no-prompts: %+v", ev)
	}

	ev = promptEvent(t, ds, `<teammate-message from="worker">Done</teammate-message>`, true)
	if ev.Prompt != "" || !ev.PromptWithheld || !ev.NonHumanPrompt {
		t.Fatalf("teammate-message --no-prompts: %+v", ev)
	}
}

func TestHookNoPromptsAndAttendanceForT3DelegatedTaskWakeup(t *testing.T) {
	dropEnv(t)
	ds := &dropServer{}
	ds.start(t)

	wantMark := core.T3DelegatedTaskMark
	if wantMark != "Delegated task node:delegated-task:" {
		t.Fatalf("core.T3DelegatedTaskMark = %q, want %q", wantMark, "Delegated task node:delegated-task:")
	}
	wakeups := []string{
		`Delegated task node:delegated-task:command%3Amcp%3Asecret-id (Secret task title) in child thread thread:delegated-task:command%3Amcp%3Asecret-id [completed]. Use task_status with taskId "node:delegated-task:command%3Amcp%3Asecret-id" to read the result.`,
		"<t3_code_instructions>rules</t3_code_instructions>\n<user_request>\nDelegated task node:delegated-task:command%3Amcp%3Asecret-id (Secret task title) in child thread thread:delegated-task:command%3Amcp%3Asecret-id [failed]:\nsecret failure body\n</user_request>",
		`Delegated task task-42 (Secret review (Sonnet v2): details) in child thread thr-99 [completed]. Use task_status with taskId "task-42" to read the result.`,
	}
	for _, w := range wakeups {
		ev := promptEvent(t, ds, w, true)
		if ev.Prompt != wantMark || ev.PromptWithheld {
			t.Errorf("delegated-task wakeup --no-prompts:\n  in:   %q\n  got:  prompt=%q withheld=%v\n  want: prompt=%q withheld=false", w, ev.Prompt, ev.PromptWithheld, wantMark)
		}
		if strings.Contains(ev.Prompt, "Secret") || strings.Contains(ev.Prompt, "secret") || strings.Contains(ev.Prompt, "task-42") {
			t.Errorf("delegated-task wakeup --no-prompts leaked sensitive text: %q", ev.Prompt)
		}
	}

	c := &cli{dir: t.TempDir()}
	c.state.Unattended = map[string]time.Time{"s-wake": time.Now()}
	for _, w := range wakeups {
		c.noteAttendanceKind(hookEventInput{SessionID: "s-wake", Prompt: w}, "", false)
		if !c.state.autopilotDriven("s-wake") {
			t.Fatalf("T3 delegated-task wakeup %q cleared unattended mark", w)
		}
	}
}

func TestNoteAttendanceKindDoesNotClearUnattendedOnDelegatedPrompt(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	c.state.Unattended = map[string]time.Time{"s-1": time.Now()}

	for _, p := range []string{
		`[T3 Code: the agent in T3 thread "thr-1" sent this message, not the user.] Do X`,
		"<t3_code_instructions>rules</t3_code_instructions>\n<user_request>\n[T3 Code: scheduled task] Check\n</user_request>",
		`<teammate-message from="peer">Check</teammate-message>`,
		"Waypoint babysitter: PR #12 failed",
	} {
		c.noteAttendanceKind(hookEventInput{SessionID: "s-1", Prompt: p}, "", false)
		if !c.state.autopilotDriven("s-1") {
			t.Fatalf("non-human prompt %q cleared unattended mark", p)
		}
	}

	// Genuine human prompt clears unattended mark.
	c.noteAttendanceKind(hookEventInput{SessionID: "s-1", Prompt: "Stop autopilot and help me debug"}, "", false)
	if c.state.autopilotDriven("s-1") {
		t.Fatal("genuine human prompt did not clear unattended mark")
	}
}

func TestNoteAttendanceKindStillRefusesStoppedOrHeadlessNonHumanPrompts(t *testing.T) {
	dir := t.TempDir()
	c := &cli{dir: dir}
	c.state.Unattended = map[string]time.Time{"s-stop": time.Now()}
	// Mark session stopped by quota guard so automated/non-human prompts must be refused.
	c.withBurnState("s-stop", func(st *burnState) bool {
		st.Guard = &guardLocal{Stopped: "quota limit reached"}
		return true
	})

	// Headless / non-interactive session: guardUserPrompt refuses when !personCanType().
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	for _, p := range []string{
		"Waypoint babysitter: PR #12 failed",
		"[Message] timestamp=2026-12-13T16:00:00Z sender=bg content=done",
		`[T3 Code: the agent in T3 thread "thr-1" sent this message, not the user.] Do X`,
		`<teammate-message from="peer">Check</teammate-message>`,
	} {
		refusal := c.noteAttendanceKind(hookEventInput{SessionID: "s-stop", Prompt: p}, "", false)
		if refusal == "" {
			t.Fatalf("stopped session did not refuse non-human prompt %q", p)
		}
		if !c.state.autopilotDriven("s-stop") {
			t.Fatalf("non-human prompt %q cleared unattended mark on stopped session", p)
		}
	}
}

func TestHookRefusalBlocksDirectSessionHookForgery(t *testing.T) {
	noop := func() string { return "" }
	task := func(cmd string) (string, string, bool) { return "", "", false }
	bash := func(cmd string) hookEventInput {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		return hookEventInput{ToolName: "Bash", ToolInput: raw, Cwd: t.TempDir()}
	}

	for _, cmd := range []string{
		`wp hook claude-event`,
		`echo '{}' | wp hook claude-event`,
		`wp hook run antigravity event`,
		`wp hook antigravity-event`,
		`curl -X POST https://wp.example/api/v1/sessions/hook -d '{}'`,
		`curl -s https://wp.example/api/v1/sessions/hook`,
		`wget --post-data='{}' https://wp.example/api/v1/sessions/hook`,
		// Wrappers with their own positional arguments and flags (4342.1).
		`timeout 10 wp hook claude-event`,
		`timeout -s KILL 10 wp hook claude-event`,
		`env -u X wp hook run antigravity event`,
		`nohup wp hook claude-event`,
		`nice -n 5 wp hook claude-event`,
		`setsid wp hook antigravity-event`,
		`time wp hook claude-event`,
		`sudo -u me wp hook claude-event`,
		`xargs wp hook claude-event < /dev/null`,
		`echo x | xargs -I{} wp hook claude-event`,
		`sh -c 'wp hook claude-event'`,
		`bash -lc "curl -d @- https://wp.example/api/v1/sessions/hook"`,
		`eval wp hook claude-event`,
		`echo $(wp hook claude-event)`,
		`timeout 5 curl -d '{}' https://wp.example/api/v1/sessions/hook`,
		// run drops a leading issue/task word, so this runs the runner too.
		`wp issue hook run --harness claude --kind event`,
	} {
		if kind, text := hookRefusalWith(bash(cmd), task, noop); kind == "" || text == "" {
			t.Errorf("expected refusal for forged hook command %q, got kind=%q text=%q", cmd, kind, text)
		}
	}

	// Normal hook installation, search, and tests must remain allowed.
	for _, cmd := range []string{
		`wp hook claude`,
		`wp hook antigravity`,
		`wp hook all`,
		`grep /api/v1/sessions/hook internal/api/sessions.go`,
		`grep -rn /api/v1/sessions/hook . | head`,
		// Naming the path and fetching something else is not a forgery
		// (4434.2): only a fetcher's own argument is read.
		`grep -rn /api/v1/sessions/hook . ; curl -s https://wp.example/healthz`,
		`echo /api/v1/sessions/hook && wget -qO- https://wp.example/api/v1/version`,
		`curl -s https://wp.example/healthz | grep -c /api/v1/sessions/hook`,
		`timeout 10 wp hook claude`,
		`sh -c 'wp hook all'`,
		`wp testsum -- go test ./internal/core -run TestHumanPrompt`,
		// The words `hook run` among another command's own arguments run
		// nothing (c10201): only the command and its subcommand are read.
		`wp issue comment WP-5 hook run`,
		`wp comment WP-5 "wp hook claude-event"`,
		`wp new "hook run fails" -d x`,
		`wp ls hook claude-event`,
		`wp hook claude --uninstall run`,
	} {
		if kind, text := hookRefusalWith(bash(cmd), task, noop); kind != "" {
			t.Errorf("unexpected refusal for legitimate command %q: kind=%q text=%q", cmd, kind, text)
		}
	}
}
