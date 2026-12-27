// Project settings (WP-2798): PR overlap reconciliation and agent instructions
// toggles are visible in Project Settings → General, persist through PATCH,
// avoid phantom dirty state when toggled off->on, write project.settings audit
// log entries, and work at desktop and 390px widths.
// Needs user robin and project WAYP (01-signup-flow).
import { chromium } from "playwright";
import fs from "node:fs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };
const OVERLAP_NAME = "Check for PR overlap and reconcile conflicts";
const INSTR_NAME = "Deliver agent instructions to sessions";

const browser = await chromium.launch();

try {
  for (const width of [1280, 390]) {
    const tag = `${width}`;
    const ctx = await browser.newContext({ viewport: { width, height: 900 } });
    const page = await ctx.newPage();
    page.setDefaultTimeout(10000);
    page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));

    const projectSettings = async () => {
      const r = await page.request.get(`${base}/api/v1/projects/WAYP`, { headers: H });
      return (await r.json()).settings ?? {};
    };
    const resetSettings = async () => {
      await page.request.patch(`${base}/api/v1/projects/WAYP`, {
        headers: { ...H, "Content-Type": "application/json" },
        data: { settings: { no_pr_overlap_reconcile: false, no_agent_instructions: false } },
      });
    };

    try {
      await page.goto(base + "/login");
      await page.getByLabel("Username or email").fill("robin");
      await page.getByLabel("Password").fill("correct horse battery");
      await page.getByRole("button", { name: "Sign in" }).click();
      await page.waitForURL(base + "/");
      await resetSettings();

      await page.goto(base + "/p/WAYP/settings");
      const overlapToggle = page.getByRole("switch", { name: OVERLAP_NAME });
      const instrToggle = page.getByRole("switch", { name: INSTR_NAME });
      await overlapToggle.waitFor();
      await instrToggle.waitFor();

      ok((await overlapToggle.getAttribute("aria-checked")) === "true", `${tag}: PR overlap on by default`);
      ok((await instrToggle.getAttribute("aria-checked")) === "true", `${tag}: agent instructions on by default`);
      ok((await projectSettings()).no_pr_overlap_reconcile !== true, `${tag}: no_pr_overlap_reconcile not set initially`);

      // Toggling off then back on should NOT leave a phantom dirty save bar.
      await overlapToggle.scrollIntoViewIfNeeded();
      await overlapToggle.click();
      await page.getByRole("button", { name: "Save changes" }).waitFor();
      await overlapToggle.click();
      ok(
        (await page.getByRole("button", { name: "Save changes" }).count()) === 0,
        `${tag}: toggling off->on clears dirty state`,
      );

      // Record the newest audit ID before saving so each viewport iteration
      // proves its own save wrote a fresh audit entry.
      const beforeAuditResp = await page.request.get(`${base}/api/v1/audit?project=WAYP&category=settings`, {
        headers: H,
      });
      const beforeAuditEntries = (await beforeAuditResp.json()).entries ?? [];
      const beforeAuditId = beforeAuditEntries.reduce((m, e) => Math.max(m, e.id ?? 0), 0);

      // Toggle both PR overlap and agent instructions off and save.
      await overlapToggle.click();
      await instrToggle.click();
      await page.getByRole("button", { name: "Save changes" }).click();
      await page.waitForFunction(
        () => ![...document.querySelectorAll("button")].some((b) => b.textContent === "Save changes"),
      );
      const afterOff = await projectSettings();
      ok(afterOff.no_pr_overlap_reconcile === true, `${tag}: PR overlap off is saved`);
      ok(afterOff.no_agent_instructions === true, `${tag}: agent instructions off is saved`);

      await page.reload();
      await overlapToggle.waitFor();
      await instrToggle.waitFor();
      ok((await overlapToggle.getAttribute("aria-checked")) === "false", `${tag}: PR overlap off after reload`);
      ok((await instrToggle.getAttribute("aria-checked")) === "false", `${tag}: agent instructions off after reload`);
      ok(
        await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth),
        `${tag}: no sideways scroll`,
      );

      // Confirm a NEW audit entry recorded both setting transitions.
      const auditResp = await page.request.get(`${base}/api/v1/audit?project=WAYP&category=settings`, { headers: H });
      const auditData = await auditResp.json();
      const foundAudit = (auditData.entries ?? []).some(
        (e) =>
          (e.id ?? 0) > beforeAuditId &&
          e.action === "project.settings" &&
          String(e.detail).includes("pr_overlap_reconcile: on -> off") &&
          String(e.detail).includes("agent_instructions: on -> off"),
      );
      ok(foundAudit, `${tag}: fresh project.settings audit entry recorded for both toggles`);

      await overlapToggle.scrollIntoViewIfNeeded();
      await page.screenshot({ path: `${out}/project-settings-overlap-${tag}.png` });

      // Restore both via UI and verify.
      await overlapToggle.click();
      await instrToggle.click();
      await page.getByRole("button", { name: "Save changes" }).click();
      await page.waitForFunction(
        () => ![...document.querySelectorAll("button")].some((b) => b.textContent === "Save changes"),
      );
      const afterOn = await projectSettings();
      ok(afterOn.no_pr_overlap_reconcile !== true, `${tag}: PR overlap back on is saved`);
      ok(afterOn.no_agent_instructions !== true, `${tag}: agent instructions back on is saved`);
    } finally {
      await resetSettings().catch(() => {});
      await ctx.close();
    }
  }
} finally {
  await browser.close();
}

if (errors.length) {
  console.log(`${errors.length} failed`);
  process.exit(1);
}
console.log("all ok");
