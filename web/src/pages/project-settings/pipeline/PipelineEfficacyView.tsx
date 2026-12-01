import { useEffect, useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { AlertTriangle, BarChart3, ChevronDown, ChevronRight, X } from 'lucide-react'
import { q } from '@/lib/queries'
import { normalizeRepoSlug, verdictTone, type PipelineCheckEfficacyStat } from '@/lib/pipeline'
import { Select } from '@/components/ui/input'
import { Badge, Empty, LoadError, Skeleton } from '@/components/ui/misc'

interface Props {
  projectKey: string
  repo: string
}

export function PipelineEfficacyView({ projectKey, repo }: Props) {
  const [days, setDays] = useState(30)
  const [category, setCategory] = useState<string>('all')
  const [selectedSlice, setSelectedSlice] = useState<PipelineCheckEfficacyStat | null>(null)

  useEffect(() => {
    setSelectedSlice(null)
  }, [projectKey, repo])

  const effQ = useQuery(q.pipelineEfficacy(projectKey, repo, days))
  const drillQ = useQuery({
    ...q.pipelineRuns(projectKey, {
      check: selectedSlice?.check_name,
      phase: 'checks',
      limit: 50,
    }),
    enabled: Boolean(selectedSlice),
  })

  const filteredStats = useMemo(() => {
    const list = effQ.data?.by_check ?? []
    if (category === 'all') return list
    return list.filter((c) => c.category === category)
  }, [effQ.data, category])

  const selectedKey = selectedSlice ? statKey(selectedSlice) : null
  const normRepo = normalizeRepoSlug(repo)

  const drillRuns = useMemo(() => {
    if (!selectedSlice || !drillQ.data) return []
    return drillQ.data
      .filter((r) => {
        if (normRepo && normalizeRepoSlug(r.repo ?? '') !== normRepo) return false
        if (r.category !== selectedSlice.category) return false
        if ((r.model ?? '') !== (selectedSlice.model ?? '')) return false
        if ((r.judge_model ?? '') !== (selectedSlice.judge_model ?? '')) return false
        if ((r.diff_type ?? '') !== (selectedSlice.diff_type ?? '')) return false
        return true
      })
      .slice(0, 15)
  }, [selectedSlice, drillQ.data, normRepo])

  const kpis = useMemo(() => {
    let runs = 0
    let cost = 0
    let fixed = 0
    let settled = 0
    for (const c of filteredStats) {
      runs += c.runs
      cost += c.total_cost_usd
      fixed += c.fixed
      settled += c.fixed + c.rejected
    }
    return {
      runs: category === 'all' ? (effQ.data?.total_runs ?? runs) : runs,
      cost: category === 'all' ? (effQ.data?.total_cost_usd ?? cost) : cost,
      avgSettledPrecision: settled > 0 ? fixed / settled : null,
    }
  }, [filteredStats, category, effQ.data])

  const toggleSlice = (c: PipelineCheckEfficacyStat) => {
    setSelectedSlice((prev) => (prev && statKey(prev) === statKey(c) ? null : c))
  }

  const maxCost = useMemo(
    () => Math.max(0.001, ...filteredStats.map((c) => c.total_cost_usd)),
    [filteredStats],
  )
  const maxLatency = useMemo(
    () => Math.max(1, ...filteredStats.map((c) => c.avg_ms)),
    [filteredStats],
  )

  return (
    <div className="space-y-4">
      {/* Filter Controls */}
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-line bg-panel px-3.5 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <div className="w-36">
            <Select
              aria-label="Efficacy time window"
              value={String(days)}
              onChange={(e) => setDays(Number(e.target.value) || 30)}
            >
              <option value="7">Last 7 days</option>
              <option value="14">Last 14 days</option>
              <option value="30">Last 30 days</option>
              <option value="90">Last 90 days</option>
            </Select>
          </div>
          <div className="w-40">
            <Select
              aria-label="Efficacy category filter"
              value={category}
              onChange={(e) => setCategory(e.target.value)}
            >
              <option value="all">All categories</option>
              <option value="llm_check">LLM checks</option>
              <option value="deterministic">Deterministic gates</option>
              <option value="multi_model">Multi-model council</option>
            </Select>
          </div>
        </div>
        <span className="text-[11px] text-muted">
          Click any check row or chart bar to drill down
        </span>
      </div>

      {effQ.isError && <LoadError what="Pipeline Efficacy" error={effQ.error} />}
      {effQ.isPending && <Skeleton className="h-48" />}
      {effQ.data && (
        <>
          {/* KPI Cards */}
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <div className="rounded-xl border border-line bg-panel p-3.5">
              <div className="text-[11px] text-subtle">Check Runs ({effQ.data.days}d)</div>
              <div className="mt-1 text-xl font-semibold text-fg">{kpis.runs}</div>
            </div>
            <div className="rounded-xl border border-line bg-panel p-3.5">
              <div className="text-[11px] text-subtle">Total Check Cost</div>
              <div className="mt-1 text-xl font-semibold text-fg">${kpis.cost.toFixed(3)}</div>
            </div>
            <div className="rounded-xl border border-line bg-panel p-3.5">
              <div className="text-[11px] text-subtle">Avg Settled Precision</div>
              <div className="mt-1 text-xl font-semibold text-fg">
                {kpis.avgSettledPrecision !== null
                  ? `${Math.round(kpis.avgSettledPrecision * 100)}%`
                  : '—'}
              </div>
            </div>
            <div className="rounded-xl border border-line bg-panel p-3.5">
              <div className="text-[11px] text-subtle">Active Efficacy Alarms</div>
              <div className="mt-1 text-xl font-semibold text-fg">{effQ.data.alarms.length}</div>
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

          {/* Visual SVG Charts */}
          {filteredStats.length > 0 && (
            <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
              <section className="rounded-xl border border-line bg-panel p-4">
                <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
                  <div>
                    <h4 className="text-xs font-semibold text-fg">
                      Precision &amp; Verifier Confirmation
                    </h4>
                    <p className="text-[11px] text-muted">
                      Author-settled precision vs verifier confirmation rate (top 10 slices)
                    </p>
                  </div>
                  <div className="flex items-center gap-3 text-[10px] text-muted">
                    <span className="inline-flex items-center gap-1">
                      <span className="size-2 rounded-xs bg-accent" />
                      Settled
                    </span>
                    <span className="inline-flex items-center gap-1">
                      <span className="size-2 rounded-xs bg-emerald-500/70" />
                      Confirmed
                    </span>
                  </div>
                </div>
                <div className="space-y-2">
                  {filteredStats.slice(0, 10).map((c) => {
                    const key = statKey(c)
                    const settledPct =
                      c.fixed + c.rejected > 0 ? Math.round(c.settled_precision * 100) : 0
                    const confPct = c.findings > 0 ? Math.round(c.confirmation_rate * 100) : 0
                    const active = selectedKey === key
                    return (
                      <button
                        key={key}
                        type="button"
                        onClick={() => toggleSlice(c)}
                        className={`block w-full rounded-lg border px-2.5 py-2 text-left transition-colors ${
                          active
                            ? 'border-accent bg-accent-soft/40'
                            : 'border-transparent hover:border-line hover:bg-bg/50'
                        }`}
                      >
                        <div className="mb-1 flex items-center justify-between gap-2 text-[11px]">
                          <span className="truncate font-medium text-fg">
                            {c.check_name}{' '}
                            <span className="font-normal text-muted">
                              ({c.model || 'default'}
                              {c.judge_model ? ` → ${c.judge_model}` : ''}
                              {c.diff_type ? ` · ${c.diff_type}` : ''})
                            </span>
                          </span>
                          <span className="shrink-0 font-mono text-subtle">
                            {c.fixed + c.rejected > 0 ? `${settledPct}%` : '—'} · prior{' '}
                            {c.prior_weight.toFixed(2)}
                          </span>
                        </div>
                        <svg
                          viewBox="0 0 200 14"
                          preserveAspectRatio="none"
                          className="h-3.5 w-full"
                        >
                          <rect x="0" y="0" width="200" height="6" rx="3" fill="var(--color-bg)" />
                          <rect
                            x="0"
                            y="0"
                            width={Math.max(2, settledPct * 2)}
                            height="6"
                            rx="3"
                            fill="var(--color-accent)"
                          />
                          <rect
                            x="0"
                            y="8"
                            width="200"
                            height="5"
                            rx="2.5"
                            fill="var(--color-bg)"
                          />
                          <rect
                            x="0"
                            y="8"
                            width={Math.max(2, confPct * 2)}
                            height="5"
                            rx="2.5"
                            fill="#10b981"
                            fillOpacity="0.7"
                          />
                        </svg>
                      </button>
                    )
                  })}
                </div>
              </section>

              <section className="rounded-xl border border-line bg-panel p-4">
                <div className="mb-3">
                  <h4 className="text-xs font-semibold text-fg">Cost &amp; Avg Latency</h4>
                  <p className="text-[11px] text-muted">
                    Cumulative spend and mean duration per check slice
                  </p>
                </div>
                <div className="space-y-2">
                  {filteredStats.slice(0, 10).map((c) => {
                    const key = statKey(c)
                    const costW = Math.max(3, Math.round((c.total_cost_usd / maxCost) * 200))
                    const latW = Math.max(3, Math.round((c.avg_ms / maxLatency) * 200))
                    const active = selectedKey === key
                    return (
                      <button
                        key={`cost-${key}`}
                        type="button"
                        onClick={() => toggleSlice(c)}
                        className={`block w-full rounded-lg border px-2.5 py-2 text-left transition-colors ${
                          active
                            ? 'border-accent bg-accent-soft/40'
                            : 'border-transparent hover:border-line hover:bg-bg/50'
                        }`}
                      >
                        <div className="mb-1 flex items-center justify-between gap-2 text-[11px]">
                          <span className="truncate font-medium text-fg">
                            {c.check_name}{' '}
                            <span className="font-normal text-muted">
                              ({c.model || 'default'}
                              {c.diff_type ? ` · ${c.diff_type}` : ''})
                            </span>
                          </span>
                          <span className="shrink-0 font-mono text-subtle">
                            ${c.total_cost_usd.toFixed(3)} · {Math.round(c.avg_ms)}ms
                          </span>
                        </div>
                        <svg
                          viewBox="0 0 200 14"
                          preserveAspectRatio="none"
                          className="h-3.5 w-full"
                        >
                          <rect x="0" y="0" width="200" height="6" rx="3" fill="var(--color-bg)" />
                          <rect
                            x="0"
                            y="0"
                            width={costW}
                            height="6"
                            rx="3"
                            fill="#f59e0b"
                            fillOpacity="0.8"
                          />
                          <rect
                            x="0"
                            y="8"
                            width="200"
                            height="5"
                            rx="2.5"
                            fill="var(--color-bg)"
                          />
                          <rect
                            x="0"
                            y="8"
                            width={latW}
                            height="5"
                            rx="2.5"
                            fill="var(--color-subtle)"
                            fillOpacity="0.65"
                          />
                        </svg>
                      </button>
                    )
                  })}
                </div>
              </section>
            </div>
          )}

          {/* Drill-Down Drawer for Selected Check */}
          {selectedSlice && (
            <section
              aria-label={`Drill-down runs for ${selectedSlice.check_name}`}
              className="rounded-xl border border-accent/50 bg-panel p-4"
            >
              <div className="mb-3 flex items-center justify-between gap-2">
                <div>
                  <h4 className="text-xs font-semibold text-fg">
                    Recent Runs Drill-Down:{' '}
                    <code className="font-mono">{selectedSlice.check_name}</code>
                    <span className="ml-1.5 font-normal text-muted">
                      ({selectedSlice.model || 'default'}
                      {selectedSlice.judge_model ? ` → ${selectedSlice.judge_model}` : ''}
                      {selectedSlice.diff_type ? ` · ${selectedSlice.diff_type}` : ''})
                    </span>
                  </h4>
                  <p className="text-[11px] text-muted">
                    Individual server-derived check executions feeding this efficacy slice
                  </p>
                </div>
                <button
                  type="button"
                  aria-label="Close drill-down"
                  onClick={() => setSelectedSlice(null)}
                  className="rounded-md p-1 text-muted hover:bg-hover hover:text-fg"
                >
                  <X className="size-4" />
                </button>
              </div>
              {drillQ.isPending && <Skeleton className="h-24" />}
              {drillQ.isError && <LoadError what="Check Drill-Down" error={drillQ.error} />}
              {drillQ.data && drillRuns.length === 0 && (
                <div className="text-xs text-muted">
                  No recent runs found matching this check slice.
                </div>
              )}
              {drillQ.data && drillRuns.length > 0 && (
                <div className="divide-y divide-line text-xs">
                  {drillRuns.map((r) => (
                    <div
                      key={r.id}
                      className="flex flex-col gap-1.5 py-2 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between"
                    >
                      <div className="min-w-0 space-y-0.5">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span className="font-medium text-fg">{r.issue_key || '—'}</span>
                          <span
                            className={`rounded border px-1.5 py-0.5 text-[10px] font-medium ${verdictTone(r.verdict)}`}
                          >
                            {r.verdict}
                          </span>
                          <span className="text-[11px] text-muted">
                            {r.model || 'default'}
                            {r.judge_model ? ` → ${r.judge_model}` : ''}
                          </span>
                          {r.diff_type && <Badge>{r.diff_type}</Badge>}
                        </div>
                        {r.summary && (
                          <p className="truncate text-[11px] text-muted">{r.summary}</p>
                        )}
                      </div>
                      <div className="flex shrink-0 flex-wrap items-center gap-3 text-[11px] text-muted">
                        <span>
                          Conf {r.confirmed_count}/{r.findings_count}
                        </span>
                        <span>
                          Fix/Rej {r.fixed_count}/{r.rejected_count}
                        </span>
                        <span>{r.duration_ms}ms</span>
                        <span>${r.cost_usd.toFixed(4)}</span>
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </section>
          )}

          {/* Full Scorecard Table */}
          <div className="rounded-xl border border-line bg-panel p-4">
            {filteredStats.length === 0 ? (
              <Empty icon={<BarChart3 />} title="No server-derived check runs yet">
                Check confirmation rates, author-settled precision, and Bayesian priors appear here
                automatically as pre-ship reviews run and findings are marked.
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
                    {filteredStats.map((c) => {
                      const key = statKey(c)
                      const active = selectedKey === key
                      return (
                        <tr
                          key={key}
                          onClick={() => toggleSlice(c)}
                          className={`cursor-pointer transition-colors hover:bg-hover/60 ${
                            active ? 'bg-accent-soft/30' : ''
                          }`}
                        >
                          <td className="py-2 pr-3 font-medium text-fg">
                            <button
                              type="button"
                              aria-expanded={active}
                              onClick={(e) => {
                                e.stopPropagation()
                                toggleSlice(c)
                              }}
                              className="flex flex-wrap items-center gap-1.5 rounded text-left focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
                            >
                              {active ? (
                                <ChevronDown className="size-3.5 text-accent" />
                              ) : (
                                <ChevronRight className="size-3.5 text-subtle" />
                              )}
                              <span>{c.check_name}</span>
                              {c.category === 'deterministic' && <Badge>Deterministic</Badge>}
                              {c.diff_type && <Badge>{c.diff_type}</Badge>}
                            </button>
                          </td>
                          <td className="py-2 pr-3 text-muted">
                            {c.model || (c.category === 'deterministic' ? 'zero-token' : 'default')}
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
                      )
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </>
      )}
    </div>
  )
}

function statKey(c: PipelineCheckEfficacyStat): string {
  return `${c.check_name}-${c.phase}-${c.category}-${c.model}-${c.judge_model ?? ''}-${c.diff_type ?? ''}`
}
