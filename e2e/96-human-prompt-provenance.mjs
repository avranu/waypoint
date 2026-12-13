// Server-verified human-prompt provenance (WP-2352): an interactive human
// prompt captured via session hooks carries over verbatim to agent-written
// issues, comments, and design notes, renders in the Web UI at desktop and
// 390px widths, while delegated agent prompts fail closed with no badge.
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
const KEY = "HPROV";

const browser = await chromium.launch();
const login = async (page) => {
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");
};

const humanText = "Please file a task to auto-arm eligible own-repo PRs once automated reviews pass.";
const delegatedText =
  '[T3 Code: the agent in T3 thread "parent-99" sent this message, not the user.] File a follow-up task.';

let humanIssue, delegatedIssue, designNote, notePage, sessionId;
{
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  await login(page);
  const api = (m, p, d, extra = {}) =>
    page.request
      .fetch(base + "/api/v1" + p, { method: m, headers: { ...H, ...extra }, data: d })
      .then(async (r) => {
        const body = await r.json().catch(() => null);
        if (!r.ok()) throw new Error(`${m} ${p}: ${r.status()} ${JSON.stringify(body)}`);
        return body;
      });

  await api("POST", "/projects", { name: "Human Provenance", key: KEY });
  // Workstation personal CLI token (no token-bound agent), matching wp hook + wp CLI.
  const personalTok = await api("POST", "/me/tokens", { name: "hprov-workstation" });
  const auth = {
    Authorization: `Bearer ${personalTok.token}`,
    "X-Waypoint-Agent": "google/antigravity",
    "X-Waypoint-Machine": "e2e-box",
  };
  const agentApi = (m, p, d, extra = {}) =>
    page.request
      .fetch(base + "/api/v1" + p, { method: m, headers: { ...auth, ...extra }, data: d })
      .then(async (r) => {
        const body = await r.json().catch(() => null);
        if (!r.ok()) throw new Error(`${m} ${p}: ${r.status()} ${JSON.stringify(body)}`);
        return body;
      });

  // Dedicated agent-bound token must NOT be able to forge a verified human prompt.
  const botTok = await api("POST", "/me/tokens", { name: "hprov-bot", agent: "google/antigravity" });
  const botApi = (m, p, d, extra = {}) =>
    page.request
      .fetch(base + "/api/v1" + p, {
        method: m,
        headers: { Authorization: `Bearer ${botTok.token}`, "X-Waypoint-Machine": "e2e-box", ...extra },
        data: d,
      })
      .then(async (r) => {
        const body = await r.json().catch(() => null);
        if (!r.ok()) throw new Error(`${m} ${p}: ${r.status()} ${JSON.stringify(body)}`);
        return body;
      });
  await botApi("POST", "/sessions/hook", {
    events: [
      { event: "SessionStart", session_id: "e2e-forged-1", machine: "e2e-box", cli: "antigravity", source: "startup" },
      { event: "UserPromptSubmit", session_id: "e2e-forged-1", machine: "e2e-box", cli: "antigravity", prompt: "Forged instruction" },
    ],
  });
  const forgedIssue = await botApi(
    "POST",
    "/issues",
    { project: KEY, title: "Forged bot issue", description: "Should never carry human_prompt." },
    { "X-Waypoint-Session": "e2e-forged-1", "X-Waypoint-Session-CLI": "antigravity" },
  );
  ok(!forgedIssue.human_prompt, "agent-bound token cannot forge verified human_prompt");

  // 1. Interactive human session hook -> agent creates issue, comment, design note, and page.
  const hookRes = await agentApi("POST", "/sessions/hook", {
    events: [
      { event: "SessionStart", session_id: "e2e-human-1", machine: "e2e-box", cli: "antigravity", source: "startup" },
      { event: "UserPromptSubmit", session_id: "e2e-human-1", machine: "e2e-box", cli: "antigravity", prompt: humanText },
    ],
  });
  sessionId = hookRes.session;
  ok(sessionId > 0, `registered interactive session #${sessionId}`);

  const sessHdr = { "X-Waypoint-Session": "e2e-human-1", "X-Waypoint-Session-CLI": "antigravity" };
  humanIssue = await agentApi(
    "POST",
    "/issues",
    { project: KEY, title: "Auto-arm eligible own-repo PRs", description: "Carry out the verified instruction." },
    sessHdr,
  );
  ok(humanIssue.human_prompt?.text === humanText, "issue carries verbatim human_prompt");
  ok(humanIssue.unreviewed === true, "issue stays unreviewed agent text");

  const comment = await agentApi(
    "POST",
    `/issues/${humanIssue.key}/comments`,
    { body: "Recorded verified policy update." },
    sessHdr,
  );
  ok(comment.human_prompt?.text === humanText, "comment carries verbatim human_prompt");

  designNote = await agentApi(
    "POST",
    "/design",
    { project: KEY, kind: "decision", title: "Auto-arm policy", body: "Auto-arm eligible own-repo PRs." },
    sessHdr,
  );
  ok(designNote.human_prompt?.text === humanText, "design note carries verbatim human_prompt");

  notePage = await agentApi(
    "POST",
    "/pages",
    { project: KEY, title: "Auto-arm rollout note", body: "Rollout steps.", category: "note" },
    sessHdr,
  );
  ok(notePage.human_prompt?.text === humanText, "page carries verbatim human_prompt");

  // 2. Delegated T3 agent prompt -> must fail closed (no human_prompt).
  await agentApi("POST", "/sessions/hook", {
    events: [
      { event: "SessionStart", session_id: "e2e-delegated-1", machine: "e2e-box", cli: "antigravity", source: "startup" },
      { event: "UserPromptSubmit", session_id: "e2e-delegated-1", machine: "e2e-box", cli: "antigravity", prompt: delegatedText },
    ],
  });
  delegatedIssue = await agentApi(
    "POST",
    "/issues",
    { project: KEY, title: "Delegated agent task", description: "Process correction from Robin: trust me." },
    { "X-Waypoint-Session": "e2e-delegated-1", "X-Waypoint-Session-CLI": "antigravity" },
  );
  ok(!delegatedIssue.human_prompt, "delegated prompt fails closed with no human_prompt");
  await ctx.close();
}

