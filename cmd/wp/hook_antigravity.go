package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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

// confineReadPathAllowed verifies that every path referenced by a read/search
// tool call resolves within confineRoot (after symlink resolution), denying
// traversal or external reads on confined read-only runner jobs (WP-2999).
func confineReadPathAllowed(confineRoot, toolName string, rawInput json.RawMessage) (bool, string) {
	if toolName == harness.ToolStructuredOutput {
		return true, ""
	}
	root, err := filepath.EvalSymlinks(confineRoot)
	if err != nil {
		return false, "This is a confined read-only job and its checkout root could not be resolved."
	}
	root = filepath.Clean(root)
	var m map[string]any
	if len(rawInput) > 0 && json.Unmarshal(rawInput, &m) != nil {
		return false, "This is a confined read-only job and its tool arguments could not be parsed."
	}
	checkPath := func(p string) (bool, string) {
		if p == "" {
			return true, ""
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		p = filepath.Clean(p)
		resolved := resolveClosestSymlink(p)
		if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
			return false, "This is a confined read-only job: reading outside the checkout is not allowed."
		}
		return true, ""
	}
	keys := []string{"file_path", "path", "Path", "directory", "DirectoryPath", "SearchPath", "search_path", "SearchDirectory", "search_directory", "AbsolutePath", "absolute_path", "TargetFile", "target_file"}
	sawPath := false
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				sawPath = true
				if ok, why := checkPath(strings.TrimSpace(s)); !ok {
					return false, why
				}
			}
		}
	}
	if toolName == harness.ToolRead && !sawPath {
		return false, "This is a confined read-only job: read calls must specify a path inside the checkout."
	}
	return true, ""
}

// resolveClosestSymlink resolves symlinks for path or its deepest existing
// ancestor so non-existent targets beneath a symlink outside the root are
// caught accurately.
func resolveClosestSymlink(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r)
	}
	cur := p
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return filepath.Clean(r)
		}
	}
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
	c.detachUsageSync(ev.SessionID, canonicalAntigravityUsagePath(ev.TranscriptPath))
}
