import { useEffect, useMemo, useRef, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import clsx from 'clsx'
import {
  Activity,
  AlertOctagon,
  AlertTriangle,
  ArrowDownRight,
  ArrowUpRight,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  ExternalLink,
  FileText,
  Lightbulb,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Save,
  ShieldCheck,
  Sparkles,
  Square,
  Trash2,
  X,
} from 'lucide-react'
import {
  q,
  useCancelPeriodicReviewRun,
  useSavePeriodicReviewConfig,
  useTriggerPeriodicReview,
} from '@/lib/queries'
import {
  ALLOWED_CLIS,
  CADENCES,
  COMMON_TIMEZONES,
  MODEL_PRESETS,
  WEEKDAY_LABELS,
  cadenceLabel,
  effectiveStrandedTotal,
  formatMB,
  formatMetricValue,
  formatMinutes,
  formatSeconds,
  formatSignedDelta,
  isActiveRunStatus,
  isRequestKey,
  overallStatusMeta,
  recurrenceMeta,
  runStatusMeta,
  severityTone,
  slugifyCustomCheckId,
  toneColor,
  verifyStatusMeta,
  type BadgeTone,
  type PeriodicHealthSnapshot,
  type PeriodicReviewCadence,
  type PeriodicReviewCadenceSchedule,
  type PeriodicReviewCheck,
  type PeriodicReviewConfig,
  type PeriodicReviewConfigView,
  type PeriodicReviewRun,
  type PeriodicReviewRunSummary,
} from '@/lib/periodic-reviews'
import { dateTime, relativeTime } from '@/lib/format'
import type { Project } from '@/lib/types'
import { Button } from '@/components/ui/button'
import { Field, Input, Select, Switch, Textarea } from '@/components/ui/input'
import { Badge, Empty, LoadError, Progress, Section, Skeleton } from '@/components/ui/misc'
import { toast, toastError } from '@/components/ui/toast'
import { ReadOnlyNote, TabIntro, canEdit } from './shared'

const HHMM_RE = /^([01]\d|2[0-3]):[0-5]\d$/
const EFFORT_OPTIONS = [
  { value: '', label: 'Default' },
  { value: 'low', label: 'Low' },
  { value: 'medium', label: 'Medium' },
  { value: 'high', label: 'High' },
  { value: 'xhigh', label: 'XHigh' },
  { value: 'max', label: 'Max' },
] as const
const MONTH_DAYS = Array.from({ length: 28 }, (_, i) => i + 1)

function formatCoverageBadgeLabel(
  run: Pick<
    PeriodicReviewRunSummary,
    'coverage_verified' | 'coverage_pct' | 'coverage_checked' | 'coverage_total'
  >,
  compact = false,
): string {
  if (run.coverage_total != null && run.coverage_total > 0) {
    const checked = run.coverage_checked ?? (run.coverage_verified ? run.coverage_total : 0)
    if (run.coverage_verified) {
      return `${checked}/${run.coverage_total} verified`
    }
    const missed = Math.max(0, run.coverage_total - checked)
    return missed > 0
      ? `${checked}/${run.coverage_total} · ${missed} missed`
      : `${checked}/${run.coverage_total} · gaps`
  }
  const base = run.coverage_verified ? 'Verified' : compact ? 'Gaps' : 'Coverage gaps'
  return run.coverage_pct != null ? `${base} · ${Math.round(run.coverage_pct)}%` : base
}

function ToneBadge({
  tone,
  children,
  title,
  className,
}: {
  tone: BadgeTone
  children: React.ReactNode
  title?: string
  className?: string
}) {
  return (
    <Badge color={toneColor(tone)} title={title} className={className}>
      {children}
    </Badge>
  )
}

function cloneConfig(cfg: PeriodicReviewConfig): PeriodicReviewConfig {
  return {
    ...cfg,
    model: { ...cfg.model },
    fallback_models: cfg.fallback_models ? cfg.fallback_models.map((m) => ({ ...m })) : undefined,
    verify_model: { ...cfg.verify_model },
    daily: { ...cfg.daily },
    weekly: { ...cfg.weekly },
    monthly: { ...cfg.monthly },
    checks: (cfg.checks ?? []).map((c) => ({
      ...c,
      deterministic_sources: c.deterministic_sources ? [...c.deterministic_sources] : undefined,
    })),
  }
}

function matchPresetId(m: PeriodicReviewConfig['model']): string {
  const found = MODEL_PRESETS.find(
    (p) =>
      p.choice.cli === m.cli &&
      p.choice.model === m.model &&
      (p.choice.effort ?? '') === (m.effort ?? ''),
  )
  return found ? found.id : 'custom'
}

function getSchedule(
  cfg: PeriodicReviewConfig,
  cadence: PeriodicReviewCadence,
): PeriodicReviewCadenceSchedule {
  if (cadence === 'daily') return cfg.daily
  if (cadence === 'weekly') return cfg.weekly
  return cfg.monthly
}

function setSchedule(
  cfg: PeriodicReviewConfig,
  cadence: PeriodicReviewCadence,
  patch: Partial<PeriodicReviewCadenceSchedule>,
): PeriodicReviewConfig {
  return {
    ...cfg,
    [cadence]: {
      ...getSchedule(cfg, cadence),
      ...patch,
    },
  }
}

function severityRank(s: string): number {
  const v = s.toLowerCase()
  if (v === 'high' || v === 'critical') return 0
  if (v === 'medium') return 1
  if (v === 'low') return 2
  return 3
}

function KeyLink({ itemKey, kind }: { itemKey: string; kind?: string }) {
  const k = itemKey.trim()
  if (!k) return null
  if (kind === 'request' || isRequestKey(k)) {
    return (
      <Link
        to="/requests/$code"
        params={{ code: k }}
        className="inline-flex items-center gap-1 rounded bg-accent-soft px-1.5 py-0.5 font-mono text-[11px] font-medium text-accent hover:underline"
      >
        {k}
        <ExternalLink className="size-2.5" />
      </Link>
    )
  }
  return (
    <Link
      to="/issue/$key"
      params={{ key: k }}
      className="inline-flex items-center gap-1 rounded bg-accent-soft px-1.5 py-0.5 font-mono text-[11px] font-medium text-accent hover:underline"
    >
      {k}
      <ExternalLink className="size-2.5" />
    </Link>
  )
}

export function PeriodicReviewsTab({ project }: { project: Project }) {
  const qc = useQueryClient()
  const meQ = useQuery(q.me())
  const isAdmin = !!meQ.data?.is_admin
  const canManage = project.role === 'owner' || isAdmin
  const canTrigger = canEdit(project) || isAdmin

  const [runCadence, setRunCadence] = useState<PeriodicReviewCadence>('daily')
  const [configCadence, setConfigCadence] = useState<PeriodicReviewCadence>('daily')
  const [historyCadence, setHistoryCadence] = useState<'' | PeriodicReviewCadence>('')
  const [selectedRunId, setSelectedRunId] = useState<number | null>(null)
  const [snapshotOpen, setSnapshotOpen] = useState(true)

  const [draft, setDraft] = useState<PeriodicReviewConfig | null>(null)
  const [dirty, setDirty] = useState(false)
  const [expandedChecks, setExpandedChecks] = useState<Record<string, boolean>>({})
  const [addingCheck, setAddingCheck] = useState(false)
  const [newCheckTitle, setNewCheckTitle] = useState('')
  const [newCheckCadence, setNewCheckCadence] = useState<PeriodicReviewCadence>('daily')
  const [newCheckPrompt, setNewCheckPrompt] = useState('')
  const [customTzMode, setCustomTzMode] = useState(false)

  const prevProjectKeyRef = useRef(project.key)
  const prevSelectedRunRef = useRef<{ id: number; status: string } | null>(null)

  const configQ = useQuery(q.periodicReviewConfig(project.key))
  const snapshotQ = useQuery(q.periodicReviewSnapshot(project.key, 7))
  const reposQ = useQuery(q.repos(project.key))

  const baseRunsQ = q.periodicReviewRuns(project.key, historyCadence, 30)
  const runsQ = useQuery({
    ...baseRunsQ,
    refetchInterval: (query) => {
      const list = query.state.data
      if (list?.some((r) => isActiveRunStatus(r.status))) return 8_000
      return false
    },
  })

  // Also fetch recent runs across all cadences when history is filtered, so heartbeat cards always see latest coverage.
  const allRunsQ = useQuery({
    ...q.periodicReviewRuns(project.key, '', 30),
    enabled: historyCadence !== '',
    refetchInterval: (query) => {
      const list = query.state.data
      if (list?.some((r) => isActiveRunStatus(r.status))) return 8_000
      return false
    },
  })
  const runsForOverview = historyCadence === '' ? (runsQ.data ?? []) : (allRunsQ.data ?? [])

  const selectedRunQ = useQuery({
    ...q.periodicReviewRun(selectedRunId ?? 0),
    enabled: selectedRunId !== null && selectedRunId > 0,
    refetchInterval: (query) => {
      const st = query.state.data?.status
      if (st && isActiveRunStatus(st)) return 5_000
      return false
    },
  })

  const saveMut = useSavePeriodicReviewConfig()
  const triggerMut = useTriggerPeriodicReview()
  const cancelMut = useCancelPeriodicReviewRun()

  // Reset all project-scoped state when switching projects so drafts/selections never leak across projects.
  useEffect(() => {
    if (prevProjectKeyRef.current === project.key) return
    prevProjectKeyRef.current = project.key
    prevSelectedRunRef.current = null
    setDraft(null)
    setDirty(false)
    setSelectedRunId(null)
    setExpandedChecks({})
    setAddingCheck(false)
    setNewCheckTitle('')
    setNewCheckPrompt('')
    setHistoryCadence('')
    setCustomTzMode(false)
  }, [project.key])

  // Refresh run list and heartbeat config as soon as the inspected active run transitions to a terminal state.
  useEffect(() => {
    const run = selectedRunQ.data
    if (!run) {
      if (selectedRunId === null) prevSelectedRunRef.current = null
      return
    }
    const prev = prevSelectedRunRef.current
    if (
      prev &&
      prev.id === run.id &&
      isActiveRunStatus(prev.status) &&
      !isActiveRunStatus(run.status)
    ) {
      qc.invalidateQueries({ queryKey: ['periodicReviewRuns', project.key] })
      qc.invalidateQueries({ queryKey: ['periodicReviewConfig', project.key] })
    }
    prevSelectedRunRef.current = { id: run.id, status: run.status }
  }, [selectedRunQ.data, selectedRunId, project.key, qc])

  // Sync draft from server unless the user has unsaved edits.
  useEffect(() => {
    const cfg = configQ.data?.config
    if (!cfg || configQ.data?.project_key !== project.key) return
    if (!dirty) {
      setDraft(cloneConfig(cfg))
      setCustomTzMode(!!cfg.time_zone && !COMMON_TIMEZONES.includes(cfg.time_zone))
    }
  }, [configQ.data, dirty, project.key])

  // Keep new check cadence synced when switching cadence tabs while not typing.
  useEffect(() => {
    if (!addingCheck) setNewCheckCadence(configCadence)
  }, [configCadence, addingCheck])

  const updateDraft = (updater: (prev: PeriodicReviewConfig) => PeriodicReviewConfig) => {
    setDraft((prev) => {
      if (!prev) return prev
      return updater(prev)
    })
    setDirty(true)
  }

  const resetDraft = () => {
    if (!configQ.data?.config) return
    setDraft(cloneConfig(configQ.data.config))
    setCustomTzMode(
      !!configQ.data.config.time_zone && !COMMON_TIMEZONES.includes(configQ.data.config.time_zone),
    )
    setDirty(false)
  }

  const validationError = useMemo(() => {
    if (!draft) return null
    if (!draft.time_zone.trim()) return 'Timezone is required.'
    if (!draft.model.cli.trim()) return 'Model CLI is required.'
    if (!HHMM_RE.test(draft.daily.at.trim()))
      return 'Daily schedule time must be HH:MM (00:00–23:59).'
    if (!HHMM_RE.test(draft.weekly.at.trim()))
      return 'Weekly schedule time must be HH:MM (00:00–23:59).'
    if (!HHMM_RE.test(draft.monthly.at.trim()))
      return 'Monthly schedule time must be HH:MM (00:00–23:59).'
    for (const ch of draft.checks) {
      if (!ch.title.trim()) return `Check "${ch.id}" needs a title.`
      if (!ch.prompt.trim()) return `Check "${ch.title || ch.id}" needs a prompt.`
    }
    return null
  }, [draft])

  const handleSave = () => {
    if (!draft || validationError) return
    saveMut.mutate(
      { projectKey: project.key, config: draft },
      {
        onSuccess: (view) => {
          setDraft(cloneConfig(view.config))
          setDirty(false)
          toast('Health review settings saved', { kind: 'success' })
        },
        onError: toastError,
      },
    )
  }

  const handleTrigger = (cadence: PeriodicReviewCadence) => {
    triggerMut.mutate(
      { projectKey: project.key, cadence },
      {
        onSuccess: (run) => {
          toast(`Started ${cadenceLabel(cadence).toLowerCase()} health review`, {
            kind: 'success',
          })
          setSelectedRunId(run.id)
        },
        onError: toastError,
      },
    )
  }

  const handleCancelRun = (runId: number) => {
    cancelMut.mutate(
      { id: runId, projectKey: project.key },
      {
        onSuccess: () => {
          toast('Health review run cancelled', { kind: 'success' })
        },
        onError: toastError,
      },
    )
  }

  const handleAddCustomCheck = () => {
    if (!draft) return
    const title = newCheckTitle.trim()
    const prompt = newCheckPrompt.trim()
    if (!title || !prompt) {
      toast('Provide both a title and a prompt for the custom check.', { kind: 'error' })
      return
    }
    const existingIds = new Set(draft.checks.map((c) => c.id))
    const id = slugifyCustomCheckId(title, existingIds)
    const nextCheck: PeriodicReviewCheck = {
      id,
      title,
      cadence: newCheckCadence,
      enabled: true,
      prompt,
      builtin: false,
      category: 'custom',
    }
    updateDraft((prev) => ({
      ...prev,
      checks: [...prev.checks, nextCheck],
    }))
    setConfigCadence(newCheckCadence)
    setExpandedChecks((prev) => ({ ...prev, [id]: true }))
    setNewCheckTitle('')
    setNewCheckPrompt('')
    setAddingCheck(false)
  }

  const browserTz = useMemo(() => {
    try {
      return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
    } catch {
      return 'UTC'
    }
  }, [])

  const checksForCadence = useMemo(
    () => (draft?.checks ?? []).filter((c) => c.cadence === configCadence),
    [draft?.checks, configCadence],
  )
  const enabledChecksCount = checksForCadence.filter((c) => c.enabled).length

  if (configQ.isPending && !draft) {
    return (
      <div className="space-y-4 pb-16">
        <Skeleton className="h-8 w-48" />
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
          <Skeleton className="h-28" />
          <Skeleton className="h-28" />
          <Skeleton className="h-28" />
        </div>
        <Skeleton className="h-64" />
      </div>
    )
  }

  if (configQ.isError && !draft) {
    return (
      <div className="space-y-4">
        <TabIntro title="Health Reviews" />
        <LoadError what="Health review settings" error={configQ.error} />
      </div>
    )
  }

  const view = configQ.data
  const activeConfig = draft ?? view?.config
  const currentSched = activeConfig ? getSchedule(activeConfig, configCadence) : null
  const presetValue = activeConfig ? matchPresetId(activeConfig.model) : 'custom'
  const repos = reposQ.data ?? []

  return (
    <div className="min-w-0 space-y-5 pb-24">
      <TabIntro
        title="Health Reviews"
        actions={
          canTrigger ? (
            <div className="flex flex-wrap items-center gap-1.5">
              <Select
                aria-label="Cadence to run now"
                value={runCadence}
                onChange={(e) => setRunCadence(e.target.value as PeriodicReviewCadence)}
                className="h-7 w-28 text-xs"
              >
                {CADENCES.map((c) => (
                  <option key={c} value={c}>
                    {cadenceLabel(c)}
                  </option>
                ))}
              </Select>
              <Button
                variant="primary"
                size="sm"
                icon={<Play className="size-3.5" />}
                loading={triggerMut.isPending}
                onClick={() => handleTrigger(runCadence)}
              >
                Run now
              </Button>
            </div>
          ) : undefined
        }
      >
        Deterministic project health snapshots combined with scheduled daily, weekly, and monthly
        LLM reviews (default Gemini 4 Neon) and Haiku coverage verification to catch regressions,
        stranded work, CI bottlenecks, and goal drift.
      </TabIntro>

      {!canManage && <ReadOnlyNote />}

      {/* Section 1: Overview & Heartbeat + Live Deterministic Snapshot */}
      {view && <CadenceOverviewStrip view={view} runs={runsForOverview} />}

      <LiveSnapshotSection
        snapshotQ={snapshotQ}
        open={snapshotOpen}
        onToggle={() => setSnapshotOpen((o) => !o)}
      />

      {/* Section 2: Review Schedule & Model Settings */}
      {activeConfig && currentSched && (
        <Section
          title="Review Schedule & Model Settings"
          help="Configure the primary reviewer model, automation guardrails, timezone, and schedule for each cadence."
        >
          <fieldset disabled={!canManage} className="min-w-0">
            {/* Master enable */}
            <div className="flex items-center justify-between gap-3 p-4">
              <div className="min-w-0 flex-1">
                <div className="text-[13px] font-medium">Enable scheduled health reviews</div>
                <div className="text-xs text-muted">
                  Automatically run enabled daily, weekly, and monthly reviews on schedule. Manual
                  runs remain available anytime.
                </div>
              </div>
              <Switch
                label="Enable scheduled health reviews"
                checked={activeConfig.enabled}
                onChange={(v) => updateDraft((p) => ({ ...p, enabled: v }))}
              />
            </div>

            {/* Model selection */}
            <div className="space-y-3 border-t border-line p-4">
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field
                  label="Reviewer model preset"
                  hint="Default is Gemini 4 Neon via Antigravity with high effort. Choose a preset or customize CLI, model, and effort below."
                >
                  <Select
                    aria-label="Reviewer model preset"
                    value={presetValue}
                    onChange={(e) => {
                      const preset = MODEL_PRESETS.find((p) => p.id === e.target.value)
                      if (preset) {
                        updateDraft((prev) => ({
                          ...prev,
                          model: { ...preset.choice },
                        }))
                      }
                    }}
                  >
                    {MODEL_PRESETS.map((p) => (
                      <option key={p.id} value={p.id}>
                        {p.label}
                      </option>
                    ))}
                    {presetValue === 'custom' && (
                      <option value="custom">Custom configuration</option>
                    )}
                  </Select>
                </Field>

                <Field
                  label="Timezone"
                  hint="IANA timezone used to evaluate daily, weekly, and monthly schedule times."
                >
                  <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                    {!customTzMode ? (
                      <Select
                        aria-label="Timezone"
                        value={
                          COMMON_TIMEZONES.includes(activeConfig.time_zone)
                            ? activeConfig.time_zone
                            : '__custom__'
                        }
                        onChange={(e) => {
                          if (e.target.value === '__custom__') {
                            setCustomTzMode(true)
                          } else {
                            updateDraft((p) => ({ ...p, time_zone: e.target.value }))
                          }
                        }}
                        className="min-w-0 flex-1"
                      >
                        {COMMON_TIMEZONES.map((tz) => (
                          <option key={tz} value={tz}>
                            {tz}
                          </option>
                        ))}
                        <option value="__custom__">Custom IANA timezone…</option>
                      </Select>
                    ) : (
                      <Input
                        value={activeConfig.time_zone}
                        onChange={(e) => updateDraft((p) => ({ ...p, time_zone: e.target.value }))}
                        placeholder="e.g. America/New_York"
                        className="min-w-0 flex-1 font-mono text-xs"
                      />
                    )}
                    {canManage && browserTz && browserTz !== activeConfig.time_zone && (
                      <Button
                        variant="ghost"
                        size="xs"
                        title={`Use local timezone (${browserTz})`}
                        onClick={() => {
                          setCustomTzMode(!COMMON_TIMEZONES.includes(browserTz))
                          updateDraft((p) => ({ ...p, time_zone: browserTz }))
                        }}
                      >
                        Local
                      </Button>
                    )}
                    {canManage && customTzMode && (
                      <Button
                        variant="ghost"
                        size="xs"
                        onClick={() => {
                          setCustomTzMode(false)
                          if (!COMMON_TIMEZONES.includes(activeConfig.time_zone)) {
                            updateDraft((p) => ({ ...p, time_zone: 'UTC' }))
                          }
                        }}
                      >
                        Presets
                      </Button>
                    )}
                  </div>
                </Field>
              </div>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <Field label="CLI harness">
                  <Select
                    aria-label="CLI harness"
                    value={activeConfig.model.cli}
                    onChange={(e) =>
                      updateDraft((p) => ({
                        ...p,
                        model: { ...p.model, cli: e.target.value },
                      }))
                    }
                  >
                    {ALLOWED_CLIS.map((cli) => (
                      <option key={cli} value={cli}>
                        {cli}
                      </option>
                    ))}
                  </Select>
                </Field>
                <Field label="Model name">
                  <Input
                    value={activeConfig.model.model}
                    onChange={(e) =>
                      updateDraft((p) => ({
                        ...p,
                        model: { ...p.model, model: e.target.value },
                      }))
                    }
                    placeholder="gemini-4-neon"
                    className="font-mono text-xs"
                  />
                </Field>
                <Field label="Reasoning effort">
                  <Select
                    aria-label="Reasoning effort"
                    value={activeConfig.model.effort ?? ''}
                    onChange={(e) =>
                      updateDraft((p) => ({
                        ...p,
                        model: { ...p.model, effort: e.target.value || undefined },
                      }))
                    }
                  >
                    {EFFORT_OPTIONS.map((opt) => (
                      <option key={opt.value || 'default'} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </Select>
                </Field>
              </div>

              {repos.length > 0 && (
                <Field
                  label="Target repository"
                  hint="Repository checked out by the runner when investigating live code and git state."
                >
                  <Select
                    aria-label="Target repository"
                    value={activeConfig.repo ?? ''}
                    onChange={(e) =>
                      updateDraft((p) => ({
                        ...p,
                        repo: e.target.value || undefined,
                      }))
                    }
                    className="w-full max-w-md"
                  >
                    <option value="">Default project repository</option>
                    {repos.map((r) => (
                      <option key={r.id} value={r.repo}>
                        {r.repo}
                      </option>
                    ))}
                    {activeConfig.repo &&
                      !repos.some(
                        (r) => r.repo.toLowerCase() === activeConfig.repo?.toLowerCase(),
                      ) && <option value={activeConfig.repo}>{activeConfig.repo}</option>}
                  </Select>
                </Field>
              )}
            </div>

            {/* Policy Toggles */}
            <div className="divide-y divide-line border-t border-line">
              <div className="flex items-center justify-between gap-3 p-4">
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2 text-[13px] font-medium">
                    <span>Verify check coverage with cheap model (Haiku)</span>
                    <Badge className="font-mono">
                      {activeConfig.verify_model.cli || 'claude'}/
                      {activeConfig.verify_model.model || 'haiku'}
                    </Badge>
                  </div>
                  <div className="text-xs text-muted">
                    Audits the finished report and execution log to verify every enabled check was
                    genuinely evaluated rather than skipped or hand-waved.
                  </div>
                </div>
                <Switch
                  label="Verify check coverage with cheap model (Haiku)"
                  checked={activeConfig.verify_coverage}
                  onChange={(v) => updateDraft((p) => ({ ...p, verify_coverage: v }))}
                />
              </div>

              <div className="flex items-center justify-between gap-3 p-4">
                <div className="min-w-0 flex-1">
                  <div className="text-[13px] font-medium">
                    Allow filing tasks &amp; assigning agents for critical goal-aligned fixes
                  </div>
                  <div className="text-xs text-muted">
                    Lets the reviewer create scoped Waypoint issues for high-impact issues that do
                    not require human oversight.
                  </div>
                </div>
                <Switch
                  label="Allow filing tasks & assigning agents for critical goal-aligned fixes"
                  checked={activeConfig.auto_file_tasks}
                  onChange={(v) => updateDraft((p) => ({ ...p, auto_file_tasks: v }))}
                />
              </div>

              <div className="flex items-center justify-between gap-3 p-4">
                <div className="min-w-0 flex-1">
                  <div className="text-[13px] font-medium">
                    Allow filing wp requests when human intent is unclear
                  </div>
                  <div className="text-xs text-muted">
                    Files a structured human request only for genuine product, policy, or credential
                    decisions.
                  </div>
                </div>
                <Switch
                  label="Allow filing wp requests when human intent is unclear"
                  checked={activeConfig.auto_file_requests}
                  onChange={(v) => updateDraft((p) => ({ ...p, auto_file_requests: v }))}
                />
              </div>

              <div className="flex items-center justify-between gap-3 p-4">
                <div className="min-w-0 flex-1">
                  <div className="text-[13px] font-medium">
                    Allow filing from reviews that read server-wide telemetry
                  </div>
                  <div className="text-xs text-muted">
                    While every member is an instance admin, reviews also read admin-only data from
                    the whole server. Off, those reviews report to admins and file nothing. On, what
                    they file can be read by anyone who joins the project later. Only an instance
                    admin can turn this on.
                  </div>
                </div>
                <Switch
                  label="Allow filing from reviews that read server-wide telemetry"
                  checked={!!activeConfig.allow_server_wide_auto_file}
                  disabled={!isAdmin && !activeConfig.allow_server_wide_auto_file}
                  onChange={(v) => updateDraft((p) => ({ ...p, allow_server_wide_auto_file: v }))}
                />
              </div>
            </div>
          </fieldset>

          {/* Per-Cadence Schedule Editor (tab switcher stays interactive for read-only members) */}
          <div className="space-y-4 border-t border-line p-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div
                role="tablist"
                aria-label="Cadence schedule"
                className="inline-flex max-w-full flex-wrap rounded-lg border border-line bg-sunken p-0.5"
              >
                {CADENCES.map((cad) => {
                  const sched = getSchedule(activeConfig, cad)
                  const active = configCadence === cad
                  return (
                    <button
                      key={cad}
                      type="button"
                      role="tab"
                      aria-selected={active}
                      onClick={() => setConfigCadence(cad)}
                      className={clsx(
                        'flex items-center gap-1.5 rounded-md px-3 py-1 text-xs font-medium transition-colors',
                        active ? 'bg-panel text-fg shadow-card' : 'text-muted hover:text-fg',
                      )}
                    >
                      <span>{cadenceLabel(cad)}</span>
                      <span
                        className={clsx(
                          'size-1.5 rounded-full',
                          sched.enabled ? 'bg-ok' : 'bg-line-strong',
                        )}
                        title={sched.enabled ? 'Enabled' : 'Disabled'}
                      />
                    </button>
                  )
                })}
              </div>
              <span className="text-xs text-muted">
                Applies to{' '}
                <span className="font-medium text-fg">{cadenceLabel(configCadence)}</span> schedule
                &amp; checklist below
              </span>
            </div>

            <fieldset disabled={!canManage} className="min-w-0 space-y-4">
              <div className="flex items-center justify-between gap-3 rounded-lg border border-line bg-raised p-3">
                <div className="min-w-0 flex-1">
                  <div className="text-[13px] font-medium">
                    Enable {cadenceLabel(configCadence).toLowerCase()} cadence
                  </div>
                  <div className="text-xs text-muted">
                    {configCadence === 'daily'
                      ? 'Fast operational sweep: CI health, stalled jobs, duplicates, stranded work, and review bypasses.'
                      : configCadence === 'weekly'
                        ? 'Deeper quality & velocity review: quota utilization, PR churn, test proof rates, and harness friction.'
                        : 'Strategic review: goal alignment, architectural drift, and graduating recurring checks.'}
                  </div>
                </div>
                <Switch
                  label={`Enable ${cadenceLabel(configCadence).toLowerCase()} cadence`}
                  checked={currentSched.enabled}
                  onChange={(v) =>
                    updateDraft((p) => setSchedule(p, configCadence, { enabled: v }))
                  }
                />
              </div>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <Field label="Run time (HH:MM)" hint={`24-hour time in ${activeConfig.time_zone}.`}>
                  <Input
                    type="time"
                    value={currentSched.at}
                    onChange={(e) =>
                      updateDraft((p) => setSchedule(p, configCadence, { at: e.target.value }))
                    }
                    className="font-mono tabular-nums"
                  />
                </Field>

                {configCadence === 'weekly' && (
                  <Field label="Day of week">
                    <Select
                      aria-label="Day of week"
                      value={String(currentSched.weekday)}
                      onChange={(e) =>
                        updateDraft((p) =>
                          setSchedule(p, 'weekly', { weekday: Number(e.target.value) }),
                        )
                      }
                    >
                      {WEEKDAY_LABELS.map((day, idx) => (
                        <option key={day} value={String(idx)}>
                          {day}
                        </option>
                      ))}
                    </Select>
                  </Field>
                )}

                {configCadence === 'monthly' && (
                  <Field label="Day of month" hint="1 through 28 so every month runs reliably.">
                    <Select
                      aria-label="Day of month"
                      value={String(currentSched.month_day || 1)}
                      onChange={(e) =>
                        updateDraft((p) =>
                          setSchedule(p, 'monthly', { month_day: Number(e.target.value) }),
                        )
                      }
                    >
                      {MONTH_DAYS.map((d) => (
                        <option key={d} value={String(d)}>
                          Day {d}
                        </option>
                      ))}
                    </Select>
                  </Field>
                )}
              </div>

              <div className="flex items-center justify-between gap-3 rounded-lg border border-line bg-sunken/40 p-3">
                <div className="min-w-0 flex-1">
                  <div className="text-[13px] font-medium">Wake only on change</div>
                  <div className="text-xs text-muted">
                    Skip spending LLM tokens when the deterministic snapshot reports zero anomalies
                    and no significant metric regressions; logs a quiet heartbeat run instead.
                  </div>
                </div>
                <Switch
                  label="Wake only on change"
                  checked={!!currentSched.wake_only_on_change}
                  onChange={(v) =>
                    updateDraft((p) => setSchedule(p, configCadence, { wake_only_on_change: v }))
                  }
                />
              </div>

              <Field
                label="Also look for…"
                note="Optional extra focus for this cadence. The reviewer is always encouraged to investigate creatively beyond the checklist."
              >
                <Textarea
                  rows={2}
                  autoGrow
                  value={currentSched.extra_prompt ?? ''}
                  onChange={(e) =>
                    updateDraft((p) =>
                      setSchedule(p, configCadence, { extra_prompt: e.target.value }),
                    )
                  }
                  placeholder={`Extra priorities for ${cadenceLabel(configCadence).toLowerCase()} reviews (e.g., watch flaky integration tests, check migration lock contention)…`}
                />
              </Field>
            </fieldset>
          </div>
        </Section>
      )}

      {/* Section 3: Customizable Checklist (for selected cadence) */}
      {activeConfig && (
        <Section>
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-2.5">
            <h3 className="flex min-w-0 flex-wrap items-center gap-2 text-[13px] font-semibold">
              <span>{cadenceLabel(configCadence)} Checklist</span>
              <Badge>
                {enabledChecksCount}/{checksForCadence.length} enabled
              </Badge>
            </h3>
            {canManage && (
              <Button
                variant="secondary"
                size="xs"
                icon={<Plus className="size-3.5" />}
                onClick={() => {
                  setNewCheckCadence(configCadence)
                  setAddingCheck((v) => !v)
                }}
              >
                Add custom check
              </Button>
            )}
          </div>
          {addingCheck && canManage && (
            <div className="space-y-3 border-b border-line bg-raised p-4">
              <div className="flex items-center justify-between gap-2">
                <div className="text-[13px] font-semibold">New custom check</div>
                <button
                  type="button"
                  aria-label="Close custom check form"
                  onClick={() => setAddingCheck(false)}
                  className="rounded p-1 text-muted hover:bg-hover hover:text-fg"
                >
                  <X className="size-3.5" />
                </button>
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <Field label="Title" className="sm:col-span-2">
                  <Input
                    value={newCheckTitle}
                    onChange={(e) => setNewCheckTitle(e.target.value)}
                    placeholder="e.g. Check SQLite WAL size and backup freshness"
                  />
                </Field>
                <Field label="Cadence">
                  <Select
                    aria-label="Custom check cadence"
                    value={newCheckCadence}
                    onChange={(e) => setNewCheckCadence(e.target.value as PeriodicReviewCadence)}
                  >
                    {CADENCES.map((c) => (
                      <option key={c} value={c}>
                        {cadenceLabel(c)}
                      </option>
                    ))}
                  </Select>
                </Field>
              </div>
              <Field label="Review prompt">
                <Textarea
                  rows={3}
                  autoGrow
                  value={newCheckPrompt}
                  onChange={(e) => setNewCheckPrompt(e.target.value)}
                  placeholder="Describe what the reviewer should inspect, what evidence to collect, and when to file a finding."
                />
              </Field>
              <div className="flex justify-end gap-2">
                <Button variant="ghost" size="sm" onClick={() => setAddingCheck(false)}>
                  Cancel
                </Button>
                <Button
                  variant="primary"
                  size="sm"
                  icon={<Plus className="size-3.5" />}
                  onClick={handleAddCustomCheck}
                >
                  Add check
                </Button>
              </div>
            </div>
          )}

          {checksForCadence.length === 0 ? (
            <Empty
              title={`No checks assigned to ${cadenceLabel(configCadence).toLowerCase()}`}
              action={
                canManage ? (
                  <Button
                    variant="secondary"
                    size="sm"
                    icon={<Plus className="size-3.5" />}
                    onClick={() => {
                      setNewCheckCadence(configCadence)
                      setAddingCheck(true)
                    }}
                  >
                    Add custom check
                  </Button>
                ) : undefined
              }
            >
              Add a custom check or move an existing check to this cadence.
            </Empty>
          ) : (
            <div className="divide-y divide-line">
              {checksForCadence.map((check) => {
                const expanded = !!expandedChecks[check.id]
                return (
                  <div key={check.id} className="min-w-0 p-3.5 sm:px-4">
                    <div className="flex items-start gap-3">
                      <div className="pt-0.5">
                        <Switch
                          label={`Enable ${check.title}`}
                          checked={check.enabled}
                          disabled={!canManage}
                          onChange={(v) =>
                            updateDraft((p) => ({
                              ...p,
                              checks: p.checks.map((c) =>
                                c.id === check.id ? { ...c, enabled: v } : c,
                              ),
                            }))
                          }
                        />
                      </div>

                      <div className="min-w-0 flex-1 space-y-1.5">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span
                            className={clsx(
                              'break-words text-[13px] font-medium',
                              !check.enabled && 'text-muted line-through',
                            )}
                          >
                            {check.title}
                          </span>
                          {check.category && <Badge>{check.category}</Badge>}
                          <ToneBadge tone={check.builtin ? 'muted' : 'accent'}>
                            {check.builtin ? 'Built-in' : 'Custom'}
                          </ToneBadge>
                        </div>

                        {!expanded && (
                          <p className="line-clamp-2 break-words text-xs text-muted">
                            {check.prompt}
                          </p>
                        )}

                        <div className="flex flex-wrap items-center gap-2 pt-0.5">
                          <button
                            type="button"
                            onClick={() =>
                              setExpandedChecks((prev) => ({
                                ...prev,
                                [check.id]: !prev[check.id],
                              }))
                            }
                            className="inline-flex items-center gap-1 text-xs font-medium text-accent hover:underline"
                          >
                            {expanded ? (
                              <ChevronDown className="size-3.5" />
                            ) : (
                              <ChevronRight className="size-3.5" />
                            )}
                            {expanded ? 'Hide prompt editor' : 'Customize prompt'}
                          </button>

                          <span className="break-all font-mono text-[11px] text-subtle">
                            {check.id}
                          </span>

                          {check.deterministic_sources &&
                            check.deterministic_sources.length > 0 && (
                              <span className="break-words text-[11px] text-subtle">
                                sources: {check.deterministic_sources.join(', ')}
                              </span>
                            )}
                        </div>
                      </div>

                      {!check.builtin && canManage && (
                        <Button
                          variant="ghost"
                          size="xs"
                          aria-label={`Delete ${check.title}`}
                          title="Delete custom check"
                          className="!text-danger shrink-0"
                          icon={<Trash2 className="size-3.5" />}
                          onClick={() =>
                            updateDraft((p) => ({
                              ...p,
                              checks: p.checks.filter((c) => c.id !== check.id),
                            }))
                          }
                        />
                      )}
                    </div>

                    {expanded && (
                      <fieldset
                        disabled={!canManage}
                        className="mt-3 space-y-3 rounded-lg border border-line bg-sunken/40 p-3"
                      >
                        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                          <Field label="Title" className="sm:col-span-2">
                            <Input
                              value={check.title}
                              onChange={(e) =>
                                updateDraft((p) => ({
                                  ...p,
                                  checks: p.checks.map((c) =>
                                    c.id === check.id ? { ...c, title: e.target.value } : c,
                                  ),
                                }))
                              }
                            />
                          </Field>
                          <Field label="Assigned cadence">
                            <Select
                              aria-label={`Cadence for ${check.title}`}
                              value={check.cadence}
                              onChange={(e) => {
                                const nextCad = e.target.value as PeriodicReviewCadence
                                updateDraft((p) => ({
                                  ...p,
                                  checks: p.checks.map((c) =>
                                    c.id === check.id ? { ...c, cadence: nextCad } : c,
                                  ),
                                }))
                              }}
                            >
                              {CADENCES.map((cad) => (
                                <option key={cad} value={cad}>
                                  {cadenceLabel(cad)}
                                </option>
                              ))}
                            </Select>
                          </Field>
                        </div>
                        <Field label="Prompt guidance">
                          <Textarea
                            rows={3}
                            autoGrow
                            value={check.prompt}
                            onChange={(e) =>
                              updateDraft((p) => ({
                                ...p,
                                checks: p.checks.map((c) =>
                                  c.id === check.id ? { ...c, prompt: e.target.value } : c,
                                ),
                              }))
                            }
                          />
                        </Field>
                      </fieldset>
                    )}
                  </div>
                )
              })}
            </div>
          )}
        </Section>
      )}

      {/* Section 4: Review Run History & Detailed Comparison */}
      <Section>
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-2.5">
          <h3 className="min-w-0 text-[13px] font-semibold">Review Run History</h3>
          <div className="flex flex-wrap items-center gap-1">
            {(['', 'daily', 'weekly', 'monthly'] as const).map((cad) => (
              <button
                key={cad || 'all'}
                type="button"
                onClick={() => setHistoryCadence(cad)}
                className={clsx(
                  'rounded-md px-2 py-1 text-xs font-medium transition-colors',
                  historyCadence === cad
                    ? 'bg-accent-soft text-accent'
                    : 'text-muted hover:bg-hover hover:text-fg',
                )}
              >
                {cad === '' ? 'All' : cadenceLabel(cad)}
              </button>
            ))}
          </div>
        </div>
        {runsQ.isPending ? (
          <div className="space-y-2 p-4">
            <Skeleton className="h-12" />
            <Skeleton className="h-12" />
          </div>
        ) : runsQ.isError ? (
          <LoadError what="Review run history" error={runsQ.error} />
        ) : (runsQ.data?.length ?? 0) === 0 ? (
          <Empty
            icon={<Activity />}
            title="No health review runs yet"
            action={
              canTrigger ? (
                <Button
                  variant="secondary"
                  size="sm"
                  icon={<Play className="size-3.5" />}
                  loading={triggerMut.isPending}
                  onClick={() => handleTrigger(runCadence)}
                >
                  Run {cadenceLabel(runCadence)} review now
                </Button>
              ) : undefined
            }
          >
            Trigger a manual review above or enable scheduled reviews to build baseline comparisons.
          </Empty>
        ) : (
          <div className="divide-y divide-line">
            {(runsQ.data ?? []).map((run) => (
              <RunSummaryRow
                key={run.id}
                run={run}
                selected={selectedRunId === run.id}
                canCancel={canTrigger && isActiveRunStatus(run.status)}
                cancelling={cancelMut.isPending}
                onSelect={() => setSelectedRunId((cur) => (cur === run.id ? null : run.id))}
                onCancel={() => handleCancelRun(run.id)}
              />
            ))}
          </div>
        )}
      </Section>

      {/* Selected Run Detail Panel */}
      {selectedRunId !== null && (
        <RunDetailPanel
          runId={selectedRunId}
          runQ={selectedRunQ}
          canCancel={canTrigger}
          cancelling={cancelMut.isPending}
          onCancel={() => handleCancelRun(selectedRunId)}
          onClose={() => setSelectedRunId(null)}
        />
      )}

      {/* Sticky Save Bar */}
      {canManage && dirty && (
        <div className="pb-safe sticky bottom-3 z-10 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-line bg-raised px-4 py-2.5 shadow-pop animate-up">
          <div className="min-w-0 flex-1 text-[13px]">
            {validationError ? (
              <span className="text-danger">{validationError}</span>
            ) : (
              <span className="text-muted">You have unsaved health review changes</span>
            )}
          </div>
          <div className="flex shrink-0 flex-wrap items-center gap-2">
            <Button
              variant="ghost"
              size="sm"
              icon={<RotateCcw className="size-3.5" />}
              disabled={saveMut.isPending}
              onClick={resetDraft}
            >
              Reset unsaved
            </Button>
            <Button
              variant="primary"
              size="sm"
              icon={<Save className="size-3.5" />}
              loading={saveMut.isPending}
              disabled={!!validationError}
              onClick={handleSave}
            >
              Save changes
            </Button>
          </div>
        </div>
      )}
    </div>
  )
}

function CadenceOverviewStrip({
  view,
  runs,
}: {
  view: PeriodicReviewConfigView
  runs: PeriodicReviewRunSummary[]
}) {
  const hbByCadence = useMemo(() => {
    const m = new Map<PeriodicReviewCadence, (typeof view.heartbeat)[number]>()
    for (const h of view.heartbeat ?? []) m.set(h.cadence, h)
    return m
  }, [view.heartbeat])

  const latestRunByCadence = useMemo(() => {
    const m = new Map<PeriodicReviewCadence, PeriodicReviewRunSummary>()
    for (const r of runs) {
      if (!m.has(r.cadence)) m.set(r.cadence, r)
    }
    return m
  }, [runs])

  return (
    <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
      {CADENCES.map((cad) => {
        const hb = hbByCadence.get(cad)
        const latest = latestRunByCadence.get(cad)
        const nextIso = view.next_runs?.[cad] ?? null
        const sched = getSchedule(view.config, cad)
        const active = view.config.enabled && sched.enabled
        const stMeta = runStatusMeta(hb?.last_status || latest?.status || '')

        return (
          <div key={cad} className="min-w-0 space-y-2 rounded-xl border border-line bg-panel p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-1.5">
              <span className="text-[13px] font-semibold">{cadenceLabel(cad)}</span>
              <div className="flex flex-wrap items-center gap-1">
                {hb?.overdue && (
                  <ToneBadge tone="danger" title="Scheduled review is overdue">
                    Overdue
                  </ToneBadge>
                )}
                <ToneBadge tone={active ? 'ok' : 'muted'}>
                  {active ? 'Enabled' : view.config.enabled ? 'Off' : 'Paused'}
                </ToneBadge>
              </div>
            </div>

            <div className="space-y-1 text-xs text-muted">
              <div className="flex items-center justify-between gap-2">
                <span className="text-subtle">Next run</span>
                <span
                  className="truncate font-medium text-fg"
                  title={nextIso ? dateTime(nextIso) : undefined}
                >
                  {active && nextIso ? dateTime(nextIso) : 'Not scheduled'}
                </span>
              </div>
              <div className="flex items-center justify-between gap-2">
                <span className="text-subtle">Last run</span>
                <div className="flex min-w-0 items-center gap-1.5">
                  <ToneBadge tone={stMeta.tone}>{stMeta.label}</ToneBadge>
                  {hb?.last_run_at && (
                    <span className="truncate text-[11px]" title={dateTime(hb.last_run_at)}>
                      {relativeTime(hb.last_run_at)}
                    </span>
                  )}
                </div>
              </div>
              {latest &&
                latest.coverage_verified !== undefined &&
                latest.coverage_verified !== null && (
                  <div className="flex items-center justify-between gap-2 pt-0.5">
                    <span className="text-subtle">Coverage</span>
                    <ToneBadge tone={latest.coverage_verified ? 'ok' : 'warn'}>
                      {formatCoverageBadgeLabel(latest, true)}
                    </ToneBadge>
                  </div>
                )}
            </div>
          </div>
        )
      })}
    </div>
  )
}

function LiveSnapshotSection({
  snapshotQ,
  open,
  onToggle,
}: {
  snapshotQ: {
    data?: PeriodicHealthSnapshot
    isPending: boolean
    isFetching: boolean
    isError: boolean
    error: unknown
    refetch: () => void
  }
  open: boolean
  onToggle: () => void
}) {
  const snap = snapshotQ.data?.snapshot
  const delta = snapshotQ.data?.delta
  const anomalies = snap?.anomalies ?? []
  const errors = snap?.errors ?? []
  const newAnomalyCodes = useMemo(
    () => new Set((delta?.new_anomalies ?? []).map((a) => a.code)),
    [delta?.new_anomalies],
  )

  return (
    <Section>
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-2.5">
        <button
          type="button"
          onClick={onToggle}
          className="flex min-w-0 flex-wrap items-center gap-1.5 text-left text-[13px] font-semibold"
        >
          {open ? (
            <ChevronDown className="size-3.5 shrink-0 text-muted" />
          ) : (
            <ChevronRight className="size-3.5 shrink-0 text-muted" />
          )}
          <span>Live Health Snapshot</span>
          {snap && (
            <>
              <ToneBadge tone={anomalies.length > 0 ? 'warn' : 'ok'}>
                {anomalies.length === 0
                  ? 'All clear'
                  : `${anomalies.length} anomal${anomalies.length === 1 ? 'y' : 'ies'}`}
              </ToneBadge>
              {errors.length > 0 && (
                <ToneBadge tone="danger">
                  {errors.length} collector error{errors.length === 1 ? '' : 's'}
                </ToneBadge>
              )}
            </>
          )}
        </button>
        <div className="flex shrink-0 items-center gap-2">
          {snap?.captured_at && (
            <span
              className="hidden text-[11px] text-subtle sm:inline"
              title={dateTime(snap.captured_at)}
            >
              {relativeTime(snap.captured_at)}
            </span>
          )}
          <Button
            variant="ghost"
            size="xs"
            icon={
              <RefreshCw className={clsx('size-3.5', snapshotQ.isFetching && 'animate-spin')} />
            }
            disabled={snapshotQ.isFetching}
            onClick={() => snapshotQ.refetch()}
          >
            Refresh snapshot
          </Button>
        </div>
      </div>
      {!open ? null : snapshotQ.isPending && !snap ? (
        <div className="grid grid-cols-1 gap-2.5 p-4 sm:grid-cols-2 lg:grid-cols-4">
          <Skeleton className="h-20" />
          <Skeleton className="h-20" />
          <Skeleton className="h-20" />
          <Skeleton className="h-20" />
        </div>
      ) : snapshotQ.isError && !snap ? (
        <LoadError what="Live health snapshot" error={snapshotQ.error} />
      ) : snap ? (
        <div className="space-y-3 p-4">
          {/* Collector errors (ADR139) */}
          {errors.length > 0 && (
            <div className="space-y-1.5 rounded-lg border border-danger/40 bg-danger/5 p-3">
              <div className="flex items-center gap-1.5 text-xs font-semibold text-danger">
                <AlertOctagon className="size-3.5 shrink-0" />
                Collector errors — telemetry is incomplete
              </div>
              <ul className="space-y-1 text-xs text-fg">
                {errors.map((ce, idx) => (
                  <li key={`${ce.source}-${idx}`} className="break-words">
                    <span className="font-mono font-medium">{ce.source}</span>: {ce.error}
                  </li>
                ))}
              </ul>
            </div>
          )}

          {/* Active anomalies */}
          {anomalies.length > 0 && (
            <div className="space-y-1.5 rounded-lg border border-warn/40 bg-warn/5 p-3">
              <div className="flex items-center gap-1.5 text-xs font-semibold text-warn">
                <AlertTriangle className="size-3.5 shrink-0" />
                Active deterministic anomalies ({anomalies.length})
              </div>
              <div className="space-y-1.5">
                {[...anomalies]
                  .sort((a, b) => severityRank(a.severity) - severityRank(b.severity))
                  .map((a, idx) => (
                    <div
                      key={`${a.code}-${idx}`}
                      className="flex flex-wrap items-baseline gap-1.5 text-xs"
                    >
                      <ToneBadge tone={severityTone(a.severity)}>{a.severity}</ToneBadge>
                      {delta?.has_baseline && newAnomalyCodes.has(a.code) && (
                        <ToneBadge tone="info">NEW</ToneBadge>
                      )}
                      <span className="font-mono text-[11px] text-subtle">{a.code}</span>
                      <span className="min-w-0 flex-1 break-words text-fg">{a.summary}</span>
                    </div>
                  ))}
              </div>
            </div>
          )}

          {/* 8-card deterministic signals grid */}
          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
            <SignalCard
              label="CI & Merge Latency"
              primary={`p90 ${formatSeconds(snap.ci.run_duration_p90_sec)}`}
              tone={
                snap.ci.stalled_merges > 0
                  ? 'danger'
                  : snap.ci.queued_runs >= 5 || snap.ci.queue_wait_p90_sec >= 600
                    ? 'warn'
                    : 'ok'
              }
              details={[
                `Wait p90: ${formatSeconds(snap.ci.queue_wait_p90_sec)}`,
                `Queued/run: ${snap.ci.queued_runs}/${snap.ci.running_runs}`,
                `Merge p90: ${formatMinutes(snap.ci.open_to_merge_p90_min)}`,
                `Failed 24h: ${snap.ci.failed_runs_24h}/${snap.ci.total_runs_24h}${snap.ci.stalled_merges > 0 ? ` · ${snap.ci.stalled_merges} stalled` : ''}`,
              ]}
            />

            <SignalCard
              label="Server Problems"
              primary={`${snap.problems.unacked_problems} unacked`}
              tone={
                snap.problems.unacked_problems > 0 ||
                snap.problems.stalled_collectors > 0 ||
                snap.problems.stalled_jobs > 0
                  ? 'danger'
                  : snap.problems.failing_ai_tasks > 0
                    ? 'warn'
                    : 'ok'
              }
              details={[
                `Stalled collectors: ${snap.problems.stalled_collectors}`,
                `Stalled jobs: ${snap.problems.stalled_jobs}`,
                `Failing AI tasks: ${snap.problems.failing_ai_tasks}`,
                `Dropped sessions: ${snap.problems.dropped_sessions}`,
              ]}
            />

            <SignalCard
              label="Duplicates (24h)"
              primary={`${snap.duplicates.duplicate_dispatch_count + snap.duplicates.duplicate_pr_count} issues`}
              tone={
                snap.duplicates.duplicate_dispatch_count > 0 ||
                snap.duplicates.duplicate_pr_count > 0
                  ? 'danger'
                  : 'ok'
              }
              details={[
                `Dup dispatches: ${snap.duplicates.duplicate_dispatch_count}`,
                `Dup open PRs: ${snap.duplicates.duplicate_pr_count}`,
              ]}
            />

            <SignalCard
              label="Stranded & Stuck"
              primary={`${effectiveStrandedTotal(snap.stranded)} stranded`}
              tone={
                effectiveStrandedTotal(snap.stranded) >= 5 || snap.stranded.killed_ships > 0
                  ? 'danger'
                  : effectiveStrandedTotal(snap.stranded) > 0 ||
                      snap.problems.stale_babysits > 0 ||
                      snap.problems.stuck_sessions > 0
                    ? 'warn'
                    : 'ok'
              }
              details={[
                `Unpushed / dirty: ${snap.stranded.unpushed_branches}/${snap.stranded.dirty_idle_worktrees}`,
                `No PR / done+child: ${snap.stranded.branches_without_pr}/${snap.stranded.done_with_open_child}`,
                `Stale babysits: ${snap.problems.stale_babysits}`,
                `Stuck sessions: ${snap.problems.stuck_sessions}`,
              ]}
            />

            <SignalCard
              label="Review Rounds"
              primary={`${snap.reviews.unfinished_rounds} unfinished`}
              tone={
                snap.reviews.zero_gate_merges > 0 || snap.reviews.forge_sync_lagging > 0
                  ? 'danger'
                  : snap.reviews.unfinished_rounds > 0 ||
                      snap.reviews.skip_missing_retro > 0 ||
                      snap.reviews.churn_pr_count > 0
                    ? 'warn'
                    : 'ok'
              }
              details={[
                `--skip-review: ${snap.reviews.skip_review_count} (${snap.reviews.skip_missing_retro} no retro)`,
                `CodeRabbit missing: ${snap.reviews.coderabbit_missing}`,
                `Zero-gate / churn: ${snap.reviews.zero_gate_merges}/${snap.reviews.churn_pr_count}`,
                snap.reviews.has_fix_proof_rate
                  ? `Fix-proof rate: ${snap.reviews.fix_proof_rate_pct.toFixed(0)}%`
                  : `Forge sync lag: ${snap.reviews.forge_sync_lagging}`,
              ]}
            />

            <SignalCard
              label="Human Requests"
              primary={`${snap.requests.open_count} open`}
              tone={
                snap.requests.stale_over_14d_count > 0 || snap.requests.guard_blocks_no_req > 0
                  ? 'warn'
                  : 'ok'
              }
              details={[
                `Stale >14d: ${snap.requests.stale_over_14d_count}`,
                `Guard blocks w/o req: ${snap.requests.guard_blocks_no_req}`,
                `Questionable: ${snap.requests.questionable_count}`,
              ]}
            />

            <SignalCard
              label="Disk & Usage"
              primary={
                snap.resources.disk_free_mb > 0
                  ? `${formatMB(snap.resources.disk_free_mb)} free`
                  : `${snap.usage.sessions_count} sessions`
              }
              tone={
                snap.resources.disk_free_mb > 0 && snap.resources.disk_free_mb < 2048
                  ? 'danger'
                  : (snap.resources.disk_used_pct ?? 0) >= 85 ||
                      snap.usage.wp_error_rate_pct >= 10 ||
                      snap.usage.rate_limit_429_count >= 5
                    ? 'warn'
                    : 'ok'
              }
              details={[
                snap.resources.disk_used_pct != null
                  ? `Disk used: ${snap.resources.disk_used_pct.toFixed(0)}%`
                  : `DB size: ${formatMB(snap.resources.db_size_mb ?? 0)}`,
                `Sessions (${snap.window_days ?? 7}d): ${snap.usage.sessions_count}`,
                `wp errors: ${snap.usage.wp_error_rate_pct.toFixed(1)}%`,
                `429s / compactions: ${snap.usage.rate_limit_429_count}/${snap.usage.multi_compaction_sessions}`,
              ]}
            />

            <SignalCard
              label="Backlog & Goals"
              primary={`${snap.backlog.open_issues} open`}
              tone={
                snap.backlog.mistakes_no_det_check > 0 ||
                snap.backlog.stale_todo_over_30d >= 5 ||
                snap.backlog.zero_work_goals > 0
                  ? 'warn'
                  : 'ok'
              }
              details={[
                `Stale To Do >30d: ${snap.backlog.stale_todo_over_30d}`,
                `Ungrounded issues: ${snap.backlog.ungrounded_open_issues}`,
                `Zero-work goals: ${snap.backlog.zero_work_goals}`,
                `Mistakes w/o check: ${snap.backlog.mistakes_no_det_check}/${snap.backlog.open_mistake_classes}`,
              ]}
            />
          </div>
        </div>
      ) : null}
    </Section>
  )
}

function SignalCard({
  label,
  primary,
  tone,
  details,
}: {
  label: string
  primary: string
  tone: BadgeTone
  details: string[]
}) {
  const dotClass =
    tone === 'danger'
      ? 'bg-danger'
      : tone === 'warn'
        ? 'bg-warn'
        : tone === 'ok'
          ? 'bg-ok'
          : 'bg-line-strong'
  return (
    <div className="min-w-0 space-y-1.5 rounded-lg border border-line bg-raised p-3">
      <div className="flex items-center justify-between gap-2">
        <span className="truncate text-[11px] font-medium uppercase tracking-wide text-subtle">
          {label}
        </span>
        <span className={clsx('size-2 shrink-0 rounded-full', dotClass)} />
      </div>
      <div className="truncate text-sm font-semibold tabular-nums text-fg">{primary}</div>
      <div className="space-y-0.5 text-[11px] text-muted">
        {details.map((line, i) => (
          <div key={i} className="truncate tabular-nums">
            {line}
          </div>
        ))}
      </div>
    </div>
  )
}

function RunSummaryRow({
  run,
  selected,
  canCancel,
  cancelling,
  onSelect,
  onCancel,
}: {
  run: PeriodicReviewRunSummary
  selected: boolean
  canCancel: boolean
  cancelling: boolean
  onSelect: () => void
  onCancel: () => void
}) {
  const st = runStatusMeta(run.status)
  const filedIssues = run.filed_issues ?? []
  const filedReqs = run.filed_requests ?? []
  const filedTotal = filedIssues.length + filedReqs.length

  return (
    <div
      className={clsx(
        'min-w-0 transition-colors',
        selected ? 'bg-accent-soft/40' : 'hover:bg-hover/60',
      )}
    >
      <div className="flex flex-wrap items-start justify-between gap-2 p-3.5 sm:px-4">
        <button type="button" onClick={onSelect} className="min-w-0 flex-1 space-y-1 text-left">
          <div className="flex flex-wrap items-center gap-1.5">
            <ToneBadge tone="accent">{cadenceLabel(run.cadence)}</ToneBadge>
            <span className="font-mono text-xs font-medium text-fg">{run.period_key}</span>
            <ToneBadge tone={st.tone}>{st.label}</ToneBadge>
            {run.trigger_kind === 'manual' && <Badge>Manual</Badge>}
            {run.model && (
              <span className="max-w-[180px] truncate font-mono text-[11px] text-subtle">
                {run.model}
              </span>
            )}
          </div>

          {run.summary && (
            <p className="line-clamp-2 break-words text-xs text-muted">{run.summary}</p>
          )}
          {run.error && !run.summary && (
            <p className="line-clamp-2 break-words text-xs text-danger">{run.error}</p>
          )}

          <div className="flex flex-wrap items-center gap-2 pt-0.5 text-[11px] text-subtle">
            <span className="inline-flex items-center gap-1" title={dateTime(run.started_at)}>
              <Clock className="size-3" />
              {relativeTime(run.started_at)}
            </span>
            <span className="tabular-nums">
              {run.report_withheld
                ? 'Report for admins only'
                : `${run.findings_count} finding${run.findings_count === 1 ? '' : 's'}`}
            </span>
            {filedTotal > 0 && (
              <span className="tabular-nums">
                {filedIssues.length > 0 &&
                  `${filedIssues.length} task${filedIssues.length === 1 ? '' : 's'}`}
                {filedIssues.length > 0 && filedReqs.length > 0 && ', '}
                {filedReqs.length > 0 &&
                  `${filedReqs.length} req${filedReqs.length === 1 ? '' : 's'}`}
              </span>
            )}
            {run.coverage_verified !== undefined && run.coverage_verified !== null && (
              <ToneBadge tone={run.coverage_verified ? 'ok' : 'warn'}>
                <ShieldCheck className="size-3" />
                {formatCoverageBadgeLabel(run)}
              </ToneBadge>
            )}
          </div>
        </button>

        <div className="flex shrink-0 flex-wrap items-center gap-1.5">
          {run.page_id != null && (
            <Link
              to="/pages/$id"
              params={{ id: String(run.page_id) }}
              className="inline-flex h-7 items-center gap-1 rounded-md border border-line bg-panel px-2 text-xs font-medium text-fg transition-colors hover:bg-hover"
              title="Open generated report page"
            >
              <FileText className="size-3.5 text-accent" />
              <span>{run.page_code || 'Report'}</span>
            </Link>
          )}
          {canCancel && (
            <Button
              variant="secondary"
              size="xs"
              className="!text-danger"
              icon={<Square className="size-3" />}
              loading={cancelling}
              onClick={onCancel}
            >
              Cancel
            </Button>
          )}
          <Button variant="ghost" size="xs" onClick={onSelect}>
            {selected ? 'Hide' : 'Inspect'}
          </Button>
        </div>
      </div>
    </div>
  )
}

function RunDetailPanel({
  runId,
  runQ,
  canCancel,
  cancelling,
  onCancel,
  onClose,
}: {
  runId: number
  runQ: {
    data?: PeriodicReviewRun
    isPending: boolean
    isError: boolean
    error: unknown
  }
  canCancel: boolean
  cancelling: boolean
  onCancel: () => void
  onClose: () => void
}) {
  const run = runQ.data
  const verifyChecks = run?.verification?.checks ?? []

  return (
    <Section>
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-2.5">
        <h3 className="min-w-0 text-[13px] font-semibold">
          {run ? (
            <span className="flex flex-wrap items-center gap-2">
              <span>
                {cadenceLabel(run.cadence)} Review ·{' '}
                <span className="font-mono">{run.period_key}</span>
              </span>
              <ToneBadge tone={runStatusMeta(run.status).tone}>
                {runStatusMeta(run.status).label}
              </ToneBadge>
            </span>
          ) : (
            `Review Run #${runId}`
          )}
        </h3>
        <div className="flex shrink-0 flex-wrap items-center gap-1.5">
          {run?.page_id != null && (
            <Link
              to="/pages/$id"
              params={{ id: String(run.page_id) }}
              className="inline-flex h-7 items-center gap-1 rounded-md border border-line bg-panel px-2 text-xs font-medium text-fg hover:bg-hover"
            >
              <FileText className="size-3.5 text-accent" />
              {run.page_code || 'Open Report'}
            </Link>
          )}
          {run && canCancel && isActiveRunStatus(run.status) && (
            <Button
              variant="secondary"
              size="xs"
              className="!text-danger"
              icon={<Square className="size-3" />}
              loading={cancelling}
              onClick={onCancel}
            >
              Cancel
            </Button>
          )}
          <Button variant="ghost" size="xs" aria-label="Close run details" onClick={onClose}>
            <X className="size-3.5" />
          </Button>
        </div>
      </div>
      {runQ.isPending && !run ? (
        <div className="space-y-3 p-4">
          <Skeleton className="h-16" />
          <Skeleton className="h-32" />
        </div>
      ) : runQ.isError && !run ? (
        <LoadError what="Review run details" error={runQ.error} />
      ) : run ? (
        <div className="min-w-0 space-y-5 p-4">
          {/* Error Banner */}
          {run.error && (
            <div className="flex items-start gap-2 rounded-lg border border-danger/40 bg-danger/5 p-3 text-xs text-danger">
              <AlertOctagon className="mt-0.5 size-4 shrink-0" />
              <div className="min-w-0 flex-1 break-words">{run.error}</div>
            </div>
          )}

          {/* Meta & Executive Summary */}
          <div className="space-y-2.5 rounded-lg border border-line bg-raised p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-1.5">
                {run.report?.overall_status && (
                  <ToneBadge tone={overallStatusMeta(run.report.overall_status).tone}>
                    {overallStatusMeta(run.report.overall_status).label}
                  </ToneBadge>
                )}
                {run.model && <Badge className="max-w-full truncate font-mono">{run.model}</Badge>}
                <Badge>{run.trigger_kind}</Badge>
              </div>
              <div className="text-[11px] text-subtle">
                Started {dateTime(run.started_at)}
                {run.finished_at ? ` · Finished ${dateTime(run.finished_at)}` : ''}
              </div>
            </div>

            {run.report?.summary ? (
              <p className="whitespace-pre-wrap break-words text-[13px] leading-relaxed text-fg">
                {run.report.summary}
              </p>
            ) : run.report_text ? (
              <p className="whitespace-pre-wrap break-words text-xs leading-relaxed text-muted">
                {run.report_text}
              </p>
            ) : run.report_withheld ? (
              <p className="text-xs text-muted">
                This report was written from server-wide telemetry that only instance admins can
                see.
              </p>
            ) : isActiveRunStatus(run.status) ? (
              <p className="text-xs text-muted">
                Review is currently <span className="font-medium text-fg">{run.status}</span>. This
                panel updates automatically as results arrive.
              </p>
            ) : (
              <p className="text-xs text-muted">No summary recorded for this run.</p>
            )}
          </div>

          {/* Deterministic Deltas vs Prior Run */}
          {run.delta && (
            <div className="space-y-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h4 className="text-xs font-semibold uppercase tracking-wide text-muted">
                  Deterministic Deltas vs Prior Run
                </h4>
                {run.delta.has_baseline && run.delta.prev_captured_at ? (
                  <span className="text-[11px] text-subtle">
                    Baseline: {dateTime(run.delta.prev_captured_at)}
                  </span>
                ) : (
                  <span className="text-[11px] text-subtle">First baseline run</span>
                )}
              </div>

              {(run.delta.new_anomalies?.length ?? 0) > 0 && (
                <div className="flex flex-wrap items-center gap-1.5 text-xs">
                  <span className="font-medium text-warn">New anomalies:</span>
                  {run.delta.new_anomalies!.map((a, idx) => (
                    <ToneBadge key={`${a.code}-${idx}`} tone={severityTone(a.severity)}>
                      {a.code}
                    </ToneBadge>
                  ))}
                </div>
              )}

              {(run.delta.resolved_anomalies?.length ?? 0) > 0 && (
                <div className="flex flex-wrap items-center gap-1.5 text-xs">
                  <span className="font-medium text-ok">Resolved:</span>
                  {run.delta.resolved_anomalies!.map((code) => (
                    <ToneBadge key={code} tone="ok">
                      {code}
                    </ToneBadge>
                  ))}
                </div>
              )}

              {(run.delta.metrics?.length ?? 0) > 0 ? (
                <div className="overflow-x-auto rounded-lg border border-line">
                  <table className="w-full border-collapse text-left text-xs">
                    <thead>
                      <tr className="border-b border-line bg-sunken/60 text-[11px] text-subtle">
                        <th className="px-3 py-2 font-medium">Metric</th>
                        <th className="px-3 py-2 text-right font-medium">Previous</th>
                        <th className="px-3 py-2 text-right font-medium">Current</th>
                        <th className="px-3 py-2 text-right font-medium">Change</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-line">
                      {run.delta.metrics!.map((m) => (
                        <tr key={m.key}>
                          <td className="px-3 py-2 font-medium text-fg">{m.label}</td>
                          <td className="px-3 py-2 text-right tabular-nums text-muted">
                            {formatMetricValue(m.previous, m.unit)}
                          </td>
                          <td className="px-3 py-2 text-right tabular-nums text-fg">
                            {formatMetricValue(m.current, m.unit)}
                          </td>
                          <td className="px-3 py-2 text-right tabular-nums">
                            <span
                              className={clsx(
                                'inline-flex items-center gap-0.5 font-medium',
                                m.worse ? 'text-danger' : m.improved ? 'text-ok' : 'text-muted',
                              )}
                            >
                              {m.delta > 0 ? (
                                <ArrowUpRight className="size-3.5" />
                              ) : (
                                <ArrowDownRight className="size-3.5" />
                              )}
                              {formatSignedDelta(m.delta, m.unit)}
                            </span>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : (
                <div className="rounded-lg border border-line bg-sunken/30 px-3 py-2 text-xs text-muted">
                  No numeric metric shifts compared to the previous baseline.
                </div>
              )}
            </div>
          )}

          {/* Findings */}
          {run.report && (
            <div className="space-y-2.5">
              <h4 className="text-xs font-semibold uppercase tracking-wide text-muted">
                Findings ({run.report.findings?.length ?? 0})
              </h4>
              {(run.report.findings?.length ?? 0) === 0 ? (
                <div className="flex items-center gap-2 rounded-lg border border-line bg-sunken/30 px-3 py-2.5 text-xs text-muted">
                  <CheckCircle2 className="size-4 text-ok" />
                  No issues or regressions flagged in this review.
                </div>
              ) : (
                <div className="space-y-2.5">
                  {[...(run.report.findings ?? [])]
                    .sort((a, b) => severityRank(a.severity) - severityRank(b.severity))
                    .map((f, idx) => {
                      const rec = recurrenceMeta(f.recurrence)
                      return (
                        <div
                          key={f.id || `${f.check_id}-${idx}`}
                          className="min-w-0 space-y-2 rounded-lg border border-line bg-raised p-3"
                        >
                          <div className="flex flex-wrap items-center gap-1.5">
                            <ToneBadge tone={severityTone(f.severity)}>{f.severity}</ToneBadge>
                            <ToneBadge tone={rec.tone}>{rec.label}</ToneBadge>
                            <Badge>conf: {f.confidence}</Badge>
                            <span className="font-mono text-[11px] text-subtle">{f.check_id}</span>
                            {f.needs_human_decision && (
                              <ToneBadge tone="warn">Needs human decision</ToneBadge>
                            )}
                            {f.filed_key && <KeyLink itemKey={f.filed_key} />}
                          </div>

                          <div className="break-words text-[13px] font-semibold text-fg">
                            {f.title}
                          </div>
                          <p className="whitespace-pre-wrap break-words text-xs text-muted">
                            {f.summary}
                          </p>

                          {f.evidence && (
                            <div className="rounded-md border border-line bg-sunken/50 px-2.5 py-2 text-xs text-fg">
                              <span className="font-semibold text-subtle">Evidence: </span>
                              <span className="whitespace-pre-wrap break-words">{f.evidence}</span>
                            </div>
                          )}

                          {f.recommended_action && (
                            <div className="break-words text-xs text-fg">
                              <span className="font-semibold text-subtle">Action: </span>
                              {f.recommended_action}
                            </div>
                          )}
                        </div>
                      )
                    })}
                </div>
              )}
            </div>
          )}

          {/* Fixes the reviewer made itself */}
          {(run.report?.auto_fixes?.length ?? 0) > 0 && (
            <div className="space-y-2">
              <h4 className="text-xs font-semibold uppercase tracking-wide text-muted">
                Automatic Fixes
              </h4>
              <ul className="space-y-1.5 rounded-lg border border-line bg-raised p-3 text-xs text-fg">
                {run.report!.auto_fixes!.map((fx, idx) => (
                  <li key={idx} className="break-words">
                    <Badge>{fx.outcome}</Badge> {fx.action}{' '}
                    <span className="font-mono">{fx.target}</span>
                    {fx.detail && <span className="text-muted"> — {fx.detail}</span>}
                  </li>
                ))}
              </ul>
            </div>
          )}

          {/* Filed Tasks & Requests */}
          {((run.filed_issues?.length ?? 0) > 0 || (run.filed_requests?.length ?? 0) > 0) && (
            <div className="space-y-2">
              <h4 className="text-xs font-semibold uppercase tracking-wide text-muted">
                Filed Actions
              </h4>
              <div className="space-y-1.5 rounded-lg border border-line bg-raised p-3">
                {[...(run.filed_issues ?? []), ...(run.filed_requests ?? [])].map((item, idx) => (
                  <div
                    key={`${item.kind}-${item.key}-${idx}`}
                    className="flex flex-wrap items-center gap-2 text-xs"
                  >
                    <ToneBadge tone={item.kind === 'request' ? 'warn' : 'accent'}>
                      {item.kind}
                    </ToneBadge>
                    <KeyLink itemKey={item.key} kind={item.kind} />
                    <span className="min-w-0 flex-1 break-words text-fg">{item.title}</span>
                  </div>
                ))}
              </div>
            </div>
          )}

          {/* Haiku Coverage Verification */}
          {run.verification && (
            <div className="space-y-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h4 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wide text-muted">
                  <ShieldCheck className="size-3.5 text-accent" />
                  Haiku Coverage Verification
                </h4>
                <div className="flex flex-wrap items-center gap-1.5">
                  <ToneBadge tone={run.verification.all_checked ? 'ok' : 'warn'}>
                    {run.verification.checked_count}/{verifyChecks.length} verified (
                    {Math.round(run.verification.coverage_pct)}%)
                  </ToneBadge>
                  {run.verification.partial_count > 0 && (
                    <ToneBadge tone="warn">{run.verification.partial_count} partial</ToneBadge>
                  )}
                  {run.verification.missed_count > 0 && (
                    <ToneBadge tone="danger">{run.verification.missed_count} missed</ToneBadge>
                  )}
                </div>
              </div>

              <Progress
                value={run.verification.checked_count}
                max={Math.max(1, verifyChecks.length)}
                color={run.verification.all_checked ? 'var(--wp-ok)' : 'var(--wp-warn)'}
              />

              {run.verification.summary && (
                <p className="break-words text-xs text-muted">{run.verification.summary}</p>
              )}

              {verifyChecks.length > 0 && (
                <div className="overflow-x-auto rounded-lg border border-line">
                  <table className="w-full border-collapse text-left text-xs">
                    <thead>
                      <tr className="border-b border-line bg-sunken/60 text-[11px] text-subtle">
                        <th className="px-3 py-2 font-medium">Check ID</th>
                        <th className="px-3 py-2 font-medium">Status</th>
                        <th className="px-3 py-2 font-medium">Verifier Evidence</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-line">
                      {verifyChecks.map((cv) => {
                        const meta = verifyStatusMeta(cv.status)
                        return (
                          <tr key={cv.check_id}>
                            <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-fg">
                              {cv.check_id}
                            </td>
                            <td className="whitespace-nowrap px-3 py-2">
                              <ToneBadge tone={meta.tone}>{meta.label}</ToneBadge>
                            </td>
                            <td className="break-words px-3 py-2 text-muted">{cv.evidence}</td>
                          </tr>
                        )
                      })}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          )}

          {/* Graduations to Deterministic Checks */}
          {(run.report?.deterministic_graduations?.length ?? 0) > 0 && (
            <div className="space-y-2">
              <h4 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wide text-muted">
                <Sparkles className="size-3.5 text-accent" />
                Graduations to Deterministic Checks
              </h4>
              <div className="space-y-2">
                {run.report!.deterministic_graduations!.map((g, idx) => (
                  <div
                    key={`${g.title}-${idx}`}
                    className="space-y-1 rounded-lg border border-line bg-raised p-3 text-xs"
                  >
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="font-semibold text-fg">{g.title}</span>
                      {g.check_id && <Badge className="font-mono">{g.check_id}</Badge>}
                      {g.source && <Badge>{g.source}</Badge>}
                    </div>
                    <p className="break-words text-muted">{g.description}</p>
                  </div>
                ))}
              </div>
            </div>
          )}

          {/* Creative Observations */}
          {(run.report?.creative_observations?.length ?? 0) > 0 && (
            <div className="space-y-2">
              <h4 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wide text-muted">
                <Lightbulb className="size-3.5 text-warn" />
                Creative Observations
              </h4>
              <ul className="space-y-1.5 rounded-lg border border-line bg-raised p-3 text-xs text-fg">
                {run.report!.creative_observations!.map((obs, idx) => (
                  <li key={idx} className="flex items-start gap-2">
                    <span className="mt-1.5 size-1.5 shrink-0 rounded-full bg-accent" />
                    <span className="min-w-0 flex-1 break-words">{obs}</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      ) : null}
    </Section>
  )
}
