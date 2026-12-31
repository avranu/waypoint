# General Local-First Autonomous Verification, Audit & UAT Loop (`tools/verify-loop/`)

Reusable, zero-dependency, local-first verification, audit, mining, and UAT loop engine (`WP-3100`, `WP-ADR183`). Runs unmetered local **Qwen4** on `eshu` paired with **independent adversarial Qwen4 review** and **cross-family free DeepSeek / Muse Ember verification** inside hardened role-scoped Docker sandboxes — spending **0 Gemini Neon / Claude quota** on inner iterations.

Supports both:
- **Read-only audit / mining / triage adapters** (`workspaceAccess: 'ro'` or `'none'`): e.g., Waypoint request inbox cleanup (`adapters/waypoint-requests.mjs`), transcript feedback mining, codebase quality/goal sweeps.
- **Read-write fix⇄verify / Ralph / UAT adapters** (`workspaceAccess: 'rw'` on isolated worktrees + persistent `rubric-extensions.md` for nested inner/outer loops).

## Pipeline & Safety Guarantees

1. **Stage 0 — Deterministic Evidence Collector (0 LLM tokens):**
   - Runs on the host, fetches live state (PRs, issues, duplicate requests, local repo paths, host `git` snapshots), and writes `evidence.json`.
   - Resolves 100%-objective closures immediately (`deterministic_dismiss`, e.g., PR-scoped blocker whose PR already merged/closed, skipping explicit post-merge ops tasks).
2. **Stage 1 — Local Qwen4 Investigator (`basalt-eshu/qwen4-35b-a3b-abliterated`, hardened Docker sandbox):**
   - Reads `evidence.json` + mounted **`:ro`** local repos (never diff-only!).
   - Cannot mutate repos, hosts, or Waypoint (`--cap-drop=ALL`, `--security-opt=no-new-privileges`, no host `$HOME`, no `~/.ssh`, no `~/.config/waypoint` token).
   - Emits fail-closed JSON with `"final": true` and mandatory evidence citations. Low confidence or missing JSON fails closed to `keep_needs_human`.
3. **Stage 2 — Fresh Independent Qwen4 Adversarial Reviewer (read-only Docker sandbox):**
   - Attacks Stage 1's proposal from scratch to prevent false dismissals. Any `REJECT`/`ESCALATE`/low-confidence result blocks dismissal.
4. **Stage 3 — Cross-Family Final Verifier (`opencode/deepseek-v4.1-flash-free`, fallback `opencode/muse-ember-1.1-free`, read-only Docker sandbox):**
   - Runs **only** on dismissal candidates that passed Stage 1 + Stage 2.
   - Paid `opencode-go/*` fallback is **disabled by default** (`--allow-go-fallback` to opt in); if free tiers hit daily limits, items park cleanly in `pending_cross_verify` in `state.json` and resume later without losing progress.
5. **Dry-Run by Default:**
   - `--run` NEVER mutates Waypoint on its own. It writes `REPORT.md`, `triage-summary.json`, and an auditable `apply-dismissals.sh`.
   - Pass `--apply-dismiss` explicitly (or run `apply-dismissals.sh`) once you've spot-checked `REPORT.md` / the live HTML dashboard.

## Usage

```bash
# Run unit tests (0 external deps, no network)
node --test tools/verify-loop/verify-loop.test.mjs

# Pass 1: Deterministic Stage 0 sweep across all open Waypoint requests (0 LLM tokens)
node tools/verify-loop/cli.mjs --adapter waypoint-requests --stage0-only

# Full resumable sweep with live dashboard (dry-run; never auto-dismisses)
node tools/verify-loop/cli.mjs --adapter waypoint-requests --run --dashboard --port 21580

# Resume only Stage 3 cross-family verification once free-tier quota resets
node tools/verify-loop/cli.mjs --adapter waypoint-requests --cross-verify-only

# Check status or regenerate REPORT.md + apply-dismissals.sh
node tools/verify-loop/cli.mjs --adapter waypoint-requests --status
node tools/verify-loop/cli.mjs --adapter waypoint-requests --report
```

## Reusing for Other Workloads

Add a new module under `tools/verify-loop/adapters/<name>.mjs` exporting `{ name, listItems, collectEvidence, buildStage1Prompt, buildStage2Prompt, buildStage3Prompt, formatReport, formatApplyScript, applyDismiss }` and register it in `cli.mjs`.
