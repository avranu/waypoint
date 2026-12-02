import { useMemo, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ChevronDown, ChevronRight, Settings2, Workflow } from 'lucide-react'
import { ApiError } from '@/lib/api'
import { q } from '@/lib/queries'
import { normalizeRepoSlug, verdictTone } from '@/lib/pipeline'
import { Badge, LoadError } from '@/components/ui/misc'

// The server returns at most 500 runs for one issue; the strip shows one
// fewer so a 500th run says the list was cut off, and exactly
// ISSUE_STRIP_LIMIT runs is the whole list.
const ISSUE_STRIP_FETCH = 500
const ISSUE_STRIP_LIMIT = ISSUE_STRIP_FETCH - 1

interface Props {
  projectKey: string
  issueKey: string
  className?: string
}

interface PhaseRollup {
  id: string
  label: string
  total: number
  latestPassed: number
  latestWarned: number
  latestFailed: number
  latestSkipped: number
}

export function IssuePipelineStrip({ projectKey, issueKey, className = '' }: Props) {
  const [expanded, setExpanded] = useState(false)
  const runsQ = useQuery(q.pipelineRuns(projectKey, { issue: issueKey, limit: ISSUE_STRIP_FETCH }))
  const truncated = (runsQ.data?.length ?? 0) > ISSUE_STRIP_LIMIT
  const runs = useMemo(() => (runsQ.data ?? []).slice(0, ISSUE_STRIP_LIMIT), [runsQ.data])

  const summary = useMemo(() => {
    const phases: Record<string, PhaseRollup> = {
      pre_task: {
        id: 'pre_task',
        label: 'Pre-task',
        total: 0,
        latestPassed: 0,
        latestWarned: 0,
        latestFailed: 0,
        latestSkipped: 0,
      },
      deterministic: {
        id: 'deterministic',
        label: 'Deterministic',
        total: 0,
        latestPassed: 0,
        latestWarned: 0,
        latestFailed: 0,
        latestSkipped: 0,
      },
      llm_check: {
        id: 'llm_check',
        label: 'LLM Panel',
        total: 0,
        latestPassed: 0,
        latestWarned: 0,
        latestFailed: 0,
        latestSkipped: 0,
      },
      multi_model: {
        id: 'multi_model',
        label: 'Council',
        total: 0,
        latestPassed: 0,
        latestWarned: 0,
        latestFailed: 0,
        latestSkipped: 0,
      },
    }
    const seenLatest = new Set<string>()
    const auditsWithPanel = new Set<number>()
    for (const r of runs) {
      if (r.category === 'llm_check' && r.audit_id != null) {
        auditsWithPanel.add(r.audit_id)
      }
    }
    // Keep LLM panel funnel, council-only totals, and deterministic flags
    // separate so council rows sharing an audit_id with panel rows never
    // double-count findings/fixes, and deterministic flags never distort
    // confirmed/fixed ratios.
    let panelFindings = 0
    let panelConfirmed = 0
    let panelFixed = 0
    let panelRejected = 0
    let councilFindings = 0
    let councilFixed = 0
    let councilRejected = 0
    let detFindings = 0
    let cost = 0
    let totalMs = 0

    // API returns runs newest-first; phase tone reflects the latest verdict per check
    // so a passing rerun supersedes an earlier round's failure.
    for (const r of runs) {
      const bucketKey =
        r.phase === 'pre_task' || r.category === 'pre_task' || r.category === 'pre_task_custom'
          ? 'pre_task'
          : r.category === 'deterministic'
            ? 'deterministic'
            : r.category === 'multi_model'
              ? 'multi_model'
              : 'llm_check'
      const b = phases[bucketKey]
      b.total++

      const latestKey = `${bucketKey}::${normalizeRepoSlug(r.repo ?? '')}::${r.check_name}`
      if (!seenLatest.has(latestKey)) {
        seenLatest.add(latestKey)
        if (r.verdict === 'pass') b.latestPassed++
        else if (r.verdict === 'warn') b.latestWarned++
        else if (r.verdict === 'fail' || r.verdict === 'error') b.latestFailed++
        else b.latestSkipped++
      }

      if (bucketKey === 'llm_check') {
        panelFindings += r.findings_count
        panelConfirmed += r.confirmed_count
        panelFixed += r.fixed_count
        panelRejected += r.rejected_count
      } else if (
        bucketKey === 'multi_model' &&
        (r.audit_id == null || !auditsWithPanel.has(r.audit_id))
      ) {
        councilFindings += r.findings_count
        councilFixed += r.fixed_count
        councilRejected += r.rejected_count
      } else if (bucketKey === 'deterministic') {
        detFindings += r.findings_count
      }
      cost += r.cost_usd
      totalMs += r.duration_ms
    }

    return {
      phases: Object.values(phases).filter((p) => p.total > 0),
      panelFindings,
      panelConfirmed,
      panelFixed,
      panelRejected,
      councilFindings,
      councilFixed,
      councilRejected,
      detFindings,
      cost,
      totalMs,
    }
  }, [runs])

  if (runsQ.isError) {
    // Viewers who reach the issue through an issue share (not project members)
    // cannot read the project's pipeline runs; hide the strip for them instead
    // of showing a load error.
    if (
      runsQ.error instanceof ApiError &&
      (runsQ.error.status === 404 || runsQ.error.status === 403)
    ) {
      return null
    }
    return (
      <section
        aria-label="Issue quality pipeline summary"
        className={`rounded-xl border border-line bg-surface/70 p-2 ${className}`}
      >
        <LoadError what="Quality Pipeline" error={runsQ.error} />
      </section>
    )
  }

  if (runs.length === 0) return null

  return (
    <section
      aria-label="Issue quality pipeline summary"
      className={`rounded-xl border border-line bg-surface/70 ${className}`}
    >
      <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
          className="flex min-w-0 flex-1 flex-wrap items-center gap-2 rounded text-left focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
        >
          <span className="inline-flex items-center gap-1.5 font-semibold text-fg">
            {expanded ? (
              <ChevronDown className="size-3.5 text-subtle" />
            ) : (
              <ChevronRight className="size-3.5 text-subtle" />
            )}
            <Workflow className="size-3.5 text-accent" />
            Quality Pipeline
          </span>
          <div className="flex flex-wrap items-center gap-1.5">
            {summary.phases.map((p) => {
              const tone =
                p.latestFailed > 0
                  ? 'border-rose-500/30 bg-rose-500/10 text-rose-500'
                  : p.latestWarned > 0
                    ? 'border-amber-500/30 bg-amber-500/10 text-amber-500'
                    : p.latestPassed > 0
                      ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-500'
                      : 'border-line bg-bg/60 text-muted'
              return (
                <span
                  key={p.id}
                  className={`inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[10px] font-medium ${tone}`}
                >
                  {p.label} {p.total}
                </span>
              )
            })}
          </div>
          <span className="text-[11px] text-muted">
            {summary.panelFindings > 0
              ? `${summary.panelConfirmed}/${summary.panelFindings} conf · ${summary.panelFixed} fix / ${summary.panelRejected} rej`
              : summary.councilFindings > 0
                ? `${summary.councilFindings} council · ${summary.councilFixed} fix / ${summary.councilRejected} rej`
                : summary.detFindings > 0
                  ? `${summary.detFindings} det flag${summary.detFindings === 1 ? '' : 's'}`
                  : `${truncated ? `${ISSUE_STRIP_LIMIT}+` : runs.length} run${runs.length === 1 ? '' : 's'}`}
            {summary.detFindings > 0 && (summary.panelFindings > 0 || summary.councilFindings > 0)
              ? ` · ${summary.detFindings} det`
              : ''}
            {summary.cost > 0 ? ` · $${summary.cost.toFixed(3)}` : ''}
            {truncated ? ` (latest ${ISSUE_STRIP_LIMIT})` : ''}
          </span>
        </button>

        <Link
          to="/p/$key/settings"
          params={{ key: projectKey }}
          search={{ tab: 'pipeline' }}
          className="inline-flex shrink-0 items-center gap-1 rounded-md px-2 py-1 text-[11px] text-muted hover:bg-hover hover:text-fg"
        >
          <Settings2 className="size-3" />
          Configure
        </Link>
      </div>

      {expanded && (
        <div className="border-t border-line px-3 py-2.5">
          <ol className="space-y-2 border-l border-line pl-3 text-xs">
            {runs.map((r) => (
              <li key={r.id} className="relative space-y-0.5">
                <span
                  className="absolute top-1.5 -left-[16.5px] size-2 rounded-full border border-accent bg-panel"
                  aria-hidden="true"
                />
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="font-medium text-fg">{r.check_name}</span>
                    <span
                      className={`rounded border px-1.5 py-0.5 text-[10px] font-medium ${verdictTone(r.verdict)}`}
                    >
                      {r.verdict}
                    </span>
                    <span className="text-[11px] text-muted">
                      {r.model ||
                        (r.category === 'deterministic'
                          ? 'zero-token'
                          : r.phase === 'pre_task'
                            ? 'runner'
                            : 'default')}
                      {r.judge_model ? ` → ${r.judge_model}` : ''}
                    </span>
                    {r.diff_type && <Badge>{r.diff_type}</Badge>}
                  </div>
                  <span className="font-mono text-[11px] text-muted">{r.duration_ms}ms</span>
                </div>
                {r.summary && <p className="text-[11px] text-muted">{r.summary}</p>}
              </li>
            ))}
          </ol>
        </div>
      )}
    </section>
  )
}
