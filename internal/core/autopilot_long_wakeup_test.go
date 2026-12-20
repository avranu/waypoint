package core

import (
	"strings"
	"testing"
	"time"
)

// A T3 delegated-task wakeup whose wrapper pushes its header past the
// timeline excerpt is still no person's prompt to autopilot: the full text
// lives in the event's data (audit 5246.1).
func TestLongWrappedWakeupIsNotAPersonsPrompt(t *testing.T) {
	a := newSweepEnv(t)
	wakeup := "<t3_code_instructions>\n" + strings.Repeat("Mode: Default. ", 40) + "\n</t3_code_instructions>\n\n<user_request>\n" +
		"Delegated task node:delegated-task:command%3Amcp%3A123 (Check) in child thread thread:delegated-task:command%3Amcp%3A123 [completed]. Use task_status to read the result.\n</user_request>"
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-long-wakeup", "SessionStart", func(h *HookEvent) { h.Source = "startup"; h.Cwd = "/tmp/wt-long" }),
		hook("box", "t3-long-wakeup", "UserPromptSubmit", func(h *HookEvent) { h.Cwd = "/tmp/wt-long"; h.Prompt = wakeup }),
	})
	if err != nil {
		t.Fatalf("SessionHook: %v", err)
	}
	var detail, data string
	if err := a.s.db.R.QueryRow(`SELECT detail, data FROM session_events WHERE session_id = ? AND kind = 'prompt'`, res.Session).Scan(&detail, &data); err != nil {
		t.Fatal(err)
	}
	if isHarnessPrompt(pasteText(detail)) {
		t.Fatalf("test needs the excerpt cut before the header; detail = %q", detail)
	}
	if p, err := a.s.promptedAfterStop(a.ctx, res.Session, 0); err != nil || p != 0 {
		t.Fatalf("promptedAfterStop = %d, %v; want 0", p, err)
	}
	if own, err := autopilotStartedUntouched(a.ctx, a.s.db.R, res.Session); err != nil || own {
		t.Fatalf("autopilotStartedUntouched = %v, %v; want false (no kickoff)", own, err)
	}
	if got := a.s.personPrompts(a.ctx, res.Session, 0); got != "" {
		t.Fatalf("personPrompts = %q, want none", got)
	}

	// Quota ownership (sessionOwners / promptOwner) must also read the full
	// prompt text from data so a long wrapped wakeup never flips an
	// autopilot-owned session to the person (audit 5090.1 / 5246.1).
	autoRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-long-wakeup-auto", "SessionStart", func(h *HookEvent) { h.Source = "startup"; h.Cwd = "/tmp/wt-long-auto" }),
		hook("box", "t3-long-wakeup-auto", "UserPromptSubmit", func(h *HookEvent) { h.Cwd = "/tmp/wt-long-auto"; h.Prompt = AutopilotPromptMark + ": work on WP-1" }),
	})
	if err != nil {
		t.Fatalf("SessionHook autopilot kickoff: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE session_events SET typed_kind = ? WHERE session_id = ? AND kind = 'prompt'`, TypedKickoff, autoRes.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-long-wakeup-auto", "UserPromptSubmit", func(h *HookEvent) { h.Cwd = "/tmp/wt-long-auto"; h.Prompt = wakeup }),
	}); err != nil {
		t.Fatalf("SessionHook wakeup: %v", err)
	}
	line, sid, err := a.s.sessionOwners(a.ctx, a.ag.ID(), "box", "t3-long-wakeup-auto", a.clockNow().Add(time.Minute).UnixMilli())
	if err != nil || sid != autoRes.Session {
		t.Fatalf("sessionOwners = (%v, %d, %v), want sid=%d", line, sid, err, autoRes.Session)
	}
	if len(line) == 0 || !line[len(line)-1].auto {
		t.Fatalf("long wrapped wakeup flipped quota ownership to the person: %+v", line)
	}
}
