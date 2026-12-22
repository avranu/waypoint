import { useMemo } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ArrowDown, ArrowUp, Plus, X } from 'lucide-react'
import { Button, IconButton } from '@/components/ui/button'
import { Input, Select } from '@/components/ui/input'
import { q } from '@/lib/queries'

export interface AgentModel {
  cli: string
  model?: string
}

export const AGENT_CLIS: { value: string; label: string; models: string[] }[] = [
  { value: 'claude', label: 'Claude Code', models: ['sonnet', 'opus', 'haiku'] },
  { value: 'codex', label: 'Codex', models: ['gpt-5-codex'] },
  { value: 'opencode', label: 'opencode', models: ['openllms/free'] },
  { value: 'cursor', label: 'Cursor', models: ['grok-4.7-high', 'grok-4.7-medium', 'auto'] },
  {
    value: 'antigravity',
    label: 'Antigravity',
    models: [
      'gemini-4-neon-high',
      'gemini-4-carbon-medium',
      'gemini-3.8-flash-medium',
      'claude-sonnet-5-5-medium',
    ],
  },
]

/** What an audit's chain may name: the LLM gateway, which runs the
 * audit itself and picks the model (WP-617), and the CLIs on a runner. */
export const AUDIT_CLIS: typeof AGENT_CLIS = [
  { value: 'gateway', label: 'LLM gateway', models: ['audit', 'free'] },
  ...AGENT_CLIS,
]

export const cliLabel = (cli: string) => AUDIT_CLIS.find((c) => c.value === cli)?.label ?? cli

/** "openllms/free" → "free" */
const bare = (m: string) => m.slice(m.indexOf('/') + 1)

/** The chain as a phrase: "Claude Code sonnet → opencode free". */
export function agentsText(list: AgentModel[]): string {
  return list
    .map((a) => (a.model ? `${cliLabel(a.cli)} ${bare(a.model)}` : cliLabel(a.cli)))
    .join(' → ')
}

export function AgentChain({
  value,
  onChange,
  clis = AGENT_CLIS,
}: {
  value: AgentModel[]
  onChange: (v: AgentModel[]) => void
  /** The CLIs offered (default: those of a runner). */
  clis?: typeof AGENT_CLIS
}) {
  const catalog = useQuery({ ...q.modelCatalog(), retry: false })
  const liveCLIs = useMemo(() => {
    const data = catalog.data
    if (!data) return clis
    return clis.map((c) => {
      const extra: string[] = []
      if (c.value === 'gateway') {
        for (const m of data.gateway ?? []) extra.push(m.model_id)
      } else {
        for (const m of data.cli ?? []) {
          if (m.provider === c.value) extra.push(m.model_id)
        }
        for (const m of data.t3 ?? []) {
          const mapped = m.provider === 'claudeAgent' ? 'claude' : m.provider
          if (mapped === c.value) extra.push(m.model_id)
        }
      }
      if (extra.length === 0) return c
      const seen = new Set(c.models)
      const merged = [...c.models]
      for (const id of extra) {
        if (!seen.has(id)) {
          seen.add(id)
          merged.push(id)
        }
      }
      return { ...c, models: merged }
    })
  }, [clis, catalog.data])
  const move = (i: number, by: number) => {
    const list = [...value]
    const [m] = list.splice(i, 1)
    list.splice(i + by, 0, m)
    onChange(list)
  }
  const edit = (i: number, patch: Partial<AgentModel>) =>
    onChange(value.map((m, j) => (j === i ? { ...m, ...patch } : m)))
  const next = liveCLIs.find((c) => !value.some((v) => v.cli === c.value)) ?? liveCLIs[0]
  return (
    <div className="space-y-1" data-testid="agent-chain">
      {value.length > 0 && (
        <ol className="space-y-1">
          {value.map((m, i) => {
            const known = liveCLIs.find((c) => c.value === m.cli)
            const offered =
              known || !m.cli ? liveCLIs : [...liveCLIs, { value: m.cli, label: m.cli }]
            const list = `agent-models-${i}`
            return (
              <li
                key={i}
                className="flex flex-wrap items-center gap-1.5 rounded-lg border border-line bg-panel py-0.5 pl-2 pr-0.5"
              >
                <span className="w-4 shrink-0 text-right text-[11px] tabular-nums text-subtle">
                  {i + 1}
                </span>
                <Select
                  variant="inline"
                  value={m.cli}
                  onChange={(e) => edit(i, { cli: e.target.value, model: '' })}
                  aria-label={`CLI ${i + 1}`}
                >
                  {offered.map((c) => (
                    <option key={c.value} value={c.value}>
                      {c.label}
                    </option>
                  ))}
                </Select>
                <Input
                  list={list}
                  value={m.model ?? ''}
                  onChange={(e) => edit(i, { model: e.target.value })}
                  placeholder="the CLI’s own default model"
                  spellCheck={false}
                  className="!h-7 min-w-0 flex-1 basis-40 !px-2 font-mono !text-[12px]"
                  aria-label={`Model ${i + 1}`}
                />
                <datalist id={list}>
                  {(known?.models ?? []).map((x) => (
                    <option key={x} value={x} />
                  ))}
                </datalist>
                <span className="flex shrink-0">
                  <IconButton
                    label="Try earlier"
                    size="xs"
                    disabled={i === 0}
                    onClick={() => move(i, -1)}
                    icon={<ArrowUp className="size-3.5" />}
                  />
                  <IconButton
                    label="Try later"
                    size="xs"
                    disabled={i === value.length - 1}
                    onClick={() => move(i, 1)}
                    icon={<ArrowDown className="size-3.5" />}
                  />
                  <IconButton
                    label={`Remove ${cliLabel(m.cli)}`}
                    size="xs"
                    onClick={() => onChange(value.filter((_, j) => j !== i))}
                    icon={<X className="size-3.5" />}
                  />
                </span>
              </li>
            )
          })}
        </ol>
      )}
      {value.length < 6 && (
        <Button
          type="button"
          variant="ghost"
          size="xs"
          icon={<Plus className="size-3.5" />}
          onClick={() => onChange([...value, { cli: next.value, model: next.models[0] ?? '' }])}
        >
          {value.length === 0 ? 'Choose a CLI and model' : 'Add a fallback'}
        </Button>
      )}
    </div>
  )
}
