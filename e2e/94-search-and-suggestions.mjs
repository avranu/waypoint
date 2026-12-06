// Unified search, operators, exact-match ranking, and context-aware dropdown
// suggestions (WP-840): verifies Goals task-linking by code / "A/B test" /
// boolean operators + multi-search selection chips, Relation picker exclusion
// of already-related tasks & demotion of 2-hop / children-of-related + smart
// project scoping, Knowledge Link picker proactive project suggestions, and
// shared client-side matcher at desktop (1440px) and phone (390px) widths.
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import { filterAndRankItems } from "../web/src/lib/searchMatch.ts";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

// 1. Unit assertions on the shared client-side searchMatch engine.
{
  const items = [
    { id: 1, label: "Add A/B testing framework" },
    { id: 2, label: "Run A/B test on onboarding" },
    { id: 3, label: "Support foo OR bar syntax" },
    { id: 4, label: "Support foo only" },
    { id: 5, label: "Support bar only" },
    { id: 6, label: "Release notes - v2" },
    { id: 7, label: "Fix mobile login crash" },
  ];
  const ids = (q) => filterAndRankItems(items, q, (i) => ({ label: i.label })).map((i) => i.id);
  ok(JSON.stringify(ids('"A/B test"')) === "[2]", `client exact quoted "A/B test" -> ${ids('"A/B test"')}`);
  ok(JSON.stringify(ids("A/B test")) === "[2,1]", `client exact-first A/B test -> ${ids("A/B test")}`);
  ok(JSON.stringify(ids("(foo OR login) -mobile")) === "[3,4]", `client boolean parens/OR/neg -> ${ids("(foo OR login) -mobile")}`);
  ok(ids("foo OR bar")[0] === 3, `client literal operator match ranks first -> ${ids("foo OR bar")}`);
  ok(JSON.stringify(ids("Release notes - v2")) === "[6]", `client standalone punctuation -> ${ids("Release notes - v2")}`);
  ok(JSON.stringify(ids("(login OR")) === "[7]", `client forgiving incomplete typing -> ${ids("(login OR")}`);
}

const browser = await chromium.launch();

