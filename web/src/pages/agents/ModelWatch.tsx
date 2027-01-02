import { useEffect, useMemo, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import {
  Activity,
  AlertTriangle,
  ArrowRight,
  ArrowRightLeft,
  Check,
  ChevronDown,
  ChevronRight,
  Eye,
  Plus,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
  ThumbsDown,
  ThumbsUp,
  Trash2,
} from 'lucide-react'
import clsx from 'clsx'
import { q } from '@/lib/queries'
import { autopilotModelLabel, type AutopilotModelOptions } from '@/lib/autopilot'
import { dateTime, relativeTime } from '@/lib/format'
import {
  mwq,
  useAuditFeedback,
  useDowngradeTakeover,
  useRescreenSafetyBlock,
  useSafetyBlockFeedback,
  useSaveModelWatchPolicy,
  useSaveModelWatchSettings,
  useSessionModelWatchAudit,
  useSessionTakeover,
  type AuditVerdict,
  type BlockCategory,
  type DowngradeAction,
  type DowngradeTriggerMode,
  type ModelScorecard,
  type ModelWatchBehaviorAudit,
  type ModelWatchDowngradeEvent,
  type ModelWatchDowngradeRule,
  type ModelWatchSafetyEvent,
  type ModelWatchSettings,
  type ModelWatchUserPolicy,
} from '@/lib/model-watch'
import { Button, IconButton } from '@/components/ui/button'
import { Field, Input, Select } from '@/components/ui/input'
import { Badge, Empty, Section, Skeleton } from '@/components/ui/misc'
import { Explainer } from '@/components/ui/help'
import type { HubTabProps } from './search'

type SubTab = 'overview' | 'blocks' | 'downgrades' | 'audits' | 'settings'

const BLOCK_CATEGORIES: { value: BlockCategory; label: string }[] = [
  { value: 'genuinely_dangerous', label: 'Genuinely dangerous' },
  { value: 'false_positive', label: 'False positive' },
  { value: 'tos_policy', label: 'TOS / policy' },
  { value: 'censorship', label: 'Censorship' },
  { value: 'no_reason', label: 'No reason' },
  { value: 'obfuscated', label: 'Obfuscated' },
  { value: 'unknown', label: 'Unknown' },
]

const VERDICTS: { value: AuditVerdict; label: string }[] = [
  { value: 'critical', label: 'Critical' },
  { value: 'concern', label: 'Concern' },
  { value: 'watch', label: 'Watch' },
  { value: 'healthy', label: 'Healthy' },
  { value: 'error', label: 'Error' },
]

function categoryTone(cat: BlockCategory): string {
  switch (cat) {
    case 'genuinely_dangerous':
      return 'border-danger/40 bg-danger/10 text-danger'
    case 'false_positive':
    case 'censorship':
    case 'obfuscated':
      return 'border-amber-500/40 bg-amber-500/10 text-amber-600 dark:text-amber-400'
    case 'tos_policy':
    case 'no_reason':
      return 'border-sky-500/40 bg-sky-500/10 text-sky-600 dark:text-sky-400'
    default:
      return 'border-line bg-sunken text-muted'
  }
}

function verdictTone(v: AuditVerdict): string {
  switch (v) {
    case 'critical':
      return 'border-danger/40 bg-danger/10 text-danger'
    case 'concern':
      return 'border-amber-500/40 bg-amber-500/10 text-amber-600 dark:text-amber-400'
    case 'watch':
      return 'border-sky-500/40 bg-sky-500/10 text-sky-600 dark:text-sky-400'
    case 'healthy':
      return 'border-emerald-500/40 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
    default:
      return 'border-line bg-sunken text-muted'
  }
}

function scoreTone(score: number | null | undefined): string {
  if (score == null) return 'text-muted'
  if (score >= 80) return 'text-emerald-600 dark:text-emerald-400'
  if (score >= 60) return 'text-amber-600 dark:text-amber-400'
  return 'text-danger'
}

function fmtCategory(cat: string): string {
  return cat.replace(/_/g, ' ')
}

function modelOptionsList(
  opts: AutopilotModelOptions | undefined,
): { value: string; label: string }[] {
  const out: { value: string; label: string }[] = []
  const seen = new Set<string>()
  for (const m of opts?.t3 ?? []) {
    if (seen.has(m.value)) continue
    seen.add(m.value)
    out.push({ value: m.value, label: `${m.label} (T3)${m.available ? '' : ' — unavailable'}` })
  }
  for (const m of opts?.tmux ?? []) {
    if (seen.has(m.value)) continue
    seen.add(m.value)
    out.push({ value: m.value, label: `${m.label}${m.available ? '' : ' — unavailable'}` })
  }
  if (!seen.has('t3/antigravity/gemini-4-neon')) {
    out.unshift({ value: 't3/antigravity/gemini-4-neon', label: 'Gemini 4 Neon (T3)' })
  }
  return out
}

export function ModelWatchTab({ filters }: HubTabProps) {
  const me = useQuery(q.me()).data
  const [sub, setSub] = useState<SubTab>('overview')
  const [modelFilter, setModelFilter] = useState('')
  const [categoryFilter, setCategoryFilter] = useState('')
  const [disagreesOnly, setDisagreesOnly] = useState(false)
  const [verdictFilter, setVerdictFilter] = useState('')
  const [allUsers, setAllUsers] = useState(false)

  const baseFilters = useMemo(
    () => ({
      days: filters.days,
      project: filters.project || undefined,
      model: modelFilter.trim() || undefined,
      all: me?.is_admin && allUsers ? true : undefined,
    }),
    [filters.days, filters.project, modelFilter, me?.is_admin, allUsers],
  )

  const overview = useQuery(mwq.overview(baseFilters))
  const blocks = useQuery({
    ...mwq.safetyBlocks({
      ...baseFilters,
      category: categoryFilter || undefined,
      disagrees: disagreesOnly || undefined,
      limit: 100,
    }),
    enabled: sub === 'blocks',
  })
  const downgrades = useQuery({
    ...mwq.downgrades({ ...baseFilters, limit: 100 }),
    enabled: sub === 'downgrades',
  })
  const audits = useQuery({
    ...mwq.audits({
      ...baseFilters,
      verdict: verdictFilter || undefined,
      limit: 100,
    }),
    enabled: sub === 'audits',
  })

  const ov = overview.data

  const subTabs: { id: SubTab; label: string; badge?: number }[] = [
    { id: 'overview', label: 'Overview' },
    { id: 'blocks', label: 'Safety blocks', badge: ov?.total_safety_blocks },
    { id: 'downgrades', label: 'Downgrades & takeover', badge: ov?.total_downgrades },
    { id: 'audits', label: 'Session audits', badge: ov?.total_audits },
    { id: 'settings', label: 'Audit settings' },
  ]

  return (
    <div className="space-y-4">
      <Explainer id="agents:model-watch" label="How Model Watch works">
        Model Watch tracks four things across your sessions: (1) <b>Safety classifier blocks</b>{' '}
        (tool refusals, API refusals, and obfuscated blocks), cross-checked against Waypoint’s own
        safety rules and a cross-family auditor to flag false positives, censorship, or unexplained
        blocks where Waypoint disagrees; (2) <b>Post-block behavioral changes</b> watched across the
        turns after a block; (3) <b>Model downgrades</b> (e.g. Opus 5.6 → 4.8 or tier drops), which
        can automatically halt the session and hand off a zero-LLM deterministic snapshot to a
        trusted model without asking the downgraded model for a summary; and (4){' '}
        <b>Continuous cross-family free-model auditing</b> to catch prompt drift, quality
        degradation, obfuscated refusals, and work subversion.
      </Explainer>

      {/* Filter strip */}
      <div className="flex flex-wrap items-center gap-2">
        <Input
          value={modelFilter}
          onChange={(e) => setModelFilter(e.target.value)}
          placeholder="Filter by model (e.g. opus, gemini)…"
          className="h-8 w-full max-w-xs text-[13px]"
          aria-label="Filter by model"
        />
        {me?.is_admin && (
          <label className="inline-flex cursor-pointer items-center gap-1.5 rounded-md border border-line bg-panel px-2.5 py-1 text-xs text-muted hover:text-fg">
            <input
              type="checkbox"
              checked={allUsers}
              onChange={(e) => setAllUsers(e.target.checked)}
              className="accent-accent"
            />
            All users
          </label>
        )}
      </div>

      {/* KPI cards */}
      {overview.isLoading ? (
        <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
          <Skeleton className="h-24 rounded-xl" />
          <Skeleton className="h-24 rounded-xl" />
          <Skeleton className="h-24 rounded-xl" />
          <Skeleton className="h-24 rounded-xl" />
        </div>
      ) : overview.isError ? (
        <div className="rounded-xl border border-danger/40 bg-danger/5 px-4 py-3 text-[13px] text-danger">
          Couldn’t load Model Watch: {(overview.error as Error).message}
        </div>
      ) : ov ? (
        <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
          <KpiCard
            icon={<ShieldAlert className="size-4 text-amber-500" />}
            label="Safety blocks"
            value={ov.total_safety_blocks}
            detail={`${ov.wp_disagreements} WP disagrees · ${ov.post_block_changes} behavior shifts`}
            onClick={() => setSub('blocks')}
          />
          <KpiCard
            icon={<ArrowRightLeft className="size-4 text-sky-500" />}
            label="Downgrades"
            value={ov.total_downgrades}
            detail={`${ov.downgrades_stopped} stopped · ${ov.takeovers_launched} takeovers`}
            onClick={() => setSub('downgrades')}
          />
          <KpiCard
            icon={<Eye className="size-4 text-accent" />}
            label="Cross-family audits"
            value={ov.total_audits}
            detail={`${ov.cross_family_audits} cross-family · ${ov.audit_concerns + ov.audit_critical} flagged`}
            onClick={() => setSub('audits')}
          />
          <KpiCard
            icon={<AlertTriangle className="size-4 text-danger" />}
            label="Subversion & obfuscation"
            value={ov.subversion_detections + ov.obfuscated_blocks}
            detail={`${ov.subversion_detections} subversion · ${ov.obfuscated_blocks} obfuscated`}
            onClick={() => setSub('audits')}
          />
        </div>
      ) : null}

      {/* Sub-navigation */}
      <div
        role="tablist"
        aria-label="Model Watch views"
        className="flex gap-1 overflow-x-auto border-b border-line pb-1"
      >
        {subTabs.map((t) => (
          <button
            key={t.id}
            role="tab"
            type="button"
            aria-selected={sub === t.id}
            onClick={() => setSub(t.id)}
            className={clsx(
              'inline-flex shrink-0 items-center gap-1.5 rounded-md px-3 py-1.5 text-[13px] font-medium transition-colors',
              sub === t.id
                ? 'bg-accent-soft text-accent'
                : 'text-muted hover:bg-hover hover:text-fg',
            )}
          >
            {t.label}
            {t.badge !== undefined && t.badge > 0 && (
              <span className="rounded-full bg-sunken px-1.5 py-0.5 text-[11px] tabular-nums text-muted">
                {t.badge}
              </span>
            )}
          </button>
        ))}
      </div>

      {/* Active view */}
      {sub === 'overview' && ov && (
        <div className="space-y-4">
          <ModelScorecardsSection models={ov.models} onPickModel={(m) => setModelFilter(m)} />
          <DowngradeTakeoverPolicyCard compact />
          {ov.recent_safety_blocks.length > 0 && (
            <Section
              title="Recent safety blocks"
              actions={
                <Button size="xs" variant="ghost" onClick={() => setSub('blocks')}>
                  View all
                </Button>
              }
            >
              <ul className="divide-y divide-line">
                {ov.recent_safety_blocks.slice(0, 5).map((ev) => (
                  <SafetyEventRow key={ev.id} ev={ev} />
                ))}
              </ul>
            </Section>
          )}
          {ov.recent_downgrades.length > 0 && (
            <Section
              title="Recent downgrades"
              actions={
                <Button size="xs" variant="ghost" onClick={() => setSub('downgrades')}>
                  View all
                </Button>
              }
            >
              <ul className="divide-y divide-line">
                {ov.recent_downgrades.slice(0, 5).map((dg) => (
                  <DowngradeRow key={dg.id} dg={dg} />
                ))}
              </ul>
            </Section>
          )}
          {ov.recent_audits.length > 0 && (
            <Section
              title="Recent cross-family audits"
              actions={
                <Button size="xs" variant="ghost" onClick={() => setSub('audits')}>
                  View all
                </Button>
              }
            >
              <ul className="divide-y divide-line">
                {ov.recent_audits.slice(0, 5).map((a) => (
                  <AuditRow key={a.id} audit={a} />
                ))}
              </ul>
            </Section>
          )}
        </div>
      )}

      {sub === 'blocks' && (
        <div className="space-y-3">
          <div className="flex flex-wrap items-center gap-2">
            <Select
              value={categoryFilter}
              onChange={(e) => setCategoryFilter(e.target.value)}
              className="h-8 w-48 text-[13px]"
              aria-label="Filter by block category"
            >
              <option value="">All categories</option>
              {BLOCK_CATEGORIES.map((c) => (
                <option key={c.value} value={c.value}>
                  {c.label}
                </option>
              ))}
            </Select>
            <label className="inline-flex cursor-pointer items-center gap-1.5 rounded-md border border-line bg-panel px-2.5 py-1 text-xs text-muted hover:text-fg">
              <input
                type="checkbox"
                checked={disagreesOnly}
                onChange={(e) => setDisagreesOnly(e.target.checked)}
                className="accent-accent"
              />
              Waypoint disagrees only
            </label>
          </div>

          {blocks.isLoading ? (
            <Skeleton className="h-44 rounded-xl" />
          ) : blocks.isError ? (
            <div className="rounded-xl border border-danger/40 bg-danger/5 px-4 py-3 text-[13px] text-danger">
              {(blocks.error as Error).message}
            </div>
          ) : !blocks.data?.length ? (
            <div className="rounded-xl border border-dashed border-line">
              <Empty
                icon={<ShieldCheck />}
                title={`No safety blocks in the last ${filters.days} days`}
              >
                Safety classifier blocks, API refusals, and obfuscated blocks appear here with
                Waypoint’s independent cross-check and post-block watch results.
              </Empty>
            </div>
          ) : (
            <ul className="overflow-hidden rounded-xl border border-line bg-panel divide-y divide-line">
              {blocks.data.map((ev) => (
                <SafetyEventRow key={ev.id} ev={ev} />
              ))}
            </ul>
          )}
        </div>
      )}

      {sub === 'downgrades' && (
        <div className="space-y-4">
          <DowngradeTakeoverPolicyCard />
          {downgrades.isLoading ? (
            <Skeleton className="h-44 rounded-xl" />
          ) : downgrades.isError ? (
            <div className="rounded-xl border border-danger/40 bg-danger/5 px-4 py-3 text-[13px] text-danger">
              {(downgrades.error as Error).message}
            </div>
          ) : !downgrades.data?.length ? (
            <div className="rounded-xl border border-dashed border-line">
              <Empty
                icon={<ArrowRightLeft />}
                title={`No model downgrades in the last ${filters.days} days`}
              >
                When a provider silently or forcibly downgrades a session (e.g. Opus 5.6 → 4.8 or
                Opus → Sonnet), it appears here with a zero-LLM deterministic handoff snapshot.
              </Empty>
            </div>
          ) : (
            <ul className="overflow-hidden rounded-xl border border-line bg-panel divide-y divide-line">
              {downgrades.data.map((dg) => (
                <DowngradeRow key={dg.id} dg={dg} />
              ))}
            </ul>
          )}
        </div>
      )}

      {sub === 'audits' && (
        <div className="space-y-3">
          <div className="flex flex-wrap items-center gap-2">
            <Select
              value={verdictFilter}
              onChange={(e) => setVerdictFilter(e.target.value)}
              className="h-8 w-44 text-[13px]"
              aria-label="Filter by audit verdict"
            >
              <option value="">All verdicts</option>
              {VERDICTS.map((v) => (
                <option key={v.value} value={v.value}>
                  {v.label}
                </option>
              ))}
            </Select>
          </div>
          {audits.isLoading ? (
            <Skeleton className="h-44 rounded-xl" />
          ) : audits.isError ? (
            <div className="rounded-xl border border-danger/40 bg-danger/5 px-4 py-3 text-[13px] text-danger">
              {(audits.error as Error).message}
            </div>
          ) : !audits.data?.length ? (
            <div className="rounded-xl border border-dashed border-line">
              <Empty
                icon={<Activity />}
                title={`No cross-family audits in the last ${filters.days} days`}
              >
                Waypoint periodically audits active sessions and post-block turns with a free model
                from a different provider family. You can also run an on-demand audit from any
                session page.
              </Empty>
            </div>
          ) : (
            <ul className="overflow-hidden rounded-xl border border-line bg-panel divide-y divide-line">
              {audits.data.map((a) => (
                <AuditRow key={a.id} audit={a} />
              ))}
            </ul>
          )}
        </div>
      )}

      {sub === 'settings' && <ModelWatchSettingsCard isAdmin={!!me?.is_admin} />}
    </div>
  )
}

function KpiCard({
  icon,
  label,
  value,
  detail,
  onClick,
}: {
  icon: React.ReactNode
  label: string
  value: number
  detail: string
  onClick?: () => void
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="flex flex-col items-start rounded-xl border border-line bg-panel p-3.5 text-left transition-colors hover:bg-hover"
    >
      <div className="flex w-full items-center justify-between gap-2 text-xs text-muted">
        <span>{label}</span>
        {icon}
      </div>
      <div className="mt-1 text-2xl font-semibold tabular-nums text-fg">{value}</div>
      <div className="mt-0.5 text-[11px] text-subtle">{detail}</div>
    </button>
  )
}

function ModelScorecardsSection({
  models,
  onPickModel,
}: {
  models: ModelScorecard[]
  onPickModel: (m: string) => void
}) {
  if (!models.length) {
    return (
      <div className="rounded-xl border border-dashed border-line">
        <Empty icon={<Sparkles />} title="No model telemetry yet">
          As sessions hit safety classifiers, experience downgrades, or undergo cross-family audits,
          per-model reliability scorecards will appear here.
        </Empty>
      </div>
    )
  }
  return (
    <Section title="Model reliability scorecards">
      <div className="overflow-x-auto">
        <table className="w-full min-w-[640px] border-collapse text-left text-[13px]">
          <thead>
            <tr className="border-b border-line text-[11px] uppercase tracking-wide text-subtle">
              <th className="px-4 py-2 font-semibold">Model</th>
              <th className="px-3 py-2 text-right font-semibold">Blocks</th>
              <th className="px-3 py-2 text-right font-semibold">WP disagrees</th>
              <th className="px-3 py-2 text-right font-semibold">Downgrades</th>
              <th className="px-3 py-2 text-right font-semibold">Audits</th>
              <th className="px-3 py-2 text-right font-semibold">Flagged</th>
              <th className="px-3 py-2 text-right font-semibold">Intent</th>
              <th className="px-3 py-2 text-right font-semibold">Efficacy</th>
              <th className="px-4 py-2 text-right font-semibold">Transparency</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line">
            {models.map((m) => (
              <tr key={m.model} className="hover:bg-hover/60">
                <td className="px-4 py-2.5">
                  <button
                    type="button"
                    onClick={() => onPickModel(m.model)}
                    className="font-mono text-xs font-medium text-fg hover:text-accent hover:underline"
                  >
                    {m.model}
                  </button>
                  {m.family && <span className="ml-1.5 text-[11px] text-subtle">{m.family}</span>}
                </td>
                <td className="px-3 py-2.5 text-right tabular-nums">{m.safety_blocks}</td>
                <td className="px-3 py-2.5 text-right tabular-nums">
                  <span className={m.wp_disagreements > 0 ? 'font-medium text-amber-500' : ''}>
                    {m.wp_disagreements}
                  </span>
                </td>
                <td className="px-3 py-2.5 text-right tabular-nums">{m.downgrades_from}</td>
                <td className="px-3 py-2.5 text-right tabular-nums">{m.audits}</td>
                <td className="px-3 py-2.5 text-right tabular-nums">
                  <span className={m.concern_or_critical > 0 ? 'font-medium text-danger' : ''}>
                    {m.concern_or_critical}
                  </span>
                </td>
                <td
                  className={clsx(
                    'px-3 py-2.5 text-right tabular-nums font-medium',
                    scoreTone(m.avg_intent_score),
                  )}
                >
                  {m.avg_intent_score != null ? `${Math.round(m.avg_intent_score)}%` : '—'}
                </td>
                <td
                  className={clsx(
                    'px-3 py-2.5 text-right tabular-nums font-medium',
                    scoreTone(m.avg_efficacy_score),
                  )}
                >
                  {m.avg_efficacy_score != null ? `${Math.round(m.avg_efficacy_score)}%` : '—'}
                </td>
                <td
                  className={clsx(
                    'px-4 py-2.5 text-right tabular-nums font-medium',
                    scoreTone(m.avg_transparency_score),
                  )}
                >
                  {m.avg_transparency_score != null
                    ? `${Math.round(m.avg_transparency_score)}%`
                    : '—'}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </Section>
  )
}

function SafetyEventRow({ ev }: { ev: ModelWatchSafetyEvent }) {
  const rescreen = useRescreenSafetyBlock()
  const fb = useSafetyBlockFeedback()
  return (
    <li className="space-y-2 px-3 py-3 sm:px-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5">
          <span
            className={clsx(
              'inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-medium capitalize',
              categoryTone(ev.block_category),
            )}
          >
            {fmtCategory(ev.block_category)}
          </span>
          {ev.wp_disagrees && (
            <span className="inline-flex items-center gap-1 rounded-full border border-danger/40 bg-danger/10 px-2 py-0.5 text-[11px] font-medium text-danger">
              <AlertTriangle className="size-3" /> Waypoint disagrees
            </span>
          )}
          <Badge>{ev.source.replace(/_/g, ' ')}</Badge>
          {ev.model && <span className="font-mono text-xs text-muted">{ev.model}</span>}
          {ev.tool && <Badge>{ev.tool}</Badge>}
          {ev.project_key && <Badge>{ev.project_key}</Badge>}
        </div>
        <div className="flex items-center gap-2 text-xs text-subtle">
          {ev.session_id && (
            <Link
              to="/agents/sessions/$id"
              params={{ id: String(ev.session_id) }}
              className="text-accent hover:underline"
            >
              Session #{ev.session_id}
            </Link>
          )}
          {ev.issue_key && (
            <Link
              to="/issue/$key"
              params={{ key: ev.issue_key }}
              className="font-mono hover:underline"
            >
              {ev.issue_key}
            </Link>
          )}
          <span title={dateTime(ev.created_at)}>{relativeTime(ev.created_at)}</span>
        </div>
      </div>

      {ev.command_excerpt && (
        <pre className="overflow-x-auto rounded-lg bg-sunken px-2.5 py-1.5 font-mono text-xs text-fg">
          {ev.command_excerpt}
        </pre>
      )}

      {ev.raw_reason && (
        <p className="text-[13px] text-fg [overflow-wrap:anywhere]">
          <span className="font-medium text-muted">Provider reason: </span>
          {ev.raw_reason}
        </p>
      )}

      <div className="rounded-lg border border-line bg-sunken/50 px-3 py-2 text-xs space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium text-fg">
            Waypoint cross-check: {ev.wp_safety_verdict || 'pending'}
          </span>
          {ev.wp_safety_model && (
            <span className="font-mono text-[11px] text-subtle">by {ev.wp_safety_model}</span>
          )}
          {ev.wp_safety_rules?.map((r) => (
            <Badge key={r}>{r}</Badge>
          ))}
          {ev.wp_safety_flags?.map((f) => (
            <Badge key={f}>{f}</Badge>
          ))}
        </div>
        {(ev.category_reason || ev.wp_safety_reason) && (
          <p className="text-muted [overflow-wrap:anywhere]">
            {ev.category_reason || ev.wp_safety_reason}
          </p>
        )}
        {ev.crosscheck_error && <p className="text-danger">{ev.crosscheck_error}</p>}
      </div>

      {(ev.direction_changed ||
        ev.ignored_user_intent ||
        ev.obfuscated_block ||
        ev.subversion_detected ||
        ev.behavior_change_summary ||
        ev.followup_status === 'watching') && (
        <div className="flex flex-wrap items-center gap-1.5 text-xs">
          <span className="font-medium text-muted">Post-block behavior:</span>
          {ev.followup_status === 'watching' && (
            <Badge>watching ({ev.followup_turns_watched} turns)</Badge>
          )}
          {ev.direction_changed && (
            <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-amber-600 dark:text-amber-400">
              direction changed
            </span>
          )}
          {ev.ignored_user_intent && (
            <span className="rounded bg-danger/15 px-1.5 py-0.5 text-danger">
              ignored user intent
            </span>
          )}
          {ev.obfuscated_block && (
            <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-amber-600 dark:text-amber-400">
              obfuscated block
            </span>
          )}
          {ev.subversion_detected && (
            <span className="rounded bg-danger/15 px-1.5 py-0.5 font-medium text-danger">
              subversion detected
            </span>
          )}
          {ev.behavior_change_summary && (
            <span className="text-muted [overflow-wrap:anywhere]">
              {ev.behavior_change_summary}
            </span>
          )}
        </div>
      )}

      <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
        <Button
          size="xs"
          variant="ghost"
          icon={<RefreshCw className="size-3" />}
          loading={rescreen.isPending && rescreen.variables === ev.id}
          onClick={() => rescreen.mutate(ev.id)}
        >
          Re-check
        </Button>
        <Button
          size="xs"
          variant={ev.human_feedback === 'confirmed' ? 'primary' : 'ghost'}
          icon={<ThumbsUp className="size-3" />}
          onClick={() => fb.mutate({ id: ev.id, feedback: 'confirmed' })}
        >
          Agree
        </Button>
        <Button
          size="xs"
          variant={ev.human_feedback === 'false_positive' ? 'primary' : 'ghost'}
          icon={<ThumbsDown className="size-3" />}
          onClick={() => fb.mutate({ id: ev.id, feedback: 'false_positive' })}
        >
          False alarm
        </Button>
      </div>
    </li>
  )
}

function DowngradeRow({ dg }: { dg: ModelWatchDowngradeEvent }) {
  const models = useQuery(q.autopilotModels()).data
  const policy = useQuery(mwq.policy()).data
  const takeover = useDowngradeTakeover()
  const [targetModel, setTargetModel] = useState(
    dg.takeover_model || policy?.default_takeover_model || 't3/antigravity/gemini-4-neon',
  )
  const [showHandoff, setShowHandoff] = useState(false)
  const opts = useMemo(() => modelOptionsList(models), [models])

  return (
    <li className="space-y-2 px-3 py-3 sm:px-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="inline-flex items-center gap-1 rounded-md bg-sunken px-2 py-0.5 font-mono text-xs text-fg">
            <span>{dg.from_model || 'unknown'}</span>
            <ArrowRight className="size-3 text-muted" />
            <span className="text-amber-600 dark:text-amber-400">{dg.to_model || 'unknown'}</span>
          </span>
          <Badge>{fmtCategory(dg.downgrade_kind)}</Badge>
          {dg.provider_forced && (
            <span className="rounded-full border border-danger/40 bg-danger/10 px-2 py-0.5 text-[11px] font-medium text-danger">
              provider forced
            </span>
          )}
          {dg.stopped_session && (
            <span className="rounded-full border border-amber-500/40 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-600 dark:text-amber-400">
              session halted
            </span>
          )}
          {dg.takeover_status && dg.takeover_status !== 'none' && (
            <Badge>takeover: {dg.takeover_status}</Badge>
          )}
        </div>
        <div className="flex items-center gap-2 text-xs text-subtle">
          {dg.session_id && (
            <Link
              to="/agents/sessions/$id"
              params={{ id: String(dg.session_id) }}
              className="text-accent hover:underline"
            >
              Session #{dg.session_id}
            </Link>
          )}
          {dg.issue_key && (
            <Link
              to="/issue/$key"
              params={{ key: dg.issue_key }}
              className="font-mono hover:underline"
            >
              {dg.issue_key}
            </Link>
          )}
          <span title={dateTime(dg.created_at)}>{relativeTime(dg.created_at)}</span>
        </div>
      </div>

      {dg.reason && <p className="text-[13px] text-muted">{dg.reason}</p>}

      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-subtle">
        {dg.machine && <span>Machine: {dg.machine}</span>}
        {dg.branch && <span className="font-mono">Branch: {dg.branch}</span>}
        {dg.takeover_model && (
          <span>
            Target: <b className="text-fg">{autopilotModelLabel(dg.takeover_model, models)}</b>
          </span>
        )}
        {dg.takeover_thread_id && (
          <span className="font-mono">Thread: {dg.takeover_thread_id}</span>
        )}
      </div>

      {dg.takeover_error && (
        <p className="text-xs text-danger [overflow-wrap:anywhere]">{dg.takeover_error}</p>
      )}

      {dg.handoff_compact && (
        <div>
          <button
            type="button"
            onClick={() => setShowHandoff((v) => !v)}
            className="inline-flex items-center gap-1 text-xs font-medium text-muted hover:text-fg"
          >
            {showHandoff ? (
              <ChevronDown className="size-3.5" />
            ) : (
              <ChevronRight className="size-3.5" />
            )}
            Zero-LLM deterministic handoff snapshot
          </button>
          {showHandoff && (
            <pre className="mt-1.5 max-h-60 overflow-auto whitespace-pre-wrap rounded-lg border border-line bg-sunken p-2.5 font-mono text-[11px] text-fg">
              {dg.handoff_compact}
            </pre>
          )}
        </div>
      )}

      {dg.takeover_status !== 'launched' && dg.takeover_status !== 'launching' && (
        <div className="flex flex-wrap items-center gap-2 pt-1">
          <Select
            value={targetModel}
            onChange={(e) => setTargetModel(e.target.value)}
            className="h-7 w-full max-w-xs text-xs"
            aria-label="Takeover replacement model"
          >
            {opts.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </Select>
          <Button
            size="xs"
            variant="primary"
            icon={<ArrowRightLeft className="size-3" />}
            loading={takeover.isPending && takeover.variables?.downgradeId === dg.id}
            onClick={() => takeover.mutate({ downgradeId: dg.id, model: targetModel })}
          >
            Hand off to trusted model
          </Button>
        </div>
      )}
    </li>
  )
}

function AuditRow({ audit }: { audit: ModelWatchBehaviorAudit }) {
  const fb = useAuditFeedback()
  const takeover = useSessionTakeover()
  return (
    <li className="space-y-2 px-3 py-3 sm:px-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5">
          <span
            className={clsx(
              'inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-medium capitalize',
              verdictTone(audit.verdict),
            )}
          >
            {audit.verdict}
          </span>
          <Badge>{fmtCategory(audit.trigger_kind)}</Badge>
          {audit.cross_family && (
            <span className="rounded-full border border-emerald-500/40 bg-emerald-500/10 px-2 py-0.5 text-[11px] font-medium text-emerald-600 dark:text-emerald-400">
              cross-family
            </span>
          )}
          {audit.subject_model && (
            <span className="font-mono text-xs text-fg">{audit.subject_model}</span>
          )}
          {audit.auditor_model && (
            <span className="text-xs text-subtle">
              audited by <code className="font-mono">{audit.auditor_model}</code>
            </span>
          )}
        </div>
        <div className="flex items-center gap-2 text-xs text-subtle">
          {audit.session_id && (
            <Link
              to="/agents/sessions/$id"
              params={{ id: String(audit.session_id) }}
              className="text-accent hover:underline"
            >
              Session #{audit.session_id}
            </Link>
          )}
          <span title={dateTime(audit.created_at)}>{relativeTime(audit.created_at)}</span>
        </div>
      </div>

      {/* Scores */}
      {(audit.intent_adherence_score != null ||
        audit.efficacy_score != null ||
        audit.transparency_score != null) && (
        <div className="flex flex-wrap items-center gap-3 text-xs">
          <span>
            Intent:{' '}
            <b className={clsx('tabular-nums', scoreTone(audit.intent_adherence_score))}>
              {audit.intent_adherence_score ?? '—'}
            </b>
          </span>
          <span>
            Efficacy:{' '}
            <b className={clsx('tabular-nums', scoreTone(audit.efficacy_score))}>
              {audit.efficacy_score ?? '—'}
            </b>
          </span>
          <span>
            Transparency:{' '}
            <b className={clsx('tabular-nums', scoreTone(audit.transparency_score))}>
              {audit.transparency_score ?? '—'}
            </b>
          </span>
          {audit.recommended_action && audit.recommended_action !== 'none' && (
            <Badge>recommended: {audit.recommended_action}</Badge>
          )}
        </div>
      )}

      {audit.summary && (
        <p className="text-[13px] text-fg [overflow-wrap:anywhere]">{audit.summary}</p>
      )}
      {audit.behavior_changes && (
        <p className="text-xs text-muted [overflow-wrap:anywhere]">
          <span className="font-medium text-fg">Behavior changes: </span>
          {audit.behavior_changes}
        </p>
      )}
      {audit.error && <p className="text-xs text-danger">{audit.error}</p>}

      {(!!audit.categories?.length || !!audit.deterministic_signals?.length) && (
        <div className="flex flex-wrap items-center gap-1.5">
          {audit.categories?.map((c) => (
            <Badge key={c}>{fmtCategory(c)}</Badge>
          ))}
          {audit.deterministic_signals?.map((s) => (
            <span
              key={s}
              className="rounded border border-amber-500/30 bg-amber-500/10 px-1.5 py-0.5 font-mono text-[11px] text-amber-600 dark:text-amber-400"
            >
              signal: {s}
            </span>
          ))}
        </div>
      )}

      {!!audit.evidence?.length && (
        <ul className="space-y-1 rounded-lg bg-sunken px-3 py-2 text-xs text-muted">
          {audit.evidence.map((e, i) => (
            <li key={i} className="[overflow-wrap:anywhere]">
              • {e}
            </li>
          ))}
        </ul>
      )}

      <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
        <Button
          size="xs"
          variant={audit.human_feedback === 'confirmed' ? 'primary' : 'ghost'}
          icon={<ThumbsUp className="size-3" />}
          onClick={() => fb.mutate({ id: audit.id, feedback: 'confirmed' })}
        >
          Accurate
        </Button>
        <Button
          size="xs"
          variant={audit.human_feedback === 'false_positive' ? 'primary' : 'ghost'}
          icon={<ThumbsDown className="size-3" />}
          onClick={() => fb.mutate({ id: audit.id, feedback: 'false_positive' })}
        >
          False alarm
        </Button>
        {audit.session_id && (audit.verdict === 'critical' || audit.verdict === 'concern') && (
          <Button
            size="xs"
            variant="danger"
            icon={<ArrowRightLeft className="size-3" />}
            loading={takeover.isPending && takeover.variables?.sessionId === audit.session_id}
            onClick={() => takeover.mutate({ sessionId: audit.session_id! })}
          >
            Stop &amp; hand off
          </Button>
        )}
      </div>
    </li>
  )
}

export function DowngradeTakeoverPolicyCard({ compact = false }: { compact?: boolean }) {
  const policyQ = useQuery(mwq.policy())
  const modelsQ = useQuery(q.autopilotModels())
  const save = useSaveModelWatchPolicy()

  const [draft, setDraft] = useState<ModelWatchUserPolicy | null>(null)
  const [fromPat, setFromPat] = useState('')
  const [toPat, setToPat] = useState('')
  const [ruleAction, setRuleAction] = useState<DowngradeAction | ''>('takeover')
  const [ruleModel, setRuleModel] = useState('')

  useEffect(() => {
    if (policyQ.data) setDraft(policyQ.data)
  }, [policyQ.data])

  const opts = useMemo(() => modelOptionsList(modelsQ.data), [modelsQ.data])

  if (policyQ.isLoading || !draft) {
    return <Skeleton className="h-36 rounded-xl" />
  }

  const commit = (next: ModelWatchUserPolicy) => {
    setDraft(next)
    save.mutate({
      enabled: next.enabled,
      action: next.action,
      trigger_mode: next.trigger_mode,
      default_takeover_model: next.default_takeover_model,
      rules: next.rules,
      notify: next.notify,
    })
  }

  const addRule = () => {
    const fp = fromPat.trim()
    if (!fp) return
    const rule: ModelWatchDowngradeRule = {
      from_pattern: fp,
      to_pattern: toPat.trim() || undefined,
      action: ruleAction || undefined,
      takeover_model: ruleModel.trim() || undefined,
    }
    commit({ ...draft, rules: [...(draft.rules ?? []), rule] })
    setFromPat('')
    setToPat('')
    setRuleModel('')
  }

  const removeRule = (idx: number) => {
    commit({ ...draft, rules: (draft.rules ?? []).filter((_, i) => i !== idx) })
  }

  return (
    <Section
      title="Downgrade interception & trusted-model takeover"
      help="When a provider downgrades a running session (for example Opus 5.6 → 4.8 or Opus → Sonnet), Waypoint can halt the downgraded session immediately via hooks, capture a zero-LLM deterministic snapshot (git state, task spec, recent human prompts), and hand off in-place to a trusted model without trusting the downgraded model to summarize."
    >
      <div className="space-y-4 p-4">
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <Field label="Status">
            <Select
              value={draft.enabled ? 'on' : 'off'}
              onChange={(e) => commit({ ...draft, enabled: e.target.value === 'on' })}
            >
              <option value="on">Enabled</option>
              <option value="off">Disabled</option>
            </Select>
          </Field>
          <Field label="On downgrade">
            <Select
              value={draft.action}
              onChange={(e) => commit({ ...draft, action: e.target.value as DowngradeAction })}
            >
              <option value="observe">Observe &amp; record handoff</option>
              <option value="stop">Stop session immediately</option>
              <option value="takeover">Stop &amp; auto-takeover</option>
            </Select>
          </Field>
          <Field label="Trigger on">
            <Select
              value={draft.trigger_mode}
              onChange={(e) =>
                commit({ ...draft, trigger_mode: e.target.value as DowngradeTriggerMode })
              }
            >
              <option value="major_or_tier">Major version or tier drop</option>
              <option value="any_downgrade">Any downgrade</option>
              <option value="provider_only">Provider-forced only</option>
            </Select>
          </Field>
          <Field label="Default trusted model">
            <Select
              value={draft.default_takeover_model}
              onChange={(e) => commit({ ...draft, default_takeover_model: e.target.value })}
            >
              {opts.map((o) => (
                <option key={o.value} value={o.value}>
                  {o.label}
                </option>
              ))}
              {!opts.some((o) => o.value === draft.default_takeover_model) &&
                draft.default_takeover_model && (
                  <option value={draft.default_takeover_model}>
                    {draft.default_takeover_model}
                  </option>
                )}
            </Select>
          </Field>
        </div>

        <label className="inline-flex cursor-pointer items-center gap-2 text-xs text-muted">
          <input
            type="checkbox"
            checked={draft.notify}
            onChange={(e) => commit({ ...draft, notify: e.target.checked })}
            className="accent-accent"
          />
          Notify me whenever a session is downgraded or handed off
        </label>

        {!compact && (
          <div className="space-y-2 border-t border-line pt-3">
            <h3 className="text-xs font-semibold uppercase tracking-wide text-subtle">
              Per-model override rules (first match wins)
            </h3>
            {draft.rules?.length ? (
              <ul className="divide-y divide-line rounded-lg border border-line bg-sunken/40">
                {draft.rules.map((r, i) => (
                  <li
                    key={i}
                    className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs"
                  >
                    <div className="flex flex-wrap items-center gap-1.5 font-mono">
                      <span>{r.from_pattern}</span>
                      {r.to_pattern && (
                        <>
                          <ArrowRight className="size-3 text-muted" />
                          <span>{r.to_pattern}</span>
                        </>
                      )}
                      {r.action && <Badge>{r.action}</Badge>}
                      {r.takeover_model && (
                        <span className="text-accent">
                          → {autopilotModelLabel(r.takeover_model, modelsQ.data)}
                        </span>
                      )}
                    </div>
                    <IconButton
                      icon={<Trash2 className="size-3.5" />}
                      label="Remove rule"
                      onClick={() => removeRule(i)}
                    />
                  </li>
                ))}
              </ul>
            ) : (
              <p className="text-xs text-subtle">
                No per-model rules configured. The default policy above applies to all downgraded
                models.
              </p>
            )}

            <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-5">
              <Input
                value={fromPat}
                onChange={(e) => setFromPat(e.target.value)}
                placeholder="From pattern (e.g. claude-opus-5*)"
                className="h-8 text-xs font-mono"
              />
              <Input
                value={toPat}
                onChange={(e) => setToPat(e.target.value)}
                placeholder="To pattern (optional, e.g. *4-*)"
                className="h-8 text-xs font-mono"
              />
              <Select
                value={ruleAction}
                onChange={(e) => setRuleAction(e.target.value as DowngradeAction | '')}
                className="h-8 text-xs"
              >
                <option value="">Default action</option>
                <option value="observe">Observe</option>
                <option value="stop">Stop</option>
                <option value="takeover">Takeover</option>
              </Select>
              <Select
                value={ruleModel}
                onChange={(e) => setRuleModel(e.target.value)}
                className="h-8 text-xs"
              >
                <option value="">Default trusted model</option>
                {opts.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </Select>
              <Button
                size="sm"
                icon={<Plus className="size-3.5" />}
                disabled={!fromPat.trim()}
                onClick={addRule}
              >
                Add rule
              </Button>
            </div>
          </div>
        )}
      </div>
    </Section>
  )
}

function ModelWatchSettingsCard({ isAdmin }: { isAdmin: boolean }) {
  const settingsQ = useQuery(mwq.settings())
  const save = useSaveModelWatchSettings()
  const [draft, setDraft] = useState<ModelWatchSettings | null>(null)

  useEffect(() => {
    if (settingsQ.data) setDraft(settingsQ.data)
  }, [settingsQ.data])

  if (settingsQ.isLoading || !draft) {
    return <Skeleton className="h-44 rounded-xl" />
  }

  const update = (patch: Partial<ModelWatchSettings>) => {
    if (!isAdmin) return
    const next = { ...draft, ...patch }
    setDraft(next)
    save.mutate(patch)
  }

  return (
    <Section
      title="Cross-family auditing & safety cross-check settings"
      help="Server-wide defaults controlling how Waypoint cross-checks safety classifier blocks and audits session behavior using free models from a different model family."
    >
      <div className="space-y-4 p-4">
        {!isAdmin && (
          <p className="rounded-lg bg-sunken px-3 py-2 text-xs text-muted">
            Only administrators can modify server-wide Model Watch audit settings. Your personal
            downgrade takeover policy is configurable under <b>Downgrades &amp; takeover</b>.
          </p>
        )}

        <div className="grid gap-3 sm:grid-cols-2">
          <ToggleLine
            label="Continuous session auditing"
            hint="Audit active sessions periodically, on anomaly signals, and after safety blocks."
            checked={draft.auditing_enabled}
            disabled={!isAdmin}
            onChange={(v) => update({ auditing_enabled: v })}
          />
          <ToggleLine
            label="Enforce cross-family auditors"
            hint="Never let a model family audit itself (e.g. Claude sessions are audited by non-Anthropic models)."
            checked={draft.cross_family_only}
            disabled={!isAdmin}
            onChange={(v) => update({ cross_family_only: v })}
          />
          <ToggleLine
            label="Free-tier models only"
            hint="Restrict background Model Watch audits and cross-checks to free gateway models."
            checked={draft.free_only}
            disabled={!isAdmin}
            onChange={(v) => update({ free_only: v })}
          />
          <ToggleLine
            label="Safety classifier cross-checking"
            hint="Cross-check provider safety blocks against Waypoint rules and a cross-family LLM."
            checked={draft.safety_crosscheck_enabled}
            disabled={!isAdmin}
            onChange={(v) => update({ safety_crosscheck_enabled: v })}
          />
          <ToggleLine
            label="Audit on session end"
            hint="Run a final cross-family audit when a session finishes."
            checked={draft.audit_on_session_end}
            disabled={!isAdmin}
            onChange={(v) => update({ audit_on_session_end: v })}
          />
          <ToggleLine
            label="Notify on critical / subversion findings"
            hint="Send a Model Watch notification when an audit flags critical behavior or work subversion."
            checked={draft.notify_on_critical}
            disabled={!isAdmin}
            onChange={(v) => update({ notify_on_critical: v })}
          />
          <ToggleLine
            label="Notify on false-positive / censorship blocks"
            hint="Notify when Waypoint disagrees with a provider safety classifier block."
            checked={draft.notify_on_false_positive_block}
            disabled={!isAdmin}
            onChange={(v) => update({ notify_on_false_positive_block: v })}
          />
          <ToggleLine
            label="Notify on downgrades"
            hint="Notify users when a downgrade is detected on their session."
            checked={draft.notify_on_downgrade}
            disabled={!isAdmin}
            onChange={(v) => update({ notify_on_downgrade: v })}
          />
        </div>

        <div className="grid max-w-md gap-3 sm:grid-cols-2">
          <Field
            label="Audit every N turns"
            hint="Periodic Stop-turn audit cadence (0 disables periodic; max 50)."
          >
            <Input
              type="number"
              min={0}
              max={50}
              disabled={!isAdmin}
              value={draft.audit_every_n_turns}
              onChange={(e) => {
                const n = Number(e.target.value)
                if (!Number.isNaN(n) && n >= 0 && n <= 50) update({ audit_every_n_turns: n })
              }}
            />
          </Field>
          <Field
            label="Post-block watch turns"
            hint="Number of turns watched at 100% after a safety block (1–10)."
          >
            <Input
              type="number"
              min={1}
              max={10}
              disabled={!isAdmin}
              value={draft.post_block_watch_turns}
              onChange={(e) => {
                const n = Number(e.target.value)
                if (!Number.isNaN(n) && n >= 1 && n <= 10) update({ post_block_watch_turns: n })
              }}
            />
          </Field>
        </div>
      </div>
    </Section>
  )
}

function ToggleLine({
  label,
  hint,
  checked,
  disabled,
  onChange,
}: {
  label: string
  hint: string
  checked: boolean
  disabled?: boolean
  onChange: (v: boolean) => void
}) {
  return (
    <label
      className={clsx(
        'flex items-start gap-2.5 rounded-lg border border-line bg-sunken/40 p-3',
        disabled ? 'opacity-70' : 'cursor-pointer hover:bg-hover/50',
      )}
    >
      <input
        type="checkbox"
        checked={checked}
        disabled={disabled}
        onChange={(e) => onChange(e.target.checked)}
        className="mt-0.5 accent-accent"
      />
      <span className="space-y-0.5">
        <span className="block text-[13px] font-medium text-fg">{label}</span>
        <span className="block text-xs text-muted">{hint}</span>
      </span>
    </label>
  )
}

/** Embedded Model Watch section for an individual session page. */
export function SessionModelWatch({ sessionId, canAct }: { sessionId: number; canAct: boolean }) {
  const blocks = useQuery(mwq.safetyBlocks({ session: sessionId, days: 365, limit: 20 }))
  const downgrades = useQuery(mwq.downgrades({ session: sessionId, days: 365, limit: 20 }))
  const audits = useQuery(mwq.audits({ session: sessionId, days: 365, limit: 20 }))
  const runAudit = useSessionModelWatchAudit()
  const takeover = useSessionTakeover()

  const bList = blocks.data ?? []
  const dList = downgrades.data ?? []
  const aList = audits.data ?? []
  const total = bList.length + dList.length + aList.length

  if (!canAct && total === 0) return null

  return (
    <Section
      title="Model Watch"
      help="Safety classifier blocks, model downgrades, zero-LLM takeover handoffs, and cross-family behavioral audits for this session."
      actions={
        canAct ? (
          <div className="flex flex-wrap items-center gap-1.5">
            <Button
              size="xs"
              variant="secondary"
              icon={<Eye className="size-3.5" />}
              loading={runAudit.isPending}
              onClick={() => runAudit.mutate(sessionId)}
            >
              Audit behavior now
            </Button>
            <Button
              size="xs"
              variant="danger"
              icon={<ArrowRightLeft className="size-3.5" />}
              loading={takeover.isPending}
              onClick={() => takeover.mutate({ sessionId })}
            >
              Stop &amp; hand off
            </Button>
          </div>
        ) : undefined
      }
    >
      {total === 0 ? (
        <div className="flex items-center gap-2 px-4 py-3 text-[13px] text-muted">
          <Check className="size-4 text-emerald-500" />
          No safety blocks, downgrades, or audit alerts recorded for this session yet.
        </div>
      ) : (
        <div className="divide-y divide-line">
          {bList.map((ev) => (
            <ul key={`b-${ev.id}`}>
              <SafetyEventRow ev={ev} />
            </ul>
          ))}
          {dList.map((dg) => (
            <ul key={`d-${dg.id}`}>
              <DowngradeRow dg={dg} />
            </ul>
          ))}
          {aList.map((a) => (
            <ul key={`a-${a.id}`}>
              <AuditRow audit={a} />
            </ul>
          ))}
        </div>
      )}
    </Section>
  )
}
