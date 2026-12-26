// Relation kinds (WP-1036, WP-2124): Add relation offers tension and supersedes, and
// a follow-up's fix or expansion; the relation lists show the subkind and
// read tension the same from both ends; rewrite-inferred and unknown `found`
// badges render cleanly without breaking the issue page. Run after 01-signup-flow
// (user robin, an admin).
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
const browser = await chromium.launch();

async function run(width, scheme) {
  const tag = `${width}/${scheme}`;
  const ctx = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: scheme });
  const page = await ctx.newPage();
  page.setDefaultTimeout(10000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => m.type() === "error" && fail(`${tag} console: ${m.text().slice(0, 300)}`));
  const api = (m, p, d) =>
    page.request.fetch(base + "/api/v1" + p, { method: m, headers: H, data: d }).then(async (r) => {
      const t = await r.text();
      if (r.status() >= 300) throw new Error(`${m} ${p}: ${r.status()} ${t}`);
      try { return JSON.parse(t); } catch { return t; }
    });
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");

  const key = `RK${width === 1440 ? "W" : "N"}${scheme === "dark" ? "D" : "L"}`;
  await api("POST", "/projects", { name: `Kinds ${tag}`, key });
  const first = await api("POST", "/issues", { project: key, title: "Export the board to CSV" });
  const later = await api("POST", "/issues", { project: key, title: "CSV export drops quoted commas" });
  const simple = await api("POST", "/issues", { project: key, title: "One-glance board for executives" });

  const extra = await api("POST", "/issues", { project: key, title: "Quote commas in the header row" });
  await page.goto(`${base}/issue/${later.key}`);
  await page.getByRole("tab", { name: "Details", exact: true }).click();
  await page.getByRole("button", { name: "Add relation" }).click();
  const box = page.getByRole("combobox", { name: "Task to relate" });
  await box.waitFor();
  ok(await box.evaluate((el) => el === document.activeElement), `${tag} + relation opens the add box focused`);
  const kinds = page.getByRole("combobox", { name: "Kind of relation" });
  await kinds.click();
  const offered = await page.getByRole("option").allInnerTexts();
  ok(["In tension with", "Supersedes", "Superseded by", "Follows up on", "Followed up by"].every((l) => offered.some((o) => o.trim() === l)), `${tag} the new kinds are offered: ${offered.join(", ")}`);
  await page.keyboard.press("Escape");
  ok((await page.getByRole("combobox", { name: "Kind of follow-up" }).count()) === 0, `${tag} no subkind for relates`);
  await kinds.click();
  await page.getByRole("option", { name: "Follows up on", exact: true }).click();
  await page.getByRole("combobox", { name: "Kind of follow-up" }).click();
  await page.getByRole("option", { name: "Fix", exact: true }).click();
  await page.screenshot({ path: `${out}/add-follow-up-${width}-${scheme}.png`, fullPage: true });
  ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} no sideways scroll in the form`);
  const postRelation = async (action) => {
    const [res] = await Promise.all([
      page.waitForResponse(
        (r) =>
          r.request().method() === "POST" &&
          new URL(r.url()).pathname === `/api/v1/issues/${later.key}/relations`,
      ),
      action(),
    ]);
    if (!res.ok()) throw new Error(`POST /issues/${later.key}/relations failed: ${res.status()}`);
  };
  const list = page.getByRole("listbox", { name: "Matching tasks" });
  const fillSearch = async (text, expectedQuery, minOptions = 1) => {
    const [res] = await Promise.all([
      page.waitForResponse((r) => {
        if (r.request().method() !== "GET") return false;
        const u = new URL(r.url());
        return u.pathname === "/api/v1/suggest" && u.searchParams.get("q") === expectedQuery;
      }),
      box.fill(text),
    ]);
    if (!res.ok()) throw new Error(`GET /suggest?q=${expectedQuery} failed: ${res.status()}`);
    await page.waitForFunction((min) => {
      const l = document.querySelector('[role="listbox"][aria-label="Matching tasks"]');
      return l && !l.className.includes("opacity") && l.querySelectorAll('[role="option"]').length >= min;
    }, minOptions);
  };
  await fillSearch("Export the board", "Export the board", 1);
  await postRelation(() =>
    list.getByRole("option", { name: new RegExp("Export the board to CSV") }).click(),
  );
  await page.getByRole("link", { name: new RegExp(first.key) }).first().waitFor();
  let rels = (await api("GET", `/issues/${later.key}`)).relations ?? [];
  ok(rels.some((r) => r.kind === "follows" && r.subkind === "fix" && r.issue.key === first.key && r.basis === "person"), `${tag} the form adds a fix: ${JSON.stringify(rels.map((r) => [r.kind, r.subkind, r.basis]))}`);
  ok(await box.isVisible(), `${tag} the add box stays open after adding`);
  await page.getByText("fix", { exact: true }).locator("visible=true").first().waitFor();
  ok(true, `${tag} the row shows the subkind`);

  await box.fill(`fix ${extra.key}`);
  await postRelation(() => page.keyboard.press("Enter"));
  await page.getByRole("link", { name: new RegExp(extra.key) }).first().waitFor();
  rels = (await api("GET", `/issues/${later.key}`)).relations ?? [];
  ok(rels.some((r) => r.kind === "follows" && r.subkind === "fix" && r.issue.key === extra.key && r.basis === "person"), `${tag} typing "fix KEY" adds a fix: ${JSON.stringify(rels.map((r) => [r.kind, r.subkind, r.issue.key]))}`);
  ok(await box.isVisible(), `${tag} the add box stays open after typing one`);
  await page.waitForFunction(() => /^fix\s*$/i.test(document.querySelector('[aria-label="Task to relate"]')?.value ?? "x"));
  ok(true, `${tag} the relation words are kept and the rest cleared`);
  await box.fill(`fixed by ${simple.key}`);
  await postRelation(() => page.keyboard.press("Enter"));
  await page.getByRole("link", { name: new RegExp(simple.key) }).first().waitFor();
  rels = (await api("GET", `/issues/${later.key}`)).relations ?? [];
  ok(rels.some((r) => r.kind === "followed_by" && r.subkind === "fix" && r.issue.key === simple.key), `${tag} "fixed by KEY" adds a followed-by fix`);
  await fillSearch("blocks board", "board", 2);
  const top = (await list.getByRole("option").first().innerText()).match(/[A-Z]+-\d+/)[0];
  await page.keyboard.press("ArrowDown");
  const picked = (await list.getByRole("option", { selected: true }).innerText()).match(/[A-Z]+-\d+/)[0];
  await postRelation(() => page.keyboard.press("Enter"));
  rels = (await api("GET", `/issues/${later.key}`)).relations ?? [];
  ok(
    picked !== top &&
      rels.some((r) => r.kind === "blocks" && r.issue.key === picked) &&
      !rels.some((r) => r.kind === "blocks" && r.issue.key === top),
    `${tag} Enter after an arrow adds the highlighted ${picked}, not the top ${top}`,
  );
  for (const r of rels.filter((r) => r.kind === "blocks")) await api("DELETE", `/issues/${later.key}/relations/${r.id}`);
  await page.keyboard.press("Escape");
  await box.waitFor({ state: "hidden" });
  ok(true, `${tag} Esc closes the add box`);
  await api("DELETE", `/issues/${later.key}/relations/${rels.find((r) => r.kind === "followed_by" && r.issue.key === simple.key).id}`);

  await api("POST", `/issues/${simple.key}/relations`, { kind: "tension", issue: later.key });
  await page.reload();
  await page.getByRole("tab", { name: "Details", exact: true }).click();
  await page.getByText("In tension with", { exact: true }).waitFor();
  await page.screenshot({ path: `${out}/relations-${width}-${scheme}.png`, fullPage: true });
  ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} no sideways scroll in the list`);
  await page.goto(`${base}/issue/${simple.key}`);
  await page.getByText("In tension with", { exact: true }).waitFor();
  ok(await page.getByRole("link", { name: new RegExp(later.key) }).first().isVisible(), `${tag} tension from the other end`);

  // WP-2124: a rewrite-inferred relation (found: "rewrite") and an unknown
  // future `found` value both open without crashing the issue page.
  const prior = await api("POST", "/issues", { project: key, title: "Initial CSV parser" });
  const rewriter = await api("POST", "/issues", { project: key, title: "Stream CSV parser" });
  const futurePeer = await api("POST", "/issues", { project: key, title: "Future inferred relation peer" });
  const prNum = width === 1440 ? 401 : 402;
  const repo = `acme/csv-${key.toLowerCase()}`;
  await api("POST", `/issues/${prior.key}/links`, { url: `https://github.com/${repo}/pull/${prNum}` });
  await api("POST", `/issues/${rewriter.key}/rewritten`, {
    repo,
    head: "deadbeef",
    prs: [{ number: prNum, lines: 80, share: 0.75, at: Date.now() }],
  });
  const rwRels = (await api("GET", `/issues/${rewriter.key}`)).relations ?? [];
  ok(
    rwRels.some((r) => r.issue.key === prior.key && r.found === "rewrite" && /80 lines/.test(r.note ?? "")),
    `${tag} rewritten endpoint recorded found=rewrite relation with note`,
  );
  const db = new DatabaseSync(`${process.env.DIR}/wp.db`);
  try {
    db.prepare(
      `INSERT INTO issue_relations(source_id, target_id, kind, created_at, found, basis)
       VALUES (?, ?, 'relates', ?, 'future_source', 'inferred')`,
    ).run(rewriter.id, futurePeer.id, Date.now());
  } finally {
    db.close();
  }

  await page.goto(`${base}/issue/${rewriter.key}`);
  await page.getByRole("link", { name: new RegExp(prior.key) }).first().waitFor();
  const rwBadge = page.getByText("rewrote its lines", { exact: true }).first();
  await rwBadge.waitFor();
  const rwTitle = await rwBadge.getAttribute("title");
  ok(
    /^A change replaces 80 lines from PR \d+, 75% of the lines it replaces$/.test(rwTitle ?? ""),
    `${tag} rewrite badge shows evidence tooltip (${rwTitle})`,
  );
  await page.getByText("future source", { exact: true }).first().waitFor();
  ok(true, `${tag} unknown found value renders readable fallback badge`);
  await page.screenshot({ path: `${out}/relations-found-${width}-${scheme}.png`, fullPage: true });
  ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} no sideways scroll with found badges`);

  await page.goto(`${base}/issue/${prior.key}`);
  await page.getByRole("link", { name: new RegExp(rewriter.key) }).first().waitFor();
  await page.getByText("rewrote its lines", { exact: true }).first().waitFor();
  ok(true, `${tag} rewrite relation renders from the other task too`);
  await ctx.close();
}

for (const [w, s] of looks([[1440, "light"], [390, "dark"]]))
  try { await run(w, s); } catch (e) { fail(`${w}/${s}: ${e.message.split("\n").slice(0, 3).join(" ")}`); }
await browser.close();
console.log(errors.length ? `${errors.length} problem(s)` : "all good");
process.exit(errors.length ? 1 : 0);
