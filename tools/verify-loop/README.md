# General Local-First Autonomous Verification, Audit & UAT Loop (`tools/verify-loop/`)

Reusable, zero-dependency, local-first verification, audit, mining, and UAT loop engine (`WP-3100`, `WP-ADR183`). Runs unmetered local **Qwen4** on `eshu` paired with **independent adversarial review** and **cross-family free DeepSeek / Muse Ember verification** inside hardened role-scoped Docker sandboxes — spending **0 Gemini Neon / Claude quota** on inner iterations.

## Architecture: Adapter-Agnostic Core vs Pluggable Workloads

- **Core engine (`lib/` — zero workload-specific logic):**
  - `lib/contracts.mjs` — generic fail-closed `"final": true` JSON envelope validator (`validateFinalEnvelope`), evidence citation enforcement, automatic low-confidence downgrade, stale-output cleanup, rate-limit detection, and 1-shot recovery prompts.
  - `lib/sandbox.mjs` — hardened ephemeral Docker sandbox (`--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--pids-limit=512`, isolated XDG `sandbox-home`, no host `$HOME`, no `~/.ssh`, no `~/.config/waypoint` tokens, `WP_TOKEN=''`) with role-scoped `WORKSPACE_ACCESS` (`none` | `ro` | `rw`) and `:ro` / `:rw` `rubric-extensions.md` mounts.
  - `lib/runner.mjs` & `lib/stall-investigator.mjs` — `opencode` runner with free-only default chains (`--allow-go-fallback` opt-in for paid `opencode-go/*`), two-stage stall investigator (Stage 1 deterministic log/CPU probe → Stage 2 cheap LLM probe failing open to `continue`).
  - `lib/state.mjs`, `lib/orchestrator.mjs`, `lib/dashboard.mjs` — atomic resumable `state.json`, arbitrary ordered inner stages + optional `outerPass` hook for nested inner/outer Ralph/UAT loops (`rubric-extensions.md`), dry-run-by-default reporting, and live HTML/JSON dashboard.
- **Pluggable adapters (`adapters/`):**
  - **`adapters/waypoint-requests.mjs` (Adapter #1):** Triages open Waypoint requests with full context:
    1. **Origin task (`originTask`):** live status (`todo` / `in_progress` / `done` / `canceled`), linked PRs, relations, and child progress from `request.issue`.
    2. **Project goals, user intent & ADRs (`projectContext`):** live approved goals from `/api/v1/spec` and active decisions from `/api/v1/design`.
    3. **Conflicting / potentially-regressed tasks (`conflictingOrRelatedTasks`) & answered precedents (`answeredPrecedents`):** live `/api/v1/search/all` + `/api/v1/requests/precedent?answered_only=1`.
    4. **Safety screening (`request.safety` + `request.adversarialReview` + `request.questions`):** mandatory safety check across Stage 1 → Stage 2 → Stage 3; Stage 0 never auto-dismisses safety-flagged or deploy/provisioning/ops requests.
    5. **Pre-apply TOCTOU freshness check:** re-verifies `state === 'open'` and unchanged `updated_at` before executing `wp request dismiss`.
  - **Future adapters reusing the exact same `lib/` core:**
    - Historical transcript human-feedback mining (`workspaceAccess: 'ro'`)
    - Codebase quality / project-goal alignment sweeps (`workspaceAccess: 'ro'`)
    - Per-project JobHunt-style nested UAT / Ralph fix⇄verify loops (`workspaceAccess: 'rw'` on isolated worktrees + `outerPass` updating `rubric-extensions.md`)

## Usage

```bash
# Run unit tests (0 external deps, no network)
node --test tools/verify-loop/verify-loop.test.mjs

# Pass 1: Deterministic Stage 0 evidence sweep (0 LLM tokens)
node tools/verify-loop/cli.mjs --adapter waypoint-requests --stage0-only

# Full resumable sweep (dry-run; never auto-mutates)
node tools/verify-loop/cli.mjs --adapter waypoint-requests --run --sandbox docker

# Standalone live HTML dashboard
node tools/verify-loop/cli.mjs --adapter waypoint-requests --dashboard-only --port 21580

# Resume only Stage 3 cross-family verification once free-tier quota resets
node tools/verify-loop/cli.mjs --adapter waypoint-requests --cross-verify-only

# Inspect status or regenerate REPORT.md + apply-actions.sh
node tools/verify-loop/cli.mjs --adapter waypoint-requests --status
node tools/verify-loop/cli.mjs --adapter waypoint-requests --report
```
