package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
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
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotWaitsEnv, "")
	t.Setenv(headlessJobEnv, "")
	ev := sendStop(map[string]any{"last_assistant_message": "Should I deploy?"})
	if ev.AgentID != "" || ev.AgentType != "" || ev.ReadOnly || ev.RunnerJob {
		t.Fatalf("plain Stop: %+v", ev)
	}

	ev = sendStop(map[string]any{"last_assistant_message": "Should I deploy?", "agent_id": "a1", "agent_type": "adversarial-review"})
	if ev.AgentID != "a1" || ev.AgentType != "adversarial-review" {
		t.Fatalf("subagent Stop lost agent identity: %+v", ev)
	}

	t.Setenv(runnerReadOnlyEnv, "1")
	ev = sendStop(map[string]any{"last_assistant_message": "Should I deploy?"})
	if !ev.ReadOnly || ev.RunnerJob {
		t.Fatalf("read-only env Stop: ReadOnly=%v RunnerJob=%v, want true/false", ev.ReadOnly, ev.RunnerJob)
	}
	t.Setenv(runnerReadOnlyEnv, "")

	t.Setenv(runnerJobEnv, "1")
	ev = sendStop(map[string]any{"last_assistant_message": "Should I deploy?"})
	if ev.ReadOnly || !ev.RunnerJob {
		t.Fatalf("runner-job env Stop: ReadOnly=%v RunnerJob=%v, want false/true", ev.ReadOnly, ev.RunnerJob)
	}
	t.Setenv(runnerJobEnv, "")

	t.Setenv(headlessJobEnv, "1")
	ev = sendStop(map[string]any{"last_assistant_message": "Should I deploy?"})
	if ev.ReadOnly || !ev.RunnerJob {
		t.Fatalf("headless env Stop: ReadOnly=%v RunnerJob=%v, want false/true", ev.ReadOnly, ev.RunnerJob)
	}
}

func TestHookNoPromptsFlagsDelegatedAndReadOnlyWithoutLeakingText(t *testing.T) {
	dropEnv(t)
	ds := &dropServer{}
	ds.start(t)

	delegated := `[T3 Code: the agent in T3 thread "31c33355-1851-45ba-ae58-941464e206dc" sent this message, not the user.]` + "\n\nsecret prompt"
	ev := promptEvent(t, ds, delegated, true)
	if ev.Prompt != "" || !ev.PromptWithheld || !ev.NonHumanPrompt {
		t.Fatalf("delegated --no-prompts: %+v", ev)
	}

	persona := "Break what you are given. You are read-only, secret details."
	ev = promptEvent(t, ds, persona, true)
	if ev.Prompt != "" || !ev.PromptWithheld || !ev.NonHumanPrompt {
		t.Fatalf("read-only persona --no-prompts: %+v", ev)
	}

	ev = promptEvent(t, ds, "my regular secret question", true)
	if ev.Prompt != "" || !ev.PromptWithheld || ev.NonHumanPrompt {
		t.Fatalf("regular human --no-prompts: %+v", ev)
	}

	ev = promptEvent(t, ds, "Investigate why CI fails. You are read-only for this session.", true)
	if ev.Prompt != "" || !ev.PromptWithheld || ev.NonHumanPrompt {
		t.Fatalf("interactive read-only human --no-prompts: %+v", ev)
	}
}
