// Admin → AI: runtime complex-job escalation (default off, enable to
// antigravity/gemini-4-neon-high, persist across reload, reset to default).
// Desktop (1280px light) and mobile (390px dark).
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
    hasText: "Complex job escalation",
  });
  await section.waitFor();

  const initial = await api("/admin/job-escalation");
  ok(
    !initial.enabled && !initial.active && initial.source === "default",
    `${tag}: defaults to off`,
  );

  // Enable escalation to Antigravity Neon via quick fill and save.
  await section.getByRole("button", { name: /Escalate complex Claude jobs/i }).click();
  await section.getByRole("button", { name: "Antigravity Neon", exact: true }).click();
  await section.getByRole("button", { name: "Save", exact: true }).click();
  await page
    .getByText(/Complex Claude jobs now escalate to antigravity\/gemini-4-neon-high/i)
    .waitFor();

  await page.reload();
  await section.waitFor();
  ok(
    (await section
      .getByRole("button", { name: /Escalate complex Claude jobs/i })
      .getAttribute("aria-pressed")) === "true",
    `${tag}: enabled state persisted after reload`,
  );
  const enabled = await api("/admin/job-escalation");
  ok(
    enabled.enabled &&
      enabled.active &&
      enabled.cli === "antigravity" &&
      enabled.model === "gemini-4-neon-high" &&
      enabled.effort === "high",
    `${tag}: API reports active antigravity/gemini-4-neon-high`,
  );

  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - window.innerWidth,
  );
  ok(overflow <= 0, `${tag}: no horizontal scroll (${overflow}px)`);
  await page.screenshot({
    path: `${out}/${tag}-job-escalation.png`,
    fullPage: true,
  });

  // Disable while keeping the saved target, then clear the Target input and
  // verify it stays mounted under the cursor (c11548).
  await section.getByRole("button", { name: /Off \(default\)/i }).click();
  const targetInput = section.getByLabel(/Target \(cli\/model\)/i);
  await targetInput.fill("");
  ok(
    await targetInput.isVisible(),
    `${tag}: clearing saved target while disabled keeps input mounted`,
  );

  // Reset back to default off.
  await section.getByRole("button", { name: /Reset to default/i }).click();
  await page.getByText(/Complex job escalation turned off/i).waitFor();
  const reset = await api("/admin/job-escalation");
  ok(
    !reset.enabled && !reset.active && reset.source === "default",
    `${tag}: reset back to default off`,
  );

  await ctx.close();
}

await browser.close();
if (errors.length) {
  console.log(`${errors.length} failure(s)`);
  process.exit(1);
}
