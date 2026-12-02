export type PipelineLayerSource = 'system' | 'user' | 'project' | 'repo'

export type DeterministicGateMode = 'off' | 'warn' | 'block'

export interface PipelineCheckMeta {
  id: string
  label: string
  every_round: boolean
  expanded?: boolean
  tier: 'mechanical' | 'judgment' | 'two_stage' | 'propose_judge' | string
  default_model: string
  default_judge_model?: string
  diff_types?: string[]
  human_only?: boolean
  description: string
}

export interface PipelineDeterministicMeta {
  id: string
  label: string
  default_mode: DeterministicGateMode
  description: string
}

export interface PipelineCheckConfig {
  enabled: boolean
  runs?: boolean
  model?: string
  judge_model?: string
}

export interface PipelineCheckOverride {
  enabled?: boolean
  model?: string
  judge_model?: string
}

export interface PipelineDeterministicConfig {
  mode: DeterministicGateMode
  ui_globs?: string[]
}

export interface PipelineDeterministicOverride {
  mode?: DeterministicGateMode
  ui_globs?: string[]
}

export interface PipelineLoopPolicy {
  max_rounds: number
  yield_floor: number
  need_base: number
  need_growth: number
  disable_probes: boolean
}

export interface PipelineLoopPolicyOverride {
  max_rounds?: number
  yield_floor?: number
  need_base?: number
  need_growth?: number
  disable_probes?: boolean
}

export interface PipelineAggregatorConfig {
  max_findings: number
}

export interface PipelineAggregatorOverride {
  max_findings?: number
}

export interface PipelineMultiModelConfig {
  enabled: boolean
  families: string[]
  family_targets?: Record<string, string>
  trigger_stakes: string[]
  first_round_only: boolean
  max_concurrent_gateway: number
  report_openllms: boolean
}

export interface PipelineMultiModelOverride {
  enabled?: boolean
  families?: string[]
  family_targets?: Record<string, string | undefined>
  trigger_stakes?: string[]
  first_round_only?: boolean
  max_concurrent_gateway?: number
  report_openllms?: boolean
}

export interface PipelinePreTaskBlockMeta {
  id: string
  kind: string
  label: string
  default_phase: 'pre_launch' | 'post_worktree' | string
  default_enabled: boolean
  default_stale_hours?: number
  default_timeout_sec: number
  description: string
}

export interface PipelinePreTaskBlock {
  id: string
  kind: string
  label: string
  phase: 'pre_launch' | 'post_worktree' | string
  enabled: boolean
  blocking?: boolean
  stale_hours?: number
  timeout_sec?: number
  command?: string
  command_sha256?: string
  source?: PipelineLayerSource
  authorized?: boolean
  trust_status?: string
  trust_reason?: string
  configured_by?: string
}

export interface PipelinePreTaskBlockOverride {
  enabled?: boolean
  blocking?: boolean
  stale_hours?: number
  timeout_sec?: number
}

export interface PipelineCustomPreTaskCommand {
  id: string
  label?: string
  phase?: 'pre_launch' | 'post_worktree' | ''
  command: string
  enabled: boolean
  blocking?: boolean
  timeout_sec?: number
}

export interface PipelineConfig {
  expanded_checks: boolean
  checks: Record<string, PipelineCheckConfig>
  deterministic: Record<string, PipelineDeterministicConfig>
  loop: PipelineLoopPolicy
  aggregator: PipelineAggregatorConfig
  multi_model: PipelineMultiModelConfig
  pre_task: PipelinePreTaskBlock[]
}

export interface PipelineConfigOverride {
  expanded_checks?: boolean
  checks?: Record<string, PipelineCheckOverride>
  deterministic?: Record<string, PipelineDeterministicOverride>
  loop?: PipelineLoopPolicyOverride
  aggregator?: PipelineAggregatorOverride
  multi_model?: PipelineMultiModelOverride
  pre_task?: Record<string, PipelinePreTaskBlockOverride>
  custom_pre_task?: PipelineCustomPreTaskCommand[]
}

// checkStateLabel is what a check's Effective badge says, driven by the
// server-computed `runs` flag (falling back to the same expanded-gate rule when
// absent): an enabled expanded check held back by expanded_checks=false reads
// "Off (expanded off)"; a check switched off reads "Off".
export function checkStateLabel(
  meta: PipelineCheckMeta,
  eff: PipelineCheckConfig | undefined,
  expandedChecks: boolean,
): string {
  if (!eff?.enabled) return 'Off'
  const runs = eff.runs ?? (!meta.expanded || expandedChecks)
  return runs ? 'On' : 'Off (expanded off)'
}

export interface UserPipelineDefaults {
  user_id: number
  expanded_checks: boolean
  overrides: PipelineConfigOverride
  version: number
  updated_at?: string
}

export interface SaveUserPipelineDefaultsInput {
  expected_version?: number
  expanded_checks?: boolean
  overrides?: PipelineConfigOverride
}

export interface SavePipelineOverrideInput {
  expected_version?: number
  overrides: PipelineConfigOverride
}

export interface PipelineLayerProvenance {
  expanded_checks: PipelineLayerSource
  checks: Record<string, PipelineLayerSource>
  deterministic: Record<string, PipelineLayerSource>
  loop: PipelineLayerSource
  aggregator: PipelineLayerSource
  multi_model: PipelineLayerSource
  pre_task: Record<string, PipelineLayerSource>
}

