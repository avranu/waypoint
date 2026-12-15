import { useEffect, useRef, useState } from 'react'
import { CheckCircle2, Play, Shield, Sparkles, Users, Wrench } from 'lucide-react'
import { useSimulatePipeline } from '@/lib/queries'
import type { PipelineConfigOverride, PipelineSimulateResult } from '@/lib/pipeline'
import { Button } from '@/components/ui/button'
import { Input, Select } from '@/components/ui/input'
import { Badge, LoadError } from '@/components/ui/misc'
import { detModeLabel, sourceLabel, tierLabel } from './helpers'

interface Props {
  projectKey: string
  repo: string
  scopeVersion: number
  overrides: PipelineConfigOverride
  isDirty: boolean
}

interface Preset {
  id: string
  label: string
  paths: string
  diff: string
  stakes: 'high' | 'elevated' | 'normal' | 'unknown'
  round: number
  humanTask: boolean
}

const PRESETS: Preset[] = [
  {
    id: 'api_ui',
    label: 'Go API + React UI',
    paths: 'internal/api/auth.go\ninternal/db/migrations/0235_tokens.sql\nweb/src/pages/Login.tsx',
    diff: '',
    stakes: 'high',
    round: 1,
    humanTask: true,
  },
  {
    id: 'concurrency',
    label: 'Concurrency + Worker Fix',
    paths: 'internal/core/worker_pool.go\ninternal/core/worker_pool_test.go',
    diff: 'diff --git a/internal/core/worker_pool.go b/internal/core/worker_pool.go\n--- a/internal/core/worker_pool.go\n+++ b/internal/core/worker_pool.go\n@@ -10,0 +11,2 @@\n+var mu sync.Mutex\n+go func() { mu.Lock(); defer mu.Unlock() }()\n',
    stakes: 'elevated',
    round: 1,
    humanTask: false,
  },
  {
    id: 'docs',
    label: 'Docs Only (Round 2)',
    paths: 'docs/DEPLOY.md\nREADME.md',
    diff: '',
    stakes: 'normal',
    round: 2,
    humanTask: true,
  },
  {
    id: 'new_no_tests',
    label: 'New File Without Tests',
    paths: 'internal/core/billing/invoice.go',
    diff: 'diff --git a/internal/core/billing/invoice.go b/internal/core/billing/invoice.go\n--- /dev/null\n+++ b/internal/core/billing/invoice.go\n@@ -0,0 +1,3 @@\n+package billing\n+func Charge() error { return nil }\n',
    stakes: 'high',
    round: 1,
    humanTask: true,
  },
]

