// Manual due date year entry (WP-1046): typing a full 4-digit year in DatePicker
// never loses focus or closes the popover on the first year digit, never saves
// intermediate nonsense years (0002/0020/0202), commits valid dates on Enter /
// Save / outside-click / anchor-toggle, rejects invalid/incomplete dates with
// accessible inline errors, cancels valid edits on Escape, clears via Clear /
// Enter / outside-click, skips no-op writes, and works inside CreateIssue
// without submitting the parent dialog at both 1440px and 390px.
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import { looks } from "./looks.mjs";
import { isValidDateISO } from "../web/src/lib/format.ts";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

// Unit assertions for client-side date validation boundaries and calendar rules.
for (const valid of ["1900-01-01", "2024-02-29", "2026-12-25", "9999-12-31"]) {
  ok(isValidDateISO(valid), `isValidDateISO accepts ${valid}`);
}
for (const invalid of [
  "",
  "0002-12-25",
  "0020-12-25",
  "0202-12-25",
  "1899-12-31",
  "2026-02-29",
  "2026-02-30",
  "2026-13-01",
  "20260-01-01",
  "not-a-date",
]) {
  ok(!isValidDateISO(invalid), `isValidDateISO rejects ${JSON.stringify(invalid)}`);
}

const browser = await chromium.launch();

async function openDuePicker(page) {
  await page.locator('button[title="Due"]:visible').first().click();
}

async function clickOutside(page, desktop) {
  if (desktop) {
    // Non-interactive property label in the sidebar card, well outside the popover.
    await page.locator('div:text-is("Status"):visible').first().click();
  } else {
    // Top of the full-screen mobile sheet backdrop.
    await page.mouse.click(10, 10);
  }
}

