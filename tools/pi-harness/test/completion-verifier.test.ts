import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import test from "node:test";
import {
  CompletionGate,
  computeTreeFingerprint,
  runVerifyWork,
} from "../src/completion-verifier.ts";
import { loadHarnessConfig } from "../src/config.ts";
import { EvidenceLedger } from "../src/evidence-ledger.ts";

function initTempGitRepo(): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "pi-verify-"));
  spawnSync("git", ["init", "-q"], { cwd: dir });
  spawnSync("git", ["config", "user.email", "test@example.com"], { cwd: dir });
  spawnSync("git", ["config", "user.name", "Test"], { cwd: dir });
  fs.writeFileSync(path.join(dir, "app.mjs"), "export const add = (a, b) => a + b;\n");
  fs.writeFileSync(
    path.join(dir, "package.json"),
    JSON.stringify({
      name: "tmp-app",
      type: "module",
      scripts: {
        test: "node -e \"import('./app.mjs').then(m => { if (m.add(2, 3) !== 5) process.exit(1); console.log('PASS'); })\"",
      },
    }),
  );
  spawnSync("git", ["add", "."], { cwd: dir });
  spawnSync("git", ["commit", "-q", "-m", "init"], { cwd: dir });
  return dir;
}

test("completion gate has zero overhead on read-only sessions", () => {
  const dir = initTempGitRepo();
  const cfg = loadHarnessConfig(dir, { HOME: os.homedir() });
  const ledger = new EvidenceLedger();
  const gate = new CompletionGate(cfg, ledger);

  const res = gate.evaluateBeforeSettle({
    cwd: dir,
    outcome: "completed",
    lastAssistantText: "Here is the explanation.",
  });
  assert.equal(res.continue, false);
});

test("auto-probe passes with 0 extra LLM turns when edits pass tests, and blocks with exact failure when broken", () => {
  const dir = initTempGitRepo();
  const cfg = loadHarnessConfig(dir, { HOME: os.homedir() });
  const ledger = new EvidenceLedger();
  const gate = new CompletionGate(cfg, ledger);

  // Introduce a real bug without running tests
  fs.writeFileSync(path.join(dir, "app.mjs"), "export const add = (a, b) => a - b;\n");
  ledger.onTurnStart(1);
  ledger.recordFileModification(path.join(dir, "app.mjs"), "edit");

  const blocked = gate.evaluateBeforeSettle({
    cwd: dir,
    outcome: "completed",
    lastAssistantText: "All tests pass and the task is complete!",
  });
  assert.equal(blocked.continue, true);
  assert.match(blocked.message ?? "", /found failures/);
  assert.equal(ledger.stats.unverifiedStopsCaught, 1);

  // Now fix the bug and try to settle WITHOUT manually running tests ->
  // auto-probe verifies deterministically in TS and lets agent finish with 0 extra turns!
  fs.writeFileSync(path.join(dir, "app.mjs"), "export const add = (a, b) => a + b; // fixed\n");
  ledger.onTurnStart(2);
  ledger.recordFileModification(path.join(dir, "app.mjs"), "edit");

  const passed = gate.evaluateBeforeSettle({
    cwd: dir,
    outcome: "completed",
    lastAssistantText: "Fixed add().",
  });
  assert.equal(passed.continue, false);
  assert.equal(ledger.stats.autoChecksPassedZeroToken, 1);
  assert.equal(ledger.isVerifiedForTree(computeTreeFingerprint(dir)), true);
});

test("catches unresolved failing check and false 'all tests pass' claim, and enforces retry cap", () => {
  const dir = initTempGitRepo();
  const cfg = {
    ...loadHarnessConfig(dir, { HOME: os.homedir() }),
    completionMaxGateRetries: 2,
    autoRunVerifyProbe: false,
  };
  const ledger = new EvidenceLedger();
  const gate = new CompletionGate(cfg, ledger);

  fs.writeFileSync(path.join(dir, "app.mjs"), "export const add = (a, b) => a - b;\n");
  ledger.onTurnStart(1);
  ledger.recordFileModification(path.join(dir, "app.mjs"), "edit");
  ledger.recordCommand("npm test", 1, "AssertionError: expected 5", computeTreeFingerprint(dir));

  const r1 = gate.evaluateBeforeSettle({
    cwd: dir,
    outcome: "completed",
    lastAssistantText: "All tests pass now!",
  });
  assert.equal(r1.continue, true);
  assert.match(r1.message ?? "", /contradicts the recorded non-zero exit code/);

  const r2 = gate.evaluateBeforeSettle({
    cwd: dir,
    outcome: "completed",
    lastAssistantText: "Still trying to stop",
  });
  assert.equal(r2.continue, true);

  // 3rd attempt hits retry cap (2) -> settles honestly rather than infinite-looping
  const r3 = gate.evaluateBeforeSettle({
    cwd: dir,
    outcome: "completed",
    lastAssistantText: "Reporting remaining failure honestly.",
  });
  assert.equal(r3.continue, false);
});

test("verify_work catches stray debugger statements in diff hygiene", () => {
  const dir = initTempGitRepo();
  const cfg = loadHarnessConfig(dir, { HOME: os.homedir() });
  const ledger = new EvidenceLedger();

  fs.writeFileSync(
    path.join(dir, "app.mjs"),
    "export const add = (a, b) => {\n  debugger;\n  return a + b;\n};\n",
  );
  const res = runVerifyWork({
    cwd: dir,
    config: cfg,
    ledger,
    assumptionsChecked: ["add returns sum"],
  });
  assert.equal(res.passed, false);
  assert.ok(res.hygieneIssues.some((i) => i.includes("debugger")));
});
