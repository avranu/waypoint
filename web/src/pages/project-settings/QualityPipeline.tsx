import { useEffect, useRef, useState } from 'react'
import { useBlocker } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import {
  Activity,
  AlertTriangle,
  BarChart3,
  Layers,
  Plus,
  RotateCcw,
  Save,
  ShieldAlert,
  Trash2,
} from 'lucide-react'
import { q, useResetPipeline, useSavePipeline } from '@/lib/queries'
import type {
  DeterministicGateMode,
  PipelineCheckOverride,
  PipelineConfigOverride,
  PipelineCustomPreTaskCommand,
  PipelineDeterministicOverride,
  PipelineLayerSource,
  PipelineLoopPolicyOverride,
  PipelineMultiModelOverride,
  PipelinePreTaskBlockOverride,
  ResolvedPipeline,
} from '@/lib/pipeline'
import type { Project } from '@/lib/types'
import { Button } from '@/components/ui/button'
import { Confirm } from '@/components/ui/dialog'
import { Input, Select } from '@/components/ui/input'
import { Badge, Empty, LoadError, Skeleton } from '@/components/ui/misc'
import { toast, toastError } from '@/components/ui/toast'
import { ReadOnlyNote, TabIntro } from './shared'

type SubTab = 'config' | 'efficacy' | 'runs'

type OverrideEdit = (ov: PipelineConfigOverride) => PipelineConfigOverride

interface ScopedDraft {
  scopeRepo: string
  version: number
  overrides: PipelineConfigOverride
  uiGlobsText: string
  dirty: boolean
}

