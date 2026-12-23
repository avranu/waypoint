package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestGateProblems(t *testing.T) {
	for _, c := range []struct {
		name string
		f    gateFacts
		want []string
	}{
		{"worker, small context", gateFacts{agent: "sonnet-worker", context: 50_000}, nil},
		{"fork of a big context", gateFacts{agent: "fork", context: 150_000}, []string{"150k-token context"}},
		{"fork of a small context", gateFacts{agent: "fork", context: 20_000}, []string{"never allowed here (a fork would copy this 20k-token context onto this session's model): start a fresh sonnet-worker or haiku-worker"}},
		{"fork of an unknown context", gateFacts{agent: "fork"}, []string{"fresh sonnet-worker"}},
		{"fork from Haiku", gateFacts{agent: "fork", context: 20_000, haiku: true}, []string{"never allowed"}},
		{"fork from Haiku, nested", gateFacts{agent: "fork", haiku: true, nested: true}, []string{"never allowed"}},
		{"resolves to Fable", gateFacts{context: 20_000, premium: "Fable"}, []string{"run on Fable: pass model: sonnet"}},
		{"resolves to Mythos", gateFacts{context: 20_000, premium: "Mythos"}, []string{"run on Mythos: pass model: sonnet"}},
		{"unnamed type is general-purpose, not a fork", gateFacts{context: 150_000}, nil},
		{"resolves to Opus", gateFacts{context: 150_000, premium: "Opus"}, []string{"run on Opus: pass model: sonnet"}},
		{"nested sonnet", gateFacts{agent: "sonnet-worker", nested: true}, nil},
		{"nested premium", gateFacts{agent: "general-purpose", nested: true, premium: "Fable"}, []string{"An agent can't start an agent on Fable here: pass model: sonnet or haiku"}},
		{"nested fork", gateFacts{agent: "fork", nested: true, context: 20_000}, []string{"never allowed"}},
		{"haiku nested", gateFacts{agent: "haiku-worker", nested: true, haiku: true}, nil},
		{"all at once", gateFacts{agent: "fork", nested: true, context: 200_000, premium: "Opus"}, []string{"fresh", "can't start an agent on Opus"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := gateProblems(c.f)
			if len(got) != len(c.want) {
				t.Fatalf("got %q, want %d problems", got, len(c.want))
			}
			for i, w := range c.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("problem %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}

func TestGateForkUnknownContextMessage(t *testing.T) {
	got := gateProblems(gateFacts{agent: "fork"})
	if len(got) != 1 || strings.Contains(got[0], "0k") {
		t.Errorf("got %q, want one message without a size", got)
	}
}

// A Fable session: forks are refused whatever the context, and an agent that
// would run on Fable (by call, or by inheriting the parent) is refused too.
func TestHookClaudeGateFable(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("WP_GATE", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	c := &cli{dir: t.TempDir()}
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(tr, []byte(`{"type":"assistant","message":{"model":"claude-fable-5-2","usage":{"input_tokens":10,"cache_read_input_tokens":19000,"cache_creation_input_tokens":990}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(input string) string {
		in, _ := json.Marshal(map[string]any{"session_id": "f1", "tool_name": "Agent", "transcript_path": tr, "cwd": t.TempDir(), "tool_input": json.RawMessage(input)})
		var out bytes.Buffer
		hookClaudeGate(c, bytes.NewReader(in), &out)
		return out.String()
	}
	got := run(`{"subagent_type":"fork"}`)
	if !strings.Contains(got, `"permissionDecision":"deny"`) || !strings.Contains(got, "sonnet-worker") || !strings.Contains(got, "haiku-worker") {
		t.Errorf("fork: %s", got)
	}
	if got := run(`{"subagent_type":"general-purpose","model":"fable"}`); !strings.Contains(got, `"permissionDecision":"deny"`) || !strings.Contains(got, "Fable") {
		t.Errorf("model fable: %s", got)
	}
	if got := run(`{"subagent_type":"general-purpose"}`); !strings.Contains(got, `"permissionDecision":"deny"`) || !strings.Contains(got, "Fable") {
		t.Errorf("inherits Fable: %s", got)
	}
	if got := run(`{"subagent_type":"general-purpose","model":"haiku"}`); got != "" {
		t.Errorf("haiku: %s", got)
	}
	if got := run(`{"subagent_type":"general-purpose","model":"sonnet"}`); got != "" {
		t.Errorf("sonnet: %s", got)
	}
}

func TestPremiumFamily(t *testing.T) {
	for m, want := range map[string]string{"claude-opus-4": "Opus", "claude-fable-5-2": "Fable", "Mythos": "Mythos", "sonnet": "", "": ""} {
		if got := premiumFamily(m); got != want || premiumModel(m) != (want != "") {
			t.Errorf("%q: %q", m, got)
		}
	}
}

func TestGateOutputAndMode(t *testing.T) {
	if gateOutput("deny", nil) != nil || gateOutput("off", []string{"x"}) != nil {
		t.Error("no problems or mode off must be silent")
	}
	var o struct {
		H map[string]string `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(gateOutput("deny", []string{"a", "b"}), &o); err != nil || o.H["permissionDecision"] != "deny" || o.H["permissionDecisionReason"] != "a b" {
		t.Errorf("deny: %v %v", o.H, err)
	}
	o.H = nil
	if err := json.Unmarshal(gateOutput("warn", []string{"a"}), &o); err != nil || o.H["additionalContext"] != "a" || o.H["permissionDecision"] != "" {
		t.Errorf("warn: %v %v", o.H, err)
	}
	for _, m := range []struct{ task, gate, want string }{
		{"", "", "deny"}, {"WP-1", "", "deny"}, {"", "warn", "warn"}, {"WP-1", "warn", "warn"}, {"", "deny", "deny"}, {"WP-1", "off", "off"}, {"WP-1", "junk", "deny"},
	} {
		t.Setenv("WP_TASK", m.task)
		t.Setenv("WP_GATE", m.gate)
		if got := gateMode(); got != m.want {
			t.Errorf("task=%q gate=%q: %s, want %s", m.task, m.gate, got, m.want)
		}
	}
}

func TestTranscriptTail(t *testing.T) {
	big := strings.Repeat(`{"type":"user","message":{"content":"`+strings.Repeat("x", 900)+`"}}`+"\n", 400)
	tr := big +
		`{"type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":5,"cache_read_input_tokens":60000,"cache_creation_input_tokens":1000}}}` + "\n" +
		`{"type":"assistant","isSidechain":true,"message":{"model":"x","usage":{"input_tokens":999999}}}` + "\n" +
		`{"type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":10,"cache_read_input_tokens":120000,"cache_creation_input_tokens":500}}}` + "\n"
	ctx, model := transcriptTail(strings.NewReader(tr))
	if ctx != 120510 || model != "claude-opus-4" {
		t.Errorf("ctx=%d model=%q", ctx, model)
	}
}

func TestHookClaudeGate(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("WP_GATE", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	c := &cli{dir: t.TempDir()}
	for _, id := range []string{"a", "b", "c", "d"} {
		c.trackSubagent(hookEventInput{SessionID: "s1", AgentID: id, AgentType: "sonnet-worker", HookEventName: "SubagentStart"})
	}
	run := func(in string) string {
		var out bytes.Buffer
		hookClaudeGate(c, strings.NewReader(in), &out)
		return out.String()
	}
	if got := run(`{"session_id":"s1","tool_name":"Agent","tool_input":{"subagent_type":"sonnet-worker","model":"sonnet"}}`); got != "" {
		t.Errorf("fifth agent: %s", got)
	}
	if got := run(`{"session_id":"s1","tool_name":"Agent","tool_input":{"subagent_type":"sonnet-worker","model":"sonnet"},"agent_id":"a"}`); got != "" {
		t.Errorf("fifth agent, nested: %s", got)
	}
	if got := run(`{"session_id":"s2","tool_name":"Task","tool_input":{"subagent_type":"sonnet-worker","model":"sonnet"},"agent_id":"z"}`); got != "" {
		t.Errorf("nested sonnet via Task: %s", got)
	}
	if got := run(`{"session_id":"s2","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose","model":"opus"},"agent_id":"z"}`); !strings.Contains(got, "can't start an agent on Opus") {
		t.Errorf("nested opus: %s", got)
	}
	if got := run(`{"session_id":"s2","tool_name":"Agent","tool_input":{"subagent_type":"haiku-worker","model":"haiku"},"agent_id":"z"}`); got != "" {
		t.Errorf("haiku nested: %s", got)
	}
	if got := run(`{"session_id":"s2","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose"},"model":"claude-opus-4"}`); !strings.Contains(got, "Opus") {
		t.Errorf("inherits Opus: %s", got)
	}
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "sonnet")
	if got := run(`{"session_id":"s2","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose"},"model":"claude-opus-4"}`); got != "" {
		t.Errorf("env default sonnet: %s", got)
	}
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	if got := run(`{"session_id":"s2","tool_name":"Bash","tool_input":{}}`); got != "" {
		t.Errorf("other tool: %s", got)
	}
	c.trackSubagent(hookEventInput{SessionID: "s1", AgentID: "a", HookEventName: "SubagentStop"})
	c.trackSubagent(hookEventInput{SessionID: "s1", AgentID: "e", AgentType: "fork", HookEventName: "SubagentStart"})
	if n := len(c.loadState().Agents["s1"]); n != 4 {
		t.Errorf("tracked %d, want 4", n)
	}
}

// A nested call with no model inherits its caller's model, not the main
// session's: a Sonnet worker starting general-purpose under a Fable session
// is a Sonnet agent.
func TestHookClaudeGateNestedInherits(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("WP_GATE", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	c := &cli{dir: t.TempDir()}
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(tr, []byte(`{"type":"assistant","message":{"model":"claude-fable-5-2","usage":{"input_tokens":10}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.trackSubagent(hookEventInput{SessionID: "n1", AgentID: "w", AgentType: "x", HookEventName: "SubagentStart"})
	_ = c.updateState(func(s *State) {
		a := s.Agents["n1"]["w"]
		a.Model = "sonnet"
		s.Agents["n1"]["w"] = a
	})
	run := func(agentID string) string {
		in, _ := json.Marshal(map[string]any{"session_id": "n1", "tool_name": "Agent", "transcript_path": tr, "cwd": t.TempDir(), "agent_id": agentID, "model": "claude-fable-5-2", "tool_input": json.RawMessage(`{"subagent_type":"general-purpose"}`)})
		var out bytes.Buffer
		hookClaudeGate(c, bytes.NewReader(in), &out)
		return out.String()
	}
	if got := run("w"); got != "" {
		t.Errorf("sonnet worker starting general-purpose: %s", got)
	}
	if got := run(""); !strings.Contains(got, "Fable") {
		t.Errorf("the Fable main session starting general-purpose: %s", got)
	}
}

// A nested no-model call takes its caller's recorded model; with none
// recorded, the session's model stands in.
func TestHookClaudeGateNestedParent(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("WP_GATE", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	c := &cli{dir: t.TempDir()}
	c.trackSubagent(hookEventInput{SessionID: "p1", AgentID: "rec", AgentType: "x", HookEventName: "SubagentStart"})
	c.trackSubagent(hookEventInput{SessionID: "p1", AgentID: "unk", AgentType: "x", HookEventName: "SubagentStart"})
	_ = c.updateState(func(s *State) {
		a := s.Agents["p1"]["rec"]
		a.Model = "opus"
		s.Agents["p1"]["rec"] = a
	})
	run := func(agentID, session string, input ...string) string {
		ti := `{"subagent_type":"general-purpose"}`
		if len(input) > 0 {
			ti = input[0]
		}
		tr := filepath.Join(t.TempDir(), "t.jsonl")
		line := `{"type":"assistant","message":{"model":"` + session + `","usage":{"input_tokens":10}}}` + "\n"
		if err := os.WriteFile(tr, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		in, _ := json.Marshal(map[string]any{"session_id": "p1", "tool_name": "Agent", "transcript_path": tr, "cwd": t.TempDir(), "agent_id": agentID, "tool_input": json.RawMessage(ti)})
		var out bytes.Buffer
		hookClaudeGate(c, bytes.NewReader(in), &out)
		return out.String()
	}
	if got := run("rec", "claude-sonnet-5-5"); !strings.Contains(got, "can't start an agent on Opus") {
		t.Errorf("caller recorded as Opus: %s", got)
	}
	if got := run("unk", "claude-fable-5-2"); !strings.Contains(got, "can't start an agent on Fable") {
		t.Errorf("unknown caller under a Fable session: %s", got)
	}
	if got := run("unk", "claude-sonnet-5-5"); got != "" {
		t.Errorf("unknown caller under a Sonnet session: %s", got)
	}
	if got := run("rec", "claude-sonnet-5-5", `{"subagent_type":"general-purpose","model":"sonnet"}`); got != "" {
		t.Errorf("caller recorded as Opus starting a Sonnet agent: %s", got)
	}
	if got := run("unk", "claude-fable-5-2", `{"subagent_type":"general-purpose","model":"opus"}`); !strings.Contains(got, `"permissionDecision":"deny"`) || !strings.Contains(got, "can't start an agent on Opus") {
		t.Errorf("nested Opus call: want a deny: %s", got)
	}
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "sonnet")
	if got := run("unk", "claude-fable-5-2"); got != "" {
		t.Errorf("unknown caller under a Fable session, env sonnet: %s", got)
	}
}

// A definition that says model: inherit says nothing: the call inherits.
func TestHookClaudeGateInheritDefinition(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("WP_GATE", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	ad := filepath.Join(home, ".claude", "agents")
	if err := os.MkdirAll(ad, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ad, "i.md"), []byte("---\nname: inheriter\nmodel: Inherit\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir()}
	var out bytes.Buffer
	hookClaudeGate(c, strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_input":{"subagent_type":"inheriter"},"model":"claude-opus-5-5"}`), &out)
	if !strings.Contains(out.String(), "would run on Opus") {
		t.Errorf("inherit definition under Opus: %q", out.String())
	}
}

// A call that says model: inherit names no model: it runs on what it inherits.
func TestHookClaudeGateInheritCall(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("WP_GATE", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	c := &cli{dir: t.TempDir()}
	var out bytes.Buffer
	hookClaudeGate(c, strings.NewReader(`{"session_id":"s1","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose","model":"inherit"},"model":"claude-opus-5-5"}`), &out)
	if !strings.Contains(out.String(), "would run on Opus") {
		t.Errorf("inherit call under Opus: %q", out.String())
	}
}

// subagentModel of an agent the gate did not record: its definition's model,
// and for one that says inherit, the env setting (this pins what it does).
func TestSubagentModelInheritDefinition(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ad := filepath.Join(home, ".claude", "agents")
	if err := os.MkdirAll(ad, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ad, "i.md"), []byte("---\nname: inheriter\nmodel: inherit\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir()}
	in := hookEventInput{SessionID: "s1", AgentID: "x", AgentType: "inheriter", Cwd: t.TempDir()}
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "sonnet")
	if got := c.subagentModel(in); got != "sonnet" {
		t.Errorf("env sonnet: got %q", got)
	}
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	if got := c.subagentModel(in); got != "" {
		t.Errorf("no env: got %q", got)
	}
}

func TestResolveModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	ad := filepath.Join(home, ".claude", "agents")
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	rd := filepath.Join(repo, ".claude", "agents")
	for dir, files := range map[string]map[string]string{
		ad: {"h.md": "---\nname: haiku-worker\nmodel: haiku\n---\nbody model: opus\n", "n.md": "---\nname: plain\n---\n", "i.md": "---\nname: inheriter\nmodel: Inherit\n---\n"},
		rd: {"r.md": "---\nname: repo-agent\nmodel: \"opus\"\n---\n"},
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for n, c := range files {
			if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	dirs := agentDirs(repo)
	if len(dirs) != 2 || dirs[1] != rd {
		t.Fatalf("dirs = %v", dirs)
	}
	for _, c := range []struct{ name, call, agent, parent, env, want string }{
		{"call wins", "haiku", "repo-agent", "opus", "sonnet", "haiku"},
		{"definition", "", "haiku-worker", "opus", "sonnet", "haiku"},
		{"repo definition", "", "repo-agent", "sonnet", "", "opus"},
		{"definition without model falls to env", "", "plain", "opus", "sonnet", "sonnet"},
		{"inherit definition falls to env", "", "inheriter", "opus", "sonnet", "sonnet"},
		{"inherit definition falls to parent", "", "inheriter", "opus", "", "opus"},
		{"built-in uses env", "", "general-purpose", "opus", "sonnet", "sonnet"},
		{"built-in uses parent", "", "Explore", "opus", "", "opus"},
		{"fork uses parent", "haiku", "fork", "opus", "sonnet", "opus"},
		{"inherit call falls to parent", "inherit", "general-purpose", "claude-opus-4", "", "claude-opus-4"},
		{"inherit call falls to definition", " Inherit ", "haiku-worker", "opus", "", "haiku"},
		{"inherit env falls to parent", "", "general-purpose", "claude-fable-5-2", "inherit", "claude-fable-5-2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", c.env)
			if got := resolveModel(c.call, c.agent, c.parent, dirs); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"env":{"CLAUDE_CODE_SUBAGENT_MODEL":"haiku"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveModel("", "general-purpose", "opus", dirs); got != "haiku" {
		t.Errorf("settings.json env: %q", got)
	}
}

// A fork is refused whatever WP_GATE says: off and warn relax the rules of
// thumb, not this one. Other agents still follow the mode.
func TestHookClaudeGateForkIgnoresMode(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	c := &cli{dir: t.TempDir()}
	run := func(in string) string {
		var out bytes.Buffer
		hookClaudeGate(c, strings.NewReader(in), &out)
		return out.String()
	}
	fork := `{"session_id":"s1","tool_name":"Agent","tool_input":{"subagent_type":"fork"},"model":"claude-sonnet-5-5"}`
	opus := `{"session_id":"s1","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose"},"model":"claude-opus-5-5"}`
	for _, mode := range []string{"off", "warn", "deny"} {
		t.Setenv("WP_GATE", mode)
		if got := run(fork); !strings.Contains(got, `"permissionDecision":"deny"`) || !strings.Contains(got, "Forks are never allowed") {
			t.Errorf("WP_GATE=%s fork: %q", mode, got)
		}
	}
	t.Setenv("WP_GATE", "off")
	if got := run(opus); got != "" {
		t.Errorf("off still silences the other rules: %q", got)
	}
	if got := run(`{"session_id":"s1","tool_name":"Agent","tool_input":{"subagent_type":"fork"},"model":"claude-opus-5-5"}`); strings.Contains(got, "would run on") {
		t.Errorf("off fork names the model rule: %q", got)
	}
	t.Setenv("WP_GATE", "warn")
	if got := run(opus); strings.Contains(got, "permissionDecision") || !strings.Contains(got, "Opus") {
		t.Errorf("warn only advises on the other rules: %q", got)
	}
}

// A nested premium call follows the mode like a main-thread one; a nested
// fork is refused in every mode.
func TestHookClaudeGateNestedModes(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")
	c := &cli{dir: t.TempDir()}
	run := func(in string) string {
		var out bytes.Buffer
		hookClaudeGate(c, strings.NewReader(in), &out)
		return out.String()
	}
	opus := `{"session_id":"s1","agent_id":"z","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose","model":"opus"}}`
	fork := `{"session_id":"s1","agent_id":"z","tool_name":"Agent","tool_input":{"subagent_type":"fork"},"model":"claude-sonnet-5-5"}`
	t.Setenv("WP_GATE", "warn")
	if got := run(opus); strings.Contains(got, `"permissionDecision":"deny"`) || !strings.Contains(got, "can't start an agent on Opus") {
		t.Errorf("warn, nested opus: %q", got)
	}
	t.Setenv("WP_GATE", "off")
	if got := run(opus); got != "" {
		t.Errorf("off, nested opus: %q", got)
	}
	for _, mode := range []string{"off", "warn", "deny"} {
		t.Setenv("WP_GATE", mode)
		if got := run(fork); !strings.Contains(got, `"permissionDecision":"deny"`) || !strings.Contains(got, "Forks are never allowed") {
			t.Errorf("WP_GATE=%s nested fork: %q", mode, got)
		}
	}
}

// WP-2722: gate recommendations adapt to local Claude Code 5h/7d quota cache
// (from SessionPulse and wp statusline) and harness, steering away from Claude
// subagents to OpenLLMs DeepSeek / Gemini native fanout-coordinator when tight,
// while missing, stale, or expired quota samples leave healthy behavior intact.
func TestGateQuotaAwareRecommendations(t *testing.T) {
	t.Setenv("WP_TASK", "")
	t.Setenv("WP_GATE", "deny")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	prevNow := hookNow
	hookNow = func() time.Time { return now }
	t.Cleanup(func() { hookNow = prevNow })

	runGate := func(c *cli, in string) string {
		var out bytes.Buffer
		hookClaudeGate(c, strings.NewReader(in), &out)
		return out.String()
	}

	forkCall := `{"session_id":"q1","tool_name":"Agent","tool_input":{"subagent_type":"fork"},"model":"claude-sonnet-5-5"}`
	opusCall := `{"session_id":"q1","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose","model":"opus"}}`
	nestedOpusCall := `{"session_id":"q1","agent_id":"a1","tool_name":"Agent","tool_input":{"subagent_type":"general-purpose","model":"opus"}}`
	haikuCall := `{"session_id":"q1","tool_name":"Agent","tool_input":{"subagent_type":"haiku-worker","model":"haiku"}}`

	t.Run("missing quota cache keeps healthy recommendations", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		if got := runGate(c, forkCall); !strings.Contains(got, "sonnet-worker or haiku-worker") || strings.Contains(got, "tight/exhausted") {
			t.Errorf("healthy fork = %s", got)
		}
		if got := runGate(c, haikuCall); got != "" {
			t.Errorf("healthy haiku call must stay silent, got %s", got)
		}
	})

	t.Run("5-hour tight via statusline steers fork, premium, and normal subagent calls away from Claude", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		fivePct, weekPct := 91.0, 20.0
		fiveReset, weekReset := now.Add(2*time.Hour), now.Add(5*24*time.Hour)
		c.saveLocalClaudeQuotaWindows(&fivePct, &fiveReset, &weekPct, &weekReset)

		forkOut := runGate(c, forkCall)
		if !strings.Contains(forkOut, `"permissionDecision":"deny"`) || !strings.Contains(forkOut, "tight/exhausted") || !strings.Contains(forkOut, "OpenLLMs DeepSeek") || !strings.Contains(forkOut, "Gemini's native `fanout-coordinator`") || strings.Contains(forkOut, "sonnet-worker") || strings.Contains(forkOut, "haiku-worker") {
			t.Errorf("5h tight fork = %s", forkOut)
		}
		opusOut := runGate(c, opusCall)
		if !strings.Contains(opusOut, `"permissionDecision":"deny"`) || !strings.Contains(opusOut, "tight/exhausted") || !strings.Contains(opusOut, "OpenLLMs DeepSeek") || strings.Contains(opusOut, "pass model: sonnet") {
			t.Errorf("5h tight opus = %s", opusOut)
		}
		nestedOut := runGate(c, nestedOpusCall)
		if !strings.Contains(nestedOut, `"permissionDecision":"deny"`) || !strings.Contains(nestedOut, "tight/exhausted") || strings.Contains(nestedOut, "pass model: sonnet or haiku") {
			t.Errorf("5h tight nested opus = %s", nestedOut)
		}
		// Normal haiku call is NOT denied, but gets a non-blocking advisory context hint.
		haikuOut := runGate(c, haikuCall)
		if strings.Contains(haikuOut, `"permissionDecision":"deny"`) || !strings.Contains(haikuOut, `"additionalContext"`) || !strings.Contains(haikuOut, "OpenLLMs DeepSeek") || !strings.Contains(haikuOut, "Gemini's native `fanout-coordinator`") {
			t.Errorf("5h tight haiku advisory = %s", haikuOut)
		}

		// A fresh reset reading clears tightness immediately.
		lowFive := 5.0
		nextFiveReset := now.Add(5 * time.Hour)
		c.saveLocalClaudeQuotaWindows(&lowFive, &nextFiveReset, nil, nil)
		if got := runGate(c, haikuCall); got != "" {
			t.Errorf("after 5h reset haiku should be silent, got %s", got)
		}
	})

	t.Run("7-day weekly tight via SessionPulse cache steers away from Claude", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		weekReset := now.Add(72 * time.Hour)
		raw, _ := json.Marshal(map[string]any{
			"tight":               true,
			"window":              "seven_day",
			"reason":              "the week's quota is at 75%, 30 points ahead of an even pace",
			"reset_at":            weekReset,
			"seven_day_percent":   75.0,
			"seven_day_resets_at": weekReset,
		})
		c.saveClaudeQuota(raw)
		if got := runGate(c, forkCall); !strings.Contains(got, "75%") || !strings.Contains(got, "OpenLLMs DeepSeek") || strings.Contains(got, "sonnet-worker") {
			t.Errorf("7d tight fork = %s", got)
		}
		// A steady/rising statusline update in the same window preserves the
		// server-evaluated pace hold instead of clobbering it.
		steadyWeek := 76.0
		c.saveLocalClaudeQuotaWindows(nil, nil, &steadyWeek, &weekReset)
		if tight, _ := c.localClaudeQuota(now); !tight {
			t.Errorf("steady weekly statusline update clobbered server pace hold")
		}
		// A weekly window reset clears the stale hold immediately.
		resetWeek, nextReset := 2.0, now.Add(7*24*time.Hour)
		c.saveLocalClaudeQuotaWindows(nil, nil, &resetWeek, &nextReset)
		if tight, _ := c.localClaudeQuota(now); tight {
			t.Errorf("weekly window reset did not clear stale pace hold")
		}
	})

	t.Run("expired or stale quota cache does not falsely trigger tight mode", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		// Expired resets_at.
		pct := 100.0
		expired := now.Add(-time.Minute)
		c.saveLocalClaudeQuotaWindows(&pct, &expired, &pct, &expired)
		if tight, _ := c.localClaudeQuota(now); tight {
			t.Errorf("expired quota cache must not be tight")
		}
		if got := runGate(c, haikuCall); got != "" {
			t.Errorf("expired quota haiku call = %s, want silent", got)
		}

		// Stale Server snapshot (> quota.Fresh = 6h).
		future := now.Add(24 * time.Hour)
		c.writePause(pauseCopy{Quota: &claudeQuotaCopy{
			Server: &claudeServerQuota{
				ClaudeQuotaStatus: core.ClaudeQuotaStatus{
					Tight:        true,
					Window:       "seven_day",
					Reason:       "stale",
					WeekPct:      &pct,
					WeekResetsAt: &future,
				},
				At: now.Add(-7 * time.Hour),
			},
		}})
		if tight, _ := c.localClaudeQuota(now); tight {
			t.Errorf("stale quota cache (>6h) must not be tight")
		}
	})

	// Audit #5775.3: localClaudeQuota honors owner limits, week-end ramp, and quota_off_until from SessionPulse.
	t.Run("local gate honors week-end ramp and quota_off_until from pulse", func(t *testing.T) {
		f64 := func(v float64) *float64 { return &v }
		c := &cli{dir: t.TempDir()}
		nearEnd := now.Add(2 * time.Hour) // inside 12h week_end_hours -> ramped threshold ~93.3%
		raw, _ := json.Marshal(core.ClaudeQuotaStatus{
			Tight:        false,
			WeekPct:      f64(91.0),
			WeekResetsAt: &nearEnd,
			WeekMax:      90,
			WeekEndHours: 12,
		})
		c.saveClaudeQuota(raw)
		if tight, why := c.localClaudeQuota(now); tight {
			t.Errorf("91%% during 12h week-end ramp should not be tight, got reason=%q", why)
		}
		// Statusline refresh at 92% still honors the cached week-end ramp.
		pct92 := 92.0
		c.saveLocalClaudeQuotaWindows(nil, nil, &pct92, &nearEnd)
		if tight, why := c.localClaudeQuota(now); tight {
			t.Errorf("92%% statusline refresh during week-end ramp should not be tight, got reason=%q", why)
		}

		// QuotaOffUntil allows 90% but still flags literal 100% exhaustion.
		offUntil := now.Add(2 * time.Hour)
		fiveReset := now.Add(2 * time.Hour)
		rawOff, _ := json.Marshal(core.ClaudeQuotaStatus{
			Tight:         false,
			FiveHourPct:   f64(90.0),
			FiveResetsAt:  &fiveReset,
			QuotaOffUntil: &offUntil,
		})
		c.saveClaudeQuota(rawOff)
		if tight, why := c.localClaudeQuota(now); tight {
			t.Errorf("90%% with quota_off_until active should not be tight, got reason=%q", why)
		}
		pct100 := 100.0
		c.saveLocalClaudeQuotaWindows(&pct100, &fiveReset, nil, nil)
		if tight, _ := c.localClaudeQuota(now); !tight {
			t.Errorf("100%% literal exhaustion should still be tight even with quota_off_until")
		}

		// Audit #5782.1: server-reported recent-exhaustion tightness (window="exhausted")
		// stays tight while quota_off_until is active even when cached percents are absent or <100%.
		cExhausted := &cli{dir: t.TempDir()}
		resetUntil := now.Add(time.Hour)
		rawExhausted, _ := json.Marshal(core.ClaudeQuotaStatus{
			Tight:         true,
			Window:        "exhausted",
			Reason:        "Claude Code recently hit a usage limit",
			ResetAt:       &resetUntil,
			QuotaOffUntil: &offUntil,
		})
		cExhausted.saveClaudeQuota(rawExhausted)
		if tight, why := cExhausted.localClaudeQuota(now); !tight || !strings.Contains(why, "usage limit") {
			t.Errorf("window=exhausted with quota_off_until active: tight=%v why=%q, want tight=true", tight, why)
		}

		// Audit #5805.1: fresh server pulse carrying an active 100% weekly window
		// whose seven_day_sampled_at is >6h old stays tight under quota_off_until
		// (matching readQuotaPoolQ / claudeQuotaStatusFor on the server).
		cStaleSample := &cli{dir: t.TempDir()}
		weekReset := now.Add(48 * time.Hour)
		oldSample := now.Add(-10 * time.Hour)
		rawStale100, _ := json.Marshal(core.ClaudeQuotaStatus{
			Tight:         true,
			Window:        "seven_day",
			Reason:        "weekly Claude quota is at 100%",
			ResetAt:       &weekReset,
			WeekPct:       f64(100.0),
			WeekResetsAt:  &weekReset,
			WeekSampledAt: &oldSample,
			QuotaOffUntil: &offUntil,
		})
		cStaleSample.saveClaudeQuota(rawStale100)
		if tight, why := cStaleSample.localClaudeQuota(now); !tight || !strings.Contains(why, "100%") {
			t.Errorf("stale-sampled 100%% weekly window with fresh pulse under quota_off_until: tight=%v why=%q, want tight=true", tight, why)
		}
		if got := runGate(cStaleSample, forkCall); !strings.Contains(got, "tight/exhausted") || strings.Contains(got, "sonnet-worker") {
			t.Errorf("gate on stale-sampled 100%% weekly window under quota_off_until = %s", got)
		}
		// A local statusline weekly rollover clears the 100% weekly verdict immediately.
		resetWeek, nextWeekReset := 1.0, now.Add(7*24*time.Hour)
		cStaleSample.saveLocalClaudeQuotaWindows(nil, nil, &resetWeek, &nextWeekReset)
		if tight, why := cStaleSample.localClaudeQuota(now); tight {
			t.Errorf("weekly rollover did not clear stale-sampled 100%% hold: why=%q", why)
		}
	})

	t.Run("older local statusline reading never clears a newer server pace hold", func(t *testing.T) {
		f64 := func(v float64) *float64 { return &v }
		c := &cli{dir: t.TempDir()}
		weekReset := now.Add(72 * time.Hour)
		// Local statusline saw 65% ten minutes ago (more than 5 points below server's 75%).
		hookNow = func() time.Time { return now.Add(-10 * time.Minute) }
		oldPct := 65.0
		c.saveLocalClaudeQuotaWindows(nil, nil, &oldPct, &weekReset)

		// Server pulsed 2 minutes ago with a newer 75% weekly pace hold.
		hookNow = func() time.Time { return now.Add(-2 * time.Minute) }
		srvSampled := now.Add(-2 * time.Minute)
		raw, _ := json.Marshal(core.ClaudeQuotaStatus{
			Tight:         true,
			Window:        "seven_day",
			Reason:        "the week's quota is at 75%, ahead of pace",
			ResetAt:       &weekReset,
			WeekPct:       f64(75.0),
			WeekResetsAt:  &weekReset,
			WeekSampledAt: &srvSampled,
		})
		c.saveClaudeQuota(raw)

		hookNow = func() time.Time { return now }
		if tight, why := c.localClaudeQuota(now); !tight || !strings.Contains(why, "75%") {
			t.Errorf("older local 65%% reading cleared newer server 75%% pace hold: tight=%v why=%q", tight, why)
		}
	})

	t.Run("non-Claude harness fork never leaks Claude worker names", func(t *testing.T) {
		got := gateProblems(gateFacts{agent: "fork", harness: "antigravity"})
		if len(got) != 1 || strings.Contains(got[0], "sonnet-worker") || strings.Contains(got[0], "haiku-worker") || !strings.Contains(got[0], "invoke_subagent") {
			t.Errorf("antigravity fork = %q", got)
		}
	})

	// Audit #5775.1: a stale/empty server pulse must not overwrite fresher local statusline windows.
	t.Run("pulse does not overwrite fresher local tight statusline reading", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		fivePct, fiveReset := 91.0, now.Add(2*time.Hour)
		c.saveLocalClaudeQuotaWindows(&fivePct, &fiveReset, nil, nil)

		// Server pulse arrives with older healthy reading (or no reading yet because POST failed).
		stalePulse, _ := json.Marshal(map[string]any{
			"tight": false,
		})
		c.saveClaudeQuota(stalePulse)

		if tight, _ := c.localClaudeQuota(now); !tight {
			t.Errorf("stale server pulse wiped fresher local 91%% five-hour reading")
		}
		if got := runGate(c, haikuCall); !strings.Contains(got, `"additionalContext"`) || !strings.Contains(got, "OpenLLMs DeepSeek") {
			t.Errorf("gate after stale pulse = %s, want tight advisory", got)
		}
	})

	// Audit #5775.2: server weekly pace hold stays active past 30 minutes (within quota.Fresh and before reset_at).
	t.Run("weekly pace tightness persists past 30 minutes before reset", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		weekReset := now.Add(72 * time.Hour)
		raw, _ := json.Marshal(map[string]any{
			"tight":               true,
			"window":              "seven_day",
			"reason":              "the week's quota is at 75%, 30 points ahead of an even pace",
			"reset_at":            now.Add(4 * time.Hour),
			"seven_day_percent":   75.0,
			"seven_day_resets_at": weekReset,
		})
		c.saveClaudeQuota(raw)

		// 31 minutes later (past pauseFresh=30m, still before reset_at and within quota.Fresh=6h).
		later := now.Add(31 * time.Minute)
		if tight, _ := c.localClaudeQuota(later); !tight {
			t.Errorf("weekly pace hold dropped after 31m while still within quota.Fresh and before reset_at")
		}
	})

	// Audit #5775.4: non-pace guard holds (trips/burst) are not Claude quota exhaustion.
	t.Run("non-pace guard hold does not mark Claude quota tight", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		c.writePause(pauseCopy{Guard: &guardCopy{
			Hold:    &guardHoldCopy{Rule: "trips", Reason: "stopped 3 sessions", Since: now.Add(-5 * time.Minute), Until: now.Add(time.Hour)},
			Checked: now,
		}})
		if tight, _ := c.localClaudeQuota(now); tight {
			t.Errorf("trips guard hold must not mark Claude quota tight")
		}
		c.writePause(pauseCopy{Guard: &guardCopy{
			Hold:    &guardHoldCopy{Rule: "pace", Reason: "week rose while paused", Since: now.Add(-5 * time.Minute), Until: now.Add(time.Hour)},
			Checked: now,
		}})
		if tight, _ := c.localClaudeQuota(now); !tight {
			t.Errorf("pace guard hold must mark Claude quota tight")
		}
	})

	// Audit #5775.12: statusline writes must not renew freshness of a stale server tight hold.
	t.Run("statusline writes do not renew stale server tight hold", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		weekReset := now.Add(72 * time.Hour)
		raw, _ := json.Marshal(map[string]any{
			"tight":               true,
			"window":              "seven_day",
			"reason":              "the week's quota is at 75%, ahead of pace",
			"seven_day_percent":   75.0,
			"seven_day_resets_at": weekReset,
		})
		// Server pulsed 7 hours ago (stale beyond quota.Fresh=6h) with no reset_at.
		hookNow = func() time.Time { return now.Add(-7 * time.Hour) }
		c.saveClaudeQuota(raw)
		// Statusline runs now with steady 75%.
		hookNow = func() time.Time { return now }
		steady := 75.0
		c.saveLocalClaudeQuotaWindows(nil, nil, &steady, &weekReset)
		if tight, _ := c.localClaudeQuota(now); tight {
			t.Errorf("statusline write renewed stale server tight hold from 7h ago")
		}
	})

	// Audit #5775.6: healthy Claude fork gate message mentions Gemini alongside Haiku/Sonnet and DeepSeek.
	t.Run("healthy Claude fork message mentions Gemini option alongside Haiku and DeepSeek", func(t *testing.T) {
		got := gateProblems(gateFacts{agent: "fork"})
		if len(got) != 1 || !strings.Contains(got[0], "Gemini") || !strings.Contains(got[0], "OpenLLMs DeepSeek") || !strings.Contains(got[0], "sonnet-worker") {
			t.Errorf("healthy Claude fork = %q", got)
		}
	})

	// Audit #5775.15: table-driven transitions for quotaWindowResetOrDropped.
	t.Run("quota window transition table", func(t *testing.T) {
		baseReset := now.Add(2 * time.Hour)
		p80 := 80.0
		for _, tc := range []struct {
			name      string
			prevPct   *float64
			prevReset *time.Time
			newPct    float64
			newReset  time.Time
			want      bool
		}{
			{"same percent same window", &p80, &baseReset, 80.0, baseReset, false},
			{"rising percent same window", &p80, &baseReset, 84.0, baseReset, false},
			{"small drop under 5pct", &p80, &baseReset, 76.0, baseReset, false},
			{"allowance drop over 5pct", &p80, &baseReset, 74.0, baseReset, true},
			{"reset rollover", &p80, &baseReset, 80.0, baseReset.Add(5 * time.Hour), true},
			{"jitter under 1m not a rollover", &p80, &baseReset, 80.0, baseReset.Add(30 * time.Second), false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := quotaWindowResetOrDropped(tc.prevPct, tc.prevReset, tc.newPct, tc.newReset); got != tc.want {
					t.Errorf("got %v, want %v", got, tc.want)
				}
			})
		}
	})
}
