import assert from "node:assert/strict";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import test from "node:test";
import { loadHarnessConfig } from "../src/config.ts";
import { EvidenceLedger } from "../src/evidence-ledger.ts";
import { getModelProfile } from "../src/model-profiles.ts";
import { TokenOptimizer, smartTruncateOutput } from "../src/token-optimizer.ts";

test("deduplicates large unchanged reads, preserves short reads, and invalidates after edits", () => {
  const cwd = fs.mkdtempSync(path.join(os.tmpdir(), "pi-opt-"));
  const cfg = loadHarnessConfig(cwd, { HOME: os.homedir() });
  const ledger = new EvidenceLedger();
  const opt = new TokenOptimizer(cfg, ledger);
  const profile = getModelProfile("openllms", "deepseek-v4.1-flash");

  ledger.onTurnStart(0);
  const smallText = "line 1\nline 2\n";
  const rSmall1 = opt.processToolResult({
    toolName: "read",
    input: { path: path.join(cwd, "tiny.txt") },
    text: smallText,
    isError: false,
    cwd,
    profile,
    isWaypointRepo: true,
    treeFingerprint: "fp1",
  });
  assert.equal(rSmall1.modified, false);

  // Small repeated read must pass verbatim (no retry confusion!)
  const rSmall2 = opt.processToolResult({
    toolName: "read",
    input: { path: path.join(cwd, "tiny.txt") },
    text: smallText,
    isError: false,
    cwd,
    profile,
    isWaypointRepo: true,
    treeFingerprint: "fp1",
  });
  assert.equal(rSmall2.modified, false);
  assert.equal(ledger.stats.duplicateReadsSaved, 0);

  // Large read (>1200B): first pass verbatim, second pass deduplicated!
  const bigPath = path.join(cwd, "big.go");
  const bigText = Array.from({ length: 120 }, (_, i) => `func line_${i}() { return ${i} }`).join("\n");
  const rBig1 = opt.processToolResult({
    toolName: "read",
    input: { path: bigPath },
    text: bigText,
    isError: false,
    cwd,
    profile,
    isWaypointRepo: true,
    treeFingerprint: "fp1",
  });
  assert.equal(rBig1.modified, false);

  ledger.onTurnStart(1);
  const rBig2 = opt.processToolResult({
    toolName: "read",
    input: { path: bigPath },
    text: bigText,
    isError: false,
    cwd,
    profile,
    isWaypointRepo: true,
    treeFingerprint: "fp1",
  });
  assert.equal(rBig2.modified, true);
  assert.match(rBig2.text, /\[Deduplicated read:/);
  assert.equal(ledger.stats.duplicateReadsSaved, 1);
  assert.ok(ledger.stats.bytesSavedByDedup > 2000);

  // After editing big.go, reading it again MUST NOT be deduplicated!
  ledger.recordFileModification(bigPath, "edit");
  const rBig3 = opt.processToolResult({
    toolName: "read",
    input: { path: bigPath },
    text: bigText,
    isError: false,
    cwd,
    profile,
    isWaypointRepo: true,
    treeFingerprint: "fp2",
  });
  assert.equal(rBig3.modified, false);
});

test("smartTruncateOutput keeps error lines from middle and spills full output to disk", () => {
  const spillDir = fs.mkdtempSync(path.join(os.tmpdir(), "pi-spill-"));
  const lines = Array.from({ length: 600 }, (_, i) =>
    i === 300 ? "FAIL TestWidget (widget_test.go:42: expected 5, got 4)" : `log line ${i} padding text to inflate size`,
  );
  const raw = lines.join("\n");
  const res = smartTruncateOutput(raw, 6000, 120, spillDir, "go-test");

  assert.equal(res.truncated, true);
  assert.ok(res.savedBytes > 10000);
  assert.match(res.text, /FAIL TestWidget/);
  assert.ok(res.spillPath && fs.existsSync(res.spillPath));
  assert.equal(fs.readFileSync(res.spillPath!, "utf8"), raw);
});

test("emits cache-aware context_edit for superseded outputs and fires anti-over-verification nudge", () => {
  const cwd = fs.mkdtempSync(path.join(os.tmpdir(), "pi-turn-"));
  const cfg = loadHarnessConfig(cwd, { HOME: os.homedir() });
  const ledger = new EvidenceLedger();
  const opt = new TokenOptimizer(cfg, ledger);
  const muse = getModelProfile("opencode-go", "muse-ember-1.1");

  // Two large bash outputs for same target -> first is superseded once >=16KB reclaimable
  const t1 = opt.onTurnEnd({
    turnIndex: 1,
    toolNames: ["bash"],
    toolResultEntryIds: ["e1"],
    toolResultBytes: [18_000],
    toolResultTargets: ["go test ./..."],
    contextPercent: 30,
    profile: muse,
    treeFingerprint: "fp1",
  });
  assert.equal(t1.contextEdits.length, 0);

  const t2 = opt.onTurnEnd({
    turnIndex: 2,
    toolNames: ["bash"],
    toolResultEntryIds: ["e2"],
    toolResultBytes: [18_000],
    toolResultTargets: ["go test ./..."],
    contextPercent: 35,
    profile: muse,
    treeFingerprint: "fp1",
  });
  assert.equal(t2.contextEdits.length, 1);
  assert.equal(t2.contextEdits[0].targetId, "e1");
  assert.equal(ledger.stats.contextEditsPruned, 1);

  // Mark file edited + check passed on fp2; Muse Ember probing again triggers post-pass stop nudge
  ledger.onTurnStart(3);
  ledger.recordFileModification(path.join(cwd, "a.go"), "edit");
  ledger.recordCommand("go test ./...", 0, "ok", "fp2");
  const t3 = opt.onTurnEnd({
    turnIndex: 4,
    toolNames: ["bash"],
    toolResultEntryIds: ["e3"],
    toolResultBytes: [200],
    toolResultTargets: ["git status"],
    contextPercent: 40,
    profile: muse,
    treeFingerprint: "fp2",
  });
  assert.match(t3.nudge ?? "", /Checks already passed/);
});
