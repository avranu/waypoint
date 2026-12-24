import { useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { RotateCcw } from 'lucide-react'
import { q } from '@/lib/queries'
import {
  saveJobEscalationSettings,
  type JobEscalationSettings,
  type JobEscalationSettingsInput,
} from '@/lib/runners'
import { Button } from '@/components/ui/button'
import { Field, Input, Select } from '@/components/ui/input'
import { Badge, LoadError, Section, Skeleton } from '@/components/ui/misc'
import { toast, toastError } from '@/components/ui/toast'

const FALLBACK_NEON_MODEL = 'gemini-4-neon-high'
const FALLBACK_SONNET_MODEL = 'claude-sonnet-5-5-high'

const EFFORT_SUFFIX_RE = /-(?:xhigh|high|medium|low|max)$/i
const VARIANT_SUFFIX_RE = /(?:^|-)(?:thinking|fast|mini|lite|preview|beta|alpha)(?:$|-)/i

function parseAntigravityFamily(
  modelId: string,
  family: 'neon' | 'sonnet',
): { base: string; ver: number } | null {
  const raw = modelId.trim().toLowerCase()
  if (!raw || raw.includes('/') || VARIANT_SUFFIX_RE.test(raw)) return null
  const base = raw.replace(EFFORT_SUFFIX_RE, '')
  const re =
    family === 'neon' ? /^gemini-(\d+)(?:[.-](\d+))?-neon$/ : /^claude-sonnet-(\d+)(?:[.-](\d+))?$/
  const m = base.match(re)
  if (!m) return null
  const major = Number(m[1])
  const minor = m[2] ? Number(m[2]) : 0
  return { base, ver: major * 100 + minor }
}

function pickNewestAntigravityModel(ids: string[], family: 'neon' | 'sonnet'): string | null {
  let best: { base: string; ver: number } | null = null
  for (const id of ids) {
    const parsed = parseAntigravityFamily(id, family)
    if (!parsed) continue
    if (!best || parsed.ver > best.ver || (parsed.ver === best.ver && parsed.base > best.base)) {
      best = parsed
    }
  }
  return best ? `${best.base}-high` : null
}

const EFFORT_OPTIONS = [
  { value: '', label: "Keep job's effort" },
  { value: 'low', label: 'low' },
  { value: 'medium', label: 'medium' },
  { value: 'high', label: 'high' },
  { value: 'xhigh', label: 'xhigh' },
  { value: 'max', label: 'max' },
]

function targetOf(s?: JobEscalationSettings): string {
  if (!s?.cli || !s?.model) return ''
  return `${s.cli}/${s.model}`
}

export function JobEscalationSection() {
  const qc = useQueryClient()
  const settings = useQuery(q.jobEscalation())
  const catalog = useQuery({ ...q.modelCatalog(), retry: false })
  const [draftEnabled, setDraftEnabled] = useState<boolean | null>(null)
  const [draftTarget, setDraftTarget] = useState<string | null>(null)
  const [draftEffort, setDraftEffort] = useState<string | null>(null)
  const [draftUntil, setDraftUntil] = useState<string | null>(null)

  const presetTargets = useMemo(() => {
    const cat = catalog.data
    const agCLI = (cat?.cli ?? [])
      .filter((m) => m.provider === 'antigravity')
      .map((m) => m.model_id)
    const agT3 = (cat?.t3 ?? []).filter((m) => m.provider === 'antigravity').map((m) => m.model_id)
    const pick = (family: 'neon' | 'sonnet', fallback: string) => {
      const fromCLI = pickNewestAntigravityModel(agCLI, family)
      if (fromCLI) return fromCLI
      const fromT3 = pickNewestAntigravityModel(agT3, family)
      if (fromT3) return fromT3
      const alias = cat?.aliases?.[family]
      if (alias) {
        const fromAlias = pickNewestAntigravityModel([alias], family)
        if (fromAlias) return fromAlias
      }
      return fallback
    }
    const neonModel = pick('neon', FALLBACK_NEON_MODEL)
    const sonnetModel = pick('sonnet', FALLBACK_SONNET_MODEL)
    return [
      { label: 'Antigravity Neon', target: `antigravity/${neonModel}`, effort: 'high' },
      { label: 'Antigravity Sonnet', target: `antigravity/${sonnetModel}`, effort: 'high' },
      { label: 'Claude Sonnet', target: 'claude/sonnet', effort: '' },
    ]
  }, [catalog.data])

  const save = useMutation({
    mutationFn: (input: JobEscalationSettingsInput) => saveJobEscalationSettings(input),
    onSuccess: (next) => {
      qc.setQueryData(q.jobEscalation().queryKey, next)
      setDraftEnabled(null)
      setDraftTarget(null)
      setDraftEffort(null)
      setDraftUntil(null)
      if (next.active) {
        toast(`Complex Claude jobs now escalate to ${next.cli}/${next.model}`)
      } else if (next.expired) {
        toast('Complex job escalation saved (already past expiry time)')
      } else {
        toast('Complex job escalation turned off')
      }
    },
    onError: toastError,
  })

  const data = settings.data
  const busy = save.isPending
  const serverEnabled = data?.enabled ?? false
  const serverTarget = targetOf(data)
  const serverEffort = data?.effort ?? ''
  const serverUntil = data?.until ?? ''

  const enabled = draftEnabled ?? serverEnabled
  const target = draftTarget ?? serverTarget
  const effort = draftEffort ?? serverEffort
  const until = draftUntil ?? serverUntil

  const trimmedTarget = target.trim()
  const trimmedUntil = until.trim()
  const changed =
    !!data &&
    (enabled !== serverEnabled ||
      trimmedTarget !== serverTarget ||
      effort !== serverEffort ||
      trimmedUntil !== serverUntil)

  const canSubmit = changed && (!enabled || trimmedTarget.includes('/'))

  const submit = () => {
    if (!data || !canSubmit) return
    if (!enabled && !trimmedTarget && !effort && !trimmedUntil) {
      save.mutate({ reset: true })
      return
    }
    const payload: JobEscalationSettingsInput = {
      enabled,
      effort,
      until: trimmedUntil,
    }
    if (trimmedTarget !== '') {
      payload.target = trimmedTarget
    } else if (serverTarget !== '') {
      payload.target = ''
    }
    save.mutate(payload)
  }

  const statusBadge = (() => {
    if (!data) return null
    if (data.active) return <Badge color="var(--wp-ok)">Active</Badge>
    if (data.expired) return <Badge color="var(--wp-warn)">Expired</Badge>
    if (data.source === 'settings') return <Badge>Disabled</Badge>
    return <Badge>Off (default)</Badge>
  })()

  return (
    <Section
      title="Complex job escalation"
      help={
        <>
          Optional claim-time override for complex Claude runner jobs (babysit strong rungs and
          high-stakes Claude audits or reviewers). Off by default so jobs stay on their requested
          model; change target, effort, or an optional UTC expiry at runtime without code changes or
          restarts.
        </>
      }
      actions={statusBadge}
      className="mt-4"
    >
      {settings.isPending ? (
        <div className="p-4">
          <Skeleton className="h-28" />
        </div>
      ) : !data ? (
        <div className="px-4 pb-3 text-center">
          <LoadError error={settings.error} what="The complex job escalation settings" />
          <Button
            type="button"
            size="sm"
            onClick={() => settings.refetch()}
            loading={settings.isFetching}
          >
            Retry
          </Button>
        </div>
      ) : (
        <form
          className="space-y-3 px-4 py-3"
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          <div className="grid gap-2 sm:grid-cols-2">
            <button
              type="button"
              aria-pressed={!enabled}
              disabled={busy}
              onClick={() => setDraftEnabled(false)}
              className={
                'rounded-lg border px-3 py-2 text-left transition-colors disabled:opacity-60 ' +
                (!enabled
                  ? 'border-accent bg-accent-soft text-fg'
                  : 'border-line bg-panel text-fg hover:bg-hover')
              }
            >
              <div className="text-xs font-semibold">Off (default)</div>
              <div className="mt-0.5 text-xs text-subtle">
                Run every complex Claude runner job on the model it was asked for.
              </div>
            </button>
            <button
              type="button"
              aria-pressed={enabled}
              disabled={busy}
              onClick={() => setDraftEnabled(true)}
              className={
                'rounded-lg border px-3 py-2 text-left transition-colors disabled:opacity-60 ' +
                (enabled
                  ? 'border-accent bg-accent-soft text-fg'
                  : 'border-line bg-panel text-fg hover:bg-hover')
              }
            >
              <div className="text-xs font-semibold">Escalate complex Claude jobs</div>
              <div className="mt-0.5 text-xs text-subtle">
                Rewrite strong babysit rungs and high-stakes Claude audits at claim time.
              </div>
            </button>
          </div>

          {(enabled || trimmedTarget !== '' || serverTarget !== '') && (
            <div className="space-y-3">
              <Field
                label="Target (cli/model)"
                note={
                  <span className="flex flex-wrap items-center gap-1.5">
                    <span>Runner CLI and model id. Quick fill:</span>
                    {presetTargets.map((p) => (
                      <button
                        key={p.label}
                        type="button"
                        disabled={busy}
                        onClick={() => {
                          setDraftEnabled(true)
                          setDraftTarget(p.target)
                          setDraftEffort(p.effort)
                        }}
                        className="rounded border border-line bg-surface px-1.5 py-0.5 font-mono text-[11px] text-fg hover:bg-hover"
                      >
                        {p.label}
                      </button>
                    ))}
                  </span>
                }
              >
                <Input
                  value={target}
                  disabled={busy}
                  placeholder={presetTargets[0].target}
                  onChange={(e) => setDraftTarget(e.target.value)}
                  className="font-mono text-xs"
                />
              </Field>

              <div className="grid gap-3 sm:grid-cols-2">
                <Field label="Effort">
                  <Select
                    value={effort}
                    disabled={busy}
                    onChange={(e) => setDraftEffort(e.target.value)}
                  >
                    {EFFORT_OPTIONS.map((o) => (
                      <option key={o.value} value={o.value}>
                        {o.label}
                      </option>
                    ))}
                  </Select>
                </Field>
                <Field
                  label="Expires at (optional RFC 3339 UTC)"
                  note="Leave blank to keep escalation on until turned off."
                >
                  <Input
                    value={until}
                    disabled={busy}
                    placeholder="2026-12-31T17:00:00Z"
                    onChange={(e) => setDraftUntil(e.target.value)}
                    className="font-mono text-xs"
                  />
                </Field>
              </div>
            </div>
          )}

          <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
            <div className="text-xs text-subtle">
              CLI: <code className="font-mono">wp runner escalation</code>
            </div>
            <div className="flex items-center gap-2">
              {data.source === 'settings' && (
                <Button
                  type="button"
                  size="sm"
                  icon={<RotateCcw className="size-3.5" />}
                  disabled={busy}
                  onClick={() => save.mutate({ reset: true })}
                >
                  Reset to default
                </Button>
              )}
              <Button
                type="submit"
                size="sm"
                variant="primary"
                disabled={!canSubmit}
                loading={busy}
              >
                Save
              </Button>
            </div>
          </div>
        </form>
      )}
    </Section>
  )
}
