// The rich description editor (WP-628): opening and closing it untouched
// leaves the text byte for byte as it was; the toolbar and Shift+Enter write
// markdown; text it can't keep (raw HTML) opens as markdown with a note; the
// toggle switches editors and keeps the text.
// Run after 01-signup-flow (user robin).
import { launchEngine } from "./engine.mjs";
import fs from "node:fs";
import { looks } from "./looks.mjs";
import { formattedSwitch, markdownBoxOf, toolbarOf, navigationAbort, pasteText, pasteFiles, comesTo, shape } from "./editor.mjs";
const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const H = { "X-Waypoint-Client": "web" };
const browser = await launchEngine();

async function login(ctx) {
  const page = await ctx.newPage();
  page.setDefaultTimeout(10000);
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");
  return page;
}

const MIXED = [
  "## Plan",
  "",
  "Intro with snake_case, file_name.txt, WP-12, @robin and [[Some Page]]; C:\\temp\\x and ~/bin.",
  "",
  "- one",
  "- two",
  "",
  "Tasks:",
  "",
  "- [ ] todo",
  "- [x] done",
  "",
  "```js",
  "const a_b = 1 * 2",
  "```",
  "",
  "See [the site](https://example.com) for more.",
].join("\n");
const HTML = "<details><summary>x</summary>y</details>";

{
  const ctx = await browser.newContext();
  const page = await login(ctx);
  const projects = await (
    await page.request.get(base + "/api/v1/projects", { headers: H })
  ).json();
  if (!projects.some((p) => p.key === "RICH"))
    await page.request.post(base + "/api/v1/projects", {
      headers: H,
      data: { name: "Rich editor", key: "RICH" },
    });
  await ctx.close();
}

