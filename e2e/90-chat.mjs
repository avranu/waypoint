// Embedded wp-chat route (/chat): disabled setup state, enabled same-site
// iframe + nav visibility + CSP frame-src, cross-site cookie warning banner,
// and mobile FAB exclusion. Desktop (1280px light) and mobile (390px dark).
// Run after 01-signup-flow (user robin).
import { chromium } from "playwright";
import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));

const bin = process.env.BIN || path.resolve("../bin/waypoint");
const seedDir = process.env.DIR || path.dirname(out);
const seedDB = path.join(seedDir, "wp.db");

function freePort() {
  return new Promise((resolve, reject) => {
    const s = net.createServer();
    s.listen(0, "127.0.0.1", () => {
      const { port } = s.address();
      s.close(() => resolve(port));
    });
    s.on("error", reject);
  });
}

const liveChildren = new Set();
function killAllChildren() {
  for (const child of liveChildren) {
    if (child.exitCode === null) {
      try {
        child.kill("SIGKILL");
      } catch {
        // already exited
      }
    }
  }
}
process.on("exit", killAllChildren);
for (const sig of ["SIGTERM", "SIGINT"]) {
  process.on(sig, () => {
    killAllChildren();
    process.exit(sig === "SIGTERM" ? 143 : 130);
  });
}

// Start a real Waypoint server backed by a consistent copy of the seeded DB,
// configured with the given WAYPOINT_BASE_URL and WAYPOINT_CHAT_URL.
async function startWaypoint({ chatURL, baseHost }) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "wp-chat-e2e-"));
  let child;
  const cleanup = async () => {
    if (child && child.exitCode === null) {
      child.kill("SIGTERM");
      await new Promise((resolve) => {
        const t = setTimeout(() => {
          child.kill("SIGKILL");
          resolve();
        }, 5000);
        child.once("exit", () => {
          clearTimeout(t);
          resolve();
        });
      });
    }
    if (child) liveChildren.delete(child);
    fs.rmSync(dir, { recursive: true, force: true });
  };

  try {
    const dbPath = path.join(dir, "wp.db");
    execFileSync(bin, ["backup", dbPath], {
      env: { ...process.env, WAYPOINT_DB: seedDB },
      stdio: "pipe",
    });
    const port = await freePort();
    const baseURL = `http://${baseHost}:${port}`;
    const log = fs.openSync(path.join(dir, "server.log"), "w");
    try {
      child = spawn(bin, ["serve"], {
        env: {
          ...process.env,
          WAYPOINT_DB: dbPath,
          WAYPOINT_ADDR: `127.0.0.1:${port}`,
          WAYPOINT_BASE_URL: baseURL,
          WAYPOINT_CHAT_URL: chatURL,
          WAYPOINT_BACKUP_DIR: "off",
          WAYPOINT_LOG_DIR: "off",
          WAYPOINT_LOG_FORMAT: "text",
          WAYPOINT_TRUST_PROXY: "127.0.0.1",
        },
        stdio: ["ignore", log, log],
      });
      liveChildren.add(child);
      child.once("exit", () => liveChildren.delete(child));
    } finally {
      fs.closeSync(log);
    }

    const deadline = Date.now() + 15000;
    let ready = false;
    while (Date.now() < deadline) {
      if (child.exitCode !== null) {
        const text = fs.readFileSync(path.join(dir, "server.log"), "utf8");
        throw new Error(
          `waypoint server exited early (${child.exitCode}):\n${text}`,
        );
      }
      try {
        const res = await fetch(`http://127.0.0.1:${port}/healthz`);
        if (res.ok) {
          ready = true;
          break;
        }
      } catch {
        // retry until ready
      }
      await new Promise((r) => setTimeout(r, 100));
    }
    if (!ready) {
      throw new Error("waypoint chat test server did not become healthy");
    }

    return { baseURL, stop: cleanup };
  } catch (err) {
    await cleanup();
    throw err;
  }
}

// Lightweight local mock for wp-chat so the iframe loads real content.
let allowedAncestors = "";
let mockChat;
let sameSiteSrv;
let crossSiteSrv;
let browser;

