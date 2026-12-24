// Sidebar quiet & hidden projects (WP-894): rarely used projects (30+ days
// inactive) collapse into an expandable quiet section by default, can be
// switched to inline dimmed or shown normally, and any project can be manually
// hidden or restored with persistence across reloads at desktop and 390px.
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

const FORTY_FIVE_DAYS_AGO = new Date(Date.now() - 45 * 86_400_000).toISOString();
const NOW_ISO = new Date().toISOString();

const browser = await chromium.launch();
let seed;

for (const [width, scheme] of looks(
  [
    [1440, "dark"],
    [390, "light"],
  ],
  [0, 1],
)) {
  const tag = `${width}/${scheme}`;
  const desktop = width >= 768;
  const ctx = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: scheme });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on(
    "console",
    (m) =>
      m.type() === "error" &&
      !/Failed to load resource/.test(m.text()) &&
      fail(`${tag} console: ${m.text().slice(0, 300)}`),
  );

  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");

  const api = async (m, p, d) => {
    const r = await page.request.fetch(base + "/api/v1" + p, { method: m, headers: H, data: d });
    if (!r.ok()) throw new Error(`${m} ${p}: ${r.status()} ${await r.text()}`);
    return r.status() === 204 ? null : r.json();
  };

  if (!seed) {
    await api("POST", "/projects", { name: "Active One", key: "SBA" });
    await api("POST", "/projects", { name: "Active Two", key: "SBB" });
    await api("POST", "/projects", { name: "Quiet Alpha", key: "SBQA" });
    await api("POST", "/projects", { name: "Quiet Beta", key: "SBQB" });
    seed = true;
  }

  // Override active_at on the two quiet projects (plus optional all-quiet or single-active mode).
  let mode = "mixed"; // "mixed" | "single-active" | "all-quiet"
  await page.route(/\/api\/v1\/projects$/, async (route) => {
    const res = await route.fetch();
    const list = await res.json();
    const patched = list.map((p) => {
      if (mode === "all-quiet") {
        return { ...p, active_at: FORTY_FIVE_DAYS_AGO, updated_at: FORTY_FIVE_DAYS_AGO };
      }
      if (mode === "single-active") {
        return p.key === "SBA"
          ? { ...p, active_at: NOW_ISO }
          : { ...p, active_at: FORTY_FIVE_DAYS_AGO, updated_at: FORTY_FIVE_DAYS_AGO };
      }
      if (p.key === "SBQA" || p.key === "SBQB") {
        return { ...p, active_at: FORTY_FIVE_DAYS_AGO, updated_at: FORTY_FIVE_DAYS_AGO };
      }
      return { ...p, active_at: NOW_ISO };
    });
    await route.fulfill({ response: res, json: patched });
  });

  // Start clean with default localStorage prefs.
  await page.evaluate(() => localStorage.removeItem("wp:sidebar-projects"));
  await page.goto(base + "/");

  if (!desktop) {
    await page.getByRole("button", { name: "Projects" }).click();
    await page.locator("a[href='/p/SBA/overview']").waitFor();
    ok((await page.locator("a[href='/p/SBQA/overview']").count()) === 0, `${tag} quiet project starts collapsed`);
    const toggle = page.getByTestId("mobile-tucked-toggle");
    await toggle.waitFor();
    ok((await toggle.textContent())?.trim() === "2 quiet", `${tag} mobile toggle says "2 quiet" (${await toggle.textContent()})`);
    await page.screenshot({ path: `${out}/mobile-collapsed-${width}-${scheme}.png` });

    // Expand quiet list and show Quiet Alpha.
    await toggle.click();
    await page.getByTestId("mobile-tucked-list").waitFor();
    ok(await page.locator("a[href='/p/SBQA/overview']").isVisible(), `${tag} expanding reveals quiet projects`);
    await page.screenshot({ path: `${out}/mobile-expanded-${width}-${scheme}.png` });
    await page.getByRole("button", { name: "Show Quiet Alpha in sidebar" }).click();
    await page.locator("a[href='/p/SBQA/overview']").waitFor();
    ok((await toggle.textContent())?.trim() === "1 quiet", `${tag} showing Quiet Alpha updates toggle to "1 quiet"`);

    // Hide Active Two directly from mobile sheet.
    await page.getByRole("button", { name: "Hide Active Two from sidebar" }).click();
    ok((await toggle.textContent())?.trim() === "2 less used", `${tag} mobile hide updates toggle to "2 less used"`);

    // Open mobile project display options -> switch to Dim quiet and Unhide all.
    await page.getByRole("button", { name: "Project display options" }).click();
    await page.getByRole("menuitem", { name: "Unhide all (1)" }).click();
    ok((await toggle.textContent())?.trim() === "1 quiet", `${tag} mobile Unhide all restores Active Two`);

    await page.getByRole("button", { name: "Project display options" }).click();
    await page.getByRole("menuitemradio", { name: "Dim quiet (30d+)" }).click();
    await page.locator("a[href='/p/SBQB/overview']").waitFor();
    ok((await page.getByTestId("mobile-tucked-toggle").count()) === 0, `${tag} mobile dim mode shows quiet projects inline`);

    ok(
      !(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)),
      `${tag} no sideways scroll`,
    );
    await ctx.close();
    continue;
  }

  // 1. Default mode: quiet projects collapse under "2 quiet" toggle.
  await page.locator("aside [data-project=SBA]").waitFor();
  ok((await page.locator("aside [data-project=SBB]").count()) === 1, `${tag} active projects visible in main list`);
  ok((await page.locator("aside [data-project=SBQA]").count()) === 0, `${tag} Quiet Alpha starts collapsed`);
  ok((await page.locator("aside [data-project=SBQB]").count()) === 0, `${tag} Quiet Beta starts collapsed`);
  const toggle = page.getByTestId("sidebar-tucked-toggle");
  await toggle.waitFor();
  ok((await toggle.textContent())?.trim() === "2 quiet", `${tag} toggle label is "2 quiet"`);
  await page.screenshot({ path: `${out}/desktop-collapsed-${width}-${scheme}.png` });

  // 2. Navigating directly to a collapsed quiet project surfaces it without dimmed state.
  await page.goto(`${base}/p/SBQA/overview`);
  const activeRow = page.locator("aside [data-project=SBQA]");
  await activeRow.waitFor();
  ok((await activeRow.getAttribute("data-dimmed")) === null, `${tag} active quiet project is not dimmed`);

  // 3. Expanding the quiet accordion shows tucked projects de-emphasized.
  await page.goto(base + "/");
  await toggle.waitFor();
  await toggle.click();
  const tuckedList = page.getByTestId("sidebar-tucked-list");
  await tuckedList.waitFor();
  const qaRow = tuckedList.locator("[data-project=SBQA]");
  await qaRow.waitFor();
  await page.mouse.move(0, 0);
  ok((await qaRow.getAttribute("data-dimmed")) === "true", `${tag} tucked project is marked dimmed`);
  await page.screenshot({ path: `${out}/desktop-expanded-${width}-${scheme}.png` });

  // 4. "Show in sidebar" pins Quiet Alpha back to main list and persists across reload.
  await qaRow.hover();
  await page.getByRole("button", { name: "Actions for Quiet Alpha" }).click();
  await page.getByRole("menuitem", { name: "Show in sidebar" }).click();
  await page.locator("aside [data-project=SBQA]:not([data-dimmed])").waitFor();
  ok((await toggle.textContent())?.trim() === "1 quiet", `${tag} toggle updates to "1 quiet" after showing Quiet Alpha`);
  await page.reload();
  await page.locator("aside [data-project=SBQA]:not([data-dimmed])").waitFor();
  ok((await page.locator("aside [data-project=SBQB]").count()) === 0, `${tag} shown/quiet state survives reload`);

  // 5. Switch to "Dim quiet (30d+)" -> Quiet Beta moves inline, dimmed.
  const actions = page.getByRole("button", { name: "Project actions" });
  await actions.click();
  await page.getByRole("menuitemradio", { name: "Dim quiet (30d+)" }).click();
  await page.mouse.move(0, 0);
  const dimmedInline = page.locator("aside [data-project=SBQB][data-dimmed=true]");
  await dimmedInline.waitFor();
  ok((await page.getByTestId("sidebar-tucked-toggle").count()) === 0, `${tag} dim mode shows quiet projects inline with no accordion`);
  await page.screenshot({ path: `${out}/desktop-dimmed-${width}-${scheme}.png` });

  // 6. Switch to "Show quiet normally" -> Quiet Beta renders without dimmed state.
  await actions.click();
  await page.getByRole("menuitemradio", { name: "Show quiet normally" }).click();
  await page.mouse.move(0, 0);
  await page.locator("aside [data-project=SBQB]:not([data-dimmed])").waitFor();
  ok(true, `${tag} Show quiet normally removes dimming`);

  // 7. Back to Collapse quiet + manually hide Active Two -> "2 less used" -> persists -> Unhide all.
  await actions.click();
  await page.getByRole("menuitemradio", { name: "Collapse quiet (30d+)" }).click();
  await toggle.waitFor();
  const sbbRow = page.locator("aside [data-project=SBB]");
  await sbbRow.hover();
  await page.getByRole("button", { name: "Actions for Active Two" }).click();
  await page.getByRole("menuitem", { name: "Hide from sidebar" }).click();
  await sbbRow.waitFor({ state: "detached" });
  ok((await toggle.textContent())?.trim() === "2 less used", `${tag} mixed hidden + quiet shows "2 less used"`);
  await page.reload();
  await toggle.waitFor();
  ok((await page.locator("aside [data-project=SBB]").count()) === 0, `${tag} manually hidden project stays hidden after reload`);

  // 8. Collapsed rail toggle still works cleanly.
  await page.getByRole("button", { name: "Collapse sidebar" }).click();
  const railToggle = page.getByTestId("sidebar-tucked-toggle");
  await railToggle.waitFor();
  ok((await railToggle.textContent())?.trim() === "+2", `${tag} collapsed rail shows "+2" toggle`);
  await railToggle.click();
  await page.getByTestId("sidebar-tucked-list").waitFor();
  await page.getByRole("button", { name: "Expand sidebar" }).click();
  // The sidebar widens with a transition: a button clicked while it still moves
  // can get the press but not the release, and its menu never opens.
  await page.locator("aside").evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)));

  // 9. Unhide all restores Active Two immediately.
  await actions.click();
  await page.getByRole("menuitem", { name: "Unhide all (1)" }).click();
  await page.locator("aside [data-project=SBB]").waitFor();
  ok((await toggle.textContent())?.trim() === "1 quiet", `${tag} Unhide all restores Active Two`);

  // 10. Regression check (review finding 2): hiding the last genuinely active project
  // must NOT un-collapse the quiet projects back into the main list.
  await page.evaluate(() => localStorage.removeItem("wp:sidebar-projects"));
  mode = "single-active";
  await page.reload();
  await page.locator("aside [data-project=SBA]").waitFor();
  ok((await page.locator("aside [data-project=SBQA]").count()) === 0, `${tag} single-active collapses quiet projects`);
  const sbaRow = page.locator("aside [data-project=SBA]");
  await sbaRow.hover();
  await page.getByRole("button", { name: "Actions for Active One" }).click();
  await page.getByRole("menuitem", { name: "Hide from sidebar" }).click();
  await sbaRow.waitFor({ state: "detached" });
  ok((await page.locator("aside [data-project=SBQA]").count()) === 0, `${tag} hiding last active project keeps quiet projects collapsed`);

  // 11. Regression check (review finding 1): in an all-quiet workspace, all projects
  // stay visible (dimmed), and choosing "Show in sidebar" on one does NOT collapse the rest.
  await page.evaluate(() => localStorage.removeItem("wp:sidebar-projects"));
  mode = "all-quiet";
  await page.reload();
  await page.locator("aside [data-project=SBA][data-dimmed=true]").waitFor();
  await page.locator("aside [data-project=SBQA][data-dimmed=true]").waitFor();
  ok((await page.getByTestId("sidebar-tucked-toggle").count()) === 0, `${tag} all-quiet workspace stays visible instead of collapsing to empty`);
  await page.locator("aside [data-project=SBQA]").hover();
  await page.getByRole("button", { name: "Actions for Quiet Alpha" }).click();
  await page.getByRole("menuitem", { name: "Show in sidebar" }).click();
  await page.locator("aside [data-project=SBQA]:not([data-dimmed])").waitFor();
  ok(
    (await page.locator("aside [data-project=SBA]").count()) === 1 &&
      (await page.locator("aside [data-project=SBQB]").count()) === 1 &&
      (await page.getByTestId("sidebar-tucked-toggle").count()) === 0,
    `${tag} showing one project in an all-quiet workspace keeps the others visible`,
  );

  ok(
    !(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)),
    `${tag} no sideways scroll`,
  );
  await ctx.close();
}

await browser.close();
console.log(errors.length ? `${errors.length} problem(s)` : "all good");
process.exit(errors.length ? 1 : 0);
