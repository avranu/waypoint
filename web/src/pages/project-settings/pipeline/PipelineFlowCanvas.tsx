import { useMemo, useState } from 'react'
import {
  ArrowDown,
  ArrowUp,
  Bot,
  CheckCircle2,
  Cpu,
  EyeOff,
  GitMerge,
  GripVertical,
  Layers,
  Play,
  Plus,
  RefreshCw,
  Search,
  Shield,
  ShieldAlert,
  Sparkles,
  Trash2,
  Users,
  Wrench,
  X,
} from 'lucide-react'
import type {
  DeterministicGateMode,
  PipelineCheckOverride,
  PipelineConfigOverride,
  PipelineCustomPreTaskCommand,
  PipelineDeterministicOverride,
  PipelineLoopPolicyOverride,
  PipelineMultiModelOverride,
  PipelinePreTaskBlockOverride,
  ResolvedPipeline,
} from '@/lib/pipeline'
import { Button } from '@/components/ui/button'
import { Input, Select } from '@/components/ui/input'
import { Badge } from '@/components/ui/misc'
import {
  COUNCIL_FAMILIES,
  TRIGGER_STAKES,
  checkRunsUnder,
  collapseIfShared,
  detModeLabel,
  previewEffectiveConfig,
  resolveInheritedConfig,
  resolveSharedInheritedConfig,
  sourceLabel,
  tierLabel,
  triState,
} from './helpers'

export type SelectedNode =
  | { kind: 'pre_task_stage' }
  | { kind: 'pre_task'; id: string }
  | { kind: 'custom_pre_task'; index: number }
  | { kind: 'inherited_custom_pre_task'; id: string }
  | { kind: 'agent_work' }
  | { kind: 'deterministic_stage' }
  | { kind: 'deterministic'; id: string }
  | { kind: 'llm_stage' }
  | { kind: 'check'; id: string }
  | { kind: 'aggregator_loop' }
  | { kind: 'council' }

interface Props {
  data: ResolvedPipeline
  repo: string
  owner: boolean
  overrides: PipelineConfigOverride
  uiGlobsText: string
  isDirty: boolean
  onExpandedChange: (val: boolean | undefined) => void
  onCheckChange: (checkId: string, patch: Partial<PipelineCheckOverride>) => void
  onDeterministicChange: (detId: string, patch: Partial<PipelineDeterministicOverride>) => void
  onUiGlobsTextChange: (raw: string) => void
  onLoopChange: (patch: Partial<PipelineLoopPolicyOverride>) => void
  onMaxFindingsChange: (val: number | undefined) => void
  onMultiModelChange: (patch: Partial<PipelineMultiModelOverride>) => void
  onPreTaskChange: (blockId: string, patch: Partial<PipelinePreTaskBlockOverride>) => void
  onAddCustomPreTask: () => { id: string; index: number }
  onUpdateCustomPreTask: (
    index: number,
    patch: Partial<PipelineCustomPreTaskCommand>,
    expectedId?: string,
  ) => void
  onRemoveCustomPreTask: (index: number, expectedId?: string) => void
  onReorderCustomPreTask: (fromIdx: number, toIdx: number, fromId?: string, toId?: string) => void
  onOpenSimulator: () => void
  /** remembered gate mode per deterministic check, owned by the page so it outlives this canvas */
  lastDetModes: Record<string, DeterministicGateMode>
  onRememberDetMode: (detId: string, mode: DeterministicGateMode) => void
}

type PaletteCategory = 'all' | 'pre_task' | 'deterministic' | 'llm' | 'council'

/**
 * Multi-branch SVG Bezier connector between two pipeline stages.
 * Renders fan-out, fan-in, or parallel edges colored by live stage state.
 */
function StageConnector({
  branches = 3,
  active = true,
  dashed = false,
  mode = 'fan',
  label,
  maxBranches = 5,
}: {
  branches?: number
  /** upper bound on drawn edges; council passes COUNCIL_FAMILIES.length so every family shows */
  maxBranches?: number
  active?: boolean
  dashed?: boolean
  mode?: 'fan' | 'merge' | 'single'
  label?: string
}) {
  const count = mode === 'single' ? 1 : Math.max(2, Math.min(maxBranches, branches))
  const ys =
    count === 1
      ? [70]
      : Array.from({ length: count }, (_, i) => 22 + (i * 96) / Math.max(1, count - 1))

  return (
    <div
      className="flex w-10 shrink-0 flex-col items-center justify-center self-stretch"
      aria-hidden="true"
    >
      <svg viewBox="0 0 40 140" className="h-36 w-10 overflow-visible">
        {ys.map((y, idx) => {
          const d =
            mode === 'fan'
              ? `M 0 70 C 18 70, 22 ${y}, 40 ${y}`
              : mode === 'merge'
                ? `M 0 ${y} C 18 ${y}, 22 70, 40 70`
                : 'M 0 70 L 40 70'
          return (
            <path
              key={idx}
              d={d}
              fill="none"
              stroke={active ? 'var(--color-accent)' : 'var(--color-line)'}
              strokeOpacity={active ? 0.65 : 0.7}
              strokeWidth={active ? 1.75 : 1.25}
              strokeDasharray={dashed || !active ? '4 3' : undefined}
            />
          )
        })}
        <circle
          cx={38}
          cy={70}
          r={2.5}
          fill={active ? 'var(--color-accent)' : 'var(--color-subtle)'}
          fillOpacity={active ? 0.9 : 0.5}
        />
      </svg>
      {label && (
        <span className="mt-1 text-center text-[9px] font-medium uppercase tracking-wider text-subtle">
          {label}
        </span>
      )}
    </div>
  )
}

/** Non-blocking note: the council is skipped unless at least 2 families are active. */
function CouncilFamiliesWarning({ count, className = '' }: { count: number; className?: string }) {
  return (
    <p role="status" className={`text-[11px] text-amber-500 ${className}`}>
      The council needs at least 2 model families to run; with {count} selected it will be skipped.
    </p>
  )
}

