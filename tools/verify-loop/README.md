# General Local-First Autonomous Verification, Audit & UAT Loop (`tools/verify-loop/`)

Reusable, zero-dependency, local-first verification, audit, mining, and UAT loop engine (`WP-3100`, `WP-ADR183`). Runs unmetered local **Qwen4** on `eshu` paired with **independent adversarial review** and **cross-family free DeepSeek / Muse Ember verification** inside hardened role-scoped Docker sandboxes — spending **0 Gemini Neon / Claude quota** on inner iterations.

## Architecture: Adapter-Agnostic Core (`lib/`) vs Pluggable Workloads (`adapters/`)

- **Core engine (`lib/` — zero workload-specific logic):**
  - `lib/contracts.mjs` — generic fail-closed `"final": true` JSON envelope validator (`validateFinalEnvelope`), structured `{source, detail}` evidence citation validation, automatic low-confidence downgrade, stale-output cleanup, strict provider quota/rate-limit detection, and recovery prompts.
  - `lib/sandbox.mjs` — fail-closed hardened ephemeral Docker sandbox (`--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--pids-limit=512`, `--memory=4g`, `--cpus=2`, per-attempt isolated XDG `sandbox-home`, no host `$HOME`, no `~/.ssh`, no `~/.config/waypoint` tokens, `WP_TOKEN=''`, `WAYPOINT_CONFIG_DIR` disabled). Supports simultaneous per-stage `writableRepos` (`:rw` isolated worktree) and `readOnlyRepos` (`:ro` reference repos), `workspaceAccess: 'none'|'ro'|'rw'`, and pre-created `:ro`/`:rw` `rubric-extensions.md` mounts. Never silently falls back to unsandboxed host execution. **Git isolation invariant (Audit #7528.1/#7528.11/#7563.1):** workers edit working-tree files only and cannot mutate `.git` inside the container; `.git` / `gitdir` / `commondir` are always mounted `:ro` (whether linked worktree or plain clone — including the linked-worktree `.git` pointer file and `.git/hooks`, `.git/config`, `refs/heads/main`, and `packed-refs`, which stay 100% immutable inside the container, so `git status`/`diff`/`log`/`show` work read-only); the trusted host orchestrator owns commits outside the container. There is no commit-automation code in `tools/verify-loop/` today: any future git staging/commits for read-write adapters would be performed on the host outside the container (the shipped `waypoint-requests` adapter is read-only).
  - `lib/runner.mjs` & `lib/stall-investigator.mjs` — `opencode` runner requiring `exitCode === 0` before accepting JSON, extracting output before rate-limit checks, gating opt-in `--allow-go-fallback` strictly on confirmed quota exhaustion across *all* free models (never on schema/crash failures), rolling 512 KB tail capture, recovery-turn sandbox parity, and two-stage stall investigation with `<untrusted_log>` data fencing.
  - `lib/state.mjs`, `lib/orchestrator.mjs`, `lib/dashboard.mjs` — PID-locked atomic resumable `state.json` + lightweight `heartbeat.json`, `sourceVersion` change invalidation, per-item `round`/`attempts[]` history, first-class `kind: 'command' | 'llm'` stages (deterministic build/test/diff gates at 0 tokens before LLM verifiers), nested `outerPass` convergence loop (`requeuedKeys` + `rubric-extensions.md`), adapter-driven dashboard rendering (loopback `127.0.0.1` by default), and strict `dryRun` gating on `applyAdapterActions`.
- **Pluggable adapters (`adapters/`):**
  - **`adapters/waypoint-requests.mjs` (Adapter #1):** Triages open Waypoint requests with full live grounding:
    1. **Origin task (`originTask`):** live status (`todo` / `in_progress` / `done` / `canceled`), linked PRs, `Relation.issue.{key,title}`, `forge_mentions`, and child progress from `request.issue`.
    2. **Project goals, principles & ADRs (`projectContext`):** separates `approvedGoals` from `unapprovedSuggestions`, includes `principles` from `/api/v1/spec`, and fetches full bodies of cited ADRs via `/api/v1/design/{code}`.
    3. **Conflicting / potentially-regressed tasks (`conflictingOrRelatedTasks`, including completed/archived tasks via `archived=1`) & answered precedents (`/api/v1/requests/precedent?answered_only=1` with `kind` preserved).**
    4. **Safety screening (`request.safety` exact `pending|clear|flagged|error` + `current`, `request.adversarialReview`, plus `files` diffs, `tool`, `cells`, `blocking`):** deterministic policy gates block Stage 0 auto-dismissal on any non-`clear` safety screen or adverse review and require explicit `safety_assessment`/`safety_confirmed` across all 3 LLM stages.
    5. **Grounding validation (`validateRequestGrounding`):** rejects fabricated evidence sources not present in `evidence.json` or mounted `:ro` repos.
    6. **Guarded apply (`applyAction` + `preflightApply`):** re-verifies live `state === 'open'`, `updated_at`, `safety.verdict`, and motivating PR/originTask states, then dismisses via HTTP `POST /api/v1/requests/{ref}/decide` (checking the returned `state !== 'open'`) — no CLI dismissal call. Waypoint's `DecideRequest` actor behavior: semantic dismissals require a **person token**; agent tokens are routed to own-request withdrawal only (own requests satisfying server-verified mootness), and `preflightApply` logs a warning when a restricted/agent token is in use.
  - **`adapters/pr-fleet.mjs` (Adapter #2 — `WP-3121`):** Strictly read-only PR fleet, merge-line, stacking, overlap, churn, nudge, and manual-merge assessment engine designed to be self-started by a local Qwen4 agent from a fresh T3 session with **zero Claude/Gemini quota**:
    1. **Fleet-wide Stage 0 snapshot (`fleet-snapshot.json`, 0 LLM tokens):** Queries live Waypoint APIs (`/api/v1/pulls`, `/readiness`, `/todo`, `/babysit`, `/overlaps`, `/churn`, `/api/v1/ci/doctor`, `/api/v1/ci`, `/api/v1/ci/line`, `/api/v1/babysit/rounds`, optional `/api/v1/usage/guard` + `/api/v1/usage/guard/live` & `/api/v1/server/status`) plus read-only local `git` plumbing (`ahead`/`behind`, `git merge-tree --write-tree` conflict detection against default & base branches, changed files, empty-net-diff already-on-main detection, stacking DAG from `base_ref` + `merge_after` + `git merge-base --is-ancestor`, and cross-PR shared-file + pairwise conflict matrix).
    2. **Fail-closed manual-merge hard gates (`evaluateManualMergeEligibility`):** Deterministically blocks `manual_merge_candidate` if a PR is stacked / non-default base, has conflicts or unverified mergeability, empty net diff, failed/pending/missing CI, open review comments or blocking current-head findings, active change requests, failing review gate, open audit holds, or an active churn hold. No LLM stage can override a failed hard gate. Explicitly distinguishes `full_green` vs `draft_green` CI and requires explicit caveats.
    3. **3-stage cross-family verification (0 Claude/Gemini quota):** Stage 1 local Qwen4 (`basalt-eshu/qwen4-35b-a3b-abliterated`, `:ro` Docker sandbox) → Stage 2 fresh adversarial Qwen4 refuter (`:ro` Docker sandbox) → Stage 3 cross-family free verifier (`opencode/deepseek-v4.1-flash-free` -> `opencode/muse-ember-1.1-free`, paid fallback off by default). Strict citation grounding (`validatePrFleetGrounding`) rejects fabricated PR numbers, SHAs, files, or overstated `ci_tier`. Disagreement, low confidence, or free-tier rate limits fail closed to `escalated` or `pending_cross_verify`.
    4. **Outputs:** Ranked `REPORT.md` (with zero-hallucination agent presentation rules), machine-readable `fleet-summary.json`, and `fleet-snapshot.json`. Never mutates or merges PRs.
  - **Network modes (`networkMode`):** Docker LLM stages default to `bridge` for cloud/external models (`opencode/*`, `opencode-go/*`, cloud stall probes, Stage 3 verifiers — isolated from host loopback `127.0.0.1` services); only local loopback `basalt-*` models default to `host` (configurable via `localModelNetworkMode`, overridable by explicit `config.networkMode`); deterministic command gates always use `none` (zero egress).

## Usage

```bash
# Run unit tests (0 external deps, no network)
node --test tools/verify-loop/verify-loop.test.mjs tools/verify-loop/pr-fleet.test.mjs

# --- PR Fleet & Merge-Line Assessment (self-startable by Qwen4 in any fresh T3 session; 0 Claude/Gemini quota) ---

# Recommended native wp CLI entrypoint (works from any repo/directory via embedded runtime):
wp ci investigate                                                # fast Stage 0 sweep (~15s, 0 LLM tokens) for current repo
wp ci investigate -A --fresh                                     # Stage 0 sweep across all repos
wp ci investigate --run --fresh --limit 8                        # multi-stage verified Qwen4 -> Adversarial Qwen4 -> free verifier (:ro Docker)
wp ci investigate --run -A --fresh --detach --dashboard          # full multi-repo sweep in background with live dashboard
wp ci investigate --cross-verify-only                            # resume deferred Stage 3 checks (pass -A for --all runs)
wp ci investigate --status                                       # live progress JSON (pass -A or --state-dir for --all runs)
wp ci investigate --report                                       # regenerate REPORT.md & fleet-summary.json

# Direct Node script equivalent (inside Waypoint checkout):
node tools/verify-loop/pr-fleet.mjs --stage0-only --fresh
node tools/verify-loop/pr-fleet.mjs --run --all --fresh --detach --dashboard

# --- Waypoint Request Inbox Triage ---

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
