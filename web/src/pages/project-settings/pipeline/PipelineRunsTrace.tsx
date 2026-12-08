import { useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Activity, ChevronDown, ChevronRight, List, Search, Workflow } from 'lucide-react'
import { q } from '@/lib/queries'
import { useDebounced } from '@/lib/hooks'
import { normalizeRepoSlug, verdictTone, type PipelineCheckRunRecord } from '@/lib/pipeline'
import { Input, Select } from '@/components/ui/input'
import { Badge, Empty, LoadError, Skeleton } from '@/components/ui/misc'

interface Props {
  projectKey: string
  repo: string
}

interface TraceGroup {
  key: string
  issueKey: string
  auditId?: number
  createdAt: string
  runs: PipelineCheckRunRecord[]
  totalMs: number
  totalCost: number
  panelFindings: number
  panelConfirmed: number
  panelFixed: number
  panelRejected: number
  councilFindings: number
  councilFixed: number
  councilRejected: number
  detFindings: number
  /** the 100-row window may have cut this group's older runs */
  maybePartial: boolean
}

const RUNS_TRACE_LIMIT = 100

export function PipelineRunsTrace({ projectKey, repo }: Props) {
  const [runsPhase, setRunsPhase] = useState<'checks' | 'pre_task'>('checks')
  const [verdictFilter, setVerdictFilter] = useState<string>('all')
  const [queryText, setQueryText] = useState('')
  const [viewMode, setViewMode] = useState<'trace' | 'table'>('trace')
  const [expandedKeys, setExpandedKeys] = useState<Record<string, boolean>>({})

  const normRepo = normalizeRepoSlug(repo)
  const trimmedQuery = useDebounced(queryText.trim(), 200)

  const runsQ = useQuery({
    ...q.pipelineRuns(projectKey, {
      repo: normRepo || undefined,
      phase: runsPhase,
      verdict: verdictFilter !== 'all' ? verdictFilter : undefined,
      q: trimmedQuery || undefined,
      // One past the window: a run beyond it is what says the window cut
      // something off; exactly RUNS_TRACE_LIMIT runs is the whole list.
      limit: RUNS_TRACE_LIMIT + 1,
    }),
    placeholderData: (prev) => prev,
  })

  const truncated = (runsQ.data?.length ?? 0) > RUNS_TRACE_LIMIT
  const filtered = useMemo(() => (runsQ.data ?? []).slice(0, RUNS_TRACE_LIMIT), [runsQ.data])

  const traces = useMemo<TraceGroup[]>(() => {
    const byKey = new Map<string, TraceGroup>()
    const order: string[] = []
    for (const r of filtered) {
      const k =
        r.audit_id != null
          ? `${r.issue_key || 'unlinked'}::audit::${r.audit_id}`
          : r.issue_key
            ? `${r.issue_key}::day::${r.created_at.slice(0, 10)}`
            : `run::${r.id}`
      let grp = byKey.get(k)
      if (!grp) {
        grp = {
          key: k,
          issueKey: r.issue_key || 'Unlinked run',
          auditId: r.audit_id,
          createdAt: r.created_at,
          runs: [],
          totalMs: 0,
          totalCost: 0,
          panelFindings: 0,
          panelConfirmed: 0,
          panelFixed: 0,
          panelRejected: 0,
          councilFindings: 0,
          councilFixed: 0,
          councilRejected: 0,
          detFindings: 0,
          maybePartial: false,
        }
        byKey.set(k, grp)
        order.push(k)
      }
      grp.runs.push(r)
      grp.totalMs += r.duration_ms
      grp.totalCost += r.cost_usd
      if (r.category === 'llm_check') {
        grp.panelFindings += r.findings_count
        grp.panelConfirmed += r.confirmed_count
        grp.panelFixed += r.fixed_count
        grp.panelRejected += r.rejected_count
      } else if (r.category === 'multi_model') {
        grp.councilFindings += r.findings_count
        grp.councilFixed += r.fixed_count
        grp.councilRejected += r.rejected_count
      } else if (r.category === 'deterministic') {
        grp.detFindings += r.findings_count
      }
    }
    // Runs arrive newest-first, so a truncated window drops only runs at or
    // before its oldest row. A day group is complete unless it is on that
    // cutoff day; an audit group can only be cut if it was still running then.
    // Single-run groups are always complete.
    const cutoffDay = truncated ? filtered[filtered.length - 1]?.created_at.slice(0, 10) : undefined
    return order.map((k) => {
      const g = byKey.get(k)!
      const maybePartial =
        cutoffDay !== undefined &&
        !k.startsWith('run::') &&
        g.runs.some((r) => r.created_at.slice(0, 10) === cutoffDay)
      // API returns newest-first; show steps inside a trace chronologically.
      return { ...g, runs: [...g.runs].reverse(), maybePartial }
    })
  }, [filtered, truncated])

  const hasActiveFilter = Boolean(normRepo || verdictFilter !== 'all' || trimmedQuery)

  const toggleTrace = (k: string) => {
    setExpandedKeys((prev) => ({ ...prev, [k]: prev[k] === undefined ? false : !prev[k] }))
  }

  return (
    <div className="rounded-xl border border-line bg-panel p-4">
      <div className="mb-3 flex flex-col gap-2.5 sm:flex-row sm:items-center sm:justify-between">
        <div className="flex flex-wrap items-center gap-2">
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

          <div className="inline-flex rounded-lg border border-line bg-bg/50 p-0.5 text-xs">
            <button
              type="button"
              onClick={() => setViewMode('trace')}
              className={`inline-flex items-center gap-1 rounded-md px-2.5 py-1 transition-colors ${
                viewMode === 'trace'
                  ? 'bg-panel font-medium text-fg shadow-xs'
                  : 'text-muted hover:text-fg'
              }`}
            >
              <Workflow className="size-3.5" />
              Trace
            </button>
            <button
              type="button"
              onClick={() => setViewMode('table')}
              className={`inline-flex items-center gap-1 rounded-md px-2.5 py-1 transition-colors ${
                viewMode === 'table'
                  ? 'bg-panel font-medium text-fg shadow-xs'
                  : 'text-muted hover:text-fg'
              }`}
            >
              <List className="size-3.5" />
              Table
            </button>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <div className="relative w-44">
            <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-subtle" />
            <Input
              aria-label="Filter runs by issue or check"
              className="pl-8"
              placeholder="Issue or check…"
              value={queryText}
              onChange={(e) => setQueryText(e.target.value)}
            />
          </div>
          <div className="w-32">
            <Select
              aria-label="Filter runs by verdict"
              value={verdictFilter}
              onChange={(e) => setVerdictFilter(e.target.value)}
            >
              <option value="all">All verdicts</option>
              <option value="pass">Pass</option>
              <option value="warn">Warn</option>
              <option value="fail">Fail</option>
              <option value="error">Error</option>
              <option value="skipped">Skipped</option>
            </Select>
          </div>
        </div>
      </div>

      {runsQ.isError && <LoadError what="Check Runs" error={runsQ.error} />}
      {runsQ.isPending && <Skeleton className="h-40" />}
      {runsQ.data && filtered.length === 0 && (
        <Empty
          icon={<Activity />}
          title={
            hasActiveFilter
              ? 'No runs match the current filters'
              : runsPhase === 'pre_task'
                ? 'No pre-task runs yet'
                : 'No quality check runs yet'
          }
        >
          {hasActiveFilter
            ? 'Clear or adjust the repository scope, search query, or verdict filter to see recorded runs.'
            : runsPhase === 'pre_task'
              ? 'Pre-task preparation runs appear here as autopilot prepares tasks.'
              : 'Runs appear here automatically as pre-ship review checks execute.'}
        </Empty>
      )}

      {runsQ.data && filtered.length > 0 && truncated && (
        <p className="mb-3 rounded-lg border border-line bg-bg/50 px-3 py-2 text-xs text-muted">
          Showing the latest {RUNS_TRACE_LIMIT} matching runs; trace groups whose runs extend past
          this window may have partial step counts and totals. Narrow the repository, search, or
          verdict filter to inspect older runs.
        </p>
      )}

      {runsQ.data && filtered.length > 0 && viewMode === 'trace' && (
        <div className="space-y-3">
          {traces.map((tr) => {
            const open = expandedKeys[tr.key] ?? true
            const maxStepMs = Math.max(1, ...tr.runs.map((r) => r.duration_ms))
            return (
              <div key={tr.key} className="rounded-lg border border-line bg-bg/40">
                <button
                  type="button"
                  aria-expanded={open}
                  onClick={() => toggleTrace(tr.key)}
                  className="flex w-full flex-wrap items-center justify-between gap-2 px-3 py-2.5 text-left text-xs hover:bg-hover/40 focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
                >
                  <div className="flex flex-wrap items-center gap-2">
                    {open ? (
                      <ChevronDown className="size-3.5 text-subtle" />
                    ) : (
                      <ChevronRight className="size-3.5 text-subtle" />
                    )}
                    <span className="font-semibold text-fg">{tr.issueKey}</span>
                    {tr.auditId && <Badge>Audit #{tr.auditId}</Badge>}
                    <Badge>{tr.runs.length} steps</Badge>
                    {tr.maybePartial && (
                      <span
                        title={`This trace reaches the edge of the latest ${RUNS_TRACE_LIMIT} runs; older steps may be cut off, so its step count and totals may be partial.`}
                        className="rounded-md border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[10px] font-medium text-amber-500"
                      >
                        partial
                        <span className="sr-only">
                          {' '}
                          — older steps may be past the {RUNS_TRACE_LIMIT}-run window
                        </span>
                      </span>
                    )}
                  </div>
                  <div className="flex flex-wrap items-center gap-3 text-[11px] text-muted">
                    {tr.panelFindings > 0 ? (
                      <span>
                        Panel: Raised {tr.panelFindings} → Conf {tr.panelConfirmed} → Fix{' '}
                        {tr.panelFixed} / Rej {tr.panelRejected}
                      </span>
                    ) : tr.councilFindings > 0 ? (
                      <span>
                        Council: {tr.councilFindings} findings → Fix {tr.councilFixed} / Rej{' '}
                        {tr.councilRejected}
                      </span>
                    ) : null}
                    {tr.detFindings > 0 && (
                      <span>
                        {tr.detFindings} det flag{tr.detFindings === 1 ? '' : 's'}
                      </span>
                    )}
                    <span>{tr.totalMs}ms</span>
                    {tr.totalCost > 0 && <span>${tr.totalCost.toFixed(4)}</span>}
                  </div>
                </button>
                {open && (
                  <div className="border-t border-line px-3 py-2.5">
                    <ol className="space-y-2 border-l border-line pl-3">
                      {tr.runs.map((r) => {
                        const pct = Math.max(4, Math.round((r.duration_ms / maxStepMs) * 100))
                        return (
                          <li key={r.id} className="relative space-y-1 text-xs">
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
                              <div className="flex items-center gap-2 text-[11px] text-muted">
                                {r.findings_count > 0 && (
                                  <span>
                                    {r.confirmed_count}/{r.findings_count} conf ({r.fixed_count} fix
                                    / {r.rejected_count} rej)
                                  </span>
                                )}
                                <span className="font-mono">{r.duration_ms}ms</span>
                              </div>
                            </div>
                            <div className="h-1 w-full overflow-hidden rounded-full bg-panel">
                              <div
                                className="h-full rounded-full bg-accent/60"
                                style={{ width: `${pct}%` }}
                              />
                            </div>
                            {r.summary && (
                              <p className="text-[11px] leading-snug text-muted">{r.summary}</p>
                            )}
                          </li>
                        )
                      })}
                    </ol>
                  </div>
                )}
              </div>
            )
          })}
        </div>
      )}

      {runsQ.data && filtered.length > 0 && viewMode === 'table' && (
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
              {filtered.map((r) => (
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
                    <span
                      className={`rounded border px-1.5 py-0.5 text-[10px] font-medium ${verdictTone(r.verdict)}`}
                    >
                      {r.verdict}
                    </span>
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
  )
}
