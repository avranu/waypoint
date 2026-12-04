// Security & draft regressions (WP-2187, WP-2188) at desktop and phone widths:
// - Assistant URL ?ask=...&send=1 prefills without auto-sending; in-app
//   AssistantDesk and CommandPalette still auto-send without putting ask/send in URL.
// - Gateway restart polling exits busy state with a timeout toast after 180s.
// - CommandPalette labels & routes non-exact request and page hits properly
//   (no /glossary/$id misrouting, no duplicate pages).
// - Quick-Add "Add details" preserves unedited text, never overwrites/deletes an
//   existing New issue draft, and suppresses the "Kept" toast on storage failure.
// - Description autosave does not retry in a 1.8s loop on error, and clears its
//   localStorage draft after a successful unmount flush.
// Run after 01-signup-flow (user robin, an admin).
import { chromium } from "playwright";
import fs from "node:fs";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };
const KEY = "PAL";
const TOKEN = "paluniq91";

const browser = await chromium.launch();
let seededPageId = null;

async function login(ctx) {
  const page = await ctx.newPage();
  page.setDefaultTimeout(12000);
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL((u) => !u.pathname.startsWith("/login"));
  return page;
}

async function seed(page) {
  const call = (m, p, d, headers = H) =>
    page.request.fetch(base + "/api/v1" + p, { method: m, headers, data: d });
  const api = (m, p, d) =>
    call(m, p, d).then((r) => (r.status() === 204 ? null : r.json()));

  const projects = await api("GET", "/projects");
  if (!projects.some((p) => p.key === KEY)) {
    await api("POST", "/projects", { name: "Palette Security", key: KEY });
    const { token } = await api("POST", "/me/tokens", {
      name: "pal agent",
      agent: "anthropic/claude-code",
    });
    const agent = {
      ...H,
      Authorization: `Bearer ${token}`,
      "X-Waypoint-Machine": "box",
    };
    const db = new (await import("node:sqlite")).DatabaseSync(
      `${process.env.DIR}/wp.db`,
    );
    db.exec("PRAGMA busy_timeout = 5000");
    const forge = db
      .prepare(
        `INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'PalForge', 'http://127.0.0.1:1', ?) RETURNING id`,
      )
      .get(Date.now()).id;
    const project = db
      .prepare("SELECT id FROM projects WHERE key = ?")
      .get(KEY).id;
    db.prepare(
      "INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'pal/app', ?)",
    ).run(project, forge, Date.now());
    db.close();
    await call(
      "POST",
      "/sessions/hook",
      {
        events: [
          {
            event: "SessionStart",
            session_id: "pal-session",
            machine: "box",
            cwd: "/work/pal",
            repo: "pal/app",
            branch: "main",
          },
        ],
      },
      agent,
    );
    const req = await call(
      "POST",
      "/requests",
      {
        kind: "action",
        title: `Deploy ${TOKEN} service`,
        body: `Request body for ${TOKEN}`,
      },
      { ...agent, "X-Waypoint-Session": "pal-session" },
    );
    if (!req.ok()) throw new Error(`request seed failed: ${req.status()}`);
    const pg = await api("POST", "/pages", {
      project: KEY,
      title: `Runbook ${TOKEN}`,
      body: `Page body for ${TOKEN}`,
    });
    seededPageId = pg.id;
    await api("POST", "/design", {
      project: KEY,
      kind: "decision",
      title: `Design ${TOKEN}`,
      body: `Decision body for ${TOKEN}`,
    });
    await api("POST", "/glossary", {
      project: KEY,
      term: `Glossary ${TOKEN}`,
      definition: `Term definition for ${TOKEN}`,
    });
  } else if (seededPageId == null) {
    const pages = await api("GET", `/pages?q=${TOKEN}`);
    seededPageId = pages[0]?.id ?? null;
  }
}

const fakeAssistant = {
  id: 1,
  name: "Sage",
  owner: { id: 1, username: "robin", display_name: "Robin", avatar_url: "" },
  url: "https://127.0.0.1:9443",
  has_ca: false,
  username: "waypoint",
  key_header: "",
  agent_url: "",
  site: { key_header: "X-Gate-Key", agent_url: "" },
  token_id: null,
  state: {
    reachable: true,
    frozen: false,
    signal: true,
    pending: [],
    checked_at: "2026-12-04T12:00:00Z",
  },
  mine: true,
  created_at: "2026-12-04T12:00:00Z",
  updated_at: "2026-12-04T12:00:00Z",
};

