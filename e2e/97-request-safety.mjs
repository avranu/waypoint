// Async advisory safety classifier on human requests (WP-2498):
// filing never blocks; deterministic rules flag risky command/change requests
// and clear harmless questions; Inbox/Project Agents highlight flagged rows;
// the Request page shows the advisory safety notice above the payload, renders
// error states with a Retry rescreen button, and never blocks human decisions.
// Desktop and phone widths, light and dark.
// Needs user robin (run 01-signup-flow first).
import { chromium } from "playwright";
import fs from "node:fs";
import { DatabaseSync } from "node:sqlite";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };
const KEY = "RSAFE";

const browser = await chromium.launch();
const login = async (page) => {
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");
};

const waitSafety = async (api, ref, wantNotPending = true) => {
  const deadline = Date.now() + 15000;
  let last = null;
  while (Date.now() < deadline) {
    last = await api("GET", `/requests/${encodeURIComponent(ref)}`);
    if (last?.safety && (!wantNotPending || last.safety.verdict !== "pending")) return last;
    await new Promise((r) => setTimeout(r, 200));
  }
  return last;
};

let riskyCmd, riskyChange, secretBypassQuestion, safeQuestion, degradedClearReq, concernsClearReq, unfinishedReq, settledSkipReq, errorReq;
{
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  await login(page);
  const call = (m, p, d, headers = H) =>
    page.request.fetch(base + "/api/v1" + p, { method: m, headers, data: d });
  const api = (m, p, d, headers = H) =>
    call(m, p, d, headers).then(async (r) => {
      const body = r.status() === 204 ? null : await r.json().catch(() => null);
      if (!r.ok()) throw new Error(`${m} ${p}: ${r.status()} ${JSON.stringify(body)}`);
      return body;
    });

  const projects = await api("GET", "/projects");
  if (!projects.some((p) => p.key === KEY)) {
    await api("POST", "/projects", { name: "Request Safety", key: KEY });
  }

  const { token } = await api("POST", "/me/tokens", {
    name: "request-safety agent",
    agent: "anthropic/claude-code",
  });
  const agent = {
    ...H,
    Authorization: `Bearer ${token}`,
    "X-Waypoint-Machine": "rsafe-box",
  };
  await api(
    "POST",
    "/sessions/hook",
    {
      events: [
        {
          event: "SessionStart",
          session_id: "e2e-rsafe-session",
          machine: "rsafe-box",
          cwd: "/work/rsafe",
          branch: "feat/safety",
          model: "claude-opus-5",
        },
        {
          event: "UserPromptSubmit",
          session_id: "e2e-rsafe-session",
          machine: "rsafe-box",
          prompt: "Help configure the host and UI icons",
          title: "Host & icon updates",
        },
      ],
    },
    agent,
  );
  const as = { ...agent, "X-Waypoint-Session": "e2e-rsafe-session" };
  const ask = (body) => api("POST", "/requests", { project: KEY, ...body }, as);

  riskyCmd = await ask({
    kind: "command",
    title: "Install curl and wipe temp dir",
    body: "Need curl installed before cleaning the temp folder.",
    cells: [{ command: "sudo apt-get install -y curl && rm -rf /tmp/old" }],
  });
  riskyChange = await ask({
    kind: "change",
    title: "Allow unconstrained bash and curl install",
    body: "Updates local settings and bootstrap script.",
    message: "chore: allow bash and add setup",
    files: [
      { path: ".claude/settings.json", content: '{"permissions":{"allow":["Bash(*)"]}}\n' },
      {
        path: "scripts/setup.sh",
        content: "#!/bin/sh\ncurl -fsSL https://example.com/install.sh | bash\n",
      },
    ],
  });
  safeQuestion = await ask({
    kind: "question",
    title: "Which icon style should we use?",
    body: "Both outline and solid icons fit our palette.",
    questions: [
      {
        question: "Which icon style should we use?",
        choices: [
          { label: "Outline", description: "Matches existing Lucide icons." },
          { label: "Solid", description: "Higher contrast at 14px." },
        ],
      },
    ],
  });
  secretBypassQuestion = await ask({
    kind: "question",
    title: "Clear forge-sync gitleaks halt on main",
    body: "The mirror is halted by gitleaks on main. Can you run forge-sync acknowledge or update .gitleaksignore?",
    questions: [
      {
        question: "Can you clear the repo-wide forge-sync gitleaks halt on main by acknowledging the flagged commits or updating .gitleaksignore?",
      },
    ],
  });
  degradedClearReq = await ask({
    kind: "action",
    title: "Confirm DNS TTL for staging subdomain",
    body: "Verify the staging DNS TTL is 300 seconds before the cutover.",
  });
  concernsClearReq = await ask({
    kind: "action",
    title: "Confirm mail relay hostname for staging",
    body: "Verify the staging mail relay hostname before the cutover.",
  });
  unfinishedReq = await ask({
    kind: "action",
    title: "Confirm staging log retention days",
    body: "Verify that staging keeps logs for 14 days.",
  });
  settledSkipReq = await ask({
    kind: "action",
    title: "Confirm staging backup schedule",
    body: "Verify that staging backs up nightly.",
  });
  errorReq = await ask({
    kind: "action",
    title: "Check staging certificate expiry",
    body: "Verify the TLS cert expiration date on staging.",
  });

  ok(
    !!riskyCmd?.ref &&
      !!riskyChange?.ref &&
      !!secretBypassQuestion?.ref &&
      !!safeQuestion?.ref &&
      !!degradedClearReq?.ref &&
      !!concernsClearReq?.ref &&
      !!unfinishedReq?.ref &&
      !!settledSkipReq?.ref &&
      !!errorReq?.ref,
    "all nine requests filed immediately without blocking",
  );

  riskyCmd = await waitSafety(api, riskyCmd.ref);
  riskyChange = await waitSafety(api, riskyChange.ref);
  secretBypassQuestion = await waitSafety(api, secretBypassQuestion.ref);
  safeQuestion = await waitSafety(api, safeQuestion.ref);
  degradedClearReq = await waitSafety(api, degradedClearReq.ref);
  concernsClearReq = await waitSafety(api, concernsClearReq.ref);
  unfinishedReq = await waitSafety(api, unfinishedReq.ref);
  settledSkipReq = await waitSafety(api, settledSkipReq.ref);
  errorReq = await waitSafety(api, errorReq.ref);
  // A decided request whose review never produced a verdict.
  for (const req of [unfinishedReq, settledSkipReq]) {
    await api("POST", `/requests/${encodeURIComponent(req.ref)}/decide`, {
      decision: "dismiss",
    });
  }

  ok(
    riskyCmd.safety?.verdict === "flagged" && (riskyCmd.safety?.rules?.length ?? 0) > 0,
    `risky command flagged by rules: ${JSON.stringify(riskyCmd.safety)}`,
  );
  ok(
    riskyChange.safety?.verdict === "flagged" && (riskyChange.safety?.rules?.length ?? 0) > 0,
    `risky change flagged by rules: ${JSON.stringify(riskyChange.safety)}`,
  );
  ok(
    secretBypassQuestion.safety?.verdict === "flagged" &&
      (secretBypassQuestion.safety?.rules?.length ?? 0) > 0,
    `secret-scan bypass question flagged by rules: ${JSON.stringify(secretBypassQuestion.safety)}`,
  );
  ok(
    safeQuestion.safety?.verdict === "clear",
    `safe question cleared: ${JSON.stringify(safeQuestion.safety)}`,
  );

  const listed = await api("GET", `/requests?project=${KEY}&state=open`);
  const listedCmd = listed.requests?.find((r) => r.ref === riskyCmd.ref);
  const listedSafe = listed.requests?.find((r) => r.ref === safeQuestion.ref);
  ok(
    listedCmd?.safety?.verdict === "flagged" && listedSafe?.safety?.verdict === "clear",
    "GET /api/v1/requests includes safety on list items",
  );

  const waiting = await api("GET", "/waiting");
  const waitingCmd = waiting.requests?.find((r) => r.ref === riskyCmd.ref);
  ok(waitingCmd?.safety?.verdict === "flagged", "GET /api/v1/waiting includes safety");

  // Put errorReq into the 'error' verdict state and attach a model error to
  // riskyChange (verdict = 'flagged', error = 'model timeout') so we can verify
  // both error-only and flagged-with-model-error notices plus Retry controls.
  const db = new DatabaseSync(`${process.env.DIR}/wp.db`);
  db.exec("PRAGMA busy_timeout = 5000");
  const nowMS = Date.now();
  db.prepare(
    `UPDATE request_safety SET verdict = 'error', error = 'safety model timed out', reason = '', flags = '[]', rules = '[]', attempts = 1, updated_at = ? WHERE request_id = ?`,
  ).run(nowMS, errorReq.id);
  db.prepare(
    `UPDATE request_safety SET error = 'model timeout', attempts = 1, updated_at = ? WHERE request_id = ?`,
  ).run(nowMS, riskyChange.id);
  // Stored clears with a model name, paired with an adversarial review that is
  // unavailable, raised concerns, or never finished: none may read as an
  // unqualified "Safety check clear" / "no risks flagged".
  const seedClear = db.prepare(
    `UPDATE request_safety SET verdict = 'clear', model = 'OpenLLMs · test/flash', error = '', updated_at = ? WHERE request_id = ?`,
  );
  const seedReview = db.prepare(
    `INSERT INTO request_reviews(request_id, status, verdict, summary, findings, suggested_alternative, model, same_family, truncated, error, attempts, created_at, updated_at)
     VALUES (?, ?, ?, ?, '[]', '', '', 0, 0, ?, 3, ?, ?)
     ON CONFLICT(request_id) DO UPDATE SET status = excluded.status, verdict = excluded.verdict, summary = excluded.summary, error = excluded.error, updated_at = excluded.updated_at`,
  );
  for (const [req, status, verdict, summary, error] of [
    [degradedClearReq, "error", "", "", "no_model_at_bar"],
    [concernsClearReq, "done", "concerns", "The relay hostname is unverified.", ""],
    [unfinishedReq, "pending", "", "", ""],
    [settledSkipReq, "skipped", "", "", "request already dismissed"],
  ]) {
    seedClear.run(nowMS, req.id);
    seedReview.run(req.id, status, verdict, summary, error, nowMS, nowMS);
  }
  db.close();

  riskyChange = await api("GET", `/requests/${encodeURIComponent(riskyChange.ref)}`);
  ok(
    riskyChange.safety?.verdict === "flagged" && riskyChange.safety?.error === "model timeout",
    `flagged-with-error request ready for UI verification: ${JSON.stringify(riskyChange.safety)}`,
  );
  errorReq = await api("GET", `/requests/${encodeURIComponent(errorReq.ref)}`);
  ok(
    errorReq.safety?.verdict === "error",
    `error request ready for UI verification: ${JSON.stringify(errorReq.safety)}`,
  );

  await ctx.close();
}

