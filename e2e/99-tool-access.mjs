// Tool access (WP-2808), end to end: a person sets in Settings which models
// may use SSH, and the real `wp hook claude-guard` refuses or allows the
// command by the calling model's name and effort, in a session they drive and
// in an unattended one. Also: restore defaults, a model and a tool of their
// own, the "check a model" box, and an agent with their token refused a change.
// Desktop and 390px. Needs user robin (run 01-signup-flow first) and
// WP_BIN or bin/cli.
import { chromium } from "playwright";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { looks } from "./looks.mjs";

const [base, out] = process.argv.slice(2);
fs.mkdirSync(out, { recursive: true });
const errors = [];
const fail = (m) => (console.log("FAIL", m), errors.push(m));
const ok = (c, m) => (c ? console.log("ok  ", m) : fail(m));
const arch = process.arch === "x64" ? "amd64" : process.arch;
const wp = process.env.WP_BIN || path.resolve(`../bin/cli/wp-${process.platform}-${arch}`);
const browser = await chromium.launch();

for (const [width, scheme] of looks([
  [1280, "light"],
  [390, "dark"],
])) {
  const tag = `${width}/${scheme}`;
  const ctx = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: scheme });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on("pageerror", (e) => fail(`${tag} pageerror: ${e.message}`));
  await page.goto(base + "/login");
  await page.getByLabel("Username or email").fill("robin");
  await page.getByLabel("Password").fill("correct horse battery");
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL(base + "/");
  const H = { "X-Waypoint-Client": "web" };
  const { token } = await (
    await page.request.post(base + "/api/v1/me/tokens", { headers: H, data: { name: `tools ${tag}` } })
  ).json();

  // A machine of robin's, as wp login leaves it.
  const home = path.join(out, `home-${width}`);
  const cfg = path.join(home, "cfg");
  fs.mkdirSync(cfg, { recursive: true });
  fs.writeFileSync(path.join(cfg, "config.json"), JSON.stringify({ server: base, token }), { mode: 0o600 });
  const hook = (args, event, env = {}) =>
    execFileSync(wp, ["hook", ...args], {
      input: JSON.stringify({ session_id: `tools-${width}`, cwd: home, ...event }),
      env: { PATH: process.env.PATH, HOME: home, WAYPOINT_CONFIG_DIR: cfg, ...env },
      encoding: "utf8",
    });
  // A prompt brings the policy, as in any session.
  const prompt = () => hook(["claude-event"], { hook_event_name: "UserPromptSubmit", prompt: "go on" });
  const ssh = (model, level, env) =>
    !hook(
      ["claude-guard"],
      { hook_event_name: "PreToolUse", tool_name: "Bash", tool_input: { command: "ssh web1.example uptime" }, model, effort: { level } },
      env,
    ).includes('"permissionDecision":"deny"');
  const autopilot = { WP_TASK: "WAYP-1" };

  prompt();
  ok(fs.existsSync(path.join(cfg, "tool-access.json")), `${tag} the hooks have the policy after a prompt`);
  ok(ssh("claude-opus-5-6", "high"), `${tag} opus on high may ssh`);
  ok(!ssh("claude-opus-5-6", "medium"), `${tag} opus on medium may not`);
  ok(ssh("gemini-4-neon-medium"), `${tag} neon on medium may`);
  ok(!ssh("deepseek-v4.1", "max"), `${tag} deepseek may not`);
  ok(ssh("claude-opus-5-6", "high", autopilot), `${tag} autopilot: opus on high may`);
  ok(!ssh("claude-opus-5-6", "low", autopilot), `${tag} autopilot: opus on low may not`);

  await page.goto(base + "/settings?tab=tools");
  const card = page.getByRole("region", { name: "SSH and other machines" });
  await card.waitFor();
  const pick = async (label, option) => {
    await page.getByRole("combobox", { name: label }).click();
    const saved = page.waitForResponse((r) => r.request().method() === "PATCH" && r.url().endsWith("/me/tool-access"));
    await page.getByRole("option", { name: option, exact: true }).click();
    ok((await saved).ok(), `${tag} saved ${label}: ${option}`);
  };
  const noSideways = async (what) =>
    ok(!(await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)), `${tag} ${what}: no sideways scroll`);
  await noSideways("defaults");
  await page.screenshot({ path: `${out}/defaults-${width}.png`, fullPage: true });

  await pick("SSH and other machines: Opus", "Never");
  await pick("SSH and other machines: Sonnet", "High or higher");
  const auto = card.getByRole("switch", { name: "Allow SSH and other machines in autopilot" });
  await auto.click();
  await page.waitForFunction((el) => el.getAttribute("aria-checked") === "false", await auto.elementHandle());
  await page.screenshot({ path: `${out}/changed-${width}.png`, fullPage: true });
  prompt();
  ok(!ssh("claude-opus-5-6", "max"), `${tag} opus may not after "Never"`);
  ok(ssh("claude-sonnet-5-6", "high"), `${tag} sonnet may after "High or higher"`);
  ok(!ssh("claude-sonnet-5-6", "medium"), `${tag} sonnet on medium may not`);
  ok(!ssh("claude-sonnet-5-6", "high", autopilot), `${tag} autopilot off: a person has to`);

  await page.getByRole("textbox", { name: "Model to check" }).fill("claude-sonnet-5-6");
  await page.getByRole("button", { name: "Check", exact: true }).click();
  const list = page.getByRole("list", { name: "What claude-sonnet-5-6 may use" });
  await list.waitFor();
  const sshCheck = list.getByRole("listitem").filter({ hasText: "SSH" });
  ok(await sshCheck.getByLabel("Allowed", { exact: true }).isVisible(), `${tag} the check says so too`);

  await card.getByRole("button", { name: "Another model" }).click();
  await page.getByRole("textbox", { name: "Model to add to SSH and other machines" }).fill("Opus 5.6");
  await card.getByRole("button", { name: "Add", exact: true }).click();
  const opus56Box = card.getByRole("combobox", { name: "SSH and other machines: Opus 5.6" });
  await opus56Box.waitFor();
  await opus56Box.click();
  ok((await page.getByRole("option", { name: "Same as others", exact: true }).count()) === 0, `${tag} custom model row omits misleading "Same as others"`);
  await page.keyboard.press("Escape");
  prompt();
  ok(ssh("claude-opus-5-6", "high") && !ssh("claude-opus-5-5", "high"), `${tag} a version's own level wins over its family's`);

  await page.getByRole("button", { name: "Add a tool" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Name").fill("Terraform");
  await dialog.getByLabel("Commands and tools, one per line").fill("terraform\ntofu");
  await page.screenshot({ path: `${out}/add-${width}.png` });
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  const own = page.getByRole("region", { name: "Terraform" });
  await own.getByRole("button", { name: /Terraform/ }).first().click();
  await pick("Terraform: Every other model", "Never");
  await page.screenshot({ path: `${out}/custom-${width}.png`, fullPage: true });
  await noSideways("changed");
  // Re-adding an existing custom tool warns and offers "Replace commands".
  await page.getByRole("button", { name: "Add a tool" }).click();
  await dialog.getByLabel("Name").fill("terraform");
  ok(await dialog.getByText(/already exists/i).isVisible(), `${tag} duplicate custom tool warns before replacing`);
  ok(await dialog.getByRole("button", { name: "Replace commands", exact: true }).isVisible(), `${tag} duplicate custom tool labels button Replace commands`);
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  prompt();
  const tf = hook(["claude-guard"], { hook_event_name: "PreToolUse", tool_name: "Bash", tool_input: { command: "terraform apply" }, model: "grok-5" });
  ok(tf.includes('"deny"'), `${tag} a tool of their own is limited`);

  // The same settings from the command line: a person's shell may, an agent's not.
  const cli = (args, env = {}) => {
    try {
      return execFileSync(wp, ["tool-access", ...args], {
        cwd: home, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
        env: { PATH: process.env.PATH, HOME: home, WAYPOINT_CONFIG_DIR: cfg, ...env },
      });
    } catch (e) {
      return `refused: ${e.stderr}`;
    }
  };
  const agentSet = cli(["set", "ssh", "grok", "any"], { CLAUDECODE: "1" });
  ok(agentSet.startsWith("refused"), `${tag} wp tool-access set in an agent's shell is refused`);
  const personSet = cli(["set", "ssh", "grok", "medium"]);
  prompt();
  ok(ssh("grok-5", "medium") && !ssh("grok-5", "low"), `${tag} wp tool-access set: ${personSet.trim().split("\n")[0]}`);
  ok(/Grok/.test(cli(["show", "ssh"])) && /^ssh +no/m.test(cli(["check", "grok-5", "--effort", "low"])), `${tag} wp tool-access show and check`);

  const agent = await fetch(base + "/api/v1/me/tool-access", {
    method: "PATCH",
    headers: { Authorization: `Bearer ${token}`, "X-Waypoint-Agent": "claude", "Content-Type": "application/json" },
    body: JSON.stringify({ tool: "ssh", model: "haiku", level: "any" }),
  });
  ok(agent.status === 403, `${tag} an agent may not change it (${agent.status})`);

  await own.getByRole("button", { name: "Remove tool" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Remove", exact: true }).click();
  await own.waitFor({ state: "detached" });
  await page.reload();
  await card.getByRole("button", { name: "Restore defaults" }).click();
  await card.getByText("Changed", { exact: true }).waitFor({ state: "detached" });
  prompt();
  ok(ssh("claude-opus-5-6", "high") && !ssh("claude-sonnet-5-6", "high"), `${tag} defaults are back`);
  await ctx.close();
}
await browser.close();
if (errors.length) {
  console.log(`${errors.length} failed`);
  process.exit(1);
}
console.log("tool access: all ok");
