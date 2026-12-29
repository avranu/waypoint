export type PeriodicReviewCadence = 'daily' | 'weekly' | 'monthly'

export type PeriodicReviewRunStatus =
  'queued' | 'running' | 'verifying' | 'done' | 'quiet' | 'failed' | 'cancelled'

export type PeriodicReviewTriggerKind = 'scheduled' | 'manual' | 'incident'

export type PeriodicReviewVerifyStatus = 'verified' | 'partial' | 'missed'

export interface PeriodicReviewModelChoice {
  cli: string
  model: string
  effort?: string
}

export interface PeriodicReviewCheck {
  id: string
  title: string
  cadence: PeriodicReviewCadence
  enabled: boolean
  prompt: string
  builtin: boolean
  category?: string
  deterministic_sources?: string[]
}

export interface PeriodicReviewCadenceSchedule {
  enabled: boolean
  at: string
  weekday: number
  month_day?: number
  extra_prompt?: string
  wake_only_on_change?: boolean
  triage_on_quiet?: boolean
}

export interface PeriodicReviewIncidentTriggerConfig {
  enabled: boolean
  cooldown_minutes?: number
  min_gap_minutes?: number
  max_per_day?: number
}

export interface PeriodicReviewConfig {
  enabled: boolean
  time_zone: string
  repo?: string
  model: PeriodicReviewModelChoice
  fallback_models?: PeriodicReviewModelChoice[]
  verify_coverage: boolean
  verify_model: PeriodicReviewModelChoice
  auto_file_tasks: boolean
  auto_file_requests: boolean
  auto_fix_safe?: boolean
  /** Runs that read admin-only server-wide telemetry may file items too. */
  allow_server_wide_auto_file?: boolean
  incident_trigger?: PeriodicReviewIncidentTriggerConfig
  daily: PeriodicReviewCadenceSchedule
  weekly: PeriodicReviewCadenceSchedule
  monthly: PeriodicReviewCadenceSchedule
  checks: PeriodicReviewCheck[]
}

export interface PeriodicReviewHeartbeat {
  cadence: PeriodicReviewCadence
  enabled: boolean
  last_run_at?: string | null
  last_success_at?: string | null
  last_status?: string
  overdue: boolean
}

export interface PeriodicReviewConfigView {
  project_key: string
  owner_user_id: number
  config: PeriodicReviewConfig
  next_runs: Record<string, string | null>
  heartbeat: PeriodicReviewHeartbeat[]
  updated_at?: string | null
}

export interface PeriodicReviewSlowTest {
  name: string
  package?: string
  duration_sec: number
  count?: number
}

export interface PeriodicReviewMergeLineStatus {
  project_key?: string
  repo: string
  base: string
  armed: number
  moving: number
  resting?: number
  unwatched?: number
  needs_person_count?: number
  gave_up_count?: number
  no_babysitter_count?: number
  no_babysitter_oldest_sec?: number
  stalled?: boolean
  front_waiting?: boolean
  line_frozen?: boolean
  at_front_sec?: number
  stall_threshold_sec?: number
  front_pr?: number
  front_title?: string
  front_draft?: boolean
  front_state?: string
  front_wait?: string
  front_wait_sec?: number
  front_round?: number
  needs_person_prs?: number[]
  gave_up_prs?: number[]
  no_babysitter_prs?: number[]
  last_merge_at?: string | null
  merges_24h?: number
}

export interface PeriodicReviewUrgentPRStall {
  project_key?: string
  repo: string
  number: number
  title?: string
  url?: string
  base?: string
  draft?: boolean
  ci_state?: string
  gate_open?: number
  babysit_state?: string
  reason: string
  detail?: string
  wait_sec: number
  audit_retries?: number
}