for (const [width, scheme] of looks([
  [1280, "light"],
  [390, "dark"],
])) {
  const tag = `w${width}`;
  const ctx = await browser.newContext({
    viewport: { width, height: 900 },
    colorScheme: scheme,
  });
  const page = await login(ctx);
  page.on(
    "pageerror",
    (e) => navigationAbort(e.message) || fail(`${tag} pageerror: ${e.message}`),
  );
  const make = async (title, description) =>
    (
      await page.request.post(base + "/api/v1/issues", {
        headers: H,
        data: { project: "RICH", title: `${title} ${tag}`, description },
      })
    ).json();
  const desc = async (key) =>
    (
      await (
        await page.request.get(base + `/api/v1/issues/${key}`, { headers: H })
      ).json()
    ).description;
  const waitDesc = async (key, want, ms = 10000) => {
    const hit = typeof want === "function" ? want : (d) => d === want;
    const end = Date.now() + ms;
    let d = await desc(key);
    while (!hit(d) && Date.now() < end) {
      // wplint:ignore e2e-wait polling a value or proving a negative: there is nothing to wait on
      await page.waitForTimeout(40);
      d = await desc(key);
    }
    return d;
  };
  const field = page.getByRole("textbox", { name: "Description" });
  const richBox = page.locator(
    '[contenteditable="true"][aria-label="Description"]',
  );
  const mdBox = page.locator("textarea[aria-label=Description]");
  const note = page.getByText("Opened as markdown: this text has formatting");
  const settleClose = async () => {
    if ((await field.count()) > 0) await field.press("Escape");
    await page.waitForFunction(
      () => !document.querySelector('[aria-label="Description"]'),
    );
  };

  const a = await make("Mixed", MIXED);
  await page.goto(`${base}/issue/${a.key}`);
  await page.getByText("Intro with snake_case").click();
  await richBox.waitFor();
  ok(
    (await note.count()) === 0,
    `${tag} mixed markdown opens in the rich editor`,
  );
  await page.screenshot({ path: `${out}/rich-open-${tag}.png` });
  // wplint:ignore e2e-wait polling a value or proving a negative: there is nothing to wait on
  await page.waitForTimeout(2200);
  await settleClose();
  ok(
    (await desc(a.key)) === MIXED,
    `${tag} an untouched open and close keeps the text byte for byte`,
  );

  const b = await make("Bold", "alpha beta_gamma");
  await page.goto(`${base}/issue/${b.key}`);
  await page.getByText("alpha beta_gamma").click();
  await richBox.waitFor();
  await field.press("Control+End");
  await field.pressSequentially(" word");
  await field.press("Shift+Enter");
  await field.pressSequentially("next");
  await field.press("Enter");
  await field.pressSequentially("para");
  await field.press("Control+a");
  await toolbarOf(richBox).getByRole("button", { name: "Bold" }).click();
  const bd = await waitDesc(
    b.key,
    "**alpha beta_gamma word\nnext**\n\n**para**",
  );
  ok(
    bd === "**alpha beta_gamma word\nnext**\n\n**para**",
    `${tag} toolbar bold and breaks save markdown: ${JSON.stringify(bd)}`,
  );
  await settleClose();

  const c = await make("Word", "plain text");
  await page.goto(`${base}/issue/${c.key}`);
  await page.getByText("plain text").click();
  await richBox.waitFor();
  await field.press("Control+End");
  await field.pressSequentially(" word");
  await field.press("Shift+Control+ArrowLeft");
  await toolbarOf(richBox).getByRole("button", { name: "Bold" }).click();
  const cd = await waitDesc(c.key, "plain text **word**");
  ok(
    cd === "plain text **word**",
    `${tag} bold on a typed word saves **word**: ${JSON.stringify(cd)}`,
  );

  await settleClose();
  const t = await make("Tasks", "- [ ] first\n- [x] second");
  await page.goto(`${base}/issue/${t.key}`);
  await page.getByText("first").click({ position: { x: 40, y: 5 } });
  await richBox.waitFor();
  await richBox.locator("input[type=checkbox]").first().click();
  const td = await waitDesc(t.key, "- [x] first\n- [x] second");
  ok(
    td === "- [x] first\n- [x] second",
    `${tag} a task box toggles in the editor: ${JSON.stringify(td)}`,
  );
  await settleClose();

  const h = await make("Html", HTML);
  await page.goto(`${base}/issue/${h.key}`);
  await page.locator("summary").click();
  await mdBox.waitFor();
  ok(
    (await note.count()) === 1,
    `${tag} raw HTML opens as markdown with a note`,
  );
  ok(
    (await mdBox.inputValue()) === HTML,
    `${tag} the markdown editor holds the text as stored`,
  );
  await page.screenshot({ path: `${out}/html-note-${tag}.png` });
  await formattedSwitch(mdBox).click();
  await mdBox.waitFor();
  ok(
    (await note.count()) === 1,
    `${tag} switching back refuses while the text can't be kept`,
  );
  ok(
    (await page.evaluate(() => localStorage.getItem("wp.editor.mode"))) !==
      "rich",
    `${tag} a refused switch does not change the remembered editor`,
  );
  await settleClose();
  ok((await desc(h.key)) === HTML, `${tag} nothing changed`);

  const m = await make("Toggle", "**bold** text");
  await page.goto(`${base}/issue/${m.key}`);
  await page.locator(".prose-wp strong").click();
  await richBox.waitFor();
  await toolbarOf(richBox)
    .getByRole("button", { name: "Edit as markdown" })
    .click();
  await mdBox.waitFor();
  ok(
    (await mdBox.inputValue()) === "**bold** text",
    `${tag} markdown mode shows the source`,
  );
  await mdBox.press("Control+End");
  await mdBox.pressSequentially(" more");
  await formattedSwitch(mdBox).click();
  await richBox.waitFor();
  ok(
    (await richBox.evaluate((el) => el.innerHTML)).includes(
      "<strong>bold</strong>",
    ) && (await richBox.textContent()).includes("text more"),
    `${tag} switching back keeps the draft`,
  );
  await toolbarOf(richBox)
    .getByRole("button", { name: "Edit as markdown" })
    .click();
  await mdBox.waitFor();
  const md = await waitDesc(m.key, "**bold** text more");
  ok(
    md === "**bold** text more",
    `${tag} the draft saved: ${JSON.stringify(md)}`,
  );
  await settleClose();
  const m2 = await make("Remembered", "plain");
  await page.goto(`${base}/issue/${m2.key}`);
  await page.getByText("plain", { exact: true }).click();
  await mdBox.waitFor();
  ok(
    (await note.count()) === 0,
    `${tag} the chosen editor is remembered, without a note`,
  );
  await formattedSwitch(mdBox).click();
  await richBox.waitFor();

  const menu = page.getByRole("listbox", { name: "Mention someone" });
  const openRich = async (key, text) => {
    await page.goto(`${base}/issue/${key}`);
    await page.getByText(text, { exact: true }).click();
    await richBox.waitFor();
    await field.press("Control+End");
  };
  const mn = await make("Mention", "hello");
  await openRich(mn.key, "hello");
  await field.pressSequentially(" @rob");
  await menu.waitFor();
  ok(await menu.isVisible(), `${tag} typing @rob opens the mention menu`);
  await field.press("Enter");
  const mnd = await waitDesc(mn.key, (d) => d.includes("@robin"));
  ok(
    /^hello @robin\s*$/.test(mnd),
    `${tag} Enter picks the user: ${JSON.stringify(mnd)}`,
  );
  await settleClose();

  const mc = await make("Mention click", "hello");
  await openRich(mc.key, "hello");
  await field.pressSequentially(" @rob");
  await menu.waitFor();
  await field.press("Escape");
  ok(
    await menu.waitFor({ state: "hidden", timeout: 3000 }).then(() => true, () => false),
    `${tag} Escape closes the menu, not the editor`,
  );
  // The caret leaves the @rob and a click puts it back (a click that leaves it where it was moves nothing to react to).
  await field.press("Control+Home");
  const bb = await richBox.boundingBox();
  await richBox.click({ position: { x: bb.width - 12, y: 14 } });
  ok(
    await menu.waitFor({ timeout: 3000 }).then(() => true, () => false),
    `${tag} clicking the caret into @rob reopens the menu`,
  );
  await field.press("Escape");
  await settleClose();

  const ms = await make("Mention shift", "hello");
  await openRich(ms.key, "hello");
  await field.pressSequentially(" @rob");
  await menu.waitFor();
  await field.press("Shift+Enter");
  await field.pressSequentially("z");
  const msd = await waitDesc(ms.key, (d) => d.includes("z"));
  ok(
    msd === "hello @rob\nz",
    `${tag} Shift+Enter breaks the line instead of picking: ${JSON.stringify(msd)}`,
  );
  await settleClose();

  const mo = await make("Mention dot", "hello");
  await openRich(mo.key, "hello");
  await field.pressSequentially(" @.");
  // wplint:ignore e2e-wait polling a value or proving a negative: there is nothing to wait on
  await page.waitForTimeout(300);
  ok(!(await menu.isVisible()), `${tag} "@." opens no menu`);
  await settleClose();

  // The link control (WP-1556): Ctrl/Cmd+K over selected text opens the link
  // popover, not the command palette; Enter applies; an unsafe address is refused.
  const palette = page.getByPlaceholder(/Search issues, notes, terms/);
  const urlBox = page.getByRole("textbox", { name: "Link URL" });
  const lk = await make("Link control", "hello world");
  await openRich(lk.key, "hello world");
  await field.press("Shift+Control+ArrowLeft");
  await field.press("ControlOrMeta+k");
  await urlBox.waitFor();
  ok(
    (await palette.count()) === 0,
    `${tag} Ctrl+K in the editor opens the link popover, not the command palette`,
  );
  await urlBox.fill("javascript:alert(1)");
  await urlBox.press("Enter");
  ok(
    await page
      .getByRole("alert")
      .filter({ hasText: "A link starts with" })
      .waitFor({ timeout: 5000 })
      .then(() => true, () => false),
    `${tag} a javascript: address is refused with a message`,
  );
  // Past an autosave's pause (1.8 s), so a change the refusal made would show.
  const lkr = await waitDesc(lk.key, (d) => d !== "hello world", 3000);
  ok(lkr === "hello world", `${tag} and nothing is linked: ${JSON.stringify(lkr)}`);
  await urlBox.fill("https://example.com/docs");
  await urlBox.press("Enter");
  const lkd = await waitDesc(lk.key, (d) => d.includes("]("));
  ok(
    lkd === "hello [world](https://example.com/docs)",
    `${tag} Enter in the popover saves [text](url): ${JSON.stringify(lkd)}`,
  );
  ok(
    (await urlBox.count()) === 0 && (await richBox.count()) === 1,
    `${tag} the popover closes and the editor stays open`,
  );
  await settleClose();

  // With nothing selected the popover asks for the text too; text given with
  // no address is refused with a message, not dropped.
  const lt = await make("Link text only", "hello");
  await openRich(lt.key, "hello");
  await field.pressSequentially(" see ");
  await field.press("ControlOrMeta+k");
  const textBox = page.getByRole("textbox", { name: "Link text" });
  await textBox.fill("docs");
  await textBox.press("Enter");
  ok(
    await page
      .getByRole("alert")
      .filter({ hasText: "Give the link an address" })
      .waitFor({ timeout: 5000 })
      .then(() => true, () => false),
    `${tag} link text with no address is refused with a message`,
  );
  ok(
    (await textBox.count()) === 1 && (await textBox.inputValue()) === "docs",
    `${tag} ...and the popover keeps the text`,
  );
  await urlBox.fill("https://example.com/docs");
  await urlBox.press("Enter");
  const ltd = await waitDesc(lt.key, (d) => d.includes("]("));
  ok(
    ltd === "hello see [docs](https://example.com/docs)",
    `${tag} then given an address, the text goes in as the link: ${JSON.stringify(ltd)}`,
  );
  await settleClose();

  const PNG =
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
  const pastePng = (name) =>
    pasteFiles(richBox, [{ name, type: "image/png", b64: PNG }]);
  const slow = async (ms) =>
    page.route(/\/api\/v1\/attachments\?/, async (route) => {
      await new Promise((r) => setTimeout(r, ms));
      await route.continue();
    });
  const link = (n) =>
    new RegExp(`!\\[${n}\\]\\(/api/v1/attachments/\\d+/${n}\\)`);

  const up = await make("Upload", "pic");
  await openRich(up.key, "pic");
  await slow(500);
  const pasted = await pastePng("shot.png");
  ok(
    pasted.includes("Uploading shot.png"),
    `${tag} a pasted file shows a placeholder`,
  );
  const upd = await waitDesc(up.key, (d) => link("shot.png").test(d));
  ok(
    link("shot.png").test(upd) && !upd.includes("Uploading"),
    `${tag} a pasted file ends as an attachment link: ${JSON.stringify(upd)}`,
  );
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await settleClose();

  const us = await make("Upload switch", "pic");
  await openRich(us.key, "pic");
  await slow(1500);
  await pastePng("late.png");
  await toolbarOf(richBox)
    .getByRole("button", { name: "Edit as markdown" })
    .click();
  await mdBox.waitFor();
  await page
    .waitForFunction(
      () =>
        /late\.png\]\(\/api\/v1\/attachments\/\d+\//.test(
          document.querySelector("textarea[aria-label=Description]")?.value ??
            "",
        ),
      null,
      { timeout: 10000 },
    )
    .catch(() => {});
  const mv = await mdBox.inputValue();
  ok(
    link("late.png").test(mv) && !mv.includes("Uploading"),
    `${tag} an upload finishing after the switch to markdown lands in the text: ${JSON.stringify(mv)}`,
  );
  const usd = await waitDesc(us.key, (d) => link("late.png").test(d));
  ok(
    link("late.png").test(usd),
    `${tag} ...and is saved: ${JSON.stringify(usd)}`,
  );
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await settleClose();

  // Still in markdown: a file whose name holds "$&" lands as its own link (a
  // replacement string would read "$&" as the placeholder it replaces).
  const dollar = await make("Upload dollar", "pic");
  await page.goto(`${base}/issue/${dollar.key}`);
  await page.getByText("pic", { exact: true }).click();
  await mdBox.waitFor();
  await pasteFiles(mdBox, [{ name: "a$&b.png", type: "image/png", b64: PNG }], { atEnd: true });
  const dd = await waitDesc(dollar.key, (d) => /attachments\/\d+\//.test(d) && !d.includes("Uploading"));
  ok(
    /^pic\n!\[a\$&b\.png\]\(\/api\/v1\/attachments\/\d+\/a\$&b\.png\)\s*$/.test(dd),
    `${tag} a file named with "$&" lands as its own link: ${JSON.stringify(dd)}`,
  );
  await settleClose();

  // A ] or [ in a file's name can't end its placeholder's label: in markdown
  // it is escaped, in the formatted editor it is text (escaped when saved).
  const brk = await make("Upload brackets", "pic");
  await page.goto(`${base}/issue/${brk.key}`);
  await page.getByText("pic", { exact: true }).click();
  await mdBox.waitFor();
  await slow(1500);
  await pasteFiles(mdBox, [{ name: "a]b [c].png", type: "image/png", b64: PNG }], { atEnd: true });
  const brkHeld = await mdBox.inputValue();
  ok(
    brkHeld.includes("[Uploading a\\]b \\[c\\].png…]()"),
    `${tag} a placeholder in markdown escapes the brackets in the file's name: ${JSON.stringify(brkHeld)}`,
  );
  const brkd = await waitDesc(brk.key, (d) => /attachments\/\d+\//.test(d) && !d.includes("Uploading"));
  ok(
    /^pic\n!\[[^\n]*\]\(\/api\/v1\/attachments\/\d+\/[^\n]*\)\s*$/.test(brkd),
    `${tag} ...and the upload's link takes its place: ${JSON.stringify(brkd)}`,
  );
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await settleClose();
  await page.evaluate(() => localStorage.setItem("wp.editor.mode", "rich"));
  const brkr = await make("Upload brackets rich", "pic");
  await openRich(brkr.key, "pic");
  await slow(1500);
  const brkShown = await pastePng("a]b.png");
  ok(
    brkShown.includes("[Uploading a]b.png…]()"),
    `${tag} the formatted editor shows the name as it is: ${JSON.stringify(brkShown)}`,
  );
  const brkrd = await waitDesc(brkr.key, (d) => /attachments\/\d+\//.test(d) && !d.includes("Uploading"));
  ok(
    /^pic\s*!\[[^\n]*\]\(\/api\/v1\/attachments\/\d+\/[^\n]*\)\s*$/.test(brkrd),
    `${tag} ...and the upload's link takes its place there too: ${JSON.stringify(brkrd)}`,
  );
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await settleClose();
  await page.evaluate(() => localStorage.setItem("wp.editor.mode", "rich"));

  const ue = await make("Upload escape", "pic");
  await openRich(ue.key, "pic");
  await slow(1500);
  await pastePng("esc.png");
  await field.press("Escape");
  const ued = await waitDesc(ue.key, (d) => link("esc.png").test(d));
  ok(
    link("esc.png").test(ued) && !ued.includes("Uploading"),
    `${tag} an upload finishing after Escape is saved: ${JSON.stringify(ued)}`,
  );
  await page.reload();
  await page
    .locator('img[src*="esc.png"]')
    .first()
    .waitFor({ timeout: 8000 })
    .catch(() => {});
  ok(
    (await page.locator('img[src*="esc.png"]').count()) > 0 &&
      !(await page.content()).includes("Uploading esc.png"),
    `${tag} ...and shows after a reload`,
  );
  await page.unrouteAll({ behavior: "ignoreErrors" });

  // Playwright-WebKit never runs page.route for a multipart POST fetch (a probe routed GET and POST
  // /api/v1/attachments: only the GET hit the handler, the POST reached the server), so a routed 500 or
  // delay cannot be injected there. The by-hand upload with no routes is covered by the checks above.
  const routedUploads = process.env.RICH_TYPING_BROWSER !== "webkit";
  const uf = await make("Upload escape fail", "pic");
  await openRich(uf.key, "pic");
  if (routedUploads) {
    let refused;
    const failure = new Promise((r) => (refused = r));
    await page.route(/\/api\/v1\/attachments\?/, async (route) => {
      await new Promise((r) => setTimeout(r, 1500));
      await route.fulfill({
        status: 500,
        contentType: "application/json",
        body: '{"error":"nope"}',
      });
      refused();
    });
    await pastePng("bad.png");
    await field.press("Escape");
    const ufp = await waitDesc(uf.key, (d) => d.includes("Uploading bad.png"));
    const saved = ufp.includes("Uploading bad.png");
    ok(saved, `${tag} Escape during an upload saves its placeholder first: ${JSON.stringify(ufp)}`);
    // The placeholder goes only once the upload has failed: wait for the
    // failure, then for the text without it. A placeholder never saved (the
    // check above) leaves nothing for this one to see go, so it fails too.
    const failed = await Promise.race([
      failure.then(() => true),
      new Promise((r) => setTimeout(() => r(false), 10000)),
    ]);
    const ufd = await waitDesc(uf.key, (d) => !d.includes("Uploading"));
    ok(
      saved && failed && !ufd.includes("Uploading") && !ufd.includes("bad.png"),
      `${tag} an upload failing after Escape leaves no placeholder saved (failed: ${failed}): ${JSON.stringify(ufd)}`,
    );
    await page.unrouteAll({ behavior: "ignoreErrors" });
  }

  const ud = await make("Upload deleted", "pic");
  await openRich(ud.key, "pic");
  await slow(1200);
  await pastePng("gone.png");
  await field.press("Control+a");
  await field.press("Delete");
  await page
    .getByText(/attached but not inserted/)
    .waitFor({ timeout: 8000 })
    .catch(() => {});
  if (routedUploads) {
    ok(
      (await page.getByText(/attached but not inserted/).count()) > 0,
      `${tag} a placeholder deleted mid-upload says the file was attached but not inserted`,
    );
  }
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await settleClose();

  const ur = await make("Upload remade", "pic");
  await openRich(ur.key, "pic");
  await slow(1200);
  await pastePng("remade.png");
  await richBox.evaluate((el) => {
    const w = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
    for (let t = w.nextNode(); t; t = w.nextNode())
      if (t.data.includes("Uploading remade.png")) {
        t.replaceWith(document.createTextNode(t.data));
        break;
      }
  });
  await page
    .waitForFunction(
      () =>
        !!document.querySelector(
          '[aria-label="Description"] img[src*="remade.png"]',
        ),
      null,
      { timeout: 10000 },
    )
    .catch(() => {});
  ok(
    await richBox.evaluate(
      (el) => !!el.querySelector('img[src*="remade.png"]'),
    ),
    `${tag} an upload whose placeholder was remade shows in the editor`,
  );
  await field.pressSequentially("!");
  // The typed "!", not the one that starts the image's own markdown.
  const typedBang = (d) => d.replace(/!\[/g, "").includes("!");
  const urd = await waitDesc(
    ur.key,
    (d) => link("remade.png").test(d) && typedBang(d),
  );
  ok(
    link("remade.png").test(urd) && typedBang(urd) && !urd.includes("Uploading"),
    `${tag} ...and keeps its link after the next keystroke: ${JSON.stringify(urd)}`,
  );
  await page.unrouteAll({ behavior: "ignoreErrors" });
  await settleClose();

  if (routedUploads) {
    // The first file's upload lands last: each still fills its own place.
    const two = await make("Upload same name", "pic");
    await openRich(two.key, "pic");
    let sent = 0;
    await page.route(/\/api\/v1\/attachments\?/, async (route) => {
      if (sent++ === 0) await new Promise((r) => setTimeout(r, 1500));
      await route.continue();
    });
    const same = { name: "same.png", type: "image/png", b64: PNG };
    await pasteFiles(richBox, [same, same]);
    const ids = (d) => [...d.matchAll(/attachments\/(\d+)\/same\.png/g)].map((m) => +m[1]);
    const twod = await waitDesc(two.key, (d) => ids(d).length === 2 && !d.includes("Uploading"));
    ok(
      ids(twod).length === 2 && ids(twod)[0] > ids(twod)[1] && !twod.includes("Uploading"),
      `${tag} two files of one name keep their own places: ${JSON.stringify(twod)}`,
    );
    await page.unrouteAll({ behavior: "ignoreErrors" });
    await settleClose();

    // Literal placeholder text already in the draft is untouched, and Undo
    // after a finished or failed upload never brings the placeholder back.
    const lit = await make("Upload literal and undo", "[Uploading report.png…\\]()\n\nend");
    await openRich(lit.key, "end");
    await slow(600);
    await pastePng("report.png");
    const litd = await waitDesc(lit.key, (d) => link("report.png").test(d));
    ok(
      litd.startsWith("[Uploading report.png…\\]()\n\nend") && link("report.png").test(litd),
      `${tag} an upload leaves earlier literal placeholder text alone: ${JSON.stringify(litd)}`,
    );
    await field.press("ControlOrMeta+z");
    ok(
      await comesTo(
        richBox,
        ([el]) =>
          !el.querySelector('img[src*="report.png"]') &&
          el.textContent.replace(/[\u200b\ufeff]/g, "") === "[Uploading report.png…]()end",
      ),
      `${tag} Undo after a finished upload removes the image without restoring a placeholder: ${await shape(richBox)}`,
    );
    await page.unrouteAll({ behavior: "ignoreErrors" });
    await settleClose();

    // Submitting a comment while a pasted file is still uploading waits for
    // the upload and posts the real attachment link, not "[Uploading …]()".
    const cu = await make("Comment upload submit", "body");
    await page.goto(`${base}/issue/${cu.key}`);
    const commentBox = page.locator('[contenteditable="true"][aria-label="Comment"]');
    await commentBox.waitFor();
    await commentBox.click();
    await page.keyboard.type("see ");
    await slow(1000);
    await pasteFiles(commentBox, [{ name: "shot.png", type: "image/png", b64: PNG }]);
    const posted = page.waitForResponse(
      (r) => r.request().method() === "POST" && r.url().endsWith(`/api/v1/issues/${cu.key}/comments`),
    );
    await commentBox.press("ControlOrMeta+Enter");
    const commentBody = (await (await posted).json()).body;
    ok(
      link("shot.png").test(commentBody) && !commentBody.includes("Uploading"),
      `${tag} submitting a comment mid-upload waits and posts the attachment link: ${JSON.stringify(commentBody)}`,
    );
    await page.unrouteAll({ behavior: "ignoreErrors" });
  }

  // A trailing blank line typed in a formatted code block is kept on save.
  const cb = await make("Code block trailing blank", undefined);
  await page.goto(`${base}/issue/${cb.key}`);
  await page.getByRole("button", { name: "Add a description…", exact: true }).click();
  await richBox.waitFor();
  await toolbarOf(richBox).getByRole("button", { name: "Code block", exact: true }).click();
  await field.pressSequentially("hi");
  await field.press("Enter");
  const cbd = await waitDesc(cb.key, "```\nhi\n\n```", 6000);
  ok(
    cbd === "```\nhi\n\n```",
    `${tag} a trailing blank line in a code block is kept on save: ${JSON.stringify(cbd)}`,
  );
  await settleClose();

  const fence = await make("Fence before pieces", "lead\n\n[[Some Page]] and @robin");
  await openRich(fence.key, "lead");
  await field.press("Home");
  await page.keyboard.type("``` ");
  const fenced = "lead\n\n```\n[[Some Page]] and @robin\n```";
  const fd = await waitDesc(fence.key, fenced);
  ok(fd === fenced, `${tag} a fence opened before a wikilink and a mention keeps both: ${JSON.stringify(fd)}`);
  await settleClose();

  const prose = await make("Paste choices", "x");
  await openRich(prose.key, "x");
  await field.press("Control+a");
  await pasteText(richBox, "x**2 + y**2");
  // The pasted text shows as typed (bold would show "x2 + y2"), and no bold.
  ok(
    await comesTo(richBox, ([el]) => el.textContent.includes("x**2 + y**2") && !el.querySelector("strong")),
    `${tag} exponents in pasted prose are not read as bold: ${await shape(richBox)}`,
  );
  await field.press("Control+a");
  await pasteText(richBox, "1. see label", {
    html: '<p>1. see <a href="https://example.com/">label</a></p>',
  });
  ok(
    await comesTo(richBox, ([el]) => {
      const a = el.querySelectorAll('a[href="https://example.com/"]');
      return a.length === 1 && a[0].textContent === "label" && el.textContent.includes("see label");
    }),
    `${tag} pasted HTML keeps its link when its text looks like markdown: ${await shape(richBox)}`,
  );
  // A link pasted over a selection keeps where it goes, though its text is
  // another address (Tiptap's link-on-paste would link to the text's), whether
  // copied from outside or from another ProseMirror editor (data-pm-slice).
  await field.press("Control+a");
  await pasteText(richBox, "https://example.com/", {
    html: '<a href="https://example.org/">https://example.com/</a>',
  });
  ok(
    await comesTo(richBox, ([el]) => {
      const a = el.querySelectorAll("a");
      return a.length === 1 && a[0].getAttribute("href") === "https://example.org/";
    }),
    `${tag} a link pasted over a selection keeps its own address: ${await shape(richBox)}`,
  );
  await field.press("Control+a");
  await pasteText(richBox, "https://example.com/", {
    html: '<p data-pm-slice="1 1 []"><a href="https://example.org/">https://example.com/</a></p>',
  });
  ok(
    await comesTo(richBox, ([el]) => {
      const a = el.querySelectorAll("a");
      return a.length === 1 && a[0].getAttribute("href") === "https://example.org/";
    }),
    `${tag} a ProseMirror-copied link pasted over a selection keeps its own address: ${await shape(richBox)}`,
  );
  // Markdown holding a definition the editor can't show goes in as text.
  await field.press("Control+a");
  await pasteText(richBox, "# Notes\n\n[ref]: https://example.com/");
  ok(
    await comesTo(
      richBox,
      ([el]) => !el.querySelector("h1") && el.textContent.includes("[ref]: https://example.com/"),
    ),
    `${tag} pasted markdown with a link definition goes in as text: ${await shape(richBox)}`,
  );
  await settleClose();

  if (routedUploads) {
    // The New issue dialog: an edit made while its files upload is kept.
    await page.goto(`${base}/p/RICH/backlog`);
    await page.getByLabel("Add to backlog").waitFor();
    await page.locator("body").press("c");
    const dialog = page.getByRole("dialog");
    await dialog.getByLabel("Issue title").fill(`Files after create ${tag}`);
    await dialog.getByRole("textbox", { name: "Description" }).click();
    await page.keyboard.type("typed first");
    await pasteFiles(dialog.getByRole("textbox", { name: "Description" }), [
      { name: "new.png", type: "image/png", b64: PNG },
    ]);
    await slow(1500);
    const made = page.waitForResponse(
      (r) => r.request().method() === "POST" && new URL(r.url()).pathname === "/api/v1/issues",
    );
    await dialog.getByRole("button", { name: "Create issue" }).click();
    const { key } = await (await made).json();
    await page.request.patch(base + `/api/v1/issues/${key}`, {
      headers: H,
      data: { description: "edited meanwhile" },
    });
    const after = await waitDesc(key, (d) => link("new.png").test(d));
    ok(
      after.startsWith("edited meanwhile\n\n") && link("new.png").test(after),
      `${tag} an edit made while a new issue's file uploads is kept: ${JSON.stringify(after)}`,
    );
    await page.unrouteAll({ behavior: "ignoreErrors" });

    // The same dialog shown as markdown: a pasted file waits for the issue too.
    await page.goto(`${base}/p/RICH/backlog`);
    await page.getByLabel("Add to backlog").waitFor();
    await page.locator("body").press("c");
    const mdDialog = page.getByRole("dialog");
    await mdDialog.getByLabel("Issue title").fill(`Files as markdown ${tag}`);
    const mdRich = mdDialog.locator('[contenteditable="true"][aria-label="Description"]');
    await toolbarOf(mdRich).getByRole("button", { name: "Edit as markdown" }).click();
    const area = mdDialog.locator("textarea[aria-label=Description]");
    await area.fill("typed first");
    await pasteFiles(area, [{ name: "md.png", type: "image/png", b64: PNG }], { atEnd: true });
    await page.waitForFunction(() =>
      /!\[md\.png\]\(blob:/.test(document.querySelector("[role=dialog] textarea[aria-label=Description]")?.value ?? ""),
    );
    const mdMade = page.waitForResponse(
      (r) => r.request().method() === "POST" && new URL(r.url()).pathname === "/api/v1/issues",
    );
    await mdDialog.getByRole("button", { name: "Create issue" }).click();
    const mdRes = await mdMade;
    const mdBody = mdRes.request().postDataJSON();
    ok(
      !JSON.stringify(mdBody).includes("blob:"),
      `${tag} the create request holds no blob: address: ${JSON.stringify(mdBody.description)}`,
    );
    const mdAfter = await waitDesc((await mdRes.json()).key, (d) => link("md.png").test(d));
    ok(
      mdAfter.startsWith("typed first\n") && link("md.png").test(mdAfter) && !mdAfter.includes("blob:"),
      `${tag} a file pasted into the New issue dialog's markdown box lands on the new issue: ${JSON.stringify(mdAfter)}`,
    );
    await page.evaluate(() => localStorage.setItem("wp.editor.mode", "rich"));

    // A deferred video in the New issue dialog stays a <video> after switching
    // to markdown and back to formatted mode.
    await page.goto(`${base}/p/RICH/backlog`);
    await page.getByLabel("Add to backlog").waitFor();
    await page.locator("body").press("c");
    const vidDialog = page.getByRole("dialog");
    const vidRich = vidDialog.locator('[contenteditable="true"][aria-label="Description"]');
    await vidRich.waitFor();
    await vidRich.click();
    await pasteFiles(vidRich, [{ name: "clip.mp4", type: "video/mp4", b64: PNG }]);
    ok(
      await comesTo(vidRich, ([el]) => !!el.querySelector('video[src^="blob:"]')),
      `${tag} a pasted video in New issue shows as a video`,
    );
    await toolbarOf(vidRich).getByRole("button", { name: "Edit as markdown" }).click();
    const vidArea = vidDialog.locator("textarea[aria-label=Description]");
    await vidArea.waitFor();
    await formattedSwitch(vidArea).click();
    await vidRich.waitFor();
    ok(
      await comesTo(vidRich, ([el]) => !!el.querySelector('video[src^="blob:"]') && !el.querySelector('img[src^="blob:"]')),
      `${tag} a deferred video reopens as a video after switching to markdown and back: ${await shape(vidRich)}`,
    );
    await vidDialog.getByRole("button", { name: "Cancel" }).click();
  }

  const tools = [
    ["Italic", /^[*_]TXT[*_]$/],
    ["Heading 1", /^# TXT$/],
    ["Quote", /^> TXT$/],
    ["Bulleted list", /^[-*] TXT$/],
    ["Numbered list", /^1\. TXT$/],
    ["Code block", /^```\nTXT\n```$/],
  ];
  for (const [name, re] of tools) {
    const want = (d) =>
      new RegExp(re.source.replace("TXT", "hi")).test(d ?? "");
    const ei = await make(`Empty ${name}`, undefined);
    await page.goto(`${base}/issue/${ei.key}`);
    await page.getByRole("button", { name: "Add a description…", exact: true }).click();
    await richBox.waitFor();
    await toolbarOf(richBox).getByRole("button", { name, exact: true }).click();
    await field.pressSequentially("hi");
    const got = await waitDesc(ei.key, want, 6000);
    ok(want(got), `${tag} ${name} in an empty editor: ${JSON.stringify(got)}`);
    await settleClose();

    const wantFull = (d) =>
      new RegExp(re.source.replace("TXT", "plain")).test(d ?? "");
    const ni = await make(`Full ${name}`, "plain");
    await openRich(ni.key, "plain");
    await field.press("Control+a");
    await toolbarOf(richBox).getByRole("button", { name, exact: true }).click();
    const got2 = await waitDesc(ni.key, wantFull, 6000);
    ok(
      wantFull(got2),
      `${tag} ${name} on existing text: ${JSON.stringify(got2)}`,
    );
    await settleClose();
  }

  const un = await make("Underline", "plain");
  await openRich(un.key, "plain");
  await field.press("Control+a");
  await field.press("Control+u");
  ok(
    !(await richBox.evaluate((el) => !!el.querySelector("u"))),
    `${tag} Ctrl+U adds no underline`,
  );
  await settleClose();

  const dr = await make("Drop", "plain");
  await openRich(dr.key, "plain");
  await richBox.evaluate((el) => {
    const r = el.getBoundingClientRect();
    const dt = new DataTransfer();
    dt.setData("text/plain", "dropped words");
    dt.setData("text/html", "<h1 style='color:red'>dropped words</h1>");
    el.dispatchEvent(
      new DragEvent("drop", {
        dataTransfer: dt,
        clientX: r.right - 8,
        clientY: r.top + 12,
        bubbles: true,
        cancelable: true,
      }),
    );
  });
  ok(
    !(await richBox.evaluate((el) => !!el.querySelector("h1"))),
    `${tag} dropped HTML is not inserted as HTML`,
  );
  const drd = await waitDesc(dr.key, (d) => d.includes("dropped words"));
  ok(
    /^plain\s*dropped words$/.test(drd),
    `${tag} dropped text is inserted as text: ${JSON.stringify(drd)}`,
  );
  await settleClose();

  await settleClose();
  const e = await make("Empty", undefined);
  await page.goto(`${base}/issue/${e.key}`);
  const emptyBtn = page.getByRole("button", { name: "Add a description…", exact: true });
  await emptyBtn.waitFor();
  ok(
    (await page.getByRole("button", { name: /^Add a description/ }).count()) ===
      1 && (await emptyBtn.count()) === 1,
    `${tag} the empty-state button is just the short label`,
  );
  await page
    .getByRole("button", { name: "Add a description…", exact: true })
    .click();
  await richBox.waitFor();
  // An empty editor holds one empty paragraph, and the hint is that paragraph's ::before.
  const prompt = await richBox.evaluate((el) => {
    const p = el.firstElementChild;
    const c = getComputedStyle(p, "::before").content;
    // Firefox reports content: attr(x) unresolved; what it shows is x's value.
    const m = /^attr\(([\w-]+)\)$/.exec(c);
    return m ? JSON.stringify(p.getAttribute(m[1]) ?? "") : c;
  });
  ok(prompt !== "none" && prompt.length > 2, `${tag} an empty editor shows its prompt: ${prompt}`);
  ok(
    !prompt.replace(/^["']/, "").startsWith("Add a description"),
    `${tag} the in-field hint does not depend on the empty-state label: ${prompt}`,
  );
  ok(
    prompt.includes("@") && prompt.includes("paste or drop files"),
    `${tag} the in-field hint mentions @ and files: ${prompt}`,
  );
  await page.screenshot({ path: `${out}/empty-${tag}.png` });
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth > innerWidth,
  );
  ok(!overflow, `${tag} no horizontal scroll`);
  await ctx.close();

  // The editor's chunk refused: opening the description tries it, fails and
  // toasts, so a click on Edit formatted a moment later gets no toast of its
  // own. It is answered beside the button, and the text stays in markdown.
  // Service workers are blocked: the app's would serve the chunk unrouted.
  {
    const nctx = await browser.newContext({
      viewport: { width, height: 900 },
      colorScheme: scheme,
      serviceWorkers: "block",
    });
    await nctx.route(/\/assets\/module-[^/]*\.js(\?|$)/, (route) => route.abort());
    const npage = await login(nctx);
    npage.on("pageerror", (e) => navigationAbort(e.message) || fail(`${tag} pageerror: ${e.message}`));
    const nl = await (
      await npage.request.post(base + "/api/v1/issues", {
        headers: H,
        data: { project: "RICH", title: `Editor not loaded ${tag}`, description: "pic" },
      })
    ).json();
    await npage.goto(`${base}/issue/${nl.key}`);
    await npage.getByText("pic", { exact: true }).click();
    const nmd = npage.locator("textarea[aria-label=Description]");
    await nmd.waitFor();
    await formattedSwitch(nmd).click();
    ok(
      await npage
        .getByRole("status")
        .filter({ hasText: "didn't load. Try again" })
        .waitFor({ timeout: 5000 })
        .then(() => true, () => false),
      `${tag} Edit formatted says so when the editor won't load`,
    );
    const nrich = await npage.locator('[contenteditable="true"][aria-label="Description"]').count();
    ok(
      (await nmd.count()) === 1 && nrich === 0 && (await nmd.inputValue()) === "pic",
      `${tag} ...and the text stays in markdown (${await nmd.count()} markdown, ${nrich} formatted)`,
    );
    // The same in a form field: the new-comment box (MarkdownField).
    const cbox = npage.locator("textarea[aria-label=Comment]");
    await cbox.waitFor();
    const cfield = markdownBoxOf(cbox);
    await formattedSwitch(cbox).click();
    ok(
      await cfield
        .getByRole("status")
        .filter({ hasText: "didn't load. Try again" })
        .waitFor({ timeout: 5000 })
        .then(() => true, () => false),
      `${tag} the comment box's Edit formatted says so too`,
    );
    ok(
      (await cbox.count()) === 1 &&
        (await npage.locator('[contenteditable="true"][aria-label=Comment]').count()) === 0,
      `${tag} ...and the comment box stays in markdown`,
    );
    await nctx.close();
  }

  // Where storage refuses writes (private mode) the markdown choice still
  // holds for the next edit (WP-1781).
  const pctx = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: scheme });
  await pctx.addInitScript(() => {
    Storage.prototype.setItem = () => {
      throw new DOMException("full", "QuotaExceededError");
    };
  });
  const ppage = await login(pctx);
  ppage.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  const pm = await (
    await ppage.request.post(base + "/api/v1/issues", {
      headers: H,
      data: { project: "RICH", title: `Private ${tag}`, description: "**bold** text" },
    })
  ).json();
  await ppage.goto(`${base}/issue/${pm.key}`);
  await ppage.locator(".prose-wp strong").click();
  const prich = ppage.locator('[contenteditable="true"][aria-label="Description"]');
  await prich.waitFor();
  // The description editor's own Edit as markdown button makes the choice.
  await toolbarOf(prich).getByRole("button", { name: "Edit as markdown" }).click();
  await ppage.locator("textarea[aria-label=Description]").waitFor();
  await ppage.getByRole("textbox", { name: "Description" }).press("Escape");
  await ppage.waitForFunction(() => !document.querySelector('[aria-label="Description"]'));
  await ppage.locator(".prose-wp strong").click();
  await ppage.locator("textarea[aria-label=Description]").waitFor();
  ok(
    (await ppage.locator('[contenteditable="true"][aria-label="Description"]').count()) === 0,
    `${tag} with storage refusing writes, the next edit opens in the markdown editor`,
  );
  await ppage.getByRole("textbox", { name: "Description" }).press("Escape");
  await pctx.close();
}

if (errors.length) {
  console.log(`${errors.length} failed`);
  process.exit(1);
}
await browser.close();
