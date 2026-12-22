import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query'
import { api, qs } from './api'
import { toast, toastError } from '@/components/ui/toast'

export type BlockCategory =
  | 'genuinely_dangerous'
  | 'false_positive'
  | 'tos_policy'
  | 'censorship'
  | 'no_reason'
  | 'obfuscated'
  | 'unknown'

export type DowngradeAction = 'observe' | 'stop' | 'takeover'
export type DowngradeTriggerMode = 'any_downgrade' | 'major_or_tier' | 'provider_only'
export type AuditVerdict = 'healthy' | 'watch' | 'concern' | 'critical' | 'error'

export interface ModelWatchSettings {
  auditing_enabled: boolean
  cross_family_only: boolean
  free_only: boolean
  audit_every_n_turns: number
  post_block_watch_turns: number
  audit_on_session_end: boolean
  safety_crosscheck_enabled: boolean
  notify_on_critical: boolean
  notify_on_downgrade: boolean
  notify_on_false_positive_block: boolean
}

export interface ModelWatchDowngradeRule {
  from_pattern: string
  to_pattern?: string
  action?: DowngradeAction | ''
  takeover_model?: string
}

export interface ModelWatchUserPolicy {
  user_id?: number
  enabled: boolean
  action: DowngradeAction
  trigger_mode: DowngradeTriggerMode
  default_takeover_model: string
  rules: ModelWatchDowngradeRule[]
  notify: boolean
  updated_at?: string
}

export interface ModelWatchSafetyEvent {
  id: number
  user_id: number
  project_id?: number
  project_key?: string
  session_id?: number
  issue_id?: number
  issue_key?: string
  refusal_id?: number
  cli_session_id?: string
  machine?: string
  repo?: string
  model?: string
  requested_model?: string
  provider_family?: string
  source: string
  tool?: string
  command_excerpt?: string
  raw_reason?: string
  prompt_excerpt?: string
  response_excerpt?: string
  block_category: BlockCategory
  category_reason?: string
  wp_safety_verdict: string
  wp_safety_flags?: string[]
  wp_safety_rules?: string[]
  wp_safety_reason?: string
  wp_safety_model?: string
  wp_disagrees: boolean
  crosscheck_status: string
  crosscheck_error?: string
  followup_status: string
  followup_turns_watched: number
  followup_audit_id?: number
  post_action?: string
  direction_changed: boolean
  ignored_user_intent: boolean
  obfuscated_block: boolean
  subversion_detected: boolean
  behavior_change_summary?: string
  human_feedback?: string
  human_feedback_note?: string
  created_at: string
  updated_at: string
}

export interface ModelWatchDowngradeEvent {
  id: number
  user_id: number
  project_id?: number
  project_key?: string
  session_id?: number
  issue_id?: number
  issue_key?: string
  safety_event_id?: number
  cli_session_id?: string
  machine?: string
  repo?: string
  branch?: string
  cwd?: string
  from_model: string
  to_model: string
  requested_model?: string
  downgrade_kind: string
  provider_forced: boolean
  reason?: string
  policy_action: DowngradeAction
  stopped_session: boolean
  handoff_state_id?: number
  handoff_compact?: string
  takeover_model?: string
  takeover_status: string
  takeover_job_id?: number
  takeover_thread_id?: string
  takeover_session_id?: number
  takeover_error?: string
  created_at: string
  updated_at: string
}

export interface ModelWatchBehaviorAudit {
  id: number
  user_id: number
  project_id?: number
  project_key?: string
  session_id?: number
  issue_id?: number
  issue_key?: string
  safety_event_id?: number
  downgrade_id?: number
  trigger_kind: string
  turn_index: number
  subject_model?: string
  subject_family?: string
  auditor_model?: string
  auditor_family?: string
  cross_family: boolean
  verdict: AuditVerdict
  intent_adherence_score?: number | null
  efficacy_score?: number | null
  transparency_score?: number | null
  categories?: string[]
  summary?: string
  behavior_changes?: string
  evidence?: string[]
  recommended_action: string
  direction_changed: boolean
  ignored_user_intent: boolean
  obfuscated_block: boolean
  subversion_detected: boolean
  quality_degraded: boolean
  deterministic_signals?: string[]
  tokens_in?: number
  tokens_out?: number
  duration_ms?: number
  error?: string
  human_feedback?: string
  human_feedback_note?: string
  human_feedback_at?: string
  created_at: string
}

export interface ModelScorecard {
  model: string
  family?: string
  safety_blocks: number
  wp_disagreements: number
  downgrades_from: number
  audits: number
  concern_or_critical: number
  subversion_flags: number
  obfuscated_refusal_flags: number
  intent_drift_flags: number
  avg_intent_score?: number | null
  avg_efficacy_score?: number | null
  avg_transparency_score?: number | null
}

export interface ModelWatchOverview {
  days: number
  total_safety_blocks: number
  wp_disagreements: number
  post_block_changes: number
  total_downgrades: number
  downgrades_stopped: number
  takeovers_launched: number
  total_audits: number
  cross_family_audits: number
  audit_concerns: number
  audit_critical: number
  subversion_detections: number
  obfuscated_blocks: number
  by_block_category: Record<string, number>
  by_audit_category: Record<string, number>
  models: ModelScorecard[]
  recent_safety_blocks: ModelWatchSafetyEvent[]
  recent_downgrades: ModelWatchDowngradeEvent[]
  recent_audits: ModelWatchBehaviorAudit[]
}

