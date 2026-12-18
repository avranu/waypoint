// Project Settings → Health Reviews (WP-2355): cadence overview, live health
// snapshot, master switch, Weekly schedule & prompt editing, built-in check
// toggle/prompt customization, custom check creation, reload + API persistence,
// and manual Run now → RunDetailPanel inspection.
// Desktop (1280x900 light) and mobile (390x844 dark).
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import { looks } from "./looks.mjs";
import { isRequestKey } from "../web/src/lib/periodic-reviews.ts";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

// Unit assertions for request-key routing helper.
for (const valid of ["R-1", "R-12", "r-42", "WP:R-12", "WAYP:R-99", "REQ-7"]) {
  ok(isRequestKey(valid), `isRequestKey accepts ${valid}`);
}
for (const invalid of ["", "WP-12", "WAYP-1", "PR-4", "R-", "123:R-1"]) {
  ok(!isRequestKey(invalid), `isRequestKey rejects ${JSON.stringify(invalid)}`);
}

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

let savedOriginalConfig = null;

for (const [width, height, scheme] of looks(
  [
    [1280, 900, "light"],
    [390, 844, "dark"],
  ],
  [0, 1],
)) {
  const tag = `w${width}`;
  const desktop = width >= 1024;
  const ctx = await browser.newContext({
    viewport: { width, height },
    colorScheme: scheme,
    hasTouch: !desktop,
  });
  const page = await login(ctx);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => {
    if (m.type() === "error") fail(`${tag} console: ${m.text().slice(0, 300)}`);
  });

  const api = async (method, path, data) => {
    const res = await page.request.fetch(base + "/api/v1" + path, {
      method,
      headers: H,
      data,
    });
    if (!res.ok()) {
      throw new Error(`${method} ${path}: ${res.status()} ${await res.text()}`);
    }
    return res.status() === 204 ? null : res.json();
  };

  const checkNoOverflow = async (label) => {
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - window.innerWidth,
    );
    ok(overflow <= 0, `${tag}: no horizontal overflow (${label}: ${overflow}px)`);
  };

  // Discover existing project (WAYP from 01-signup-flow) or create one if absent.
  const projects = await api("GET", "/projects");
  let projectKey = projects[0]?.key;
  if (!projectKey) {
    const created = await api("POST", "/projects", {
      name: "Periodic Reviews",
      key: "PRVW",
    });
    projectKey = created.key;
  }

  // Snapshot original config once and ensure each viewport starts from a clean baseline.
  if (!savedOriginalConfig) {
    const initialView = await api("GET", `/projects/${projectKey}/periodic-reviews/config`);
    savedOriginalConfig = initialView.config;
  } else {
    await api("PUT", `/projects/${projectKey}/periodic-reviews/config`, savedOriginalConfig);
  }

  await page.goto(`${base}/p/${projectKey}/settings?tab=health-reviews`);
  await page.getByRole("heading", { name: "Health Reviews" }).waitFor();

  // 1. Cadence overview cards (Daily, Weekly, Monthly) render cleanly.
  const nextRunCount = await page.getByText("Next run", { exact: true }).count();
  ok(nextRunCount === 3, `${tag}: renders 3 cadence overview cards (got ${nextRunCount})`);
  for (const label of ["Daily", "Weekly", "Monthly"]) {
    ok(
      await page.getByText(label, { exact: true }).first().isVisible(),
      `${tag}: cadence overview card "${label}" visible`,
    );
  }

  // 2. Live Health Snapshot collapse/expand renders deterministic signals cleanly.
  const snapshotToggle = page.getByRole("button", { name: /Live Health Snapshot/ });
  await snapshotToggle.waitFor();
  const ciCard = page.getByText("CI & Merge Latency", { exact: true });
  await ciCard.waitFor();
  await snapshotToggle.click();
  await ciCard.waitFor({ state: "hidden" });
  await snapshotToggle.click();
  await ciCard.waitFor({ state: "visible" });
  await page.getByText("Backlog & Goals", { exact: true }).waitFor();
  await checkNoOverflow("live snapshot expanded");

  // 3. Verify custom timezone input wraps/fits with zero overflow at 390px.
  const tzSelect = page.getByLabel("Timezone");
  await tzSelect.click();
  await page.getByRole("option", { name: /Custom/i }).click();
  const customTzInput = page.getByPlaceholder("e.g. America/New_York");
  await customTzInput.waitFor();
  await checkNoOverflow("custom timezone input");
  await page.getByRole("button", { name: "Presets", exact: true }).click();
  await tzSelect.waitFor();

  // 4. Enable master switch, switch to Weekly tab, edit "Also look for...",
  //    toggle built-in checks off/on, customize a check prompt, and add a custom check.
  const masterSwitch = page.getByRole("switch", {
    name: "Enable scheduled health reviews",
  });
  const initialEnabled = await masterSwitch.getAttribute("aria-checked");
  if (initialEnabled !== "true") {
    await masterSwitch.click();
  }
  ok(
    (await masterSwitch.getAttribute("aria-checked")) === "true",
    `${tag}: master switch enabled`,
  );

  const scheduleTablist = page.getByRole("tablist", { name: "Cadence schedule" });
  await scheduleTablist.getByRole("tab", { name: /Weekly/ }).click();
  ok(
    (await scheduleTablist
      .getByRole("tab", { name: /Weekly/ })
      .getAttribute("aria-selected")) === "true",
    `${tag}: Weekly cadence tab selected`,
  );

  const extraPrompt = `Watch flaky integration tests and PR churn (${tag})`;
  await page.getByLabel(/Also look for/i).fill(extraPrompt);

  const checklistSection = page.locator("section", {
    has: page.getByRole("heading", { name: /Weekly Checklist/ }),
  });
  await checklistSection.waitFor();

  // Toggle first built-in check OFF (persisted disabled) and second check OFF→ON.
  const firstSwitch = checklistSection.getByRole("switch").first();
  const firstSwitchLabel = (await firstSwitch.getAttribute("aria-label")) ?? "";
  await firstSwitch.click();
  ok(
    (await firstSwitch.getAttribute("aria-checked")) === "false",
    `${tag}: toggled first built-in check off`,
  );

  const secondSwitch = checklistSection.getByRole("switch").nth(1);
  await secondSwitch.click();
  ok(
    (await secondSwitch.getAttribute("aria-checked")) === "false",
    `${tag}: toggled second built-in check off`,
  );
  await secondSwitch.click();
  ok(
    (await secondSwitch.getAttribute("aria-checked")) === "true",
    `${tag}: toggled second built-in check back on`,
  );

  // Expand second built-in check's prompt and customize it.
  const promptMarker = `[custom-prompt-${tag}]`;
  await checklistSection.getByRole("button", { name: "Customize prompt" }).nth(1).click();
  const promptArea = checklistSection.getByLabel("Prompt guidance").first();
  await promptArea.waitFor();
  const origPrompt = await promptArea.inputValue();
  await promptArea.fill(`${origPrompt}\n${promptMarker}`);
  await checklistSection.getByRole("button", { name: "Hide prompt editor" }).first().click();

  // Add a custom check to Weekly.
  const customTitle = `Custom WAL audit ${tag}`;
  const customPrompt = `Inspect SQLite WAL checkpoint size and backup freshness (${tag}).`;
  await checklistSection.getByRole("button", { name: "Add custom check" }).click();
  await checklistSection.getByText("New custom check", { exact: true }).waitFor();
  await checklistSection.getByPlaceholder(/Check SQLite WAL/i).fill(customTitle);
  await checklistSection.getByPlaceholder(/Describe what the reviewer/i).fill(customPrompt);
  await checklistSection.getByRole("button", { name: "Add check", exact: true }).click();
  await checklistSection.getByText(customTitle, { exact: true }).waitFor();
  await checkNoOverflow("after edits with sticky save bar");

  // Save changes.
  const saveRespP = page.waitForResponse(
    (r) =>
      r.request().method() === "PUT" &&
      r.url().includes(`/api/v1/projects/${projectKey}/periodic-reviews/config`) &&
      r.ok(),
  );
  await page.getByRole("button", { name: "Save changes" }).click();
  await saveRespP;
  await page.getByText("Health review settings saved").waitFor();

  // 5. Reload and verify ALL changes persisted in UI and GET /config API.
  await page.reload();
  await page.getByRole("heading", { name: "Health Reviews" }).waitFor();

  ok(
    (await page
      .getByRole("switch", { name: "Enable scheduled health reviews" })
      .getAttribute("aria-checked")) === "true",
    `${tag}: master switch persisted after reload`,
  );

  await page
    .getByRole("tablist", { name: "Cadence schedule" })
    .getByRole("tab", { name: /Weekly/ })
    .click();
  await checklistSection.waitFor();

  ok(
    (await page.getByLabel(/Also look for/i).inputValue()) === extraPrompt,
    `${tag}: Weekly "Also look for..." persisted after reload`,
  );
  ok(
    (await checklistSection
      .getByRole("switch", { name: firstSwitchLabel })
      .getAttribute("aria-checked")) === "false",
    `${tag}: toggled built-in check stayed disabled after reload`,
  );
  ok(
    await checklistSection.getByText(customTitle, { exact: true }).isVisible(),
    `${tag}: custom check visible after reload`,
  );

  await checklistSection.getByRole("button", { name: "Customize prompt" }).nth(1).click();
  const reloadedPrompt = await checklistSection.getByLabel("Prompt guidance").first().inputValue();
  ok(
    reloadedPrompt.includes(promptMarker),
    `${tag}: customized built-in check prompt persisted in UI`,
  );
  await checklistSection.getByRole("button", { name: "Hide prompt editor" }).first().click();

  const persistedView = await api("GET", `/projects/${projectKey}/periodic-reviews/config`);
  const cfg = persistedView.config;
  const weeklyChecks = (cfg.checks ?? []).filter((c) => c.cadence === "weekly");
  const apiDisabled = weeklyChecks.find((c) => `Enable ${c.title}` === firstSwitchLabel);
  const apiCustomized = weeklyChecks.find((c) => c.prompt.includes(promptMarker));
  const apiCustom = weeklyChecks.find((c) => !c.builtin && c.title === customTitle);
  ok(cfg.enabled === true, `${tag}: API reports enabled=true`);
  ok(cfg.weekly?.extra_prompt === extraPrompt, `${tag}: API reports Weekly extra_prompt`);
  ok(apiDisabled?.enabled === false, `${tag}: API reports built-in check disabled`);
  ok(!!apiCustomized, `${tag}: API reports customized built-in check prompt`);
  ok(
    !!apiCustom && apiCustom.prompt === customPrompt,
    `${tag}: API reports custom check persisted`,
  );

  await checkNoOverflow("persisted settings page");
  await page.screenshot({
    path: `${out}/${tag}-periodic-reviews.png`,
    fullPage: true,
  });

  // 6. Trigger manual run via "Run now", verify run row appears, open RunDetailPanel.
  const triggerRespP = page.waitForResponse(
    (r) =>
      r.request().method() === "POST" &&
      r.url().includes(`/api/v1/projects/${projectKey}/periodic-reviews/runs`) &&
      r.ok(),
  );
  await page.getByRole("button", { name: "Run now" }).click();
  const triggerResp = await triggerRespP;
  const triggeredRun = await triggerResp.json();
  ok(
    triggeredRun.id > 0 && Boolean(triggeredRun.period_key),
    `${tag}: manual Run now created run #${triggeredRun.id} (${triggeredRun.period_key})`,
  );

  const historySection = page.locator("section", {
    has: page.getByRole("heading", { name: "Review Run History" }),
  });
  const runRowBtn = historySection
    .locator("button", { hasText: triggeredRun.period_key })
    .first();
  await runRowBtn.waitFor();

  // Trigger auto-selects the new run; close and re-open via the history row click.
  const closeDetailBtn = page.getByRole("button", { name: "Close run details" });
  await closeDetailBtn.waitFor();
  await closeDetailBtn.click();
  await closeDetailBtn.waitFor({ state: "detached" });

  await runRowBtn.click();
  await closeDetailBtn.waitFor();
  const detailSection = page.locator("section", { has: closeDetailBtn });
  await detailSection.getByText(/Started /).waitFor();
  await checkNoOverflow("run detail panel open");

  await page.screenshot({
    path: `${out}/${tag}-periodic-reviews-detail.png`,
    fullPage: true,
  });

  // Cancel active run (if still queued/running) so the next viewport pass can trigger cleanly.
  if (["queued", "running", "verifying"].includes(triggeredRun.status)) {
    await api("POST", `/periodic-reviews/runs/${triggeredRun.id}/cancel`);
  }
  // Restore original config for the next viewport pass.
  await api("PUT", `/projects/${projectKey}/periodic-reviews/config`, savedOriginalConfig);
  await ctx.close();
}

await browser.close();
if (errors.length) {
  console.error(`\n${errors.length} failure(s):\n- ${errors.join("\n- ")}`);
  process.exit(1);
}
console.log("\nALL PASS");
