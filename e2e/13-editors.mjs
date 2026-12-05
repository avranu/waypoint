// The automation editor as a sentence ("When [trigger] …, only if …, then
// [action] …") and the workflow step agent picker: one automation per
// trigger family built through the UI, reopened and saved again unchanged;
// each agent choice, including a specific spec, round-trips.
// Run after 01-signup-flow (user robin, project WAYP).
import { chromium } from "playwright";
import fs from "node:fs";
import assert from "node:assert";
import { looks } from "./looks.mjs";
const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const same = (a, b, m) => {
  try {
    assert.deepStrictEqual(a, b);
    ok(true, m);
  } catch {
    fail(`${m}: got ${JSON.stringify(a)}, want ${JSON.stringify(b)}`);
  }
};
const browser = await chromium.launch();
const H = { "X-Waypoint-Client": "web" };

async function run(width, scheme) {
  const tag = `${width}/${scheme}`;
  const ctx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
  });
  const page = await ctx.newPage();
  page.setDefaultTimeout(10000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on(
    "console",
    (m) =>
      m.type() === "error" && fail(`${tag} console: ${m.text().slice(0, 300)}`),
  );
  const api = (m, p, d) =>
    page.request
      .fetch(base + "/api/v1" + p, { method: m, headers: H, data: d })
      .then((r) => (r.status() === 204 ? null : r.json()));
  const shot = (name) =>
    page.screenshot({ path: `${out}/${name}-${width}-${scheme}.png` });
  const dialog = page.getByRole("dialog");
  const choose = async (name, option) => {
    await dialog.getByRole("combobox", { name, exact: true }).click();
    await page.getByRole("option", { name: option, exact: true }).click();
  };
  const combo = (name) =>
    dialog.getByRole("combobox", { name, exact: true }).innerText();

  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");

  const addAction = async (first, label) => {
    await dialog
      .getByRole("button", { name: first ? "choose an action" : "and then…" })
      .click();
    await page.getByPlaceholder("Find an action…").fill(label);
    await page
      .locator("[data-popover] button")
      .filter({ has: page.getByText(label, { exact: true }) })
      .first()
      .click();
  };
  const cases = [
    {
      family: "Issues",
      verbs: ["move its parent to", "assign it to"],
      build: async () => {
        await choose("Trigger", "the status changes");
        await choose("To status", "any done status");
        await dialog.getByRole("button", { name: "Only if…" }).click();
        await dialog.getByLabel("Condition", { exact: true }).fill("type:bug");
        await addAction(true, "Move parent to status");
        await choose("Status", "In Progress");
        await addAction(false, "Assign");
        await choose("Who", "the reporter");
      },
      want: {
        trigger: { event: "status_changed", to: "done" },
        if: "type:bug",
        actions: [
          { type: "set_parent_status", status: "In Progress" },
          { type: "assign", user: "reporter" },
        ],
      },
      check: async () =>
        (await combo("To status")) === "any done status" &&
        (await dialog.getByLabel("Condition", { exact: true }).inputValue()) === "type:bug" &&
        (await combo("Who")) === "the reporter",
    },
    {
      family: "Time",
      verbs: ["create an issue"],
      build: async () => {
        await choose("Trigger", "on a schedule");
        await choose("Repeat", "every week");
        await choose("Weekday", "Friday");
        await dialog.getByLabel("Time", { exact: true }).fill("08:30");
        await addAction(true, "Create an issue");
        await dialog.getByLabel("Title", { exact: true }).fill("Weekly review");
        await dialog.getByRole("button", { name: "More options" }).first().click();
        await dialog.getByLabel("Tags", { exact: true }).fill("planning, weekly");
      },
      want: {
        trigger: { event: "schedule", every: "week", at: "08:30", weekday: 5 },
        actions: [
          {
            type: "create_issue",
            title: "Weekly review",
            labels: ["planning", "weekly"],
          },
        ],
      },
      check: async () =>
        (await combo("Weekday")) === "Friday" &&
        (await dialog.getByLabel("Title", { exact: true }).inputValue()) === "Weekly review",
    },
    {
      family: "Code",
      verbs: ["add a comment", "set"],
      build: async () => {
        await choose("Trigger", "a linked pull request is merged");
        await addAction(true, "Add a comment");
        await dialog.getByLabel("Comment", { exact: true }).fill("Merged, thanks!");
        await addAction(false, "Set a field");
        await choose("Field", "due date");
        await dialog.getByLabel("Value", { exact: true }).fill("+3d");
      },
      want: {
        trigger: { event: "pr_merged" },
        actions: [
          { type: "comment", message: "Merged, thanks!" },
          { type: "set_field", field: "due_date", value: "+3d" },
        ],
      },
      check: async () =>
        (await combo("Trigger")) === "a linked pull request is merged" &&
        (await dialog.getByLabel("Value", { exact: true }).inputValue()) === "+3d",
    },
    {
      family: "Sprints",
      verbs: ["notify", "add the tag"],
      build: async () => {
        await choose("Trigger", "a sprint starts");
        await addAction(true, "Send a notification");
        await choose("Who", "the watchers");
        await addAction(false, "Add tag");
        await dialog.getByLabel("Tag", { exact: true }).fill("sprint-start");
      },
      want: {
        trigger: { event: "sprint_started" },
        actions: [
          { type: "notify", user: "watchers" },
          { type: "add_label", value: "sprint-start" },
        ],
      },
      check: async () => (await combo("Who")) === "the watchers",
    },
    {
      family: "Parallel",
      verbs: ["run these steps in parallel", "add a comment", "add the tag"],
      build: async () => {
        await choose("Trigger", "a linked pull request is merged");
        // Positive control: top-level picker offers Repeat steps before we check its absence inside parallel.
        await dialog.getByRole("button", { name: "choose an action" }).click();
        await page.getByPlaceholder("Find an action…").fill("repeat");
        ok(
          (await page
            .locator("[data-popover] button")
            .filter({ has: page.getByText("Repeat steps", { exact: true }) })
            .count()) === 1,
          `${tag} Parallel: top-level picker offers Repeat steps`,
        );
        await page.getByPlaceholder("Find an action…").fill("Run in parallel");
        await page
          .locator("[data-popover] button")
          .filter({ has: page.getByText("Run in parallel", { exact: true }) })
          .first()
          .click();
        // Attempting to submit an empty parallel block shows its validation error and blocks save (WP-2103 / 2382.36).
        await dialog.getByRole("button", { name: "Create" }).click();
        await dialog.getByText("Add the steps to run in parallel").waitFor();
        ok(
          await dialog.isVisible(),
          `${tag} Parallel: empty parallel block blocks Create`,
        );
        // Nested action picker: verify popover is rendered with a valid leaf action
        // before asserting nested parallel and repeat blocks are absent (2840.9).
        const nestedAddFirst = dialog.getByRole("button", {
          name: "choose an action",
        });
        await nestedAddFirst.click();
        await page
          .locator("[data-popover] button")
          .filter({ has: page.getByText("Add a comment", { exact: true }) })
          .first()
          .waitFor();
        await page.getByPlaceholder("Find an action…").fill("parallel");
        ok(
          (await page
            .locator("[data-popover] button")
            .filter({ has: page.getByText("Run in parallel", { exact: true }) })
            .count()) === 0,
          `${tag} Parallel: nested Run in parallel is not offered`,
        );
        await page.getByPlaceholder("Find an action…").fill("repeat");
        ok(
          (await page
            .locator("[data-popover] button")
            .filter({ has: page.getByText("Repeat steps", { exact: true }) })
            .count()) === 0,
          `${tag} Parallel: nested Repeat steps is not offered`,
        );
        // Pick first branch inside the parallel block.
        await page.getByPlaceholder("Find an action…").fill("Add a comment");
        await page
          .locator("[data-popover] button")
          .filter({ has: page.getByText("Add a comment", { exact: true }) })
          .first()
          .click();
        await dialog
          .getByLabel("Comment", { exact: true })
          .fill("Parallel branch comment");
        // Pick second branch inside the parallel block (the nested "and then…" button).
        await dialog
          .getByRole("button", { name: "and then…" })
          .first()
          .click();
        await page.getByPlaceholder("Find an action…").fill("Add tag");
        await page
          .locator("[data-popover] button")
          .filter({ has: page.getByText("Add tag", { exact: true }) })
          .first()
          .click();
        await dialog.getByLabel("Tag", { exact: true }).fill("parallel-ok");
      },
      want: {
        trigger: { event: "pr_merged" },
        actions: [
          {
            type: "parallel",
            max_concurrency: 4,
            steps: [
              { type: "comment", message: "Parallel branch comment" },
              { type: "add_label", value: "parallel-ok" },
            ],
          },
        ],
      },
      check: async () =>
        (await dialog.getByLabel("Comment", { exact: true }).inputValue()) ===
          "Parallel branch comment" &&
        (await dialog.getByLabel("Tag", { exact: true }).inputValue()) ===
          "parallel-ok",
    },
  ];
  for (const c of cases) {
    const name = `e2e ${c.family} ${tag}`;
    await page.goto(base + "/p/WAYP/settings?tab=automations");
    await page.getByRole("button", { name: "New automation" }).click();
    await dialog.getByRole("textbox", { name: "Name" }).fill(name);
    await c.build();
    if (c.family === "Issues") await shot("automation-issues");
    if (c.family === "Time") await shot("automation-time");
    await dialog.getByRole("button", { name: "Create" }).click();
    await dialog.waitFor({ state: "hidden" });
    const find = async () =>
      (await api("GET", "/projects/WAYP/automations")).find(
        (a) => a.name === name,
      );
    const a = await find();
    same(a?.rule, c.want, `${tag} ${c.family}: saved as built`);
    await page.getByRole("button", { name, exact: true }).click();
    await dialog.waitFor();
    ok(await c.check(), `${tag} ${c.family}: reopens with its values`);
    same(
      await dialog
        .getByRole("combobox", { name: "Action", exact: true })
        .allInnerTexts(),
      c.verbs,
      `${tag} ${c.family}: actions read as a sentence`,
    );
    await dialog.getByRole("button", { name: "Save" }).click();
    await dialog.waitFor({ state: "hidden" });
    same((await find())?.rule, c.want, `${tag} ${c.family}: round-trips`);
    if (a) await api("DELETE", `/automations/${a.id}`);
  }

  // Directly exercise automation-draft.ts stepProblem's if (nested) guards for both
  // parallel (:366) and repeat (:362) by loading a nested-block automation into the
  // editor and verifying client-side validation displays both messages and blocks Save
  // (WP-2103 / 2382.36, Audit #2841.1).
  {
    const nestedName = `e2e NestedBlock ${tag}`;
    let nestedSaveCalls = 0;
    const listURL = "**/api/v1/projects/WAYP/automations";
    const patchURL = "**/api/v1/automations/999999";
    const listHandler = async (route) => {
      if (route.request().method() !== "GET") return route.continue();
      const resp = await route.fetch();
      const body = await resp.json();
      body.push({
        id: 999999,
        project_id: 1,
        name: nestedName,
        enabled: true,
        run_count: 0,
        last_run_at: null,
        last_error: "",
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
        rule: {
          trigger: { event: "pr_merged" },
          actions: [
            {
              type: "parallel",
              max_concurrency: 4,
              steps: [
                {
                  type: "parallel",
                  max_concurrency: 4,
                  steps: [{ type: "comment", message: "inner parallel" }],
                },
                {
                  type: "repeat",
                  max: 2,
                  steps: [{ type: "comment", message: "inner repeat" }],
                },
              ],
            },
          ],
        },
      });
      await route.fulfill({ response: resp, json: body });
    };
    const patchHandler = async (route) => {
      nestedSaveCalls++;
      await route.abort();
    };
    await page.route(listURL, listHandler);
    await page.route(patchURL, patchHandler);
    try {
      await page.goto(base + "/p/WAYP/settings?tab=automations");
      await page.getByRole("button", { name: nestedName, exact: true }).click();
      await dialog.waitFor();
      await dialog.getByRole("button", { name: "Save" }).click();
      await dialog
        .getByText(
          "A parallel block can\u2019t be nested inside another repeat or parallel block",
        )
        .waitFor();
      await dialog
        .getByText(
          "A repeat can\u2019t be nested inside another repeat or parallel block",
        )
        .waitFor();
      ok(
        (await dialog.isVisible()) && nestedSaveCalls === 0,
        `${tag} NestedBlock: stepProblem rejects nested parallel and repeat and blocks Save`,
      );
      await dialog.getByRole("button", { name: "Cancel" }).click();
      await dialog.waitFor({ state: "hidden" });
    } finally {
      await page.unroute(listURL, listHandler);
      await page.unroute(patchURL, patchHandler);
    }
  }

  await page.goto(base + "/p/WAYP/settings?tab=workflows");
  await page.getByRole("button", { name: "New workflow" }).click();
  const wfName = `Agents ${tag}`;
  await dialog.getByRole("textbox", { name: "Name", exact: true }).fill(wfName);
  await dialog.getByRole("button", { name: "Add step" }).click();
  await dialog.getByRole("button", { name: "Add step" }).click();
  const steps = ["Plan", "Review", "Fix", "Polish"];
  for (const [i, s] of steps.entries())
    await dialog.getByLabel(`Step ${i + 1} name`).fill(s);
  await choose("Step 2 agent", "A different agent than before");
  await choose("Step 3 agent", "The same agent as before");
  await choose("Step 4 agent", "Specific agents…");
  const spec = dialog.getByLabel("Step 4 agent spec");
  ok((await spec.inputValue()) === "any", `${tag} specific starts at "any"`);
  await spec.fill("");
  ok(await spec.isVisible(), `${tag} emptying the spec keeps the field open`);
  await spec.fill("haiku 5.5");
  await shot("workflow-agents");
  await dialog.getByRole("button", { name: "Save workflow" }).click();
  await dialog.waitFor({ state: "hidden" });
  const wfFind = async () =>
    (await api("GET", "/workflows?project=WAYP")).find(
      (w) => w.name === wfName,
    );
  const wf = await wfFind();
  const agents = (w) => w?.steps.map((s) => s.agent ?? "");
  same(agents(wf), ["", "different", "same", "haiku 5.5"], `${tag} agents saved`);
  await page.getByRole("button", { name: `Edit ${wfName}` }).click();
  await dialog.waitFor();
  ok(
    (await combo("Step 1 agent")) === "Issue's agent" &&
      (await combo("Step 2 agent")) === "A different agent than before" &&
      (await combo("Step 3 agent")) === "The same agent as before" &&
      (await combo("Step 4 agent")) === "Specific agents…" &&
      (await dialog.getByLabel("Step 4 agent spec").inputValue()) ===
        "haiku 5.5",
    `${tag} agents reopen as saved`,
  );
  const noScroll = await page.evaluate(
    () => document.documentElement.scrollWidth <= window.innerWidth,
  );
  ok(noScroll, `${tag} no sideways scroll`);
  await dialog.getByRole("button", { name: "Save workflow" }).click();
  await dialog.waitFor({ state: "hidden" });
  same(
    agents(await wfFind()),
    ["", "different", "same", "haiku 5.5"],
    `${tag} agents round-trip`,
  );
  if (wf) await api("DELETE", `/workflows/${wf.id}`);
  await ctx.close();
}

for (const [w, s] of looks([
  [1440, "light"],
  [1440, "dark"],
  [390, "light"],
  [390, "dark"],
]))
  try {
    await run(w, s);
  } catch (e) {
    fail(`${w}/${s}: ${e.message.split("\n").slice(0, 3).join(" ")}`);
  }
await browser.close();
console.log(errors.length ? `${errors.length} problem(s)` : "all good");
process.exit(errors.length ? 1 : 0);
