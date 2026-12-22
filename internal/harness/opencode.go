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

const (
	// opencodeHookSchema is bumped whenever the generated plugin contract
	// changes. Schema 2 supports both OpenCode v2.x (empirically verified on
	// OpenCode v2.4.2: default export { id, setup(ctx) } registering via
	// ctx.tool.hook, ctx.session.hook, ctx.shell.hook, ctx.event.subscribe, and
	// ctx.session.prompt) and OpenCode 1.x (named WaypointHooks(ctx) returning
	// the legacy hook map).
	opencodeHookSchema = 2
	opencodeHookMarker = "waypoint-opencode-hooks"
)

type opencodeAdapter struct{}

func (opencodeAdapter) Name() string          { return "opencode" }
func (opencodeAdapter) Aliases() []string     { return []string{"open-code"} }
func (opencodeAdapter) Label() string         { return "OpenCode" }
func (opencodeAdapter) AgentIdentity() string { return "opencode" }
func (opencodeAdapter) SchemaVersion() int    { return opencodeHookSchema }

func (opencodeAdapter) Caps() Capabilities {
	return Capabilities{
		Hooks:               true,
		AsyncHooks:          false,
		PreToolContext:      false, // tool.execute.before can deny by throwing, not inject context
		PostToolContext:     true,  // tool.execute.after appends context to output.output
		DeferredContextHook: false, // PreTool notes defer to PostTool/chat.message via PostToolContext
		StopSystemMessage:   false,
	}
}

func opencodeConfigDir(home string, getenv func(string) string) string {
	if getenv != nil {
		if d := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); d != "" {
			return filepath.Join(d, "opencode")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "opencode")
}

func (opencodeAdapter) ConfigPath(home string, getenv func(string) string) string {
	if getenv != nil {
		if p := strings.TrimSpace(getenv("WP_OPENCODE_PLUGIN")); p != "" {
			return p
		}
	}
	dir := opencodeConfigDir(home, getenv)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "plugins", "waypoint.js")
}

func (opencodeAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if getenv != nil {
		if strings.TrimSpace(getenv("WP_OPENCODE_PLUGIN")) != "" ||
			strings.TrimSpace(getenv("OPENCODE")) != "" ||
			strings.TrimSpace(getenv("OPENCODE_SESSION_ID")) != "" {
			return true
		}
	}
	if lookPath != nil {
		if _, err := lookPath("opencode"); err == nil {
			return true
		}
	}
	dir := opencodeConfigDir(home, getenv)
	return dir != "" && dirExists(dir)
}

type opencodeWire struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	HookEventName  string          `json:"hook_event_name"`
	Source         string          `json:"source"`
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	ToolResponse   json.RawMessage `json:"tool_response"`
	AgentID        string          `json:"agent_id"`
	AgentType      string          `json:"agent_type"`
	Reason         string          `json:"reason"`
	StopHookActive bool            `json:"stop_hook_active"`
}

func (opencodeAdapter) Decode(raw []byte) (Event, error) {
	var w opencodeWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, err
	}
	sid := strings.TrimSpace(w.SessionID)
	if sid != "" {
		sid = SanitizeSessionID(sid)
	}
	ev := Event{
		Harness:        "opencode",
		Event:          w.HookEventName,
		RawEvent:       w.HookEventName,
		SessionID:      sid,
		TranscriptPath: w.TranscriptPath,
		Cwd:            w.Cwd,
		Source:         w.Source,
		Model:          w.Model,
		Prompt:         w.Prompt,
		ToolUseID:      w.ToolUseID,
		ToolResponse:   w.ToolResponse,
		AgentID:        w.AgentID,
		AgentType:      w.AgentType,
		Reason:         w.Reason,
		StopHookActive: w.StopHookActive,
	}
	if w.ToolName != "" {
		ev.RawToolName = w.ToolName
		ev.RawToolInput = w.ToolInput
		ev.ToolName, ev.ToolInput = NormalizeTool("opencode", w.ToolName, w.ToolInput)
	}
	return ev, nil
}

