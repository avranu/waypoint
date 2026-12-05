// Goal and link picker readability (WP-835): goal-linking dropdowns match the
// roomy width of related-task pickers, wrap long sentence titles so nothing is
// truncated or vertically clipped, fill their popover with no dead horizontal
// gap, and stay within the viewport at desktop and phone widths. Also statically
// scans web/src so future Picker usages inside Popovers or Dialogs don't
// reintroduce narrow width mismatches or missing wide/wrap props.
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const here = path.dirname(fileURLToPath(import.meta.url));
const webSrc = path.join(here, "..", "web", "src");

const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

function walkTsx(dir) {
  const outFiles = [];
  for (const ent of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, ent.name);
    if (ent.isDirectory()) outFiles.push(...walkTsx(p));
    else if (ent.name.endsWith(".tsx")) outFiles.push(p);
  }
  return outFiles;
}

/**
 * Finds the closing `>` of a JSX opening tag starting right after `<TagName`,
 * respecting string literals, JS expressions `{...}` and line/block comments.
 */
function findTagEnd(src, start) {
  let i = start;
  let depth = 0;
  let quote = null;
  let inLineComment = false;
  let inBlockComment = false;
  while (i < src.length) {
    const ch = src[i];
    const next = src[i + 1];
    if (inLineComment) {
      if (ch === "\n") inLineComment = false;
    } else if (inBlockComment) {
      if (ch === "*" && next === "/") {
        inBlockComment = false;
        i++;
      }
    } else if (quote) {
      if (ch === "\\" && quote !== "`") i++;
      else if (ch === quote) quote = null;
    } else if (depth > 0 && ch === "/" && next === "/") {
      inLineComment = true;
      i++;
    } else if (depth > 0 && ch === "/" && next === "*") {
      inBlockComment = true;
      i++;
    } else if (ch === '"' || ch === "'" || ch === "`") {
      quote = ch;
    } else if (ch === "{") {
      depth++;
    } else if (ch === "}") {
      depth--;
    } else if (ch === ">" && depth === 0) {
      return i;
    }
    i++;
  }
  return -1;
}

/** Extracts top-level prop names (and literal numeric values) from a JSX tag's attribute string. */
function parseTopLevelProps(attrStr) {
  const props = new Map();
  let i = 0;
  while (i < attrStr.length) {
    while (i < attrStr.length && /[\s/]/.test(attrStr[i])) i++;
    if (i >= attrStr.length) break;
    if (attrStr[i] === "{") {
      // Spread `{...rest}`: skip balanced braces.
      let depth = 1;
      i++;
      while (i < attrStr.length && depth > 0) {
        if (attrStr[i] === "{") depth++;
        else if (attrStr[i] === "}") depth--;
        i++;
      }
      continue;
    }
    const nameMatch = /^[A-Za-z_][A-Za-z0-9_-]*/.exec(attrStr.slice(i));
    if (!nameMatch) {
      i++;
      continue;
    }
    const name = nameMatch[0];
    i += name.length;
    while (i < attrStr.length && /\s/.test(attrStr[i])) i++;
    if (attrStr[i] !== "=") {
      props.set(name, true);
      continue;
    }
    i++;
    while (i < attrStr.length && /\s/.test(attrStr[i])) i++;
    if (attrStr[i] === '"' || attrStr[i] === "'") {
      const q = attrStr[i++];
      const s = i;
      while (i < attrStr.length && attrStr[i] !== q) {
        if (attrStr[i] === "\\") i++;
        i++;
      }
      props.set(name, attrStr.slice(s, i));
      i++;
    } else if (attrStr[i] === "{") {
      let depth = 1;
      const s = ++i;
      let quote = null;
      while (i < attrStr.length && depth > 0) {
        const ch = attrStr[i];
        if (quote) {
          if (ch === "\\" && quote !== "`") i++;
          else if (ch === quote) quote = null;
        } else if (ch === '"' || ch === "'" || ch === "`") {
          quote = ch;
        } else if (ch === "{") {
          depth++;
        } else if (ch === "}") {
          depth--;
        }
        i++;
      }
      props.set(name, attrStr.slice(s, i - 1).trim());
    }
  }
  return props;
}

