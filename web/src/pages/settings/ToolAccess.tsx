import { useState, type FormEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import clsx from 'clsx'
import { Check, ChevronDown, Plus, RotateCcw, Trash2, X } from 'lucide-react'
import { q, useChangeToolAccess } from '@/lib/queries'
import type { ToolAccessRow, ToolAccessTool, ToolLevel } from '@/lib/types'
import { Button, IconButton } from '@/components/ui/button'
import { Confirm, Dialog } from '@/components/ui/dialog'
import { Tip } from '@/components/ui/help'
import { Field, Input, Select, Switch, Textarea } from '@/components/ui/input'
import { Badge, LoadError, Skeleton } from '@/components/ui/misc'
import { toast, toastError } from '@/components/ui/toast'

const LEVEL: Record<ToolLevel, string> = {
  any: 'Any reasoning',
  low: 'Low or higher',
  medium: 'Medium or higher',
  high: 'High or higher',
  xhigh: 'Extra high or higher',
  max: 'Max only',
  never: 'Never',
}

const card = 'overflow-hidden rounded-xl border border-line bg-panel'

const words = (l: ToolLevel) => LEVEL[l].toLowerCase()

/** A tool's rows in one line, for its closed card. */
function summary(t: ToolAccessTool): string {
  const other = t.rows[t.rows.length - 1]
  const own = t.rows.slice(0, -1).filter((r) => !r.inherited && r.level !== other.level)
  const rest = own.length ? 'other models' : 'Every model'
  const parts = own.map((r) => `${r.label}: ${words(r.level)}`)
  return [...parts, `${rest}: ${words(other.level)}`].join(' · ')
}

export function ToolAccessTab() {
  const access = useQuery(q.toolAccess())
  const [adding, setAdding] = useState(false)
  return (
    <div className="space-y-4">
      <section className={card}>
        <div className="px-4 py-3">
          <h2 className="text-sm font-semibold text-fg">
            Tool access{' '}
            <Tip>
              Waypoint&apos;s hooks read each command before it runs. They don&apos;t see inside a
              script the agent runs, and Codex only has its shell commands and edits checked. For a
              hard boundary, also keep the keys off the machine.
            </Tip>
          </h2>
          <p className="mt-0.5 text-xs text-muted">
            Which models may use which tools, and how much reasoning they need. Applies to autopilot
            and to every session you start where wp&apos;s hooks are installed. Sub-agents go by
            their own model.
          </p>
        </div>
        <CheckModel />
      </section>

      {access.isPending && <Skeleton className="h-64" />}
      {access.isError && <LoadError what="tool access" error={access.error} />}
      {access.data?.tools.map((t, i) => (
        <ToolCard key={t.id} tool={t} levels={access.data.levels} startOpen={i === 0} />
      ))}
      {access.data && (
        <Button icon={<Plus className="size-4" />} onClick={() => setAdding(true)}>
          Add a tool
        </Button>
      )}
      <AddTool
        open={adding}
        existingTools={access.data?.tools ?? []}
        onClose={() => setAdding(false)}
      />
    </div>
  )
}

function ToolCard({
  tool,
  levels,
  startOpen,
}: {
  tool: ToolAccessTool
  levels: ToolLevel[]
  startOpen: boolean
}) {
  const [open, setOpen] = useState(startOpen)
  const [removing, setRemoving] = useState(false)
  const change = useChangeToolAccess()
  const save = (input: Parameters<typeof change.mutate>[0], done?: string) =>
    change.mutate(input, { onSuccess: () => done && toast(done), onError: toastError })
  const bodyId = `tool-${tool.id}`
  return (
    <section className={card} aria-label={tool.label}>
      <button
        type="button"
        aria-expanded={open}
        aria-controls={bodyId}
        onClick={() => setOpen(!open)}
        className="flex w-full items-center gap-3 px-4 py-3 text-left hover:bg-hover"
      >
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-2 text-sm font-medium text-fg">
            {tool.label}
            {tool.changed && <Badge>Changed</Badge>}
          </span>
          <span className="mt-0.5 block text-xs text-muted">
            {open ? tool.covers : summary(tool)}
          </span>
        </span>
        <ChevronDown
          className={clsx('size-4 shrink-0 text-subtle transition-transform', open && 'rotate-180')}
        />
      </button>
      {open && (
        <div id={bodyId} className="border-t border-line">
          <ul className="divide-y divide-line">
            {tool.rows.map((r) => (
              <ModelRow
                key={r.model}
                tool={tool}
                row={r}
                levels={levels}
                busy={change.isPending}
                onLevel={(level) => save({ tool: tool.id, model: r.model, level })}
              />
            ))}
          </ul>
          <AddModel
            tool={tool}
            levels={levels}
            busy={change.isPending}
            onAdd={(model, level, done) =>
              change.mutate(
                { tool: tool.id, model, level },
                { onSuccess: done, onError: toastError },
              )
            }
          />
          {tool.unattended && (
            <div className="flex items-center justify-between gap-3 border-t border-line px-4 py-3">
              <div>
                <div className="text-[13px] font-medium text-fg">Allow in autopilot</div>
                <p className="text-xs text-muted">
                  {tool.autopilot
                    ? 'Models allowed above may also use it when nobody is watching: plain ssh, scp and rsync to other machines.'
                    : 'Sessions nobody is watching have to ask you, whatever the model.'}
                </p>
              </div>
              <Switch
                label={`Allow ${tool.label} in autopilot`}
                checked={tool.autopilot}
                disabled={change.isPending}
                onChange={(autopilot) => save({ tool: tool.id, autopilot })}
              />
            </div>
          )}
          {(tool.changed || tool.custom) && (
            <div className="flex justify-end gap-2 border-t border-line px-4 py-2">
              {tool.changed && (
                <Button
                  size="sm"
                  variant="ghost"
                  icon={<RotateCcw className="size-3.5" />}
                  disabled={change.isPending}
                  onClick={() =>
                    save({ tool: tool.id, reset: true }, `${tool.label}: defaults restored`)
                  }
                >
                  Restore defaults
                </Button>
              )}
              {tool.custom && (
                <Button
                  size="sm"
                  variant="ghost"
                  icon={<Trash2 className="size-3.5" />}
                  onClick={() => setRemoving(true)}
                >
                  Remove tool
                </Button>
              )}
            </div>
          )}
        </div>
      )}
      <Confirm
        open={removing}
        onClose={() => setRemoving(false)}
        onConfirm={() => {
          setRemoving(false)
          save({ tool: tool.id, remove: true }, `${tool.label} removed`)
        }}
        title={`Remove ${tool.label}?`}
        body="Its levels go with it, and every model may use it again."
        confirmLabel="Remove"
      />
    </section>
  )
}

function ModelRow({
  tool,
  row,
  levels,
  busy,
  onLevel,
}: {
  tool: ToolAccessTool
  row: ToolAccessRow
  levels: ToolLevel[]
  busy: boolean
  onLevel: (l: ToolLevel | null) => void
}) {
  const other = tool.rows[tool.rows.length - 1]
  // Standard rows can inherit from a less specific key; custom added rows are
  // removed via the icon button rather than showing a misleading "Same as others"
  // option that would fall back to their family instead of Every other model.
  const follows = row.inherited || (!row.custom && row !== other && !row.default)
  const inheritLabel =
    row.inherited_from && row.inherited_from !== other.label
      ? `Same as ${row.inherited_from}`
      : 'Same as others'
  return (
    <li className="flex items-center gap-2 px-4 py-2">
      <span
        className={clsx(
          'min-w-0 flex-1 break-words text-[13px]',
          row.inherited ? 'text-muted' : 'text-fg',
        )}
      >
        {row.label}
      </span>
      {row.changed && (
        <IconButton
          label={row.custom ? `Remove ${row.label}` : `Undo the change for ${row.label}`}
          onClick={() => onLevel(null)}
          disabled={busy}
          icon={row.custom ? <X className="size-3.5" /> : <RotateCcw className="size-3.5" />}
        />
      )}
      <Select
        aria-label={`${tool.label}: ${row.label}`}
        className="w-48 shrink-0"
        value={row.inherited ? '' : row.level}
        disabled={busy}
        onChange={(e) => onLevel((e.target.value || null) as ToolLevel | null)}
      >
        {follows && <option value="">{inheritLabel}</option>}
        {levels.map((l) => (
          <option key={l} value={l}>
            {LEVEL[l]}
          </option>
        ))}
      </Select>
    </li>
  )
}

function AddModel({
  tool,
  levels,
  busy,
  onAdd,
}: {
  tool: ToolAccessTool
  levels: ToolLevel[]
  busy: boolean
  onAdd: (model: string, level: ToolLevel, done: () => void) => void
}) {
  const [open, setOpen] = useState(false)
  const [model, setModel] = useState('')
  const [level, setLevel] = useState<ToolLevel>('high')
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (!model.trim()) return
    onAdd(model, level, () => {
      setModel('')
      setOpen(false)
    })
  }
  if (!open)
    return (
      <div className="border-t border-line px-4 py-2">
        <Button
          size="sm"
          variant="ghost"
          icon={<Plus className="size-3.5" />}
          onClick={() => setOpen(true)}
        >
          Another model
        </Button>
      </div>
    )
  return (
    <form
      onSubmit={submit}
      className="flex flex-wrap items-center gap-2 border-t border-line px-4 py-3"
    >
      <Input
        autoFocus
        aria-label={`Model to add to ${tool.label}`}
        placeholder="opus 5.6, mistral, llama 5…"
        className="w-full sm:w-auto sm:flex-1"
        value={model}
        maxLength={80}
        onChange={(e) => setModel(e.target.value)}
      />
      <Select
        aria-label="Its level"
        className="w-48"
        value={level}
        onChange={(e) => setLevel(e.target.value as ToolLevel)}
      >
        {levels.map((l) => (
          <option key={l} value={l}>
            {LEVEL[l]}
          </option>
        ))}
      </Select>
      <Button type="submit" variant="primary" disabled={!model.trim()} loading={busy}>
        Add
      </Button>
      <IconButton label="Cancel" onClick={() => setOpen(false)} icon={<X className="size-4" />} />
    </form>
  )
}