func (opencodeAdapter) Encode(r Reply) []byte {
	if r.Empty() {
		return []byte("{}\n")
	}
	out := map[string]any{}
	if r.StopTurn {
		out["stop"] = true
		if r.StopReason != "" {
			out["stopReason"] = r.StopReason
		}
		b, _ := json.Marshal(out)
		return append(b, '\n')
	}
	switch r.Event {
	case EventPreToolUse:
		if r.Decision == "deny" || r.Decision == "allow" {
			out["decision"] = r.Decision
			if r.Reason != "" {
				out["reason"] = r.Reason
			}
		}
	case EventStop:
		if r.Decision == "continue" && r.Reason != "" {
			out["decision"] = "continue"
			out["reason"] = r.Reason
		}
	}
	if r.Context != "" {
		out["additionalContext"] = r.Context
	}
	if r.SystemMessage != "" {
		out["systemMessage"] = r.SystemMessage
	}
	b, _ := json.Marshal(out)
	return append(b, '\n')
}

func opencodePluginSource(exe string, noPrompts bool) string {
	exeJSON, _ := json.Marshal(exe)
	noPromptsStr := strconv.FormatBool(noPrompts)
	return fmt.Sprintf(`// %s schema=%d no_prompts=%s
// Generated by wp hook opencode. Do not edit by hand; rerun `+"`wp hook opencode`"+` to update.
// Supports both OpenCode v2.x (empirically verified on OpenCode v2.4.2 via
// export default { id, setup(ctx) } + imperative ctx.*.hook / ctx.event.subscribe /
// ctx.session.prompt) and OpenCode 1.x (named export WaypointHooks(ctx) returning
// the legacy hook map).
import { execFileSync } from "node:child_process";

const WP_EXE = %s;
const NO_PROMPTS = %s;
const pendingSystem = new Map();

function resolveCwd(ctx, fallback) {
  const candidates = [
    fallback,
    typeof ctx?.directory === "string" ? ctx.directory : "",
    typeof ctx?.worktree === "string" ? ctx.worktree : ctx?.worktree?.path,
    typeof ctx?.location?.directory === "string" ? ctx.location.directory : "",
    typeof process?.cwd === "function" ? process.cwd() : "",
  ];
  for (const c of candidates) {
    if (typeof c === "string" && c.trim() !== "") return c;
  }
  return "";
}

function runWaypointHook(kind, payload, timeoutMs) {
  const args = ["hook", "run", "--harness", "opencode", "--kind", kind];
  if (NO_PROMPTS && kind === "event") {
    args.push("--no-prompts");
  }
  try {
    const out = execFileSync(WP_EXE, args, {
      input: JSON.stringify(payload),
      encoding: "utf8",
      timeout: timeoutMs,
      maxBuffer: 4 * 1024 * 1024,
      env: { ...process.env, OPENCODE: "1" },
    });
    const trimmed = String(out || "").trim();
    if (!trimmed) return {};
    return JSON.parse(trimmed);
  } catch (err) {
    if (kind === "pre-tool" && process.env.WAYPOINT_RUNNER_READ_ONLY === "1") {
      return { decision: "deny", reason: "Waypoint read-only guard hook failed closed." };
    }
    return {};
  }
}

function queueSystemContext(sessionID, text) {
  if (!sessionID || !text) return;
  const prev = pendingSystem.get(sessionID);
  pendingSystem.set(sessionID, prev ? prev + "\n\n" + text : text);
}

function takeSystemContext(sessionID) {
  if (!sessionID) return "";
  const ctxText = pendingSystem.get(sessionID);
  if (ctxText) pendingSystem.delete(sessionID);
  return ctxText || "";
}

function extractPromptText(parts) {
  if (!Array.isArray(parts)) return "";
  const texts = [];
  for (const part of parts) {
    if (part && part.type === "text" && typeof part.text === "string" && part.text.trim() !== "") {
      texts.push(part.text);
    }
  }
  return texts.join("\n").trim();
}

async function continueSession(ctx, sessionID, reason) {
  if (!sessionID || !reason) return;
  try {
    if (typeof ctx?.session?.prompt === "function") {
      await ctx.session.prompt({ sessionID, prompt: { text: reason } });
      return;
    }
    if (typeof ctx?.client?.session?.promptAsync === "function") {
      await ctx.client.session.promptAsync({
        path: { id: sessionID },
        body: { parts: [{ type: "text", text: reason }] },
      });
      return;
    }
    if (typeof ctx?.client?.session?.prompt === "function") {
      await ctx.client.session.prompt({
        path: { id: sessionID },
        body: { parts: [{ type: "text", text: reason }] },
      });
      return;
    }
  } catch (_) {
    // Fall back to queued system context if the session cannot accept a prompt right now.
  }
  queueSystemContext(sessionID, reason);
}

async function handleSessionEvent(ctx, event) {
  if (!event || !event.type) return;
  const props = event.properties || event.data || event.payload || {};
  const info = props.info || {};
  const sessionID = String(props.sessionID || info.id || event.sessionID || "");
  const cwd = resolveCwd(ctx, info.directory || props.directory || event.location?.directory);
  if (!sessionID) return;
  if (event.type === "session.created") {
    const rep = runWaypointHook("event", {
      session_id: sessionID,
      cwd,
      hook_event_name: "SessionStart",
    }, 10000);
    if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
  } else if (event.type === "session.idle" || event.type === "session.execution.completed") {
    const rep = runWaypointHook("stop", {
      session_id: sessionID,
      cwd,
      hook_event_name: "Stop",
    }, 20000);
    if (rep.systemMessage) {
      queueSystemContext(sessionID, rep.systemMessage);
    }
    if (rep.decision === "continue" && rep.reason) {
      await continueSession(ctx, sessionID, rep.reason);
    }
  } else if (event.type === "session.deleted") {
    pendingSystem.delete(sessionID);
    runWaypointHook("session-end", {
      session_id: sessionID,
      cwd,
      hook_event_name: "SessionEnd",
    }, 2000);
  }
}

async function handlePrompt(ctx, sessionID, prompt, model) {
  if (!sessionID) return;
  const rep = runWaypointHook("event", {
    session_id: sessionID,
    cwd: resolveCwd(ctx, ""),
    hook_event_name: "UserPromptSubmit",
    prompt,
    model,
  }, 300000);
  if (rep.stop) {
    throw new Error(rep.stopReason || "Stopped by Waypoint");
  }
  if (rep.additionalContext) {
    queueSystemContext(sessionID, rep.additionalContext);
  }
}

async function handleToolBefore(ctx, sessionID, toolName, toolInput, callID) {
  const rep = runWaypointHook("pre-tool", {
    session_id: sessionID,
    cwd: resolveCwd(ctx, ""),
    hook_event_name: "PreToolUse",
    tool_name: String(toolName || ""),
    tool_input: toolInput ?? {},
    tool_use_id: String(callID || ""),
  }, 300000);
  if (rep.decision === "deny") {
    throw new Error(rep.reason || "Blocked by Waypoint hook");
  }
}

async function handleToolAfter(ctx, sessionID, toolName, toolInput, callID, target) {
  const rep = runWaypointHook("post-tool", {
    session_id: sessionID,
    cwd: resolveCwd(ctx, ""),
    hook_event_name: "PostToolUse",
    tool_name: String(toolName || ""),
    tool_input: toolInput ?? {},
    tool_use_id: String(callID || ""),
    tool_response: target?.output ?? "",
  }, 25000);
  if (rep.additionalContext && target && typeof target.output === "string") {
    target.output = target.output + "\n\n<system-reminder>\n" + rep.additionalContext + "\n</system-reminder>";
  }
}

// OpenCode 1.x plugin contract (named export returning a hook map).
export const WaypointHooks = async (ctx) => ({
  "shell.env": async (input, output) => {
    if (!output || !output.env) return;
    output.env.OPENCODE = "1";
    if (input?.sessionID) {
      output.env.OPENCODE_SESSION_ID = String(input.sessionID);
    }
  },
  event: async ({ event }) => {
    await handleSessionEvent(ctx, event);
  },
  "chat.message": async (input, output) => {
    const sessionID = String(input?.sessionID || "");
    const prompt = extractPromptText(output?.parts);
    const model = input?.model?.modelID ? String(input.model.modelID) : "";
    await handlePrompt(ctx, sessionID, prompt, model);
  },
  "tool.execute.before": async (input, output) => {
    await handleToolBefore(ctx, String(input?.sessionID || ""), input?.tool, output?.args ?? input?.args, input?.callID);
  },
  "tool.execute.after": async (input, output) => {
    await handleToolAfter(ctx, String(input?.sessionID || ""), input?.tool, input?.args, input?.callID, output);
  },
  "experimental.chat.system.transform": async (input, output) => {
    const sessionID = String(input?.sessionID || "");
    if (!sessionID || !output || !Array.isArray(output.system)) return;
    const ctxText = takeSystemContext(sessionID);
    if (ctxText) output.system.push(ctxText);
  },
});

// OpenCode v2.x plugin contract (default export { id, setup(ctx) } using imperative ctx hooks).
export default {
  id: "waypoint",
  setup: async (ctx) => {
    if (typeof ctx?.shell?.hook === "function") {
      await ctx.shell.hook("create.before", async (ev, out) => {
        const env = out?.env || ev?.env;
        if (!env) return;
        env.OPENCODE = "1";
        if (ev?.sessionID) {
          env.OPENCODE_SESSION_ID = String(ev.sessionID);
        }
      });
    }
    if (typeof ctx?.session?.hook === "function") {
      await ctx.session.hook("prompt", async (ev) => {
        const sessionID = String(ev?.sessionID || ev?.session?.id || "");
        const prompt = typeof ev?.prompt?.text === "string"
          ? ev.prompt.text
          : (typeof ev?.prompt === "string" ? ev.prompt : extractPromptText(ev?.parts || ev?.prompt?.parts));
        const model = String(ev?.model?.modelID || ev?.modelID || (typeof ev?.model === "string" ? ev.model : "") || "");
        await handlePrompt(ctx, sessionID, prompt, model);
      });
      await ctx.session.hook("context", async (ev) => {
        const sessionID = String(ev?.sessionID || ev?.session?.id || "");
        if (!sessionID) return;
        const ctxText = takeSystemContext(sessionID);
        if (!ctxText) return;
        if (Array.isArray(ev?.system)) {
          ev.system.push(ctxText);
        } else if (Array.isArray(ev?.instructions)) {
          ev.instructions.push(ctxText);
        }
      });
    }
    if (typeof ctx?.tool?.hook === "function") {
      await ctx.tool.hook("execute.before", async (ev, out) => {
        const sessionID = String(ev?.sessionID || ev?.session?.id || "");
        await handleToolBefore(ctx, sessionID, ev?.tool || ev?.name, out?.args ?? ev?.input ?? ev?.args, ev?.callID || ev?.id);
      });
      await ctx.tool.hook("execute.after", async (ev, out) => {
        const sessionID = String(ev?.sessionID || ev?.session?.id || "");
        const target = out && typeof out.output === "string" ? out : ev;
        await handleToolAfter(ctx, sessionID, ev?.tool || ev?.name, ev?.input ?? ev?.args, ev?.callID || ev?.id, target);
      });
    }
    if (typeof ctx?.event?.subscribe === "function") {
      const sub = await ctx.event.subscribe();
      if (sub && typeof sub[Symbol.asyncIterator] === "function") {
        (async () => {
          try {
            for await (const ev of sub) {
              await handleSessionEvent(ctx, ev);
            }
          } catch (_) {
            // Event stream ended.
          }
        })();
      }
    }
  },
};
`, opencodeHookMarker, opencodeHookSchema, noPromptsStr, string(exeJSON), noPromptsStr)
}