function findTagBlocks(src, tagName) {
  const blocks = [];
  const openRe = new RegExp(`<${tagName}\\b`, "g");
  for (const m of src.matchAll(openRe)) {
    const end = findTagEnd(src, m.index + m[0].length);
    if (end < 0) continue;
    const attrStr = src.slice(m.index + m[0].length, end);
    const props = parseTopLevelProps(attrStr);
    const selfClosing = attrStr.trimEnd().endsWith("/");
    let body = "";
    if (!selfClosing) {
      const closeIdx = src.indexOf(`</${tagName}>`, end + 1);
      if (closeIdx >= 0) body = src.slice(end + 1, closeIdx);
    }
    blocks.push({ props, body });
  }
  return blocks;
}

// Static regression guard over every .tsx file in web/src:
// 1. No <Popover width={N}> (with N < 440) wraps a <Picker wide>.
// 2. Every <Picker> inside a <Dialog> sets fullWidth or wide (no sm:w-64 dead gap).
// 3. Goal pickers and long-title parent/move pickers set wide + wrap with no cramped Popover width.
for (const file of walkTsx(webSrc)) {
  const rel = path.relative(webSrc, file);
  const src = fs.readFileSync(file, "utf8");
  for (const pop of findTagBlocks(src, "Popover")) {
    const pickers = findTagBlocks(pop.body, "Picker");
    const wVal = pop.props.get("width");
    const wNum = typeof wVal === "string" && /^\d+$/.test(wVal) ? Number(wVal) : null;
    for (const p of pickers) {
      if (wNum !== null && wNum < 440 && p.props.has("wide")) {
        fail(`source guard: ${rel} wraps <Picker wide> in narrow <Popover width={${wNum}}>`);
      }
    }
  }
  for (const dlg of findTagBlocks(src, "Dialog")) {
    // Strip <Popover>...</Popover> subtrees so we only flag bare <Picker>s laid out directly inside a <Dialog>.
    const directBody = dlg.body.replace(/<Popover\b[\s\S]*?<\/Popover>/g, "");
    for (const p of findTagBlocks(directBody, "Picker")) {
      if (!p.props.has("fullWidth") && !p.props.has("wide")) {
        fail(`source guard: ${rel} renders <Picker> directly inside <Dialog> without fullWidth or wide`);
      }
    }
  }
}

for (const rel of ["components/goals.tsx", "components/goals/actions.tsx"]) {
  const src = fs.readFileSync(path.join(webSrc, rel), "utf8");
  const pop = findTagBlocks(src, "Popover").find((b) => findTagBlocks(b.body, "Picker").length > 0);
  const picker = pop ? findTagBlocks(pop.body, "Picker")[0] : null;
  ok(
    !!pop &&
      !pop.props.has("width") &&
      !!picker &&
      picker.props.has("wide") &&
      picker.props.has("wrap"),
    `source guard: ${rel} renders <Picker wide wrap> without a cramped Popover width`,
  );
}
for (const [rel, placeholder] of [
  ["pages/Design.tsx", "Put it under…"],
  ["pages/Pages.tsx", "Move to…"],
]) {
  const src = fs.readFileSync(path.join(webSrc, rel), "utf8");
  const picker = findTagBlocks(src, "Picker").find(
    (p) => p.props.get("placeholder") === placeholder,
  );
  ok(
    !!picker && picker.props.has("wide") && picker.props.has("wrap"),
    `source guard: ${rel} (${placeholder}) renders <Picker wide wrap>`,
  );
}

/**
 * Checks geometric readability invariants on the currently open popover picker:
 * - fits inside the viewport with no page horizontal overflow
 * - listbox fills the popover's inner width (no dead right-hand gap)
 * - no horizontal overflow inside the popover
 * - on desktop, meets minDesktopWidth for long-title pickers
 * - when expectWrap is true:
 *   - zero horizontal truncation on every label
 *   - zero vertical clipping (label stays inside its option box)
 *   - adjacent option rows do not vertically overlap
 *   - at least one long option actually wraps onto 2+ lines
 */
