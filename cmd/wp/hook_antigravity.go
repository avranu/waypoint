package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// antigravityInstalled says whether Antigravity (agy) is on this computer
// (tests swap it).
var antigravityInstalled = func() bool {
	home, _ := os.UserHomeDir()
	return harness.ByName("antigravity").Installed(home, os.Getenv, exec.LookPath)
}

// antigravityHooksPath is the hooks file agy enforces. Nothing points wp at
// another one: a read job's guard check must read what agy reads.
func antigravityHooksPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config", "hooks.json"), nil
}

// readJobTool says a read-only runner job may use the tool: it only reads,
// searches, or submits a structured output answer for --json-schema (e.g.
// Claude Code's StructuredOutput or agy's finish tool, normalized to
// ToolStructuredOutput; WP-2617).
func readJobTool(name string) bool {
	return name == harness.ToolRead || name == harness.ToolGrep || name == harness.ToolGlob || name == harness.ToolStructuredOutput
}

// Legacy `wp hook antigravity-*` forwarding shims keep hooks.json entries
// written before unified `wp hook run --harness antigravity --kind ...`
// working seamlessly until the next Stop hook refreshes hooks.json.

func hookAntigravityEvent(c *cli, stdin io.Reader, stdout io.Writer, noPrompts bool) {
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		_, _ = stdout.Write([]byte("{\"decision\":\"allow\"}\n")) // valid for PreToolUse and Stop; never a bare {}
		return
	}
	var head struct {
		HookEventName string `json:"hookEventName"`
	}
	_ = json.Unmarshal(raw, &head)
	kind := harness.KindEvent
	switch head.HookEventName {
	case harness.EventPreInvocation:
		kind = harness.KindPreInvocation
	case harness.EventPreToolUse:
		kind = harness.KindPreTool
	case harness.EventPostToolUse:
		kind = harness.KindPostTool
	case harness.EventStop:
		kind = harness.KindStop
	}
	hookRun(c, harness.ByName("antigravity"), kind, bytes.NewReader(raw), stdout, noPrompts)
}

func hookAntigravityGuard(c *cli, stdin io.Reader, stdout io.Writer) {
	hookRun(c, harness.ByName("antigravity"), harness.KindPreTool, stdin, stdout, false)
}

func hookAntigravityNudge(_ *cli, _ io.Reader, stdout io.Writer) {
	// PreToolUse nudges and auto-allows run inside hookAntigravityGuard / KindPreTool.
	writeAdapterReply(stdout, harness.ByName("antigravity"), harness.Reply{Event: harness.EventPreToolUse})
}

func hookAntigravityBurn(c *cli, stdin io.Reader, stdout io.Writer) {
	hookRun(c, harness.ByName("antigravity"), harness.KindPostTool, stdin, stdout, false)
}

func hookAntigravityReport(c *cli, stdin io.Reader, stdout io.Writer) {
	defer func() {
		writeAdapterReply(stdout, harness.ByName("antigravity"), harness.Reply{Event: harness.EventStop})
	}()
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return
	}
	ev, err := harness.ByName("antigravity").Decode(raw)
	if err != nil || ev.SessionID == "" {
		return
	}
	tp := ev.TranscriptPath
	if tp != "" {
		tp = canonicalAntigravityUsagePath(tp)
	}
	c.reportTaskUsage(ev.SessionID, tp, ev.Cwd)
}

func hookAntigravityResume(c *cli, stdin io.Reader, stdout io.Writer) {
	defer func() { _, _ = stdout.Write([]byte("{}\n")) }()
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return
	}
	ev, err := harness.ByName("antigravity").Decode(raw)
	if err != nil || ev.SessionID == "" {
		return
	}
	// This shim's own reply carries no context: the handoff of a real resume
	// waits for the next PreInvocation, which delivers deferred notes.
	if handoff := c.resumeTaskClock(ev.SessionID, ev.Cwd, ev.Prompt); handoff != "" {
		c.addDeferredHookNote(ev.SessionID, handoff)
	}
}

func hookAntigravitySync(c *cli, stdin io.Reader, stdout io.Writer) {
	defer func() {
		writeAdapterReply(stdout, harness.ByName("antigravity"), harness.Reply{Event: harness.EventStop})
	}()
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return
	}
	ev, err := harness.ByName("antigravity").Decode(raw)
	if err != nil || ev.SessionID == "" || ev.TranscriptPath == "" {
		return
	}
	c.detachUsageSync("antigravity", true, ev.SessionID, canonicalAntigravityUsagePath(ev.TranscriptPath))
}