const EFFORTS = ['low', 'medium', 'high', 'xhigh', 'max']

/** "What may this model do?", answered by the rules the hooks use. */
function CheckModel() {
  const [model, setModel] = useState('')
  const [effort, setEffort] = useState('high')
  const [asked, setAsked] = useState<{ model: string; effort: string } | null>(null)
  const res = useQuery(q.toolAccessCheck(asked?.model ?? '', asked?.effort ?? ''))
  return (
    <div className="border-t border-line px-4 py-3">
      <form
        className="flex flex-wrap items-center gap-2"
        onSubmit={(e) => {
          e.preventDefault()
          if (model.trim()) setAsked({ model: model.trim(), effort })
        }}
      >
        <Input
          aria-label="Model to check"
          placeholder="Check a model, such as claude-opus-5-6"
          className="w-full sm:w-auto sm:flex-1"
          value={model}
          maxLength={120}
          onChange={(e) => setModel(e.target.value)}
        />
        <Select
          aria-label="Reasoning"
          className="w-40"
          value={effort}
          onChange={(e) => setEffort(e.target.value)}
        >
          {EFFORTS.map((e) => (
            <option key={e} value={e}>
              {e === 'xhigh' ? 'Extra high' : e[0].toUpperCase() + e.slice(1)}
            </option>
          ))}
        </Select>
        <Button type="submit" disabled={!model.trim()} loading={res.isFetching}>
          Check
        </Button>
      </form>
      {res.isError && <LoadError what="the check" error={res.error} />}
      {asked && res.data && (
        <ul aria-label={`What ${asked.model} may use`} className="mt-3 grid gap-1.5 sm:grid-cols-2">
          {res.data.map((c) => (
            <li key={c.tool} className="flex items-start gap-2 text-[13px]">
              {c.allowed ? (
                <Check aria-label="Allowed" className="mt-0.5 size-4 shrink-0 text-ok" />
              ) : (
                <X aria-label="Not allowed" className="mt-0.5 size-4 shrink-0 text-danger" />
              )}
              <span className="min-w-0">
                {c.label}
                <span className="block text-xs text-subtle">
                  {c.key_label}: {words(c.level)}
                </span>
              </span>
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

function normalizeToolId(name: string): string {
  return name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
}

function AddTool({
  open,
  existingTools,
  onClose,
}: {
  open: boolean
  existingTools: ToolAccessTool[]
  onClose: () => void
}) {
  const [name, setName] = useState('')
  const [matches, setMatches] = useState('')
  const change = useChangeToolAccess()
  const lines = matches
    .split('\n')
    .map((l) => l.trim())
    .filter(Boolean)
  const id = normalizeToolId(name)
  const existing = id ? existingTools.find((t) => t.id === id) : undefined
  const isBuiltinConflict = Boolean(existing && !existing.custom)
  const isCustomReplace = Boolean(existing && existing.custom)
  const save = () =>
    change.mutate(
      { tool: name.trim(), add: lines },
      {
        onSuccess: () => {
          toast(
            isCustomReplace && existing
              ? `${existing.label} updated: its model levels were kept`
              : `${name.trim()} added: every model may use it until you choose`,
          )
          setName('')
          setMatches('')
          onClose()
        },
        onError: toastError,
      },
    )
  return (
    <Dialog
      open={open}
      onClose={onClose}
      title="Add a tool"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            disabled={!name.trim() || !lines.length || isBuiltinConflict}
            loading={change.isPending}
            onClick={save}
          >
            {isCustomReplace ? 'Replace commands' : 'Add'}
          </Button>
        </>
      }
    >
      <div className="space-y-4">
        <Field label="Name">
          <Input
            autoFocus
            value={name}
            maxLength={80}
            placeholder="Terraform"
            onChange={(e) => setName(e.target.value)}
          />
          {isBuiltinConflict && existing && (
            <p className="mt-1 text-xs text-danger">
              {existing.label} is one of Waypoint&apos;s own tools. Choose another name.
            </p>
          )}
          {isCustomReplace && existing && (
            <p className="mt-1 text-xs text-warn">
              {existing.label} already exists ({existing.covers}). Saving replaces its commands and
              keeps its saved model levels.
            </p>
          )}
        </Field>
        <Field
          label="Commands and tools, one per line"
          note="A command (terraform), a command with its first words (aws s3), or an agent tool (mcp__github__*)."
        >
          <Textarea
            rows={4}
            className="font-mono"
            value={matches}
            placeholder={'terraform\ntofu'}
            onChange={(e) => setMatches(e.target.value)}
          />
        </Field>
      </div>
    </Dialog>
  )
}
