// The Discover repositories picker lists the repos a deleted project left
// ignored, marked, after the offered ones, and "Offer again" offers one, whose
// ignore is cleared when the picker is confirmed. A fake GitHub lists the repos.
// Run after 01-signup-flow (user robin, an admin).
import { chromium } from "playwright";
import fs from "node:fs";
import http from "node:http";
import { looks } from "./looks.mjs";
const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };

const fake = (names) => {
  let n = 0;
  let failList = false;
  const srv = http.createServer((req, res) => {
    if (failList) {
      res.writeHead(401, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ message: "bad credentials" }));
      return;
    }
    res.writeHead(200, { "Content-Type": "application/json" });
    const page = new URL(req.url, "http://x").searchParams.get("page");
    const body =
      req.url.startsWith("/api/v3/user/repos") && page === "1"
        ? names.map((full_name) => ({
            id: ++n,
            full_name,
            owner: { login: full_name.split("/")[0], type: "User" },
          }))
        : [];
    res.end(JSON.stringify(body));
  });
  return new Promise((r) =>
    srv.listen(0, "127.0.0.1", () =>
      r({ srv, setFail: (v) => (failList = v) }),
    ),
  );
};

const browser = await chromium.launch();
for (const [width, scheme] of looks(
  [
    [1280, "light"],
    [390, "dark"],
  ],
  [0, 1],
)) {
  const tag = `${width}${scheme[0]}`;
  const { srv, setFail } = await fake([
    `kept/${tag}-a`,
    `kept/${tag}-b`,
    `gone/${tag}-old`,
  ]);
  const ctx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
  });
  const page = await ctx.newPage();
  page.setDefaultTimeout(10000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  const api = (m, p, d) =>
    page.request
      .fetch(base + "/api/v1" + p, { method: m, headers: H, data: d })
      .then((r) => (r.status() === 204 ? null : r.json()));
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");

  const name = `Ignored ${tag}`;
  const f = await api("POST", "/forges", {
    kind: "github",
    name,
    base_url: `http://127.0.0.1:${srv.address().port}`,
    token: "tok",
  });
  const key = `I${width}${scheme === "dark" ? "D" : "L"}`;
  await api("POST", "/projects", { name: `Gone ${tag}`, key });
  await api("POST", `/projects/${key}/repos`, {
    forge_id: f.id,
    repo: `gone/${tag}-old`,
    sync_issues: false,
  });
  await api("DELETE", `/projects/${key}`);

  await page.goto(`${base}/admin?tab=forges`);
  const row = page.locator("li").filter({ hasText: name }).first();
  await row.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Discover repositories" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByText("Ignored", { exact: true }).waitFor();
  ok(
    await dialog.getByText(`gone/${tag}-old`).isVisible(),
    `${tag} the ignored repo is listed`,
  );
  ok(
    await dialog.getByText("ignored", { exact: true }).isVisible(),
    `${tag} it is marked ignored`,
  );
  const y = async (t) => (await dialog.getByText(t).boundingBox()).y;
  ok(
    (await y(`${tag}-b`)) < (await y(`gone/${tag}-old`)),
    `${tag} offered repos come before the ignored one`,
  );
  ok(
    (await dialog.getByRole("checkbox").count()) === 4,
    `${tag} the ignored repo has no checkbox`,
  );
  await page.screenshot({ path: `${out}/picker-${width}-${scheme}.png` });
  const sideways = await page.evaluate(
    () => document.documentElement.scrollWidth > innerWidth + 1,
  );
  ok(!sideways, `${tag} no sideways scroll`);

  await dialog.getByRole("button", { name: "Offer again" }).click();
  await dialog
    .getByText("Ignored", { exact: true })
    .waitFor({ state: "detached" });
  ok(
    (await dialog.getByRole("checkbox").count()) === 6,
    `${tag} the repo is offered like any other (checkbox, selected)`,
  );
  ok(
    await dialog.getByText("3 of 3 selected").isVisible(),
    `${tag} all three are selected`,
  );
  await page.screenshot({ path: `${out}/offered-${width}-${scheme}.png` });

  // Failed confirm + Cancel writes nothing: the repo is still ignored.
  const ignoredNow = async () =>
    (await api("GET", `/forges/${f.id}/discover`))
      .filter((r) => r.ignored)
      .map((r) => r.repo)
      .join();
  ok(
    (await ignoredNow()) === `gone/${tag}-old`,
    `${tag} offering again writes nothing before the picker is confirmed`,
  );
  setFail(true);
  await dialog.getByRole("button", { name: "Create 3 projects" }).click();
  await page.getByText(/couldn't list repositories/i).waitFor();
  ok(
    await dialog.isVisible(),
    `${tag} failed confirm keeps the picker open`,
  );
  setFail(false);
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await dialog.waitFor({ state: "detached" });
  ok(
    (await ignoredNow()) === `gone/${tag}-old`,
    `${tag} failed confirm followed by Cancel leaves the repo ignored`,
  );
  await row.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Discover repositories" }).click();
  await dialog.getByRole("button", { name: "Offer again" }).click();
  ok(
    await dialog.getByText("3 of 3 selected").isVisible(),
    `${tag} offered-again repo is selected immediately`,
  );

  // Confirm with only the two kept repos, skipping gone-old again; then confirm
  // the ignored-only dialog shows Done and closes quietly without a toast.
  await dialog.getByRole("checkbox", { name: `${tag}-old` }).uncheck();
  await dialog.getByRole("button", { name: "Create 2 projects" }).click();
  await dialog.waitFor({ state: "detached" });

  await row.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Discover repositories" }).click();
  await dialog.getByText("Ignored", { exact: true }).waitFor();
  ok(
    (await dialog.getByRole("checkbox").count()) === 0,
    `${tag} ignored-only dialog has no checkboxes`,
  );
  ok(
    await dialog.getByRole("button", { name: "Done" }).isVisible(),
    `${tag} ignored-only dialog shows Done`,
  );
  await page.screenshot({ path: `${out}/ignored-only-${width}-${scheme}.png` });
  await dialog.getByRole("button", { name: "Done" }).click();
  await dialog.waitFor({ state: "detached" });
  ok(
    !(await page.getByText(`No new repositories on ${name}`).isVisible()),
    `${tag} Done on ignored-only dialog closes quietly without toast`,
  );

  // Turning on automatic projects with <= 5 offered repos and an ignored repo
  // attaches only offered repos without popping the picker, leaving the ignored repo ignored.
  await row.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Edit" }).click();
  const editDlg = page.getByRole("dialog", { name: `Edit ${name}` });
  await editDlg.getByRole("switch", { name: "Automatic projects" }).click();
  await editDlg.getByRole("button", { name: "Save" }).click();
  await editDlg.waitFor({ state: "detached" });
  await page.getByText(`Automatic projects are on for ${name}`).waitFor();
  const afterAuto = await api("GET", `/forges/${f.id}/discover`);
  ok(
    afterAuto.length === 1 &&
      afterAuto[0].repo === `gone/${tag}-old` &&
      afterAuto[0].ignored,
    `${tag} enabling automatic projects leaves ignored repo ignored without opening picker`,
  );

  // A repo the server couldn't attach is named, with why, and the picker closes.
  // The reply is stood in for: a real one needs a failing database write.
  const discoverURL = `**/api/v1/forges/${f.id}/discover`;
  const why = `gone/${tag}-old (internal error; see the server log)`;
  await page.route(discoverURL, (route) =>
    route.request().method() === "POST"
      ? route.fulfill({ json: { added: 0, failed: [why] } })
      : route.continue(),
  );
  await row.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Discover repositories" }).click();
  await dialog.getByRole("button", { name: "Offer again" }).click();
  await dialog.getByRole("button", { name: "Create 1 project" }).click();
  await dialog.waitFor({ state: "detached" });
  await page.getByText(`Couldn't attach from ${name}: ${why}`).waitFor();
  ok(
    !(await page.getByText(`No new repositories on ${name}`).isVisible()),
    `${tag} a failed attach is named, not reported as nothing new`,
  );
  await page.screenshot({ path: `${out}/failed-${width}-${scheme}.png` });
  await page.unroute(discoverURL);

  // Confirming an offered-again repo attaches it and clears its ignore.
  await row.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Discover repositories" }).click();
  await dialog.getByRole("button", { name: "Offer again" }).click();
  await dialog.getByRole("button", { name: "Create 1 project" }).click();
  await dialog.waitFor({ state: "detached" });
  await page.getByText(`Attached 1 new repository from ${name}`).waitFor();
  const afterAttach = await api("GET", `/forges/${f.id}/discover`);
  ok(
    afterAttach.length === 0,
    `${tag} confirming offered-again repo attaches it and clears its ignore`,
  );

  await ctx.close();
  srv.close();
}
await browser.close();
if (errors.length) {
  console.log(`${errors.length} failed`);
  process.exit(1);
}