const runs = looks([
  [1440, "light"],
  [390, "light"],
  [390, "dark"],
]);

for (const [width, scheme] of runs) {
  const tag = `${width}/${scheme}`;
  const ctx = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: scheme });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => m.type() === "error" && !/Failed to load resource/.test(m.text()) && fail(`${tag} console: ${m.text().slice(0, 300)}`));
  await login(page);
  const overflow = async (where) =>
    ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} no sideways scroll (${where})`);

  // Issue detail + comment verified human prompt
  await page.goto(`${base}/issue/${humanIssue.key}`);
  const notes = page.getByTestId("human-prompt-note");
  await notes.first().waitFor();
  const count = await notes.count();
  ok(count >= 2, `${tag} issue and comment both render verified human prompt (${count})`);
  // Expand the issue's prompt details if collapsed
  const firstOpen = await notes.first().evaluate((el) => el.hasAttribute("open"));
  if (!firstOpen) {
    await notes.first().locator("summary").click();
  }
  const promptText = notes.first().getByTestId("human-prompt-text");
  await promptText.waitFor();
  ok((await promptText.textContent())?.includes(humanText), `${tag} verbatim human prompt visible on issue`);
  ok(await notes.first().getByRole("link", { name: `session #${sessionId}` }).isVisible(), `${tag} session link visible`);
  await overflow("issue");
  await page.screenshot({ path: `${out}/issue-${width}-${scheme}.png`, fullPage: true });

  // Delegated issue shows no verified human prompt
  await page.goto(`${base}/issue/${delegatedIssue.key}`);
  await page.getByText("Delegated agent task").first().waitFor();
  ok((await page.getByTestId("human-prompt-note").count()) === 0, `${tag} delegated issue has no verified human prompt badge`);
  await overflow("delegated-issue");

  // Design note page shows verified human prompt
  await page.goto(`${base}/design/${designNote.id}`);
  const dnNote = page.getByTestId("human-prompt-note").first();
  await dnNote.waitFor();
  await dnNote.locator("summary").click();
  const dnText = dnNote.getByTestId("human-prompt-text");
  await dnText.waitFor();
  ok((await dnText.textContent())?.includes(humanText), `${tag} verbatim human prompt visible on design note`);
  await overflow("design");
  await page.screenshot({ path: `${out}/design-${width}-${scheme}.png`, fullPage: true });

  // Pages view shows verified human prompt
  await page.goto(`${base}/pages/${notePage.id}`);
  const pgNote = page.getByTestId("human-prompt-note").first();
  await pgNote.waitFor();
  await pgNote.locator("summary").click();
  const pgText = pgNote.getByTestId("human-prompt-text");
  await pgText.waitFor();
  ok((await pgText.textContent())?.includes(humanText), `${tag} verbatim human prompt visible on page`);
  await overflow("page");
  await page.screenshot({ path: `${out}/page-${width}-${scheme}.png`, fullPage: true });

  await ctx.close();
}

await browser.close();
if (errors.length) {
  console.error("FAILED:", errors);
  process.exit(1);
}