async function assertReadablePicker(
  page,
  tag,
  name,
  { expectWrap = false, minDesktopWidth = 440 } = {},
) {
  const metrics = await page.evaluate(
    ({ expectWrap }) => {
      const popovers = [...document.querySelectorAll("[data-popover]")].filter((el) =>
        el.querySelector('[role="listbox"]'),
      );
      const pop = popovers.at(-1);
      if (!pop) return { error: "no open picker popover found" };
      const list = pop.querySelector('[role="listbox"]');
      if (!list) return { error: "no listbox inside popover" };
      const pr = pop.getBoundingClientRect();
      const lr = list.getBoundingClientRect();
      const cs = getComputedStyle(pop);
      const padX = parseFloat(cs.paddingLeft) + parseFloat(cs.paddingRight);
      const borderX = parseFloat(cs.borderLeftWidth) + parseFloat(cs.borderRightWidth);
      const innerWidth = pr.width - padX - borderX;
      const optEls = [...list.querySelectorAll('[role="option"]')];
      const rects = optEls.map((el) => el.getBoundingClientRect());
      let rowOverlap = null;
      for (let i = 1; i < rects.length; i++) {
        if (rects[i].top < rects[i - 1].bottom - 1) {
          rowOverlap = `row ${i} top=${Math.round(rects[i].top)} < prev bottom=${Math.round(rects[i - 1].bottom)}`;
          break;
        }
      }
      const options = optEls.map((opt, idx) => {
        const spans = [...opt.querySelectorAll("span")].filter(
          (s) => !s.querySelector("svg") && (s.textContent ?? "").trim().length > 0,
        );
        const label = spans[0] ?? opt;
        const optR = rects[idx];
        const labR = label.getBoundingClientRect();
        const lh = parseFloat(getComputedStyle(label).lineHeight) || 18;
        return {
          text: (opt.textContent ?? "").trim(),
          scrollWidth: label.scrollWidth,
          clientWidth: label.clientWidth,
          truncated: expectWrap ? label.scrollWidth > label.clientWidth + 1 : false,
          clippedY: label.scrollHeight > label.clientHeight + 1,
          overflowsRow: labR.bottom > optR.bottom + 1 || labR.top < optR.top - 1,
          wrappedLines: labR.height > lh * 1.4,
        };
      });
      return {
        vw: window.innerWidth,
        pageOverflow: document.documentElement.scrollWidth > window.innerWidth,
        popLeft: pr.left,
        popRight: pr.right,
        popWidth: pr.width,
        popScrollOverflow: pop.scrollWidth > pop.clientWidth + 1,
        gapX: innerWidth - lr.width,
        rowOverlap,
        options,
      };
    },
    { expectWrap },
  );
  if (metrics.error) {
    fail(`${tag} ${name}: ${metrics.error}`);
    return;
  }
  ok(!metrics.pageOverflow, `${tag} ${name}: no sideways page scroll`);
  ok(
    metrics.popLeft >= -1 && metrics.popRight <= metrics.vw + 1,
    `${tag} ${name}: popover fits viewport (${Math.round(metrics.popLeft)}..${Math.round(metrics.popRight)} in ${metrics.vw})`,
  );
  ok(!metrics.popScrollOverflow, `${tag} ${name}: no horizontal scroll inside popover`);
  ok(
    metrics.gapX <= 4,
    `${tag} ${name}: listbox fills popover width (gap=${metrics.gapX.toFixed(1)}px)`,
  );
  ok(!metrics.rowOverlap, `${tag} ${name}: option rows do not overlap (${metrics.rowOverlap ?? "ok"})`);
  if (metrics.vw >= 768) {
    ok(
      metrics.popWidth >= minDesktopWidth,
      `${tag} ${name}: desktop width ${Math.round(metrics.popWidth)}px >= ${minDesktopWidth}px`,
    );
  }
  if (expectWrap) {
    ok(metrics.options.length > 0, `${tag} ${name}: has options to check`);
    const bad = metrics.options.filter((o) => o.truncated || o.clippedY || o.overflowsRow);
    ok(
      bad.length === 0,
      `${tag} ${name}: long labels wrap without truncation or row overflow (${bad.map((b) => `"${b.text.slice(0, 30)}"`).join(", ")})`,
    );
    ok(
      metrics.options.some((o) => o.wrappedLines),
      `${tag} ${name}: at least one long option actually wraps onto 2+ lines`,
    );
  }
}

