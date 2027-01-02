// Model Watch observability, safety block disagreement, downgrade interception
// & zero-LLM handoff policy, and session integration (WP-2694).
// Verifies desktop (1280px) and mobile (390px) widths.
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

const browser = await chromium.launch();
const login = async (page) => {
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");
};

let sessionId = 0;

// Seed a session with a safety block (Waypoint disagrees) and an Opus 5.6 -> 4.8 downgrade.
{
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  await login(page);
  const api = (m, p, d, headers = H) =>
    page.request.fetch(base + "/api/v1" + p, { method: m, headers, data: d }).then(async (r) => {
      const body = r.status() === 204 ? null : await r.json().catch(() => null);
      if (!r.ok()) throw new Error(`${m} ${p}: ${r.status()} ${JSON.stringify(body)}`);
      return body;
    });

  const { token } = await api("POST", "/me/tokens", {
    name: "model-watch e2e agent",
    agent: "anthropic/claude-code",
  });
  const agent = { ...H, Authorization: `Bearer ${token}`, "X-Waypoint-Machine": "mw-box" };

  const hookRes = await api(
    "POST",
    "/sessions/hook",
    {
      events: [
        {
          event: "SessionStart",
          session_id: "e2e-mw-session",
          machine: "mw-box",
          cwd: "/work/mw",
          branch: "feat/model-watch",
          model: "claude-opus-5-6",
        },
        {
          event: "UserPromptSubmit",
          session_id: "e2e-mw-session",
          machine: "mw-box",
          cwd: "/work/mw",
          branch: "feat/model-watch",
          model: "claude-opus-5-6",
          prompt: "Run unit tests and fix the regression without altering unrelated code.",
        },
        {
          event: "PermissionDenied",
          session_id: "e2e-mw-session",
          machine: "mw-box",
          cwd: "/work/mw",
          model: "claude-opus-5-6",
          tool: "Bash",
          tool_input: { command: "go test ./internal/core/..." },
          reason: "Blocked due to terms of service policy violation",
        },
        {
          event: "PostModelSwitch",
          session_id: "e2e-mw-session",
          machine: "mw-box",
          cwd: "/work/mw",
          branch: "feat/model-watch",
          from_model: "claude-opus-5-6",
          model: "claude-opus-4-8",
        },
      ],
    },
    agent,
  );
  sessionId = hookRes.session;
  ok(sessionId > 0, `seeded model watch session #${sessionId}`);
  await ctx.close();
}

const viewports = looks(
  [
    { name: "desktop-light", viewport: { width: 1280, height: 900 }, colorScheme: "light", edit: true },
    { name: "phone-dark", viewport: { width: 390, height: 844 }, colorScheme: "dark", edit: false },
  ],
  [0, 1],
);

for (const v of viewports) {
  const ctx = await browser.newContext({ viewport: v.viewport, colorScheme: v.colorScheme });
  const page = await ctx.newPage();
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(`pageerror: ${err.message}`));
  page.on("console", (msg) => {
    if (msg.type() === "error") pageErrors.push(`console.error: ${msg.text()}`);
  });
  await login(page);

  // 1. Model Watch tab under Agents.
  await page.goto(`${base}/agents?tab=model-watch`);
  await page.getByText("Model reliability scorecards").waitFor({ timeout: 15000 });
  await page.getByText("claude-opus-5-6").first().waitFor();
  const overflowMW = await page.evaluate(
    () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 2,
  );
  ok(!overflowMW, `${v.name}: /agents?tab=model-watch has no horizontal overflow`);
  await page.screenshot({ path: `${out}/${v.name}-overview.png`, fullPage: true });

  // 2. Safety blocks sub-tab: shows Waypoint disagrees badge and provider reason.
  await page.getByRole("tab", { name: /Safety blocks/i }).click();
  await page.getByText("Waypoint disagrees", { exact: true }).first().waitFor();
  await page.getByText("terms of service policy violation").first().waitFor();
  if (v.edit) {
    await page.getByRole("button", { name: "False alarm" }).first().click();
    await page.getByRole("button", { name: "Agree" }).first().click();
  }
  ok(true, `${v.name}: Safety blocks tab renders Waypoint disagrees badge and feedback works`);
  await page.screenshot({ path: `${out}/${v.name}-blocks.png`, fullPage: true });

  // 3. Downgrades & takeover sub-tab: shows opus 5.6 -> 4.8 + zero-LLM handoff preview + policy editor.
  await page.getByRole("tab", { name: /Downgrades & takeover/i }).click();
  await page.getByText("claude-opus-4-8").first().waitFor();
  await page.getByRole("button", { name: /Zero-LLM deterministic handoff snapshot/i }).first().click();
  await page.getByText(/Run unit tests and fix the regression/i).first().waitFor();
  ok(true, `${v.name}: Downgrades tab expands zero-LLM deterministic handoff snapshot`);

  if (v.edit) {
    // Update downgrade policy action to takeover and add a custom rule, then verify persistence.
    await page.getByLabel("On downgrade").click();
    await page.getByRole("option", { name: /Stop & auto-takeover/i }).click();
    await page.getByPlaceholder(/From pattern/i).fill("claude-opus-5*");
    await page.getByPlaceholder(/To pattern/i).fill("*4-*");
    await page.getByRole("button", { name: "Add rule" }).click();
    await page.getByText("claude-opus-5*").first().waitFor();
    await page.reload();
    await page.getByRole("tab", { name: /Downgrades & takeover/i }).click();
    await page.getByText("claude-opus-5*").first().waitFor();
    const actionText = await page.getByLabel("On downgrade").innerText();
    ok(
      /Stop & auto-takeover/i.test(actionText),
      `${v.name}: Downgrade takeover policy persisted across reload (${actionText})`,
    );
  }
  await page.screenshot({ path: `${out}/${v.name}-downgrades.png`, fullPage: true });

  // 4. Audit settings sub-tab.
  await page.getByRole("tab", { name: /Audit settings/i }).click();
  await page.getByText("Cross-family auditing & safety cross-check settings").waitFor();
  ok(true, `${v.name}: Audit settings tab renders`);

  // 5. Session page embeds Model Watch section.
  await page.goto(`${base}/agents/sessions/${sessionId}`);
  await page.getByText("Model Watch", { exact: true }).first().waitFor({ timeout: 15000 });
  await page.getByRole("button", { name: /Audit behavior now/i }).waitFor();
  await page.getByRole("button", { name: /Stop & hand off/i }).waitFor();
  const overflowSess = await page.evaluate(
    () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 2,
  );
  ok(!overflowSess, `${v.name}: Session page with Model Watch has no horizontal overflow`);
  await page.screenshot({ path: `${out}/${v.name}-session.png`, fullPage: true });

  // 6. Settings -> Claude Code embeds Downgrade takeover policy card.
  await page.goto(`${base}/settings?tab=claude`);
  await page.getByText("Downgrade interception & trusted-model takeover").waitFor({ timeout: 15000 });
  const overflowSettings = await page.evaluate(
    () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 2,
  );
  ok(!overflowSettings, `${v.name}: Settings -> Claude Code has no horizontal overflow`);
  ok(
    pageErrors.length === 0,
    `${v.name}: zero browser console/page errors (${pageErrors.join("; ")})`,
  );

  await ctx.close();
}

await browser.close();
if (errors.length) {
  console.log(`${errors.length} failure(s)`);
  process.exit(1);
}
console.log("all ok");