export interface PeriodicReviewCISnapshot {
  queued_runs: number
  running_runs: number
  stalled_merges: number
  failed_runs_24h: number
  total_runs_24h: number
  queue_wait_p50_sec: number
  queue_wait_p90_sec: number
  run_duration_p50_sec: number
  run_duration_p90_sec: number
  open_to_merge_p50_min: number
  open_to_merge_p90_min: number
  slowest_tests?: PeriodicReviewSlowTest[]
  merge_lines?: PeriodicReviewMergeLineStatus[]
  fleet_merge_lines?: PeriodicReviewMergeLineStatus[]
  urgent_pr_stalls?: PeriodicReviewUrgentPRStall[]
  fleet_urgent_pr_stalls?: PeriodicReviewUrgentPRStall[]
}

export interface PeriodicReviewProblemItem {
  id?: string
  kind: string
  subject?: string
  severity?: string
  summary: string
  count?: number
  first_seen?: string
  last_seen?: string
}

export interface PeriodicReviewJobHealthItem {
  name: string
  status: string
  last_run_at?: string
  last_error?: string
  stalled_since?: string
}

export interface PeriodicReviewCollectorItem {
  name: string
  status: string
  last_ok_at?: string
  last_error?: string
  lag_sec?: number
}

export interface PeriodicReviewAITaskFailure {
  kind: string
  model?: string
  count: number
  last_error?: string
  last_at?: string
}

export interface PeriodicReviewBabysitterHealth {
  active_total: number
  armed_active: number
  quota_paused: number
  resting: number
  needs_person: number
  fault_backoff: number
  gave_up_24h: number
  no_babysitter_armed: number
  oldest_paused_sec?: number
  paused_clis?: string[]
  sample_wait?: string
}

export interface PeriodicReviewProblemsSnapshot {
  unacked_problems: number
  stalled_jobs: number
  stalled_collectors: number
  failing_ai_tasks: number
  dropped_sessions: number
  stale_babysits: number
  stuck_sessions: number
  babysitters?: PeriodicReviewBabysitterHealth
  fleet_babysitters?: PeriodicReviewBabysitterHealth | null
  problems?: PeriodicReviewProblemItem[]
  jobs?: PeriodicReviewJobHealthItem[]
  collectors?: PeriodicReviewCollectorItem[]
  ai_task_failures?: PeriodicReviewAITaskFailure[]
}

export interface PeriodicReviewDuplicateIssue {
  issue_key: string
  session_count?: number
  open_pr_count?: number
  pr_numbers?: number[]
  session_ids?: string[]
  detail?: string
}

export interface PeriodicReviewDuplicatesSnapshot {
  duplicate_dispatch_count: number
  duplicate_pr_count: number
  issues?: PeriodicReviewDuplicateIssue[]
}

export interface PeriodicReviewStrandedSample {
  kind: string
  issue_key?: string
  branch?: string
  path?: string
  detail: string
}

export interface PeriodicReviewStrandedSnapshot {
  total_stranded: number
  unpushed_branches: number
  dirty_idle_worktrees: number
  branches_without_pr: number
  killed_ships: number
  done_with_open_child: number
  samples?: PeriodicReviewStrandedSample[]
}

export interface PeriodicReviewChurnPR {
  number: number
  issue_key?: string
  title?: string
  rounds: number
  commits?: number
  state?: string
}

export interface PeriodicReviewReviewsSnapshot {
  unfinished_rounds: number
  skip_review_count: number
  skip_missing_retro: number
  zero_gate_merges: number
  coderabbit_missing: number
  forge_sync_lagging: number
  churn_pr_count: number
  rejected_unexplained: number
  fix_proof_rate_pct: number
  has_fix_proof_rate?: boolean
  fixes_of_fixes_count: number
  churn_prs?: PeriodicReviewChurnPR[]
}

export interface PeriodicReviewFlaggedRequest {
  id: string
  kind?: string
  title: string
  reason: string
  age_days?: number
  created_at?: string
}