const LONG_GOALS = [
  "I want to make maximal use of my AI subscriptions without wasting rate limits on low-value work",
  "I can easily find relevant tasks, goals, and project history using only Waypoint",
  "Organizing and relating issues, design notes, and pull requests is effortless and automatic",
];

const browser = await chromium.launch();
let idx = 0;

for (const [width, scheme] of looks(
  [
    [1440, "dark"],
    [390, "light"],
  ],
  [0, 1],
)) {
  const tag = `${width}/${scheme}`;
  const KEY = `PKR${"ABCD"[idx++]}`;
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

  await api("POST", "/projects", { name: `Picker Readability ${tag}`, key: KEY });
  for (const title of LONG_GOALS) {
    await api("POST", "/design", { title, kind: "goal", project: KEY });
  }
  const topTask = await api("POST", "/issues", {
    project: KEY,
    title: "Parent epic for dropdown readability verification",
  });
  const untracedA = await api("POST", "/issues", {
    project: KEY,
    title: "Ensure goal-linking dropdowns never clip long outcome sentences",
  });
  const untracedB = await api("POST", "/issues", {
    project: KEY,
    title: "Audit sidebar and picker widths across viewports",
    parent: topTask.key,
  });
  const doc = await api("POST", "/pages", {
    title: "Long-title linking notes",
    project: KEY,
    body: "Notes for testing LinkPicker.",
  });

  // 1. Goals tab: GoalPicker ("Link to a goal…" / "Other goal…")
  await page.goto(`${base}/p/${KEY}/goals`);
  const untracedSection = page.locator("#goals-untraced");
  const rowA = untracedSection.locator("li", { hasText: untracedA.title });
  await rowA.waitFor();
  await rowA.getByRole("button", { name: /Link to a goal|Other goal/ }).click();
  await page.getByRole("option", { name: LONG_GOALS[0], exact: true }).waitFor();
  await assertReadablePicker(page, tag, "Goals tab GoalPicker", { expectWrap: true });
  await page.screenshot({ path: `${out}/goals-picker-${width}-${scheme}.png` });
  await page.getByRole("option", { name: LONG_GOALS[0], exact: true }).click();
  await rowA.waitFor({ state: "detached" });
  ok(true, `${tag} Goals tab GoalPicker linked long-titled goal`);

  // 2. Issue detail: GoalPick ("Link to a goal…")
  await page.goto(`${base}/issue/${untracedB.key}`);
  const trace = page.locator("[data-testid=goal-trace] >> visible=true");
  await trace.getByRole("button", { name: "Link to a goal…" }).click();
  await page.getByRole("option", { name: LONG_GOALS[1], exact: true }).waitFor();
  await assertReadablePicker(page, tag, "Issue detail GoalPick", { expectWrap: true });
  await page.screenshot({ path: `${out}/issue-goal-pick-${width}-${scheme}.png` });
  await page.getByRole("option", { name: LONG_GOALS[1], exact: true }).click();
  await trace.getByText(LONG_GOALS[1]).waitFor();
  ok(true, `${tag} Issue detail GoalPick linked long-titled goal`);

  // 3. Issue detail: ParentPicker (confirm existing wide picker still meets invariants)
  await page.locator(`button:has-text("${topTask.title}"):visible`).first().click();
  const parentBox = page.getByPlaceholder("Search for a parent…");
  await parentBox.waitFor();
  await parentBox.fill(untracedA.key);
  await page.getByRole("option", { name: new RegExp(untracedA.key) }).first().waitFor();
  await assertReadablePicker(page, tag, "Issue detail ParentPicker", { expectWrap: false });
  await page.keyboard.press("Escape");

  // 4. Page detail: LinkPicker (widened to match Picker wide)
  await page.goto(`${base}/pages/${doc.id}`);
  await page.getByRole("button", { name: "Add a link" }).click();
  const linkBox = page.getByRole("combobox", { name: "Find something to link" });
  await linkBox.waitFor();
  await linkBox.fill(untracedA.key);
  await page.getByRole("option", { name: new RegExp(untracedA.key) }).first().waitFor();
  await assertReadablePicker(page, tag, "Page LinkPicker", { expectWrap: false });
  await page.keyboard.press("Escape");

  await ctx.close();
}

await browser.close();
console.log(errors.length ? `${errors.length} problem(s)` : "all good");
process.exit(errors.length ? 1 : 0);
