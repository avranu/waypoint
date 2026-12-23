package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func TestInstallAntigravityHooksLifecycle(t *testing.T) {
	a := harness.ByName("antigravity")
	dir := t.TempDir()
	path := filepath.Join(dir, "hooks.json")
	existing := `{"user-safety":{"PreToolUse":[{"matcher":"run_command","hooks":[{"type":"command","command":"./check.sh"}]}]}}`
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	// First install adds "waypoint" and preserves "user-safety" + writes backup.
	res, err := a.Install(path, harness.InstallOpts{Exe: "/opt/bin/wp"})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !res.Changed || res.Present || res.Backup == "" {
		t.Fatalf("first install = %+v", res)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if root["user-safety"] == nil || root["waypoint"] == nil {
		t.Fatalf("missing keys: %+v", root)
	}
	var wpCfg struct {
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
	}
	wpRaw, _ := json.Marshal(root["waypoint"])
	if err := json.Unmarshal(wpRaw, &wpCfg); err != nil {
		t.Fatalf("invalid waypoint hooks: %v\n%s", err, raw)
	}
	foundPreTool := false
	for _, entry := range wpCfg.PreToolUse {
		if entry.Matcher != "*" {
			continue
		}
		for _, h := range entry.Hooks {
			if strings.Contains(h.Command, "/opt/bin/wp hook run --harness antigravity --kind pre-tool") {
				foundPreTool = true
			}
		}
	}
	if !foundPreTool {
		t.Errorf("unexpected hooks.json:\n%s", raw)
	}

	// Second install is a no-op.
	res2, err := a.Install(path, harness.InstallOpts{Exe: "/opt/bin/wp", KeepNoPrompts: true})
	if err != nil {
		t.Fatalf("second install: %v", err)
	}
	if res2.Changed || !res2.Present {
		t.Fatalf("second install should be unchanged: %+v", res2)
	}

	// Install with --no-prompts updates PreInvocation command.
	res3, err := a.Install(path, harness.InstallOpts{Exe: "/opt/bin/wp", NoPrompts: true})
	if err != nil || !res3.Changed {
		t.Fatalf("no-prompts update = %+v, %v", res3, err)
	}
	raw, _ = os.ReadFile(path)
	if !strings.Contains(string(raw), "--kind pre-invocation --no-prompts") {
		t.Errorf("missing --no-prompts:\n%s", raw)
	}

	// Uninstall removes only "waypoint", keeping "user-safety".
	res4, err := a.Install(path, harness.InstallOpts{Exe: "/opt/bin/wp", Uninstall: true})
	if err != nil || !res4.Changed {
		t.Fatalf("uninstall = %+v, %v", res4, err)
	}
	raw, _ = os.ReadFile(path)
	root = nil
	_ = json.Unmarshal(raw, &root)
	if root["user-safety"] == nil || root["waypoint"] != nil {
		t.Fatalf("after uninstall: %+v", root)
	}
}

func TestAntigravityHookPayloadAndReplyTranslation(t *testing.T) {
	a := harness.ByName("antigravity")
	idle := true
	raw, _ := json.Marshal(map[string]any{
		"conversationId": "conv-42",
		"workspacePaths": []string{"/work/repo"},
		"transcriptPath": "/tmp/transcript.jsonl",
		"modelName":      "gemini-4-neon-high",
		"lastUserInput":  "fix the bug",
		"hookEventName":  "PreInvocation",
		"fullyIdle":      idle,
		"toolCall": map[string]any{
			"id":   "call-1",
			"name": "run_command",
			"args": map[string]any{"CommandLine": "sudo rm -rf /"},
		},
	})
	ev, err := a.Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.SessionID != "conv-42" || ev.Cwd != "/work/repo" || ev.Event != harness.EventPreInvocation || ev.Harness != "antigravity" {
		t.Fatalf("Decode = %+v", ev)
	}
	if ev.ToolName != harness.ToolBash || !strings.Contains(string(ev.ToolInput), "sudo rm -rf /") {
		t.Fatalf("tool = %q %s", ev.ToolName, ev.ToolInput)
	}

	// Encode PreToolUse deny.
	deny := a.Encode(harness.Reply{Event: harness.EventPreToolUse, Decision: "deny", Reason: "needs a person"})
	var denyOut map[string]any
	if err := json.Unmarshal(deny, &denyOut); err != nil || denyOut["decision"] != "deny" || denyOut["reason"] != "needs a person" {
		t.Errorf("PreToolUse deny = %s (%v)", deny, err)
	}

	// Encode SessionStart context injection.
	start := a.Encode(harness.Reply{Event: harness.EventSessionStart, Context: "hello from wp"})
	if !strings.Contains(string(start), `"injectSteps"`) || !strings.Contains(string(start), "hello from wp") {
		t.Errorf("SessionStart = %s", start)
	}

	// Encode Stop continue.
	stop := a.Encode(harness.Reply{Event: harness.EventStop, Decision: "continue", Reason: "check queued message"})
	var stopOut map[string]any
	if err := json.Unmarshal(stop, &stopOut); err != nil || stopOut["decision"] != "continue" || stopOut["reason"] != "check queued message" {
		t.Errorf("Stop = %s (%v)", stop, err)
	}

	// Verify guard blocks risky command in unattended Antigravity session (via legacy shim and hookRun).
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	c := &cli{dir: t.TempDir()}
	var out bytes.Buffer
	payload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-guard-1",
		"cwd":            t.TempDir(),
		"hookEventName":  "PreToolUse",
		"toolCall": map[string]any{
			"id":   "call-9",
			"name": "run_command",
			"args": map[string]any{"CommandLine": "sudo apt-get install curl"},
		},
	})
	hookAntigravityGuard(c, bytes.NewReader(payload), &out)
	var guardRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &guardRes); err != nil || guardRes["decision"] != "deny" {
		t.Errorf("guard output = %s (%v)", out.String(), err)
	}

	// Verify guard fails closed on invalid JSON and oversized (>4 MB) payloads.
	out.Reset()
	hookAntigravityGuard(c, strings.NewReader("{bad json"), &out)
	guardRes = nil
	if err := json.Unmarshal(out.Bytes(), &guardRes); err != nil || guardRes["decision"] != "deny" {
		t.Errorf("malformed guard input should fail closed, got %s (%v)", out.String(), err)
	}
	out.Reset()
	hookAntigravityGuard(c, bytes.NewReader(bytes.Repeat([]byte("x"), guardInputMax+10)), &out)
	guardRes = nil
	if err := json.Unmarshal(out.Bytes(), &guardRes); err != nil || guardRes["decision"] != "deny" {
		t.Errorf("oversized guard input should fail closed, got %s (%v)", out.String(), err)
	}

	// Verify PreInvocation prompt deduplication resets on Stop so identical prompts across turns still fire.
	pHash := promptDigest("first prompt")
	call0 := harness.Event{InvocationNum: 0, InitialNumSteps: 1}
	call1 := harness.Event{InvocationNum: 1, InitialNumSteps: 2}
	if !c.isNewHarnessTurn("conv-42", pHash, call0) {
		t.Error("first prompt should be new")
	}
	c.rememberHarnessTurn("conv-42", pHash, call0)
	if c.isNewHarnessTurn("conv-42", pHash, call1) {
		t.Error("same prompt repeated within turn should not be new")
	}
	c.clearHarnessPrompt("conv-42")
	if !c.isNewHarnessTurn("conv-42", pHash, call0) {
		t.Error("same prompt after Stop should be new")
	}

	// Pre-upgrade state entries with no HarnessPromptMeta (bare or legacy "N|sha"
	// prefix): mid-turn calls (invocationNum > 0) stay in the same turn, while
	// call 0 starts a new turn so a pre-upgrade crashed turn never suppresses a repeat.
	for _, tc := range []struct {
		sid    string
		stored string
	}{
		{"conv-legacy-bare", pHash},
		{"conv-legacy-prefixed", "0|" + pHash},
	} {
		if err := c.updateState(func(s *State) {
			if s.HarnessPrompts == nil {
				s.HarnessPrompts = map[string]string{}
			}
			s.HarnessPrompts[tc.sid] = tc.stored
			delete(s.HarnessPromptMeta, tc.sid)
		}); err != nil {
			t.Fatal(err)
		}
		if c.isNewHarnessTurn(tc.sid, pHash, call1) {
			t.Errorf("%s: mid-turn call1 against matching no-meta digest should not be new", tc.sid)
		}
		if !c.isNewHarnessTurn(tc.sid, pHash, call0) {
			t.Errorf("%s: call0 against matching no-meta digest should start a new turn", tc.sid)
		}
		if !c.isNewHarnessTurn(tc.sid, promptDigest("other prompt"), call1) {
			t.Errorf("%s: different prompt against no-meta digest should be new", tc.sid)
		}
	}
}