export function PipelineFlowCanvas({
  data,
  repo,
  owner,
  overrides,
  uiGlobsText,
  isDirty,
  onExpandedChange,
  onCheckChange,
  onDeterministicChange,
  onUiGlobsTextChange,
  onLoopChange,
  onMaxFindingsChange,
  onMultiModelChange,
  onPreTaskChange,
  onAddCustomPreTask,
  onUpdateCustomPreTask,
  onRemoveCustomPreTask,
  onReorderCustomPreTask,
  onOpenSimulator,
  lastDetModes,
  onRememberDetMode,
}: Props) {
  const [selected, setSelected] = useState<SelectedNode>({ kind: 'llm_stage' })
  const [paletteOpen, setPaletteOpen] = useState(false)
  const [paletteCat, setPaletteCat] = useState<PaletteCategory>('all')
  const [paletteQuery, setPaletteQuery] = useState('')
  const [dragFamilyIdx, setDragFamilyIdx] = useState<number | null>(null)
  const [dragCustomIdx, setDragCustomIdx] = useState<number | null>(null)

  const eff = useMemo(
    () => previewEffectiveConfig(data, overrides, repo, isDirty),
    [data, overrides, repo, isDirty],
  )
  const inherited = useMemo(() => resolveInheritedConfig(data, repo), [data, repo])
  const sharedInherited = useMemo(() => resolveSharedInheritedConfig(data, repo), [data, repo])

  const localCustomPreTask = overrides.custom_pre_task ?? []
  const inheritedCustomPreTask = useMemo(() => {
    if (!repo) return []
    const localIds = new Set(localCustomPreTask.map((c) => c.id))
    return (data.project_override.custom_pre_task ?? []).filter((c) => !localIds.has(c.id))
  }, [repo, data.project_override.custom_pre_task, localCustomPreTask])

  const builtInPreTask = useMemo(
    () => eff.pre_task.filter((b) => b.kind !== 'custom_command'),
    [eff.pre_task],
  )
  const activePreTaskCount =
    builtInPreTask.filter((b) => b.enabled).length +
    inheritedCustomPreTask.filter((c) => c.enabled).length +
    localCustomPreTask.filter((c) => c.enabled).length
  const totalPreTaskCount =
    builtInPreTask.length + inheritedCustomPreTask.length + localCustomPreTask.length

  const detSummary = useMemo(() => {
    let block = 0
    let warn = 0
    let off = 0
    for (const dm of data.deterministic_catalog ?? []) {
      const m = eff.deterministic[dm.id]?.mode ?? dm.default_mode
      if (m === 'block') block++
      else if (m === 'warn') warn++
      else off++
    }
    return { block, warn, off }
  }, [data.deterministic_catalog, eff.deterministic])

  const expandedCheckCount = useMemo(
    () => data.catalog.filter((m) => m.expanded).length,
    [data.catalog],
  )

  const activeChecks = useMemo(
    () => data.catalog.filter((m) => checkRunsUnder(eff, m.id, m.expanded).runs),
    [data.catalog, eff],
  )

  const activeFamilies = overrides.multi_model?.families ?? eff.multi_model.families ?? []
  const activeStakes = overrides.multi_model?.trigger_stakes ?? eff.multi_model.trigger_stakes ?? []

  const moveFamily = (from: number, to: number) => {
    if (!owner || from === to || to < 0 || to >= activeFamilies.length) return
    const next = [...activeFamilies]
    const [item] = next.splice(from, 1)
    next.splice(to, 0, item)
    onMultiModelChange({ families: next })
  }

  const toggleFamily = (fam: string) => {
    if (!owner) return
    const active = activeFamilies.includes(fam)
    const next = active ? activeFamilies.filter((f) => f !== fam) : [...activeFamilies, fam]
    onMultiModelChange({ families: next })
  }

  const isSelected = (candidate: SelectedNode): boolean => {
    if (candidate.kind !== selected.kind) return false
    if ('id' in candidate && 'id' in selected) return candidate.id === selected.id
    if ('index' in candidate && 'index' in selected) return candidate.index === selected.index
    return true
  }

  const qLower = paletteQuery.trim().toLowerCase()
  const councilTooFewFamilies = eff.multi_model.enabled && activeFamilies.length < 2

  return (
    <div className="space-y-4">
      {/* Canvas Toolbar */}
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-line bg-panel px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-1.5 text-xs">
          <Badge>
            Pre-task: {activePreTaskCount}/{totalPreTaskCount}
          </Badge>
          <Badge>
            Gates: {detSummary.block} block · {detSummary.warn} warn
          </Badge>
          <Badge>
            LLM panel: {activeChecks.length}/{data.catalog.length}
          </Badge>
          <Badge>
            Council:{' '}
            {eff.multi_model.enabled
              ? eff.multi_model.families.length >= 2
                ? `On (${eff.multi_model.families.length} families)`
                : 'Off (needs ≥2 families)'
              : 'Off'}
          </Badge>
          <Badge>Loop: ≤{eff.loop.max_rounds} rounds</Badge>
          {isDirty && (
            <span className="rounded-md border border-amber-500/40 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-500">
              Previewing unsaved changes
            </span>
          )}
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button
            size="sm"
            variant={paletteOpen ? 'primary' : 'ghost'}
            icon={<Layers className="size-3.5" />}
            onClick={() => setPaletteOpen((o) => !o)}
          >
            Block Palette
          </Button>
          <Button
            size="sm"
            variant="ghost"
            icon={<Play className="size-3.5" />}
            onClick={onOpenSimulator}
          >
            Simulate
          </Button>
        </div>
      </div>

      {/* Collapsible Block Palette Drawer */}
      {paletteOpen && (
        <section
          aria-label="Pipeline block palette"
          className="rounded-xl border border-line bg-panel p-4"
        >
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="text-sm font-semibold text-fg">Block Palette</h3>
              <p className="text-[11px] text-muted">
                Toggle blocks directly into or out of the live pipeline, or click any block to open
                its inspector.
              </p>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              {owner && (
                <Button
                  size="sm"
                  variant="ghost"
                  icon={<Plus className="size-3.5" />}
                  onClick={() => {
                    const { index } = onAddCustomPreTask()
                    setSelected({ kind: 'custom_pre_task', index })
                  }}
                >
                  Add custom pre-task
                </Button>
              )}
              <Button
                size="sm"
                variant="ghost"
                aria-label="Close block palette"
                icon={<X className="size-3.5" />}
                onClick={() => setPaletteOpen(false)}
              >
                Close
              </Button>
            </div>
          </div>

          <div className="mb-3 flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
            <div className="relative w-full sm:w-64">
              <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-subtle" />
              <Input
                aria-label="Filter palette blocks"
                className="pl-8"
                placeholder="Search checks, gates, steps…"
                value={paletteQuery}
                onChange={(e) => setPaletteQuery(e.target.value)}
              />
            </div>
            <div className="flex flex-wrap gap-1">
              {(
                [
                  { id: 'all', label: 'All' },
                  { id: 'pre_task', label: 'Pre-Task' },
                  { id: 'deterministic', label: 'Gates' },
                  { id: 'llm', label: 'LLM Checks' },
                  { id: 'council', label: 'Council' },
                ] as const
              ).map((c) => (
                <button
                  key={c.id}
                  type="button"
                  onClick={() => setPaletteCat(c.id)}
                  className={`rounded-md px-2.5 py-1 text-xs font-medium transition-colors ${
                    paletteCat === c.id
                      ? 'bg-accent-soft text-accent'
                      : 'text-muted hover:bg-hover hover:text-fg'
                  }`}
                >
                  {c.label}
                </button>
              ))}
            </div>
          </div>

          {(paletteCat === 'all' || paletteCat === 'llm') && (
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line bg-bg/50 px-3 py-2 text-xs">
              <div className="min-w-0">
                <div className="font-medium text-fg">
                  Expanded quality checks ({expandedCheckCount} checks)
                </div>
                <div className="text-[11px] text-muted">
                  {eff.expanded_checks
                    ? 'Expanded checks are opted in for this scope; toggle individual checks below.'
                    : 'Expanded checks are currently off for this scope. Opt in here before toggling individual expanded checks.'}
                </div>
              </div>
              <button
                type="button"
                role="switch"
                aria-checked={eff.expanded_checks}
                aria-label="Toggle expanded quality checks in palette"
                disabled={!owner}
                onClick={() => {
                  const next = !eff.expanded_checks
                  onExpandedChange(
                    collapseIfShared(
                      next,
                      inherited.expanded_checks,
                      sharedInherited.expanded_checks,
                    ),
                  )
                }}
                className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:opacity-50 ${
                  eff.expanded_checks ? 'border-accent bg-accent' : 'border-line bg-panel'
                }`}
              >
                <span
                  className={`inline-block size-3.5 rounded-full bg-white transition-transform ${
                    eff.expanded_checks ? 'translate-x-4' : 'translate-x-0.5'
                  }`}
                />
              </button>
            </div>
          )}

          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2 lg:grid-cols-3">
            {(paletteCat === 'all' || paletteCat === 'pre_task') &&
              (data.pre_task_catalog ?? [])
                .filter(
                  (m) =>
                    !qLower ||
                    m.label.toLowerCase().includes(qLower) ||
                    m.id.toLowerCase().includes(qLower),
                )
                .map((m) => {
                  const blk = eff.pre_task.find((b) => b.id === m.id)
                  const enabled = blk?.enabled ?? m.default_enabled
                  const inhEnabled =
                    inherited.pre_task.find((b) => b.id === m.id)?.enabled ?? m.default_enabled
                  const sharedInhEnabled =
                    sharedInherited.pre_task.find((b) => b.id === m.id)?.enabled ??
                    m.default_enabled
                  return (
                    <div
                      key={`pal-pre-${m.id}`}
                      className="flex items-center justify-between gap-2 rounded-lg border border-line bg-bg/50 px-3 py-2 text-xs"
                    >
                      <button
                        type="button"
                        onClick={() => setSelected({ kind: 'pre_task', id: m.id })}
                        className="min-w-0 flex-1 text-left hover:text-accent"
                      >
                        <div className="truncate font-medium text-fg">{m.label}</div>
                        <div className="text-[10px] text-subtle">Pre-Task · {m.default_phase}</div>
                      </button>
                      <button
                        type="button"
                        role="switch"
                        aria-checked={enabled}
                        aria-label={`Toggle ${m.label}`}
                        disabled={!owner}
                        onClick={() => {
                          const next = !enabled
                          onPreTaskChange(m.id, {
                            enabled: collapseIfShared(next, inhEnabled, sharedInhEnabled),
                          })
                        }}
                        className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:opacity-50 ${
                          enabled ? 'border-accent bg-accent' : 'border-line bg-panel'
                        }`}
                      >
                        <span
                          className={`inline-block size-3.5 rounded-full bg-white transition-transform ${
                            enabled ? 'translate-x-4' : 'translate-x-0.5'
                          }`}
                        />
                      </button>
                    </div>
                  )
                })}

            {(paletteCat === 'all' || paletteCat === 'deterministic') &&
              (data.deterministic_catalog ?? [])
                .filter(
                  (m) =>
                    !qLower ||
                    m.label.toLowerCase().includes(qLower) ||
                    m.id.toLowerCase().includes(qLower),
                )
                .map((dm) => {
                  const mode = eff.deterministic[dm.id]?.mode ?? dm.default_mode
                  const inhMode = inherited.deterministic[dm.id]?.mode ?? dm.default_mode
                  const sharedInhMode =
                    sharedInherited.deterministic[dm.id]?.mode ?? dm.default_mode
                  const enabled = mode !== 'off'
                  return (
                    <div
                      key={`pal-det-${dm.id}`}
                      className="flex items-center justify-between gap-2 rounded-lg border border-line bg-bg/50 px-3 py-2 text-xs"
                    >
                      <button
                        type="button"
                        onClick={() => setSelected({ kind: 'deterministic', id: dm.id })}
                        className="min-w-0 flex-1 text-left hover:text-accent"
                      >
                        <div className="truncate font-medium text-fg">{dm.label}</div>
                        <div className="text-[10px] text-subtle">
                          Deterministic Gate · {detModeLabel(mode)}
                        </div>
                      </button>
                      <button
                        type="button"
                        role="switch"
                        aria-checked={enabled}
                        aria-label={`Toggle ${dm.label}`}
                        disabled={!owner}
                        onClick={() => {
                          if (enabled) {
                            onRememberDetMode(dm.id, mode)
                            onDeterministicChange(dm.id, {
                              mode: collapseIfShared('off', inhMode, sharedInhMode),
                            })
                            return
                          }
                          const remembered = lastDetModes[dm.id]
                          const targetMode: DeterministicGateMode =
                            remembered && remembered !== 'off'
                              ? remembered
                              : sharedInhMode !== 'off'
                                ? sharedInhMode
                                : inhMode !== 'off'
                                  ? inhMode
                                  : dm.default_mode !== 'off'
                                    ? dm.default_mode
                                    : 'warn'
                          onDeterministicChange(dm.id, {
                            mode: collapseIfShared(targetMode, inhMode, sharedInhMode),
                          })
                        }}
                        className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:opacity-50 ${
                          enabled ? 'border-accent bg-accent' : 'border-line bg-panel'
                        }`}
                      >
                        <span
                          className={`inline-block size-3.5 rounded-full bg-white transition-transform ${
                            enabled ? 'translate-x-4' : 'translate-x-0.5'
                          }`}
                        />
                      </button>
                    </div>
                  )
                })}

            {(paletteCat === 'all' || paletteCat === 'llm') &&
              data.catalog
                .filter(
                  (m) =>
                    !qLower ||
                    m.label.toLowerCase().includes(qLower) ||
                    m.id.toLowerCase().includes(qLower) ||
                    m.tier.toLowerCase().includes(qLower),
                )
                .map((meta) => {
                  const { runs, gatedOff } = checkRunsUnder(eff, meta.id, meta.expanded)
                  const enabled = eff.checks[meta.id]?.enabled ?? true
                  const inhEnabled = inherited.checks[meta.id]?.enabled ?? true
                  const sharedInhEnabled = sharedInherited.checks[meta.id]?.enabled ?? true
                  const expandedLocked = Boolean(meta.expanded) && !eff.expanded_checks
                  return (
                    <div
                      key={`pal-chk-${meta.id}`}
                      className="flex items-center justify-between gap-2 rounded-lg border border-line bg-bg/50 px-3 py-2 text-xs"
                    >
                      <button
                        type="button"
                        onClick={() => setSelected({ kind: 'check', id: meta.id })}
                        className="min-w-0 flex-1 text-left hover:text-accent"
                      >
                        <div className="truncate font-medium text-fg">{meta.label}</div>
                        <div className="text-[10px] text-subtle">
                          {meta.expanded ? 'Expanded' : 'Baseline'}
                          {tierLabel(meta.tier) ? ` · ${tierLabel(meta.tier)}` : ''}
                          {expandedLocked
                            ? ' · requires expanded opt-in'
                            : gatedOff
                              ? ' · gated off'
                              : ''}
                        </div>
                      </button>
                      <button
                        type="button"
                        role="switch"
                        aria-checked={runs}
                        aria-label={`Toggle ${meta.label}`}
                        title={
                          expandedLocked
                            ? 'Enable Expanded quality checks above before toggling individual expanded checks'
                            : undefined
                        }
                        disabled={!owner || expandedLocked}
                        onClick={() => {
                          const next = !enabled
                          onCheckChange(meta.id, {
                            enabled: collapseIfShared(next, inhEnabled, sharedInhEnabled),
                          })
                        }}
                        className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:opacity-50 ${
                          runs ? 'border-accent bg-accent' : 'border-line bg-panel'
                        }`}
                      >
                        <span
                          className={`inline-block size-3.5 rounded-full bg-white transition-transform ${
                            runs ? 'translate-x-4' : 'translate-x-0.5'
                          }`}
                        />
                      </button>
                    </div>
                  )
                })}

            {(paletteCat === 'all' || paletteCat === 'council') && councilTooFewFamilies && (
              <CouncilFamiliesWarning count={activeFamilies.length} className="col-span-full" />
            )}
            {(paletteCat === 'all' || paletteCat === 'council') &&
              COUNCIL_FAMILIES.filter((f) => !qLower || f.includes(qLower)).map((fam) => {
                const active = activeFamilies.includes(fam)
                return (
                  <div
                    key={`pal-fam-${fam}`}
                    className="flex items-center justify-between gap-2 rounded-lg border border-line bg-bg/50 px-3 py-2 text-xs"
                  >
                    <button
                      type="button"
                      onClick={() => setSelected({ kind: 'council' })}
                      className="min-w-0 flex-1 text-left hover:text-accent"
                    >
                      <div className="font-medium capitalize text-fg">{fam} reviewer</div>
                      <div className="text-[10px] text-subtle">Multi-Model Council family</div>
                    </button>
                    <button
                      type="button"
                      role="switch"
                      aria-checked={active}
                      aria-label={`Toggle ${fam} council family`}
                      disabled={!owner}
                      onClick={() => toggleFamily(fam)}
                      className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:opacity-50 ${
                        active ? 'border-accent bg-accent' : 'border-line bg-panel'
                      }`}
                    >
                      <span
                        className={`inline-block size-3.5 rounded-full bg-white transition-transform ${
                          active ? 'translate-x-4' : 'translate-x-0.5'
                        }`}
                      />
                    </button>
                  </div>
                )
              })}
          </div>
        </section>
      )}

      {/* Main Stack: Full-Width Interactive Flow Canvas + Full-Width Block Inspector */}
      <div className="space-y-4">
        {/* Interactive SVG Flow Canvas */}
        <section
          aria-label="Visual quality pipeline canvas"
          className="rounded-xl border border-line bg-panel p-4"
        >
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="text-sm font-semibold text-fg">Interactive Pipeline Flow</h3>
              <p className="text-[11px] text-muted">
                Click any stage or block to inspect and edit live overrides. Parallel stages fan out
                automatically and merge into the aggregator and review loop.
              </p>
            </div>
            <span className="text-[11px] text-subtle">Scroll canvas horizontally →</span>
          </div>

          {/* Quick Stage Jump Rail */}
          <div className="mb-3 flex flex-wrap items-center gap-1.5">
            {(
              [
                { node: { kind: 'pre_task_stage' } as SelectedNode, label: '1. Pre-Task' },
                { node: { kind: 'agent_work' } as SelectedNode, label: '2. Blind Agent' },
                {
                  node: { kind: 'deterministic_stage' } as SelectedNode,
                  label: '3. Deterministic',
                },
                { node: { kind: 'llm_stage' } as SelectedNode, label: '4. LLM Panel' },
                { node: { kind: 'aggregator_loop' } as SelectedNode, label: '5. Loop & Cap' },
                { node: { kind: 'council' } as SelectedNode, label: '6. Council' },
              ] as const
            ).map((s) => {
              const active =
                isSelected(s.node) ||
                (s.node.kind === 'pre_task_stage' &&
                  (selected.kind === 'pre_task' ||
                    selected.kind === 'custom_pre_task' ||
                    selected.kind === 'inherited_custom_pre_task')) ||
                (s.node.kind === 'deterministic_stage' && selected.kind === 'deterministic') ||
                (s.node.kind === 'llm_stage' && selected.kind === 'check')
              return (
                <button
                  key={s.label}
                  type="button"
                  onClick={() => setSelected(s.node)}
                  className={`rounded-md border px-2 py-1 text-[11px] font-medium transition-colors ${
                    active
                      ? 'border-accent bg-accent-soft text-accent'
                      : 'border-line bg-bg/60 text-muted hover:border-accent/50 hover:text-fg'
                  }`}
                >
                  {s.label}
                </button>
              )
            })}
          </div>

          <div
            className="overflow-x-auto rounded-lg border border-line/70 bg-bg/40 p-4"
            style={{
              backgroundImage:
                'radial-gradient(circle, color-mix(in srgb, var(--color-line) 70%, transparent) 1px, transparent 1px)',
              backgroundSize: '18px 18px',
            }}
          >
            <div className="inline-flex min-w-max flex-col gap-3">
              {/* Main Horizontal Stage Flow */}
              <div className="flex items-stretch">
                {/* Stage 1: Pre-Task Prep */}
                <div
                  className={`flex w-52 shrink-0 flex-col rounded-xl border bg-panel p-3 shadow-xs transition-colors ${
                    isSelected({ kind: 'pre_task_stage' }) ||
                    selected.kind === 'pre_task' ||
                    selected.kind === 'custom_pre_task' ||
                    selected.kind === 'inherited_custom_pre_task'
                      ? 'border-accent ring-1 ring-accent/40'
                      : 'border-line hover:border-accent/50'
                  }`}
                >
                  <button
                    type="button"
                    onClick={() => setSelected({ kind: 'pre_task_stage' })}
                    className="mb-2 flex items-center justify-between gap-1.5 rounded text-left focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
                  >
                    <span className="flex items-center gap-1.5 text-xs font-semibold text-fg">
                      <Wrench className="size-3.5 text-accent" />
                      1. Pre-Task Prep
                    </span>
                    <Badge>
                      {activePreTaskCount}/{totalPreTaskCount}
                    </Badge>
                  </button>
                  <div className="flex-1 space-y-1.5">
                    {builtInPreTask.map((blk) => {
                      const sel = isSelected({ kind: 'pre_task', id: blk.id })
                      return (
                        <button
                          key={blk.id}
                          type="button"
                          onClick={() => setSelected({ kind: 'pre_task', id: blk.id })}
                          className={`flex w-full items-center justify-between gap-1.5 rounded-lg border px-2 py-1 text-left text-[11px] transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none ${
                            sel
                              ? 'border-accent bg-accent-soft text-fg'
                              : blk.enabled
                                ? 'border-line bg-bg/70 text-fg hover:border-accent/50'
                                : 'border-dashed border-line bg-bg/30 text-subtle'
                          }`}
                        >
                          <span className="truncate font-medium">{blk.label || blk.id}</span>
                          <span className="shrink-0 text-[10px]">
                            {!blk.enabled ? 'Off' : blk.blocking ? 'Block' : 'On'}
                          </span>
                        </button>
                      )
                    })}
                    {inheritedCustomPreTask.map((cmd, idx) => {
                      const sel = isSelected({ kind: 'inherited_custom_pre_task', id: cmd.id })
                      return (
                        <button
                          key={`inh-custom-${cmd.id}-${idx}`}
                          type="button"
                          onClick={() =>
                            setSelected({ kind: 'inherited_custom_pre_task', id: cmd.id })
                          }
                          className={`flex w-full items-center justify-between gap-1.5 rounded-lg border px-2 py-1 text-left text-[11px] transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none ${
                            sel
                              ? 'border-accent bg-accent-soft text-fg'
                              : cmd.enabled
                                ? 'border-line bg-bg/70 text-fg hover:border-accent/50'
                                : 'border-dashed border-line bg-bg/30 text-subtle'
                          }`}
                        >
                          <span className="truncate font-medium">{cmd.label || cmd.id}</span>
                          <span className="shrink-0 text-[10px]">
                            {!cmd.enabled ? 'Off' : cmd.blocking ? 'Block' : 'On'}
                          </span>
                        </button>
                      )
                    })}
                    {localCustomPreTask.map((cmd, idx) => {
                      const sel = isSelected({ kind: 'custom_pre_task', index: idx })
                      return (
                        <button
                          key={`local-custom-${idx}`}
                          type="button"
                          onClick={() => setSelected({ kind: 'custom_pre_task', index: idx })}
                          className={`flex w-full items-center justify-between gap-1.5 rounded-lg border px-2 py-1 text-left text-[11px] transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none ${
                            sel
                              ? 'border-accent bg-accent-soft text-fg'
                              : cmd.enabled
                                ? 'border-line bg-bg/70 text-fg hover:border-accent/50'
                                : 'border-dashed border-line bg-bg/30 text-subtle'
                          }`}
                        >
                          <span className="truncate font-medium">
                            {cmd.label || cmd.id || `Custom step ${idx + 1}`}
                          </span>
                          <span className="shrink-0 text-[10px]">
                            {!cmd.enabled ? 'Off' : cmd.blocking ? 'Block' : 'On'}
                          </span>
                        </button>
                      )
                    })}
                  </div>
                  {owner && (
                    <button
                      type="button"
                      onClick={() => {
                        const { index } = onAddCustomPreTask()
                        setSelected({ kind: 'custom_pre_task', index })
                      }}
                      className="mt-2 inline-flex items-center justify-center gap-1 rounded-lg border border-dashed border-line px-2 py-1 text-[11px] text-muted hover:border-accent hover:text-accent"
                    >
                      <Plus className="size-3" />
                      Add custom step
                    </button>
                  )}
                </div>

                <StageConnector
                  branches={Math.max(2, activePreTaskCount)}
                  active={activePreTaskCount > 0}
                  mode="merge"
                  label="prep"
                />

                {/* Stage 2: Blind Main Thread Agent */}
                <button
                  type="button"
                  onClick={() => setSelected({ kind: 'agent_work' })}
                  className={`flex w-44 shrink-0 flex-col justify-between rounded-xl border bg-panel p-3 text-left shadow-xs transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none ${
                    isSelected({ kind: 'agent_work' })
                      ? 'border-accent ring-1 ring-accent/40'
                      : 'border-line hover:border-accent/50'
                  }`}
                >
                  <div>
                    <div className="mb-1.5 flex items-center gap-1.5 text-xs font-semibold text-fg">
                      <Bot className="size-3.5 text-accent" />
                      2. Agent Work
                    </div>
                    <div className="inline-flex items-center gap-1 rounded-md border border-line bg-bg/60 px-2 py-0.5 text-[10px] font-medium text-muted">
                      <EyeOff className="size-3" />
                      Blind boundary
                    </div>
                    <p className="mt-2 text-[11px] leading-snug text-muted">
                      Main thread owns the task end-to-end without seeing downstream reviewers until{' '}
                      <code className="font-mono text-fg">wp ship</code>.
                    </p>
                  </div>
                  <div className="mt-3 rounded-md bg-bg/60 px-2 py-1 text-[10px] text-subtle">
                    Trigger: <span className="font-mono text-fg">wp ship</span>
                  </div>
                </button>

                <StageConnector
                  branches={(data.deterministic_catalog ?? []).length}
                  active={detSummary.block + detSummary.warn > 0}
                  mode="fan"
                  label="gates"
                />

                {/* Stage 3: Deterministic Pre-Ship Gates (Parallel Fan-Out) */}
                <div
                  className={`flex w-52 shrink-0 flex-col rounded-xl border bg-panel p-3 shadow-xs transition-colors ${
                    isSelected({ kind: 'deterministic_stage' }) || selected.kind === 'deterministic'
                      ? 'border-accent ring-1 ring-accent/40'
                      : 'border-line hover:border-accent/50'
                  }`}
                >
                  <button
                    type="button"
                    onClick={() => setSelected({ kind: 'deterministic_stage' })}
                    className="mb-2 flex items-center justify-between gap-1.5 rounded text-left focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
                  >
                    <span className="flex items-center gap-1.5 text-xs font-semibold text-fg">
                      <Shield className="size-3.5 text-accent" />
                      3. Deterministic
                    </span>
                    <Badge>0-token</Badge>
                  </button>
                  <div className="flex-1 space-y-1.5">
                    {(data.deterministic_catalog ?? []).map((dm) => {
                      const mode = eff.deterministic[dm.id]?.mode ?? dm.default_mode
                      const sel = isSelected({ kind: 'deterministic', id: dm.id })
                      const modeBadge =
                        mode === 'block'
                          ? 'text-rose-500'
                          : mode === 'warn'
                            ? 'text-amber-500'
                            : 'text-subtle'
                      return (
                        <button
                          key={dm.id}
                          type="button"
                          onClick={() => setSelected({ kind: 'deterministic', id: dm.id })}
                          className={`flex w-full items-center justify-between gap-1.5 rounded-lg border px-2 py-1 text-left text-[11px] transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none ${
                            sel
                              ? 'border-accent bg-accent-soft text-fg'
                              : mode === 'off'
                                ? 'border-dashed border-line bg-bg/30 text-subtle'
                                : 'border-line bg-bg/70 text-fg hover:border-accent/50'
                          }`}
                        >
                          <span className="truncate font-medium">{dm.label}</span>
                          <span className={`shrink-0 text-[10px] font-semibold ${modeBadge}`}>
                            {detModeLabel(mode)}
                          </span>
                        </button>
                      )
                    })}
                  </div>
                </div>

                <StageConnector
                  branches={Math.min(5, Math.max(2, activeChecks.length))}
                  active={activeChecks.length > 0}
                  mode="fan"
                  label="parallel"
                />

                {/* Stage 4: Tiered LLM Panel (Parallel Fan-Out) */}
                <div
                  className={`flex w-60 shrink-0 flex-col rounded-xl border bg-panel p-3 shadow-xs transition-colors ${
                    isSelected({ kind: 'llm_stage' }) || selected.kind === 'check'
                      ? 'border-accent ring-1 ring-accent/40'
                      : 'border-line hover:border-accent/50'
                  }`}
                >
                  <div className="mb-2 flex items-center justify-between gap-1.5">
                    <button
                      type="button"
                      onClick={() => setSelected({ kind: 'llm_stage' })}
                      className="flex items-center gap-1.5 rounded text-left text-xs font-semibold text-fg focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
                    >
                      <Sparkles className="size-3.5 text-accent" />
                      4. LLM Panel
                    </button>
                    <Badge>
                      {activeChecks.length}/{data.catalog.length}
                    </Badge>
                  </div>
                  <div className="mb-2 flex items-center justify-between rounded-lg border border-line bg-bg/60 px-2 py-1 text-[11px]">
                    <span className="text-muted">Expanded ({expandedCheckCount} checks)</span>
                    <button
                      type="button"
                      role="switch"
                      aria-checked={eff.expanded_checks}
                      aria-label="Toggle expanded checks on canvas"
                      disabled={!owner}
                      onClick={() => {
                        const next = !eff.expanded_checks
                        onExpandedChange(
                          collapseIfShared(
                            next,
                            inherited.expanded_checks,
                            sharedInherited.expanded_checks,
                          ),
                        )
                      }}
                      className={`relative inline-flex h-4 w-8 shrink-0 items-center rounded-full border transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:opacity-50 ${
                        eff.expanded_checks ? 'border-accent bg-accent' : 'border-line bg-panel'
                      }`}
                    >
                      <span
                        className={`inline-block size-3 rounded-full bg-white transition-transform ${
                          eff.expanded_checks ? 'translate-x-4' : 'translate-x-0.5'
                        }`}
                      />
                    </button>
                  </div>
                  <div className="grid max-h-44 grid-cols-2 gap-1 overflow-y-auto pr-0.5">
                    {data.catalog.map((meta) => {
                      const { runs, gatedOff } = checkRunsUnder(eff, meta.id, meta.expanded)
                      const sel = isSelected({ kind: 'check', id: meta.id })
                      return (
                        <button
                          key={meta.id}
                          type="button"
                          onClick={() => setSelected({ kind: 'check', id: meta.id })}
                          title={`${meta.label} (${eff.checks[meta.id]?.model || meta.default_model}${gatedOff ? ', gated off' : ''})`}
                          className={`truncate rounded-md border px-1.5 py-1 text-left text-[10px] font-medium transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none ${
                            sel
                              ? 'border-accent bg-accent-soft text-fg'
                              : runs
                                ? 'border-line bg-bg/70 text-fg hover:border-accent/50'
                                : 'border-dashed border-line bg-bg/20 text-subtle line-through'
                          }`}
                        >
                          {meta.id}
                        </button>
                      )
                    })}
                  </div>
                </div>

                <StageConnector
                  branches={Math.min(5, Math.max(2, activeChecks.length))}
                  active={activeChecks.length > 0}
                  mode="merge"
                  label="fan-in"
                />

                {/* Stage 5: Aggregator & Review Loop */}
                <button
                  type="button"
                  onClick={() => setSelected({ kind: 'aggregator_loop' })}
                  className={`flex w-48 shrink-0 flex-col justify-between rounded-xl border bg-panel p-3 text-left shadow-xs transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none ${
                    isSelected({ kind: 'aggregator_loop' })
                      ? 'border-accent ring-1 ring-accent/40'
                      : 'border-line hover:border-accent/50'
                  }`}
                >
                  <div>
                    <div className="mb-2 flex items-center gap-1.5 text-xs font-semibold text-fg">
                      <GitMerge className="size-3.5 text-accent" />
                      5. Aggregate &amp; Loop
                    </div>
                    <div className="space-y-1 text-[11px]">
                      <div className="flex justify-between">
                        <span className="text-muted">Findings cap</span>
                        <span className="font-mono text-fg">≤ {eff.aggregator.max_findings}</span>
                      </div>
                      <div className="flex justify-between">
                        <span className="text-muted">Max rounds</span>
                        <span className="font-mono text-fg">{eff.loop.max_rounds}</span>
                      </div>
                      <div className="flex justify-between">
                        <span className="text-muted">Yield floor</span>
                        <span className="font-mono text-fg">{eff.loop.yield_floor.toFixed(2)}</span>
                      </div>
                      <div className="flex justify-between">
                        <span className="text-muted">Probes</span>
                        <span className="font-mono text-fg">
                          {eff.loop.disable_probes ? 'Off' : 'On'}
                        </span>
                      </div>
                    </div>
                  </div>
                  <div className="mt-2 inline-flex items-center gap-1 text-[10px] text-accent">
                    <RefreshCw className="size-3" />
                    Dedupe + consensus rank
                  </div>
                </button>

                <StageConnector
                  branches={Math.max(2, eff.multi_model.families.length)}
                  maxBranches={COUNCIL_FAMILIES.length}
                  active={eff.multi_model.enabled}
                  dashed={!eff.multi_model.enabled}
                  mode="fan"
                  label={eff.multi_model.enabled ? 'council' : 'bypass'}
                />

                {/* Stage 6: Multi-Model Council */}
                <div
                  className={`flex w-52 shrink-0 flex-col justify-between rounded-xl border bg-panel p-3 shadow-xs transition-colors ${
                    isSelected({ kind: 'council' })
                      ? 'border-accent ring-1 ring-accent/40'
                      : eff.multi_model.enabled
                        ? 'border-line hover:border-accent/50'
                        : 'border-dashed border-line/80 opacity-85 hover:border-accent/50'
                  }`}
                >
                  <div>
                    <div className="mb-2 flex items-center justify-between gap-1.5">
                      <button
                        type="button"
                        onClick={() => setSelected({ kind: 'council' })}
                        className="flex items-center gap-1.5 rounded text-left text-xs font-semibold text-fg focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
                      >
                        <Users className="size-3.5 text-accent" />
                        6. Council
                      </button>
                      <button
                        type="button"
                        role="switch"
                        aria-checked={eff.multi_model.enabled}
                        aria-label="Toggle multi-model council on canvas"
                        disabled={!owner}
                        onClick={() => {
                          const next = !eff.multi_model.enabled
                          onMultiModelChange({
                            enabled: collapseIfShared(
                              next,
                              inherited.multi_model.enabled,
                              sharedInherited.multi_model.enabled,
                            ),
                          })
                        }}
                        className={`relative inline-flex h-4 w-8 shrink-0 items-center rounded-full border transition-colors focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:opacity-50 ${
                          eff.multi_model.enabled
                            ? 'border-accent bg-accent'
                            : 'border-line bg-panel'
                        }`}
                      >
                        <span
                          className={`inline-block size-3 rounded-full bg-white transition-transform ${
                            eff.multi_model.enabled ? 'translate-x-4' : 'translate-x-0.5'
                          }`}
                        />
                      </button>
                    </div>
                    <button
                      type="button"
                      onClick={() => setSelected({ kind: 'council' })}
                      className="w-full space-y-1.5 rounded text-left focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
                    >
                      <div className="flex flex-wrap gap-1">
                        {activeFamilies.map((fam, idx) => (
                          <span
                            key={fam}
                            className="inline-flex items-center gap-1 rounded border border-line bg-bg/70 px-1.5 py-0.5 text-[10px] font-medium text-fg"
                          >
                            <span className="text-subtle">{idx + 1}.</span>
                            {fam}
                          </span>
                        ))}
                      </div>
                      <div className="text-[10px] text-muted">
                        Stakes: {activeStakes.join(', ') || 'none'} ·{' '}
                        {eff.multi_model.first_round_only ? 'Round 1' : 'All rounds'}
                      </div>
                    </button>
                  </div>
                  <div className="mt-2 flex items-center justify-between text-[10px] text-subtle">
                    <span>Max {eff.multi_model.max_concurrent_gateway} gw</span>
                    <span>{eff.multi_model.report_openllms ? 'OpenLLMs ✓' : 'Feedback off'}</span>
                  </div>
                </div>

                <StageConnector
                  branches={Math.max(2, eff.multi_model.families.length)}
                  maxBranches={COUNCIL_FAMILIES.length}
                  active
                  mode="merge"
                  label="ship"
                />

                {/* Terminal Node: Ship Ready */}
                <div className="flex w-32 shrink-0 flex-col items-center justify-center rounded-xl border border-emerald-500/40 bg-emerald-500/10 p-3 text-center">
                  <CheckCircle2 className="mb-1.5 size-5 text-emerald-500" />
                  <div className="text-xs font-semibold text-fg">Ship PR</div>
                  <div className="mt-1 text-[10px] text-muted">
                    Open / update PR &amp; telemetry
                  </div>
                </div>
              </div>

              {/* SVG Feedback Revision Loop Arc (Stage 5 Aggregate & Loop -> Stage 2 Agent Work) */}
              {eff.loop.max_rounds > 1 && (
                <div className="flex items-center" aria-hidden="true">
                  <svg viewBox="0 0 1600 34" className="h-8 w-full overflow-visible">
                    <path
                      d="M 1088 2 C 1088 28, 336 28, 336 2"
                      fill="none"
                      stroke="var(--color-accent)"
                      strokeOpacity="0.6"
                      strokeWidth="1.75"
                      strokeDasharray="5 4"
                    />
                    <polygon
                      points="336,2 331,10 341,10"
                      fill="var(--color-accent)"
                      fillOpacity="0.8"
                    />
                    <rect
                      x="592"
                      y="13"
                      width="240"
                      height="18"
                      rx="9"
                      fill="var(--color-panel)"
                      stroke="var(--color-line)"
                    />
                    <text
                      x="712"
                      y="25"
                      textAnchor="middle"
                      fontSize="10"
                      fill="var(--color-muted)"
                    >
                      Revision loop: up to {eff.loop.max_rounds} rounds (yield ≥{' '}
                      {eff.loop.yield_floor.toFixed(2)})
                    </text>
                  </svg>
                </div>
              )}
            </div>
          </div>
        </section>

        {/* Block Inspector */}
        <aside aria-label="Block inspector" className="rounded-xl border border-line bg-panel p-4">
          <InspectorBody
            selected={selected}
            setSelected={setSelected}
            data={data}
            repo={repo}
            eff={eff}
            inherited={inherited}
            sharedInherited={sharedInherited}
            inheritedCustomPreTask={inheritedCustomPreTask}
            owner={owner}
            overrides={overrides}
            uiGlobsText={uiGlobsText}
            activeFamilies={activeFamilies}
            activeStakes={activeStakes}
            dragFamilyIdx={dragFamilyIdx}
            setDragFamilyIdx={setDragFamilyIdx}
            dragCustomIdx={dragCustomIdx}
            setDragCustomIdx={setDragCustomIdx}
            moveFamily={moveFamily}
            toggleFamily={toggleFamily}
            onExpandedChange={onExpandedChange}
            onCheckChange={onCheckChange}
            onDeterministicChange={onDeterministicChange}
            onUiGlobsTextChange={onUiGlobsTextChange}
            onLoopChange={onLoopChange}
            onMaxFindingsChange={onMaxFindingsChange}
            onMultiModelChange={onMultiModelChange}
            onPreTaskChange={onPreTaskChange}
            onAddCustomPreTask={onAddCustomPreTask}
            onUpdateCustomPreTask={onUpdateCustomPreTask}
            onRemoveCustomPreTask={onRemoveCustomPreTask}
            onReorderCustomPreTask={onReorderCustomPreTask}
          />
        </aside>
      </div>
    </div>
  )
}

interface InspectorProps extends Omit<
  Props,
  'isDirty' | 'onOpenSimulator' | 'lastDetModes' | 'onRememberDetMode'
> {
  selected: SelectedNode
  setSelected: (n: SelectedNode) => void
  eff: ReturnType<typeof previewEffectiveConfig>
  inherited: ReturnType<typeof resolveInheritedConfig>
  sharedInherited: ReturnType<typeof resolveSharedInheritedConfig>
  inheritedCustomPreTask: PipelineCustomPreTaskCommand[]
  activeFamilies: string[]
  activeStakes: string[]
  dragFamilyIdx: number | null
  setDragFamilyIdx: (i: number | null) => void
  dragCustomIdx: number | null
  setDragCustomIdx: (i: number | null) => void
  moveFamily: (from: number, to: number) => void
  toggleFamily: (fam: string) => void
}

function InspectorBody({
  selected,
  setSelected,
  data,
  repo,
  eff,
  inherited,
  sharedInherited,
  inheritedCustomPreTask,
  owner,
  overrides,
  uiGlobsText,
  activeFamilies,
  activeStakes,
  dragFamilyIdx,
  setDragFamilyIdx,
  dragCustomIdx,
  setDragCustomIdx,
  moveFamily,
  toggleFamily,
  onExpandedChange,
  onCheckChange,
  onDeterministicChange,
  onUiGlobsTextChange,
  onLoopChange,
  onMaxFindingsChange,
  onMultiModelChange,
  onPreTaskChange,
  onAddCustomPreTask,
  onUpdateCustomPreTask,
  onRemoveCustomPreTask,
  onReorderCustomPreTask,
}: InspectorProps) {
  if (selected.kind === 'check') {
    const meta = data.catalog.find((m) => m.id === selected.id)
    if (!meta) return null
    const inhChk = inherited.checks[meta.id]
    const ov = overrides.checks?.[meta.id]
    const prov = data.provenance.checks[meta.id] ?? 'system'
    const { runs, gatedOff } = checkRunsUnder(eff, meta.id, meta.expanded)
    return (
      <div className="space-y-3">
        <div className="flex items-start justify-between gap-2">
          <div>
            <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
              LLM Check Inspector
            </div>
            <h4 className="text-sm font-semibold text-fg">{meta.label}</h4>
          </div>
          <Badge>{runs ? 'Runs' : gatedOff ? 'Gated off' : 'Off'}</Badge>
        </div>
        <p className="text-xs text-muted">{meta.description}</p>
        <div className="flex flex-wrap gap-1.5 text-[11px]">
          <Badge>{sourceLabel(prov)}</Badge>
          {meta.expanded && <Badge>Expanded</Badge>}
          {tierLabel(meta.tier) && <Badge>{tierLabel(meta.tier)}</Badge>}
          <Badge>{meta.every_round ? 'Every round' : 'First round only'}</Badge>
          {meta.human_only && <Badge>Human tasks only</Badge>}
          {meta.diff_types && meta.diff_types.length > 0 && (
            <Badge>Diffs: {meta.diff_types.join(', ')}</Badge>
          )}
        </div>
        {gatedOff && (
          <div className="rounded-lg border border-amber-500/40 bg-amber-500/10 p-2.5 text-[11px] text-fg">
            This expanded check is enabled, but <strong>Expanded quality checks</strong> are
            currently Off for this scope.
            {owner && (
              <button
                type="button"
                className="ml-1.5 font-medium text-accent underline"
                onClick={() =>
                  onExpandedChange(
                    collapseIfShared(
                      true,
                      inherited.expanded_checks,
                      sharedInherited.expanded_checks,
                    ),
                  )
                }
              >
                Opt in now
              </button>
            )}
          </div>
        )}
        <div className="space-y-2.5 pt-1">
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Enabled override</label>
            <Select
              aria-label={`Inspector ${meta.label} enabled`}
              disabled={!owner}
              value={triState(ov?.enabled)}
              onChange={(e) =>
                onCheckChange(meta.id, {
                  enabled: e.target.value === '' ? undefined : e.target.value === 'on',
                })
              }
            >
              <option value="">Inherit ({inhChk?.enabled === false ? 'Off' : 'On'})</option>
              <option value="on">On</option>
              <option value="off">Off</option>
            </Select>
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Model override</label>
            <Input
              aria-label={`Inspector ${meta.label} model`}
              disabled={!owner}
              value={ov?.model ?? ''}
              maxLength={80}
              placeholder={`Inherit (${inhChk?.model || meta.default_model})`}
              onChange={(e) => onCheckChange(meta.id, { model: e.target.value })}
            />
          </div>
          {(meta.tier === 'two_stage' || meta.tier === 'propose_judge') && (
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">Stage-2 judge model</label>
              <Input
                aria-label={`Inspector ${meta.label} judge model`}
                disabled={!owner}
                value={ov?.judge_model ?? ''}
                maxLength={80}
                placeholder={`Inherit (${inhChk?.judge_model || meta.default_judge_model || 'sonnet'})`}
                onChange={(e) => onCheckChange(meta.id, { judge_model: e.target.value })}
              />
            </div>
          )}
        </div>
      </div>
    )
  }

  if (selected.kind === 'deterministic') {
    const dm = (data.deterministic_catalog ?? []).find((d) => d.id === selected.id)
    if (!dm) return null
    const effDet = eff.deterministic[dm.id]
    const inhDet = inherited.deterministic[dm.id]
    const ov = overrides.deterministic?.[dm.id]
    const prov = data.provenance.deterministic?.[dm.id] ?? 'system'
    return (
      <div className="space-y-3">
        <div className="flex items-start justify-between gap-2">
          <div>
            <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
              Deterministic Gate Inspector
            </div>
            <h4 className="text-sm font-semibold text-fg">{dm.label}</h4>
          </div>
          <Badge>{detModeLabel(effDet?.mode ?? dm.default_mode)}</Badge>
        </div>
        <p className="text-xs text-muted">{dm.description}</p>
        <Badge>{sourceLabel(prov)}</Badge>
        <div className="space-y-2.5 pt-1">
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Gate mode</label>
            <Select
              aria-label={`Inspector ${dm.label} mode`}
              disabled={!owner}
              value={ov?.mode ?? ''}
              onChange={(e) =>
                onDeterministicChange(dm.id, {
                  mode:
                    e.target.value === '' ? undefined : (e.target.value as DeterministicGateMode),
                })
              }
            >
              <option value="">Inherit ({detModeLabel(inhDet?.mode ?? dm.default_mode)})</option>
              <option value="off">Off</option>
              <option value="warn">Warn</option>
              <option value="block">Block</option>
            </Select>
          </div>
          {dm.id === 'ui_screenshots' && (
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">
                Custom UI path globs (comma-separated)
              </label>
              <Input
                aria-label="Inspector UI screenshot custom path globs"
                disabled={!owner}
                value={uiGlobsText}
                placeholder={
                  inhDet?.ui_globs?.length
                    ? `Inherit (${inhDet.ui_globs.join(', ')})`
                    : 'e.g. web/src/**/*.tsx, app/**/*.vue'
                }
                onChange={(e) => onUiGlobsTextChange(e.target.value)}
              />
            </div>
          )}
        </div>
      </div>
    )
  }

  if (selected.kind === 'pre_task') {
    const meta = (data.pre_task_catalog ?? []).find((m) => m.id === selected.id)
    if (!meta) return null
    const effBlk = eff.pre_task.find((b) => b.id === meta.id)
    const inhBlk = inherited.pre_task.find((b) => b.id === meta.id)
    const ov = overrides.pre_task?.[meta.id]
    const prov = data.provenance.pre_task?.[meta.id] ?? 'system'
    return (
      <div className="space-y-3">
        <div className="flex items-start justify-between gap-2">
          <div>
            <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
              Pre-Task Step Inspector
            </div>
            <h4 className="text-sm font-semibold text-fg">{meta.label}</h4>
          </div>
          <Badge>{effBlk?.enabled ? (effBlk.blocking ? 'Blocking' : 'On') : 'Off'}</Badge>
        </div>
        <p className="text-xs text-muted">{meta.description}</p>
        <div className="flex flex-wrap gap-1.5">
          <Badge>{sourceLabel(prov)}</Badge>
          <Badge>Phase: {meta.default_phase}</Badge>
        </div>
        <div className="space-y-2.5 pt-1">
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Enabled</label>
            <Select
              aria-label={`Inspector ${meta.label} enabled`}
              disabled={!owner}
              value={triState(ov?.enabled)}
              onChange={(e) =>
                onPreTaskChange(meta.id, {
                  enabled: e.target.value === '' ? undefined : e.target.value === 'on',
                })
              }
            >
              <option value="">
                Inherit ({(inhBlk?.enabled ?? meta.default_enabled) ? 'On' : 'Off'})
              </option>
              <option value="on">On</option>
              <option value="off">Off</option>
            </Select>
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">On failure</label>
            <Select
              aria-label={`Inspector ${meta.label} blocking`}
              disabled={!owner}
              value={triState(ov?.blocking)}
              onChange={(e) =>
                onPreTaskChange(meta.id, {
                  blocking: e.target.value === '' ? undefined : e.target.value === 'on',
                })
              }
            >
              <option value="">Inherit ({inhBlk?.blocking ? 'Blocking' : 'Advisory'})</option>
              <option value="off">Advisory (fail-open)</option>
              <option value="on">Blocking (hold launch)</option>
            </Select>
          </div>
          {meta.id === 'prep_refresh' && (
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">Stale limit (hours)</label>
              <Input
                type="number"
                min={1}
                max={720}
                aria-label="Inspector Task Prep Refresh stale hours"
                disabled={!owner}
                value={ov?.stale_hours ?? ''}
                placeholder={`Inherit (${inhBlk?.stale_hours ?? meta.default_stale_hours ?? 24}h)`}
                onChange={(e) =>
                  onPreTaskChange(meta.id, {
                    stale_hours: e.target.value === '' ? undefined : Number(e.target.value),
                  })
                }
              />
            </div>
          )}
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Timeout (seconds)</label>
            <Input
              type="number"
              min={5}
              max={600}
              aria-label={`Inspector ${meta.label} timeout`}
              disabled={!owner}
              value={ov?.timeout_sec ?? ''}
              placeholder={`Inherit (${inhBlk?.timeout_sec ?? meta.default_timeout_sec}s)`}
              onChange={(e) =>
                onPreTaskChange(meta.id, {
                  timeout_sec: e.target.value === '' ? undefined : Number(e.target.value),
                })
              }
            />
          </div>
        </div>
      </div>
    )
  }

  if (selected.kind === 'inherited_custom_pre_task') {
    const cmd = inheritedCustomPreTask.find((c) => c.id === selected.id)
    if (!cmd) return null
    return (
      <div className="space-y-2 text-xs text-muted">
        <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
          Inherited Project Custom Step
        </div>
        <div className="text-sm font-semibold text-fg">{cmd.label || cmd.id}</div>
        <p>
          This custom pre-task command (<code className="font-mono text-fg">{cmd.id}</code>) is
          defined at project scope. Switch to <strong>Project scope</strong> to edit or remove it.
        </p>
        {cmd.command && (
          <div className="rounded-lg border border-line bg-bg/50 px-2.5 py-2 font-mono text-[11px] text-fg">
            {cmd.command}
          </div>
        )}
      </div>
    )
  }

  if (selected.kind === 'custom_pre_task') {
    const list = overrides.custom_pre_task ?? []
    const idx = selected.index
    const cmd = idx >= 0 && idx < list.length ? list[idx] : null
    if (!cmd) return null
    const trimmedId = cmd.id.trim()
    const idEmpty = trimmedId === ''
    const idDuplicate =
      !idEmpty && list.some((other, i) => i !== idx && other.id.trim() === trimmedId)
    return (
      <div className="space-y-3">
        <div className="flex items-start justify-between gap-2">
          <div>
            <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
              Custom Pre-Task Command
            </div>
            <h4 className="text-sm font-semibold text-fg">
              {cmd.label || cmd.id || `Custom step ${idx + 1}`}
            </h4>
          </div>
          {owner && (
            <Button
              size="sm"
              variant="ghost"
              icon={<Trash2 className="size-3.5" />}
              onClick={() => {
                onRemoveCustomPreTask(idx, cmd.id)
                setSelected({ kind: 'pre_task_stage' })
              }}
            >
              Remove
            </Button>
          )}
        </div>
        <div className="flex items-start gap-2 rounded-lg border border-line bg-bg/50 px-2.5 py-2 text-[11px] text-muted">
          <ShieldAlert className="mt-0.5 size-3.5 shrink-0 text-amber-500" />
          <span>Runs with scrubbed env after local runner digest trust.</span>
        </div>
        {(idEmpty || idDuplicate) && (
          <div
            role="alert"
            className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-400"
          >
            {idEmpty
              ? 'Step ID is required before saving.'
              : `Duplicate step ID "${trimmedId}" — each custom step needs a unique ID.`}
          </div>
        )}
        <div className="space-y-2">
          <div className="grid grid-cols-2 gap-2">
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">Step ID</label>
              <Input
                aria-label="Inspector custom step ID"
                disabled={!owner}
                value={cmd.id}
                maxLength={48}
                onChange={(e) => onUpdateCustomPreTask(idx, { id: e.target.value }, cmd.id)}
              />
            </div>
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">Label</label>
              <Input
                aria-label="Inspector custom step label"
                disabled={!owner}
                value={cmd.label ?? ''}
                maxLength={80}
                placeholder={cmd.id || 'Display label'}
                onChange={(e) => onUpdateCustomPreTask(idx, { label: e.target.value }, cmd.id)}
              />
            </div>
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Shell command</label>
            <Input
              aria-label="Inspector custom step command"
              disabled={!owner}
              value={cmd.command}
              placeholder="e.g. go generate ./..."
              onChange={(e) => onUpdateCustomPreTask(idx, { command: e.target.value }, cmd.id)}
            />
          </div>
          <div className="grid grid-cols-2 gap-2">
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">Phase</label>
              <Select
                aria-label="Inspector custom step phase"
                disabled={!owner}
                value={cmd.phase || 'post_worktree'}
                onChange={(e) =>
                  onUpdateCustomPreTask(
                    idx,
                    {
                      phase: e.target.value as 'pre_launch' | 'post_worktree',
                    },
                    cmd.id,
                  )
                }
              >
                <option value="post_worktree">After worktree</option>
                <option value="pre_launch">Before worktree</option>
              </Select>
            </div>
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">On failure</label>
              <Select
                aria-label="Inspector custom step blocking"
                disabled={!owner}
                value={cmd.blocking ? 'block' : 'warn'}
                onChange={(e) =>
                  onUpdateCustomPreTask(idx, { blocking: e.target.value === 'block' }, cmd.id)
                }
              >
                <option value="warn">Advisory</option>
                <option value="block">Blocking</option>
              </Select>
            </div>
          </div>
          <div className="grid grid-cols-2 gap-2">
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">Status</label>
              <Select
                aria-label="Inspector custom step enabled"
                disabled={!owner}
                value={cmd.enabled ? 'on' : 'off'}
                onChange={(e) =>
                  onUpdateCustomPreTask(idx, { enabled: e.target.value === 'on' }, cmd.id)
                }
              >
                <option value="on">Enabled</option>
                <option value="off">Disabled</option>
              </Select>
            </div>
            <div className="space-y-1">
              <label className="text-[11px] font-medium text-muted">Timeout (s)</label>
              <Input
                type="number"
                min={5}
                max={600}
                aria-label="Inspector custom step timeout"
                disabled={!owner}
                value={cmd.timeout_sec ?? ''}
                placeholder="120"
                onChange={(e) => {
                  const n = parseInt(e.target.value, 10)
                  onUpdateCustomPreTask(
                    idx,
                    { timeout_sec: Number.isFinite(n) ? n : undefined },
                    cmd.id,
                  )
                }}
              />
            </div>
          </div>
        </div>
      </div>
    )
  }

  if (selected.kind === 'council') {
    return (
      <div className="space-y-3">
        <div className="flex items-start justify-between gap-2">
          <div>
            <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
              Multi-Model Council Inspector
            </div>
            <h4 className="text-sm font-semibold text-fg">Parallel Adversarial Council</h4>
          </div>
          <Badge>{eff.multi_model.enabled ? 'On' : 'Off'}</Badge>
        </div>
        <p className="text-xs text-muted">
          Drag or use arrow buttons to set family priority order. Earlier families are prioritized
          first while preferring a different family from the author.
        </p>

        <div className="grid grid-cols-2 gap-2">
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Council</label>
            <Select
              aria-label="Inspector council enabled"
              disabled={!owner}
              value={triState(overrides.multi_model?.enabled)}
              onChange={(e) =>
                onMultiModelChange({
                  enabled: e.target.value === '' ? undefined : e.target.value === 'on',
                })
              }
            >
              <option value="">Inherit ({inherited.multi_model.enabled ? 'On' : 'Off'})</option>
              <option value="on">Enabled</option>
              <option value="off">Disabled</option>
            </Select>
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Round scope</label>
            <Select
              aria-label="Inspector council round scope"
              disabled={!owner}
              value={triState(overrides.multi_model?.first_round_only)}
              onChange={(e) =>
                onMultiModelChange({
                  first_round_only: e.target.value === '' ? undefined : e.target.value === 'on',
                })
              }
            >
              <option value="">
                Inherit ({inherited.multi_model.first_round_only ? 'Round 1' : 'All'})
              </option>
              <option value="on">First round only</option>
              <option value="off">Every round</option>
            </Select>
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Max gateway (1–6)</label>
            <Input
              type="number"
              min={1}
              max={6}
              aria-label="Inspector council max concurrent gateway"
              disabled={!owner}
              value={overrides.multi_model?.max_concurrent_gateway ?? ''}
              placeholder={`Inherit (${inherited.multi_model.max_concurrent_gateway})`}
              onChange={(e) => {
                const n = parseInt(e.target.value, 10)
                onMultiModelChange({
                  max_concurrent_gateway: Number.isFinite(n) ? n : undefined,
                })
              }}
            />
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">OpenLLMs feedback</label>
            <Select
              aria-label="Inspector council report OpenLLMs"
              disabled={!owner}
              value={triState(overrides.multi_model?.report_openllms)}
              onChange={(e) =>
                onMultiModelChange({
                  report_openllms: e.target.value === '' ? undefined : e.target.value === 'on',
                })
              }
            >
              <option value="">
                Inherit ({inherited.multi_model.report_openllms ? 'On' : 'Off'})
              </option>
              <option value="on">Report (On)</option>
              <option value="off">Suppress (Off)</option>
            </Select>
          </div>
        </div>

        {/* Ordered / Reorderable Council Families */}
        <div className="space-y-1.5">
          <div className="flex items-center justify-between">
            <span className="text-[11px] font-medium text-muted">
              Active family priority ({activeFamilies.length})
            </span>
            {overrides.multi_model?.families !== undefined && owner && (
              <button
                type="button"
                className="text-[11px] text-accent hover:underline"
                onClick={() => onMultiModelChange({ families: undefined })}
              >
                Inherit
              </button>
            )}
          </div>
          <div className="space-y-1">
            {activeFamilies.map((fam, idx) => (
              <div
                key={fam}
                draggable={owner}
                onDragStart={(e) => {
                  e.dataTransfer.setData('text/plain', String(idx))
                  setDragFamilyIdx(idx)
                }}
                onDragOver={(e) => e.preventDefault()}
                onDrop={() => {
                  if (dragFamilyIdx !== null) moveFamily(dragFamilyIdx, idx)
                  setDragFamilyIdx(null)
                }}
                onDragEnd={() => setDragFamilyIdx(null)}
                className="flex items-center justify-between gap-2 rounded-lg border border-line bg-bg/60 px-2 py-1.5 text-xs"
              >
                <div className="flex items-center gap-1.5">
                  <GripVertical className="size-3.5 text-subtle" aria-hidden="true" />
                  <span className="font-mono text-[10px] text-subtle">{idx + 1}.</span>
                  <span className="font-medium capitalize text-fg">{fam}</span>
                </div>
                {owner && (
                  <div className="flex items-center gap-0.5">
                    <button
                      type="button"
                      aria-label={`Move ${fam} up`}
                      disabled={idx === 0}
                      onClick={() => moveFamily(idx, idx - 1)}
                      className="rounded p-1 text-muted hover:bg-hover hover:text-fg disabled:opacity-30"
                    >
                      <ArrowUp className="size-3" />
                    </button>
                    <button
                      type="button"
                      aria-label={`Move ${fam} down`}
                      disabled={idx === activeFamilies.length - 1}
                      onClick={() => moveFamily(idx, idx + 1)}
                      className="rounded p-1 text-muted hover:bg-hover hover:text-fg disabled:opacity-30"
                    >
                      <ArrowDown className="size-3" />
                    </button>
                    <button
                      type="button"
                      aria-label={`Remove ${fam} from council`}
                      onClick={() => toggleFamily(fam)}
                      className="rounded p-1 text-muted hover:bg-hover hover:text-rose-500"
                    >
                      <X className="size-3" />
                    </button>
                  </div>
                )}
              </div>
            ))}
          </div>
          {owner && COUNCIL_FAMILIES.some((f) => !activeFamilies.includes(f)) && (
            <div className="flex flex-wrap gap-1 pt-1">
              {COUNCIL_FAMILIES.filter((f) => !activeFamilies.includes(f)).map((fam) => (
                <button
                  key={fam}
                  type="button"
                  onClick={() => toggleFamily(fam)}
                  className="inline-flex items-center gap-1 rounded-md border border-dashed border-line px-2 py-0.5 text-[11px] text-muted hover:border-accent hover:text-accent"
                >
                  <Plus className="size-3" />
                  {fam}
                </button>
              ))}
            </div>
          )}
          {eff.multi_model.enabled && activeFamilies.length < 2 && (
            <CouncilFamiliesWarning count={activeFamilies.length} />
          )}
        </div>

        {/* Trigger Stakes */}
        <div className="space-y-1.5">
          <div className="flex items-center justify-between">
            <span className="text-[11px] font-medium text-muted">Trigger stakes</span>
            {overrides.multi_model?.trigger_stakes !== undefined && owner && (
              <button
                type="button"
                className="text-[11px] text-accent hover:underline"
                onClick={() => onMultiModelChange({ trigger_stakes: undefined })}
              >
                Inherit
              </button>
            )}
          </div>
          <div className="flex flex-wrap gap-1.5">
            {TRIGGER_STAKES.map((tier) => {
              const active = activeStakes.includes(tier)
              return (
                <button
                  key={tier}
                  type="button"
                  disabled={!owner}
                  aria-pressed={active}
                  onClick={() => {
                    const next = active
                      ? activeStakes.filter((t) => t !== tier)
                      : [...activeStakes, tier]
                    onMultiModelChange({ trigger_stakes: next })
                  }}
                  className={`rounded-md border px-2 py-0.5 text-xs font-medium transition-colors ${
                    active
                      ? 'border-accent bg-accent/15 text-fg'
                      : 'border-line bg-bg text-muted hover:text-fg'
                  } disabled:opacity-50`}
                >
                  {tier}
                </button>
              )
            })}
          </div>
        </div>
      </div>
    )
  }

  if (selected.kind === 'aggregator_loop' || selected.kind === 'agent_work') {
    return (
      <div className="space-y-3">
        <div>
          <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
            {selected.kind === 'agent_work' ? 'Blind Agent Boundary' : 'Aggregator & Loop Policy'}
          </div>
          <h4 className="text-sm font-semibold text-fg">
            {selected.kind === 'agent_work'
              ? 'Autonomous Main Thread + Revision Loop'
              : 'Finding Deduplication & Stop Policy'}
          </h4>
        </div>
        <p className="text-xs text-muted">
          {selected.kind === 'agent_work'
            ? 'Main-thread agents never see downstream reviewer configuration while implementing. Findings are returned only after wp ship, driving bounded revision rounds.'
            : 'Deduplicates overlapping panel leads, boosts multi-check consensus, caps low-severity overflow, and controls when review rounds stop.'}
        </p>
        <div className="grid grid-cols-2 gap-2">
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Max rounds (1–20)</label>
            <Input
              type="number"
              min={1}
              max={20}
              aria-label="Inspector max review rounds"
              disabled={!owner}
              value={overrides.loop?.max_rounds ?? ''}
              placeholder={`Inherit (${inherited.loop.max_rounds})`}
              onChange={(e) => {
                const n = parseInt(e.target.value, 10)
                onLoopChange({ max_rounds: Number.isFinite(n) ? n : undefined })
              }}
            />
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Max findings (1–100)</label>
            <Input
              type="number"
              min={1}
              max={100}
              aria-label="Inspector max panel findings"
              disabled={!owner}
              value={overrides.aggregator?.max_findings ?? ''}
              placeholder={`Inherit (${inherited.aggregator.max_findings})`}
              onChange={(e) => {
                const n = parseInt(e.target.value, 10)
                onMaxFindingsChange(Number.isFinite(n) ? n : undefined)
              }}
            />
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Yield floor (0–1)</label>
            <Input
              type="number"
              step="0.05"
              min={0}
              max={1}
              aria-label="Inspector yield floor"
              disabled={!owner}
              value={overrides.loop?.yield_floor ?? ''}
              placeholder={`Inherit (${inherited.loop.yield_floor})`}
              onChange={(e) => {
                const n = parseFloat(e.target.value)
                onLoopChange({ yield_floor: Number.isFinite(n) ? n : undefined })
              }}
            />
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Under-bar probes</label>
            <Select
              aria-label="Inspector disable probes"
              disabled={!owner}
              value={triState(overrides.loop?.disable_probes)}
              onChange={(e) =>
                onLoopChange({
                  disable_probes: e.target.value === '' ? undefined : e.target.value === 'on',
                })
              }
            >
              <option value="">
                Inherit ({inherited.loop.disable_probes ? 'Disabled' : 'Enabled'})
              </option>
              <option value="off">Enabled</option>
              <option value="on">Disabled</option>
            </Select>
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Medium need base (1–10)</label>
            <Input
              type="number"
              min={1}
              max={10}
              aria-label="Inspector medium need base"
              disabled={!owner}
              value={overrides.loop?.need_base ?? ''}
              placeholder={`Inherit (${inherited.loop.need_base})`}
              onChange={(e) => {
                const n = parseInt(e.target.value, 10)
                onLoopChange({ need_base: Number.isFinite(n) ? n : undefined })
              }}
            />
          </div>
          <div className="space-y-1">
            <label className="text-[11px] font-medium text-muted">Medium need growth (1–5)</label>
            <Input
              type="number"
              min={1}
              max={5}
              aria-label="Inspector medium need growth"
              disabled={!owner}
              value={overrides.loop?.need_growth ?? ''}
              placeholder={`Inherit (${inherited.loop.need_growth})`}
              onChange={(e) => {
                const n = parseInt(e.target.value, 10)
                onLoopChange({ need_growth: Number.isFinite(n) ? n : undefined })
              }}
            />
          </div>
        </div>
      </div>
    )
  }

  if (selected.kind === 'pre_task_stage') {
    const customs = overrides.custom_pre_task ?? []
    return (
      <div className="space-y-3">
        <div className="flex items-start justify-between gap-2">
          <div>
            <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
              Stage 1 Inspector
            </div>
            <h4 className="text-sm font-semibold text-fg">Pre-Task Preparation</h4>
          </div>
          {owner && (
            <Button
              size="sm"
              variant="ghost"
              icon={<Plus className="size-3.5" />}
              onClick={() => {
                const { index } = onAddCustomPreTask()
                setSelected({ kind: 'custom_pre_task', index })
              }}
            >
              Add custom
            </Button>
          )}
        </div>
        <p className="text-xs text-muted">
          Select any built-in step on the canvas to configure blocking/timeout settings, or drag to
          reorder custom commands for this scope.
        </p>
        {repo && inheritedCustomPreTask.length > 0 && (
          <div className="rounded-lg border border-line bg-bg/50 px-2.5 py-2 text-[11px] text-muted">
            Inheriting {inheritedCustomPreTask.length} project-scope custom command
            {inheritedCustomPreTask.length === 1 ? '' : 's'} (
            {inheritedCustomPreTask.map((c) => c.id).join(', ')}). Switch to Project scope to edit
            or remove them.
          </div>
        )}
        {customs.length > 0 && (
          <div className="space-y-1.5">
            <div className="text-[11px] font-medium text-muted">
              Custom command order ({customs.length})
            </div>
            {customs.map((c, idx) => (
              <div
                key={`order-custom-${idx}`}
                draggable={owner}
                onDragStart={(e) => {
                  e.dataTransfer.setData('text/plain', String(idx))
                  setDragCustomIdx(idx)
                }}
                onDragOver={(e) => e.preventDefault()}
                onDrop={() => {
                  if (dragCustomIdx !== null) {
                    onReorderCustomPreTask(dragCustomIdx, idx, customs[dragCustomIdx]?.id, c.id)
                  }
                  setDragCustomIdx(null)
                }}
                onDragEnd={() => setDragCustomIdx(null)}
                className="flex items-center justify-between gap-2 rounded-lg border border-line bg-bg/60 px-2 py-1.5 text-xs"
              >
                <button
                  type="button"
                  onClick={() => setSelected({ kind: 'custom_pre_task', index: idx })}
                  className="flex min-w-0 flex-1 items-center gap-1.5 text-left hover:text-accent"
                >
                  <GripVertical className="size-3.5 shrink-0 text-subtle" aria-hidden="true" />
                  <span className="truncate font-medium text-fg">
                    {c.label || c.id || `Custom step ${idx + 1}`}
                  </span>
                </button>
                {owner && (
                  <div className="flex items-center gap-0.5">
                    <button
                      type="button"
                      aria-label={`Move ${c.id || `custom step ${idx + 1}`} up`}
                      disabled={idx === 0}
                      onClick={() =>
                        onReorderCustomPreTask(idx, idx - 1, c.id, customs[idx - 1]?.id)
                      }
                      className="rounded p-1 text-muted hover:bg-hover disabled:opacity-30"
                    >
                      <ArrowUp className="size-3" />
                    </button>
                    <button
                      type="button"
                      aria-label={`Move ${c.id || `custom step ${idx + 1}`} down`}
                      disabled={idx === customs.length - 1}
                      onClick={() =>
                        onReorderCustomPreTask(idx, idx + 1, c.id, customs[idx + 1]?.id)
                      }
                      className="rounded p-1 text-muted hover:bg-hover disabled:opacity-30"
                    >
                      <ArrowDown className="size-3" />
                    </button>
                  </div>
                )}
              </div>
            ))}
          </div>
        )}
      </div>
    )
  }

  if (selected.kind === 'deterministic_stage') {
    return (
      <div className="space-y-3">
        <div>
          <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
            Stage 3 Inspector
          </div>
          <h4 className="text-sm font-semibold text-fg">Deterministic Pre-Ship Gates</h4>
        </div>
        <p className="text-xs text-muted">
          Zero-token checks enforced before PR open/update and pre-push. Click any gate on the
          canvas to change its mode or UI screenshot globs.
        </p>
        <div className="space-y-1.5">
          {(data.deterministic_catalog ?? []).map((dm) => {
            const mode = eff.deterministic[dm.id]?.mode ?? dm.default_mode
            return (
              <button
                key={dm.id}
                type="button"
                onClick={() => setSelected({ kind: 'deterministic', id: dm.id })}
                className="flex w-full items-center justify-between rounded-lg border border-line bg-bg/50 px-2.5 py-2 text-left text-xs hover:border-accent"
              >
                <span className="font-medium text-fg">{dm.label}</span>
                <Badge>{detModeLabel(mode)}</Badge>
              </button>
            )
          })}
        </div>
      </div>
    )
  }

  // Default: llm_stage
  return (
    <div className="space-y-3">
      <div className="flex items-start justify-between gap-2">
        <div>
          <div className="text-[11px] font-medium uppercase tracking-wider text-subtle">
            Stage 4 Inspector
          </div>
          <h4 className="text-sm font-semibold text-fg">Tiered LLM Panel</h4>
        </div>
        <Badge>{eff.expanded_checks ? 'Expanded On' : 'Baseline Only'}</Badge>
      </div>
      <p className="text-xs text-muted">
        Runs {data.catalog.length - data.catalog.filter((m) => m.expanded).length} baseline checks
        plus {data.catalog.filter((m) => m.expanded).length} opt-in expanded checks in parallel,
        gated by diff type, round, and task author. Click any check chip on the canvas to override
        its model or status.
      </p>
      <div className="space-y-1">
        <label className="text-[11px] font-medium text-muted">Expanded quality checks</label>
        <Select
          aria-label="Inspector expanded quality checks"
          disabled={!owner}
          value={triState(overrides.expanded_checks)}
          onChange={(e) =>
            onExpandedChange(e.target.value === '' ? undefined : e.target.value === 'on')
          }
        >
          <option value="">Inherit ({inherited.expanded_checks ? 'On' : 'Off'})</option>
          <option value="on">Opt in (On)</option>
          <option value="off">Opt out (Off)</option>
        </Select>
      </div>
      <div className="rounded-lg border border-line bg-bg/50 p-2.5 text-[11px] text-muted">
        <div className="mb-1 flex items-center gap-1.5 font-medium text-fg">
          <Cpu className="size-3.5 text-accent" />
          Execution tiers
        </div>
        <div>
          Mechanical (haiku), Judgment (sonnet), Two-stage (extract → judge), and Propose→Judge
          (merge bar).
        </div>
      </div>
    </div>
  )
}
