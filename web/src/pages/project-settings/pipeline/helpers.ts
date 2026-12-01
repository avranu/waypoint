import {
  normalizeRepoSlug,
  verdictTone,
  type DeterministicGateMode,
  type PipelineCheckConfig,
  type PipelineConfig,
  type PipelineConfigOverride,
  type PipelineDeterministicConfig,
  type PipelineLayerSource,
  type PipelinePreTaskBlock,
  type ResolvedPipeline,
} from '@/lib/pipeline'

export { normalizeRepoSlug, verdictTone }

export const COUNCIL_FAMILIES = [
  'grok',
  'gemini',
  'claude',
  'mistral',
  'deepseek',
  'gpt',
  'muse',
] as const
export const TRIGGER_STAKES = ['high', 'elevated', 'normal', 'all'] as const

const DEFAULT_COUNCIL_FAMILIES = ['grok', 'gemini', 'claude', 'mistral', 'deepseek']
const DEFAULT_TRIGGER_STAKES = ['high', 'elevated']
const MODE_STRENGTH: Record<DeterministicGateMode, number> = { off: 0, warn: 1, block: 2 }

export function sourceLabel(src: PipelineLayerSource | 'draft' | string): string {
  switch (src) {
    case 'draft':
      return 'Unsaved draft'
    case 'repo':
      return 'Repo override'
    case 'project':
      return 'Project override'
    case 'user':
      return 'User default'
    default:
      return 'System default'
  }
}

export function tierLabel(tier: string): string {
  switch (tier) {
    case 'two_stage':
      return 'Two-stage'
    case 'propose_judge':
      return 'Propose→Judge'
    case 'judgment':
      return 'Judgment'
    default:
      return ''
  }
}

export function detModeLabel(mode: DeterministicGateMode | undefined): string {
  switch (mode) {
    case 'block':
      return 'Block'
    case 'warn':
      return 'Warn'
    case 'off':
      return 'Off'
    default:
      return 'Warn'
  }
}

export function triState(v: boolean | undefined): '' | 'on' | 'off' {
  return v === undefined ? '' : v ? 'on' : 'off'
}

export function activeOverrideForScope(
  res: ResolvedPipeline,
  repo: string,
): PipelineConfigOverride {
  const src = repo ? res.repo_override : res.project_override
  return structuredClone(src ?? {})
}

/**
 * Mirrors backend `tightenOnly` + `Merge` + `mergePreTask`
 * (`internal/core/pipeline/defaults.go:550-813` and `pretask.go:239-327`) so
 * unsaved Flow Builder previews and "Inherit (...)" option labels always match
 * what the server will actually resolve on save.
 */
