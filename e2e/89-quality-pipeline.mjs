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
      await send("POST", "/projects", {
        name: "Quality Pipeline " + vp.width,
        key,
      });
    }

    // 1. User Settings -> Quality Pipeline opt-in default
    await page.goto(`${base}/settings?tab=quality`);
    await page
      .getByRole("heading", { name: "Quality Pipeline Defaults" })
      .waitFor();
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
    ok(
      !overflowUser,
      `no horizontal overflow on User Quality Defaults (${tag})`,
    );
    await page.screenshot({
      path: path.join(out, `user-quality-defaults-${tag}.png`),
      fullPage: true,
    });

    // 2. Project Settings -> Quality Pipeline opens on Flowise-inspired Flow Builder (WP-2078)
    await page.goto(`${base}/p/${key}/settings?tab=pipeline`);
    await page
      .getByRole("heading", { name: "Quality Pipeline", exact: true })
      .waitFor();
    await page
      .getByRole("heading", { name: "Interactive Pipeline Flow" })
      .waitFor();
    const overflowFlow = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowFlow, `no horizontal overflow on Visual Flow Builder (${tag})`);
    await page.screenshot({
      path: path.join(out, `pipeline-flow-${tag}.png`),
      fullPage: true,
    });

    // Open Block Palette, interact with Council stage & family priority reorder, and dry-run in Simulator
    await page.getByRole("button", { name: "Block Palette" }).click();
    await page.getByLabel("Filter palette blocks").fill("security");
    await page.getByRole("switch", { name: "Toggle Security & Boundaries" }).waitFor();
    await page.getByRole("button", { name: "Close block palette" }).click();
    await page.getByRole("button", { name: "6. Council" }).first().click();
    await page.getByRole("button", { name: "Move gemini up" }).click();
    await page.getByText("Previewing unsaved changes").waitFor();
    ok(true, `Flow Builder edits live draft and updates preview badge (${tag})`);

    // Jump to Simulator tab with unsaved draft and verify real server simulation
    await page.getByRole("button", { name: "Simulate", exact: true }).click();
    await page
      .getByRole("heading", { name: "Custom-Input Pipeline Simulator" })
      .waitFor();
    await page.getByText("Rendered UI", { exact: true }).waitFor();
    await page.getByText("api_security", { exact: true }).waitFor();
    await page.getByText("frontend_ui", { exact: true }).waitFor();
    const overflowSim = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowSim, `no horizontal overflow on Pipeline Simulator (${tag})`);
    await page.screenshot({
      path: path.join(out, `pipeline-simulator-${tag}.png`),
      fullPage: true,
    });

    // Switch back to Flow Builder & clear the unsaved reorder via Inherit before Overrides tests
    await page.getByRole("tab", { name: "Overrides", exact: true }).click();
    await page.getByLabel("Multi-model council override").waitFor();
    await page.getByRole("tab", { name: "Flow Builder", exact: true }).click();
    await page.getByRole("button", { name: "6. Council" }).first().click();
    await page.getByRole("button", { name: "Inherit" }).first().click();
    await page.getByRole("tab", { name: "Overrides", exact: true }).click();
    await page.getByText("Effective: On").waitFor();
    await page.getByRole("heading", { name: "Deterministic pre-ship gates" }).waitFor();
    await page.getByRole("heading", { name: /Review loop policy/i }).waitFor();
    await page.getByRole("heading", { name: /Multi-model adversarial council/i }).waitFor();
    await page.getByText("Council: Off").waitFor();
    ok(true, `deterministic pre-ship gates, review loop policy, and multi-model council sections render (${tag})`);

    const overflowPipe = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowPipe, `no horizontal overflow on Quality Pipeline Overrides (${tag})`);
    await page.screenshot({
      path: path.join(out, `project-quality-pipeline-${tag}.png`),
      fullPage: true,
    });

    // Save deterministic gate mode + loop max_rounds + aggregator max_findings + multi-model council alongside opt-out
    await page.getByLabel("Targeted Test Evidence mode override").click();
    await page.getByRole("option", { name: "Block", exact: true }).click();
    await page.getByLabel("Max review rounds").fill("4");
    await page.getByLabel("Max panel findings").fill("15");
    await page.getByLabel("Multi-model council override").click();
    await page.getByRole("option", { name: "Enabled (On)" }).click();
    await page.getByLabel("Expanded quality checks override").click();
    await page.getByRole("option", { name: "Opt out (Off)" }).click();
    await page.getByRole("button", { name: "Save override" }).click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    await page.getByText("Effective: Off").waitFor();
    await page.getByText("Council: On").waitFor();
    ok(
      true,
      `saved sparse opt-out, deterministic block, loop, aggregator & multi-model council overrides (${tag})`,
    );

    // Reload, verify Block Palette keeps expanded checks gated until explicitly opted in (2576.1),
    // then reload cleanly and confirm Overrides tab persisted loop, aggregator & council values.
    await page.reload();
    await page.getByRole("button", { name: "Block Palette" }).click();
    await page.getByLabel("Filter palette blocks").fill("improve");
    const impSwitch = page.getByRole("switch", { name: /Toggle .*Improve/i }).first();
    await impSwitch.waitFor();
    ok(
      (await impSwitch.getAttribute("aria-checked")) === "false" &&
        (await impSwitch.isDisabled()),
      `expanded check switch stays gated and disabled in Block Palette when expanded_checks=Off (${tag})`,
    );
    const palExpSwitch = page.getByRole("switch", {
      name: "Toggle expanded quality checks in palette",
    });
    await palExpSwitch.click();
    ok(
      (await impSwitch.getAttribute("aria-checked")) === "true" &&
        !(await impSwitch.isDisabled()),
      `explicit Block Palette expanded-checks switch unlocks individual expanded checks (${tag})`,
    );
    await page.getByRole("button", { name: "Close block palette" }).click();
    // Revert the unsaved palette toggle cleanly by reloading (accepting beforeunload if triggered)
    const acceptUnload = (d) => d.accept();
    page.on("dialog", acceptUnload);
    await page.reload();
    page.off("dialog", acceptUnload);
    await page.getByRole("tab", { name: "Overrides", exact: true }).click();
    await page.getByText("Effective: Off").waitFor();
    await page.getByText("Council: On").waitFor();
    ok(
      (await page.getByLabel("Max review rounds").inputValue()) === "4" &&
        (await page.getByLabel("Max panel findings").inputValue()) === "15",
      `persisted loop, aggregator & multi-model overrides across reload (${tag})`,
    );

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
    const saveEnabled = page.getByRole("button", {
      name: "Save override",
      disabled: false,
    });
    await saveEnabled.waitFor();
    await page.unroute(pipelinePut);
    await saveEnabled.click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    const stored = (await send("GET", `/projects/${key}/pipeline`))
      .project_override;
    ok(
      JSON.stringify(stored) === JSON.stringify({ expanded_checks: true }),
      `saving after the reset stores only the kept edit: ${JSON.stringify(stored)} (${tag})`,
    );

    // An edit made in another scope while a save is in flight is not replayed
    // onto the saved scope (2435.1), nor is one made in the saved scope and
    // then discarded by switching away. The repo list is stubbed: the
    // pipeline routes take any repository name.
    const scopeRepo = "e2e/one";
    const reposRoute = (u) => u.pathname.endsWith(`/projects/${key}/repos`);
    await page.route(reposRoute, (route) =>
      route.fulfill({ json: [{ id: 990001, repo: scopeRepo }] }),
    );
    await page.reload();
    await page.getByRole("tab", { name: "Overrides", exact: true }).click();
    await page.getByText("Effective: On").waitFor();
    let releaseScoped;
    const heldScoped = new Promise((r) => (releaseScoped = r));
    await page.route(pipelinePut, async (route) => {
      if (route.request().method() === "PUT") await heldScoped;
      await route.continue();
    });
    const scopeSelect = page.getByLabel("Pipeline repository scope");
    const switchScope = async (name) => {
      await scopeSelect.click();
      await page.getByRole("option", { name }).click();
      await page.getByRole("button", { name: "Discard and switch" }).click();
    };
    await expanded.click();
    await page.getByRole("option", { name: "Opt out (Off)" }).click();
    const sentScoped = page.waitForRequest(
      (r) => r.method() === "PUT" && r.url().includes("/pipeline"),
    );
    await page.getByRole("button", { name: "Save override" }).click();
    await sentScoped;
    await expanded.click();
    await page.getByRole("option", { name: /^Inherit/ }).click();
    await switchScope(scopeRepo);
    await page
      .getByText("Active source: Project override", { exact: true })
      .waitFor();
    await expanded.click();
    await page.getByRole("option", { name: "Opt in (On)" }).click();
    await switchScope(/^Project scope/);
    releaseScoped();
    await page
      .getByText("Saved quality pipeline override (project scope)")
      .waitFor();
    await page.getByText("Effective: Off").waitFor();
    ok(
      (await expanded.innerText()).includes("Opt out") &&
        (await page.getByRole("button", { name: "Saved" }).isVisible()),
      `no other scope's edit, and no discarded one, came back after the save (${tag})`,
    );
    await page.unroute(pipelinePut);
    await page.unroute(reposRoute);
    const afterSwitch = await send(
      "GET",
      `/projects/${key}/pipeline?repo=${scopeRepo}`,
    );
    ok(
      JSON.stringify(afterSwitch.project_override) ===
        JSON.stringify({ expanded_checks: false }) &&
        afterSwitch.repo_override?.expanded_checks === undefined,
      `the save stored only its own scope's override: ${JSON.stringify(afterSwitch.project_override)} / ${JSON.stringify(afterSwitch.repo_override)} (${tag})`,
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
    await page.getByRole("tab", { name: "Overrides", exact: true }).click();
    await page.getByText("Saved digest:").waitFor();
    ok(true, `persisted pre-task override and custom command with digest (${tag})`);

    // Record a real pre-task run on a new issue so the Trace view and Issue Detail strip render live data (WP-2078);
    // the Efficacy charts below are fed by the page.route fixture instead.
    const testIss = await send("POST", "/issues", {
      project: key,
      title: "Pipeline strip verification " + vp.width,
    });
    await send("POST", `/projects/${key}/pipeline/pre-task/${testIss.key}/record`, {
      block_id: "git_sync",
      phase: "pre_launch",
      verdict: "pass",
      duration_ms: 42,
      summary: "Fetched origin/main cleanly",
    });

    // Efficacy & Check Runs Trace tabs:
    // First verify real server empty efficacy state, then verify SVG precision/cost charts & drill-down with populated efficacy data.
    await page.getByRole("tab", { name: "Efficacy" }).click();
    await page.getByText("Check Runs (30d)").waitFor();
    await page.getByText("Avg Settled Precision").waitFor();
    await page.getByText("No server-derived check runs yet").waitFor();

    const effRoute = (u) => u.pathname.endsWith(`/projects/${key}/pipeline/efficacy`);
    await page.route(effRoute, (route) =>
      route.fulfill({
        json: {
          days: 30,
          total_runs: 14,
          total_cost_usd: 0.084,
          by_check: [
            {
              check_name: "tests",
              phase: "pre_ship",
              category: "llm_check",
              model: "haiku",
              diff_type: "code",
              runs: 8,
              passed: 5,
              warned: 3,
              failed: 0,
              skipped: 0,
              errors: 0,
              findings: 6,
              confirmed: 5,
              fixed: 4,
              rejected: 1,
              confirmation_rate: 0.833,
              settled_precision: 0.8,
              prior_weight: 0.714,
              avg_ms: 920,
              total_cost_usd: 0.042,
            },
            {
              check_name: "improve",
              phase: "pre_ship",
              category: "llm_check",
              model: "haiku",
              judge_model: "sonnet",
              diff_type: "code",
              runs: 6,
              passed: 4,
              warned: 2,
              failed: 0,
              skipped: 0,
              errors: 0,
              findings: 4,
              confirmed: 3,
              fixed: 3,
              rejected: 0,
              confirmation_rate: 0.75,
              settled_precision: 1.0,
              prior_weight: 0.8,
              avg_ms: 1450,
              total_cost_usd: 0.042,
            },
          ],
          alarms: [],
        },
      }),
    );
    await page.getByLabel("Efficacy time window").click();
    await page.getByRole("option", { name: "Last 14 days" }).click();
    await page.getByText("Precision & Verifier Confirmation").waitFor();
    await page.getByText("Cost & Avg Latency").waitFor();
    await page.getByRole("button", { name: /tests/i }).first().click();
    await page.getByLabel("Drill-down runs for tests").waitFor();
    const overflowEff = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowEff, `no horizontal overflow on Efficacy charts & drill-down (${tag})`);
    await page.screenshot({
      path: path.join(out, `pipeline-efficacy-${tag}.png`),
      fullPage: true,
    });
    await page.unroute(effRoute);

    await page.getByRole("tab", { name: "Check Runs" }).click();
    await page.getByText("No quality check runs yet").waitFor();
    await page.getByRole("button", { name: "Pre-task steps" }).click();
    await page.getByText(testIss.key).first().waitFor();
    await page.getByText("Fetched origin/main cleanly").first().waitFor();
    ok(true, `Efficacy charts, drill-down, and Check Runs Trace render cleanly (${tag})`);

    // 2c. Issue Detail Quality Pipeline Strip (WP-2078)
    await page.goto(`${base}/issue/${testIss.key}`);
    const strip = page.getByLabel("Issue quality pipeline summary");
    await strip.waitFor();
    await strip.getByRole("button", { name: /Quality Pipeline/i }).click();
    await page.getByText("Fetched origin/main cleanly").waitFor();
    const overflowIssue = await page.evaluate(
      () => document.documentElement.scrollWidth > window.innerWidth + 1,
    );
    ok(!overflowIssue, `no horizontal overflow on Issue Detail Pipeline Strip (${tag})`);
    await page.screenshot({
      path: path.join(out, `pipeline-issue-strip-${tag}.png`),
      fullPage: true,
    });

    // 3. Automations -> verify parallel block can be created & saved from UI (H15 fix)
    await page.goto(`${base}/p/${key}/settings?tab=automations`);
    await page
      .getByRole("button", { name: /New automation/i })
      .first()
      .click();
    await page.getByLabel("Name").fill("Parallel test " + vp.width);
    await page
      .getByRole("button", { name: /choose an action/i })
      .first()
      .click();
    await page.getByRole("button", { name: /Run in parallel/i }).click();
    await page.getByText(/Parallel branches/i).waitFor();
    // Add two child steps inside the parallel block
    await page
      .getByRole("button", { name: /choose an action/i })
      .first()
      .click();
    await page.getByRole("button", { name: /Add a comment/i }).click();
    await page.locator("textarea").first().fill("Branch A");
    await page
      .getByRole("button", { name: /and then/i })
      .first()
      .click();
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