async function login(ctx, origin) {
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  await page.goto(origin + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(origin + "/");
  return page;
}

async function checkNoOverflow(page, label) {
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - window.innerWidth,
  );
  ok(overflow <= 0, `${label}: no horizontal overflow (${overflow}px)`);
}

try {
  mockChat = http.createServer((req, res) => {
    res.writeHead(200, {
      "Content-Type": "text/html; charset=utf-8",
      "Content-Security-Policy": `frame-ancestors ${allowedAncestors}`,
    });
    res.end(
      "<!doctype html><html><body style='margin:0;padding:16px;font-family:sans-serif'><main><h1>Mock wp-chat</h1><p>Frame loaded cleanly.</p></main></body></html>",
    );
  });
  await new Promise((resolve) => mockChat.listen(0, "127.0.0.1", resolve));
  const mockChatUrl = `http://127.0.0.1:${mockChat.address().port}`;

  sameSiteSrv = await startWaypoint({
    chatURL: mockChatUrl,
    baseHost: "127.0.0.1",
  });
  crossSiteSrv = await startWaypoint({
    chatURL: mockChatUrl,
    baseHost: "localhost",
  });
  allowedAncestors = `${sameSiteSrv.baseURL} ${crossSiteSrv.baseURL}`;

  browser = await chromium.launch();
  for (const [width, scheme] of [
    [1280, "light"],
    [390, "dark"],
  ]) {
    const tag = `w${width}`;
    const isDesktop = width >= 768;

    // 1. Default disabled state (runner's server without WAYPOINT_CHAT_URL).
    {
      const ctx = await browser.newContext({
        viewport: { width, height: 900 },
        colorScheme: scheme,
      });
      const page = await login(ctx, base);
      page.on("pageerror", (e) =>
        fail(`${tag} disabled pageerror: ${e.message}`),
      );
      page.on("console", (m) => {
        if (m.type() === "error") fail(`${tag} disabled console: ${m.text()}`);
      });

      const cfgRes = await page.request.get(base + "/api/v1/chat/config");
      ok(cfgRes.status() === 200, `${tag}: /api/v1/chat/config returns 200`);
      const cfgBody = await cfgRes.json();
      ok(cfgBody.enabled === false, `${tag}: chat disabled by default`);

      if (isDesktop) {
        const navChat = page.locator("aside a[href='/chat']");
        ok(
          (await navChat.count()) === 0,
          `${tag}: Chat nav hidden when disabled`,
        );
      } else {
        await page.getByRole("button", { name: "Projects" }).click();
        await page.getByRole("link", { name: "Agents" }).waitFor();
        ok(
          (await page.locator("a[href='/chat']").count()) === 0,
          `${tag}: Chat mobile popover link hidden when disabled`,
        );
        await page.keyboard.press("Escape");
      }

      await page.goto(base + "/chat");
      await page.getByText("Embedded chat is not configured").waitFor();
      ok(
        await page.getByText("WAYPOINT_CHAT_URL").isVisible(),
        `${tag}: disabled state mentions WAYPOINT_CHAT_URL`,
      );
      ok(
        await page.getByText("T3CODE_ALLOWED_FRAME_ANCESTORS").isVisible(),
        `${tag}: disabled state mentions T3CODE_ALLOWED_FRAME_ANCESTORS`,
      );
      ok(
        (await page.locator("iframe[title='Waypoint Chat']").count()) === 0,
        `${tag}: no iframe when disabled`,
      );
      if (!isDesktop) {
        ok(
          (await page.getByRole("button", { name: "New issue" }).count()) === 0,
          `${tag}: mobile FAB hidden on /chat`,
        );
      }
      await checkNoOverflow(page, `${tag} disabled`);
      await page.screenshot({ path: `${out}/${tag}-chat-disabled.png` });
      await ctx.close();
    }

    // 2. Enabled same-site state (real server with WAYPOINT_CHAT_URL on 127.0.0.1).
    {
      const ctx = await browser.newContext({
        viewport: { width, height: 900 },
        colorScheme: scheme,
      });
      const page = await login(ctx, sameSiteSrv.baseURL);
      page.on("pageerror", (e) =>
        fail(`${tag} enabled pageerror: ${e.message}`),
      );
      page.on("console", (m) => {
        if (m.type() === "error") fail(`${tag} enabled console: ${m.text()}`);
      });

      const cfgRes = await page.request.get(
        sameSiteSrv.baseURL + "/api/v1/chat/config",
      );
      const cfgBody = await cfgRes.json();
      ok(
        cfgBody.enabled === true &&
          cfgBody.url === mockChatUrl &&
          cfgBody.same_site === true,
        `${tag}: same-site server reports enabled=true same_site=true`,
      );

      if (isDesktop) {
        const navChat = page.locator("aside a[href='/chat']");
        await navChat.waitFor();
        ok(await navChat.isVisible(), `${tag}: Chat nav visible when enabled`);
        await navChat.click();
      } else {
        await page.getByRole("button", { name: "Projects" }).click();
        const navChat = page.getByRole("link", { name: "Chat", exact: true });
        await navChat.waitFor();
        ok(
          await navChat.isVisible(),
          `${tag}: Chat mobile link visible when enabled`,
        );
        await navChat.click();
      }

      await page.waitForURL(sameSiteSrv.baseURL + "/chat");
      const iframe = page.locator("iframe[title='Waypoint Chat']");
      await iframe.waitFor();
      ok(
        (await iframe.getAttribute("src")) === mockChatUrl,
        `${tag}: iframe src matches configured url`,
      );
      ok(
        (await iframe.getAttribute("allow")) ===
          "clipboard-read; clipboard-write",
        `${tag}: iframe allows clipboard`,
      );
      const frame = page.frameLocator("iframe[title='Waypoint Chat']");
      await frame.getByText("Mock wp-chat").waitFor();
      ok(true, `${tag}: iframe rendered mock wp-chat content under real CSP`);

      const box = await iframe.boundingBox();
      ok(
        box !== null && box.height > 500,
        `${tag}: iframe fills viewport height (${box?.height}px)`,
      );

      const openLink = page.getByRole("link", { name: "Open in new tab" });
      ok(
        (await openLink.getAttribute("href")) === mockChatUrl &&
          (await openLink.getAttribute("target")) === "_blank" &&
          (await openLink.getAttribute("rel")) === "noopener noreferrer",
        `${tag}: Open in new tab link has safe attributes`,
      );
      ok(
        (await page.getByRole("alert").count()) === 0,
        `${tag}: no cross-site warning when same_site=true`,
      );
      if (!isDesktop) {
        ok(
          (await page.getByRole("button", { name: "New issue" }).count()) === 0,
          `${tag}: mobile FAB hidden on enabled /chat`,
        );
      }
      await checkNoOverflow(page, `${tag} enabled`);
      await page.screenshot({ path: `${out}/${tag}-chat-enabled.png` });

      // Once loaded, chatConfig is locked to the document (no refetch on focus/visibilitychange, iframe stays mounted).
      let postLoadHits = 0;
      await page.route("**/api/v1/chat/config", (route) => {
        postLoadHits++;
        return route.fulfill({
          status: 502,
          contentType: "application/json",
          body: JSON.stringify({ error: "bad gateway" }),
        });
      });
      await page.evaluate(() => {
        window.dispatchEvent(new Event("visibilitychange"));
      });
      ok(
        postLoadHits === 0 &&
          (await iframe.isVisible()) &&
          (await frame.getByText("Mock wp-chat").isVisible()),
        `${tag}: chatConfig stays memoized on focus without unmounting iframe`,
      );
      await ctx.close();
    }

    // 2b. Failed initial /api/v1/chat/config load recovers automatically on window focus (audit 2769.1).
    if (isDesktop) {
      const ctx = await browser.newContext({
        viewport: { width, height: 900 },
        colorScheme: scheme,
      });
      let failedAttempts = 0;
      let recovered = false;
      let resolveThreeFailed;
      const threeFailed = new Promise((r) => {
        resolveThreeFailed = r;
      });
      ctx.on("response", (res) => {
        if (
          res.url().includes("/api/v1/chat/config") &&
          res.status() === 502 &&
          ++failedAttempts >= 3
        ) {
          resolveThreeFailed();
        }
      });
      await ctx.route("**/api/v1/chat/config", (route) => {
        if (!recovered) {
          return route.fulfill({
            status: 502,
            contentType: "application/json",
            body: JSON.stringify({ error: "bad gateway" }),
          });
        }
        return route.continue();
      });
      const page = await login(ctx, sameSiteSrv.baseURL);
      page.on("pageerror", (e) =>
        fail(`${tag} recovery pageerror: ${e.message}`),
      );
      // Wait for initial request + 2 retries (3 total 502 responses) to settle in error state.
      await threeFailed;
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(r)));
      ok(
        failedAttempts >= 3 &&
          (await page.locator("aside a[href='/chat']").count()) === 0,
        `${tag}: failed initial chatConfig leaves Chat nav hidden (${failedAttempts} failed attempts)`,
      );
      recovered = true;
      const recoveryResp = page.waitForResponse(
        (res) =>
          res.url().includes("/api/v1/chat/config") && res.status() === 200,
      );
      await page.evaluate(() =>
        window.dispatchEvent(new Event("visibilitychange")),
      );
      await recoveryResp;
      await page.locator("aside a[href='/chat']").waitFor();
      ok(
        await page.locator("aside a[href='/chat']").isVisible(),
        `${tag}: Chat nav recovers automatically on window focus after initial load failure`,
      );
      await ctx.close();
    }

    // 3. Enabled cross-site state (real server on localhost framing 127.0.0.1).
    {
      const ctx = await browser.newContext({
        viewport: { width, height: 900 },
        colorScheme: scheme,
      });
      const page = await login(ctx, crossSiteSrv.baseURL);
      page.on("pageerror", (e) =>
        fail(`${tag} cross-site pageerror: ${e.message}`),
      );
      page.on("console", (m) => {
        if (m.type() === "error")
          fail(`${tag} cross-site console: ${m.text()}`);
      });

      const cfgRes = await page.request.get(
        crossSiteSrv.baseURL + "/api/v1/chat/config",
      );
      const cfgBody = await cfgRes.json();
      ok(
        cfgBody.enabled === true &&
          cfgBody.url === mockChatUrl &&
          cfgBody.same_site === false,
        `${tag}: cross-site server reports enabled=true same_site=false`,
      );

      await page.goto(crossSiteSrv.baseURL + "/chat");
      const banner = page.getByRole("alert");
      await banner.waitFor();
      ok(
        await banner.getByText("SameSite=Lax").isVisible(),
        `${tag}: cross-site warning mentions SameSite=Lax`,
      );
      const iframe = page.locator("iframe[title='Waypoint Chat']");
      await iframe.waitFor();
      const frame = page.frameLocator("iframe[title='Waypoint Chat']");
      await frame.getByText("Mock wp-chat").waitFor();
      ok(
        await iframe.isVisible(),
        `${tag}: iframe remains visible and loaded with cross-site warning`,
      );
      await checkNoOverflow(page, `${tag} cross-site`);
      await page.screenshot({ path: `${out}/${tag}-chat-cross-site.png` });

      await page
        .getByRole("button", { name: "Dismiss cross-site warning" })
        .click();
      ok(
        (await page.getByRole("alert").count()) === 0,
        `${tag}: cross-site warning dismissible`,
      );
      ok(
        await iframe.isVisible(),
        `${tag}: iframe stays visible after dismiss`,
      );
      await ctx.close();
    }
  }
} finally {
  await browser?.close();
  await sameSiteSrv?.stop();
  await crossSiteSrv?.stop();
  if (mockChat?.listening) {
    await new Promise((resolve) => mockChat.close(resolve));
  }
}

if (errors.length) {
  console.log(`${errors.length} failure(s)`);
  process.exit(1);
}
