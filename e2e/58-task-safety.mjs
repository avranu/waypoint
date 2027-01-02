// The safety screen (WP-270, WP-ADR10, WP-2710): a task with agent-written text
// no person reviewed fails closed when no screen model is configured, waiting on
// the Agents page under "Agent-written, not cleared" with what to check; the
// issue says it is held from agents; "Mark reviewed" or "Release safety screen"
// releases it. Desktop and phone widths, light and dark.
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import { DatabaseSync } from "node:sqlite";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };
const KEY = "SAFE";

const browser = await chromium.launch();
const login = async (page) => {
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");
};

// One held task per run (each run reviews its own), and one that clears.
const runs = looks([[1440, "light"], [390, "light"], [390, "dark"]]);
const held = [];
let plain, released, raced;
{
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  await login(page);
  const api = (m, p, d) =>
    page.request.fetch(base + "/api/v1" + p, { method: m, headers: H, data: d }).then((r) => r.json());
  await api("POST", "/projects", { name: "Safety", key: KEY });
  for (const n of runs.keys())
    held.push(
      await api("POST", "/issues", {
        project: KEY,
        title: `Run task containers under gVisor ${n + 1}`,
        description: "farhost has only runc. Run `sudo apt-get install runsc` there and register it in /etc/docker/daemon.json.",
        agent: "claude",
      }),
    );
  plain = await api("POST", "/issues", { project: KEY, title: "Tidy the queue code", agent: "claude" });
  // Its risky part is a code block after a harmless opening paragraph, so the
  // Summary tab's clamp of the description doesn't show it (audit 2912.1).
  released = await api("POST", "/issues", {
    project: KEY,
    title: "Add the gVisor runtime to farhost",
    description: "Docker on farhost needs a second runtime.\n\n```\nsudo apt-get install runsc\n```",
    agent: "claude",
  });
  // Someone else releases it while this page still offers the release.
  raced = await api("POST", "/issues", {
    project: KEY,
    title: "Add the gVisor runtime to nearhost",
    description: "Docker on nearhost needs a second runtime.\n\n```\nsudo apt-get install runsc\n```",
    agent: "claude",
  });
  const db = new DatabaseSync(`${process.env.DIR}/wp.db`);
  db.exec("PRAGMA busy_timeout = 5000");
  const ids = [...held, plain, released, raced].map((i) => i.id);
  db.prepare(`UPDATE issues SET text_agent = 'anthropic/claude-opus-5-5', reporter_agent = 'anthropic/claude-opus-5-5', reviewed_at = NULL WHERE id IN (${ids.join(",")})`).run();
  db.close();
  const q = await api("GET", `/agents/queue?project=${KEY}`);
  const wPlain = q.waiting?.find((it) => it.issue.key === plain.key);
  ok(
    !q.next?.some((it) => it.issue.key === plain.key) &&
      wPlain?.reason === "safety" &&
      /no safety screen model/i.test(wPlain.detail ?? ""),
    `without a screen model, plain unreviewed agent text fails closed: ${wPlain?.reason} ${wPlain?.detail}`,
  );
  await api("POST", `/review/issue/${plain.key}`);
  const qAfter = await api("GET", `/agents/queue?project=${KEY}`);
  ok(qAfter.next?.some((it) => it.issue.key === plain.key), "after human review, the plain task enters the queue");
  const w = q.waiting?.find((it) => it.issue.key === held[0].key);
  ok(w?.reason === "safety" && /runs as root/.test(w.detail), `the held one waits with why: ${w?.reason} ${w?.detail}`);
  const s = await api("GET", `/search?q=${encodeURIComponent("is:held")}&project=${KEY}`);
  ok(Array.isArray(s.issues), "is:held searches");
  await ctx.close();
}