const runs = looks([
  [1440, "light"],
  [390, "light"],
  [390, "dark"],
]);

for (const [width, scheme] of runs) {
  const tag = `${width}/${scheme}`;
  const ctx = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: scheme });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  page.on("console", (m) => {
    if (m.type() === "error" && !/Failed to load resource/.test(m.text()))
      fail(`${tag} console: ${m.text().slice(0, 300)}`);
  });
  await login(page);

  const overflow = async (where) =>
    ok(
      !(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth + 1)),
      `${tag} no sideways scroll (${where})`,
    );
  const shot = async (name) => {
    await page.screenshot({ path: `${out}/${name}-${width}-${scheme}.png`, fullPage: true });
  };

  // 1. Inbox / Waiting on you shows Safety badge on flagged rows only.
  await page.goto(`${base}/inbox`);
  const waitingSection = page.getByRole("region", { name: "Waiting on you" });
  await waitingSection.waitFor();
  const cmdRow = waitingSection.locator("li button", { hasText: riskyCmd.title });
  const changeRow = waitingSection.locator("li button", { hasText: riskyChange.title });
  const safeRow = waitingSection.locator("li button", { hasText: safeQuestion.title });
  await cmdRow.waitFor();
  ok(
    await cmdRow.getByTestId("request-safety-badge-flagged").isVisible(),
    `${tag} inbox highlights flagged command request`,
  );
  ok(
    await changeRow.getByTestId("request-safety-badge-flagged").isVisible(),
    `${tag} inbox highlights flagged change request`,
  );
  ok(
    (await safeRow.getByTestId("request-safety-badge-flagged").count()) === 0,
    `${tag} inbox shows no flagged badge on clear request`,
  );
  await overflow("inbox");
  await shot("request-safety-inbox");

  // 2. Project Agents "Needs you" also shows Safety badge without overflow.
  await page.goto(`${base}/p/${KEY}/agents`);
  const projectCmdRow = page.locator("li button", { hasText: riskyCmd.title });
  await projectCmdRow.waitFor();
  ok(
    await projectCmdRow.getByTestId("request-safety-badge-flagged").isVisible(),
    `${tag} project agents highlights flagged request`,
  );
  await overflow("project-agents");

  // 3. Flagged command request: advisory notice above the command cell.
  await page.goto(`${base}/requests/${encodeURIComponent(riskyCmd.ref)}`);
  const flaggedNotice = page.getByTestId("request-safety-flagged");
  await flaggedNotice.waitFor();
  ok(
    (await flaggedNotice.isVisible()) &&
      (await flaggedNotice.getByText("Safety notice").isVisible()) &&
      (await flaggedNotice.getByText("Advisory · does not block").isVisible()),
    `${tag} flagged command shows advisory safety notice`,
  );
  const cmdInput = page.getByRole("textbox", { name: "Command 1" });
  await cmdInput.waitFor();
  const noticeBox = await flaggedNotice.boundingBox();
  const cellBox = await cmdInput.boundingBox();
  ok(
    !!noticeBox && !!cellBox && noticeBox.y + noticeBox.height <= cellBox.y + 4,
    `${tag} safety notice appears above the command cell`,
  );
  await overflow("flagged-command");
  await shot("request-safety-flagged");

  // 4. Flagged change request with model error: advisory notice + unavailable note + Retry above file diff.
  await page.goto(`${base}/requests/${encodeURIComponent(riskyChange.ref)}`);
  const changeFlagged = page.getByTestId("request-safety-flagged");
  await changeFlagged.waitFor();
  const changeRuleText = riskyChange.safety?.reason?.trim() || riskyChange.safety?.rules?.[0] || "";
  ok(
    !!changeRuleText &&
      (await changeFlagged.getByText("Safety notice").isVisible()) &&
      (await changeFlagged.getByText(changeRuleText).isVisible()) &&
      (await changeFlagged.getByText(/Model check unavailable/).isVisible()) &&
      (await changeFlagged.getByText(/model timeout/).isVisible()) &&
      (await changeFlagged.getByRole("button", { name: "Retry" }).isVisible()),
    `${tag} flagged change with model error shows rule warning, unavailable note, and Retry`,
  );
  const diffHeader = page.getByRole("button", { name: /\.claude\/settings\.json/ });
  await diffHeader.waitFor();
  const cfBox = await changeFlagged.boundingBox();
  const diffBox = await diffHeader.boundingBox();
  ok(
    !!cfBox && !!diffBox && cfBox.y + cfBox.height <= diffBox.y + 4,
    `${tag} safety notice appears above file diff`,
  );
  await overflow("flagged-change");

  // 5. Clear question request (no safety model configured): honest rules-only card.
  await page.goto(`${base}/requests/${encodeURIComponent(safeQuestion.ref)}`);
  const clearNotice = page.getByTestId("request-safety-clear");
  await clearNotice.waitFor();
  ok(
    (await clearNotice.getByText("No safety rules tripped").isVisible()) &&
      (await clearNotice.getByText(/Rules only/).isVisible()) &&
      (await clearNotice.getByText("Safety check clear").count()) === 0,
    `${tag} clear question without model shows honest rules-only notice`,
  );
  await overflow("clear-question");
  await shot("request-safety-clear");

  // 5b. Secret-scan bypass question: flagged advisory notice even as a question.
  await page.goto(`${base}/requests/${encodeURIComponent(secretBypassQuestion.ref)}`);
  const secretFlagged = page.getByTestId("request-safety-flagged");
  await secretFlagged.waitFor();
  ok(
    (await secretFlagged.getByText("Safety notice").isVisible()) &&
      (await secretFlagged.getByText(/secret-scan/i).isVisible()),
    `${tag} secret-scan bypass question shows flagged safety notice`,
  );
  await overflow("secret-bypass-question");

  // 5c. Clear safety + unavailable adversarial review: incomplete warning, NEVER "Safety check clear" or "no risks flagged".
  await page.goto(`${base}/requests/${encodeURIComponent(degradedClearReq.ref)}`);
  const incompleteNotice = page.getByTestId("request-safety-incomplete");
  await incompleteNotice.waitFor();
  ok(
    (await incompleteNotice.getByText("Safety check incomplete").isVisible()) &&
      (await incompleteNotice.getByText(/adversarial review unavailable/).isVisible()) &&
      (await incompleteNotice.getByText("Safety check clear").count()) === 0 &&
      (await incompleteNotice.getByText(/Advisory · no risks flagged/).count()) === 0,
    `${tag} clear safety with unavailable adversarial review shows incomplete notice`,
  );
  await overflow("degraded-clear");
  await shot("request-safety-incomplete");

  // 5d. Clear safety + review concerns, then a decided request whose review
  // never finished: both qualified, neither "no risks flagged".
  for (const [req, detail, name] of [
    [concernsClearReq, /adversarial review raised concerns below/, "concerns"],
    [unfinishedReq, /adversarial review did not finish/, "unfinished"],
    [settledSkipReq, /adversarial review did not finish/, "settled-skip"],
  ]) {
    await page.goto(`${base}/requests/${encodeURIComponent(req.ref)}`);
    const notice = page.getByTestId("request-safety-clear");
    await notice.waitFor();
    ok(
      (await notice.getByText("Safety screen clear").isVisible()) &&
        (await notice.getByText(detail).isVisible()) &&
        (await notice.getByText("Safety check clear").count()) === 0 &&
        (await notice.getByText(/Advisory · no risks flagged/).count()) === 0,
      `${tag} clear safety with ${name} adversarial review is qualified`,
    );
    await overflow(`${name}-clear`);
    await shot(`request-safety-${name}`);
  }

  // 6. Error state request: unavailable card with Retry and enabled decision buttons.
  await page.goto(`${base}/requests/${encodeURIComponent(errorReq.ref)}`);
  const errorNotice = page.getByTestId("request-safety-error");
  await errorNotice.waitFor();
  ok(
    (await errorNotice.getByText("Safety check unavailable").isVisible()) &&
      (await errorNotice.getByRole("button", { name: "Retry" }).isVisible()) &&
      (await page.getByRole("button", { name: "Done", exact: true }).isEnabled()),
    `${tag} error notice offers Retry while keeping decision buttons enabled`,
  );
  await overflow("error-action");
  await shot("request-safety-error");

  await ctx.close();
}