const fakeAssistant2 = {
  ...fakeAssistant,
  id: 2,
  name: "Oracle",
};

async function installAssistantMocks(ctx, page, rpcLog, counters = { restartPolls: 0 }) {
  await ctx.addInitScript(() => {
    const RealES = window.EventSource;
    window.EventSource = class MockAssistantES extends EventTarget {
      constructor(url, init) {
        const s = String(url);
        if (!s.includes("/api/v1/assistants/1/live") && !s.includes("/api/v1/assistants/2/live")) {
          return new RealES(url, init);
        }
        super();
        this.url = url;
        this.readyState = 1;
        this.onmessage = null;
        this.onerror = null;
        this.onopen = null;
        // Allow tests to hold assistant 1 in connecting state to test cross-assistant isolation.
        if (s.includes("/api/v1/assistants/1/live") && window.__holdAssistant1Live) {
          return;
        }
        queueMicrotask(() => {
          this.dispatchEvent(
            new MessageEvent("hello", {
              data: JSON.stringify({ state: "open", open: [], reset: false }),
            }),
          );
        });
      }
      close() {
        this.readyState = 2;
      }
    };
    Object.assign(window.EventSource, { CONNECTING: 0, OPEN: 1, CLOSED: 2 });
  });

  await page.route("**/api/v1/assistants", (r) =>
    r.request().method() === "GET"
      ? r.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify([fakeAssistant, fakeAssistant2]),
        })
      : r.continue(),
  );
  await page.route("**/api/v1/assistants/1", (r) =>
    r.request().method() === "GET"
      ? r.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify(fakeAssistant),
        })
      : r.continue(),
  );
  await page.route("**/api/v1/assistants/2", (r) =>
    r.request().method() === "GET"
      ? r.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify(fakeAssistant2),
        })
      : r.continue(),
  );
  await page.route("**/api/v1/assistants/*/links*", (r) =>
    r.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify([]),
    }),
  );
  await page.route("**/api/v1/assistants/*/api/**", (r) => {
    const url = new URL(r.request().url());
    const p = url.pathname.replace(/^\/api\/v1\/assistants\/\d+\/api\//, "");
    if (p === "sessions") {
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ sessions: [], total: 0, limit: 100, offset: 0 }),
      });
    }
    if (p.endsWith("/messages")) {
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ session_id: "sess-1", messages: [] }),
      });
    }
    if (p === "status") {
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          version: "0.22.0",
          release_date: "2026-12-01",
          config_version: 1,
          latest_config_version: 1,
          gateway_running: true,
          gateway_state: "running",
          gateway_exit_reason: null,
          gateway_updated_at: null,
          active_agents: 0,
          gateway_busy: false,
          active_sessions: 0,
          components: {},
          overall: "ok",
          memory: { pressure: "ok", gateway_rss_mb: 120, system_total_mb: 8192, system_available_mb: 6000 },
          disk: { pressure: "ok", total_mb: 100000, free_mb: 80000, used_percent: 20 },
        }),
      });
    }
    if (p === "system/stats") {
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          os: "Linux",
          arch: "x86_64",
          hostname: "hermes-test",
          python_version: "3.12.0",
          hermes_version: "0.22.0",
          cpu_count: 4,
          cpu_percent: 12,
          load_avg: [0.2, 0.3, 0.4],
          uptime_seconds: 3600,
          memory: { total: 8e9, available: 6e9, used: 2e9, percent: 25 },
          disk: { total: 100e9, used: 20e9, free: 80e9, percent: 20 },
        }),
      });
    }
    if (p === "curator") {
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          enabled: true,
          paused: false,
          interval_hours: 24,
          last_run_at: null,
          min_idle_hours: 6,
          stale_after_days: 30,
          archive_after_days: 90,
        }),
      });
    }
    if (p === "gateway/restart" && r.request().method() === "POST") {
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ ok: true }),
      });
    }
    if (p === "actions/gateway-restart/status") {
      counters.restartPolls++;
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          name: "gateway-restart",
          running: true,
          exit_code: null,
          pid: 42,
          lines: ["restarting gateway..."],
        }),
      });
    }
    if (p === "messaging/platforms") {
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ platforms: [] }),
      });
    }
    return r.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({}),
    });
  });

  let seq = 0;
  await page.route("**/api/v1/assistants/*/rpc", async (r) => {
    const body = r.request().postDataJSON();
    const m = /\/api\/v1\/assistants\/(\d+)\/rpc/.exec(new URL(r.request().url()).pathname);
    rpcLog.push({ assistantId: Number(m?.[1] ?? 0), ...body });
    if (body.method === "session.create") {
      seq++;
      return r.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          session_id: `rt-${seq}`,
          stored_session_id: `sess-${seq}`,
        }),
      });
    }
    return r.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ status: "ok" }),
    });
  });
}

