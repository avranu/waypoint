export type PipelineLayerSource = 'system' | 'user' | 'project' | 'repo'

export interface PipelineCheckMeta {
  id: string
  label: string
  every_round: boolean
  expanded?: boolean
  default_model: string
  description: string
}

export interface PipelineCheckConfig {
  enabled: boolean
  model?: string
}

export interface PipelineCheckOverride {
  enabled?: boolean
  model?: string
}

export interface PipelineConfig {
  expanded_checks: boolean
  checks: Record<string, PipelineCheckConfig>
}

export interface PipelineConfigOverride {
  expanded_checks?: boolean
  checks?: Record<string, PipelineCheckOverride>
}

// checkStateLabel is what a check's Effective badge says, matching `wp pipeline
// show` (pipeline.Config Runs and GatedOff): an expanded check that is on but
// held back because expanded checks are off reads "Off (expanded off)"; a check
// switched off reads "Off" whatever expanded checks say.
export function checkStateLabel(
  meta: PipelineCheckMeta,
  eff: PipelineCheckConfig | undefined,
  expandedChecks: boolean,
): string {
  if (!eff?.enabled) return 'Off'
  return meta.expanded && !expandedChecks ? 'Off (expanded off)' : 'On'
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