export interface PeriodicReviewRequestsSnapshot {
  open_count: number
  stale_over_14d_count: number
  guard_blocks_no_req: number
  questionable_count: number
  flagged?: PeriodicReviewFlaggedRequest[]
}

export interface PeriodicReviewResourcesSnapshot {
  disk_free_mb: number
  disk_total_mb?: number
  disk_used_pct?: number
  db_size_mb?: number
  transcript_size_mb?: number
  mem_free_mb?: number
  mem_total_mb?: number
  last_tidy_reclaimed_mb?: number
  last_tidy_at?: string
}

export interface PeriodicReviewUsageSnapshot {
  sessions_count: number
  multi_compaction_sessions: number
  total_compactions?: number
  wp_error_rate_pct: number
  wp_command_count?: number
  empty_model_sessions: number
  heavy_model_babysits: number
  rate_limit_429_count: number
  openllms_share_pct?: number
  total_cost_usd?: number
  quota_utilization_pct?: Record<string, number>
  model_sessions?: Record<string, number>
}

export interface PeriodicReviewBacklogSnapshot {
  open_issues: number
  stale_todo_over_30d: number
  ungrounded_open_issues: number
  zero_work_goals: number
  open_mistake_classes: number
  mistakes_no_det_check: number
}

export interface PeriodicReviewAnomaly {
  code: string
  category: string
  severity: 'high' | 'medium' | 'low' | string
  summary: string
  value?: string
}

export interface PeriodicReviewCheckError {
  source: string
  error: string
}

export interface PeriodicReviewIncidentSignal {
  code: string
  key: string
  scope: 'project' | 'fleet' | string
  severity: 'high' | 'medium' | 'low' | string
  repo?: string
  base?: string
  project_key?: string
  pr_number?: number
  summary: string
  detail?: string
  next?: string
}

export interface PeriodicReviewIncidentAssessment {
  triggered: boolean
  fingerprint?: string
  summary?: string
  signals?: PeriodicReviewIncidentSignal[]
}

export interface PeriodicReviewSnapshot {
  project_key: string
  cadence?: string
  captured_at: string
  window_days?: number
  ci: PeriodicReviewCISnapshot
  problems: PeriodicReviewProblemsSnapshot
  duplicates: PeriodicReviewDuplicatesSnapshot
  stranded: PeriodicReviewStrandedSnapshot
  reviews: PeriodicReviewReviewsSnapshot
  requests: PeriodicReviewRequestsSnapshot
  resources: PeriodicReviewResourcesSnapshot
  usage: PeriodicReviewUsageSnapshot
  backlog: PeriodicReviewBacklogSnapshot
  heartbeats?: PeriodicReviewHeartbeat[]
  anomalies?: PeriodicReviewAnomaly[]
  errors?: PeriodicReviewCheckError[]
  incident?: PeriodicReviewIncidentAssessment | null
}

export interface PeriodicReviewMetricDelta {
  key: string
  label: string
  previous: number
  current: number
  delta: number
  unit?: string
  worse: boolean
  improved: boolean
  significant?: boolean
}

export interface PeriodicReviewDelta {
  has_baseline: boolean
  prev_captured_at?: string | null
  metrics?: PeriodicReviewMetricDelta[]
  new_anomalies?: PeriodicReviewAnomaly[]
  resolved_anomalies?: string[]
  has_significant_change: boolean
}

export interface PeriodicHealthSnapshot {
  snapshot: PeriodicReviewSnapshot
  delta: PeriodicReviewDelta
  markdown: string
}

export interface PeriodicReviewCheckResult {
  check_id: string
  status: 'ok' | 'finding' | 'skipped' | 'blocked' | string
  summary: string
  evidence?: string
  finding_count?: number
}

