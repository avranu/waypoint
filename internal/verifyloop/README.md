# Native Go Autonomous Verification, Audit & UAT Loop (`internal/verifyloop/`)

Reusable, zero-external-dependency, local-first verification, audit, mining, and UAT loop engine (`WP-3100`, `WP-3121`, `WP-3126`, `WP-ADR183`). Runs unmetered local **Qwen4** paired with **independent adversarial review** and **cross-family free DeepSeek / Muse Ember verification** inside hardened role-scoped Docker sandboxes — spending **0 Gemini Neon / Claude quota** on inner iterations, compiled directly into the static `wp` binary with no Node.js runtime dependency.

## Architecture: Adapter-Agnostic Core vs Pluggable Workloads

- **Core engine (`internal/verifyloop/` — zero workload-specific logic):**
  - `contracts.go` — fail-closed `"final": true` JSON envelope validator (`ValidateFinalEnvelope`), structured `{source, detail}` evidence citation validation, automatic low-confidence downgrade, stale-output cleanup, strict provider quota/rate-limit detection, and JSON recovery prompts.
  - `sandbox.go` — fail-closed hardened ephemeral Docker sandbox (`--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--pids-limit=512`, `--memory=4g`, `--cpus=2`, `--entrypoint ""` for `node:*` images, pinned-first image selection, isolated XDG `sandbox-home`, no host `$HOME`/`~/.ssh`/`~/.config/waypoint`, `WP_TOKEN=""`, `WAYPOINT_CONFIG_DIR` disabled). Enforces the `.git` strictly `:ro` invariant on both plain clones and linked worktrees (`.git` pointer file + `gitdir` + `commondir` all `:ro`). Defaults to `bridge` networking for cloud models, `host` only for local `basalt-*` loopback models, and `none` for deterministic command gates.
  - `runner.go` & `stall.go` — `opencode` runner requiring `exitCode == 0` before accepting JSON, extracting output before rate-limit classification, gating opt-in `--allow-go-fallback` strictly on confirmed quota exhaustion across *all* free models, rolling 512 KiB tail capture, recovery-turn sandbox parity, and two-stage stall investigation with `<untrusted_log>` data fencing.
  - `state.go`, `orchestrator.go`, `dashboard.go`, `wpapi.go` — PID-locked atomic `state.json` + `heartbeat.json`, `sourceVersion` invalidation, per-item `round`/`attempts` history, deterministic `kind: "command"` gates alongside LLM stages, nested `OuterPass` convergence (`rubric-extensions.md`), loopback read-only HTTP status dashboard, shared Waypoint HTTP client (`WPClient`), and strict `DryRun` gating on `ApplyAdapterActions`.
- **Pluggable adapters:**
  - **`internal/verifyloop/prfleet` (`wp ci investigate`):** Strictly read-only PR fleet, merge-line, stacking, overlap, churn, nudge, and manual-merge assessment engine. Stage 0 collects live Waypoint APIs + read-only `git ls-remote` / `git merge-tree --write-tree` plumbing and enforces fail-closed `EvaluateManualMergeEligibility` hard gates. Stage 1 local Qwen4 -> Stage 2 fresh Adversarial Qwen4 -> Stage 3 cross-family free verifier. Outputs `REPORT.md`, `fleet-summary.json`, and `fleet-snapshot.json`. Never mutates or merges PRs.
  - **`internal/verifyloop/requests` (`wp request triage`):** Triages open Waypoint requests with live grounding across `originTask`, `projectContext` (`approvedGoals` vs `unapprovedSuggestions`, `principles`, ADR bodies), `conflictingOrRelatedTasks`, `answeredPrecedents`, and `request.safety` / `adversarialReview`. Guarded `--apply-actions` re-verifies live TOCTOU timestamps, safety screens, and motivating PR/issue states before `POST /api/v1/requests/{key}/decide`.

## Usage

```bash
# Run Go test suites (unit + real temp git repo + Docker-gated smoke test)
go test -race ./internal/verifyloop/... ./cmd/wp -run TestCIInvestigate

# PR Fleet & Merge-Line Assessment (0 Claude/Gemini quota)
wp ci investigate                                                # fast Stage 0 sweep (~15s, 0 LLM tokens)
wp ci investigate -A --fresh                                     # Stage 0 sweep across all repos
wp ci investigate --run --fresh --limit 8                        # Qwen4 -> Adversarial Qwen4 -> free verifier (:ro Docker)
wp ci investigate --run -A --fresh --detach --dashboard          # detached multi-repo sweep with live dashboard
wp ci investigate --cross-verify-only                            # resume deferred Stage 3 checks
wp ci investigate --status                                       # live progress JSON
wp ci investigate --report                                       # regenerate REPORT.md & fleet-summary.json

# Waypoint Request Inbox Triage (0 Claude/Gemini quota)
wp request triage                                                # deterministic Stage 0 sweep
wp request triage --run --limit 10                               # full multi-stage dry-run triage
wp request triage --status                                       # live progress JSON
wp request triage --report                                       # regenerate REPORT.md & apply-actions.sh
wp request triage --apply-actions --deterministic-only           # guarded dismissal with live TOCTOU/safety checks
```
