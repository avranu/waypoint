package core

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// WP-2335: T3 Code Claude Agent SDK sessions can start with no model on
// SessionStart, leaving agent_sessions.model empty so rejections of Haiku
// findings were refused as "doesn't know which model". Claude sessions now
// accept their first model from an active hook or X-Waypoint-Model header
// (populated from the local transcript), while enforcing the same
// downgrade-only and snapshot anti-spoofing guards as non-Claude harnesses
// (WP-2036, WP-2228). Unlike them, a Claude session is not locked unknown by a
// model-less Stop or SessionEnd.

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

// A Claude session whose Stop (or SessionEnd) carried no model — the transcript
// was unreadable or not yet flushed — is not locked unknown: the model the
// CLI's headers or a /model switch report later still ranks it (audit 4685).
func TestClaudeStopWithoutModelDoesNotLockLaterClaims(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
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
	for _, tc := range []struct {
		name   string
		events []HookEvent
		fill   func(sid string, id int64) // the later claim that must now rank the session
	}{
		{
			name: "stop_first_then_header",
			events: []HookEvent{
				hook("devhost", "claude-stop-first", "Stop", func(ev *HookEvent) { ev.CLI = "claude" }),
			},
			fill: func(sid string, id int64) {
				re.s.ObserveSessionHeaderModel(re.ctx, &ag, id, sid, "devhost", "claude-opus-5-5", "high")
			},
		},
		{
			name: "empty_start_empty_stop_then_header",
			events: []HookEvent{
				hook("devhost", "claude-empty-stop", "SessionStart", func(ev *HookEvent) { ev.CLI = "claude" }),
				hook("devhost", "claude-empty-stop", "Stop", func(ev *HookEvent) { ev.CLI = "claude" }),
			},
			fill: func(sid string, id int64) {
				re.s.ObserveSessionHeaderModel(re.ctx, &ag, id, sid, "devhost", "claude-opus-5-5", "high")
			},
		},
		{
			// An idle Claude session still takes the user's /model switch.
			name: "empty_start_empty_stop_then_model_switch",
			events: []HookEvent{
				hook("devhost", "claude-idle-switch", "SessionStart", func(ev *HookEvent) { ev.CLI = "claude" }),
				hook("devhost", "claude-idle-switch", "Stop", func(ev *HookEvent) { ev.CLI = "claude" }),
			},
			fill: func(sid string, id int64) {
				if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
					hook("devhost", sid, "PostModelSwitch", func(ev *HookEvent) {
						ev.CLI = "claude"
						ev.Model = "claude-opus-5-5"
					}),
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "empty_start_session_end_resume_then_header",
			events: []HookEvent{
				hook("devhost", "claude-empty-end", "SessionStart", func(ev *HookEvent) { ev.CLI = "claude" }),
				hook("devhost", "claude-empty-end", "SessionEnd", func(ev *HookEvent) { ev.CLI = "claude" }),
			},
			fill: func(sid string, id int64) {
				// An ended row takes no first model from a header until a
				// resumed session's hook reopens it.
				re.s.ObserveSessionHeaderModel(re.ctx, &ag, id, sid, "devhost", "claude-opus-5-5", "high")
				if m := modelOf(id); m != "" {
					t.Fatalf("header filled an ended session: model = %q", m)
				}
				if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
					hook("devhost", sid, "SessionStart", func(ev *HookEvent) { ev.CLI = "claude"; ev.Source = "resume" }),
				}); err != nil {
					t.Fatal(err)
				}
				re.s.ObserveSessionHeaderModel(re.ctx, &ag, id, sid, "devhost", "claude-opus-5-5", "high")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid := tc.events[0].SessionID
			res, err := re.s.SessionHook(re.ctx, &ag, tc.events)
			if err != nil {
				t.Fatal(err)
			}
			actor := ag
			actor.Session = res.Session
			if err := re.reject(&actor, 1, "a.go:1"); !refusedUnknown(err) {
				t.Fatalf("before any model: not refused as unknown: err = %v", err)
			}
			tc.fill(sid, res.Session)
			if m := modelOf(res.Session); m != "claude-opus-5-5" {
				t.Fatalf("after the later claim: model = %q, want claude-opus-5-5", m)
			}
			// Ranked as Opus, it may reject the Haiku finding.
			if err := re.reject(&actor, 1, "a.go:1 holds the lock"); err != nil {
				t.Fatalf("after the later claim: %v", err)
			}
			re.exec(`UPDATE code_audit_findings SET state = 'open'`)
		})
	}
}

// A header on an ended session with no model is refused without a write
// transaction, as the refusal isn't cached (audit 4787.1).
func TestHeaderOnEndedSessionOpensNoWrite(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	ag := *re.admin
	ag.Agent = "anthropic/claude-code"
	const sid = "claude-ended-no-model"
	res, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", sid, "SessionStart", func(ev *HookEvent) { ev.CLI = "claude" }),
		hook("devhost", sid, "SessionEnd", func(ev *HookEvent) { ev.CLI = "claude" }),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Hold the only write connection: a call that opens a write waits for it
	// until its context ends.
	conn, err := re.s.db.W.Conn(re.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(re.ctx, 5*time.Second)
	defer cancel()
	for range 2 {
		re.s.ObserveSessionHeaderModel(ctx, &ag, res.Session, sid, "devhost", "claude-opus-5-5", "high")
	}
	if ctx.Err() != nil {
		t.Fatal("a header on an ended session waited for a write transaction")
	}
}

// A session with no known model that switches from Haiku to Opus ran on Haiku
// until then, so it ranks as Haiku, whatever it claims afterwards (audit 4694).
func TestModelSwitchFromWeakerModelKeepsTheWeakerRank(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		re := newRejectionEnv(t, "claude/sonnet")
		ag := *re.admin
		ag.Agent = "anthropic/claude-code"
		const sid = "claude-switch-from-haiku"
		events := []HookEvent{hook("devhost", sid, "SessionStart", func(ev *HookEvent) { ev.CLI = "claude" })}
		if stopped {
			events = append(events, hook("devhost", sid, "Stop", func(ev *HookEvent) { ev.CLI = "claude" }))
		}
		events = append(events, hook("devhost", sid, "PostModelSwitch", func(ev *HookEvent) {
			ev.CLI = "claude"
			ev.FromModel, ev.Model = "claude-haiku-5-5", "claude-opus-5-5"
		}))
		res, err := re.s.SessionHook(re.ctx, &ag, events)
		if err != nil {
			t.Fatal(err)
		}
		re.s.ObserveSessionHeaderModel(re.ctx, &ag, res.Session, sid, "devhost", "claude-opus-5-5", "high")
		ag.Session = res.Session
		if err := re.reject(&ag, 1, "a.go:1 holds the lock"); err == nil || !strings.Contains(err.Error(), "haiku 5.5") {
			t.Fatalf("stopped=%v: a session that switched from Haiku rejected a Sonnet finding: err = %v", stopped, err)
		}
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