async function run(width, scheme) {
  const tag = `${width}/${scheme}`;
  const desktop = width >= 1024;
  const ctx = await browser.newContext({
    viewport: { width, height: desktop ? 900 : 844 },
    colorScheme: scheme,
    hasTouch: !desktop,
    locale: "en-US",
  });
  const page = await ctx.newPage();
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on(
    "console",
    (m) =>
      m.type() === "error" &&
      fail(`${tag} console: ${m.text().slice(0, 300)}`),
  );

  const api = async (m, p, d) => {
    const r = await page.request.fetch(base + "/api/v1" + p, {
      method: m,
      headers: H,
      data: d,
    });
    if (!r.ok()) throw new Error(`${m} ${p}: ${r.status()} ${await r.text()}`);
    return r.status() === 204 ? null : r.json();
  };

  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");

  const key = `DP${width === 1440 ? "W" : "N"}${scheme === "dark" ? "D" : "L"}`;
  if (!(await api("GET", "/projects")).some((p) => p.key === key)) {
    await api("POST", "/projects", { name: `Date Picker ${tag}`, key });
  }
  const issue = await api("POST", "/issues", {
    project: key,
    title: "Manual due date entry",
  });

  // Track every PATCH payload sent for this issue so we can prove no
  // intermediate nonsense year (e.g. 0002-12-25) or redundant write is sent.
  const patchedDates = [];
  page.on("request", (req) => {
    if (req.method() === "PATCH" && req.url().includes(`/api/v1/issues/${issue.key}`)) {
      try {
        const body = JSON.parse(req.postData() || "{}");
        if ("due_date" in body) patchedDates.push(body.due_date);
      } catch {
        // ignore non-JSON
      }
    }
  });

  await page.goto(`${base}/issue/${issue.key}`);
  await page.getByText(issue.title).first().waitFor();

  // 1. Type a full due date (12/25/2026) manually from scratch and commit with Enter.
  await openDuePicker(page);
  const input = page.locator('[data-popover] input[type="date"]');
  await input.waitFor();

  // Desktop auto-focuses the input; phone leaves it unfocused to avoid popping native UI.
  const focusedOnOpen = await input.evaluate((el) => document.activeElement === el);
  ok(
    focusedOnOpen === desktop,
    `${tag}: autoFocus on open matches viewport (focused=${focusedOnOpen}, expected=${desktop})`,
  );

  // Layout sanity inside popover at this viewport.
  const layout = await page.evaluate(() => {
    const pop = document.querySelector("[data-popover]");
    const pr = pop?.getBoundingClientRect();
    return {
      pageOverflow: document.documentElement.scrollWidth > window.innerWidth,
      fits: !!pr && pr.left >= -1 && pr.right <= window.innerWidth + 1,
      popOverflow: !!pop && pop.scrollWidth > pop.clientWidth + 1,
    };
  });
  ok(!layout.pageOverflow, `${tag}: no sideways page scroll with date popover open`);
  ok(layout.fits, `${tag}: date popover fits inside viewport`);
  ok(!layout.popOverflow, `${tag}: date popover has no internal horizontal overflow`);

  // On phone, tap/focus input before typing; on desktop it's already focused.
  if (!desktop) await input.focus();
  await page.keyboard.type("1225");
  await page.keyboard.press("2");

  const afterFirstYearDigit = await input.isVisible();
  const stillFocusedAfterFirst = afterFirstYearDigit
    ? await input.evaluate((el) => document.activeElement === el)
    : false;
  ok(
    afterFirstYearDigit && stillFocusedAfterFirst,
    `${tag}: typing first year digit '2' keeps popover open and input focused (visible=${afterFirstYearDigit}, focused=${stillFocusedAfterFirst})`,
  );
  ok(
    patchedDates.length === 0,
    `${tag}: typing '2' does not PATCH intermediate year (sent: ${JSON.stringify(patchedDates)})`,
  );

  for (const digit of ["0", "2", "6"]) {
    await page.keyboard.press(digit);
  }
  const typedVal = await input.inputValue();
  ok(typedVal === "2026-12-25", `${tag}: full year typed cleanly into input (got ${typedVal})`);
  ok(
    patchedDates.length === 0,
    `${tag}: no intermediate PATCHes while typing 2026 (sent: ${JSON.stringify(patchedDates)})`,
  );
  await page.screenshot({ path: `${out}/date-typed-${width}-${scheme}.png` });

  const save1 = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await page.keyboard.press("Enter");
  await save1;
  await input.waitFor({ state: "detached" });
  const afterSave1 = await api("GET", `/issues/${issue.key}`);
  ok(
    afterSave1.due_date === "2026-12-25",
    `${tag}: Enter saved due_date=2026-12-25 (got ${afterSave1.due_date})`,
  );

  // 2. Re-open existing date, edit the year manually to 2027, and commit with Save button.
  patchedDates.length = 0;
  await openDuePicker(page);
  await input.waitFor();
  ok((await input.inputValue()) === "2026-12-25", `${tag}: re-opened input starts at saved date`);
  await input.focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  for (const digit of ["2", "0", "2", "7"]) {
    await page.keyboard.press(digit);
    const vis = await input.isVisible();
    const foc = vis ? await input.evaluate((el) => document.activeElement === el) : false;
    if (!vis || !foc) {
      fail(`${tag}: lost focus while editing year at digit '${digit}'`);
      break;
    }
  }
  ok((await input.inputValue()) === "2027-12-25", `${tag}: edited year to 2027 (${await input.inputValue()})`);
  ok(
    patchedDates.length === 0,
    `${tag}: editing existing year sent no intermediate PATCHes (sent: ${JSON.stringify(patchedDates)})`,
  );
  const save2 = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await page.locator("[data-popover]").getByRole("button", { name: "Save" }).click();
  await save2;
  await input.waitFor({ state: "detached" });
  const afterSave2 = await api("GET", `/issues/${issue.key}`);
  ok(
    afterSave2.due_date === "2027-12-25",
    `${tag}: Save button saved due_date=2027-12-25 (got ${afterSave2.due_date})`,
  );

  // Clicking Save with an unchanged date closes cleanly and sends no PATCH.
  patchedDates.length = 0;
  await openDuePicker(page);
  await input.waitFor();
  await page.locator("[data-popover]").getByRole("button", { name: "Save" }).click();
  await input.waitFor({ state: "detached" });
  ok(patchedDates.length === 0, `${tag}: Save on unchanged date sends no PATCH`);

  // 3. Invalid partial year (0002) cannot be submitted via Save or Enter; aria-describedby links alert;
  //    Escape on a VALID edited draft (2031) cancels without saving.
  patchedDates.length = 0;
  await openDuePicker(page);
  await input.waitFor();
  await input.focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("2");
  await page.locator("[data-popover]").getByRole("button", { name: "Save" }).click();
  ok(await input.isVisible(), `${tag}: clicking Save with partial year 0002 keeps popover open`);
  const alertEl = page.locator('[data-popover] [role="alert"]');
  await alertEl.waitFor();
  const describedMatch = await input.evaluate((el) => {
    const id = el.getAttribute("aria-describedby");
    return !!id && document.getElementById(id)?.getAttribute("role") === "alert";
  });
  ok(describedMatch, `${tag}: invalid input aria-describedby points to alert message`);
  await page.keyboard.press("Enter");
  ok(await input.isVisible(), `${tag}: pressing Enter with partial year 0002 keeps popover open`);
  ok(patchedDates.length === 0, `${tag}: submitting partial year 0002 via Save/Enter sends no PATCH`);
  await page.screenshot({ path: `${out}/date-invalid-${width}-${scheme}.png` });

  // Finish typing a valid year (2031) and press Escape: must cancel without saving.
  await input.focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.type("2031");
  ok((await input.inputValue()) === "2031-12-25", `${tag}: valid edit ready before Escape`);
  await page.keyboard.press("Escape");
  await input.waitFor({ state: "detached" });
  const afterCancel = await api("GET", `/issues/${issue.key}`);
  ok(
    patchedDates.length === 0 && afterCancel.due_date === "2027-12-25",
    `${tag}: Escape discarded valid draft 2031-12-25 and preserved 2027-12-25 (sent=${JSON.stringify(patchedDates)}, saved=${afterCancel.due_date})`,
  );

  // 4. Typing a valid year (2028) and clicking outside commits cleanly;
  //    typing an invalid year and clicking outside discards it.
  patchedDates.length = 0;
  await openDuePicker(page);
  await input.waitFor();
  await input.focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.type("2028");
  const save3 = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await clickOutside(page, desktop);
  await save3;
  await input.waitFor({ state: "detached" });
  const afterOutside = await api("GET", `/issues/${issue.key}`);
  ok(
    afterOutside.due_date === "2028-12-25",
    `${tag}: clicking outside committed valid due_date=2028-12-25 (got ${afterOutside.due_date})`,
  );

  // Clicking outside with an incomplete year (0002) discards without PATCHing.
  patchedDates.length = 0;
  await openDuePicker(page);
  await input.waitFor();
  await input.focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("2");
  await clickOutside(page, desktop);
  await input.waitFor({ state: "detached" });
  const afterInvalidOutside = await api("GET", `/issues/${issue.key}`);
  ok(
    patchedDates.length === 0 && afterInvalidOutside.due_date === "2028-12-25",
    `${tag}: clicking outside with invalid year 0002 discarded draft (sent=${JSON.stringify(patchedDates)}, saved=${afterInvalidOutside.due_date})`,
  );

  // Backspacing only the year segment and pressing Enter shows an error instead of clearing;
  // finishing with 2029 then saves cleanly.
  patchedDates.length = 0;
  await openDuePicker(page);
  await input.waitFor();
  await input.focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("Backspace");
  await page.keyboard.press("Enter");
  ok(await input.isVisible(), `${tag}: submitting cleared year segment keeps popover open`);
  await page.locator("[data-popover]").getByText("Enter a valid date.").waitFor();
  ok(patchedDates.length === 0, `${tag}: submitting incomplete date sends no PATCH`);
  await input.focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.type("2029");
  const save4 = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await page.keyboard.press("Enter");
  await save4;
  await input.waitFor({ state: "detached" });
  const afterBackspaceFix = await api("GET", `/issues/${issue.key}`);
  ok(
    afterBackspaceFix.due_date === "2029-12-25",
    `${tag}: re-entering year after Backspace saved due_date=2029-12-25 (got ${afterBackspaceFix.due_date})`,
  );

  // On desktop, toggling the anchor button while open commits a valid edit cleanly.
  if (desktop) {
    patchedDates.length = 0;
    await openDuePicker(page);
    await input.waitFor();
    await page.keyboard.press("ArrowRight");
    await page.keyboard.press("ArrowRight");
    await page.keyboard.type("2030");
    const saveToggle = page.waitForResponse(
      (r) =>
        r.request().method() === "PATCH" &&
        r.url().includes(`/api/v1/issues/${issue.key}`) &&
        r.ok(),
    );
    await openDuePicker(page);
    await saveToggle;
    await input.waitFor({ state: "detached" });
    const afterToggle = await api("GET", `/issues/${issue.key}`);
    ok(
      afterToggle.due_date === "2030-12-25",
      `${tag}: toggling anchor committed due_date=2030-12-25 (got ${afterToggle.due_date})`,
    );
  }

  // 5. Clear button clears the due date cleanly.
  await openDuePicker(page);
  await input.waitFor();
  const clearResp = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await page.locator("[data-popover]").getByRole("button", { name: "Clear" }).click();
  await clearResp;
  await input.waitFor({ state: "detached" });
  const afterClear = await api("GET", `/issues/${issue.key}`);
  ok(afterClear.due_date === null, `${tag}: Clear removed due_date (got ${afterClear.due_date})`);

  // 6. Quick preset ("Tomorrow") still saves immediately and closes.
  await openDuePicker(page);
  await input.waitFor();
  const quickResp = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await page.locator("[data-popover]").getByRole("button", { name: /Tomorrow/ }).click();
  await quickResp;
  await input.waitFor({ state: "detached" });
  const afterQuick = await api("GET", `/issues/${issue.key}`);
  ok(
    typeof afterQuick.due_date === "string" && /^\d{4}-\d{2}-\d{2}$/.test(afterQuick.due_date),
    `${tag}: Tomorrow preset saved valid due_date (${afterQuick.due_date})`,
  );

  // 7. Clearing all 3 date segments with Backspace + outside-click clears the due date.
  await openDuePicker(page);
  await input.waitFor();
  await input.focus();
  await page.keyboard.press("Backspace");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("Backspace");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("Backspace");
  const clearOutsideResp = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await clickOutside(page, desktop);
  await clearOutsideResp;
  await input.waitFor({ state: "detached" });
  const afterOutsideClear = await api("GET", `/issues/${issue.key}`);
  ok(
    afterOutsideClear.due_date === null,
    `${tag}: clearing all segments + outside-click cleared due_date (got ${afterOutsideClear.due_date})`,
  );

  // 8. Re-set via Tomorrow, then clear all 3 segments + Enter.
  await openDuePicker(page);
  await input.waitFor();
  const quickResp2 = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await page.locator("[data-popover]").getByRole("button", { name: /Tomorrow/ }).click();
  await quickResp2;
  await input.waitFor({ state: "detached" });

  await openDuePicker(page);
  await input.waitFor();
  await input.focus();
  await page.keyboard.press("Backspace");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("Backspace");
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("Backspace");
  const clearKeyResp = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${issue.key}`) &&
      r.ok(),
  );
  await page.keyboard.press("Enter");
  await clearKeyResp;
  await input.waitFor({ state: "detached" });
  const afterKeyClear = await api("GET", `/issues/${issue.key}`);
  ok(
    afterKeyClear.due_date === null,
    `${tag}: clearing all segments + Enter cleared due_date (got ${afterKeyClear.due_date})`,
  );

  // 9. CreateIssue dialog's DatePicker: Enter commits the date without closing/submitting the dialog.
  await page.keyboard.press("c");
  const dialog = page.getByRole("dialog");
  await dialog.waitFor();
  await dialog.getByLabel("Issue title").fill("Draft with manual due date");
  await dialog.locator('button[title="Due"]').click();
  await input.waitFor();
  if (!desktop) await input.focus();
  await page.keyboard.type("06152026");
  ok((await input.inputValue()) === "2026-06-15", `${tag}: CreateIssue DatePicker typed 2026-06-15`);
  await page.keyboard.press("Enter");
  await input.waitFor({ state: "detached" });
  ok(await dialog.isVisible(), `${tag}: CreateIssue dialog stays open after DatePicker Enter`);
  const pillText = (await dialog.locator('button[title="Due"]').textContent())?.trim() ?? "";
  ok(/Jun 15/.test(pillText), `${tag}: CreateIssue Due pill shows Jun 15 (got ${pillText})`);
  await page.keyboard.press("Escape");

  await ctx.close();
}

for (const [width, scheme] of looks(
  [
    [1440, "dark"],
    [390, "light"],
  ],
  [0, 1],
)) {
  await run(width, scheme);
}

await browser.close();
if (errors.length) {
  console.error(`\n${errors.length} failure(s):\n- ${errors.join("\n- ")}`);
  process.exit(1);
}
console.log("\nALL PASS");
