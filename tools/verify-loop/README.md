# General Local-First Autonomous Verification, Audit & UAT Loop (`tools/verify-loop/`)

Reusable, zero-dependency, local-first verification, audit, mining, and UAT loop engine (`WP-3100`, `WP-ADR183`). Runs unmetered local **Qwen4** on `eshu` paired with **independent adversarial review** and **cross-family free DeepSeek / Muse Ember verification** inside hardened role-scoped Docker sandboxes — spending **0 Gemini Neon / Claude quota** on inner iterations.

## Architecture: Adapter-Agnostic Core (`lib/`) vs Pluggable Workloads (`adapters/`)

- **Core engine (`lib/` — zero workload-specific logic):**
  - `lib/contracts.mjs` — generic fail-closed `"final": true` JSON envelope validator (`validateFinalEnvelope`), structured `{source, detail}` evidence citation validation, automatic low-confidence downgrade, stale-output cleanup, strict provider quota/rate-limit detection, and recovery prompts.
  - `lib/sandbox.mjs` — fail-closed hardened ephemeral Docker sandbox (`--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--pids-limit=512`, `--memory=4g`, `--cpus=2`, per-attempt isolated XDG `sandbox-home`, no host `$HOME`, no `~/.ssh`, no `~/.config/waypoint` tokens, `WP_TOKEN=''`, `WAYPOINT_CONFIG_DIR` disabled). Supports simultaneous per-stage `writableRepos` (`:rw` isolated worktree) and `readOnlyRepos` (`:ro` reference repos), `workspaceAccess: 'none'|'ro'|'rw'`, and pre-created `:ro`/`:rw` `rubric-extensions.md` mounts. Never silently falls back to unsandboxed host execution.
  - `lib/runner.mjs` & `lib/stall-investigator.mjs` — `opencode` runner requiring `exitCode === 0` before accepting JSON, extracting output before rate-limit checks, gating opt-in `--allow-go-fallback` strictly on confirmed quota exhaustion across *all* free models (never on schema/crash failures), rolling 512 KB tail capture, recovery-turn sandbox parity, and two-stage stall investigation with `<untrusted_log>` data fencing.
  - `lib/state.mjs`, `lib/orchestrator.mjs`, `lib/dashboard.mjs` — PID-locked atomic resumable `state.json` + lightweight `heartbeat.json`, `sourceVersion` change invalidation, per-item `round`/`attempts[]` history, first-class `kind: 'command' | 'llm'` stages (deterministic build/test/diff gates at 0 tokens before LLM verifiers), nested `outerPass` convergence loop (`requeuedKeys` + `rubric-extensions.md`), adapter-driven dashboard rendering (loopback `127.0.0.1` by default), and strict `dryRun` gating on `applyAdapterActions`.
- **Pluggable adapters (`adapters/`):**
  - **`adapters/waypoint-requests.mjs` (Adapter #1):** Triages open Waypoint requests with full live grounding:
    1. **Origin task (`originTask`):** live status (`todo` / `in_progress` / `done` / `canceled`), linked PRs, `Relation.issue.{key,title}`, `forge_mentions`, and child progress from `request.issue`.
    2. **Project goals, principles & ADRs (`projectContext`):** separates `approvedGoals` from `unapprovedSuggestions`, includes `principles` from `/api/v1/spec`, and fetches full bodies of cited ADRs via `/api/v1/design/{code}`.
    3. **Conflicting / potentially-regressed tasks (`conflictingOrRelatedTasks`, including completed/archived tasks via `archived=1`) & answered precedents (`/api/v1/requests/precedent?answered_only=1` with `kind` preserved).**
    4. **Safety screening (`request.safety` exact `pending|clear|flagged|error` + `current`, `request.adversarialReview`, plus `files` diffs, `tool`, `cells`, `blocking`):** deterministic policy gates block Stage 0 auto-dismissal on any non-`clear` safety screen or adverse review and require explicit `safety_assessment`/`safety_confirmed` across all 3 LLM stages.
    5. **Grounding validation (`validateRequestGrounding`):** rejects fabricated evidence sources not present in `evidence.json` or mounted `:ro` repos.
    6. **Guarded apply (`applyAction` + `preflightApply`):** re-verifies live `state === 'open'`, `updated_at`, `safety.verdict`, and motivating PR/originTask states before calling `wp request dismiss`, and verifies post-command closure. *(Applying semantic dismissals requires a person token; agent tokens are restricted by Waypoint to own requests satisfying server-verified mootness.)*

## Usage

```bash
# Run unit tests (0 external deps, no network)
node --test tools/verify-loop/verify-loop.test.mjs

# Pass 1: Deterministic Stage 0 evidence sweep (0 LLM tokens)
node tools/verify-loop/cli.mjs --adapter waypoint-requests --stage0-only

# Full resumable sweep inside hardened Docker sandbox (dry-run; never auto-mutates)
node tools/verify-loop/cli.mjs --adapter waypoint-requests --run --sandbox docker

# Standalone live HTML dashboard (127.0.0.1:21580 by default; pass --host 0.0.0.0 for LAN)
node tools/verify-loop/cli.mjs --adapter waypoint-requests --dashboard-only --port 21580

# Resume only deferred Stage 3 cross-family verification once free-tier quota resets
node tools/verify-loop/cli.mjs --adapter waypoint-requests --cross-verify-only

# Inspect status or regenerate REPORT.md + apply-actions.sh
node tools/verify-loop/cli.mjs --adapter waypoint-requests --status
node tools/verify-loop/cli.mjs --adapter waypoint-requests --report
```