export interface PeriodicReviewFinding {
  id?: string
  check_id: string
  title: string
  severity: 'high' | 'medium' | 'low' | string
  confidence: 'high' | 'medium' | 'low' | string
  recurrence: 'new' | 'recurring' | 'resolved' | string
  summary: string
  evidence: string
  recommended_action?: string
  filed_key?: string
  needs_human_decision?: boolean
}

export interface PeriodicReviewFiledItem {
  kind: 'task' | 'request' | 'comment' | string
  key: string
  title: string
  reason?: string
  check_id?: string
}

export interface PeriodicReviewAutoFix {
  action: string
  target: string
  outcome: 'fixed' | 'failed' | 'skipped' | string
  detail?: string
}

export interface PeriodicReviewDeterministicRecommendation {
  title: string
  check_id?: string
  description: string
  source?: string
}

export interface PeriodicReviewReport {
  summary: string
  overall_status: 'healthy' | 'attention' | 'critical' | 'quiet' | string
  check_results: PeriodicReviewCheckResult[]
  findings: PeriodicReviewFinding[]
  filed_items?: PeriodicReviewFiledItem[]
  auto_fixes?: PeriodicReviewAutoFix[]
  deterministic_graduations?: PeriodicReviewDeterministicRecommendation[]
  creative_observations?: string[]
}

export interface PeriodicReviewCheckVerification {
  check_id: string
  status: PeriodicReviewVerifyStatus | string
  evidence: string
}

export interface PeriodicReviewVerification {
  summary: string
  checks: PeriodicReviewCheckVerification[] | null
  checked_count: number
  partial_count: number
  missed_count: number
  coverage_pct: number
  all_checked: boolean
}

export interface PeriodicReviewRunSummary {
  id: number
  project_key: string
  cadence: PeriodicReviewCadence
  period_key: string
  trigger_kind: PeriodicReviewTriggerKind | string
  status: PeriodicReviewRunStatus | string
  model?: string
  page_id?: number | null
  page_code?: string
  findings_count: number
  filed_issues: PeriodicReviewFiledItem[]
  filed_requests: PeriodicReviewFiledItem[]
  coverage_verified?: boolean | null
  coverage_pct?: number | null
  coverage_checked?: number
  coverage_total?: number
  summary?: string
  /** Written from server-wide telemetry this viewer can't see: the counts are left out too. */
  report_withheld?: boolean
  error?: string
  started_at: string
  finished_at?: string | null
}

export interface PeriodicReviewRun {
  id: number
  project_key: string
  cadence: PeriodicReviewCadence
  period_key: string
  trigger_kind: PeriodicReviewTriggerKind | string
  status: PeriodicReviewRunStatus | string
  model?: string
  runner_job_id?: number | null
  verify_job_id?: number | null
  page_id?: number | null
  page_code?: string
  snapshot?: PeriodicReviewSnapshot | null
  delta?: PeriodicReviewDelta | null
  report?: PeriodicReviewReport | null
  report_text?: string
  /** The report was written from server-wide telemetry this viewer can't see. */
  report_withheld?: boolean
  verification?: PeriodicReviewVerification | null
  findings_count: number
  filed_issues: PeriodicReviewFiledItem[]
  filed_requests: PeriodicReviewFiledItem[]
  coverage_verified?: boolean | null
  error?: string
  started_at: string
  finished_at?: string | null
}

export const CADENCES: readonly PeriodicReviewCadence[] = ['daily', 'weekly', 'monthly'] as const

export const CADENCE_LABELS: Record<PeriodicReviewCadence, string> = {
  daily: 'Daily',
  weekly: 'Weekly',
  monthly: 'Monthly',
}

export const WEEKDAY_LABELS: readonly string[] = [
  'Sunday',
  'Monday',
  'Tuesday',
  'Wednesday',
  'Thursday',
  'Friday',
  'Saturday',
]

export const ALLOWED_CLIS: readonly string[] = [
  'antigravity',
  'claude',
  'codex',
  'opencode',
  'cursor',
]

