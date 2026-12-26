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

// OpenCode hooks run through a generated v2 plugin
// (~/.config/opencode/plugins/waypoint/index.js), not a hooks.json file:
// OpenCode has no settings-file hook table. The plugin bridges OpenCode's
// imperative v2 hooks (tool execute before/after, permission evaluate,
// session prompt/context/idle, session created/deleted events) into
// `wp hook run --harness opencode --kind ...` with a canonical JSON payload.
const (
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
		Hooks:          true,
		AsyncHooks:     false,
		PreToolContext: false, // tool.execute.before can deny (throw) but not inject context
		// PostToolContext: tool.execute.after appends context to the result,
		// which the dispatcher flushes through deferred notes without it.
		SubagentHooks: true, // plugin reports child sessions as SubagentStart/Stop on the root session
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
	return filepath.Join(dir, "plugins", "waypoint", "index.js")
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

// opencodeWire is the plugin's canonical payload to `wp hook run`.
type opencodeWire struct {
	SessionID           string          `json:"session_id"`
	Cwd                 string          `json:"cwd"`
	Model               string          `json:"model"`
	Prompt              string          `json:"prompt"`
	HookEventName       string          `json:"hook_event_name"`
	ToolName            string          `json:"tool_name"`
	ToolInput           json.RawMessage `json:"tool_input"`
	ToolUseID           string          `json:"tool_use_id"`
	ToolResponse        json.RawMessage `json:"tool_response"`
	AgentID             string          `json:"agent_id"`
	AgentType           string          `json:"agent_type"`
	StopHookActive      bool            `json:"stop_hook_active"`
	PermissionAction    string          `json:"permission_action"`
	PermissionResources []string        `json:"permission_resources"`
	PermissionEffect    string          `json:"permission_effect"`
	WPDecision          string          `json:"wp_decision"`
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
		Harness:             "opencode",
		Event:               w.HookEventName,
		RawEvent:            w.HookEventName,
		SessionID:           sid,
		Cwd:                 w.Cwd,
		Model:               w.Model,
		Prompt:              w.Prompt,
		ToolUseID:           w.ToolUseID,
		AgentID:             w.AgentID,
		AgentType:           w.AgentType,
		StopHookActive:      w.StopHookActive,
		PermissionAction:    w.PermissionAction,
		PermissionResources: w.PermissionResources,
		PermissionEffect:    w.PermissionEffect,
		WPDecision:          w.WPDecision,
	}
	if len(w.ToolResponse) > 0 {
		ev.ToolResponse = w.ToolResponse
	}
	if w.ToolName != "" {
		ev.RawToolName = w.ToolName
		ev.RawToolInput = w.ToolInput
		ev.ToolName, ev.ToolInput = NormalizeTool("opencode", w.ToolName, w.ToolInput)
	} else if w.PermissionAction != "" {
		ev.RawToolName = w.PermissionAction
		ev.ToolName, ev.ToolInput = NormalizeOpenCodePermission(w.PermissionAction, w.PermissionResources)
	}
	return ev, nil
}

func (opencodeAdapter) EventForKind(kind string) string {
	switch kind {
	case KindPreTool:
		return EventPreToolUse
	case KindPostTool:
		return EventPostToolUse
	case KindPermission:
		return EventPermission
	case KindStop:
		return EventStop
	case KindSessionEnd:
		return EventSessionEnd
	default:
		return ""
	}
}