function sourceLabel(src: PipelineLayerSource): string {
  switch (src) {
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

function tierLabel(tier: string): string {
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

function detModeLabel(mode: DeterministicGateMode | undefined): string {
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

function triState(v: boolean | undefined): '' | 'on' | 'off' {
  return v === undefined ? '' : v ? 'on' : 'off'
}

function activeOverrideForScope(res: ResolvedPipeline, repo: string): PipelineConfigOverride {
  const src = repo ? res.repo_override : res.project_override
  return structuredClone(src ?? {})
}

export function QualityPipelineTab({ project }: { project: Project }) {
  const admin = !!useQuery(q.me()).data?.is_admin
  const owner = project.role === 'owner' || admin

  const [repo, setRepo] = useState('')
  const [pendingRepo, setPendingRepo] = useState<string | null>(null)
  const [confirmReset, setConfirmReset] = useState(false)
  const [subTab, setSubTab] = useState<SubTab>('config')
  const [runsPhase, setRunsPhase] = useState<'checks' | 'pre_task'>('checks')
  const [draft, setDraft] = useState<ScopedDraft | null>(null)
  // Edits made to the scope a save or reset is writing while it is in flight,
  // as field-level operations, so they can be replayed on top of whatever that
  // write stored (null when no write is in flight). Edits to any other scope
  // are not recorded: they belong to that scope's draft, never this write's.
  const editsInFlight = useRef<{ scope: string; edits: OverrideEdit[] } | null>(null)

  const reposQ = useQuery(q.repos(project.key))
  const pipeQ = useQuery(q.pipeline(project.key, repo))
  const effQ = useQuery(q.pipelineEfficacy(project.key, repo, 30))
  const runsQ = useQuery(q.pipelineRuns(project.key, { phase: runsPhase, limit: 40 }))

  const save = useSavePipeline(project.key, repo)
  const reset = useResetPipeline(project.key, repo)

  // Synchronize draft strictly to the loaded scope so a newly selected repo can
  // NEVER inherit the previous repo's unsaved draft (audit C7), while never
  // silently discarding dirty edits on a background refetch (audit 2383.19).
  useEffect(() => {
    const data = pipeQ.data
    if (!data || data.repo !== repo.toLowerCase()) return
    setDraft((prev) => {
      if (prev && prev.scopeRepo === repo && prev.dirty) {
        return prev
      }
      const loaded = activeOverrideForScope(data, repo)
      return {
        scopeRepo: repo,
        version: data.version,
        overrides: loaded,
        uiGlobsText: (loaded.deterministic?.ui_screenshots?.ui_globs ?? []).join(', '),
        dirty: false,
      }
    })
  }, [pipeQ.data, repo])

  const isDirty = !!draft?.dirty && draft.scopeRepo === repo
  const versionStale =
    isDirty &&
    !!pipeQ.data &&
    pipeQ.data.repo === repo.toLowerCase() &&
    draft!.version !== pipeQ.data.version

  const reloadLatest = () => {
    const d = pipeQ.data
    if (!d || d.repo !== repo.toLowerCase()) return
    const loaded = activeOverrideForScope(d, repo)
    setDraft({
      scopeRepo: repo,
      version: d.version,
      overrides: loaded,
      uiGlobsText: (loaded.deterministic?.ui_screenshots?.ui_globs ?? []).join(', '),
      dirty: false,
    })
  }

  // Guard against losing unsaved changes on tab/route navigation or browser close.
  const navBlocker = useBlocker({
    disabled: !isDirty,
    shouldBlockFn: () => isDirty,
    enableBeforeUnload: () => isDirty,
    withResolver: true,
  })

  const requestRepoSwitch = (nextRepo: string) => {
    if (nextRepo === repo) return
    if (isDirty) {
      setPendingRepo(nextRepo)
      return
    }
    setDraft(null)
    setRepo(nextRepo)
  }

  const confirmRepoSwitch = () => {
    if (pendingRepo === null) return
    const target = pendingRepo
    setPendingRepo(null)
    // The edits being discarded may include ones made while a write to this
    // scope is in flight; they must not come back when it settles.
    if (editsInFlight.current) editsInFlight.current.edits = []
    setDraft(null)
    setRepo(target)
  }

  const updateOverrides = (mut: OverrideEdit) => {
    if (!draft || draft.scopeRepo !== repo) return
    if (editsInFlight.current?.scope === repo) editsInFlight.current.edits.push(mut)
    setDraft({
      ...draft,
      overrides: mut(structuredClone(draft.overrides)),
      dirty: true,
    })
  }

  const setExpandedOverride = (val: boolean | undefined) => {
    updateOverrides((ov) => {
      if (val === undefined) {
        delete ov.expanded_checks
      } else {
        ov.expanded_checks = val
      }
      return ov
    })
  }

  const setCheckOverride = (checkId: string, patch: Partial<PipelineCheckOverride>) => {
    updateOverrides((ov) => {
      const checks = { ...(ov.checks ?? {}) }
      const next: PipelineCheckOverride = { ...(checks[checkId] ?? {}), ...patch }
      if (next.enabled === undefined) delete next.enabled
      if (next.model === undefined || next.model.trim() === '') {
        delete next.model
      } else {
        next.model = next.model.trim()
      }
      if (next.judge_model === undefined || next.judge_model.trim() === '') {
        delete next.judge_model
      } else {
        next.judge_model = next.judge_model.trim()
      }
      if (
        next.enabled === undefined &&
        next.model === undefined &&
        next.judge_model === undefined
      ) {
        delete checks[checkId]
      } else {
        checks[checkId] = next
      }
      if (Object.keys(checks).length === 0) {
        delete ov.checks
      } else {
        ov.checks = checks
      }
      return ov
    })
  }

  const setDeterministicOverride = (
    detId: string,
    patch: Partial<PipelineDeterministicOverride>,
  ) => {
    updateOverrides((ov) => {
      const det = { ...(ov.deterministic ?? {}) }
      const next: PipelineDeterministicOverride = { ...(det[detId] ?? {}), ...patch }
      if (next.mode === undefined || (next.mode as string) === '') delete next.mode
      if (next.ui_globs === undefined) delete next.ui_globs
      if (next.mode === undefined && next.ui_globs === undefined) {
        delete det[detId]
      } else {
        det[detId] = next
      }
      if (Object.keys(det).length === 0) {
        delete ov.deterministic
      } else {
        ov.deterministic = det
      }
      return ov
    })
  }

  const setLoopOverride = (patch: Partial<PipelineLoopPolicyOverride>) => {
    updateOverrides((ov) => {
      const next: PipelineLoopPolicyOverride = { ...(ov.loop ?? {}), ...patch }
      if (next.max_rounds === undefined) delete next.max_rounds
      if (next.yield_floor === undefined) delete next.yield_floor
      if (next.need_base === undefined) delete next.need_base
      if (next.need_growth === undefined) delete next.need_growth
      if (next.disable_probes === undefined) delete next.disable_probes
      if (Object.keys(next).length === 0) {
        delete ov.loop
      } else {
        ov.loop = next
      }
      return ov
    })
  }

  const setMaxFindingsOverride = (val: number | undefined) => {
    updateOverrides((ov) => {
      if (val === undefined) {
        delete ov.aggregator
      } else {
        ov.aggregator = { max_findings: val }
      }
      return ov
    })
  }

  const setMultiModelOverride = (patch: Partial<PipelineMultiModelOverride>) => {
    updateOverrides((ov) => {
      const next: PipelineMultiModelOverride = { ...(ov.multi_model ?? {}), ...patch }
      if (next.enabled === undefined) delete next.enabled
      if (next.families === undefined) delete next.families
      if (next.trigger_stakes === undefined) delete next.trigger_stakes
      if (next.first_round_only === undefined) delete next.first_round_only
      if (next.max_concurrent_gateway === undefined) delete next.max_concurrent_gateway
      if (next.report_openllms === undefined) delete next.report_openllms
      if (next.family_targets !== undefined && Object.keys(next.family_targets).length === 0) {
        delete next.family_targets
      }
      if (Object.keys(next).length === 0) {
        delete ov.multi_model
      } else {
        ov.multi_model = next
      }
      return ov
    })
  }

  const setPreTaskOverride = (blockId: string, patch: Partial<PipelinePreTaskBlockOverride>) => {
    updateOverrides((ov) => {
      const pre = { ...(ov.pre_task ?? {}) }
      const next: PipelinePreTaskBlockOverride = { ...(pre[blockId] ?? {}), ...patch }
      if (next.enabled === undefined) delete next.enabled
      if (next.blocking === undefined) delete next.blocking
      if (next.stale_hours === undefined || Number.isNaN(next.stale_hours) || next.stale_hours <= 0)
        delete next.stale_hours
      if (next.timeout_sec === undefined || Number.isNaN(next.timeout_sec) || next.timeout_sec <= 0)
        delete next.timeout_sec
      if (
        next.enabled === undefined &&
        next.blocking === undefined &&
        next.stale_hours === undefined &&
        next.timeout_sec === undefined
      ) {
        delete pre[blockId]
      } else {
        pre[blockId] = next
      }
      if (Object.keys(pre).length === 0) {
        delete ov.pre_task
      } else {
        ov.pre_task = pre
      }
      return ov
    })
  }

  const addCustomPreTask = () => {
    updateOverrides((ov) => {
      const list = [...(ov.custom_pre_task ?? [])]
      const taken = new Set<string>([
        ...list.map((c) => c.id),
        ...(data?.project_override?.custom_pre_task ?? []).map((c) => c.id),
        ...(data?.effective?.pre_task ?? []).map((b) => b.id),
      ])
      let n = 1
      while (taken.has(`custom_step_${n}`)) n++
      list.push({
        id: `custom_step_${n}`,
        label: `Custom step ${n}`,
        phase: 'post_worktree',
        command: '',
        enabled: true,
        blocking: false,
        timeout_sec: 120,
      })
      ov.custom_pre_task = list
      return ov
    })
  }

  const updateCustomPreTask = (targetId: string, patch: Partial<PipelineCustomPreTaskCommand>) => {
    updateOverrides((ov) => {
      const list = [...(ov.custom_pre_task ?? [])]
      const index = list.findIndex((c) => c.id === targetId)
      if (index < 0) return ov
      list[index] = { ...list[index], ...patch }
      ov.custom_pre_task = list
      return ov
    })
  }

  const removeCustomPreTask = (targetId: string) => {
    updateOverrides((ov) => {
      const list = [...(ov.custom_pre_task ?? [])]
      const index = list.findIndex((c) => c.id === targetId)
      if (index < 0) return ov
      list.splice(index, 1)
      if (list.length === 0) {
        delete ov.custom_pre_task
      } else {
        ov.custom_pre_task = list
      }
      return ov
    })
  }

  // Save is strictly gated on matching scopeRepo and non-fetching state (C7).
  const canSave =
    owner &&
    isDirty &&
    !pipeQ.isFetching &&
    !save.isPending &&
    !reset.isPending &&
    draft !== null &&
    draft.scopeRepo === repo

  // After a save or reset of `scope` succeeds, the draft becomes what the
  // server stored, with any edits made while the write was in flight replayed
  // on top (still unsaved). Replaying the edits, not keeping the old draft,
  // matters for reset: fields it cleared must stay cleared.
  const settleWrite = (scope: string, res: ResolvedPipeline) => {
    const edits = editsInFlight.current?.scope === scope ? editsInFlight.current.edits : []
    editsInFlight.current = null
    setDraft((prev) => {
      if (!prev || prev.scopeRepo !== scope) return prev
      const stored = activeOverrideForScope(res, scope)
      const nextOverrides = edits.reduce((ov, edit) => edit(ov), stored)
      return {
        scopeRepo: scope,
        version: res.version,
        overrides: nextOverrides,
        uiGlobsText: (nextOverrides.deterministic?.ui_screenshots?.ui_globs ?? []).join(', '),
        dirty: edits.length > 0,
      }
    })
  }

  // The draft already holds every edit on top of what the server still has.
  const abandonWrite = (err: unknown) => {
    editsInFlight.current = null
    toastError(err)
  }

  const handleSave = () => {
    if (!canSave || !draft) return
    const saveScope = repo
    editsInFlight.current = { scope: saveScope, edits: [] }
    save.mutate(
      {
        expected_version: draft.version,
        overrides: draft.overrides,
      },
      {
        onSuccess: (res) => {
          settleWrite(saveScope, res)
          toast(`Saved quality pipeline override (${saveScope || 'project scope'})`)
        },
        onError: abandonWrite,
      },
    )
  }

  const handleReset = () => {
    setConfirmReset(false)
    const resetScope = repo
    // The version the page shows: an override saved since is a conflict, not
    // erased unseen.
    const version = draft?.scopeRepo === repo ? draft.version : data?.version
    if (version === undefined) return
    editsInFlight.current = { scope: resetScope, edits: [] }
    reset.mutate(version, {
      onSuccess: (res) => {
        settleWrite(resetScope, res)
        toast(`Cleared ${resetScope ? `${resetScope} override` : 'project override'}`)
      },
      onError: abandonWrite,
    })
  }

  const attachedRepos = reposQ.data ?? []
  const data = pipeQ.data && pipeQ.data.repo === repo.toLowerCase() ? pipeQ.data : null
  const scopeHasRow = !!data && data.version > 0

  // Inherited expanded_checks value shown inside the "Inherit (...)" option label.
  const inheritedExpanded = data
    ? repo
      ? (data.project_override.expanded_checks ?? data.user_defaults.expanded_checks)
      : data.user_defaults.expanded_checks
    : false

  return (
    <div className="space-y-4">
      <TabIntro
        title="Quality Pipeline"
        actions={
          owner && (
            <div className="flex flex-wrap items-center gap-2">
              {scopeHasRow && (
                <Button
                  size="sm"
                  variant="ghost"
                  icon={<RotateCcw className="size-3.5" />}
                  disabled={reset.isPending || save.isPending || pipeQ.isFetching}
                  onClick={() => setConfirmReset(true)}
                >
                  Reset {repo ? 'repo override' : 'project override'}
                </Button>
              )}
              <Button
                size="sm"
                variant="primary"
                icon={<Save className="size-3.5" />}
                disabled={!canSave}
                onClick={handleSave}
              >
                {save.isPending ? 'Saving…' : isDirty ? 'Save override' : 'Saved'}
              </Button>
            </div>
          )
        }
      >
        Sparse 3-tier quality pipeline overrides: System defaults → User opt-in defaults → Project
        override → Per-repo override. Only settings explicitly overridden here are stored.
      </TabIntro>

      {!owner && (
        <ReadOnlyNote>
          Only project owners can edit quality pipeline overrides directly (agents cannot weaken
          pipeline settings).
        </ReadOnlyNote>
      )}

      {/* Scope & Sub-Navigation Bar */}
      <div className="flex flex-col gap-3 rounded-xl border border-line bg-panel p-3 sm:flex-row sm:items-center sm:justify-between">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <div className="w-56 max-w-full">
            <Select
              aria-label="Pipeline repository scope"
              value={repo}
              onChange={(e) => requestRepoSwitch(e.target.value)}
            >
              <option value="">Project scope (all repos)</option>
              {attachedRepos.map((r) => {
                const norm = r.repo.toLowerCase()
                const customized = data?.repo_overrides?.includes(norm)
                return (
                  <option key={r.id} value={norm}>
                    {r.repo}
                    {customized ? ' (customized)' : ''}
                  </option>
                )
              })}
            </Select>
          </div>
          {data && (
            <Badge className="shrink-0 whitespace-nowrap">
              Active source: {sourceLabel(data.source)}
              {data.version > 0 ? ` · v${data.version}` : ''}
            </Badge>
          )}
        </div>

        <div className="flex shrink-0 flex-wrap gap-1">
          {(
            [
              { id: 'config', label: 'Overrides', icon: Layers },
              { id: 'efficacy', label: 'Efficacy', icon: BarChart3 },
              { id: 'runs', label: 'Check Runs', icon: Activity },
            ] as const
          ).map((t) => (
            <button
              key={t.id}
              type="button"
              onClick={() => setSubTab(t.id)}
              className={`inline-flex items-center gap-1.5 whitespace-nowrap rounded-lg px-2.5 py-1.5 text-xs font-medium transition-colors ${
                subTab === t.id
                  ? 'bg-accent-soft text-accent'
                  : 'text-muted hover:bg-hover hover:text-fg'
              }`}
            >
              <t.icon className="size-3.5" />
              {t.label}
            </button>
          ))}
        </div>
      </div>

      {pipeQ.isError && <LoadError what="Quality Pipeline" error={pipeQ.error} />}

      {versionStale && data && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-amber-500/40 bg-amber-500/10 px-4 py-2.5 text-xs text-fg"
        >
          <span>
            This scope was updated elsewhere (now v{data.version}; your unsaved edits are based on v
            {draft?.version}). Saving will conflict unless you reload the latest version.
          </span>
          <Button size="sm" variant="ghost" onClick={reloadLatest}>
            Reload latest
          </Button>
        </div>
      )}

      {subTab === 'config' && (
        <>
          {pipeQ.isPending || !data || !draft || draft.scopeRepo !== repo ? (
            <Skeleton className="h-64" />
          ) : (
            <div className="space-y-4">
              {/* Expanded Quality Checks Opt-In / Opt-Out */}
              <section className="rounded-xl border border-line bg-panel p-4">
                <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                  <div className="space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="text-sm font-semibold text-fg">Expanded quality checks</h3>
                      <Badge>
                        {data.effective.expanded_checks ? 'Effective: On' : 'Effective: Off'}
                      </Badge>
                      <Badge>{sourceLabel(data.provenance.expanded_checks)}</Badge>
                    </div>
                    <p className="text-xs text-muted">
                      Inherits your account-wide opt-in setting from User Settings → Quality
                      Pipeline. Set to &ldquo;Opt out (Off)&rdquo; here to disable expanded checks
                      for this {repo ? 'repository' : 'project'} alone.
                    </p>
                  </div>
                  <div className="w-52 shrink-0">
                    <Select
                      aria-label="Expanded quality checks override"
                      disabled={!owner}
                      value={triState(draft.overrides.expanded_checks)}
                      onChange={(e) =>
                        setExpandedOverride(
                          e.target.value === '' ? undefined : e.target.value === 'on',
                        )
                      }
                    >
                      <option value="">Inherit ({inheritedExpanded ? 'On' : 'Off'})</option>
                      <option value="on">Opt in (On)</option>
                      <option value="off">Opt out (Off)</option>
                    </Select>
                  </div>
                </div>
              </section>

              {/* Deterministic Pre-Ship Gates (WP-2069) */}
              {data.deterministic_catalog && data.deterministic_catalog.length > 0 && (
                <section className="rounded-xl border border-line bg-panel p-4">
                  <div className="mb-3 space-y-1">
                    <h3 className="text-sm font-semibold text-fg">Deterministic pre-ship gates</h3>
                    <p className="text-xs text-muted">
                      Zero-token checks enforced on every ship path before opening or updating pull
                      requests (and pre-push in <code className="font-mono">wp ship</code>).
                    </p>
                  </div>
                  <div className="divide-y divide-line">
                    {data.deterministic_catalog.map((dm) => {
                      const eff = data.effective.deterministic?.[dm.id]
                      const prov = data.provenance.deterministic?.[dm.id] ?? 'system'
                      const ov = draft.overrides.deterministic?.[dm.id]
                      return (
                        <div
                          key={dm.id}
                          className="flex flex-col gap-2.5 py-3 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between"
                        >
                          <div className="min-w-0 space-y-1">
                            <div className="flex flex-wrap items-center gap-1.5 text-xs font-medium text-fg">
                              <span>{dm.label}</span>
                              <Badge>{detModeLabel(eff?.mode ?? dm.default_mode)}</Badge>
                              <span className="text-[11px] font-normal text-muted">
                                {sourceLabel(prov)}
                              </span>
                            </div>
                            <p className="text-[11px] text-muted">{dm.description}</p>
                            {dm.id === 'ui_screenshots' && (
                              <div className="pt-1">
                                <Input
                                  aria-label="UI screenshot custom path globs"
                                  disabled={!owner}
                                  value={draft.uiGlobsText}
                                  placeholder={
                                    eff?.ui_globs && eff.ui_globs.length > 0
                                      ? `Inherit (${eff.ui_globs.join(', ')})`
                                      : 'UI globs, e.g. web/src/**/*.tsx'
                                  }
                                  onChange={(e) => {
                                    const raw = e.target.value
                                    const parts = raw
                                      .split(',')
                                      .map((s) => s.trim())
                                      .filter(Boolean)
                                    const patch: OverrideEdit = (ov) => {
                                      const det = { ...(ov.deterministic ?? {}) }
                                      const next: PipelineDeterministicOverride = {
                                        ...(det[dm.id] ?? {}),
                                        ui_globs: parts.length > 0 ? parts : undefined,
                                      }
                                      if (next.ui_globs === undefined) delete next.ui_globs
                                      if (next.mode === undefined && next.ui_globs === undefined) {
                                        delete det[dm.id]
                                      } else {
                                        det[dm.id] = next
                                      }
                                      if (Object.keys(det).length === 0) {
                                        delete ov.deterministic
                                      } else {
                                        ov.deterministic = det
                                      }
                                      return ov
                                    }
                                    if (editsInFlight.current?.scope === repo) {
                                      editsInFlight.current.edits.push(patch)
                                    }
                                    setDraft((prev) =>
                                      prev && prev.scopeRepo === repo
                                        ? {
                                            ...prev,
                                            uiGlobsText: raw,
                                            overrides: patch(structuredClone(prev.overrides)),
                                            dirty: true,
                                          }
                                        : prev,
                                    )
                                  }}
                                />
                              </div>
                            )}
                          </div>
                          <div className="w-40 shrink-0">
                            <Select
                              aria-label={`${dm.label} mode override`}
                              disabled={!owner}
                              value={ov?.mode ?? ''}
                              onChange={(e) =>
                                setDeterministicOverride(dm.id, {
                                  mode:
                                    e.target.value === ''
                                      ? undefined
                                      : (e.target.value as DeterministicGateMode),
                                })
                              }
                            >
                              <option value="">Inherit ({detModeLabel(eff?.mode)})</option>
                              <option value="off">Off</option>
                              <option value="warn">Warn</option>
                              <option value="block">Block</option>
                            </Select>
                          </div>
                        </div>
                      )
                    })}
                  </div>
                </section>
              )}

              {/* Review Loop Policy & Panel Aggregator (WP-2068 / WP-2066) */}
              <section className="rounded-xl border border-line bg-panel p-4">
                <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
                  <div className="space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="text-sm font-semibold text-fg">
                        Review loop policy &amp; panel aggregator
                      </h3>
                      <Badge>Loop: {sourceLabel(data.provenance.loop ?? 'system')}</Badge>
                      <Badge>
                        Aggregator: {sourceLabel(data.provenance.aggregator ?? 'system')}
                      </Badge>
                    </div>
                    <p className="text-xs text-muted">
                      Controls pre-PR adversarial review round caps, medium-finding growth, yield
                      stop floor, probes, and the maximum deduplicated panel findings sent to the
                      agent (only low ones are left out past it). Leave any field blank to inherit.
                    </p>
                  </div>
                </div>
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">
                      Max review rounds (1–20)
                    </label>
                    <Input
                      type="number"
                      min={1}
                      max={20}
                      aria-label="Max review rounds"
                      disabled={!owner}
                      value={draft.overrides.loop?.max_rounds ?? ''}
                      placeholder={`Inherit (${data.effective.loop?.max_rounds ?? 10})`}
                      onChange={(e) => {
                        const n = parseInt(e.target.value, 10)
                        setLoopOverride({ max_rounds: Number.isFinite(n) ? n : undefined })
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">
                      Yield stop floor (0–1)
                    </label>
                    <Input
                      type="number"
                      step="0.05"
                      min={0}
                      max={1}
                      aria-label="Yield stop floor"
                      disabled={!owner}
                      value={draft.overrides.loop?.yield_floor ?? ''}
                      placeholder={`Inherit (${data.effective.loop?.yield_floor ?? 0.25})`}
                      onChange={(e) => {
                        const n = parseFloat(e.target.value)
                        setLoopOverride({ yield_floor: Number.isFinite(n) ? n : undefined })
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">
                      Max panel findings (1–100)
                    </label>
                    <Input
                      type="number"
                      min={1}
                      max={100}
                      aria-label="Max panel findings"
                      disabled={!owner}
                      value={draft.overrides.aggregator?.max_findings ?? ''}
                      placeholder={`Inherit (${data.effective.aggregator?.max_findings ?? 25})`}
                      onChange={(e) => {
                        const n = parseInt(e.target.value, 10)
                        setMaxFindingsOverride(Number.isFinite(n) ? n : undefined)
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">
                      Medium need base (1–10)
                    </label>
                    <Input
                      type="number"
                      min={1}
                      max={10}
                      aria-label="Medium need base"
                      disabled={!owner}
                      value={draft.overrides.loop?.need_base ?? ''}
                      placeholder={`Inherit (${data.effective.loop?.need_base ?? 1})`}
                      onChange={(e) => {
                        const n = parseInt(e.target.value, 10)
                        setLoopOverride({ need_base: Number.isFinite(n) ? n : undefined })
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">
                      Medium need growth (1–5)
                    </label>
                    <Input
                      type="number"
                      min={1}
                      max={5}
                      aria-label="Medium need growth"
                      disabled={!owner}
                      value={draft.overrides.loop?.need_growth ?? ''}
                      placeholder={`Inherit (${data.effective.loop?.need_growth ?? 2})`}
                      onChange={(e) => {
                        const n = parseInt(e.target.value, 10)
                        setLoopOverride({ need_growth: Number.isFinite(n) ? n : undefined })
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">Under-bar probes</label>
                    <Select
                      aria-label="Disable review probes override"
                      disabled={!owner}
                      value={triState(draft.overrides.loop?.disable_probes)}
                      onChange={(e) =>
                        setLoopOverride({
                          disable_probes:
                            e.target.value === '' ? undefined : e.target.value === 'on',
                        })
                      }
                    >
                      <option value="">
                        Inherit ({data.effective.loop?.disable_probes ? 'Disabled' : 'Enabled'})
                      </option>
                      <option value="off">Enabled</option>
                      <option value="on">Disabled</option>
                    </Select>
                  </div>
                </div>
              </section>

              {/* Multi-Model Adversarial Council (WP-2067) */}
              <section className="rounded-xl border border-line bg-panel p-4">
                <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
                  <div className="space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="text-sm font-semibold text-fg">
                        Multi-model adversarial council
                      </h3>
                      <Badge>Council: {data.effective.multi_model?.enabled ? 'On' : 'Off'}</Badge>
                      <Badge>{sourceLabel(data.provenance.multi_model ?? 'system')}</Badge>
                    </div>
                    <p className="text-xs text-muted">
                      Runs parallel adversarial reviews across configured model families (preferring
                      a different model family first without excluding the author&apos;s own
                      family), merges findings onto the round&apos;s canonical audit, reports
                      verdicts for gateway-routed families to OpenLLMs, and tracks per-family
                      efficacy locally for all families.
                    </p>
                  </div>
                </div>
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">Council reviews</label>
                    <Select
                      aria-label="Multi-model council override"
                      disabled={!owner}
                      value={triState(draft.overrides.multi_model?.enabled)}
                      onChange={(e) =>
                        setMultiModelOverride({
                          enabled: e.target.value === '' ? undefined : e.target.value === 'on',
                        })
                      }
                    >
                      <option value="">
                        Inherit ({data.effective.multi_model?.enabled ? 'On' : 'Off'})
                      </option>
                      <option value="on">Enabled (On)</option>
                      <option value="off">Disabled (Off)</option>
                    </Select>
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">Round scope</label>
                    <Select
                      aria-label="Multi-model first round only override"
                      disabled={!owner}
                      value={triState(draft.overrides.multi_model?.first_round_only)}
                      onChange={(e) =>
                        setMultiModelOverride({
                          first_round_only:
                            e.target.value === '' ? undefined : e.target.value === 'on',
                        })
                      }
                    >
                      <option value="">
                        Inherit (
                        {data.effective.multi_model?.first_round_only
                          ? 'First round only'
                          : 'Every round'}
                        )
                      </option>
                      <option value="on">First round only</option>
                      <option value="off">Every round</option>
                    </Select>
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">
                      Max concurrent gateway (1–6)
                    </label>
                    <Input
                      type="number"
                      min={1}
                      max={6}
                      aria-label="Multi-model max concurrent gateway"
                      disabled={!owner}
                      value={draft.overrides.multi_model?.max_concurrent_gateway ?? ''}
                      placeholder={`Inherit (${data.effective.multi_model?.max_concurrent_gateway ?? 4})`}
                      onChange={(e) => {
                        const n = parseInt(e.target.value, 10)
                        setMultiModelOverride({
                          max_concurrent_gateway: Number.isFinite(n) ? n : undefined,
                        })
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <label className="text-[11px] font-medium text-muted">
                      Report feedback to OpenLLMs
                    </label>
                    <Select
                      aria-label="Multi-model report OpenLLMs override"
                      disabled={!owner}
                      value={triState(draft.overrides.multi_model?.report_openllms)}
                      onChange={(e) =>
                        setMultiModelOverride({
                          report_openllms:
                            e.target.value === '' ? undefined : e.target.value === 'on',
                        })
                      }
                    >
                      <option value="">
                        Inherit ({data.effective.multi_model?.report_openllms ? 'On' : 'Off'})
                      </option>
                      <option value="on">Report (On)</option>
                      <option value="off">Suppress (Off)</option>
                    </Select>
                  </div>
                </div>

                <div className="mt-3 grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-[11px] font-medium text-muted">
                        Model families (
                        {
                          (
                            draft.overrides.multi_model?.families ??
                            data.effective.multi_model?.families ??
                            []
                          ).length
                        }
                        )
                      </span>
                      {draft.overrides.multi_model?.families !== undefined && owner && (
                        <button
                          type="button"
                          className="text-[11px] text-accent hover:underline"
                          onClick={() => setMultiModelOverride({ families: undefined })}
                        >
                          Inherit
                        </button>
                      )}
                    </div>
                    <div className="flex flex-wrap gap-1.5">
                      {(['grok', 'gemini', 'claude', 'mistral', 'deepseek', 'gpt'] as const).map(
                        (fam) => {
                          const activeList =
                            draft.overrides.multi_model?.families ??
                            data.effective.multi_model?.families ??
                            []
                          const active = activeList.includes(fam)
                          return (
                            <button
                              key={fam}
                              type="button"
                              disabled={!owner}
                              aria-pressed={active}
                              onClick={() => {
                                const base = [...activeList]
                                const next = active ? base.filter((f) => f !== fam) : [...base, fam]
                                setMultiModelOverride({ families: next })
                              }}
                              className={`rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
                                active
                                  ? 'border-accent bg-accent/15 text-fg'
                                  : 'border-line bg-bg text-muted hover:text-fg'
                              } disabled:cursor-not-allowed disabled:opacity-60`}
                            >
                              {fam}
                            </button>
                          )
                        },
                      )}
                    </div>
                  </div>

                  <div className="space-y-1.5">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-[11px] font-medium text-muted">Trigger stakes</span>
                      {draft.overrides.multi_model?.trigger_stakes !== undefined && owner && (
                        <button
                          type="button"
                          className="text-[11px] text-accent hover:underline"
                          onClick={() => setMultiModelOverride({ trigger_stakes: undefined })}
                        >
                          Inherit
                        </button>
                      )}
                    </div>
                    <div className="flex flex-wrap gap-1.5">
                      {(['high', 'elevated', 'normal', 'all'] as const).map((tier) => {
                        const activeList =
                          draft.overrides.multi_model?.trigger_stakes ??
                          data.effective.multi_model?.trigger_stakes ??
                          []
                        const active = activeList.includes(tier)
                        return (
                          <button
                            key={tier}
                            type="button"
                            disabled={!owner}
                            aria-pressed={active}
                            onClick={() => {
                              const base = [...activeList]
                              const next = active ? base.filter((t) => t !== tier) : [...base, tier]
                              setMultiModelOverride({ trigger_stakes: next })
                            }}
                            className={`rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
                              active
                                ? 'border-accent bg-accent/15 text-fg'
                                : 'border-line bg-bg text-muted hover:text-fg'
                            } disabled:cursor-not-allowed disabled:opacity-60`}
                          >
                            {tier}
                          </button>
                        )
                      })}
                    </div>
                  </div>
                </div>
              </section>

              {/* Per-Check Sparse Overrides */}
              <section className="rounded-xl border border-line bg-panel p-4">
                <div className="mb-3 space-y-1">
                  <h3 className="text-sm font-semibold text-fg">Pre-ship panel checks</h3>
                  <p className="text-xs text-muted">
                    Toggle individual checks on/off or override the model for this{' '}
                    {repo ? 'repository' : 'project'}. Leaving a field blank inherits from the layer
                    above.
                  </p>
                </div>
                {/* Mobile stacked rows */}
                <div className="divide-y divide-line sm:hidden">
                  {data.catalog.map((meta) => {
                    const eff = data.effective.checks[meta.id]
                    const prov = data.provenance.checks[meta.id] ?? 'system'
                    const ov = draft.overrides.checks?.[meta.id]
                    const gatedOff = !!meta.expanded && !data.effective.expanded_checks
                    const effLabel = gatedOff ? 'Off (expanded off)' : eff?.enabled ? 'On' : 'Off'
                    return (
                      <div key={meta.id} className="space-y-2.5 py-3 first:pt-0 last:pb-0">
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <div className="flex flex-wrap items-center gap-1.5 font-medium text-xs text-fg">
                            <span>{meta.label}</span>
                            {meta.expanded && <Badge>Expanded</Badge>}
                            {tierLabel(meta.tier) && <Badge>{tierLabel(meta.tier)}</Badge>}
                            {meta.human_only && <Badge>Human tasks</Badge>}
                          </div>
                          <div className="flex items-center gap-1.5">
                            <Badge>{effLabel}</Badge>
                            <span className="text-[11px] text-muted">{sourceLabel(prov)}</span>
                          </div>
                        </div>
                        <p className="text-[11px] text-muted">{meta.description}</p>
                        <div className="grid grid-cols-2 gap-2">
                          <Select
                            aria-label={`${meta.label} enabled override (mobile)`}
                            disabled={!owner}
                            value={triState(ov?.enabled)}
                            onChange={(e) =>
                              setCheckOverride(meta.id, {
                                enabled:
                                  e.target.value === '' ? undefined : e.target.value === 'on',
                              })
                            }
                          >
                            <option value="">Inherit</option>
                            <option value="on">On</option>
                            <option value="off">Off</option>
                          </Select>
                          <Input
                            aria-label={`${meta.label} model override (mobile)`}
                            disabled={!owner}
                            value={ov?.model ?? ''}
                            placeholder={`Inherit (${eff?.model || meta.default_model})`}
                            maxLength={80}
                            onChange={(e) => setCheckOverride(meta.id, { model: e.target.value })}
                          />
                        </div>
                        {(meta.tier === 'two_stage' || meta.tier === 'propose_judge') && (
                          <Input
                            aria-label={`${meta.label} judge model override (mobile)`}
                            disabled={!owner}
                            value={ov?.judge_model ?? ''}
                            placeholder={`Judge (${eff?.judge_model || meta.default_judge_model || 'sonnet'})`}
                            maxLength={80}
                            onChange={(e) =>
                              setCheckOverride(meta.id, { judge_model: e.target.value })
                            }
                          />
                        )}
                      </div>
                    )
                  })}
                </div>

                {/* Desktop table */}
                <div className="hidden overflow-x-auto sm:block">
                  <table className="w-full text-left text-xs">
                    <thead className="border-b border-line text-[11px] text-subtle">
                      <tr>
                        <th className="py-2 pr-3">Check</th>
                        <th className="py-2 pr-3">Effective</th>
                        <th className="py-2 pr-3">Source</th>
                        <th className="py-2 pr-3">Enabled override</th>
                        <th className="py-2">Model override</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-line">
                      {data.catalog.map((meta) => {
                        const eff = data.effective.checks[meta.id]
                        const prov = data.provenance.checks[meta.id] ?? 'system'
                        const ov = draft.overrides.checks?.[meta.id]
                        const gatedOff = !!meta.expanded && !data.effective.expanded_checks
                        const effLabel = gatedOff
                          ? 'Off (expanded off)'
                          : eff?.enabled
                            ? 'On'
                            : 'Off'
                        return (
                          <tr key={meta.id}>
                            <td className="py-2.5 pr-3">
                              <div className="flex flex-wrap items-center gap-1.5 font-medium text-fg">
                                <span>{meta.label}</span>
                                {meta.expanded && <Badge>Expanded</Badge>}
                                {tierLabel(meta.tier) && <Badge>{tierLabel(meta.tier)}</Badge>}
                                {meta.human_only && <Badge>Human tasks</Badge>}
                              </div>
                              <div className="text-[11px] text-muted">{meta.description}</div>
                            </td>
                            <td className="py-2.5 pr-3 whitespace-nowrap">
                              <Badge>{effLabel}</Badge>
                            </td>
                            <td className="py-2.5 pr-3 whitespace-nowrap text-muted">
                              {sourceLabel(prov)}
                            </td>
                            <td className="w-36 py-2.5 pr-3">
                              <Select
                                aria-label={`${meta.label} enabled override`}
                                disabled={!owner}
                                value={triState(ov?.enabled)}
                                onChange={(e) =>
                                  setCheckOverride(meta.id, {
                                    enabled:
                                      e.target.value === '' ? undefined : e.target.value === 'on',
                                  })
                                }
                              >
                                <option value="">Inherit</option>
                                <option value="on">On</option>
                                <option value="off">Off</option>
                              </Select>
                            </td>
                            <td className="w-44 py-2.5">
                              <div className="space-y-1.5">
                                <Input
                                  aria-label={`${meta.label} model override`}
                                  disabled={!owner}
                                  value={ov?.model ?? ''}
                                  placeholder={`Inherit (${eff?.model || meta.default_model})`}
                                  maxLength={80}
                                  onChange={(e) =>
                                    setCheckOverride(meta.id, { model: e.target.value })
                                  }
                                />
                                {(meta.tier === 'two_stage' || meta.tier === 'propose_judge') && (
                                  <Input
                                    aria-label={`${meta.label} judge model override`}
                                    disabled={!owner}
                                    value={ov?.judge_model ?? ''}
                                    placeholder={`Judge (${eff?.judge_model || meta.default_judge_model || 'sonnet'})`}
                                    maxLength={80}
                                    onChange={(e) =>
                                      setCheckOverride(meta.id, { judge_model: e.target.value })
                                    }
                                  />
                                )}
                              </div>
                            </td>
                          </tr>
                        )
                      })}
                    </tbody>
                  </table>
                </div>
              </section>

              {/* Pre-Task Automated Steps (WP-2075) */}
              <section className="rounded-xl border border-line bg-panel p-4">
                <div className="mb-3 space-y-1">
                  <h3 className="text-sm font-semibold text-fg">Pre-task preparation steps</h3>
                  <p className="text-xs text-muted">
                    Runs automatically before autopilot launches or restarts a session (git fetch,
                    open PR stack-base detection, stale prep refresh, and code index update;{' '}
                    <code className="font-mono">wp next</code> also receives stack base and baseline
                    notes). Marking a step blocking holds autopilot launch if it fails.
                  </p>
                </div>

                {/* Mobile stacked rows */}
                <div className="divide-y divide-line sm:hidden">
                  {(data.pre_task_catalog ?? []).map((meta) => {
                    const eff = data.effective.pre_task?.find((b) => b.id === meta.id)
                    const prov = data.provenance.pre_task?.[meta.id] ?? 'system'
                    const ov = draft.overrides.pre_task?.[meta.id]
                    return (
                      <div key={meta.id} className="space-y-2.5 py-3 first:pt-0 last:pb-0">
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <div className="font-medium text-xs text-fg">{meta.label}</div>
                          <div className="flex items-center gap-1.5">
                            <Badge>
                              {eff?.enabled ? (eff.blocking ? 'Blocking' : 'On') : 'Off'}
                            </Badge>
                            <span className="text-[11px] text-muted">{sourceLabel(prov)}</span>
                          </div>
                        </div>
                        <p className="text-[11px] text-muted">{meta.description}</p>
                        <div className="grid grid-cols-2 gap-2">
                          <Select
                            aria-label={`${meta.label} enabled override (mobile)`}
                            disabled={!owner}
                            value={triState(ov?.enabled)}
                            onChange={(e) =>
                              setPreTaskOverride(meta.id, {
                                enabled:
                                  e.target.value === '' ? undefined : e.target.value === 'on',
                              })
                            }
                          >
                            <option value="">Inherit</option>
                            <option value="on">On</option>
                            <option value="off">Off</option>
                          </Select>
                          <Select
                            aria-label={`${meta.label} blocking override (mobile)`}
                            disabled={!owner}
                            value={triState(ov?.blocking)}
                            onChange={(e) =>
                              setPreTaskOverride(meta.id, {
                                blocking:
                                  e.target.value === '' ? undefined : e.target.value === 'on',
                              })
                            }
                          >
                            <option value="">Inherit</option>
                            <option value="off">Advisory</option>
                            <option value="on">Blocking</option>
                          </Select>
                        </div>
                        {meta.id === 'prep_refresh' && (
                          <Input
                            aria-label="Task Prep Refresh stale hours (mobile)"
                            type="number"
                            min={1}
                            max={720}
                            disabled={!owner}
                            value={ov?.stale_hours ?? ''}
                            placeholder={`Stale hours (inherit ${eff?.stale_hours ?? meta.default_stale_hours ?? 24}h)`}
                            onChange={(e) =>
                              setPreTaskOverride(meta.id, {
                                stale_hours:
                                  e.target.value === '' ? undefined : Number(e.target.value),
                              })
                            }
                          />
                        )}
                      </div>
                    )
                  })}
                </div>

                {/* Desktop table */}
                <div className="hidden overflow-x-auto sm:block">
                  <table className="w-full text-left text-xs">
                    <thead className="border-b border-line text-[11px] text-subtle">
                      <tr>
                        <th className="py-2 pr-3">Step</th>
                        <th className="py-2 pr-3">Effective</th>
                        <th className="py-2 pr-3">Source</th>
                        <th className="py-2 pr-3">Enabled</th>
                        <th className="py-2 pr-3">On failure</th>
                        <th className="py-2">Stale limit</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-line">
                      {(data.pre_task_catalog ?? []).map((meta) => {
                        const eff = data.effective.pre_task?.find((b) => b.id === meta.id)
                        const prov = data.provenance.pre_task?.[meta.id] ?? 'system'
                        const ov = draft.overrides.pre_task?.[meta.id]
                        return (
                          <tr key={meta.id}>
                            <td className="py-2.5 pr-3">
                              <div className="font-medium text-fg">{meta.label}</div>
                              <div className="text-[11px] text-muted">{meta.description}</div>
                            </td>
                            <td className="py-2.5 pr-3 whitespace-nowrap">
                              <Badge>
                                {eff?.enabled ? (eff.blocking ? 'Blocking' : 'On') : 'Off'}
                              </Badge>
                            </td>
                            <td className="py-2.5 pr-3 whitespace-nowrap text-muted">
                              {sourceLabel(prov)}
                            </td>
                            <td className="w-32 py-2.5 pr-3">
                              <Select
                                aria-label={`${meta.label} enabled override`}
                                disabled={!owner}
                                value={triState(ov?.enabled)}
                                onChange={(e) =>
                                  setPreTaskOverride(meta.id, {
                                    enabled:
                                      e.target.value === '' ? undefined : e.target.value === 'on',
                                  })
                                }
                              >
                                <option value="">Inherit</option>
                                <option value="on">On</option>
                                <option value="off">Off</option>
                              </Select>
                            </td>
                            <td className="w-36 py-2.5 pr-3">
                              <Select
                                aria-label={`${meta.label} blocking override`}
                                disabled={!owner}
                                value={triState(ov?.blocking)}
                                onChange={(e) =>
                                  setPreTaskOverride(meta.id, {
                                    blocking:
                                      e.target.value === '' ? undefined : e.target.value === 'on',
                                  })
                                }
                              >
                                <option value="">Inherit</option>
                                <option value="off">Advisory</option>
                                <option value="on">Blocking</option>
                              </Select>
                            </td>
                            <td className="w-32 py-2.5">
                              {meta.id === 'prep_refresh' ? (
                                <Input
                                  aria-label="Task Prep Refresh stale hours"
                                  type="number"
                                  min={1}
                                  max={720}
                                  disabled={!owner}
                                  value={ov?.stale_hours ?? ''}
                                  placeholder={`${eff?.stale_hours ?? meta.default_stale_hours ?? 24}h`}
                                  onChange={(e) =>
                                    setPreTaskOverride(meta.id, {
                                      stale_hours:
                                        e.target.value === '' ? undefined : Number(e.target.value),
                                    })
                                  }
                                />
                              ) : (
                                <span className="text-muted">—</span>
                              )}
                            </td>
                          </tr>
                        )
                      })}
                    </tbody>
                  </table>
                </div>

                {/* Custom Pre-Task Commands (C2 trust-gated) */}
                <div className="mt-4 border-t border-line pt-4">
                  <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
                    <div className="space-y-0.5">
                      <h4 className="text-xs font-semibold text-fg">
                        Custom pre-task commands ({repo ? 'repo scope' : 'project scope'})
                      </h4>
                      <p className="text-[11px] text-muted">
                        Run in a scrubbed environment before Claude Code launches. Each runner must
                        explicitly trust a command digest or repository locally before execution.
                      </p>
                    </div>
                    {owner && (
                      <Button
                        size="sm"
                        variant="ghost"
                        icon={<Plus className="size-3.5" />}
                        onClick={addCustomPreTask}
                      >
                        Add custom command
                      </Button>
                    )}
                  </div>

                  <div className="mb-3 flex items-start gap-2 rounded-lg border border-line bg-bg/50 px-3 py-2 text-[11px] text-muted">
                    <ShieldAlert className="mt-0.5 size-3.5 shrink-0 text-amber-500" />
                    <span>
                      Trust model: only active project owners can authorize custom commands, secrets
                      and Waypoint tokens are stripped, and runners skip untrusted commands until
                      approved locally via{' '}
                      <code className="font-mono text-fg">
                        wp runner trust-pretask --repo {repo || 'OWNER/NAME'} --digest
                        &lt;sha256&gt;
                      </code>
                      .
                    </span>
                  </div>

                  {(draft.overrides.custom_pre_task ?? []).length === 0 ? (
                    <div className="text-xs text-muted">
                      No custom pre-task commands configured for this{' '}
                      {repo ? 'repository' : 'project'}.
                    </div>
                  ) : (
                    <div className="space-y-3">
                      {(draft.overrides.custom_pre_task ?? []).map((cmd, idx) => {
                        const effBlk = data.effective.pre_task?.find(
                          (b) => b.kind === 'custom_command' && b.id === cmd.id,
                        )
                        const overridesProjectCmd =
                          Boolean(repo) &&
                          (data.project_override?.custom_pre_task ?? []).some(
                            (p) => p.id === cmd.id,
                          )
                        return (
                          <div
                            key={idx}
                            className="space-y-2.5 rounded-lg border border-line bg-bg/40 p-3"
                          >
                            {overridesProjectCmd && (
                              <div className="rounded border border-amber-500/40 bg-amber-500/10 px-2.5 py-1 text-[11px] text-amber-300">
                                Overrides project-scope custom command{' '}
                                <code className="font-mono">{cmd.id}</code> for this repository.
                              </div>
                            )}
                            <div className="grid grid-cols-1 gap-2 sm:grid-cols-12">
                              <div className="sm:col-span-3">
                                <label className="mb-1 block text-[11px] text-subtle">
                                  Step ID
                                </label>
                                <Input
                                  aria-label={`Custom step ${idx + 1} ID`}
                                  disabled={!owner}
                                  value={cmd.id}
                                  maxLength={48}
                                  placeholder="e.g. deps_check"
                                  onChange={(e) =>
                                    updateCustomPreTask(cmd.id, { id: e.target.value })
                                  }
                                />
                              </div>
                              <div className="sm:col-span-3">
                                <label className="mb-1 block text-[11px] text-subtle">Phase</label>
                                <Select
                                  aria-label={`Custom step ${idx + 1} phase`}
                                  disabled={!owner}
                                  value={cmd.phase || 'post_worktree'}
                                  onChange={(e) =>
                                    updateCustomPreTask(cmd.id, {
                                      phase: e.target.value as 'pre_launch' | 'post_worktree',
                                    })
                                  }
                                >
                                  <option value="post_worktree">After worktree (default)</option>
                                  <option value="pre_launch">Before worktree (root)</option>
                                </Select>
                              </div>
                              <div className="sm:col-span-2">
                                <label className="mb-1 block text-[11px] text-subtle">Status</label>
                                <Select
                                  aria-label={`Custom step ${idx + 1} enabled`}
                                  disabled={!owner}
                                  value={cmd.enabled ? 'on' : 'off'}
                                  onChange={(e) =>
                                    updateCustomPreTask(cmd.id, {
                                      enabled: e.target.value === 'on',
                                    })
                                  }
                                >
                                  <option value="on">Enabled</option>
                                  <option value="off">Disabled</option>
                                </Select>
                              </div>
                              <div className="sm:col-span-2">
                                <label className="mb-1 block text-[11px] text-subtle">
                                  On failure
                                </label>
                                <Select
                                  aria-label={`Custom step ${idx + 1} blocking`}
                                  disabled={!owner}
                                  value={cmd.blocking ? 'block' : 'warn'}
                                  onChange={(e) =>
                                    updateCustomPreTask(cmd.id, {
                                      blocking: e.target.value === 'block',
                                    })
                                  }
                                >
                                  <option value="warn">Advisory</option>
                                  <option value="block">Blocking</option>
                                </Select>
                              </div>
                              <div className="flex items-end justify-end sm:col-span-2">
                                {owner && (
                                  <Button
                                    size="sm"
                                    variant="ghost"
                                    icon={<Trash2 className="size-3.5" />}
                                    aria-label={`Remove custom step ${idx + 1}`}
                                    onClick={() => removeCustomPreTask(cmd.id)}
                                  >
                                    Remove
                                  </Button>
                                )}
                              </div>
                            </div>

                            <div className="grid grid-cols-1 gap-2 sm:grid-cols-12">
                              <div className="sm:col-span-9">
                                <label className="mb-1 block text-[11px] text-subtle">
                                  Shell command
                                </label>
                                <Input
                                  aria-label={`Custom step ${idx + 1} command`}
                                  disabled={!owner}
                                  value={cmd.command}
                                  placeholder="e.g. make generate-check"
                                  className="font-mono text-xs"
                                  onChange={(e) =>
                                    updateCustomPreTask(cmd.id, { command: e.target.value })
                                  }
                                />
                              </div>
                              <div className="sm:col-span-3">
                                <label className="mb-1 block text-[11px] text-subtle">
                                  Timeout (sec)
                                </label>
                                <Input
                                  aria-label={`Custom step ${idx + 1} timeout`}
                                  type="number"
                                  min={5}
                                  max={600}
                                  disabled={!owner}
                                  value={cmd.timeout_sec ?? 120}
                                  onChange={(e) =>
                                    updateCustomPreTask(cmd.id, {
                                      timeout_sec: Number(e.target.value) || 120,
                                    })
                                  }
                                />
                              </div>
                            </div>

                            {effBlk?.command_sha256 && (
                              <div className="break-all text-[11px] text-muted">
                                Saved digest:{' '}
                                <code className="font-mono text-fg">{effBlk.command_sha256}</code>
                              </div>
                            )}
                          </div>
                        )
                      })}
                    </div>
                  )}
                </div>
              </section>
            </div>
          )}
        </>
      )}

      {subTab === 'efficacy' && (
        <div className="space-y-4">
          {effQ.isError && <LoadError what="Pipeline Efficacy" error={effQ.error} />}
          {effQ.isPending && <Skeleton className="h-48" />}
          {effQ.data && (
            <>
              <div className="grid grid-cols-2 gap-3 sm:grid-cols-3">
                <div className="rounded-xl border border-line bg-panel p-3.5">
                  <div className="text-[11px] text-subtle">Check Runs ({effQ.data.days}d)</div>
                  <div className="mt-1 text-xl font-semibold text-fg">{effQ.data.total_runs}</div>
                </div>
                <div className="rounded-xl border border-line bg-panel p-3.5">
                  <div className="text-[11px] text-subtle">Total Check Cost</div>
                  <div className="mt-1 text-xl font-semibold text-fg">
                    ${effQ.data.total_cost_usd.toFixed(3)}
                  </div>
                </div>
                <div className="rounded-xl border border-line bg-panel p-3.5">
                  <div className="text-[11px] text-subtle">Active Efficacy Alarms</div>
                  <div className="mt-1 text-xl font-semibold text-fg">
                    {effQ.data.alarms.length}
                  </div>
                </div>
              </div>

              {effQ.data.alarms.length > 0 && (
                <div className="space-y-1.5 rounded-xl border border-amber-500/40 bg-amber-500/10 p-3.5">
                  <div className="flex items-center gap-2 text-xs font-semibold text-amber-500">
                    <AlertTriangle className="size-4" />
                    Active Efficacy Alarms
                  </div>
                  {effQ.data.alarms.map((a, idx) => (
                    <div key={idx} className="text-xs text-fg">
                      <span className="font-medium uppercase">[{a.severity}]</span> {a.message}
                    </div>
                  ))}
                </div>
              )}

              <div className="rounded-xl border border-line bg-panel p-4">
                {effQ.data.by_check.length === 0 ? (
                  <Empty icon={<BarChart3 />} title="No server-derived check runs yet">
                    Check confirmation rates, author-settled precision, and Bayesian priors appear
                    here automatically as pre-ship reviews run and findings are marked.
                  </Empty>
                ) : (
                  <div className="overflow-x-auto">
                    <table className="w-full text-left text-xs">
                      <thead className="border-b border-line text-[11px] text-subtle">
                        <tr>
                          <th className="py-2 pr-3">Check</th>
                          <th className="py-2 pr-3">Model</th>
                          <th className="py-2 pr-3">Runs</th>
                          <th className="py-2 pr-3">Verifier Conf.</th>
                          <th className="py-2 pr-3">Settled Precision</th>
                          <th className="py-2 pr-3">Fixed / Rej</th>
                          <th className="py-2 pr-3">Prior</th>
                          <th className="py-2">Cost</th>
                        </tr>
                      </thead>
                      <tbody className="divide-y divide-line">
                        {effQ.data.by_check.map((c) => (
                          <tr
                            key={`${c.check_name}-${c.phase}-${c.category}-${c.model}-${c.judge_model ?? ''}-${c.diff_type ?? ''}`}
                          >
                            <td className="py-2 pr-3 font-medium text-fg">
                              <div className="flex flex-wrap items-center gap-1.5">
                                <span>{c.check_name}</span>
                                {c.category === 'deterministic' && <Badge>Deterministic</Badge>}
                                {c.diff_type && <Badge>{c.diff_type}</Badge>}
                              </div>
                            </td>
                            <td className="py-2 pr-3 text-muted">
                              {c.model ||
                                (c.category === 'deterministic' ? 'zero-token' : 'default')}
                              {c.judge_model ? ` → ${c.judge_model}` : ''}
                            </td>
                            <td className="py-2 pr-3">{c.runs}</td>
                            <td className="py-2 pr-3">
                              {c.findings > 0 ? `${Math.round(c.confirmation_rate * 100)}%` : '—'}
                            </td>
                            <td className="py-2 pr-3">
                              {c.fixed + c.rejected > 0
                                ? `${Math.round(c.settled_precision * 100)}%`
                                : '—'}
                            </td>
                            <td className="py-2 pr-3">
                              {c.fixed} / {c.rejected}
                            </td>
                            <td className="py-2 pr-3">{c.prior_weight.toFixed(2)}</td>
                            <td className="py-2">${c.total_cost_usd.toFixed(3)}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </div>
            </>
          )}
        </div>
      )}

      {subTab === 'runs' && (
        <div className="rounded-xl border border-line bg-panel p-4">
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
            <div className="inline-flex rounded-lg border border-line bg-bg/50 p-0.5 text-xs">
              <button
                type="button"
                onClick={() => setRunsPhase('checks')}
                className={`rounded-md px-2.5 py-1 transition-colors ${
                  runsPhase === 'checks'
                    ? 'bg-panel font-medium text-fg shadow-xs'
                    : 'text-muted hover:text-fg'
                }`}
              >
                Quality checks
              </button>
              <button
                type="button"
                onClick={() => setRunsPhase('pre_task')}
                className={`rounded-md px-2.5 py-1 transition-colors ${
                  runsPhase === 'pre_task'
                    ? 'bg-panel font-medium text-fg shadow-xs'
                    : 'text-muted hover:text-fg'
                }`}
              >
                Pre-task steps
              </button>
            </div>
          </div>
          {runsQ.isError && <LoadError what="Check Runs" error={runsQ.error} />}
          {runsQ.isPending && <Skeleton className="h-40" />}
          {runsQ.data && runsQ.data.length === 0 && (
            <Empty
              icon={<Activity />}
              title={
                runsPhase === 'pre_task' ? 'No pre-task runs yet' : 'No quality check runs yet'
              }
            >
              {runsPhase === 'pre_task'
                ? 'Pre-task preparation runs appear here as autopilot prepares tasks.'
                : 'Runs appear here automatically as pre-ship review checks execute.'}
            </Empty>
          )}
          {runsQ.data && runsQ.data.length > 0 && (
            <div className="overflow-x-auto">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-line text-[11px] text-subtle">
                  <tr>
                    <th className="py-2 pr-3">Issue</th>
                    <th className="py-2 pr-3">Check</th>
                    <th className="py-2 pr-3">Model</th>
                    <th className="py-2 pr-3">Verdict</th>
                    <th className="py-2 pr-3">Conf / Raised</th>
                    <th className="py-2 pr-3">Fixed / Rej</th>
                    <th className="py-2">Latency</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-line">
                  {runsQ.data.map((r) => (
                    <tr key={r.id}>
                      <td className="py-2 pr-3 font-medium text-fg">{r.issue_key || '—'}</td>
                      <td className="py-2 pr-3 font-medium text-fg">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span>{r.check_name}</span>
                          {r.category === 'deterministic' && <Badge>Deterministic</Badge>}
                          {r.diff_type && <Badge>{r.diff_type}</Badge>}
                        </div>
                      </td>
                      <td className="py-2 pr-3 text-muted">
                        {r.model ||
                          (r.category === 'deterministic'
                            ? 'zero-token'
                            : r.phase === 'pre_task'
                              ? 'runner'
                              : 'default')}
                        {r.judge_model ? ` → ${r.judge_model}` : ''}
                      </td>
                      <td className="py-2 pr-3">
                        <Badge>{r.verdict}</Badge>
                      </td>
                      <td className="py-2 pr-3">
                        {r.confirmed_count} / {r.findings_count}
                      </td>
                      <td className="py-2 pr-3">
                        {r.fixed_count} / {r.rejected_count}
                      </td>
                      <td className="py-2 text-muted">{r.duration_ms}ms</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}

      <Confirm
        open={confirmReset}
        onClose={() => setConfirmReset(false)}
        onConfirm={handleReset}
        title={`Reset ${repo ? `${repo} override` : 'project override'}?`}
        body={`This clears all explicit overrides for ${repo ? repo : 'this project'} and reverts to inherited settings${isDirty ? ' (your unsaved edits will also be discarded)' : ''}.`}
        confirmLabel="Reset override"
        danger
      />

      <Confirm
        open={pendingRepo !== null}
        onClose={() => setPendingRepo(null)}
        onConfirm={confirmRepoSwitch}
        title="Discard unsaved override changes?"
        body={`You have unsaved changes for ${repo || 'project scope'}. Switching repositories will discard them.`}
        confirmLabel="Discard and switch"
        cancelLabel="Stay"
      />

      <Confirm
        open={navBlocker.status === 'blocked'}
        onClose={() => navBlocker.reset?.()}
        onConfirm={() => navBlocker.proceed?.()}
        title="Leave without saving?"
        body={`You have unsaved quality pipeline changes for ${repo || 'project scope'}.`}
        confirmLabel="Leave"
        cancelLabel="Stay"
      />
    </div>
  )
}
