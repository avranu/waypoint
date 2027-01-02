import type { EvidenceLedger } from "./evidence-ledger.ts";

/**
 * Builds a compact, high-signal evidence block to preserve across context
 * compaction so the agent never loses track of the original goal, modified
 * files, verified assumptions, or failed approaches/dead ends.
 */
export function buildCompactionEvidenceSummary(
  ledger: EvidenceLedger,
  baseSummary?: string,
): string {
  const snap = ledger.snapshot();
  const sections: string[] = [];

  if (baseSummary && baseSummary.trim()) {
    sections.push(baseSummary.trim());
  }

  sections.push("## Waypoint-Pi Preserved Evidence Ledger");

  if (snap.taskKey) {
    sections.push(`- **Task Key**: ${snap.taskKey}`);
  }
  if (snap.goal) {
    sections.push(`- **Original Goal**: ${snap.goal.slice(0, 600)}`);
  }
  if (snap.modifiedFiles.length > 0) {
    sections.push(
      `- **Modified Files (${snap.modifiedFiles.length})**: ${snap.modifiedFiles.slice(0, 25).join(", ")}`,
    );
  }

  const latestReceipt =
    snap.verificationReceipts[snap.verificationReceipts.length - 1];
  if (latestReceipt) {
    sections.push(
      `- **Latest Verification**: ${latestReceipt.passed ? "PASS" : "FAIL"} (${latestReceipt.kind}, tree ${latestReceipt.treeFingerprint.slice(0, 8)}): ${latestReceipt.summary}`,
    );
  } else if (snap.lastPassingCheckTurn > 0) {
    sections.push(
      `- **Last Passing Check**: turn ${snap.lastPassingCheckTurn} (last edit turn ${snap.lastEditTurn})`,
    );
  }

  if (snap.verifiedFacts.length > 0) {
    sections.push(
      "### Verified Facts & Assumptions\n" +
        snap.verifiedFacts
          .slice(-10)
          .map((f) => `- ${f}`)
          .join("\n"),
    );
  }

  if (snap.deadEnds.length > 0) {
    sections.push(
      "### Disproven / Failed Approaches (DO NOT REPEAT)\n" +
        snap.deadEnds
          .slice(-8)
          .map((d) => `- ${d}`)
          .join("\n"),
    );
  }

  return sections.join("\n\n");
}