export function PipelineSimulator({ projectKey, repo, scopeVersion, overrides, isDirty }: Props) {
  const [pathsText, setPathsText] = useState(PRESETS[0].paths)
  const [diffText, setDiffText] = useState('')
  const [stakes, setStakes] = useState<'high' | 'elevated' | 'normal' | 'unknown'>('high')
  const [roundText, setRoundText] = useState('1')
  const [humanTask, setHumanTask] = useState(true)
  const [includeDraft, setIncludeDraft] = useState(true)
  const [checkFilter, setCheckFilter] = useState<'all' | 'run' | 'skip'>('all')
  const [result, setResult] = useState<PipelineSimulateResult | null>(null)
  const reqIdRef = useRef(0)

  const sim = useSimulatePipeline(projectKey)

  const parsedRound = (raw: string): number => {
    const n = parseInt(raw, 10)
    if (!Number.isFinite(n)) return 1
    return Math.max(1, Math.min(50, n))
  }

  const runSimulation = (opts?: {
    paths?: string
    diff?: string
    stakes?: 'high' | 'elevated' | 'normal' | 'unknown'
    round?: number
    humanTask?: boolean
    useDraft?: boolean
    clearFirst?: boolean
  }) => {
    const reqId = ++reqIdRef.current
    if (opts?.clearFirst) setResult(null)
    const rawPaths = opts?.paths ?? pathsText
    const paths = rawPaths
      .split(/[\n,]/)
      .map((s) => s.trim())
      .filter(Boolean)
    const useDraft = opts?.useDraft ?? (isDirty && includeDraft)
    const effectiveRound = opts?.round ?? parsedRound(roundText)
    sim.mutate(
      {
        repo: repo || undefined,
        overrides: useDraft ? overrides : undefined,
        paths,
        diff: (opts?.diff ?? diffText).trim() || undefined,
        stakes: opts?.stakes ?? stakes,
        round: effectiveRound,
        human_task: opts?.humanTask ?? humanTask,
      },
      {
        onSuccess: (res) => {
          if (reqId === reqIdRef.current) setResult(res)
        },
        onError: () => {
          if (reqId === reqIdRef.current) setResult(null)
        },
      },
    )
  }

  const overridesKey = isDirty && includeDraft ? JSON.stringify(overrides) : ''

  useEffect(() => {
    runSimulation({ clearFirst: true })
    // Re-run cleanly when project/repo/saved-version or included draft overrides change.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [projectKey, repo, scopeVersion, includeDraft, isDirty, overridesKey])

  const applyPreset = (p: Preset) => {
    setPathsText(p.paths)
    setDiffText(p.diff)
    setStakes(p.stakes)
    setRoundText(String(p.round))
    setHumanTask(p.humanTask)
    runSimulation({
      paths: p.paths,
      diff: p.diff,
      stakes: p.stakes,
      round: p.round,
      humanTask: p.humanTask,
    })
  }

  const visibleChecks = (result?.checks ?? []).filter((c) => {
    if (checkFilter === 'run') return c.will_run
    if (checkFilter === 'skip') return !c.will_run
    return true
  })

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-line bg-panel p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-fg">Custom-Input Pipeline Simulator</h3>
            <p className="text-xs text-muted">
              Dry-runs the server&apos;s real diff classifier, WP-2064 domain detector, check
              gating, and multi-model council planner without touching stored state.
            </p>
          </div>
          <Button
            size="sm"
            variant="primary"
            icon={<Play className="size-3.5" />}
            disabled={sim.isPending}
            onClick={() => runSimulation()}
          >
            {sim.isPending ? 'Simulating…' : 'Run simulation'}
          </Button>
        </div>

        <div className="mb-3 flex flex-wrap items-center gap-1.5">
          <span className="text-[11px] font-medium text-subtle">Presets:</span>
          {PRESETS.map((p) => (
            <button
              key={p.id}
              type="button"
              disabled={sim.isPending}
              onClick={() => applyPreset(p)}
              className="rounded-md border border-line bg-bg/60 px-2.5 py-1 text-[11px] font-medium text-fg transition-colors hover:border-accent hover:text-accent disabled:opacity-50"
            >
              {p.label}
            </button>
          ))}
        </div>

        <div className="grid grid-cols-1 gap-3 lg:grid-cols-12">
          <div className="space-y-1 lg:col-span-4">
            <label htmlFor="sim-paths" className="block text-[11px] font-medium text-muted">
              Changed file paths (one per line or comma-separated)
            </label>
            <textarea
              id="sim-paths"
              aria-label="Simulated changed file paths"
              rows={4}
              value={pathsText}
              onChange={(e) => setPathsText(e.target.value)}
              placeholder="internal/api/auth.go&#10;web/src/pages/Login.tsx"
              className="w-full rounded-lg border border-line bg-bg px-3 py-2 font-mono text-xs text-fg focus:border-accent focus:outline-none"
            />
          </div>

          <div className="space-y-1 lg:col-span-4">
            <label htmlFor="sim-diff" className="block text-[11px] font-medium text-muted">
              Optional unified diff snippet
            </label>
            <textarea
              id="sim-diff"
              aria-label="Simulated unified diff snippet"
              rows={4}
              value={diffText}
              onChange={(e) => setDiffText(e.target.value)}
              placeholder="diff --git a/file.go b/file.go&#10;--- a/file.go&#10;+++ b/file.go&#10;@@ -1,0 +1,1 @@&#10;+func handle() {}"
              className="w-full rounded-lg border border-line bg-bg px-3 py-2 font-mono text-xs text-fg focus:border-accent focus:outline-none"
            />
          </div>

          <div className="space-y-2.5 lg:col-span-4">
            <div className="space-y-1">
              <label htmlFor="sim-stakes" className="text-[11px] font-medium text-muted">
                Stakes tier
              </label>
              <Select
                id="sim-stakes"
                aria-label="Simulated stakes tier"
                value={stakes}
                onChange={(e) =>
                  setStakes(e.target.value as 'high' | 'elevated' | 'normal' | 'unknown')
                }
              >
                <option value="high">High</option>
                <option value="elevated">Elevated</option>
                <option value="normal">Normal</option>
                <option value="unknown">Unknown</option>
              </Select>
            </div>
            <div className="grid grid-cols-2 gap-2">
              <div className="space-y-1">
                <label htmlFor="sim-round" className="text-[11px] font-medium text-muted">
                  Round
                </label>
                <Input
                  id="sim-round"
                  type="number"
                  min={1}
                  max={50}
                  aria-label="Simulated review round"
                  value={roundText}
                  onChange={(e) => setRoundText(e.target.value)}
                  onBlur={() => setRoundText(String(parsedRound(roundText)))}
                />
              </div>
              <div className="space-y-1">
                <label htmlFor="sim-author" className="text-[11px] font-medium text-muted">
                  Task author
                </label>
                <Select
                  id="sim-author"
                  aria-label="Simulated task author"
                  value={humanTask ? 'human' : 'agent'}
                  onChange={(e) => setHumanTask(e.target.value === 'human')}
                >
                  <option value="human">Human</option>
                  <option value="agent">Agent</option>
                </Select>
              </div>
            </div>
            {isDirty && (
              <label className="flex cursor-pointer items-center gap-2 pt-0.5 text-xs text-fg">
                <input
                  type="checkbox"
                  checked={includeDraft}
                  onChange={(e) => setIncludeDraft(e.target.checked)}
                  className="size-3.5 accent-accent"
                />
                <span>Include unsaved draft edits</span>
              </label>
            )}
          </div>
        </div>
      </section>

      {sim.isError && <LoadError what="Pipeline Simulation" error={sim.error} />}

      {result && (
        <div className="space-y-4">
          {result.loop_ended && (
            <div
              role="status"
              className="rounded-xl border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-500"
            >
              Round {result.round} is past max_rounds={result.loop.max_rounds}: the review loop ends
              before it, so no panel check or council runs.
            </div>
          )}
          {/* Diff Profile & Summary Strip */}
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <div className="rounded-xl border border-line bg-panel p-3">
              <div className="text-[11px] text-subtle">Diff Classification</div>
              <div className="mt-1 flex flex-wrap items-center gap-1.5">
                <span className="font-mono text-sm font-semibold text-fg">
                  {result.diff_profile.diff_type}
                </span>
                {result.diff_profile.rendered_ui && <Badge>Rendered UI</Badge>}
              </div>
              <div className="mt-1 text-[10px] text-muted">
                Source: {sourceLabel(result.source)}
              </div>
            </div>
            <div className="rounded-xl border border-line bg-panel p-3">
              <div className="text-[11px] text-subtle">LLM Checks Active</div>
              <div className="mt-1 text-sm font-semibold text-fg">
                {result.counts.checks_active} run · {result.counts.checks_skipped} skipped
              </div>
              <div className="mt-1 text-[10px] text-muted">
                Cap ≤{result.aggregator.max_findings} findings
              </div>
            </div>
            <div className="rounded-xl border border-line bg-panel p-3">
              <div className="text-[11px] text-subtle">Deterministic Gates</div>
              <div className="mt-1 text-sm font-semibold text-fg">
                {result.counts.deterministic_block} block · {result.counts.deterministic_warn} warn
              </div>
              <div className="mt-1 text-[10px] text-muted">
                {result.counts.deterministic_off} disabled
              </div>
            </div>
            <div className="rounded-xl border border-line bg-panel p-3">
              <div className="text-[11px] text-subtle">Multi-Model Council</div>
              <div className="mt-1 text-sm font-semibold text-fg">
                {result.council.will_run
                  ? `Active (${result.counts.council_families} families)`
                  : 'Skipped'}
              </div>
              <div className="mt-1 truncate text-[10px] text-muted">
                {result.council.will_run
                  ? result.council.families.join(', ')
                  : result.council.skip_reason}
              </div>
            </div>
          </div>

          {/* WP-2064 Matched Test Domains */}
          <section className="rounded-xl border border-line bg-panel p-4">
            <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
              <h4 className="text-xs font-semibold text-fg">
                Detected WP-2064 Test Coverage Domains
              </h4>
              <span className="text-[11px] text-muted">
                Injected automatically into the <code className="font-mono">tests</code> check
                prompt
              </span>
            </div>
            {result.diff_profile.domains && result.diff_profile.domains.length > 0 ? (
              <div className="flex flex-wrap gap-1.5">
                {result.diff_profile.domains.map((d) => (
                  <Badge key={d}>{d}</Badge>
                ))}
              </div>
            ) : (
              <div className="text-xs text-muted">
                No specialized code domains detected (baseline test checklist applies).
              </div>
            )}
          </section>

          {/* Pre-Task + Deterministic Gates Side-by-Side */}
          <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            <section className="rounded-xl border border-line bg-panel p-4">
              <div className="mb-2.5 flex items-center gap-1.5 text-xs font-semibold text-fg">
                <Wrench className="size-3.5 text-accent" />
                Pre-Task Steps ({result.counts.pre_task_active}/{result.counts.pre_task_total})
              </div>
              <div className="divide-y divide-line text-xs">
                {result.pre_task.map((st) => (
                  <div
                    key={st.id}
                    className="flex items-center justify-between gap-2 py-2 first:pt-0 last:pb-0"
                  >
                    <div className="min-w-0">
                      <div className="truncate font-medium text-fg">{st.label}</div>
                      <div className="text-[11px] text-muted">
                        {st.phase} · {st.blocking ? 'blocking' : 'advisory'} ·{' '}
                        {sourceLabel(st.source)}
                      </div>
                      {st.condition && (
                        <div className="text-[10px] text-subtle">{st.condition}</div>
                      )}
                    </div>
                    <Badge>
                      {!st.will_run
                        ? st.skip_reason || 'Skip'
                        : st.condition
                          ? 'Conditional'
                          : 'Run'}
                    </Badge>
                  </div>
                ))}
              </div>
            </section>

            <section className="rounded-xl border border-line bg-panel p-4">
              <div className="mb-2.5 flex items-center gap-1.5 text-xs font-semibold text-fg">
                <Shield className="size-3.5 text-accent" />
                Deterministic Pre-Ship Gates
              </div>
              <div className="divide-y divide-line text-xs">
                {result.deterministic.map((g) => (
                  <div
                    key={g.id}
                    className="flex items-start justify-between gap-2 py-2 first:pt-0 last:pb-0"
                  >
                    <div className="min-w-0">
                      <div className="font-medium text-fg">{g.label}</div>
                      <div className="text-[11px] text-muted">
                        {g.will_run ? g.triggered_hint : g.skip_reason}
                      </div>
                    </div>
                    <Badge>{detModeLabel(g.mode)}</Badge>
                  </div>
                ))}
              </div>
            </section>
          </div>

          {/* LLM Panel Simulation */}
          <section className="rounded-xl border border-line bg-panel p-4">
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-1.5 text-xs font-semibold text-fg">
                <Sparkles className="size-3.5 text-accent" />
                LLM Panel Checks ({result.counts.checks_active} run, {result.counts.checks_skipped}{' '}
                skipped)
              </div>
              <div className="inline-flex rounded-lg border border-line bg-bg/50 p-0.5 text-[11px]">
                {(
                  [
                    { id: 'all', label: 'All' },
                    { id: 'run', label: `Run (${result.counts.checks_active})` },
                    { id: 'skip', label: `Skipped (${result.counts.checks_skipped})` },
                  ] as const
                ).map((f) => (
                  <button
                    key={f.id}
                    type="button"
                    onClick={() => setCheckFilter(f.id)}
                    className={`rounded-md px-2 py-0.5 transition-colors ${
                      checkFilter === f.id
                        ? 'bg-panel font-medium text-fg shadow-xs'
                        : 'text-muted hover:text-fg'
                    }`}
                  >
                    {f.label}
                  </button>
                ))}
              </div>
            </div>
            <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              {visibleChecks.map((ch) => (
                <div
                  key={ch.id}
                  className={`flex items-start justify-between gap-2 rounded-lg border px-3 py-2 text-xs ${
                    ch.will_run
                      ? 'border-line bg-bg/60'
                      : 'border-dashed border-line bg-bg/20 opacity-80'
                  }`}
                >
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-1.5 font-medium text-fg">
                      <span>{ch.label}</span>
                      {tierLabel(ch.tier) && <Badge>{tierLabel(ch.tier)}</Badge>}
                    </div>
                    <div className="mt-0.5 text-[11px] text-muted">
                      {ch.model}
                      {ch.judge_model ? ` → ${ch.judge_model}` : ''}
                      {!ch.will_run && ch.skip_reason ? ` · ${ch.skip_reason}` : ''}
                    </div>
                  </div>
                  <span
                    className={`shrink-0 rounded px-1.5 py-0.5 text-[10px] font-semibold ${
                      ch.will_run ? 'bg-emerald-500/15 text-emerald-500' : 'bg-bg text-subtle'
                    }`}
                  >
                    {ch.will_run ? 'RUN' : 'SKIP'}
                  </span>
                </div>
              ))}
            </div>
          </section>

          {/* Council + Loop Summary */}
          <section className="rounded-xl border border-line bg-panel p-4">
            <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <div className="flex items-start gap-2">
                {result.council.will_run ? (
                  <CheckCircle2 className="mt-0.5 size-4 shrink-0 text-emerald-500" />
                ) : (
                  <Users className="mt-0.5 size-4 shrink-0 text-subtle" />
                )}
                <div className="text-xs">
                  <div className="font-semibold text-fg">
                    Multi-Model Council: {result.council.will_run ? 'Will run' : 'Skipped'}
                  </div>
                  <div className="text-muted">
                    {result.council.will_run
                      ? `Ordered families: ${result.council.families.join(' → ')} (max ${result.council.max_concurrent_gateway} concurrent gateway, OpenLLMs feedback ${result.council.report_openllms ? 'on' : 'off'})`
                      : result.council.skip_reason}
                  </div>
                  {result.council.will_run && result.council.family_caveat && (
                    <div className="text-subtle">({result.council.family_caveat})</div>
                  )}
                </div>
              </div>
              <div className="text-xs text-muted">
                Loop: ≤{result.loop.max_rounds} rounds · yield ≥{result.loop.yield_floor.toFixed(2)}{' '}
                · cap ≤{result.aggregator.max_findings} findings
              </div>
            </div>
          </section>
        </div>
      )}
    </div>
  )
}
