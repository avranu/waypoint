package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Pi hooks run through a generated TypeScript extension
// (~/.pi/agent/extensions/waypoint/index.ts) loaded by Pi's jiti runtime.
// When the full Waypoint-Pi harness extension (tools/pi-harness) is also
// installed, both coordinate via Symbol.for("waypoint.pi.bridge.v1") so
// `wp hook run --harness pi` never fires twice for the same lifecycle event.
const (
	piHookSchema = 1
	piHookMarker = "waypoint-pi-hooks"
)

type piAdapter struct{}

func (piAdapter) Name() string          { return "pi" }
func (piAdapter) Aliases() []string     { return []string{"pi-coding-agent", "pi-agent"} }
func (piAdapter) Label() string         { return "Pi" }
func (piAdapter) AgentIdentity() string { return "pi" }
func (piAdapter) SchemaVersion() int    { return piHookSchema }

func (piAdapter) Caps() Capabilities {
	return Capabilities{
		Hooks:               true,
		AsyncHooks:          false,
		PreToolContext:      true,
		PostToolContext:     true,
		DeferredContextHook: false,
		SubagentHooks:       true,
		NativeModelSwitch:   true,
		StopSystemMessage:   true,
		PreToolClassifier:   false,
	}
}

func piAgentDir(home string, getenv func(string) string) string {
	if getenv != nil {
		if d := strings.TrimSpace(getenv("PI_CODING_AGENT_DIR")); d != "" {
			return filepath.Clean(d)
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

func (piAdapter) ConfigPath(home string, getenv func(string) string) string {
	if getenv != nil {
		if p := strings.TrimSpace(getenv("WP_PI_EXTENSION")); p != "" {
			return filepath.Clean(p)
		}
	}
	dir := piAgentDir(home, getenv)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "extensions", "waypoint", "index.ts")
}

func (piAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if getenv != nil {
		if strings.TrimSpace(getenv("WP_PI_EXTENSION")) != "" ||
			strings.TrimSpace(getenv("PI_CODING_AGENT")) != "" ||
			strings.TrimSpace(getenv("PI_HARNESS")) != "" ||
			strings.TrimSpace(getenv("PI_SESSION_ID")) != "" {
			return true
		}
	}
	if lookPath != nil {
		if _, err := lookPath("pi"); err == nil {
			return true
		}
	}
	dir := piAgentDir(home, getenv)
	return dir != "" && dirExists(dir)
}

type piWire struct {
	SessionID            string          `json:"session_id"`
	TranscriptPath       string          `json:"transcript_path"`
	Cwd                  string          `json:"cwd"`
	HookEventName        string          `json:"hook_event_name"`
	Source               string          `json:"source"`
	Model                string          `json:"model"`
	FromModel            string          `json:"from_model"`
	ToModel              string          `json:"to_model"`
	Prompt               string          `json:"prompt"`
	ToolName             string          `json:"tool_name"`
	ToolInput            json.RawMessage `json:"tool_input"`
	ToolUseID            string          `json:"tool_use_id"`
	ToolResponse         json.RawMessage `json:"tool_response"`
	AgentID              string          `json:"agent_id"`
	AgentType            string          `json:"agent_type"`
	Reason               string          `json:"reason"`
	StopHookActive       bool            `json:"stop_hook_active"`
	LastAssistantMessage string          `json:"last_assistant_message"`
}

func (piAdapter) Decode(raw []byte) (Event, error) {
	var w piWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, err
	}
	sid := strings.TrimSpace(w.SessionID)
	if sid != "" {
		sid = SanitizeSessionID(sid)
	}
	ev := Event{
		Harness:        "pi",
		Event:          w.HookEventName,
		RawEvent:       w.HookEventName,
		SessionID:      sid,
		TranscriptPath: w.TranscriptPath,
		Cwd:            w.Cwd,
		Source:         w.Source,
		Model:          w.Model,
		FromModel:      w.FromModel,
		ToModel:        w.ToModel,
		Prompt:         w.Prompt,
		ToolUseID:      w.ToolUseID,
		ToolResponse:   w.ToolResponse,
		AgentID:        w.AgentID,
		AgentType:      w.AgentType,
		Reason:         w.Reason,
		StopHookActive: w.StopHookActive,
		LastMessage:    w.LastAssistantMessage,
	}
	if w.ToolName != "" {
		ev.RawToolName = w.ToolName
		ev.RawToolInput = w.ToolInput
		ev.ToolName, ev.ToolInput = NormalizeTool("pi", w.ToolName, w.ToolInput)
	}
	return ev, nil
}

type piReplyWire struct {
	Stop              bool   `json:"stop,omitempty"`
	StopReason        string `json:"stopReason,omitempty"`
	Decision          string `json:"decision,omitempty"`
	Reason            string `json:"reason,omitempty"`
	AdditionalContext string `json:"additionalContext,omitempty"`
	SystemMessage     string `json:"systemMessage,omitempty"`
}

func (piAdapter) Encode(rep Reply) []byte {
	if rep.Empty() {
		return []byte("{}\n")
	}
	w := piReplyWire{
		Stop:              rep.StopTurn,
		StopReason:        rep.StopReason,
		Decision:          rep.Decision,
		Reason:            rep.Reason,
		AdditionalContext: rep.Context,
		SystemMessage:     rep.SystemMessage,
	}
	b, err := json.Marshal(w)
	if err != nil {
		return []byte("{}\n")
	}
	return append(b, '\n')
}

func piExtensionSource(exe string, noPrompts bool) string {
	noPromptsStr := "false"
	if noPrompts {
		noPromptsStr = "true"
	}
	return fmt.Sprintf(`// %s schema=%d no_prompts=%s
// Installed by Waypoint (wp hook pi). Do not edit by hand; re-run "wp hook pi".
import { spawnSync } from "node:child_process";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

const WP_EXE = %s;
const NO_PROMPTS = %s;
const BRIDGE_KEY = Symbol.for("waypoint.pi.bridge.v1");

function runWp(kind: string, payload: Record<string, unknown>, cwd: string, timeoutMs: number): Record<string, unknown> {
  const args = ["hook", "run", "--harness", "pi", "--kind", kind];
  if (NO_PROMPTS) args.push("--no-prompts");
  const res = spawnSync(WP_EXE, args, {
    cwd,
    input: JSON.stringify(payload),
    encoding: "utf8",
    timeout: timeoutMs,
    maxBuffer: 4 * 1024 * 1024,
    env: { ...process.env, PI_CODING_AGENT: "1" },
  });
  if (res.status !== 0 || !res.stdout?.trim()) {
    if (kind === "pre-tool" && process.env.WAYPOINT_RUNNER_READ_ONLY) {
      return { decision: "deny", reason: "Waypoint pre-tool hook unavailable in read-only mode." };
    }
    return {};
  }
  try {
    return JSON.parse(res.stdout.trim()) as Record<string, unknown>;
  } catch {
    return {};
  }
}

function modelID(ctx: Pick<ExtensionContext, "model">): string {
  const m = ctx.model as { provider?: string; id?: string } | undefined;
  if (!m) return "";
  return m.provider && m.id ? m.provider + "/" + m.id : (m.id ?? m.provider ?? "");
}

function lastAssistantText(ctx: ExtensionContext): string {
  try {
    const branch = ctx.sessionManager.getBranch();
    for (let i = branch.length - 1; i >= 0; i--) {
      const e = branch[i] as { type?: string; message?: { role?: string; content?: Array<{ type?: string; text?: string }> } };
      if (e.type === "message" && e.message?.role === "assistant" && Array.isArray(e.message.content)) {
        const txt = e.message.content.filter((c) => c?.type === "text" && typeof c.text === "string").map((c) => c.text!).join("\n").trim();
        if (txt) return txt;
      }
    }
  } catch {}
  return "";
}

export default function waypointPiHookBridge(pi: ExtensionAPI): void {
  // Yield cleanly if the full Waypoint-Pi harness extension is already active.
  if ((globalThis as Record<symbol, boolean>)[BRIDGE_KEY]) return;
  (globalThis as Record<symbol, boolean>)[BRIDGE_KEY] = true;

  let cachedInstructions = "";
  let stopActive = false;

  pi.on("session_start", (event, ctx) => {
    const rep = runWp("event", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "SessionStart",
      source: event.reason,
      model: modelID(ctx),
    }, ctx.cwd, 10_000);
    if (typeof rep.additionalContext === "string" && rep.additionalContext) {
      cachedInstructions = rep.additionalContext;
    }
  });

  pi.on("model_select", (event, ctx) => {
    const prev = event.previousModel as { provider?: string; id?: string } | undefined;
    const fromModel = prev?.provider && prev?.id ? prev.provider + "/" + prev.id : (prev?.id ?? "");
    const toModel = modelID(ctx);
    const rep = runWp("event", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "PostModelSwitch",
      source: "context",
      model: toModel,
      from_model: fromModel,
      to_model: toModel,
    }, ctx.cwd, 8_000);
    if (typeof rep.additionalContext === "string" && rep.additionalContext) {
      cachedInstructions = cachedInstructions ? cachedInstructions + "\n\n" + rep.additionalContext : rep.additionalContext;
    }
  });

  pi.on("input", (event, ctx) => {
    if (event.source !== "interactive" && event.source !== "rpc") return { action: "continue" as const };
    stopActive = false;
    const rep = runWp("event", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "UserPromptSubmit",
      prompt: NO_PROMPTS ? "" : event.text,
      model: modelID(ctx),
    }, ctx.cwd, 30_000);
    if (typeof rep.additionalContext === "string" && rep.additionalContext) {
      cachedInstructions = cachedInstructions ? cachedInstructions + "\n\n" + rep.additionalContext : rep.additionalContext;
    }
    if (rep.stop === true) {
      if (typeof rep.stopReason === "string" && rep.stopReason) ctx.ui.notify(rep.stopReason, "info");
      return { action: "handled" as const };
    }
    return { action: "continue" as const };
  });

  pi.on("before_agent_start", (event) => {
    if (!cachedInstructions) return undefined;
    const sections = event.systemPromptOptions?.sections;
    if (sections && typeof sections === "object" && event.systemPromptOptions?.forceSystemPrompt === undefined) {
      sections.waypoint_instructions = cachedInstructions;
      return undefined;
    }
    return { systemPrompt: event.systemPrompt + "\n\n" + cachedInstructions };
  });

  pi.on("tool_call", (event, ctx) => {
    const rep = runWp("pre-tool", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "PreToolUse",
      tool_use_id: event.toolCallId,
      tool_name: event.toolName,
      tool_input: event.input ?? {},
      model: modelID(ctx),
    }, ctx.cwd, 30_000);
    if (rep.decision === "deny" || rep.stop === true) {
      return { block: true, reason: String(rep.reason || rep.stopReason || "Blocked by Waypoint.") };
    }
    return undefined;
  });

  pi.on("tool_result", (event, ctx) => {
    const text = event.content.filter((c) => c.type === "text").map((c) => (c as { text: string }).text).join("\n");
    const rep = runWp("post-tool", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "PostToolUse",
      tool_use_id: event.toolCallId,
      tool_name: event.toolName,
      tool_input: event.input ?? {},
      tool_response: { output: text.slice(0, 4000), is_error: event.isError },
      model: modelID(ctx),
    }, ctx.cwd, 15_000);
    if (typeof rep.additionalContext === "string" && rep.additionalContext) {
      const nonText = event.content.filter((c) => c.type !== "text");
      return {
        content: [{ type: "text" as const, text: text + "\n\n<system-reminder>\n" + rep.additionalContext + "\n</system-reminder>" }, ...nonText],
        ...(event.structuredContent !== undefined ? { structuredContent: event.structuredContent } : {}),
      };
    }
    return undefined;
  });

  pi.on("session_compact", (_event, ctx) => {
    runWp("event", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "PostCompact",
      model: modelID(ctx),
    }, ctx.cwd, 8_000);
    const rep = runWp("event", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "SessionStart",
      source: "compact",
      model: modelID(ctx),
    }, ctx.cwd, 10_000);
    if (typeof rep.additionalContext === "string" && rep.additionalContext) {
      cachedInstructions = rep.additionalContext;
    }
  });

  pi.on("agent_before_settle", (event, ctx) => {
    if (event.outcome !== "completed") return undefined;
    const rep = runWp("stop", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "Stop",
      stop_hook_active: stopActive,
      last_assistant_message: lastAssistantText(ctx),
      model: modelID(ctx),
    }, ctx.cwd, 20_000);
    if (rep.decision === "continue" && typeof rep.reason === "string" && rep.reason) {
      stopActive = true;
      return {
        entries: [...event.entries, { type: "custom_message", customType: "wp-stop-continue", content: rep.reason, display: true }],
        continue: true,
      };
    }
    if (typeof rep.systemMessage === "string" && rep.systemMessage && ctx.hasUI) {
      ctx.ui.notify(rep.systemMessage, "info");
    }
    return undefined;
  });

  pi.on("session_shutdown", (event, ctx) => {
    runWp("session-end", {
      session_id: ctx.sessionManager.getSessionId(),
      transcript_path: ctx.sessionManager.getSessionFile() ?? "",
      cwd: ctx.cwd,
      hook_event_name: "SessionEnd",
      reason: event.reason,
      model: modelID(ctx),
    }, ctx.cwd, 5_000);
  });
}
`, piHookMarker, piHookSchema, noPromptsStr, strconv.Quote(exe), noPromptsStr)
}

func parsePiExtensionMeta(raw []byte) (present, noPrompts bool) {
	first, _, _ := strings.Cut(string(raw), "\n")
	if !strings.Contains(first, piHookMarker) {
		return false, false
	}
	return true, strings.Contains(first, "no_prompts=true")
}

func (piAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	target := configTarget(path)
	res := InstallResult{Path: target}

	prev, err := os.ReadFile(target) // #nosec G304 -- user's Pi extension file
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	exists := err == nil
	present, prevNoPrompts := parsePiExtensionMeta(prev)
	res.Present = present
	res.NoPrompts = prevNoPrompts

	if opts.OnlyIfInstalled && !present {
		return res, nil
	}

	if opts.Uninstall {
		if !exists || !present {
			return res, nil
		}
		res.Changed = true
		res.Present = false
		if opts.DryRun {
			return res, nil
		}
		backup, berr := writeBackupFile(target, prev)
		if berr != nil {
			return res, berr
		}
		res.Backup = backup
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		return res, nil
	}

	noPrompts := opts.NoPrompts
	if opts.KeepNoPrompts && present {
		noPrompts = prevNoPrompts
	}
	res.NoPrompts = noPrompts

	want := []byte(piExtensionSource(opts.Exe, noPrompts))
	if exists && bytes.Equal(prev, want) {
		res.Present = true
		return res, nil
	}

	res.Changed = true
	res.Present = true
	if opts.DryRun {
		return res, nil
	}

	if exists {
		backup, berr := writeBackupFile(target, prev)
		if berr != nil {
			return res, berr
		}
		res.Backup = backup
	}

	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return res, err
	}
	f, err := os.CreateTemp(dir, ".wp-pi-*.tmp")
	if err != nil {
		return res, err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp) // #nosec G703
		return res, err
	}
	if _, err := f.Write(want); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp) // #nosec G703
		return res, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp) // #nosec G703
		return res, err
	}
	if !fileHolds(target, prev) {
		_ = os.Remove(tmp) // #nosec G703
		return res, fmt.Errorf("%s %w", target, errConfigChanged)
	}
	if err := os.Rename(tmp, target); err != nil { // #nosec G703
		_ = os.Remove(tmp) // #nosec G703
		return res, err
	}
	return res, nil
}