export interface ModelPreset {
  id: string
  label: string
  choice: PeriodicReviewModelChoice
}

export const MODEL_PRESETS: readonly ModelPreset[] = [
  {
    id: 'antigravity/gemini-4-neon/high',
    label: 'Gemini 4 Neon (Antigravity)',
    choice: { cli: 'antigravity', model: 'gemini-4-neon', effort: 'high' },
  },
  {
    id: 'claude/opus/high',
    label: 'Claude Opus (Claude CLI — latest)',
    choice: { cli: 'claude', model: 'opus', effort: 'high' },
  },
  {
    id: 'claude/sonnet/high',
    label: 'Claude Sonnet (Claude CLI — latest)',
    choice: { cli: 'claude', model: 'sonnet', effort: 'high' },
  },
  {
    id: 'codex/gpt-5.4/high',
    label: 'GPT-5.4 (Codex)',
    choice: { cli: 'codex', model: 'gpt-5.4', effort: 'high' },
  },
]

export const COMMON_TIMEZONES: readonly string[] = [
  'UTC',
  'America/New_York',
  'America/Chicago',
  'America/Denver',
  'America/Los_Angeles',
  'Europe/London',
  'Europe/Berlin',
  'Asia/Tokyo',
  'Australia/Sydney',
]

export function cadenceLabel(cadence: string): string {
  return CADENCE_LABELS[cadence as PeriodicReviewCadence] ?? cadence
}

export function isActiveRunStatus(status: string): boolean {
  return status === 'queued' || status === 'running' || status === 'verifying'
}

export type BadgeTone = 'ok' | 'warn' | 'danger' | 'accent' | 'info' | 'muted'

const TONE_COLOR: Record<BadgeTone, string | undefined> = {
  ok: 'var(--wp-ok)',
  warn: 'var(--wp-warn)',
  danger: 'var(--wp-danger)',
  accent: 'var(--wp-accent)',
  info: 'var(--wp-info)',
  muted: undefined,
}

export function toneColor(tone: BadgeTone): string | undefined {
  return TONE_COLOR[tone]
}

export function runStatusMeta(status: string): { label: string; tone: BadgeTone } {
  switch (status) {
    case 'done':
      return { label: 'Done', tone: 'ok' }
    case 'quiet':
      return { label: 'Quiet', tone: 'muted' }
    case 'running':
      return { label: 'Running', tone: 'info' }
    case 'verifying':
      return { label: 'Verifying', tone: 'accent' }
    case 'queued':
      return { label: 'Queued', tone: 'warn' }
    case 'failed':
      return { label: 'Failed', tone: 'danger' }
    case 'cancelled':
      return { label: 'Cancelled', tone: 'muted' }
    default:
      return { label: status || 'Never run', tone: 'muted' }
  }
}

export function overallStatusMeta(status: string): { label: string; tone: BadgeTone } {
  switch (status) {
    case 'healthy':
      return { label: 'Healthy', tone: 'ok' }
    case 'attention':
      return { label: 'Needs attention', tone: 'warn' }
    case 'critical':
      return { label: 'Critical', tone: 'danger' }
    case 'quiet':
      return { label: 'Quiet', tone: 'muted' }
    default:
      return { label: status || 'Unknown', tone: 'muted' }
  }
}

export function severityTone(severity: string): BadgeTone {
  switch (severity.toLowerCase()) {
    case 'high':
    case 'critical':
      return 'danger'
    case 'medium':
    case 'warn':
      return 'warn'
    case 'low':
      return 'info'
    default:
      return 'muted'
  }
}

export function recurrenceMeta(recurrence: string): { label: string; tone: BadgeTone } {
  switch (recurrence.toLowerCase()) {
    case 'new':
      return { label: 'New', tone: 'info' }
    case 'recurring':
      return { label: 'Recurring', tone: 'warn' }
    case 'resolved':
      return { label: 'Resolved', tone: 'ok' }
    default:
      return { label: recurrence, tone: 'muted' }
  }
}

