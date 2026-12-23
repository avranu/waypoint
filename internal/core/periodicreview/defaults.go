package periodicreview

// DefaultChecks returns a fresh copy of all 18 built-in periodic review checks
// across the daily (8), weekly (6), and monthly (4) cadences (WP-2355).
func DefaultChecks() []CheckConfig {
	return []CheckConfig{
		// ── Daily checks (8) ───────────────────────────────────────────────
		{
			ID:                   "ci_backlog",
			Title:                "CI backlog, latency, and stalled merges",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "operations",
			DeterministicSources: []string{"ci"},
			Prompt: "Inspect CI queue depth, queue wait times, full-run p50/p90 durations, opened-to-merged lag, and any stalled merges. " +
				"Compare against the previous baseline delta to flag regressions or sustained queue buildup. " +
				"Identify root causes (flaky tests, stuck runners, merge conflicts, slow jobs, or bad rebase loops) rather than just restating counts.",
		},
		{
			ID:                   "alerts_and_problems",
			Title:                "Unacked problems, stalled collectors, and reviewer health",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "operations",
			DeterministicSources: []string{"problems", "heartbeats"},
			Prompt: "Review unacknowledged job_problems, stalled collector_health entries, failing background AI tasks, dropped session records, " +
				"and the periodic reviewer's own cadence heartbeats (any overdue daily/weekly/monthly run or collector error). " +
				"Distinguish transient one-offs from active outages or silently failing pipelines, and propose concrete remediation.",
		},
		{
			ID:                   "duplicate_dispatch",
			Title:                "Duplicate agent dispatch and duplicate PRs",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "operations",
			DeterministicSources: []string{"duplicates"},
			Prompt: "Check for duplicate agent sessions dispatched to the same issue within 24 hours and duplicate open PRs targeting the same issue key (WP-2334 regression guard). " +
				"For any duplicates found, identify which session/PR is authoritative, why duplicate dispatch occurred (race, retry, missing claim, or stale lock), and whether cleanup or a task fix is needed.",
		},
		{
			ID:                   "stranded_work",
			Title:                "Stranded commits, dirty worktrees, and orphaned tasks",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "operations",
			DeterministicSources: []string{"stranded"},
			Prompt: "Detect stranded engineering work: unpushed commits, dirty idle worktrees, branches ahead of main with no open PR, " +
				"killed or interrupted `wp ship` runs, and Done parent tasks that still have open children. " +
				"Verify whether each item represents forgotten finished work that should be recovered/shipped or abandoned debris to clean up.",
		},
		{
			ID:                   "stuck_items",
			Title:                "Stalled jobs, stale babysits, and stuck sessions",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "operations",
			DeterministicSources: []string{"problems"},
			Prompt: "Inspect stalled background jobs (`stalled_jobs`), stale PR babysits, and stuck agent sessions. " +
				"For each stuck item, determine whether a human is genuinely required (credentials, product call, external outage) or an agent can safely unstick, retry, or cancel it without human interruption.",
		},
		{
			ID:                   "disk_and_tidy",
			Title:                "Disk headroom, memory, DB/transcript growth, and wp tidy",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "operations",
			DeterministicSources: []string{"resources"},
			Prompt: "Check disk headroom, free memory, SQLite DB size, and archived transcript storage growth. " +
				"If disk free space is shrinking or below healthy headroom, investigate why `wp tidy` did not reclaim space (orphaned worktrees, caches, logs, large artifacts, or retention gaps) and recommend a concrete fix.",
		},
		{
			ID:                   "review_liveness_and_bypasses",
			Title:                "Adversarial review triggering, CodeRabbit fairness, and ForgeSync health",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "reviews",
			DeterministicSources: []string{"reviews", "forge_sync"},
			Prompt: "Audit review and mirror pipeline integrity: verify adversarial reviews are triggering across tasks/ships and looping to completion (check unfinished/uncounted rates and quota deferrals), " +
				"confirm ForgeSync is syncing PRs/branches without stalling on gitleaks exposed-secret false positives or sync errors, " +
				"and verify CodeRabbit is firing across PRs without silently stopping or starving other PRs under tight quota (multiple fires on one PR are fine when quota has room). " +
				"Flag silent guard degradations, bypasses missing retros, or recurring loop failures immediately.",
		},
		{
			ID:                   "token_burn_guard",
			Title:                "Token usage, cache regressions, and review burn guard",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "quota",
			DeterministicSources: []string{"usage"},
			Prompt: "Audit token usage and cost for automatic PR reviews, adversarial reviews, and coding sessions against trailing baselines. " +
				"Catch prompt-prefix / cache-hit regressions, spend or token spikes, high AI task failure storms (such as review or decision models failing repeatedly), and single-PR audit loop storms early.",
		},
		{
			ID:                   "request_hygiene",
			Title:                "Human request hygiene and unattended guard blocks",
			Cadence:              CadenceDaily,
			Enabled:              true,
			Builtin:              true,
			Category:             "operations",
			DeterministicSources: []string{"requests"},
			Prompt: "Audit open `wp request` items: flag requests that do not actually need a human (missing permissions an agent could avoid, agent-prepared shell commands handed to a person, or already-decided topics), " +
				"requests stale for >14 days, and unattended guard/hook blocks where an agent stalled without filing a request. " +
				"Recommend closing, answering, or converting unnecessary requests into agent tasks.",
		},

		// ── Weekly checks (6) ──────────────────────────────────────────────
		{
			ID:                   "quota_and_openllms",
			Title:                "Quota utilization, 429s, and OpenLLMs routing",
			Cadence:              CadenceWeekly,
			Enabled:              true,
			Builtin:              true,
			Category:             "quota",
			DeterministicSources: []string{"usage"},
			Prompt: "Evaluate provider quota utilization against period-end resets (avoiding both throttling and wasted credits/quota), " +
				"OpenLLMs routing correctness, 429 rate limits occurring despite remaining quota headroom, and concrete workloads that can be safely offloaded to OpenLLMs models without sacrificing quality.",
		},
		{
			ID:                   "pr_whack_a_mole",
			Title:                "PR review whack-a-mole loops and architectural churn",
			Cadence:              CadenceWeekly,
			Enabled:              true,
			Builtin:              true,
			Category:             "reviews",
			DeterministicSources: []string{"reviews"},
			Prompt: "Inspect high-churn PRs with repeated review rounds, force-pushes, or ping-pong fixes. " +
				"Determine whether agents are applying symptom patches in a whack-a-mole loop instead of stepping back to fix the underlying architecture, " +
				"and identify systemic design issues worth a dedicated refactoring task.",
		},
		{
			ID:                   "agent_harness_and_wp_usage",
			Title:                "Cross-harness wp CLI adoption, tool waste, and error rates",
			Cadence:              CadenceWeekly,
			Enabled:              true,
			Builtin:              true,
			Category:             "sessions",
			DeterministicSources: []string{"usage"},
			Prompt: "Compare `wp` CLI usage (`wp next`, `wp ship`, `wp code find/show`, `wp testsum`) across agent harnesses and model families. " +
				"Look for repeated redundant tool calls after `wp` commands or context compaction, elevated `wp` CLI error rates, or harness-specific misconfigurations causing friction.",
		},
		{
			ID:                   "model_roles_and_efficacy",
			Title:                "Model role fit, compaction cost, and telemetry gaps",
			Cadence:              CadenceWeekly,
			Enabled:              true,
			Builtin:              true,
			Category:             "quota",
			DeterministicSources: []string{"usage"},
			Prompt: "Audit model assignment quality: Sonnet misused for ambiguous planning or stronger models deferring judgment to Sonnet; " +
				"Opus/Fable quality drops or wasteful main-thread file-search loops; heavy frontier models used for routine babysits; " +
				"multi-compaction session frequency and token cost; and empty-model recording gaps in telemetry.",
		},
		{
			ID:                   "transcript_fanout_audit",
			Title:                "Transcript fanout audit of feature efficacy and agent claims",
			Cadence:              CadenceWeekly,
			Enabled:              true,
			Builtin:              true,
			Category:             "quality",
			DeterministicSources: []string{"usage", "reviews"},
			Prompt: "Run parallel scout fanouts (Claude Haiku fanouts when Claude Code 5-hour and weekly quota have headroom; otherwise Gemini's native `fanout-coordinator` Flash fanouts or OpenLLMs DeepSeek via `llm-task` / `wp scout`) over recent session transcripts and session facts to verify whether Waypoint features are actually helping, " +
				"check agent claims ('fixed', 'verified', 'browser-checked', 'tests pass') against real command/tool evidence, " +
				"and surface recurring friction points that don't appear in aggregate metrics.",
		},
		{
			ID:                   "stale_todos_and_bottlenecks",
			Title:                "Stale To Do items, test bottlenecks, and reviewer verdicts",
			Cadence:              CadenceWeekly,
			Enabled:              true,
			Builtin:              true,
			Category:             "quality",
			DeterministicSources: []string{"backlog", "ci", "reviews"},
			Prompt: "Review To Do tasks stale for >30 days or already superseded by merged work; identify the slowest CI and test bottlenecks for hill-climbing; " +
				"and evaluate reviewer model effectiveness, including unexplained `rejected` audit verdicts or noisy low-signal review comments.",
		},

		// ── Monthly checks (4) ─────────────────────────────────────────────
		{
			ID:                   "goal_drift",
			Title:                "Project goal alignment and ungrounded work",
			Cadence:              CadenceMonthly,
			Enabled:              true,
			Builtin:              true,
			Category:             "strategy",
			DeterministicSources: []string{"backlog"},
			Prompt: "Assess strategic alignment against stated project goals: flag goals with zero traced work, open tasks untraceable to any goal, " +
				"and shipped work over the past month compared to stated priorities. Call out busywork or drift early.",
		},
		{
			ID:                   "prompts_and_progressive_disclosure",
			Title:                "Prompt bloat, tone, and progressive disclosure audit",
			Cadence:              CadenceMonthly,
			Enabled:              true,
			Builtin:              true,
			Category:             "strategy",
			DeterministicSources: []string{"usage"},
			Prompt: "Audit system prompts, AGENTS.md/rules, hooks, `wp next` briefs, skills, and injected context for token bloat, stale instructions, " +
				"overly authoritative or contradictory directives, and missing progressive disclosure. Propose concrete trims or restructurings.",
		},
		{
			ID:                   "rule_compliance_and_gating",
			Title:                "Rule compliance, test-proof rate, and brittle proxy gates",
			Cadence:              CadenceMonthly,
			Enabled:              true,
			Builtin:              true,
			Category:             "quality",
			DeterministicSources: []string{"backlog", "reviews"},
			Prompt: "Audit rule compliance across the month: recurring mistake classes that still have 0 deterministic checks landed, " +
				"bug-fix test-proof rate (fail-without-fix / red-before-green) and fixes-of-fixes rate, " +
				"and any brittle regex, keyword, or threshold proxy gates that should be replaced by direct intent-solving designs.",
		},
		{
			ID:                   "graduation_to_deterministic",
			Title:                "Graduate recurring LLM findings to deterministic checks",
			Cadence:              CadenceMonthly,
			Enabled:              true,
			Builtin:              true,
			Category:             "strategy",
			DeterministicSources: []string{"heartbeats", "problems"},
			Prompt: "Review findings from the past month's daily and weekly reviews to identify recurring issues currently detected only by LLM inspection. " +
				"Recommend concrete deterministic checks, snapshot collectors, CLI guards, or automated fixes so future periodic reviews need less LLM effort.",
		},
	}
}