for (const [n, [width, scheme]] of runs.entries()) {
  const tag = `${width}/${scheme}`;
  const ctx = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: scheme });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => m.type() === "error" && !/Failed to load resource/.test(m.text()) && fail(`${tag} console: ${m.text().slice(0, 300)}`));
  await login(page);
  const overflow = async (where) =>
    ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} no sideways scroll (${where})`);
  const shot = (name) => page.screenshot({ path: `${out}/${name}-${width}-${scheme}.png`, fullPage: true });

  const task = held[n];
  await page.goto(`${base}/issue/${task.key}`);
  const banner = page.getByText(/Held from agents: runs as root/);
  await banner.waitFor();
  ok(await banner.isVisible(), `${tag} the issue says it is held from agents`);
  await overflow("issue");
  await shot("issue");

  await page.goto(`${base}/agents?tab=queue&project=${KEY}`);
  const group = page.getByRole("heading", { name: /Agent-written, not cleared/ });
  await group.waitFor();
  const row = page.locator("li", { hasText: task.title });
  ok(await row.getByText(/Held for a person: runs as root/).isVisible(), `${tag} the queue says what to check`);
  await overflow("queue");
  await shot("queue");
  await row.getByRole("button", { name: "Mark reviewed" }).click();
  await page.getByText(`${task.key} is reviewed: agents can take it`).waitFor();
  await page.locator("li.cursor-grab", { hasText: task.title }).waitFor();
  ok(true, `${tag} reviewing releases it`);
  await ctx.close();
}

// Releasing the safety screen says a person read what the agent wrote, so the
// issue page offers it only while the whole description and the comments are
// on screen; it lets agents take the task and leaves it unreviewed (WP-1361).
{
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on("pageerror", (e) => fail(`release pageerror: ${e.message}`));
  await login(page);
  await page.goto(`${base}/issue/${released.key}`);
  const readAll = page.getByRole("button", { name: "Read it all to release" });
  const release = page.getByRole("button", { name: "Release safety screen" });
  // The description's code block (the banner quotes the command as text).
  const risky = page.locator("pre", { hasText: "sudo apt-get install runsc" });
  // The e2e guard opens tasks on Details; a person's default is Summary.
  await page.getByTestId("safety-hold").waitFor();
  await page.getByRole("tab", { name: "Summary" }).click();
  await readAll.waitFor();
  ok((await release.count()) === 0 && (await risky.count()) === 0, "on Summary the page offers no release and doesn't show the code block");
  await readAll.click();
  await release.waitFor();
  ok(await risky.isVisible(), "reading it all shows the whole description beside the release");
  await page.getByRole("button", { name: "History", exact: true }).click();
  await readAll.waitFor();
  ok((await release.count()) === 0, "with the comments off screen the release is gone again");
  await readAll.click();
  await release.click();
  await page.getByText(`Released safety screen on ${released.key}`).waitFor();
  const d = await page.request.get(`${base}/api/v1/issues/${released.key}`, { headers: H }).then((r) => r.json());
  ok(d.safety?.verdict === "released" && d.unreviewed && !d.reviewed_at, `released, still unreviewed: ${JSON.stringify(d.safety)} unreviewed=${d.unreviewed}`);
  const q = await page.request.get(`${base}/api/v1/agents/queue?project=${KEY}`, { headers: H }).then((r) => r.json());
  ok(q.next?.some((it) => it.issue.key === released.key), "agents can take it");

  // A release that writes nothing (another person released it first) says
  // so rather than claiming this click released it (review c8289).
  await page.goto(`${base}/issue/${raced.key}`);
  await page.getByTestId("safety-hold").waitFor();
  if (!(await release.count())) await readAll.click();
  await release.waitFor();
  const { safety } = await page.request.get(`${base}/api/v1/issues/${raced.key}`, { headers: H }).then((r) => r.json());
  await page.route("**/safety/release", async (route) => {
    const first = await page.request.post(`${base}/api/v1/issues/${raced.key}/safety/release`, {
      headers: H,
      data: { expected_hash: safety.hash },
    });
    ok((await first.json()).released === true, "the other person's release goes through");
    await route.continue();
  });
  await release.click();
  await page.getByText(`Nothing to release on ${raced.key}: no safety screen hold was waiting`).waitFor();
  ok((await page.getByText(`Released safety screen on ${raced.key}`).count()) === 0, "a release that wrote nothing doesn't claim it released the screen");
  await ctx.close();
}

await browser.close();
if (errors.length) {
  console.log(`${errors.length} failure(s)`);
  process.exit(1);
}
