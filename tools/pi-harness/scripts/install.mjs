#!/usr/bin/env node
/**
 * Idempotent installer for the Waypoint-Pi Custom Harness.
 *
 * Installs into ~/.pi/agent/ (or $PI_CODING_AGENT_DIR):
 * - Symlinks or copies extensions/waypoint-harness/ -> tools/pi-harness
 * - Writes/merges models.json (OpenLLMs, OpenLLMs-Anthropic, Basalt-eshu, Ollama-eshu)
 * - Writes/merges auth.json with secret-free `!cat ...` command hooks (mode 0600; never overwrites user OAuth/API credentials)
 * - Writes/merges settings.json with optimal tools, compaction, retries, and skill paths
 */
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const harnessRoot = path.resolve(__dirname, "..");
const home = process.env.HOME || os.homedir();
const agentDir = process.env.PI_CODING_AGENT_DIR || path.join(home, ".pi", "agent");
const extDir = path.join(agentDir, "extensions");
const targetExtDir = path.join(extDir, "waypoint-harness");

function readJsonSafe(filePath) {
  try {
    if (!fs.existsSync(filePath)) return {};
    return JSON.parse(fs.readFileSync(filePath, "utf8"));
  } catch {
    return {};
  }
}

function writeJsonAtomic(filePath, data, mode = 0o644) {
  fs.mkdirSync(path.dirname(filePath), { recursive: true });
  const tmp = `${filePath}.tmp.${process.pid}`;
  fs.writeFileSync(tmp, `${JSON.stringify(data, null, 2)}\n`, { mode });
  fs.renameSync(tmp, filePath);
}

// 1. Install extension directory (copy self-contained files so it survives worktree cleanup!)
fs.mkdirSync(targetExtDir, { recursive: true });
const copyFiles = ["package.json"];
for (const rel of copyFiles) {
  fs.copyFileSync(path.join(harnessRoot, rel), path.join(targetExtDir, rel));
}
const srcOut = path.join(targetExtDir, "src");
fs.mkdirSync(srcOut, { recursive: true });
for (const name of fs.readdirSync(path.join(harnessRoot, "src"))) {
  if (name.endsWith(".ts")) {
    fs.copyFileSync(
      path.join(harnessRoot, "src", name),
      path.join(srcOut, name),
    );
  }
}
console.log(`[ok] Installed Waypoint-Pi harness extension -> ${targetExtDir}`);

// 2. Merge models.json (preserving any user-defined custom providers)
const templateModels = readJsonSafe(path.join(harnessRoot, "templates", "models.json"));
const modelsPath = path.join(agentDir, "models.json");
const existingModels = readJsonSafe(modelsPath);
const mergedModels = {
  $schema: templateModels.$schema,
  ...existingModels,
  providers: {
    ...(templateModels.providers ?? {}),
    ...(existingModels.providers ?? {}),
  },
};
writeJsonAtomic(modelsPath, mergedModels, 0o644);
console.log(`[ok] Configured models -> ${modelsPath}`);

// 3. Configure secret-free auth.json entries (only adds missing entries; never overwrites user creds)
const authPath = path.join(agentDir, "auth.json");
const existingAuth = readJsonSafe(authPath);
const openllmsKeyPath = path.join(home, ".config", "urbanlens-llm", "openllms-key");
const wpOpenllmsKeyPath = path.join(home, ".config", "waypoint", "openllms-key");
const chosenKeyPath = fs.existsSync(openllmsKeyPath)
  ? openllmsKeyPath
  : fs.existsSync(wpOpenllmsKeyPath)
    ? wpOpenllmsKeyPath
    : openllmsKeyPath;

let authChanged = false;
if (!existingAuth.openllms && fs.existsSync(chosenKeyPath)) {
  existingAuth.openllms = {
    type: "api_key",
    key: `!cat ${chosenKeyPath}`,
  };
  authChanged = true;
}
if (!existingAuth["openllms-anthropic"] && fs.existsSync(chosenKeyPath)) {
  existingAuth["openllms-anthropic"] = {
    type: "api_key",
    key: `!cat ${chosenKeyPath}`,
  };
  authChanged = true;
}
if (authChanged || !fs.existsSync(authPath)) {
  writeJsonAtomic(authPath, existingAuth, 0o600);
  console.log(`[ok] Configured secret-free auth hooks -> ${authPath} (mode 0600)`);
} else {
  console.log(`[ok] Preserved existing auth config -> ${authPath}`);
}

// 4. Merge settings.json
const templateSettings = readJsonSafe(path.join(harnessRoot, "templates", "settings.json"));
const settingsPath = path.join(agentDir, "settings.json");
const existingSettings = readJsonSafe(settingsPath);
const mergedSkills = Array.from(
  new Set([
    ...(Array.isArray(existingSettings.skills) ? existingSettings.skills : []),
    ...(Array.isArray(templateSettings.skills) ? templateSettings.skills : []),
  ].filter((p) => fs.existsSync(p))),
);
const mergedSettings = {
  ...templateSettings,
  ...existingSettings,
  skills: mergedSkills,
};
writeJsonAtomic(settingsPath, mergedSettings, 0o644);
console.log(`[ok] Configured Pi settings -> ${settingsPath}`);