function mergePipelineLayers(
  data: ResolvedPipeline,
  projectOv: PipelineConfigOverride,
  repoOv: PipelineConfigOverride,
): PipelineConfig {
  const checks: Record<string, PipelineCheckConfig> = {}
  for (const meta of data.catalog) {
    checks[meta.id] = {
      enabled: true,
      model: meta.default_model,
      judge_model: meta.default_judge_model,
    }
  }
  const deterministic: Record<string, PipelineDeterministicConfig> = {}
  for (const dm of data.deterministic_catalog ?? []) {
    deterministic[dm.id] = { mode: dm.default_mode }
  }
  const eff: PipelineConfig = {
    expanded_checks: false,
    checks,
    deterministic,
    loop: {
      max_rounds: 10,
      yield_floor: 0.25,
      need_base: 1,
      need_growth: 2,
      disable_probes: false,
    },
    aggregator: { max_findings: 25 },
    multi_model: {
      enabled: false,
      families: [...DEFAULT_COUNCIL_FAMILIES],
      trigger_stakes: [...DEFAULT_TRIGGER_STAKES],
      first_round_only: true,
      max_concurrent_gateway: 4,
      report_openllms: true,
    },
    pre_task: (data.pre_task_catalog ?? []).map((m) => ({
      id: m.id,
      kind: m.kind,
      label: m.label,
      phase: m.default_phase,
      enabled: m.default_enabled,
      blocking: false,
      stale_hours: m.default_stale_hours,
      timeout_sec: m.default_timeout_sec,
      source: 'system',
    })),
  }

  const apply = (source: PipelineLayerSource, ov: PipelineConfigOverride) => {
    if (ov.expanded_checks !== undefined) {
      eff.expanded_checks = ov.expanded_checks
    }
    if (ov.checks) {
      for (const [id, c] of Object.entries(ov.checks)) {
        const cur = eff.checks[id]
        if (!cur) continue
        if (c.enabled !== undefined) cur.enabled = c.enabled
        if (c.model && c.model.trim()) cur.model = c.model.trim()
        if (c.judge_model && c.judge_model.trim()) cur.judge_model = c.judge_model.trim()
      }
    }
    if (ov.deterministic) {
      for (const [id, d] of Object.entries(ov.deterministic)) {
        const cur = eff.deterministic[id]
        if (!cur) continue
        if (d.mode === 'off' || d.mode === 'warn' || d.mode === 'block') {
          cur.mode = d.mode
        }
        if (d.ui_globs !== undefined) {
          cur.ui_globs = [...d.ui_globs]
        }
      }
    }
    if (ov.loop) {
      if (ov.loop.max_rounds !== undefined) eff.loop.max_rounds = ov.loop.max_rounds
      if (ov.loop.yield_floor !== undefined) eff.loop.yield_floor = ov.loop.yield_floor
      if (ov.loop.need_base !== undefined) eff.loop.need_base = ov.loop.need_base
      if (ov.loop.need_growth !== undefined) eff.loop.need_growth = ov.loop.need_growth
      if (ov.loop.disable_probes !== undefined) eff.loop.disable_probes = ov.loop.disable_probes
    }
    if (ov.aggregator?.max_findings !== undefined) {
      eff.aggregator.max_findings = ov.aggregator.max_findings
    }
    if (ov.multi_model) {
      const mm = ov.multi_model
      if (mm.enabled !== undefined) eff.multi_model.enabled = mm.enabled
      if (mm.families !== undefined) eff.multi_model.families = [...mm.families]
      if (mm.family_targets) {
        const nextTargets = { ...(eff.multi_model.family_targets ?? {}) }
        for (const [rawFam, rawTarget] of Object.entries(mm.family_targets)) {
          if (rawTarget === undefined) continue
          const f = rawFam.trim().toLowerCase()
          const t = rawTarget.trim()
          if (t === '') {
            delete nextTargets[f]
          } else {
            nextTargets[f] = t
          }
        }
        eff.multi_model.family_targets =
          Object.keys(nextTargets).length > 0 ? nextTargets : undefined
      }
      if (mm.trigger_stakes !== undefined) eff.multi_model.trigger_stakes = [...mm.trigger_stakes]
      if (mm.first_round_only !== undefined) eff.multi_model.first_round_only = mm.first_round_only
      if (mm.max_concurrent_gateway !== undefined) {
        eff.multi_model.max_concurrent_gateway = mm.max_concurrent_gateway
      }
      if (mm.report_openllms !== undefined) eff.multi_model.report_openllms = mm.report_openllms
    }
    if (ov.pre_task) {
      for (const blk of eff.pre_task) {
        const p = ov.pre_task[blk.id]
        if (!p) continue
        let changed = false
        if (p.enabled !== undefined) {
          blk.enabled = p.enabled
          changed = true
        }
        if (p.blocking !== undefined) {
          blk.blocking = p.blocking
          changed = true
        }
        if (p.stale_hours !== undefined && blk.id === 'prep_refresh') {
          blk.stale_hours = p.stale_hours
          changed = true
        }
        if (p.timeout_sec !== undefined) {
          blk.timeout_sec = p.timeout_sec
          changed = true
        }
        if (changed) blk.source = source
      }
    }
  }

  // User layer: strictly mirrors backend tightenOnly(uOv, SystemDefaults()).
  const ud = data.user_defaults
  if (ud && ud.user_id > 0) {
    const raw = ud.overrides ?? {}
    const tightDet: PipelineConfigOverride['deterministic'] = {}
    if (raw.deterministic) {
      for (const [id, d] of Object.entries(raw.deterministic)) {
        if (!d.mode || !eff.deterministic[id]) continue
        if (MODE_STRENGTH[d.mode] >= MODE_STRENGTH[eff.deterministic[id].mode]) {
          tightDet[id] = { mode: d.mode }
        }
      }
    }
    const tightPre: PipelineConfigOverride['pre_task'] = {}
    if (raw.pre_task) {
      for (const [id, p] of Object.entries(raw.pre_task)) {
        const meta = (data.pre_task_catalog ?? []).find((m) => m.id === id)
        if (!meta) continue
        const entry: { enabled?: boolean; blocking?: boolean; stale_hours?: number } = {}
        if (p.enabled === true) entry.enabled = true
        if (p.blocking === true) entry.blocking = true
        if (
          p.stale_hours !== undefined &&
          meta.default_stale_hours &&
          p.stale_hours > 0 &&
          p.stale_hours <= meta.default_stale_hours
        ) {
          entry.stale_hours = p.stale_hours
        }
        if (
          entry.enabled !== undefined ||
          entry.blocking !== undefined ||
          entry.stale_hours !== undefined
        ) {
          tightPre[id] = entry
        }
      }
    }
    const userTight: PipelineConfigOverride = {
      expanded_checks: ud.expanded_checks ? true : undefined,
      checks: raw.checks,
      deterministic: Object.keys(tightDet).length > 0 ? tightDet : undefined,
      aggregator: raw.aggregator,
      multi_model: raw.multi_model?.enabled === true ? { enabled: true } : undefined,
      pre_task: Object.keys(tightPre).length > 0 ? tightPre : undefined,
    }
    apply('user', userTight)
  }

  apply('project', projectOv)
  apply('repo', repoOv)

  // Merge custom pre-task commands (project scope then repo override).
  const byId = new Map<string, PipelinePreTaskBlock>()
  const order: string[] = []
  const addCustom = (
    source: 'project' | 'repo',
    list: PipelineConfigOverride['custom_pre_task'],
  ) => {
    for (const c of list ?? []) {
      const id = c.id
      if (!byId.has(id)) order.push(id)
      byId.set(id, {
        id: c.id,
        kind: 'custom_command',
        label: c.label || c.id,
        phase: c.phase || 'post_worktree',
        enabled: c.enabled,
        blocking: c.blocking,
        timeout_sec: c.timeout_sec || 120,
        command: c.command,
        source,
      })
    }
  }
  addCustom('project', projectOv.custom_pre_task)
  addCustom('repo', repoOv.custom_pre_task)
  eff.pre_task = [...eff.pre_task, ...order.map((id) => byId.get(id)!).filter(Boolean)]

  return eff
}