async function run(width, scheme) {
  const tag = `${width}/${scheme}`;
  const desktop = width >= 1024;
  const ctx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
    hasTouch: !desktop,
  });
  const page = await ctx.newPage();
  page.setDefaultTimeout(12000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => m.type() === "error" && fail(`${tag} console: ${m.text().slice(0, 300)}`));

  const api = (m, p, d) =>
    page.request.fetch(base + "/api/v1" + p, { method: m, headers: H, data: d }).then(async (r) => {
      const t = await r.text();
      if (r.status() >= 300) throw new Error(`${m} ${p}: ${r.status()} ${t}`);
      try {
        return JSON.parse(t);
      } catch {
        return t;
      }
    });

  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");

  const sfx = `${width === 1440 ? "W" : "N"}${scheme === "dark" ? "D" : "L"}`;
  const pA = `SS${sfx}`;
  const pB = `SB${sfx}`;
  await api("POST", "/projects", { name: `Suggest Alpha ${tag}`, key: pA });
  await api("POST", "/projects", { name: `Suggest Beta ${tag}`, key: pB });

  // Seed goal + tasks for Goals LinkWork verification.
  await api("POST", "/design", {
    title: "Onboarding converts new signups smoothly",
    kind: "goal",
    project: pA,
  });
  const abExact = await api("POST", "/issues", {
    project: pA,
    title: "Run A/B test on pricing page",
    description: "Compare pricing layouts with an A/B test.",
  });
  const abStem = await api("POST", "/issues", {
    project: pA,
    title: "Run A/B testing framework upgrade",
    description: "Onboarding converts new signups smoothly.",
  });
  const loginTask = await api("POST", "/issues", {
    project: pA,
    title: "Fix login timeout",
  });
  const mobileSignup = await api("POST", "/issues", {
    project: pA,
    title: "Fix signup mobile timeout",
  });

  // Seed relation graph for AddRelation verification.
  const src = await api("POST", "/issues", {
    project: pA,
    title: "Checkout payment retries",
    description: "Retry failed payment webhooks cleanly.",
  });
  const relEpic = await api("POST", "/issues", {
    project: pA,
    type: "epic",
    title: "Checkout billing reliability",
    description: "Payment webhooks and billing retries.",
  });
  const relChild = await api("POST", "/issues", {
    project: pA,
    parent: relEpic.key,
    title: "Checkout billing retry metrics",
    description: "Track payment webhook retries.",
  });
  const hop2 = await api("POST", "/issues", {
    project: pA,
    title: "Checkout billing retry alerts",
    description: "Alert on payment webhook retries.",
  });
  const novel = await api("POST", "/issues", {
    project: pA,
    title: "Checkout billing retry backoff",
    description: "Backoff for payment webhook retries.",
  });
  await api("POST", `/issues/${src.key}/relations`, { kind: "relates", issue: relEpic.key });
  await api("POST", `/issues/${relEpic.key}/relations`, { kind: "relates", issue: hop2.key });

  const betaNoise = await api("POST", "/issues", {
    project: pB,
    title: "Checkout billing retry cleanup",
    description: "Minor cleanup in Beta.",
  });
  const betaExact = await api("POST", "/issues", {
    project: pB,
    title: "Unique Beta Migration",
  });

  // --- 2. Goals Page: LinkWork search by code, "A/B test", boolean operators, chip persistence ---
  await page.goto(`${base}/p/${pA}/goals`);
  await page.getByText("Onboarding converts new signups smoothly").first().waitFor();
  await page.getByRole("button", { name: /Link tasks/i }).first().click();
  const goalBox = page.getByTestId("goal-work");
  await goalBox.waitFor();
  const findInput = goalBox.getByRole("textbox", { name: "Find a task" });

  // Search quoted "A/B test" -> exact match ranks first above stemmed "A/B testing".
  await findInput.fill('"A/B test"');
  await goalBox.locator("li", { hasText: abExact.title }).waitFor();
  const abRows = await goalBox.locator("ul li").allInnerTexts();
  ok(abRows[0]?.includes(abExact.title), `${tag} goals "A/B test": exact ranks #1 (${abRows.join(" | ").replace(/\n/g, " ")})`);
  const exactIdx = abRows.findIndex((r) => r.includes(abExact.title));
  const stemIdx = abRows.findIndex((r) => r.includes(abStem.title));
  ok(stemIdx === -1 || exactIdx < stemIdx, `${tag} goals "A/B test": exact (${exactIdx}) beats stem (${stemIdx})`);
  await page.screenshot({ path: `${out}/goals-ab-${width}-${scheme}.png` });
  ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} goals: no sideways scroll`);

  // Tick abExact, then search by bare task number for loginTask -> chip persists & both link.
  await goalBox.getByRole("checkbox", { name: new RegExp(abExact.key) }).check();
  const numPart = loginTask.key.split("-")[1];
  await findInput.fill(numPart);
  await goalBox.locator("li", { hasText: loginTask.key }).waitFor();
  const numRows = await goalBox.locator("ul li").allInnerTexts();
  ok(numRows[0]?.includes(loginTask.key), `${tag} goals bare number ${numPart}: ${loginTask.key} ranks #1`);

  // Search boolean operators: (login OR signup) -mobile
  await findInput.fill("(login OR signup) -mobile");
  await goalBox.locator("li", { hasText: loginTask.key }).waitFor();
  await page.waitForFunction(
    (mob) => ![...document.querySelectorAll('[data-testid="goal-work"] ul li')].some((el) => el.textContent.includes(mob)),
    mobileSignup.title,
  );
  const boolRows = await goalBox.locator("ul li").allInnerTexts();
  ok(
    boolRows.some((r) => r.includes(loginTask.key)) && !boolRows.some((r) => r.includes(mobileSignup.key)),
    `${tag} goals boolean (login OR signup) -mobile kept ${loginTask.key} and excluded ${mobileSignup.key} (${boolRows.length} rows)`,
  );

  // Tick loginTask too and verify "Link 2 tasks" chip bar works across queries.
  await goalBox.getByRole("checkbox", { name: new RegExp(loginTask.key) }).check();
  const linkBtn = goalBox.getByRole("button", { name: "Link 2 tasks" });
  await linkBtn.waitFor();
  await linkBtn.click();
  await page.getByText("Linked 2 tasks to the goal").waitFor();
  ok(true, `${tag} goals multi-query batch link succeeded`);

  // --- 3. Issue Relations Picker: excludes already-related, demotes child-of-related & 2-hop, project scoping ---
  await page.goto(`${base}/issue/${src.key}`);
  await page.getByRole("button", { name: "Add relation" }).click();
  const relInput = page.getByRole("combobox", { name: "Task to relate" });
  await relInput.waitFor();
  const relList = page.getByRole("listbox", { name: "Matching tasks" });
  await relList.getByRole("option").first().waitFor();

  // Search "Checkout billing retry": novel beats relChild & hop2, relEpic excluded, betaNoise suppressed.
  await relInput.fill("Checkout billing retry");
  await relList.getByRole("option", { name: new RegExp(novel.title) }).waitFor();
  await page.waitForFunction(
    (otherKey) => ![...document.querySelectorAll('[role="listbox"][aria-label="Matching tasks"] [role="option"]')].some((el) => el.id.endsWith("-" + otherKey)),
    abExact.key,
  );
  const relIds = await relList.getByRole("option").evaluateAll((els) => els.map((e) => e.id));
  const relRows = await relList.getByRole("option").allInnerTexts();
  ok(relIds[0]?.endsWith("-" + novel.key), `${tag} relation picker: novel ${novel.key} ranks #1 (${relIds.join(", ")})`);
  ok(!relIds.some((id) => id.endsWith("-" + relEpic.key)), `${tag} relation picker: excludes already-related ${relEpic.key}`);
  ok(!relIds.some((id) => id.endsWith("-" + betaNoise.key)), `${tag} relation picker: suppresses cross-project noise ${betaNoise.key}`);
  const rChildIdx = relIds.findIndex((id) => id.endsWith("-" + relChild.key));
  const rHop2Idx = relIds.findIndex((id) => id.endsWith("-" + hop2.key));
  ok(rChildIdx > 0, `${tag} relation picker: child-of-related ${relChild.key} demoted below novel (idx ${rChildIdx})`);
  ok(rHop2Idx > 0, `${tag} relation picker: 2-hop ${hop2.key} demoted below novel (idx ${rHop2Idx})`);
  ok(relRows[rChildIdx]?.includes(`Subtask of ${relEpic.key}`), `${tag} relation picker: shows Subtask of ${relEpic.key} hint`);
  ok(relRows[rHop2Idx]?.includes(`Related to ${relEpic.key}`), `${tag} relation picker: shows Related to ${relEpic.key} hint`);
  await page.screenshot({ path: `${out}/relation-picker-${width}-${scheme}.png` });
  ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} relation picker: no sideways scroll`);

  // Explicit cross-project task key surfaces Beta task #1!
  await relInput.fill(betaExact.key);
  await relList.getByRole("option", { name: new RegExp(betaExact.key) }).waitFor();
  const crossRows = await relList.getByRole("option").allInnerTexts();
  ok(crossRows[0]?.includes(betaExact.key), `${tag} relation picker: explicit cross-project key ${betaExact.key} surfaces #1`);

  // --- 4. Knowledge Links Picker: proactive suggestions on open (not blank!) ---
  await page.getByRole("button", { name: "Done adding" }).click();
  const addKnowledgeBtn = page.getByRole("button", { name: "Add knowledge" });
  await addKnowledgeBtn.waitFor({ state: "visible", timeout: 8000 });
  await addKnowledgeBtn.click();
  const addLinkBtn = page.getByRole("button", { name: "Add a link" });
  await addLinkBtn.waitFor({ state: "visible", timeout: 8000 });
  await addLinkBtn.click();
  const linkList = page.getByRole("listbox", { name: "Matches" });
  await linkList.getByRole("option").first().waitFor({ timeout: 8000 });
  const linkCount = await linkList.getByRole("option").count();
  ok(linkCount > 0, `${tag} knowledge link picker: shows ${linkCount} proactive suggestions before typing`);
  await page.keyboard.press("Escape");

  await ctx.close();
}

await run(1440, "dark");
await run(390, "light");
await browser.close();

if (errors.length) {
  console.error(`\n${errors.length} failure(s):\n- ${errors.join("\n- ")}`);
  process.exit(1);
}
console.log("\nALL PASS");