export interface ResolvedPipeline {
  project_id: number
  repo: string
  source: PipelineLayerSource
  version: number
  effective: PipelineConfig
  user_defaults: UserPipelineDefaults
  project_override: PipelineConfigOverride
  repo_override: PipelineConfigOverride
  provenance: PipelineLayerProvenance
  repo_overrides: string[]
  catalog: PipelineCheckMeta[]
  deterministic_catalog: PipelineDeterministicMeta[]
  pre_task_catalog: PipelinePreTaskBlockMeta[]
  updated_at?: string
}

export interface PipelineCheckRunRecord {
  id: number
  project_id: number
  repo?: string
  issue_id?: number
  issue_key?: string
  audit_id?: number
  phase: string
  category: string
  check_name: string
  model?: string
  judge_model?: string
  diff_type?: string
  verdict: string
  findings_count: number
  confirmed_count: number
  fixed_count: number
  rejected_count: number
  cost_usd: number
  duration_ms: number
  summary?: string
  created_at: string
}

export interface PipelineCheckEfficacyStat {
  check_name: string
  phase: string
  category: string
  model: string
  judge_model?: string
  diff_type?: string
  runs: number
  passed: number
  warned: number
  failed: number
  skipped: number
  errors: number
  findings: number
  confirmed: number
  fixed: number
  rejected: number
  confirmation_rate: number
  settled_precision: number
  prior_weight: number
  avg_ms: number
  total_cost_usd: number
}

export interface PipelineEfficacyAlarm {
  severity: 'high' | 'medium' | string
  kind: string
  target: string
  message: string
}

export interface PipelineEfficacyReport {
  days: number
  repo?: string
  total_runs: number
  total_cost_usd: number
  by_check: PipelineCheckEfficacyStat[]
  alarms: PipelineEfficacyAlarm[]
}

export interface PipelineDiffFile {
  path: string
  added: number
  deleted: number
  is_new?: boolean
  is_deleted?: boolean
  binary?: boolean
}

export interface PipelineDiffProfile {
  diff_type: 'code' | 'docs_only' | 'config_only' | 'tests_only' | 'mixed' | string
  unknown?: boolean
  files?: PipelineDiffFile[]
  code_files?: string[]
  test_files?: string[]
  doc_files?: string[]
  config_files?: string[]
  other_files?: string[]
  ui_files?: string[]
  new_code_files?: string[]
  added_code_lines?: number
  rendered_ui?: boolean
  domains?: string[]
}

export interface PipelineSimulateInput {
  repo?: string
  overrides?: PipelineConfigOverride
  paths?: string[]
  diff?: string
  stakes?: 'high' | 'elevated' | 'normal' | 'unknown'
  round?: number
  human_task?: boolean
}

export interface PipelineSimulatedPreTaskStep {
  id: string
  label: string
  kind: string
  phase: string
  enabled: boolean
  blocking?: boolean
  will_run: boolean
  skip_reason?: string
  condition?: string
  source: PipelineLayerSource
  timeout_sec?: number
  command_sha256?: string
}

export interface PipelineSimulatedGate {
  id: string
  label: string
  mode: DeterministicGateMode
  will_run: boolean
  skip_reason?: string
  triggered_hint?: string
  source: PipelineLayerSource
  ui_globs?: string[]
}

export interface PipelineSimulatedCheck {
  id: string
  label: string
  tier: string
  expanded?: boolean
  every_round: boolean
  human_only?: boolean
  model: string
  judge_model?: string
  will_run: boolean
  skip_reason?: string
  source: PipelineLayerSource
}

export interface PipelineSimulatedCouncil {
  enabled: boolean
  will_run: boolean
  skip_reason?: string
  families: string[]
  family_targets?: Record<string, string>
  trigger_stakes: string[]
  first_round_only: boolean
  max_concurrent_gateway: number
  report_openllms: boolean
  /** Set when the council runs: families may still be skipped at run time. */
  family_caveat?: string
  source: PipelineLayerSource
}

export interface PipelineSimulateCounts {
  pre_task_active: number
  pre_task_total: number
  deterministic_block: number
  deterministic_warn: number
  deterministic_off: number
  checks_active: number
  checks_skipped: number
  council_families: number
}

export interface PipelineSimulateResult {
  repo?: string
  source: PipelineLayerSource | 'draft'
  stakes: string
  round: number
  human_task: boolean
  diff_profile: PipelineDiffProfile
  pre_task: PipelineSimulatedPreTaskStep[]
  deterministic: PipelineSimulatedGate[]
  checks: PipelineSimulatedCheck[]
  council: PipelineSimulatedCouncil
  /** True when round is past loop.max_rounds: the review loop ends before it. */
  loop_ended?: boolean
  loop: PipelineLoopPolicy
  aggregator: PipelineAggregatorConfig
  counts: PipelineSimulateCounts
}

/**
 * Canonicalizes a repository slug identically to backend pipeline.NormalizeRepo:
 * the ".git" suffix is trimmed case-sensitively before lowercasing, so
 * "Org/Repo.GIT" stays "org/repo.git" as it does on the server.
 */
export function normalizeRepoSlug(repo: string): string {
  return repo
    .trim()
    .replace(/^\/+|\/+$/g, '')
    .replace(/\.git$/, '')
    .toLowerCase()
}

export function verdictTone(verdict: string): string {
  switch (verdict) {
    case 'pass':
      return 'border-emerald-500/30 bg-emerald-500/10 text-emerald-500'
    case 'warn':
      return 'border-amber-500/30 bg-amber-500/10 text-amber-500'
    case 'fail':
    case 'error':
      return 'border-rose-500/30 bg-rose-500/10 text-rose-500'
    default:
      return 'border-line bg-bg/60 text-muted'
  }
}