export function verifyStatusMeta(status: string): { label: string; tone: BadgeTone } {
  switch (status.toLowerCase()) {
    case 'verified':
      return { label: 'Verified', tone: 'ok' }
    case 'partial':
      return { label: 'Partial', tone: 'warn' }
    case 'missed':
      return { label: 'Missed', tone: 'danger' }
    default:
      return { label: status, tone: 'muted' }
  }
}

export function formatSeconds(sec: number): string {
  if (!Number.isFinite(sec) || sec <= 0) return '0s'
  const total = Math.round(sec)
  if (total < 60) return `${total}s`
  const m = Math.floor(total / 60)
  const s = total % 60
  if (m < 60) return s > 0 ? `${m}m ${s}s` : `${m}m`
  const h = Math.floor(m / 60)
  const remM = m % 60
  return remM > 0 ? `${h}h ${remM}m` : `${h}h`
}

export function formatMinutes(min: number): string {
  if (!Number.isFinite(min) || min <= 0) return '0m'
  const total = Math.round(min)
  if (total < 60) return `${total}m`
  const h = Math.floor(total / 60)
  const m = total % 60
  return m > 0 ? `${h}h ${m}m` : `${h}h`
}

export function formatMB(mb: number): string {
  if (!Number.isFinite(mb) || mb <= 0) return '0 MB'
  const rounded = Math.round(mb)
  if (rounded >= 1024 * 1024) return `${(mb / (1024 * 1024)).toFixed(1)} TB`
  if (rounded >= 1024) return `${(mb / 1024).toFixed(1)} GB`
  return `${rounded} MB`
}

export function formatMetricValue(v: number, unit?: string): string {
  if (!Number.isFinite(v)) return '—'
  if (unit === 's') return formatSeconds(v)
  if (unit === 'm') return formatMinutes(v)
  if (unit === 'MB') return formatMB(v)
  if (unit === '%') return `${v.toFixed(1)}%`
  return Number.isInteger(v) ? String(v) : v.toFixed(1)
}

export function formatSignedDelta(delta: number, unit?: string): string {
  if (!Number.isFinite(delta) || delta === 0) return '0'
  const sign = delta > 0 ? '+' : '−'
  const abs = Math.abs(delta)
  if (unit === 's') return `${sign}${formatSeconds(abs)}`
  if (unit === 'm') return `${sign}${formatMinutes(abs)}`
  if (unit === 'MB') return `${sign}${formatMB(abs)}`
  if (unit === '%') return `${sign}${abs.toFixed(1)}%`
  const num = Number.isInteger(abs) ? String(abs) : abs.toFixed(1)
  return `${sign}${num}${unit ? ` ${unit}` : ''}`
}

export function slugifyCustomCheckId(title: string, existingIds: Set<string>): string {
  const base =
    'custom_' +
    title
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, '_')
      .replace(/^_+|_+$/g, '')
      .slice(0, 48)
  const clean = base === 'custom_' ? 'custom_check' : base
  if (!existingIds.has(clean)) return clean
  for (let i = 2; i < 1000; i++) {
    const cand = `${clean.slice(0, 58)}_${i}`
    if (!existingIds.has(cand)) return cand
  }
  return `custom_${Date.now().toString(36)}`
}

const REQUEST_KEY_RE = /^(?:(?:[A-Z][A-Z0-9]*:)?R-\d+|REQ-\d+)$/i

export function isRequestKey(key: string): boolean {
  return REQUEST_KEY_RE.test(key.trim())
}

export function effectiveStrandedTotal(s: PeriodicReviewStrandedSnapshot): number {
  const sum =
    s.unpushed_branches +
    s.dirty_idle_worktrees +
    s.branches_without_pr +
    s.killed_ships +
    s.done_with_open_child
  return Math.max(s.total_stranded, sum)
}
