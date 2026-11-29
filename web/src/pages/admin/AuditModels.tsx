import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowRight, RotateCcw } from 'lucide-react'
import { q } from '@/lib/queries'
import {
  saveAuditModelSettings,
  splitPaths,
  type AuditModelSettings,
  type AuditModelSettingsInput,
} from '@/lib/code-audits'
import { Button } from '@/components/ui/button'
import { Field, Textarea } from '@/components/ui/input'
import { Badge, LoadError, Section, Skeleton } from '@/components/ui/misc'
import { toast, toastError } from '@/components/ui/toast'

type Mode = 'default' | 'fallback' | 'first' | 'custom'

function modeOf(s: AuditModelSettings): Mode {
  if (s.models && s.models.length > 0) return 'custom'
  if (s.claude_sonnet_first) return 'first'
  if (s.allow_claude_sonnet) return 'fallback'
  return 'default'
}

const MODES: { id: Mode; label: string; note: string }[] = [
  {
    id: 'default',
    label: 'Default (Cursor -> Gateway)',
    note: 'Built-in order: Grok via Cursor, then the LLM gateway.',
  },
  {
    id: 'fallback',
    label: 'Claude Sonnet fallback',
    note: 'Try claude/sonnet on your runner before falling back to the gateway.',
  },
  {
    id: 'first',
    label: 'Claude Sonnet first',
    note: 'Try claude/sonnet via your Claude Code subscription ahead of Cursor and the gateway.',
  },
  {
    id: 'custom',
    label: 'Custom chain',
    note: 'Specify an exact cli/model fallback order (up to 6 entries).',
  },
]

export function AuditModelsSection() {
  const qc = useQueryClient()
  const settings = useQuery(q.auditModels())
  const [draftMode, setDraftMode] = useState<Mode | null>(null)
  const [draftModels, setDraftModels] = useState<string | null>(null)

  const save = useMutation({
    mutationFn: (input: AuditModelSettingsInput) => saveAuditModelSettings(input),
    onSuccess: (next) => {
      qc.setQueryData(q.auditModels().queryKey, next)
      qc.invalidateQueries({ queryKey: ['code-audits', 'defaults'] })
      setDraftMode(null)
      setDraftModels(null)
      toast(
        next.custom
          ? `Adversarial audits now try ${next.effective.join(' -> ')}`
          : 'Adversarial audit models back to the default',
      )
    },
    onError: toastError,
  })

  const data = settings.data
  // A save in flight clears the draft when it lands: hold the controls until
  // then, so nothing typed meanwhile is lost.
  const busy = save.isPending
  const serverMode = data ? modeOf(data) : 'default'
  const mode = draftMode ?? serverMode
  const modelsText = draftModels ?? (data?.models?.join('\n') || data?.effective.join('\n') || '')
  const parsedCustom = splitPaths(modelsText)

  const preview = (() => {
    if (!data) return []
    if (mode === 'custom') return parsedCustom
    if (mode === 'first') return ['claude/sonnet', ...data.default]
    if (mode === 'fallback') {
      const idx = data.default.findIndex((m) => m.startsWith('gateway/'))
      if (idx >= 0) {
        return [...data.default.slice(0, idx), 'claude/sonnet', ...data.default.slice(idx)]
      }
      return [...data.default, 'claude/sonnet']
    }
    return data.default
  })()

  const changed =
    !!data &&
    (mode !== serverMode ||
      (mode === 'custom' && parsedCustom.join(',') !== (data.models ?? []).join(',')))

  const submit = () => {
    if (!data || !changed) return
    if (mode === 'default') {
      save.mutate({ reset: true })
    } else if (mode === 'fallback') {
      save.mutate({ allow_claude_sonnet: true, claude_sonnet_first: false, models: [] })
    } else if (mode === 'first') {
      save.mutate({ allow_claude_sonnet: true, claude_sonnet_first: true, models: [] })
    } else {
      save.mutate({ allow_claude_sonnet: false, claude_sonnet_first: false, models: parsedCustom })
    }
  }

  return (
    <Section
      title="Adversarial audit models"
      help={
        <>
          Fallback order for PR audits, footprint checks, auto-mode pre-PR review rounds, and{' '}
          <code className="font-mono text-xs">wp audit</code> without{' '}
          <code className="font-mono text-xs">--model</code>. Switch on Claude Code Sonnet whenever
          you have extra Claude quota, and switch back to the default anytime.
        </>
      }
      className="mt-4"
    >
      {settings.isPending ? (
        <div className="p-4">
          <Skeleton className="h-28" />
        </div>
      ) : !data ? (
        <div className="px-4 pb-3 text-center">
          <LoadError error={settings.error} what="The audit model settings" />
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
            {MODES.map((m) => {
              const active = mode === m.id
              return (
                <button
                  key={m.id}
                  type="button"
                  aria-pressed={active}
                  disabled={busy}
                  onClick={() => setDraftMode(m.id)}
                  className={
                    'rounded-lg border px-3 py-2 text-left transition-colors disabled:opacity-60 ' +
                    (active
                      ? 'border-accent bg-accent-soft text-fg'
                      : 'border-line bg-panel text-fg hover:bg-hover')
                  }
                >
                  <div className="text-xs font-semibold">{m.label}</div>
                  <div className="mt-0.5 text-xs text-subtle">{m.note}</div>
                </button>
              )
            })}
          </div>

          {mode === 'custom' && (
            <Field
              label="Model chain"
              note={
                <>
                  One <code className="font-mono">cli/model</code> per line (or comma-separated),
                  tried in order. Example:{' '}
                  <code className="font-mono">
                    claude/sonnet, cursor/grok-4.7-high, gateway/audit
                  </code>
                </>
              }
            >
              <Textarea
                value={modelsText}
                rows={4}
                autoGrow
                disabled={busy}
                className="font-mono text-xs"
                onChange={(e) => setDraftModels(e.target.value)}
                placeholder={data.default.join('\n')}
              />
            </Field>
          )}

          <div className="rounded-lg border border-line bg-sunken px-3 py-2">
            <div className="mb-1.5 text-[11px] font-semibold uppercase tracking-wide text-subtle">
              Effective fallback order
            </div>
            <div className="flex flex-wrap items-center gap-1.5">
              {preview.length === 0 ? (
                <span className="text-xs text-subtle">Add at least one model above</span>
              ) : (
                preview.map((m, idx) => (
                  <span key={`${m}-${idx}`} className="inline-flex items-center gap-1.5">
                    {idx > 0 && <ArrowRight className="size-3 text-subtle" />}
                    <Badge
                      color={m.startsWith('claude/') ? 'var(--wp-accent)' : undefined}
                      className="font-mono"
                    >
                      {m}
                    </Badge>
                  </span>
                ))
              )}
            </div>
          </div>

          <div className="flex flex-wrap gap-2">
            <Button
              type="submit"
              size="sm"
              variant="primary"
              disabled={!changed || (mode === 'custom' && parsedCustom.length === 0)}
              loading={save.isPending}
            >
              Save
            </Button>
            {(data.custom || changed) && (
              <Button
                type="button"
                size="sm"
                variant="ghost"
                icon={<RotateCcw className="size-3.5" />}
                disabled={busy}
                onClick={() => {
                  if (changed) {
                    setDraftMode(null)
                    setDraftModels(null)
                  } else {
                    save.mutate({ reset: true })
                  }
                }}
              >
                {changed ? 'Undo' : 'Use the default'}
              </Button>
            )}
          </div>
        </form>
      )}
    </Section>
  )
}