func (opencodeAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	if path == "" {
		return InstallResult{}, errors.New("opencode plugin path is empty")
	}
	res := InstallResult{Path: path}
	old, err := os.ReadFile(path) // #nosec G304 -- user's opencode plugin path
	existed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	ours := existed && bytes.Contains(old, []byte(opencodeHookMarker))
	res.Present = ours
	if existed && !ours {
		return res, fmt.Errorf("%s already exists and is not managed by Waypoint; move or remove it before running wp hook opencode", path)
	}
	if opts.OnlyIfInstalled && !ours {
		return res, nil
	}
	if opts.Uninstall {
		if !ours {
			return res, nil
		}
		res.Changed = true
		if opts.DryRun {
			return res, nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		return res, nil
	}
	noPrompts := opts.NoPrompts
	if opts.KeepNoPrompts && ours {
		noPrompts = bytes.Contains(old, []byte("no_prompts=true"))
	}
	res.NoPrompts = noPrompts
	exe := opts.Exe
	if exe == "" {
		exe = "wp"
	}
	want := []byte(opencodePluginSource(exe, noPrompts))
	if existed && bytes.Equal(old, want) {
		return res, nil
	}
	res.Changed = true
	if opts.DryRun {
		return res, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return res, err
	}
	if existed {
		bak, berr := writeBackupFile(path, old)
		if berr == nil {
			res.Backup = bak
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".waypoint-opencode-*")
	if err != nil {
		return res, err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(want); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}
	return res, nil
}
