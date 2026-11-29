// Admin → AI: adversarial audit model chain (Claude Code Sonnet first/fallback,
// custom chain, reset to default). Desktop (1280px light) and mobile (390px dark).
// Run after 01-signup-flow (user robin, an admin).
import { chromium } from "playwright";
import fs from "node:fs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };
const browser = await chromium.launch();

async function login(ctx) {
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");
  return page;
}

for (const [width, scheme] of [
  [1280, "light"],
  [390, "dark"],
]) {
  const tag = `w${width}`;
  const ctx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
  });
  const page = await login(ctx);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => {
    if (m.type() === "error") fail(`${tag} console: ${m.text()}`);
  });
  const api = async (path) =>
    (await page.request.get(base + "/api/v1" + path, { headers: H })).json();

  await page.goto(base + "/admin?tab=ai");
  const section = page.locator("section", {
    hasText: "Adversarial audit models",
  });
  await section.waitFor();

  // Select Claude Sonnet first, save, reload, verify persisted via UI and API.
  await section.getByRole("button", { name: /Claude Sonnet first/i }).click();
  await section.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByText(/Adversarial audits now try claude\/sonnet/i).waitFor();
  await page.reload();
  await section.waitFor();
  ok(
    (await section
      .getByRole("button", { name: /Claude Sonnet first/i })
      .getAttribute("aria-pressed")) === "true",
    `${tag}: Claude Sonnet first persisted after reload`,
  );
  const first = await api("/admin/audit-models");
  ok(
    first.custom &&
      first.claude_sonnet_first &&
      first.effective[0] === "claude/sonnet",
    `${tag}: API reports claude/sonnet first`,
  );

  // Switch to a custom chain and save.
  await section.getByRole("button", { name: /Custom chain/i }).click();
  await section
    .getByLabel(/Model chain/i)
    .fill("claude/sonnet, cursor/grok-4.7-high");
  await section.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByText(/claude\/sonnet -> cursor\/grok-4\.7-high/i).waitFor();
  const custom = await api("/admin/audit-models");
  ok(
    custom.custom &&
      custom.effective.length === 2 &&
      custom.effective[0] === "claude/sonnet" &&
      custom.effective[1] === "cursor/grok-4.7-high",
    `${tag}: API reports custom chain`,
  );

  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - window.innerWidth,
  );
  ok(overflow <= 0, `${tag}: no horizontal scroll (${overflow}px)`);
  await page.screenshot({
    path: `${out}/${tag}-audit-models.png`,
    fullPage: true,
  });

  // Reset back to the built-in default.
  await section.getByRole("button", { name: /Use the default/i }).click();
  await page.getByText(/back to the default/i).waitFor();
  const reset = await api("/admin/audit-models");
  ok(!reset.custom && !reset.allow_claude_sonnet, `${tag}: reset to default`);

  await ctx.close();
}

await browser.close();
if (errors.length) {
  console.log(`${errors.length} failure(s)`);
  process.exit(1);
}