export function previewEffectiveConfig(
  data: ResolvedPipeline,
  draftOverrides: PipelineConfigOverride,
  repo: string,
  isDirty: boolean,
): PipelineConfig {
  if (!isDirty) return data.effective
  const projectOv = repo ? data.project_override : draftOverrides
  const repoOv = repo ? draftOverrides : {}
  return mergePipelineLayers(data, projectOv, repoOv)
}

/**
 * Returns the effective config inherited from the layers ABOVE the active
 * scope (System -> User when editing project scope; System -> User -> Project
 * when editing repo scope). Use this for all "Inherit (...)" labels and
 * placeholders so they never show the current scope's own override.
 */
export function resolveInheritedConfig(data: ResolvedPipeline, repo: string): PipelineConfig {
  const projectOv = repo ? data.project_override : {}
  return mergePipelineLayers(data, projectOv, {})
}

/**
 * Returns the effective config inherited from SHARED layers only (System when
 * editing project scope; System -> Project when editing repo scope), excluding
 * the viewing user's personal `user_defaults`.
 *
 * Flow Builder toggles should only collapse a toggled value back to `undefined`
 * (inherit) when it matches both `resolveInheritedConfig` and this shared
 * baseline; collapsing solely because the viewing owner has a personal
 * `user_defaults` opt-in would clear the project/repo override for other users
 * who do not have that personal opt-in.
 */
export function resolveSharedInheritedConfig(data: ResolvedPipeline, repo: string): PipelineConfig {
  const projectOv = repo ? data.project_override : {}
  return mergePipelineLayers(
    { ...data, user_defaults: { user_id: 0, expanded_checks: false, overrides: {}, version: 0 } },
    projectOv,
    {},
  )
}

export function collapseIfShared<T>(next: T, inheritedVal: T, sharedVal: T): T | undefined {
  return next === inheritedVal && next === sharedVal ? undefined : next
}

export function checkRunsUnder(
  cfg: PipelineConfig,
  checkId: string,
  expanded?: boolean,
): { runs: boolean; gatedOff: boolean } {
  const chk = cfg.checks[checkId]
  if (!chk || !chk.enabled) return { runs: false, gatedOff: false }
  if (expanded && !cfg.expanded_checks) return { runs: false, gatedOff: true }
  return { runs: true, gatedOff: false }
}