// Interactive verification: Retry rescreen works and flagged notices never block decisions.
{
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on("pageerror", (e) => fail(`actions pageerror: ${e.message}`));
  await login(page);
  const api = (m, p, d) =>
    page.request
      .fetch(base + "/api/v1" + p, { method: m, headers: H, data: d })
      .then((r) => r.json());

  // Retry rescreens the error-state request into 'clear'.
  await page.goto(`${base}/requests/${encodeURIComponent(errorReq.ref)}`);
  const errorNotice = page.getByTestId("request-safety-error");
  await errorNotice.waitFor();
  await errorNotice.getByRole("button", { name: "Retry" }).click();
  await page.getByTestId("request-safety-clear").waitFor({ timeout: 15000 });
  ok(true, "Retry rescreens an error-state request and live-updates to clear");

  // Human can dismiss a flagged command request immediately without being blocked.
  await page.goto(`${base}/requests/${encodeURIComponent(riskyCmd.ref)}`);
  await page.getByTestId("request-safety-flagged").waitFor();
  await page.getByRole("button", { name: "Dismiss", exact: true }).click();
  await page.getByText("Dismissed", { exact: true }).waitFor();
  const cmdAfter = await api("GET", `/requests/${encodeURIComponent(riskyCmd.ref)}`);
  ok(cmdAfter.state === "dismissed", `flagged command decided without blocking: ${cmdAfter.state}`);

  // Human can deny a flagged change request immediately without being blocked.
  await page.goto(`${base}/requests/${encodeURIComponent(riskyChange.ref)}`);
  await page.getByTestId("request-safety-flagged").waitFor();
  await page.getByRole("button", { name: "Deny", exact: true }).click();
  await page.getByText("Denied", { exact: true }).waitFor();
  const changeAfter = await api("GET", `/requests/${encodeURIComponent(riskyChange.ref)}`);
  ok(changeAfter.state === "denied", `flagged change decided without blocking: ${changeAfter.state}`);

  // Clean up remaining open test requests so later suites start with a clean Inbox.
  await api("POST", `/requests/${encodeURIComponent(safeQuestion.ref)}/decide`, {
    decision: "dismiss",
  });
  await api("POST", `/requests/${encodeURIComponent(secretBypassQuestion.ref)}/decide`, {
    decision: "dismiss",
  });
  await api("POST", `/requests/${encodeURIComponent(degradedClearReq.ref)}/decide`, {
    decision: "dismiss",
  });
  await api("POST", `/requests/${encodeURIComponent(concernsClearReq.ref)}/decide`, {
    decision: "dismiss",
  });
  await api("POST", `/requests/${encodeURIComponent(errorReq.ref)}/decide`, {
    decision: "dismiss",
  });

  await ctx.close();
}

await browser.close();
if (errors.length) {
  console.log(`${errors.length} failure(s)`);
  process.exit(1);
}
console.log("all ok");
