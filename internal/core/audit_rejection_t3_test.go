package core

import (
	"log/slog"
	"strings"
	"testing"
)

// WP-2335: T3 Code Claude Agent SDK sessions can start with no model on
// SessionStart, leaving agent_sessions.model empty so rejections of Haiku
// findings were refused as "doesn't know which model". Claude sessions now
// accept their first model from an active hook or X-Waypoint-Model header
// (populated from the local transcript) before any Stop without a model, while
// enforcing the same downgrade-only, Stop model_unknown-lock, and snapshot
// anti-spoofing guards as non-Claude harnesses (WP-2036, WP-2228).

func refusedUnknown(err error) bool {
	return err != nil && strings.Contains(err.Error(), "doesn't know which model")
}

func TestClaudeEmptySessionStartFillsModelOnHeaderOrHookAndEnforcesDowngradeOnly(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	ag := *re.admin
	ag.Agent = "anthropic/claude-code"

	modelOf := func(id int64) string {
		t.Helper()
		var m string
		if err := re.s.db.R.QueryRow(`SELECT model FROM agent_sessions WHERE id = ?`, id).Scan(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// 1. SessionStart with no model creates an active Claude row with model="".
	// Mid-turn, ObserveSessionHeaderModel (from X-Waypoint-Model / Effort)
	// establishes claude-opus-5-5 (high) immediately, without waiting for Stop
	// or background transcript derivation.
	res, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "t3-claude-hdr", "SessionStart", func(ev *HookEvent) {
			ev.CLI = "claude"
			ev.Source = "startup"
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := modelOf(res.Session); m != "" {
		t.Fatalf("after empty SessionStart: model = %q, want empty", m)
	}
	re.s.ObserveSessionHeaderModel(re.ctx, &ag, res.Session, "t3-claude-hdr", "devhost", "claude-opus-5-5", "high")
	if m := modelOf(res.Session); m != "claude-opus-5-5" {
		t.Fatalf("after header model: model = %q, want claude-opus-5-5", m)
	}
	ag1 := ag
	ag1.Session = res.Session
	if err := re.reject(&ag1, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("Opus rejection after header fill: %v", err)
	}
	if f := re.finding(1); f.DecidedModel != "claude-opus-5-5" || f.DecidedEffort != "high" {
		t.Fatalf("finding 1 decided as (%q, %q), want (claude-opus-5-5, high)", f.DecidedModel, f.DecidedEffort)
	}

	// Once known, neither a header nor a hook can upgrade the model.
	re.s.ObserveSessionHeaderModel(re.ctx, &ag, res.Session, "t3-claude-hdr", "devhost", "claude-fable-5-2", "max")
	if m := modelOf(res.Session); m != "claude-opus-5-5" {
		t.Fatalf("header upgrade overwrote model to %q", m)
	}
	// A downgrade via header lowers the model and revokes Sonnet rejection authority.
	re.s.ObserveSessionHeaderModel(re.ctx, &ag, res.Session, "t3-claude-hdr", "devhost", "claude-haiku-5-5", "low")
	if m := modelOf(res.Session); m != "claude-haiku-5-5" {
		t.Fatalf("header downgrade left model %q, want claude-haiku-5-5", m)
	}
	if err := re.reject(&ag1, 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "haiku 5.5 (low) can't reject") {
		t.Fatalf("downgraded Claude session rejected Sonnet: err = %v", err)
	}

	// 2. Empty SessionStart followed by Stop carrying the transcript model fills
	// agent_sessions.model without locking model_unknown, and allows rejection.
	res2, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "t3-claude-stop", "SessionStart", func(ev *HookEvent) {
			ev.CLI = "claude"
			ev.Source = "startup"
		}),
		hook("devhost", "t3-claude-stop", "Stop", func(ev *HookEvent) {
			ev.CLI = "claude"
			ev.Model = "claude-opus-5-5"
			ev.Effort = "high"
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := modelOf(res2.Session); m != "claude-opus-5-5" {
		t.Fatalf("after Stop fill: model = %q, want claude-opus-5-5", m)
	}
	ag2 := ag
	ag2.Session = res2.Session
	if err := re.reject(&ag2, 2, "b.go:2 holds the lock"); err != nil {
		t.Fatalf("Opus rejection after Stop fill: %v", err)
	}

	// 3. A Stop carrying a weaker model downgrades an existing Claude row.
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "t3-claude-stop", "Stop", func(ev *HookEvent) {
			ev.CLI = "claude"
			ev.Model = "claude-haiku-5-5"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if m := modelOf(res2.Session); m != "claude-haiku-5-5" {
		t.Fatalf("after Stop downgrade: model = %q, want claude-haiku-5-5", m)
	}
	if err := re.reject(&ag2, 3, "c.go:3"); err == nil || !strings.Contains(err.Error(), "haiku 5.5") {
		t.Fatalf("Stop-downgraded Claude session rejected Sonnet: err = %v", err)
	}
}

func TestClaudeStopWithoutModelLocksOutAllLaterClaims(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	ag := *re.admin
	ag.Agent = "anthropic/claude-code"

	for _, tc := range []struct {
		name   string
		events []HookEvent
	}{
		{
			name: "stop_first",
			events: []HookEvent{
				hook("devhost", "claude-stop-first", "Stop", func(ev *HookEvent) { ev.CLI = "claude" }),
			},
		},
		{
			name: "empty_start_then_empty_stop",
			events: []HookEvent{
				hook("devhost", "claude-empty-stop", "SessionStart", func(ev *HookEvent) { ev.CLI = "claude" }),
				hook("devhost", "claude-empty-stop", "Stop", func(ev *HookEvent) { ev.CLI = "claude" }),
			},
		},
		{
			name: "empty_start_then_session_end",
			events: []HookEvent{
				hook("devhost", "claude-empty-end", "SessionStart", func(ev *HookEvent) { ev.CLI = "claude" }),
				hook("devhost", "claude-empty-end", "SessionEnd", func(ev *HookEvent) { ev.CLI = "claude" }),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid := tc.events[0].SessionID
			res, err := re.s.SessionHook(re.ctx, &ag, tc.events)
			if err != nil {
				t.Fatal(err)
			}
			fable := "claude-fable-5-2"
			// None of SessionStart, UserPromptSubmit, PostModelSwitch, a
			// Snapshot, or X-Waypoint-Model may unlock a Stop-locked session.
			if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
				hook("devhost", sid, "SessionStart", func(ev *HookEvent) {
					ev.CLI = "claude"
					ev.Model = fable
				}),
				hook("devhost", sid, "UserPromptSubmit", func(ev *HookEvent) {
					ev.CLI = "claude"
					ev.Prompt = "reopen"
					ev.Model = fable
					ev.Snapshot = &HookSnapshot{Model: &fable}
				}),
				hook("devhost", sid, "PostModelSwitch", func(ev *HookEvent) {
					ev.CLI = "claude"
					ev.Model = fable
				}),
			}); err != nil {
				t.Fatal(err)
			}
			re.s.ObserveSessionHeaderModel(re.ctx, &ag, res.Session, sid, "devhost", fable, "max")

			var stored string
			if err := re.s.db.R.QueryRow(`SELECT model FROM agent_sessions WHERE id = ?`, res.Session).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != "" {
				t.Fatalf("Stop-locked session model = %q, want empty", stored)
			}
			actor := ag
			actor.Session = res.Session
			if err := re.reject(&actor, 1, "a.go:1"); !refusedUnknown(err) {
				t.Fatalf("Stop-locked session was not refused as unknown: err = %v", err)
			}
		})
	}
}

func TestSnapshotModelAloneCannotEstablishRejectionAuthority(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	ag := *re.admin
	ag.Agent = "anthropic/claude-code"

	fable := "claude-fable-5-2"
	res, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "snap-only", "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI = "claude"
			ev.Prompt = "hello"
		}),
		hook("devhost", "snap-only", "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI = "claude"
			ev.Prompt = "again"
			ev.Snapshot = &HookSnapshot{Model: &fable}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	actor := ag
	actor.Session = res.Session
	if err := re.reject(&actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("snapshot-only model granted rejection authority: err = %v", err)
	}

	// Once a model IS established on agent_sessions, a weaker snapshot model
	// still lowers rejection authority.
	reSonnet := newRejectionEnv(t, "claude/sonnet")
	opus := reSonnet.session("claude-opus-5-5", "high")
	reSonnet.exec(`INSERT INTO session_snapshots(session_id, at, trigger_event, model) VALUES (?, 7, 'SessionStart', 'claude-haiku-5-5')`, opus.Session)
	if err := reSonnet.reject(opus, 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "haiku 5.5") {
		t.Fatalf("weaker snapshot model did not lower rejection authority: err = %v", err)
	}
}

func TestModelUnknownRefusalIsLogged(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	logs := &lockedBuf{}
	re.s.log = slog.New(slog.NewTextHandler(logs, nil))

	unknown := re.session("", "")
	if err := re.reject(unknown, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
	if out := logs.String(); !strings.Contains(out, "rejection refused: session's model unknown") {
		t.Fatalf("log missing unknown-model refusal:\n%s", out)
	}

	logs = &lockedBuf{}
	re.s.log = slog.New(slog.NewTextHandler(logs, nil))
	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1 holds the lock"); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); strings.Contains(out, "rejection refused: session's model unknown") {
		t.Fatalf("known-model rejection logged refusal:\n%s", out)
	}
}
