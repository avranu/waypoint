// Checks: WP-2077 3-tier sparse quality pipeline defaults (User Settings opt-in,
// Project Settings per-repo opt-out & check overrides, disabled controls during
// writes, 409 conflict reload, and Efficacy & Check Runs tabs).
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
    let expect409 = false;
    page.on("pageerror", (e) => fail(`pageerror (${tag}): ` + e.message));
    page.on("console", (m) => {
      if (m.type() !== "error") return;
      if (expect409 && m.text().includes("409 (Conflict)")) return;
      fail(`console (${tag}): ` + m.text().slice(0, 300));
    });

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
    // A round past max_rounds: the server says the loop ends (loop_ended) and
    // the page says so too (Audit #2649.1).
    await page.getByLabel("Simulated review round").fill("20");
    await page.getByRole("button", { name: "Run simulation" }).click();
    await page.getByText("Round 20 is past max_rounds=").waitFor();
    ok(true, `Simulator shows the loop-ended notice past max_rounds (${tag})`);
    // A running council shows the server's family caveat.
    const simRoute = (u) => u.pathname.endsWith(`/projects/${key}/pipeline/simulate`);
    await page.route(simRoute, async (route) => {
      const res = await route.fetch();
      const json = await res.json();
      json.council = {
        ...json.council,
        will_run: true,
        families: ["claude", "gemini"],
        family_caveat: "e2e family caveat",
      };
      await route.fulfill({ response: res, json });
    });
    await page.getByLabel("Simulated review round").fill("1");
    await page.getByRole("button", { name: "Run simulation" }).click();
    await page.getByText("(e2e family caveat)").waitFor();
    ok(
      (await page.getByText("is past max_rounds=").count()) === 0,
      `Simulator shows the council's family caveat and drops the loop notice in range (${tag})`,
    );
    await page.unroute(simRoute);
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
    // Typed key by key: the separators must survive while the list is parsed.
    const uiGlobs = page.getByLabel("UI screenshot custom path globs");
    await uiGlobs.pressSequentially("app/**/*.vue, site/**/*.css");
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
    ok(
      (await uiGlobs.inputValue()) === "app/**/*.vue, site/**/*.css",
      `persisted UI screenshot globs across reload (${tag})`,
    );

    // Form controls and scope switching are disabled while a save is in flight
    // so mid-flight edits cannot be lost or written to the wrong scope.
    let release;
    const held = new Promise((r) => (release = r));
    const pipelinePut = (u) => u.pathname.endsWith(`/projects/${key}/pipeline`);
    await page.route(pipelinePut, async (route) => {
      if (route.request().method() === "PUT") await held;
      await route.continue();
    });
    const expanded = page.getByLabel("Expanded quality checks override");
    const scopeSelect = page.getByLabel("Pipeline repository scope");
    await expanded.click();
    await page.getByRole("option", { name: "Opt in (On)" }).click();
    const sent = page.waitForRequest(
      (r) => r.method() === "PUT" && r.url().includes("/pipeline"),
    );
    // The request can leave before React renders the saving state, so wait
    // for that render (the PUT stays held, so it lasts) before reading it.
    const disabledSoon = (locs) =>
      Promise.all(locs.map((l) => l.elementHandle())).then((els) =>
        page
          .waitForFunction(
            (els) =>
              els.every(
                (el) =>
                  el.matches(":disabled") || el.closest('[aria-disabled="true"]'),
              ),
            els,
            { timeout: 5000 },
          )
          .catch(() => {}),
      );
    await page.getByRole("button", { name: "Save override" }).click();
    await sent;
    await disabledSoon([expanded, scopeSelect]);
    ok(
      (await expanded.isDisabled()) && (await scopeSelect.isDisabled()),
      `form controls and scope selector are disabled while saving (${tag})`,
    );
    release();
    await page.getByRole("button", { name: "Saved" }).waitFor();
    await page.getByText("Effective: On").waitFor();
    ok(
      (await expanded.isEnabled()) && (await scopeSelect.isEnabled()),
      `form controls re-enable cleanly after save (${tag})`,
    );
    await page.unroute(pipelinePut);

    // Likewise while a reset is in flight: controls, Save, and scope switch are
    // disabled, and cleared fields revert to Inherit with no stale-version banner.
    const quality = page.getByLabel(
      `Code Quality & Bugs enabled override${vp.width < 640 ? " (mobile)" : ""}`,
      { exact: true },
    );
    await quality.click();
    await page.getByRole("option", { name: "Off", exact: true }).click();
    await page.getByRole("button", { name: "Save override" }).click();
    await page.getByRole("button", { name: "Saved" }).waitFor();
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
    await disabledSoon([expanded, quality, scopeSelect]);
    ok(
      (await expanded.isDisabled()) &&
        (await quality.isDisabled()) &&
        (await scopeSelect.isDisabled()),
      `form controls and scope selector are disabled while resetting (${tag})`,
    );
    releaseReset();
    await page.getByText("Cleared project override").waitFor();
    await page.getByText("Effective: On").waitFor();
    ok(
      (await expanded.innerText()).includes("Inherit") &&
        (await quality.innerText()).includes("Inherit"),
      `reset clears all override fields cleanly (${tag})`,
    );
    ok(
      !(await page.getByText("This scope was updated elsewhere").isVisible()),
      `no stale-version warning after reset (${tag})`,
    );
    const refetchDone = page.waitForResponse(
      (r) =>
        r.request().method() === "GET" &&
        r.url().endsWith(`/projects/${key}/pipeline`),
    );
    releaseRefetch();
    await refetchDone;
    await page.unroute(pipelinePut);

    // On a 409 version conflict, onSettled refetches immediately so the stale
    // banner appears and "Reload latest" recovers cleanly.
    await expanded.click();
    await page.getByRole("option", { name: "Opt out (Off)" }).click();
    const cur = await send("GET", `/projects/${key}/pipeline`);
    await send("PUT", `/projects/${key}/pipeline`, {
      expected_version: cur.version,
      overrides: { checks: { design: { enabled: false } } },
    });
    expect409 = true;
    await page.getByRole("button", { name: "Save override" }).click();
    await page.getByText("This scope was updated elsewhere").waitFor();
    expect409 = false;
    await page.getByRole("button", { name: "Reload latest" }).click();
    ok(
      !(await page.getByText("This scope was updated elsewhere").isVisible()) &&
        (await expanded.innerText()).includes("Inherit"),
      `409 conflict immediately offers and applies Reload latest (${tag})`,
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
          alarms: [
            {
              severity: "high",
              kind: "precision",
              target: "tests",
              message: "e2e alarm: tests precision fell",
            },
          ],
        },
      }),
    );
    await page.getByLabel("Efficacy time window").click();
    await page.getByRole("option", { name: "Last 14 days" }).click();
    await page.getByText("Precision & Verifier Confirmation").waitFor();
    await page.getByText("Cost & Avg Latency").waitFor();
    await page.getByText("e2e alarm: tests precision fell").waitFor();
    ok(true, `Efficacy renders an active alarm (${tag})`);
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

    // The trace asks for one run past its 100-run window: 101 back means the
    // window cut runs off, exactly 100 means it holds them all (Audit #2649.3).
    const runsRoute = (u) => u.pathname.endsWith(`/projects/${key}/pipeline/runs`);
    let runsServed = 0;
    let runsLimit = "";
    await page.route(runsRoute, (route) => {
      runsLimit = new URL(route.request().url()).searchParams.get("limit") || "";
      const t0 = Date.parse("2026-11-20T12:00:00Z");
      route.fulfill({
        json: Array.from({ length: runsServed }, (_, i) => ({
          id: 900000 + i,
          project_id: 1,
          issue_key: "E2E-TRACE",
          phase: "pre_task",
          category: "pre_task",
          check_name: "git_sync",
          verdict: "pass",
          findings_count: 0,
          confirmed_count: 0,
          fixed_count: 0,
          rejected_count: 0,
          cost_usd: 0,
          duration_ms: 5,
          summary: "e2e trace run " + i,
          created_at: new Date(t0 - i * 60000).toISOString(),
        })),
      });
    });
    const runsFilter = page.getByLabel("Filter runs by issue or check");
    runsServed = 100;
    await runsFilter.fill("E2E-TRACE");
    await page.getByText("100 steps", { exact: true }).waitFor();
    ok(runsLimit === "101", `Check Runs asks for one run past its window (limit=${runsLimit}) (${tag})`);
    ok(
      (await page.getByText("Showing the latest 100 matching runs").count()) === 0,
      `exactly 100 runs is not called partial (${tag})`,
    );
    runsServed = 101;
    await runsFilter.fill("E2E-TRAC");
    await page.getByText("Showing the latest 100 matching runs").waitFor();
    ok(
      (await page.getByText("100 steps", { exact: true }).count()) === 1,
      `101 runs shows the truncation notice and only the 100-run window (${tag})`,
    );
    await page.unroute(runsRoute);
    await runsFilter.fill("");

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

    // The strip shows up to 499 runs and asks for 500: a 500th says the list
    // was cut off, exactly 499 is the whole list (Audit #2649.3, #2603.20).
    const stripRoute = (u) =>
      u.pathname.endsWith(`/projects/${key}/pipeline/runs`) && u.searchParams.get("issue") === testIss.key;
    let stripServed = 500;
    let stripLimit = "";
    await page.route(stripRoute, (route) => {
      stripLimit = new URL(route.request().url()).searchParams.get("limit") || "";
      const t0 = Date.parse("2026-11-20T12:00:00Z");
      route.fulfill({
        json: Array.from({ length: stripServed }, (_, i) => ({
          id: 910000 + i,
          project_id: 1,
          issue_key: testIss.key,
          phase: "pre_task",
          category: "pre_task",
          check_name: "git_sync",
          verdict: "pass",
          findings_count: 0,
          confirmed_count: 0,
          fixed_count: 0,
          rejected_count: 0,
          cost_usd: 0,
          duration_ms: 5,
          created_at: new Date(t0 - i * 60000).toISOString(),
        })),
      });
    });
    await page.reload();
    await strip.getByText("499+ runs (latest 499)").waitFor();
    ok(stripLimit === "500", `Issue strip asks for one run past what it shows (limit=${stripLimit}) (${tag})`);
    stripServed = 499;
    await page.reload();
    await strip.getByText("499 runs", { exact: true }).waitFor();
    ok(
      (await strip.getByText("(latest 499)").count()) === 0,
      `Issue strip with exactly 499 runs is not called cut off (${tag})`,
    );
    await page.unroute(stripRoute);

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
