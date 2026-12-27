// Written by wp (wp hook run --harness opencode). Don't edit it: `wp hook opencode` writes it again, `wp hook opencode --uninstall` removes it.
//
// Before every tool call, asks wp whether the calling model may use the tool
// (Waypoint: Settings → Tool access). Throwing refuses the call and shows the
// model why. A check that can't run refuses it too.
import { spawn } from "node:child_process"

const WP = "@WP_EXE@"
const TIMEOUT_MS = 20_000

function ask(call) {
  return new Promise((resolve, reject) => {
    const wp = spawn(WP, ["hook", "run", "--harness", "opencode", "--kind", "pre-tool"], {
      stdio: ["pipe", "pipe", "ignore"],
      timeout: TIMEOUT_MS,
      killSignal: "SIGKILL",
      windowsHide: true,
    })
    let out = ""
    wp.stdout.setEncoding("utf8")
    wp.stdout.on("data", (text) => (out += text))
    wp.stdin.on("error", () => {}) // wp ended early; "close" says how
    wp.on("error", reject)
    wp.on("close", (code, signal) => {
      try {
        const reply = JSON.parse(out)
        if (reply.decision === "allow" || reply.decision === "deny") return resolve(reply)
      } catch {}
      reject(new Error(signal ? "it took too long" : `it gave no answer (exit ${code}); this wp may be too old`))
    })
    wp.stdin.end(JSON.stringify(call))
  })
}

async function check(call) {
  let reply
  try {
    reply = await ask(call)
  } catch (err) {
    throw new Error(
      `Waypoint tool access: this call was refused because the check of which models may use which tools couldn't run: ${err?.message ?? err}. ` +
        `A person can fix it with \`wp hook opencode\`, or turn the check off with \`wp hook opencode --uninstall\`, and then restart OpenCode.`,
    )
  }
  if (reply.decision === "deny") throw new Error(reply.reason || "Waypoint tool access refused this call.")
}

// OpenCode names a server's tool after it: server_tool.
const mcpServer = (tool, names) =>
  typeof tool !== "string"
    ? undefined
    : names
        .map((name) => name.replace(/[^a-zA-Z0-9_-]/g, "_"))
        .filter((name) => tool.startsWith(name + "_"))
        .sort((a, b) => b.length - a.length)[0]

// "default" is OpenCode's word for no effort chosen.
const effort = (variant) => (typeof variant === "string" && variant !== "default" ? variant : undefined)

export default {
  id: "waypoint",

  // OpenCode 2.
  async setup(ctx) {
    await ctx.tool.hook("execute.before", async (call) => {
      const [sessionRaw, servers] = await Promise.all([
        Promise.resolve().then(() => ctx.session.get({ sessionID: call.sessionID })).catch(() => undefined),
        Promise.resolve().then(() => ctx.mcp.list()).catch(() => undefined),
      ])
      const session = sessionRaw?.data ?? sessionRaw
      await check({
        session_id: call.sessionID,
        model: session?.model?.id,
        effort: effort(session?.model?.variant),
        cwd: session?.location?.directory,
        tool: call.tool,
        mcp_server: mcpServer(call.tool, (servers?.data ?? []).map((s) => s.name)),
        call_id: call.id,
        input: call.input,
      })
    })
  },

  // OpenCode 1.
  async server({ client, directory }) {
    const models = new Map()
    return {
      "chat.params": async ({ sessionID, agent, model, message }, { options }) => {
        if (agent === "title") return // names the session, beside the agent's own calls
        const chosen = message?.model?.variant ?? options?.reasoningEffort ?? options?.effort ?? options?.reasoning?.effort
        models.delete(sessionID)
        if (models.size >= 500) models.delete(models.keys().next().value)
        models.set(sessionID, { model: model?.id, effort: effort(chosen) })
      },
      "tool.execute.before": async ({ tool, sessionID, callID }, { args }) => {
        const servers = await client.mcp.status().catch(() => undefined)
        const info = models.get(sessionID)
        if (info) {
          models.delete(sessionID)
          models.set(sessionID, info)
        }
        await check({
          session_id: sessionID,
          ...info,
          cwd: directory,
          tool,
          mcp_server: mcpServer(tool, Object.keys(servers?.data ?? {})),
          call_id: callID,
          input: args,
        })
      },
    }
  },
}
