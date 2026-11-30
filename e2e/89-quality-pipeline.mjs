// Checks: WP-2077 3-tier sparse quality pipeline defaults (User Settings opt-in,
// Project Settings per-repo opt-out & check overrides, C7 unsaved-switch guard,
// Efficacy & Check Runs tabs, and Automations parallel block creation & save).
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import path from "node:path";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

const browser = await chromium.launch();
try {
  for (const vp of looks(
    [
      { width: 1440, height: 900 },
      { width: 390, height: 844 },
    ],
    [0, 1],
  )) {
    const tag = `${vp.width}px`;
    const ctx = await browser.newContext({ viewport: vp });
    const page = await ctx.newPage();
    page.on("pageerror", (e) => fail(`pageerror (${tag}): ` + e.message));
    page.on(
      "console",
      (m) =>
        m.type() === "error" &&
        fail(`console (${tag}): ` + m.text().slice(0, 300)),
    );

    await page.goto(base + "/login");
    await page.getByLabel("Username or email").fill("robin");
    await page.getByLabel("Password").fill("correct horse battery");
    await page.getByRole("button", { name: "Sign in" }).click();
    await page.waitForURL(base + "/");

    const send = async (method, p, d) => {
      const resp = await page.request.fetch(base + "/api/v1" + p, {
        method,
        headers: H,
        data: d,
      });
      const txt = await resp.text();
      if (!resp.ok()) {
        throw new Error(`${method} ${p} -> ${resp.status()}: ${txt}`);
      }
      return txt ? JSON.parse(txt) : null;
    };

    const key = "QP" + vp.width;
    const projects = await send("GET", "/projects");
    if (!projects.some((p) => p.key === key)) {
      await send("POST", "/projects", { name: "Quality Pipeline " + vp.width, key });
    }

    // 1. User Settings -> Quality Pipeline opt-in default
    await page.goto(`${base}/settings?tab=quality`);
    await page.getByRole("heading", { name: "Quality Pipeline Defaults" }).waitFor();
    const toggle = page.getByRole("switch", {
      name: "Enable expanded quality checks by default",
    });
    await toggle.waitFor();
    const isChecked = (await toggle.getAttribute("aria-checked")) === "true";
    if (!isChecked) {
      await toggle.click();
      await page.getByText("Opted in", { exact: true }).waitFor();
    }
    const overflowUser = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowUser, `no horizontal overflow on User Quality Defaults (${tag})`);
    await page.screenshot({
      path: path.join(out, `user-quality-defaults-${tag}.png`),
      fullPage: true,
    });

    // 2. Project Settings -> Quality Pipeline inherits User opt-in, then opts out project scope
    await page.goto(`${base}/p/${key}/settings?tab=pipeline`);
    await page.getByRole("heading", { name: "Quality Pipeline", exact: true }).waitFor();
    await page.getByText("Effective: On").waitFor();

    const overflowPipe = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowPipe, `no horizontal overflow on Quality Pipeline (${tag})`);
    await page.screenshot({
      path: path.join(out, `project-quality-pipeline-${tag}.png`),
      fullPage: true,
    });

    // Override expanded checks to Opt out (Off) and save
    await page.getByLabel("Expanded quality checks override").click();
    await page.getByRole("option", { name: "Opt out (Off)" }).click();
    await page.getByRole("button", { name: "Save override" }).click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    await page.getByText("Effective: Off").waitFor();
    ok(true, `saved sparse opt-out override and verified effective state (${tag})`);

    // Reload and confirm persistence
    await page.reload();
    await page.getByText("Effective: Off").waitFor();
    ok(true, `persisted sparse opt-out override across reload (${tag})`);

    // An edit made while a save is in flight stays in the form, unsaved.
    let release;
    const held = new Promise((r) => (release = r));
    const pipelinePut = (u) => u.pathname.endsWith(`/projects/${key}/pipeline`);
    await page.route(pipelinePut, async (route) => {
      if (route.request().method() === "PUT") await held;
      await route.continue();
    });
    const expanded = page.getByLabel("Expanded quality checks override");
    await expanded.click();
    await page.getByRole("option", { name: "Opt in (On)" }).click();
    const sent = page.waitForRequest(
      (r) => r.method() === "PUT" && r.url().includes("/pipeline"),
    );
    await page.getByRole("button", { name: "Save override" }).click();
    await sent;
    await expanded.click();
    await page.getByRole("option", { name: /^Inherit/ }).click();
    release();
    await page.getByText("Effective: On").waitFor();
    ok(
      (await expanded.innerText()).includes("Inherit") &&
        (await page.getByRole("button", { name: "Save override" }).isEnabled()),
      `kept an edit made while saving, still unsaved (${tag})`,
    );
    await page.unroute(pipelinePut);
    await expanded.click();
    await page.getByRole("option", { name: "Opt out (Off)" }).click();
    await page.getByRole("button", { name: "Save override" }).click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    await page.getByText("Effective: Off").waitFor();

    // Likewise for an edit made while a reset is in flight: the edit stays,
    // and nothing else the reset cleared comes back with it.
    const quality = page.getByLabel(
      `Code Quality & Bugs enabled override${vp.width < 640 ? " (mobile)" : ""}`,
      { exact: true },
    );
    await quality.click();
    await page.getByRole("option", { name: "Off", exact: true }).click();
    await page.getByRole("button", { name: "Save override" }).click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    // The DELETE is held so an edit lands while it is in flight, then the
    // refetch that follows it is held so the page has only the DELETE's reply.
    let releaseReset, releaseRefetch;
    const heldReset = new Promise((r) => (releaseReset = r));
    const heldRefetch = new Promise((r) => (releaseRefetch = r));
    let resetReplied = false;
    await page.route(pipelinePut, async (route) => {
      const method = route.request().method();
      if (method === "DELETE") {
        await heldReset;
        resetReplied = true;
      } else if (method === "GET" && resetReplied) {
        await heldRefetch;
      }
      await route.continue();
    });
    await page.getByRole("button", { name: "Reset project override" }).click();
    const deleted = page.waitForRequest(
      (r) => r.method() === "DELETE" && r.url().includes("/pipeline"),
    );
    await page.getByRole("button", { name: "Reset override" }).click();
    await deleted;
    await expanded.click();
    await page.getByRole("option", { name: "Opt in (On)" }).click();
    ok(
      !(await page.getByRole("button", { name: "Save override" }).isEnabled()),
      `save is blocked while a reset is in flight (${tag})`,
    );
    releaseReset();
    await page.getByText("Cleared project override").waitFor();
    await page.getByText("Effective: On").waitFor();
    ok(
      (await expanded.innerText()).includes("Opt in"),
      `kept an edit made while resetting (${tag})`,
    );
    ok(
      (await quality.innerText()).includes("Inherit"),
      `a field the reset cleared stays cleared beside the kept edit (${tag})`,
    );
    ok(
      !(await page.getByText("This scope was updated elsewhere").isVisible()),
      `no stale-version warning after the reset (${tag})`,
    );
    releaseRefetch();
    // Save waits for the refetch, so once it is enabled no request is held.
    const saveEnabled = page.getByRole("button", { name: "Save override", disabled: false });
    await saveEnabled.waitFor();
    await page.unroute(pipelinePut);
    await saveEnabled.click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    const stored = (await send("GET", `/projects/${key}/pipeline`)).project_override;
    ok(
      JSON.stringify(stored) === JSON.stringify({ expanded_checks: true }),
      `saving after the reset stores only the kept edit: ${JSON.stringify(stored)} (${tag})`,
    );

    // 2b. Pre-task preparation steps + custom pre-task command (WP-2075)
    await page.getByRole("heading", { name: "Pre-task preparation steps" }).waitFor();
    const gitSyncBlocking = page.getByLabel(
      `Git Fetch & Prune blocking override${vp.width < 640 ? " (mobile)" : ""}`,
      { exact: true },
    );
    await gitSyncBlocking.click();
    await page.getByRole("option", { name: "Blocking", exact: true }).click();
    await page.getByRole("button", { name: "Add custom command" }).click();
    await page.getByLabel("Custom step 1 ID").fill("precheck_deps");
    await page.getByLabel("Custom step 1 command").fill("echo pretask-ok");
    await page.getByRole("button", { name: "Save override" }).click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    await page.getByText("Saved digest:").waitFor();
    await page.getByRole("heading", { name: "Pre-task preparation steps" }).scrollIntoViewIfNeeded();
    const overflowPreTask = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowPreTask, `no horizontal overflow with pre-task custom command (${tag})`);
    await page.screenshot({
      path: path.join(out, `project-quality-pretask-${tag}.png`),
      fullPage: true,
    });
    await page.reload();
    await page.getByText("Saved digest:").waitFor();
    ok(true, `persisted pre-task override and custom command with digest (${tag})`);

    // Efficacy & Check Runs tabs
    await page.getByRole("button", { name: "Efficacy" }).click();
    await page.getByText("Check Runs (30d)").waitFor();
    await page.getByRole("button", { name: "Check Runs" }).click();
    await page.getByText("No quality check runs yet").waitFor();
    ok(true, `Efficacy and Check Runs tabs render cleanly (${tag})`);

    // 3. Automations -> verify parallel block can be created & saved from UI (H15 fix)
    await page.goto(`${base}/p/${key}/settings?tab=automations`);
    await page.getByRole("button", { name: /New automation/i }).first().click();
    await page.getByLabel("Name").fill("Parallel test " + vp.width);
    await page.getByRole("button", { name: /choose an action/i }).first().click();
    await page.getByRole("button", { name: /Run in parallel/i }).click();
    await page.getByText(/Parallel branches/i).waitFor();
    // Add two child steps inside the parallel block
    await page.getByRole("button", { name: /choose an action/i }).first().click();
    await page.getByRole("button", { name: /Add a comment/i }).click();
    await page.locator("textarea").first().fill("Branch A");
    await page.getByRole("button", { name: /and then/i }).first().click();
    await page.getByRole("button", { name: /Add a comment/i }).click();
    await page.locator("textarea").nth(1).fill("Branch B");
    await page.getByRole("button", { name: /^Create$/i }).click();
    await page.getByText("Parallel test " + vp.width).waitFor();
    await page.getByText(/run 2 steps in parallel/i).waitFor();
    ok(true, `created and saved parallel automation from UI (${tag})`);

    await ctx.close();
  }
} finally {
  await browser.close();
}

if (errors.length) {
  console.error("FAILURES:\n" + errors.join("\n"));
  process.exit(1);
}
console.log("ALL WP-2077 E2E CHECKS PASSED");