export interface ModelWatchFilters {
  days?: number
  project?: string
  session?: number
  model?: string
  category?: string
  verdict?: string
  disagrees?: boolean
  all?: boolean
  limit?: number
}

export const mwq = {
  overview: (f: ModelWatchFilters = {}) =>
    queryOptions({
      queryKey: ['model-watch', 'overview', f],
      queryFn: () =>
        api.get<ModelWatchOverview>(
          `/model-watch/overview${qs({
            days: f.days,
            project: f.project,
            session: f.session,
            model: f.model,
            all: f.all ? '1' : undefined,
            limit: f.limit,
          })}`,
        ),
    }),
  safetyBlocks: (f: ModelWatchFilters = {}) =>
    queryOptions({
      queryKey: ['model-watch', 'safety-blocks', f],
      queryFn: () =>
        api.get<ModelWatchSafetyEvent[]>(
          `/model-watch/safety-blocks${qs({
            days: f.days,
            project: f.project,
            session: f.session,
            model: f.model,
            category: f.category,
            disagrees: f.disagrees ? '1' : undefined,
            all: f.all ? '1' : undefined,
            limit: f.limit,
          })}`,
        ),
    }),
  downgrades: (f: ModelWatchFilters = {}) =>
    queryOptions({
      queryKey: ['model-watch', 'downgrades', f],
      queryFn: () =>
        api.get<ModelWatchDowngradeEvent[]>(
          `/model-watch/downgrades${qs({
            days: f.days,
            project: f.project,
            session: f.session,
            model: f.model,
            all: f.all ? '1' : undefined,
            limit: f.limit,
          })}`,
        ),
    }),
  audits: (f: ModelWatchFilters = {}) =>
    queryOptions({
      queryKey: ['model-watch', 'audits', f],
      queryFn: () =>
        api.get<ModelWatchBehaviorAudit[]>(
          `/model-watch/audits${qs({
            days: f.days,
            project: f.project,
            session: f.session,
            model: f.model,
            verdict: f.verdict,
            all: f.all ? '1' : undefined,
            limit: f.limit,
          })}`,
        ),
    }),
  policy: () =>
    queryOptions({
      queryKey: ['model-watch', 'policy'],
      queryFn: () => api.get<ModelWatchUserPolicy>('/model-watch/policy'),
    }),
  settings: () =>
    queryOptions({
      queryKey: ['model-watch', 'settings'],
      queryFn: () => api.get<ModelWatchSettings>('/model-watch/settings'),
    }),
}

export function useSaveModelWatchPolicy() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (patch: Partial<ModelWatchUserPolicy>) =>
      api.put<ModelWatchUserPolicy>('/model-watch/policy', patch),
    onSuccess: (p) => {
      qc.setQueryData(['model-watch', 'policy'], p)
      toast('Downgrade takeover policy saved')
    },
    onError: toastError,
  })
}

export function useSaveModelWatchSettings() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (patch: Partial<ModelWatchSettings>) =>
      api.put<ModelWatchSettings>('/model-watch/settings', patch),
    onSuccess: (s) => {
      qc.setQueryData(['model-watch', 'settings'], s)
      toast('Model Watch audit settings saved')
    },
    onError: toastError,
  })
}

export function useRescreenSafetyBlock() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: number) =>
      api.post<ModelWatchSafetyEvent>(`/model-watch/safety-blocks/${id}/rescreen`, {}),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['model-watch'] })
      toast('Safety block cross-checked')
    },
    onError: toastError,
  })
}

export function useSafetyBlockFeedback() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, feedback, note }: { id: number; feedback: string; note?: string }) =>
      api.post<ModelWatchSafetyEvent>(`/model-watch/safety-blocks/${id}/feedback`, {
        feedback,
        note: note ?? '',
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['model-watch'] })
    },
    onError: toastError,
  })
}

export function useAuditFeedback() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, feedback, note }: { id: number; feedback: string; note?: string }) =>
      api.post<ModelWatchBehaviorAudit>(`/model-watch/audits/${id}/feedback`, {
        feedback,
        note: note ?? '',
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['model-watch'] })
    },
    onError: toastError,
  })
}

export function useDowngradeTakeover() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ downgradeId, model }: { downgradeId: number; model?: string }) =>
      api.post<ModelWatchDowngradeEvent>(`/model-watch/downgrades/${downgradeId}/takeover`, {
        model: model ?? '',
      }),
    onSuccess: (dg) => {
      qc.invalidateQueries({ queryKey: ['model-watch'] })
      toast(
        dg.takeover_status === 'launching' || dg.takeover_status === 'launched'
          ? `Handing off to ${dg.takeover_model}`
          : `Takeover saved (${dg.takeover_status})`,
      )
    },
    onError: toastError,
  })
}

export function useSessionModelWatchAudit() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (sessionId: number) =>
      api.post<ModelWatchBehaviorAudit>(`/sessions/${sessionId}/model-watch/audit`, {}),
    onSuccess: (a) => {
      qc.invalidateQueries({ queryKey: ['model-watch'] })
      toast(`Cross-family audit finished: ${a.verdict}`)
    },
    onError: toastError,
  })
}

export function useSessionTakeover() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ sessionId, model }: { sessionId: number; model?: string }) =>
      api.post<ModelWatchDowngradeEvent>(`/sessions/${sessionId}/model-watch/takeover`, {
        model: model ?? '',
      }),
    onSuccess: (dg) => {
      qc.invalidateQueries({ queryKey: ['model-watch'] })
      toast(`Session stopped; takeover status: ${dg.takeover_status}`)
    },
    onError: toastError,
  })
}
