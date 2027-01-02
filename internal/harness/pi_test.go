package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiAdapterLookupDetectAndProtectedPaths(t *testing.T) {
	for _, alias := range []string{"pi", "pi-coding-agent", "pi-agent"} {
		a := ByName(alias)
		if a == nil || a.Name() != "pi" {
			t.Fatalf("ByName(%q) = %v, want pi", alias, a)
		}
	}
	if got := AgentForCLI("pi"); got != "pi" {
		t.Fatalf("AgentForCLI(pi) = %q, want pi", got)
	}

	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if spec := Detect(env(map[string]string{"PI_CODING_AGENT": "1"})); spec == nil || spec.Name != "pi" {
		t.Fatalf("Detect(PI_CODING_AGENT) = %+v, want pi", spec)
	}
	id, cli := DetectEnvSessionID(env(map[string]string{"PI_HARNESS": "1", "PI_SESSION_ID": "abc-123"}))
	if id != "abc-123" || cli != "pi" {
		t.Fatalf("DetectEnvSessionID = (%q, %q), want (abc-123, pi)", id, cli)
	}

	home := "/home/tester"
	for _, p := range []string{
		filepath.Join(home, ".pi", "agent", "auth.json"),
		filepath.Join(home, ".pi", "agent", "settings.json"),
		filepath.Join(home, ".pi", "agent", "models.json"),
		filepath.Join(home, ".pi", "agent", "extensions", "waypoint", "index.ts"),
		"/repo/.pi/settings.json",
		"/repo/.pi/extensions/custom.ts",
	} {
		if !IsProtectedConfigPath(p, home, nil) {
			t.Fatalf("IsProtectedConfigPath(%q) = false, want true", p)
		}
	}
	if IsProtectedConfigPath(filepath.Join(home, ".pi", "agent", "sessions", "foo.jsonl"), home, nil) {
		t.Fatalf("session transcripts must not be treated as protected config")
	}
}

func TestPiDecodeEncodeAndToolNormalization(t *testing.T) {
	a := ByName("pi")
	raw := []byte(`{
		"session_id": "pi/sess:1",
		"transcript_path": "/tmp/s.jsonl",
		"cwd": "/repo",
		"hook_event_name": "PreToolUse",
		"model": "openllms/code",
		"tool_use_id": "call-1",
		"tool_name": "edit",
		"tool_input": {"path": "/repo/a.go", "oldText": "foo", "newText": "bar"}
	}`)
	ev, err := a.Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if ev.Harness != "pi" || ev.ToolName != ToolEdit || ev.SessionID != "pi_sess_1" {
		t.Fatalf("unexpected decoded event: %+v", ev)
	}
	var norm map[string]any
	if err := json.Unmarshal(ev.ToolInput, &norm); err != nil {
		t.Fatalf("unmarshal norm input: %v", err)
	}
	if norm["file_path"] != "/repo/a.go" || norm["old_string"] != "foo" || norm["new_string"] != "bar" {
		t.Fatalf("unexpected normalized edit input: %+v", norm)
	}

	stopRaw := []byte(`{
		"session_id": "s1",
		"hook_event_name": "Stop",
		"stop_hook_active": true,
		"last_assistant_message": "All done."
	}`)
	stopEv, err := a.Decode(stopRaw)
	if err != nil {
		t.Fatalf("Decode stop: %v", err)
	}
	if stopEv.LastMessage != "All done." || !stopEv.StopHookActive {
		t.Fatalf("unexpected stop event: %+v", stopEv)
	}

	encoded := a.Encode(Reply{
		Event:         EventStop,
		Decision:      "continue",
		Reason:        "Verify edits before stopping.",
		Context:       "extra",
		SystemMessage: "banner",
	})
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("unmarshal encoded reply: %v", err)
	}
	if wire["decision"] != "continue" || wire["reason"] != "Verify edits before stopping." || wire["additionalContext"] != "extra" {
		t.Fatalf("unexpected encoded reply: %+v", wire)
	}
}

func TestPiInstallIdempotentAndUninstall(t *testing.T) {
	a := ByName("pi")
	dir := t.TempDir()
	extPath := filepath.Join(dir, "extensions", "waypoint", "index.ts")

	// DryRun does not create the file
	dryRes, err := a.Install(extPath, InstallOpts{Exe: "/usr/local/bin/wp", DryRun: true})
	if err != nil {
		t.Fatalf("Install dry-run: %v", err)
	}
	if !dryRes.Changed || !dryRes.Present {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if _, err := os.Stat(extPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not write file")
	}

	// Real install
	res, err := a.Install(extPath, InstallOpts{Exe: "/usr/local/bin/wp", NoPrompts: true})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !res.Changed || !res.Present || !res.NoPrompts {
		t.Fatalf("unexpected install result: %+v", res)
	}
	body, err := os.ReadFile(extPath)
	if err != nil {
		t.Fatalf("read installed extension: %v", err)
	}
	if !strings.Contains(string(body), `Symbol.for("waypoint.pi.bridge.v1")`) || !strings.Contains(string(body), `"--no-prompts"`) {
		t.Fatalf("installed extension missing expected markers:\n%s", body)
	}

	// Idempotent re-install keeping no_prompts
	res2, err := a.Install(extPath, InstallOpts{Exe: "/usr/local/bin/wp", KeepNoPrompts: true})
	if err != nil {
		t.Fatalf("re-install: %v", err)
	}
	if res2.Changed || !res2.Present || !res2.NoPrompts {
		t.Fatalf("expected no-op re-install, got: %+v", res2)
	}

	// Uninstall backs up and removes the file
	unRes, err := a.Install(extPath, InstallOpts{Uninstall: true})
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if !unRes.Changed || unRes.Present || unRes.Backup == "" {
		t.Fatalf("unexpected uninstall result: %+v", unRes)
	}
	if _, err := os.Stat(extPath); !os.IsNotExist(err) {
		t.Fatalf("expected extension file to be removed")
	}
}