// Encode always answers with one JSON object: the plugin parses stdout and
// treats a missing decision as "leave OpenCode's own defaults alone".
func (opencodeAdapter) Encode(r Reply) []byte {
	out := map[string]any{}
	if r.StopTurn {
		out["stop"] = true
		if r.StopReason != "" {
			out["stopReason"] = r.StopReason
		}
	}
	if r.Decision != "" {
		out["decision"] = r.Decision
	}
	if r.Reason != "" {
		out["reason"] = r.Reason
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
	return fmt.Sprintf(`// %s schema=%d no_prompts=%s
// Generated by wp hook opencode. Do not edit by hand; rerun "wp hook opencode" to update.
// Targets OpenCode v2: directory plugin using default { id, setup(ctx) } with
// ctx.shell/session/tool/permission/event imperative hooks.
import { execFile } from "node:child_process";

const WP_EXE = %s;
const NO_PROMPTS = %s;

const pendingSystem = new Map();
const toolCallCache = new Map();
const stopActive = new Set();
const pendingStopReason = new Map();
const sessionParents = new Map();
const sessionCwd = new Map();
const subagentStopped = new Set();
const lastPrompt = new Map();

function resolveCwd(ctx, fallback, sessionID, rootSessionID) {
  const candidates = [
    fallback,
    sessionID ? sessionCwd.get(sessionID) : "",
    rootSessionID ? sessionCwd.get(rootSessionID) : "",
    typeof ctx?.location?.directory === "string" ? ctx.location.directory : "",
    typeof ctx?.directory === "string" ? ctx.directory : "",
    typeof process?.cwd === "function" ? process.cwd() : "",
  ];
  for (const c of candidates) {
    if (typeof c === "string" && c.trim() !== "") return c;
  }
  return "";
}

function runnerReadOnly() {
  const ro = process.env.WAYPOINT_RUNNER_READ_ONLY;
  const rj = process.env.WAYPOINT_RUNNER_READ_JOB;
  return (ro !== undefined && ro !== "") || (rj !== undefined && rj !== "");
}

function failClosed(kind) {
  if ((kind === "pre-tool" || kind === "permission") && runnerReadOnly()) {
    return { decision: "deny", reason: "Waypoint read-only guard hook failed closed." };
  }
  return {};
}

function runWaypointHook(kind, payload, timeoutMs) {
  const args = ["hook", "run", "--harness", "opencode", "--kind", kind];
  if (NO_PROMPTS && kind === "event") args.push("--no-prompts");
  return new Promise((resolve) => {
    let settled = false;
    const done = (val) => { if (!settled) { settled = true; resolve(val); } };
    try {
      const child = execFile(WP_EXE, args, {
        encoding: "utf8", timeout: timeoutMs, maxBuffer: 4 * 1024 * 1024,
        env: { ...process.env, OPENCODE: "1" },
      }, (err, stdout) => {
        if (err) { done(failClosed(kind)); return; }
        const trimmed = String(stdout || "").trim();
        if (!trimmed) { done(failClosed(kind)); return; }
        try { done(JSON.parse(trimmed)); } catch (_) { done(failClosed(kind)); }
      });
      if (child.stdin) {
        child.stdin.on("error", () => {});
        child.stdin.end(JSON.stringify(payload));
      }
    } catch (_) { done(failClosed(kind)); }
  });
}

function queueSystemContext(sessionID, text) {
  if (!sessionID || !text) return;
  const prev = pendingSystem.get(sessionID);
  pendingSystem.set(sessionID, prev ? prev + "\n\n" + text : text);
}

async function fetchSessionParent(ctx, sessionID) {
  if (!sessionID) return "";
  if (sessionParents.has(sessionID)) return sessionParents.get(sessionID) || "";
  if (typeof ctx?.session?.get !== "function") return "";
  try {
    const info = await ctx.session.get({ sessionID });
    if (info && typeof info === "object") {
      const dir = info.location?.directory;
      if (typeof dir === "string" && dir.trim() !== "") sessionCwd.set(sessionID, dir);
      const parentID = typeof info.parentID === "string" ? info.parentID.trim() : "";
      sessionParents.set(sessionID, parentID);
      return parentID;
    }
  } catch (_) {}
  return "";
}

async function resolveSessionIdentity(ctx, sessionID) {
  if (!sessionID) return { rootSessionID: "", isChild: false };
  const firstParent = await fetchSessionParent(ctx, sessionID);
  if (!firstParent) return { rootSessionID: sessionID, isChild: false };
  let cur = firstParent;
  const seen = new Set([sessionID, cur]);
  for (let depth = 0; depth < 16; depth++) {
    const next = await fetchSessionParent(ctx, cur);
    if (!next || seen.has(next)) break;
    seen.add(next);
    cur = next;
  }
  return { rootSessionID: cur, isChild: true };
}

function agentFields(id, sessionID) {
  return id.isChild ? { agent_id: sessionID, agent_type: "subagent" } : {};
}

function promptOf(sessionID) {
  return lastPrompt.get(sessionID) || "";
}

async function continueSession(ctx, sessionID, reason) {
  if (!sessionID || !reason) return;
  try {
    if (typeof ctx?.session?.synthetic === "function") {
      await ctx.session.synthetic({ sessionID, text: reason, metadata: { source: "waypoint" } });
      return;
    }
    if (typeof ctx?.session?.prompt === "function") {
      await ctx.session.prompt({ sessionID, text: reason });
      return;
    }
  } catch (_) {}
  queueSystemContext(sessionID, reason);
}

async function handleStop(ctx, sessionID, cwd) {
  if (!sessionID) return;
  const id = await resolveSessionIdentity(ctx, sessionID);
  if (id.isChild) {
    if (!subagentStopped.has(sessionID)) {
      subagentStopped.add(sessionID);
      await runWaypointHook("event", {
        session_id: id.rootSessionID,
        cwd: resolveCwd(ctx, cwd, sessionID, id.rootSessionID),
        hook_event_name: "SubagentStop",
        ...agentFields(id, sessionID),
      }, 5000);
    }
    return;
  }
  const rep = await runWaypointHook("stop", {
    session_id: sessionID,
    cwd: resolveCwd(ctx, cwd, sessionID, sessionID),
    hook_event_name: "Stop",
    stop_hook_active: stopActive.has(sessionID),
    prompt: promptOf(sessionID),
  }, 20000);
  if (rep.decision === "continue" && rep.reason) {
    stopActive.add(sessionID);
    pendingStopReason.set(sessionID, rep.reason);
    if (rep.systemMessage) queueSystemContext(sessionID, rep.systemMessage);
    await continueSession(ctx, sessionID, rep.reason);
  } else {
    stopActive.delete(sessionID);
    pendingStopReason.delete(sessionID);
  }
}

async function handleSessionEvent(ctx, event) {
  if (!event || !event.type) return;
  const data = event.data || event.properties || {};
  const sessionID = String(data.sessionID || event.sessionID || "");
  if (!sessionID) return;
  const dir = data.location?.directory || event.location?.directory || "";
  if (event.type === "session.created") {
    if (typeof dir === "string" && dir.trim() !== "") sessionCwd.set(sessionID, dir);
    if (Object.prototype.hasOwnProperty.call(data, "parentID") &&
        (data.parentID === null || typeof data.parentID === "string")) {
      sessionParents.set(sessionID, typeof data.parentID === "string" ? data.parentID.trim() : "");
    }
    const id = await resolveSessionIdentity(ctx, sessionID);
    if (id.isChild) {
      subagentStopped.delete(sessionID);
      const rep = await runWaypointHook("event", {
        session_id: id.rootSessionID,
        cwd: resolveCwd(ctx, dir, sessionID, id.rootSessionID),
        hook_event_name: "SubagentStart",
        ...agentFields(id, sessionID),
      }, 10000);
      if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
      return;
    }
    const rep = await runWaypointHook("event", {
      session_id: sessionID,
      cwd: resolveCwd(ctx, dir, sessionID, sessionID),
      hook_event_name: "SessionStart",
    }, 10000);
    if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
  } else if (event.type === "session.deleted") {
    const id = await resolveSessionIdentity(ctx, sessionID);
    const cwd = resolveCwd(ctx, dir, sessionID, id.rootSessionID);
    const alreadyStopped = subagentStopped.has(sessionID);
    pendingSystem.delete(sessionID);
    stopActive.delete(sessionID);
    pendingStopReason.delete(sessionID);
    subagentStopped.delete(sessionID);
    sessionParents.delete(sessionID);
    sessionCwd.delete(sessionID);
    lastPrompt.delete(sessionID);
    if (id.isChild) {
      if (!alreadyStopped) {
        await runWaypointHook("event", {
          session_id: id.rootSessionID, cwd, hook_event_name: "SubagentStop",
          ...agentFields(id, sessionID),
        }, 2000);
      }
      return;
    }
    await runWaypointHook("session-end", {
      session_id: sessionID, cwd, hook_event_name: "SessionEnd", prompt: promptOf(sessionID),
    }, 2000);
  }
}

export default {
  id: "waypoint",
  setup: async (ctx) => {
    const disposers = [];
    const track = (handle) => {
      if (handle && typeof handle.dispose === "function") disposers.push(handle);
    };

    if (typeof ctx?.shell?.hook === "function") {
      try {
        track(await ctx.shell.hook("create.before", async (ev) => {
          if (ev && ev.env) ev.env.OPENCODE = "1";
        }));
      } catch (e) { console.error("waypoint: shell hook registration failed: " + e); }
    }

    if (typeof ctx?.session?.hook === "function") {
      try {
        track(await ctx.session.hook("prompt", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          if (!sessionID) return;
          const prompt = typeof ev?.prompt?.text === "string" ? ev.prompt.text
            : (typeof ev?.prompt === "string" ? ev.prompt : "");
          const id = await resolveSessionIdentity(ctx, sessionID);
          if (id.isChild) {
            if (subagentStopped.delete(sessionID)) {
              const rep = await runWaypointHook("event", {
                session_id: id.rootSessionID,
                cwd: resolveCwd(ctx, "", sessionID, id.rootSessionID),
                hook_event_name: "SubagentStart", prompt,
                ...agentFields(id, sessionID),
              }, 10000);
              if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
            }
            return;
          }
          lastPrompt.set(sessionID, prompt);
          if (ev?.metadata?.source === "waypoint" ||
              (pendingStopReason.has(sessionID) && pendingStopReason.get(sessionID) === prompt)) {
            pendingStopReason.delete(sessionID);
            return;
          }
          stopActive.delete(sessionID);
          pendingStopReason.delete(sessionID);
          const rep = await runWaypointHook("event", {
            session_id: sessionID,
            cwd: resolveCwd(ctx, "", sessionID, sessionID),
            hook_event_name: "UserPromptSubmit", prompt,
          }, 120000);
          if (rep.stop) throw new Error(rep.stopReason || "Stopped by Waypoint");
          if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
        }));

        track(await ctx.session.hook("context", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          if (!sessionID || !Array.isArray(ev?.system)) return;
          const text = pendingSystem.get(sessionID);
          if (!text) return;
          pendingSystem.delete(sessionID);
          ev.system.push({ type: "text", text });
        }));

        track(await ctx.session.hook("experimental.idle", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          if (!sessionID) return;
          await handleStop(ctx, sessionID, "");
        }));
      } catch (e) { console.error("waypoint: session hook registration failed: " + e); }
    }

    if (typeof ctx?.tool?.hook === "function") {
      try {
        track(await ctx.tool.hook("execute.before", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          const id = await resolveSessionIdentity(ctx, sessionID);
          const rep = await runWaypointHook("pre-tool", {
            session_id: id.rootSessionID || sessionID,
            cwd: resolveCwd(ctx, "", sessionID, id.rootSessionID),
            hook_event_name: "PreToolUse",
            tool_name: String(ev?.tool || ""),
            tool_input: ev?.input ?? {},
            tool_use_id: String(ev?.id || ""),
            prompt: promptOf(sessionID),
            ...agentFields(id, sessionID),
          }, 300000);
          if (rep.decision === "deny") {
            throw new Error(rep.reason || "Blocked by Waypoint hook");
          }
          const callID = String(ev?.id || "");
          if (callID) {
            toolCallCache.set(callID, {
              tool: String(ev?.tool || ""),
              input: ev?.input ?? {},
              cwd: resolveCwd(ctx, "", sessionID, id.rootSessionID),
              wpDecision: rep.decision || "",
              rootSessionID: id.rootSessionID || sessionID,
              isChild: id.isChild,
              agentID: sessionID,
            });
            if (toolCallCache.size > 512) toolCallCache.delete(toolCallCache.keys().next().value);
          }
        }));

        track(await ctx.tool.hook("execute.after", async (ev) => {
          const callID = String(ev?.id || "");
          const cached = callID ? toolCallCache.get(callID) : undefined;
          if (callID) toolCallCache.delete(callID);
          const sessionID = String(ev?.sessionID || "");
          const id = await resolveSessionIdentity(ctx, sessionID);
          const toolResp = ev?.status === "completed"
            ? (ev?.result?.output ?? ev?.result?.content ?? "")
            : (ev?.error ? String(ev.error?.message || ev.error) : "");
          const rep = await runWaypointHook("post-tool", {
            session_id: (cached && cached.rootSessionID) || id.rootSessionID || sessionID,
            cwd: resolveCwd(ctx, "", sessionID, id.rootSessionID),
            hook_event_name: "PostToolUse",
            tool_name: String(ev?.tool || (cached && cached.tool) || ""),
            tool_input: ev?.input ?? (cached && cached.input) ?? {},
            tool_use_id: callID,
            tool_response: toolResp,
            prompt: promptOf(sessionID),
            ...(cached && cached.isChild ? { agent_id: cached.agentID, agent_type: "subagent" } : agentFields(id, sessionID)),
          }, 25000);
          if (rep.additionalContext) {
            const reminder = "<system-reminder>\n" + rep.additionalContext + "\n</system-reminder>";
            if (ev?.status === "completed" && ev?.result && typeof ev.result.output === "string") {
              ev.result.output = ev.result.output + "\n\n" + reminder;
            } else if (ev?.status === "completed" && ev?.result && Array.isArray(ev.result.content)) {
              ev.result.content.push({ type: "text", text: reminder });
            } else {
              queueSystemContext(sessionID, rep.additionalContext);
            }
          }
          if (rep.stop) {
            if (rep.stopReason) queueSystemContext(sessionID, rep.stopReason);
            if (typeof ctx?.session?.interrupt === "function" && sessionID) {
              try { await ctx.session.interrupt({ sessionID }); } catch (_) {}
            }
          }
        }));
      } catch (e) { console.error("waypoint: tool hook registration failed: " + e); }
    }

    if (typeof ctx?.permission?.hook === "function") {
      try {
        track(await ctx.permission.hook("evaluate", async (ev) => {
          if (!ev || ev.effect === "deny") return;
          const sessionID = String(ev.sessionID || "");
          const callID = String(ev.source?.id || "");
          const cached = callID ? toolCallCache.get(callID) : undefined;
          let rootSessionID = sessionID;
          let cwd = "";
          let agentPayload = {};
          if (cached) {
            rootSessionID = cached.rootSessionID || sessionID;
            cwd = cached.cwd || "";
            if (cached.isChild) agentPayload = { agent_id: cached.agentID, agent_type: "subagent" };
          } else {
            const id = await resolveSessionIdentity(ctx, sessionID);
            rootSessionID = id.rootSessionID || sessionID;
            agentPayload = agentFields(id, sessionID);
          }
          const payload = {
            session_id: rootSessionID,
            cwd: cwd || resolveCwd(ctx, "", sessionID, rootSessionID),
            hook_event_name: "PermissionEvaluate",
            tool_use_id: callID,
            permission_action: String(ev.action || ""),
            permission_resources: Array.isArray(ev.resources) ? ev.resources.map((r) => String(r ?? "")) : [],
            permission_effect: String(ev.effect || ""),
            prompt: promptOf(sessionID),
            ...agentPayload,
          };
          if (cached) {
            payload.tool_name = cached.tool;
            payload.tool_input = cached.input;
            payload.wp_decision = cached.wpDecision;
          }
          const rep = await runWaypointHook("permission", payload, 120000);
          if (rep.decision === "deny") {
            ev.effect = "deny";
            ev.message = rep.reason || "Blocked by Waypoint hook";
          } else if (rep.decision === "allow") {
            ev.effect = "allow";
          } else if (rep.decision === "ask") {
            ev.effect = "ask";
          }
        }));
      } catch (e) { console.error("waypoint: permission hook registration failed: " + e); }
    }

    let disposed = false;
    if (typeof ctx?.event?.subscribe === "function") {
      try {
        const sub = await ctx.event.subscribe({ types: ["session.created", "session.deleted"] });
        if (sub && typeof sub[Symbol.asyncIterator] === "function") {
          (async () => {
            try {
              for await (const ev of sub) {
                if (disposed) break;
                await handleSessionEvent(ctx, ev);
              }
            } catch (_) {}
          })();
        }
      } catch (_) {}
    }

    return async () => {
      disposed = true;
      for (const h of disposers) {
        try { await h.dispose(); } catch (_) {}
      }
    };
  },
};
`, opencodeHookMarker, opencodeHookSchema, strconv.FormatBool(noPrompts), string(exeJSON), strconv.FormatBool(noPrompts))
}

func (opencodeAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	if path == "" {
		return InstallResult{}, errors.New("opencode plugin path is empty")
	}
	path = configTarget(path)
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
		// Drop the plugin directory too when Waypoint created it and it is empty.
		if filepath.Base(path) == "index.js" && filepath.Base(filepath.Dir(path)) == "waypoint" {
			_ = os.Remove(filepath.Dir(path))
		}
		return res, nil
	}
	noPrompts := opts.NoPrompts
	if opts.KeepNoPrompts && ours && bytes.Contains(old, []byte("no_prompts=true")) {
		noPrompts = true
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
	fail := func(err error) (InstallResult, error) {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return res, err
	}
	if _, err := tmp.Write(want); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := os.Rename(tmpPath, path); err != nil { // #nosec G703 -- atomic replace of the plugin Install just wrote
		_ = os.Remove(tmpPath)
		return res, err
	}
	return res, nil
}