async function run(width, scheme) {
  const tag = `${width}/${scheme}`;
  const ctx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
  });
  const rpcLog = [];
  const page = await ctx.newPage();
  page.setDefaultTimeout(12000);
  const overflow = async (where) =>
    ok(
      !(await page.evaluate(
        () => document.documentElement.scrollWidth > window.innerWidth,
      )),
      `${tag} no sideways scroll (${where})`,
    );

  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => {
    if (m.type() === "error" && !/Failed to load resource/.test(m.text())) {
      fail(`${tag} console: ${m.text().slice(0, 300)}`);
    }
  });

  await installAssistantMocks(ctx, page, rpcLog);

  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL((u) => !u.pathname.startsWith("/login"));
  await seed(page);

  // 1. WP-2187 #1: Direct GET URL with ?ask=...&send=1 must NOT auto-send.
  rpcLog.length = 0;
  await page.goto(`${base}/assistant/1?ask=injected+prompt&send=1`);
  const composer = page.getByLabel("Message Sage");
  await composer.waitFor();
  await page.waitForLoadState("networkidle");
  ok(
    (await composer.inputValue()) === "injected prompt",
    `${tag} URL ?ask&send=1 prefills composer instead of auto-sending`,
  );
  ok(
    rpcLog.length === 0,
    `${tag} URL ?ask&send=1 fires zero RPCs (${JSON.stringify(rpcLog)})`,
  );
  await overflow("assistant-url-ask");

  // 1b. In-app AssistantDesk on Home still auto-sends via in-memory handoff (no ask/send in URL).
  await page.goto(`${base}/`);
  const deskInput = page.getByLabel("Ask Sage");
  await deskInput.waitFor();
  await deskInput.fill(`Desk ask ${tag}`);
  const submitPrompt = page.waitForRequest(
    (r) =>
      r.url().includes("/api/v1/assistants/1/rpc") &&
      r.postDataJSON()?.method === "prompt.submit",
  );
  await deskInput.press("Enter");
  const req1 = await submitPrompt;
  ok(
    req1.postDataJSON()?.params?.text === `Desk ask ${tag}`,
    `${tag} AssistantDesk auto-sends prompt via in-memory handoff`,
  );
  const deskUrl = new URL(page.url());
  ok(
    !deskUrl.searchParams.has("ask") && !deskUrl.searchParams.has("send"),
    `${tag} AssistantDesk navigation keeps ask/send out of URL (${page.url()})`,
  );

  // 1c. In-app CommandPalette still auto-sends via in-memory handoff.
  await page.keyboard.press("Control+k");
  const paletteInput = page.getByPlaceholder(/Search issues/);
  await paletteInput.fill(`Palette ask ${tag}`);
  const askRow = page.getByRole("option", { name: new RegExp(`Ask Sage:.*Palette ask`) });
  await askRow.waitFor();
  const submitPrompt2 = page.waitForRequest(
    (r) =>
      r.url().includes("/api/v1/assistants/1/rpc") &&
      r.postDataJSON()?.method === "prompt.submit",
  );
  await askRow.click();
  const req2 = await submitPrompt2;
  ok(
    req2.postDataJSON()?.params?.text === `Palette ask ${tag}`,
    `${tag} CommandPalette auto-sends prompt via in-memory handoff`,
  );

  // 1d. Cross-assistant isolation: queued ask for Sage (while connecting) must
  // NEVER auto-send or prefill when switching to cached assistant Oracle.
  await page.goto(`${base}/assistant/2`);
  await page.getByLabel("Message Oracle").waitFor();
  await page.evaluate(() => {
    window.__holdAssistant1Live = true;
  });
  rpcLog.length = 0;
  await page.keyboard.press("Control+k");
  await paletteInput.fill(`Secret for Sage ${tag}`);
  const sageAskRow = page.getByRole("option", { name: /Ask Sage:.*Secret for Sage/ });
  await sageAskRow.waitFor();
  await sageAskRow.click();
  await page.getByLabel("Message Sage").waitFor();
  // Immediately switch to cached Oracle while Sage's queued prompt is still pending.
  await page.goBack();
  const oracleComposer = page.getByLabel("Message Oracle");
  await oracleComposer.waitFor();
  await page.waitForLoadState("networkidle");
  ok(
    rpcLog.filter((r) => r.assistantId === 2).length === 0,
    `${tag} queued prompt for Sage never sends to Oracle (${JSON.stringify(rpcLog)})`,
  );
  ok(
    (await oracleComposer.inputValue()) === "",
    `${tag} Oracle composer stays empty after switching away from Sage`,
  );
  await page.evaluate(() => {
    window.__holdAssistant1Live = false;
  });

  // 2. WP-2188 #1: CommandPalette routes non-exact request & page hits properly.
  await page.goto(`${base}/p/${KEY}/board`);
  await page.waitForLoadState("networkidle");
  await page.keyboard.press("Control+k");
  await paletteInput.fill(TOKEN);
  await page.getByRole("option", { name: new RegExp(`Deploy ${TOKEN} service`) }).waitFor();
  await page.getByRole("option", { name: new RegExp(`Runbook ${TOKEN}`) }).waitFor();
  await page.getByRole("option", { name: new RegExp(`Design ${TOKEN}`) }).waitFor();
  await page.getByRole("option", { name: new RegExp(`Glossary ${TOKEN}`) }).waitFor();

  const paletteStructure = await page.evaluate((tok) => {
    const list = document.getElementById("palette-list");
    if (!list) return [];
    const entries = [];
    let group = "";
    for (const child of list.children) {
      const btn = child.querySelector('[role="option"]');
      if (!btn) continue;
      if (child.children.length > 1) group = child.children[0].textContent.trim();
      const text = btn.textContent.trim();
      if (text.includes(tok)) entries.push({ group, text });
    }
    return entries;
  }, TOKEN);

  const reqEntry = paletteStructure.find((e) => e.text.includes(`Deploy ${TOKEN}`));
  const pageEntries = paletteStructure.filter((e) => e.text.includes(`Runbook ${TOKEN}`));
  const designEntry = paletteStructure.find((e) => e.text.includes(`Design ${TOKEN}`));
  const glossEntry = paletteStructure.find((e) => e.text.includes(`Glossary ${TOKEN}`));
  ok(
    reqEntry?.group === "Requests",
    `${tag} CommandPalette groups non-exact request under Requests (${JSON.stringify(reqEntry)})`,
  );
  ok(
    pageEntries.length === 1 && pageEntries[0].group === "Pages",
    `${tag} CommandPalette shows page once under Pages (${JSON.stringify(pageEntries)})`,
  );
  ok(
    designEntry?.group === "Design notes",
    `${tag} CommandPalette groups design hit under Design notes (${JSON.stringify(designEntry)})`,
  );
  ok(
    glossEntry?.group === "Glossary",
    `${tag} CommandPalette groups glossary hit under Glossary (${JSON.stringify(glossEntry)})`,
  );
  await page.screenshot({ path: `${out}/palette-${width}-${scheme}.png` });

  // Clicking the request hit opens /requests/PAL:R-1, NOT /glossary/$id.
  await page.getByRole("option", { name: new RegExp(`Deploy ${TOKEN} service`) }).click();
  await page.getByRole("heading", { name: `Deploy ${TOKEN} service` }).waitFor();
  ok(
    decodeURIComponent(new URL(page.url()).pathname) === `/requests/${KEY}:R-1`,
    `${tag} CommandPalette routes request hit to /requests/${KEY}:R-1 (${page.url()})`,
  );

  // Clicking the page hit opens /pages/<id>, NOT /glossary/$id.
  await page.keyboard.press("Control+k");
  await paletteInput.fill(TOKEN);
  const pageOption = page.getByRole("option", { name: new RegExp(`Runbook ${TOKEN}`) });
  await pageOption.waitFor();
  await pageOption.click();
  await page.waitForURL(new RegExp(`/pages/${seededPageId}$`));
  ok(
    new URL(page.url()).pathname === `/pages/${seededPageId}`,
    `${tag} CommandPalette routes page hit to /pages/${seededPageId} (${page.url()})`,
  );

  // 3. WP-2188 #2: Quick-Add "Add details" draft preservation & prior draft safety.
  await page.evaluate(() => localStorage.removeItem("wp:draft:new-issue"));
  await page.goto(`${base}/p/${KEY}/backlog`);
  const qaBox = page.getByLabel("Add to backlog");
  await qaBox.waitFor();
  await qaBox.fill(`Unedited quick ${tag} !high`);
  await page.getByRole("button", { name: /^Add details/ }).click();
  const dialog = page.getByRole("dialog");
  await dialog.waitFor();
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "detached" });
  const keptToastVisible = await page
    .getByText(/Kept what you wrote/)
    .first()
    .waitFor({ state: "visible", timeout: 5000 })
    .then(() => true)
    .catch(() => false);
  ok(keptToastVisible, `${tag} unedited Quick-Add close shows truthful Kept toast`);

  await page.locator("body").press("c");
  await dialog.waitFor();
  const titleInput = dialog.getByLabel("Issue title");
  ok(
    (await titleInput.inputValue()) === `Unedited quick ${tag}`,
    `${tag} unedited Quick-Add text survived close (${await titleInput.inputValue()})`,
  );
  const highVisible = await dialog
    .getByText("High", { exact: true })
    .first()
    .waitFor({ state: "visible", timeout: 5000 })
    .then(() => true)
    .catch(() => false);
  ok(highVisible, `${tag} unedited Quick-Add priority token (!high) survived close`);
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "detached" });

  // Prior new-issue draft exists: opening Add details + editing + Escape must
  // return text to quick-add and NEVER overwrite wp:draft:new-issue.
  await qaBox.fill(`Second quick ${tag} !low`);
  await page.getByRole("button", { name: /^Add details/ }).click();
  await dialog.waitFor();
  await titleInput.fill(`Second quick edited ${tag}`);
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "detached" });
  await page.getByText(/Returned to quick add/).first().waitFor();
  ok(
    (await qaBox.inputValue()) === `Second quick edited ${tag}`,
    `${tag} edited Quick-Add returns to quick-add when New issue draft exists (${await qaBox.inputValue()})`,
  );
  await page.locator("body").press("c");
  await dialog.waitFor();
  ok(
    (await titleInput.inputValue()) === `Unedited quick ${tag}`,
    `${tag} prior New issue draft was NOT overwritten (${await titleInput.inputValue()})`,
  );
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "detached" });

  // Creating from Quick-Add while prior draft exists must NOT delete prior draft.
  await page.getByRole("button", { name: /^Add details/ }).click();
  await dialog.waitFor();
  await dialog.getByRole("button", { name: "Create issue" }).click();
  await dialog.waitFor({ state: "detached" });
  await page.locator("body").press("c");
  await dialog.waitFor();
  ok(
    (await titleInput.inputValue()) === `Unedited quick ${tag}`,
    `${tag} creating from Quick-Add did NOT delete prior New issue draft (${await titleInput.inputValue()})`,
  );
  await dialog.getByRole("button", { name: "Discard" }).click();
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "detached" });

  // Storage failure must NOT emit false "Kept what you wrote" toast.
  const qctx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
  });
  await qctx.addInitScript(() => {
    const orig = Storage.prototype.setItem;
    Storage.prototype.setItem = function (k, v) {
      if (String(k).startsWith("wp:draft:")) throw new Error("QuotaExceededError");
      return orig.call(this, k, v);
    };
  });
  const qpage = await login(qctx);
  await qpage.goto(`${base}/p/${KEY}/backlog`);
  const qBox = qpage.getByLabel("Add to backlog");
  await qBox.waitFor();
  await qBox.fill(`Quota fail ${tag}`);
  await qpage.getByRole("button", { name: /^Add details/ }).click();
  const qDialog = qpage.getByRole("dialog");
  await qDialog.waitFor();
  await qpage.keyboard.press("Escape");
  await qDialog.waitFor({ state: "detached" });
  const falseToast = await qpage
    .getByText(/Kept what you wrote/)
    .first()
    .waitFor({ state: "visible", timeout: 1000 })
    .then(() => true)
    .catch(() => false);
  ok(!falseToast, `${tag} QuotaExceededError suppresses false Kept toast`);
  ok(
    (await qBox.inputValue()) === `Quota fail ${tag}`,
    `${tag} QuotaExceededError restores text back to Quick-Add (${await qBox.inputValue()})`,
  );
  await qctx.close();

  // 4. WP-2188 #3b: Unmount flush clears localStorage draft on success so newer
  // remote edits are NOT overwritten on return.
  const unmountIssue = await (
    await page.request.post(base + "/api/v1/issues", {
      headers: H,
      data: { project: KEY, title: `Unmount draft ${tag}` },
    })
  ).json();
  await page.goto(`${base}/p/${KEY}/list`);
  await page.getByText(`Unmount draft ${tag}`).first().click();
  await page.waitForURL((u) => u.searchParams.get("issue") === unmountIssue.key || u.pathname === `/issue/${unmountIssue.key}`);
  await page.getByRole("button", { name: "Add a description…" }).click();
  const descField = page.getByRole("textbox", { name: "Description" });
  await descField.waitFor();
  const unmountPatch = page.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${unmountIssue.key}`) &&
      r.ok(),
  );
  await descField.pressSequentially(`Local before nav ${tag}`, { delay: 5 });
  const hadDraftBeforeNav = await page.evaluate(
    (k) => localStorage.getItem(`wp:draft:description:${k}`) !== null,
    unmountIssue.key,
  );
  ok(hadDraftBeforeNav, `${tag} description draft exists in localStorage before unmount`);
  // Client-side back navigation unmounts MarkdownEditor before the 1.8s timer fires.
  await page.goBack();
  await page.waitForURL((u) => !u.searchParams.has("issue") && !u.pathname.startsWith("/issue/"));
  await unmountPatch;
  const draftCleared = await page
    .waitForFunction(
      (k) => localStorage.getItem(`wp:draft:description:${k}`) === null,
      unmountIssue.key,
      { timeout: 5000 },
    )
    .then(() => true)
    .catch(() => false);
  ok(draftCleared, `${tag} unmount flush clears wp:draft:description localStorage key on success`);

  // Teammate edits remotely; returning to the issue must show the remote edit.
  await page.request.patch(base + `/api/v1/issues/${unmountIssue.key}`, {
    headers: H,
    data: { description: `Remote newer edit ${tag}` },
  });
  await page.goto(`${base}/issue/${unmountIssue.key}`);
  await page.getByText(`Remote newer edit ${tag}`).waitFor();
  ok(
    (await descField.count()) === 0,
    `${tag} returning after unmount flush shows remote edit without restoring stale draft`,
  );

  // 5. WP-2188 #3a: Description autosave does NOT retry every 1.8s forever on failure.
  const retryIssue = await (
    await page.request.post(base + "/api/v1/issues", {
      headers: H,
      data: { project: KEY, title: `Retry storm ${tag}` },
    })
  ).json();
  const clockCtx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
  });
  const clockCounters = { restartPolls: 0 };
  const clockPage = await clockCtx.newPage();
  clockPage.setDefaultTimeout(12000);
  clockPage.on("pageerror", (e) => fail(`${tag} clock pageerror: ${e.message}`));
  await installAssistantMocks(clockCtx, clockPage, [], clockCounters);
  await clockPage.goto(base + "/login");
  await clockPage.getByLabel("Username or email").fill("robin");
  await clockPage.getByLabel("Password").fill("correct horse battery");
  await clockPage.getByRole("button", { name: "Sign in" }).click();
  await clockPage.waitForURL((u) => !u.pathname.startsWith("/login"));

  await clockPage.clock.install();
  await clockPage.goto(`${base}/issue/${retryIssue.key}`);
  await clockPage.getByRole("button", { name: "Add a description…" }).click();
  const clockDesc = clockPage.getByRole("textbox", { name: "Description" });
  await clockDesc.waitFor();

  let patchAttempts = 0;
  await clockPage.route(`**/api/v1/issues/${retryIssue.key}`, (r) => {
    if (r.request().method() === "PATCH") {
      patchAttempts++;
      return r.abort();
    }
    return r.continue();
  });
  await clockDesc.pressSequentially(`Offline note ${tag}`, { delay: 5 });
  await clockPage.clock.runFor(2000);
  const retryBtn = clockPage.getByRole("button", { name: "Not saved: retry" });
  await retryBtn.waitFor();
  const afterFirst = patchAttempts;
  await clockPage.clock.runFor(10000);
  ok(
    afterFirst === 1 && patchAttempts === 1,
    `${tag} failed autosave does not retry in 1.8s loop (attempts=${patchAttempts})`,
  );

  // Manual retry succeeds cleanly.
  await clockPage.clock.resume();
  await clockPage.unroute(`**/api/v1/issues/${retryIssue.key}`);
  const manualRetryOk = clockPage.waitForResponse(
    (r) =>
      r.request().method() === "PATCH" &&
      r.url().includes(`/api/v1/issues/${retryIssue.key}`) &&
      r.ok(),
  );
  await retryBtn.click();
  const retryResp = await manualRetryOk;
  const retrySaved = await (
    await clockPage.request.get(base + `/api/v1/issues/${retryIssue.key}`, { headers: H })
  ).json();
  ok(
    retryResp.ok() && retrySaved.description === `Offline note ${tag}`,
    `${tag} manual retry button saves after failure (${JSON.stringify(retrySaved.description)})`,
  );

  // 6. WP-2187 #3: Gateway restart UI exits busy state after 180s timeout.
  await clockPage.goto(`${base}/assistant/1?tab=settings&view=system`);
  const restartBtn = clockPage.getByRole("button", { name: "Restart gateway" });
  await restartBtn.waitFor();
  await clockPage.waitForFunction(() => {
    const b = [...document.querySelectorAll("button")].find((n) =>
      n.textContent?.includes("Restart gateway"),
    );
    return b && !b.disabled;
  });
  await restartBtn.click();
  const confirmRestart = clockPage.getByRole("button", { name: "Restart", exact: true });
  await confirmRestart.waitFor();
  clockCounters.restartPolls = 0;
  await confirmRestart.click();
  await clockPage.getByText("Restarting…").waitFor();
  while (clockCounters.restartPolls < 180) {
    const nextPoll = clockPage.waitForResponse((r) =>
      r.url().includes("/actions/gateway-restart/status"),
    );
    await clockPage.clock.runFor(1000);
    await nextPoll;
  }
  await clockPage.getByText("Gateway restart timed out").first().waitFor();
  await clockPage.getByText("Restart failed").waitFor();
  ok(
    !(await restartBtn.isDisabled()),
    `${tag} gateway restart exits busy state after 180s timeout`,
  );
  await clockPage.clock.resume();
  await clockPage.screenshot({ path: `${out}/gateway-timeout-${width}-${scheme}.png` });

  // 7. WP-2187 #1 fallback (c8163): if live never opens before the 30s TTL expires,
  // the queued prompt falls back into the composer instead of vanishing.
  const expiredRpcLog = [];
  await clockPage.route("**/api/v1/assistants/1/rpc", (r) => {
    expiredRpcLog.push(r.request().postDataJSON());
    return r.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ status: "ok" }),
    });
  });
  await clockPage.goto(`${base}/`);
  await clockPage.evaluate(() => {
    window.__holdAssistant1Live = true;
  });
  const clockDesk = clockPage.getByLabel("Ask Sage");
  await clockDesk.waitFor();
  await clockDesk.fill(`Expired fallback ${tag}`);
  await clockDesk.press("Enter");
  const clockComposer = clockPage.getByLabel("Message Sage");
  await clockComposer.waitFor();
  await clockPage.clock.runFor(31000);
  const fellBack = await clockPage
    .waitForFunction(
      (expected) => {
        const el = document.querySelector('textarea[aria-label="Message Sage"]');
        return el && el.value === expected;
      },
      `Expired fallback ${tag}`,
      { timeout: 5000 },
    )
    .then(() => true)
    .catch(() => false);
  ok(
    fellBack && expiredRpcLog.length === 0,
    `${tag} pending ask falls back to composer when 30s TTL expires before live opens`,
  );
  await clockPage.clock.resume();

  await clockCtx.close();
  await ctx.close();
}

for (const [w, s] of looks([
  [1280, "light"],
  [390, "dark"],
])) {
  try {
    await run(w, s);
  } catch (e) {
    fail(`${w}/${s}: ${e.message.split("\n").slice(0, 3).join(" | ")}`);
  }
}

await browser.close();
if (errors.length) {
  console.log(`${errors.length} failure(s)`);
  process.exit(1);
}
console.log("all ok");
