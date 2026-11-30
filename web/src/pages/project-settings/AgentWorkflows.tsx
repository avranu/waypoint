import { useEffect, useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowDown,
  ArrowUp,
  Bot,
  Layers,
  Pencil,
  Plus,
  RotateCcw,
  Trash2,
  Workflow as WorkflowIcon,
  X,
} from 'lucide-react'
import { api, enc } from '@/lib/api'
import { q, structuredConfigQuery, structuredOutcomesQuery } from '@/lib/queries'
import { AGENT_SUGGESTIONS, workflowPath, workflowsQuery } from '@/lib/agents'
import { Button, IconButton } from '@/components/ui/button'
import { Confirm, Dialog } from '@/components/ui/dialog'
import { Field, Input, Select, Textarea } from '@/components/ui/input'
import { Badge, Empty, LoadError } from '@/components/ui/misc'
import { toast, toastError } from '@/components/ui/toast'
import type {
  Project,
  StructuredStageSpec,
  StructuredStrategyConfig,
  Workflow,
  WorkflowStep,
} from '@/lib/types'
import { List, ReadOnlyNote, TabIntro } from './shared'

export function AgentWorkflowsTab({ project }: { project: Project }) {
  const qc = useQueryClient()
  const admin = !!useQuery(q.me()).data?.is_admin
  const owner = project.role === 'owner' || admin
  const workflows = useQuery(workflowsQuery(project.key))
  const [editing, setEditing] = useState<Workflow | 'new' | 'new-shared' | null>(null)
  const [deleting, setDeleting] = useState<Workflow | null>(null)
  const refresh = () => qc.invalidateQueries({ queryKey: ['workflows'] })
  const del = useMutation({
    mutationFn: (id: number) => api.del(workflowPath(id)),
    onSettled: refresh,
    onError: toastError,
  })
  const list = workflows.data ?? []
  const mayEdit = (w: Workflow) => (w.project_id === null ? admin : owner)
  return (
    <div className="space-y-5">
      <TabIntro
        title="Workflows"
        actions={
          owner && (
            <Button
              size="sm"
              variant="primary"
              icon={<Plus className="size-3.5" />}
              onClick={() => setEditing('new')}
            >
              New workflow
            </Button>
          )
        }
      >
        Steps an issue goes through, like plan → implement → review. A step can be limited to
        certain agents, or to a <b>different</b> agent than the step before, so work gets a second
        pair of eyes. Agents move issues on as they finish each step.
      </TabIntro>
      {!owner && <ReadOnlyNote>Only project owners can change workflows.</ReadOnlyNote>}
      {workflows.isError ? (
        <LoadError what="Workflows" error={workflows.error} />
      ) : list.length === 0 ? (
        !workflows.isPending && <Empty icon={<WorkflowIcon />} title="No workflows yet" />
      ) : (
        <List>
          {list.map((w) => (
            <li key={w.id} className="flex items-center gap-3 px-4 py-3">
              <WorkflowIcon className="size-4 shrink-0 text-muted" />
              <div className="min-w-0 flex-1">
                <div className="flex items-center gap-2 text-[13px] font-medium">
                  <span className="truncate">{w.name}</span>
                  {w.project_id === null && <Badge>Shared</Badge>}
                </div>
                <div className="truncate text-xs text-subtle">
                  {w.steps.map((s) => s.name).join(' → ') || 'No steps'}
                </div>
              </div>
              {mayEdit(w) && (
                <>
                  <IconButton
                    label={`Edit ${w.name}`}
                    onClick={() => setEditing(w)}
                    icon={<Pencil className="size-3.5" />}
                  />
                  <IconButton
                    label={`Delete ${w.name}`}
                    onClick={() => setDeleting(w)}
                    icon={<Trash2 className="size-3.5" />}
                  />
                </>
              )}
            </li>
          ))}
        </List>
      )}
      {admin && (
        <Button
          size="sm"
          variant="ghost"
          icon={<Plus className="size-3.5" />}
          onClick={() => setEditing('new-shared')}
        >
          New shared workflow (every project)
        </Button>
      )}
      <WorkflowDialog
        project={project}
        workflow={editing}
        onClose={() => setEditing(null)}
        onSaved={refresh}
      />
      <Confirm
        open={!!deleting}
        onClose={() => setDeleting(null)}
        title={`Delete the ${deleting?.name} workflow?`}
        body="Issues on it keep their current step name but leave the workflow."
        confirmLabel="Delete"
        onConfirm={() => deleting && del.mutate(deleting.id)}
      />
      <AdaptiveStrategySection project={project} owner={owner} />
    </div>
  )
}

const blankStep = (): WorkflowStep => ({ name: '', agent: '', instructions: '' })

function WorkflowDialog({
  project,
  workflow,
  onClose,
  onSaved,
}: {
  project: Project
  workflow: Workflow | 'new' | 'new-shared' | null
  onClose: () => void
  onSaved: () => void
}) {
  const existing = workflow && typeof workflow === 'object' ? workflow : null
  const [name, setName] = useState('')
  const [steps, setSteps] = useState<WorkflowStep[]>([])
  useEffect(() => {
    if (!workflow) return
    setName(existing?.name ?? '')
    setSteps(existing?.steps.map((s) => ({ ...s })) ?? [blankStep(), blankStep()])
  }, [workflow]) // eslint-disable-line react-hooks/exhaustive-deps
  const save = useMutation({
    mutationFn: () => {
      const body = { name: name.trim(), steps: steps.filter((s) => s.name.trim()) }
      return existing
        ? api.patch(workflowPath(existing.id), body)
        : api.post('/workflows', { ...body, project: workflow === 'new' ? project.key : '' })
    },
    onSuccess: () => {
      onSaved()
      onClose()
    },
    onError: toastError,
  })
  const tokens = useQuery({ ...q.tokens(), enabled: !!workflow }).data
  const suggestions = useMemo(
    () => [
      ...new Set([
        'any',
        ...AGENT_SUGGESTIONS,
        ...(tokens ?? []).flatMap((t) => (t.agent ? [t.agent] : [])),
      ]),
    ],
    [tokens],
  )
  const set = (i: number, patch: Partial<WorkflowStep>) =>
    setSteps((all) => all.map((s, j) => (j === i ? { ...s, ...patch } : s)))
  const move = (i: number, d: -1 | 1) =>
    setSteps((all) => {
      const next = [...all]
      ;[next[i], next[i + d]] = [next[i + d], next[i]]
      return next
    })
  const shared = workflow === 'new-shared' || existing?.project_id === null
  const valid = !!name.trim() && steps.some((s) => s.name.trim())
  return (
    <Dialog
      open={!!workflow}
      onClose={onClose}
      title={existing ? `Edit ${existing.name}` : shared ? 'New shared workflow' : 'New workflow'}
      wide
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            disabled={!valid}
            loading={save.isPending}
            onClick={() => save.mutate()}
          >
            Save workflow
          </Button>
        </>
      }
    >
      <form
        className="space-y-4 p-4"
        onSubmit={(e) => {
          e.preventDefault()
          if (valid) save.mutate()
        }}
      >
        {shared && (
          <p className="rounded-lg bg-sunken px-3 py-2 text-xs text-muted">
            Shared: available in every project. Changes apply everywhere.
          </p>
        )}
        <Field label="Name">
          <Input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="Agent pipeline"
            autoFocus
          />
        </Field>
        <div>
          <div className="mb-1.5 text-[13px] font-medium">Steps</div>
          <ol className="space-y-2">
            {steps.map((s, i) => (
              <li key={i} className="rounded-lg border border-line p-3">
                <div className="flex items-center gap-2">
                  <span className="flex size-5 shrink-0 items-center justify-center rounded-full bg-sunken text-[11px] font-semibold text-muted">
                    {i + 1}
                  </span>
                  <Input
                    value={s.name}
                    onChange={(e) => set(i, { name: e.target.value })}
                    placeholder={['Plan', 'Implement', 'Review', 'Test'][i] ?? 'Step name'}
                    aria-label={`Step ${i + 1} name`}
                    className="flex-1"
                  />
                  <IconButton
                    label="Move up"
                    size="xs"
                    disabled={i === 0}
                    onClick={() => move(i, -1)}
                    icon={<ArrowUp className="size-3.5" />}
                  />
                  <IconButton
                    label="Move down"
                    size="xs"
                    disabled={i === steps.length - 1}
                    onClick={() => move(i, 1)}
                    icon={<ArrowDown className="size-3.5" />}
                  />
                  <IconButton
                    label={`Remove step ${i + 1}`}
                    size="xs"
                    onClick={() => setSteps((all) => all.filter((_, j) => j !== i))}
                    icon={<X className="size-3.5" />}
                  />
                </div>
                <div className="mt-2 grid gap-2 sm:grid-cols-[17rem_1fr] sm:pl-7">
                  <StepAgent
                    step={i + 1}
                    value={s.agent ?? ''}
                    onChange={(agent) => set(i, { agent })}
                  />
                  <Textarea
                    value={s.instructions ?? ''}
                    onChange={(e) => set(i, { instructions: e.target.value })}
                    rows={2}
                    autoGrow
                    className="resize-none overflow-hidden"
                    placeholder="What to do in this step, for the agent or person taking it"
                    aria-label={`Step ${i + 1} instructions`}
                  />
                </div>
                <div className="mt-2 space-y-2 sm:pl-7">
                  <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-muted">
                    <label className="inline-flex cursor-pointer items-center gap-1.5">
                      <input
                        type="checkbox"
                        className="accent-accent"
                        checked={!!s.fresh_session}
                        onChange={(e) => set(i, { fresh_session: e.target.checked })}
                      />
                      <span>Fresh session</span>
                    </label>
                    <label className="inline-flex cursor-pointer items-center gap-1.5">
                      <input
                        type="checkbox"
                        className="accent-accent"
                        checked={!!s.blind}
                        onChange={(e) => set(i, { blind: e.target.checked })}
                      />
                      <span>Blind (hide upcoming steps)</span>
                    </label>
                    <label className="inline-flex cursor-pointer items-center gap-1.5">
                      <input
                        type="checkbox"
                        className="accent-accent"
                        checked={!!s.review_enabled}
                        onChange={(e) =>
                          set(i, {
                            review_enabled: e.target.checked,
                            max_review_rounds: e.target.checked
                              ? s.max_review_rounds || 3
                              : s.max_review_rounds,
                          })
                        }
                      />
                      <span>Adversarial review loop</span>
                    </label>
                  </div>
                  <Input
                    value={s.done_condition ?? ''}
                    onChange={(e) => set(i, { done_condition: e.target.value })}
                    placeholder="Done condition (optional: concrete criteria before completing this step)"
                    aria-label={`Step ${i + 1} done condition`}
                  />
                  {s.review_enabled && (
                    <div className="grid gap-2 sm:grid-cols-3">
                      <Input
                        value={s.first_review_model ?? ''}
                        onChange={(e) => set(i, { first_review_model: e.target.value })}
                        placeholder="Round 1 model (e.g. cursor/grok-4.7-high)"
                        aria-label={`Step ${i + 1} first review model`}
                      />
                      <Input
                        value={s.followup_review_model ?? ''}
                        onChange={(e) => set(i, { followup_review_model: e.target.value })}
                        placeholder="Follow-up model (default chain)"
                        aria-label={`Step ${i + 1} follow-up review model`}
                      />
                      <Input
                        type="number"
                        min={1}
                        max={10}
                        value={s.max_review_rounds ?? 3}
                        onChange={(e) => {
                          const n = parseInt(e.target.value, 10)
                          set(i, { max_review_rounds: Number.isNaN(n) ? 3 : n })
                        }}
                        placeholder="Max rounds (3)"
                        aria-label={`Step ${i + 1} max review rounds`}
                      />
                    </div>
                  )}
                </div>
              </li>
            ))}
          </ol>
          <datalist id="wf-agents">
            {suggestions.map((a) => (
              <option key={a} value={a} />
            ))}
          </datalist>
          <Button
            size="sm"
            variant="ghost"
            className="mt-2"
            icon={<Plus className="size-3.5" />}
            onClick={() => setSteps((all) => [...all, blankStep()])}
          >
            Add step
          </Button>
        </div>
      </form>
    </Dialog>
  )
}

/** Who takes a step: the issue's own agent, a different or the same one as
 * the step before, or agents matching a spec (a family or model). */
const RELATIVE = ['', 'different', 'same']

function StepAgent({
  step,
  value,
  onChange,
}: {
  step: number
  value: string
  onChange: (v: string) => void
}) {
  const [typing, setTyping] = useState(false)
  const v = value.trim().toLowerCase()
  const specific = typing || !RELATIVE.includes(v)
  return (
    <div className="flex flex-col gap-2 self-start">
      <Select
        value={specific ? 'specific' : v}
        onChange={(e) => {
          setTyping(false)
          onChange(e.target.value === 'specific' ? 'any' : e.target.value)
        }}
        aria-label={`Step ${step} agent`}
        icon={<Bot className="size-3.5 shrink-0 text-subtle" />}
      >
        <option value="">Issue's agent</option>
        <option value="different">A different agent than before</option>
        <option value="same">The same agent as before</option>
        <option value="specific">Specific agents…</option>
      </Select>
      {specific && (
        <Input
          value={value}
          onChange={(e) => {
            setTyping(e.target.value.trim() === '')
            onChange(e.target.value)
          }}
          onBlur={() => setTyping(false)}
          placeholder="any, claude, haiku 5.5…"
          aria-label={`Step ${step} agent spec`}
          list="wf-agents"
        />
      )}
    </div>
  )
}

function AdaptiveStrategySection({ project, owner }: { project: Project; owner: boolean }) {
  const qc = useQueryClient()
  const cfgQuery = useQuery(structuredConfigQuery(project.key))
  const outcomesQuery = useQuery(structuredOutcomesQuery(project.key))
  const [draft, setDraft] = useState<StructuredStrategyConfig | null>(null)
  const [dirty, setDirty] = useState(false)

  useEffect(() => {
    if (cfgQuery.data && !dirty) {
      setDraft(structuredClone(cfgQuery.data.config))
    }
  }, [cfgQuery.data, dirty])

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['structured-config', project.key] })
    qc.invalidateQueries({ queryKey: ['structured-outcomes', project.key] })
  }

  const save = useMutation({
    mutationFn: () => {
      if (!draft || !cfgQuery.data) return Promise.resolve(null)
      const expected =
        cfgQuery.data.source === 'project' && cfgQuery.data.version > 0
          ? cfgQuery.data.version
          : undefined
      return api.put(`/projects/${enc(project.key)}/structured/config`, {
        expected_version: expected,
        config: draft,
      })
    },
    onSuccess: () => {
      setDirty(false)
      invalidate()
      toast('Saved adaptive workflow strategy', { kind: 'success' })
    },
    onError: toastError,
  })

  const reset = useMutation({
    mutationFn: () => api.del(`/projects/${enc(project.key)}/structured/config`),
    onSuccess: () => {
      setDirty(false)
      invalidate()
      toast('Reset strategy to system defaults', { kind: 'success' })
    },
    onError: toastError,
  })

  const patch = (update: Partial<StructuredStrategyConfig>) => {
    setDraft((prev) => (prev ? { ...prev, ...update } : prev))
    setDirty(true)
  }

  const patchStage = (idx: number, update: Partial<StructuredStageSpec>) => {
    setDraft((prev) =>
      prev
        ? {
            ...prev,
            stages: prev.stages.map((st, i) => (i === idx ? { ...st, ...update } : st)),
          }
        : prev,
    )
    setDirty(true)
  }

  const resolved = cfgQuery.data
  const outcomes = outcomesQuery.data

  return (
    <section className="space-y-4 border-t border-line pt-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 items-center gap-2">
          <Layers className="size-4 shrink-0 text-muted" />
          <h3 className="text-[15px] font-semibold tracking-tight">
            Adaptive multi-stage strategy
          </h3>
          {resolved && (
            <Badge>
              {resolved.source === 'system'
                ? 'Default'
                : resolved.source === 'project'
                  ? `Project v${resolved.version}`
                  : `Repo v${resolved.version}`}
            </Badge>
          )}
        </div>
        {owner && draft && (
          <div className="flex shrink-0 items-center gap-2">
            {resolved?.source === 'project' && (
              <Button
                size="sm"
                variant="ghost"
                icon={<RotateCcw className="size-3.5" />}
                loading={reset.isPending}
                onClick={() => reset.mutate()}
              >
                Reset
              </Button>
            )}
            <Button
              size="sm"
              variant="primary"
              disabled={!dirty}
              loading={save.isPending}
              onClick={() => save.mutate()}
            >
              Save strategy
            </Button>
          </div>
        )}
      </div>
      <p className="text-xs leading-relaxed text-subtle">
        Routine tasks stay fast autonomous one-shot runs. Higher-risk, complex, or previously failed
        tasks automatically escalate into blind multi-stage execution (Plan → Failing TDD Tests →
        Implement → Full Test Coverage → Ship) with independent adversarial review between stages.
      </p>

      {cfgQuery.isError ? (
        <LoadError what="Adaptive strategy" error={cfgQuery.error} />
      ) : !draft ? (
        <div className="rounded-lg border border-line bg-sunken px-3 py-4 text-xs text-muted">
          Loading adaptive strategy…
        </div>
      ) : (
        <div className="space-y-4 rounded-xl border border-line bg-panel p-4">
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="Execution mode">
              <Select
                aria-label="Structured strategy mode"
                disabled={!owner}
                value={draft.mode}
                onChange={(e) =>
                  patch({ mode: e.target.value as StructuredStrategyConfig['mode'] })
                }
              >
                <option value="adaptive">Adaptive (escalate high-risk tasks)</option>
                <option value="oneshot">One-shot (always autonomous)</option>
                <option value="structured">Structured (always multi-stage)</option>
              </Select>
            </Field>
            <Field label="Risk escalation threshold (0.5–20)">
              <Input
                type="number"
                step="0.5"
                min={0.5}
                max={20}
                disabled={!owner || draft.mode !== 'adaptive'}
                aria-label="Risk escalation threshold"
                value={draft.risk_threshold}
                onChange={(e) => {
                  const n = parseFloat(e.target.value)
                  if (!Number.isNaN(n)) patch({ risk_threshold: n })
                }}
              />
            </Field>
          </div>

          <div className="flex flex-wrap gap-x-5 gap-y-2 text-xs text-muted">
            <label className="inline-flex cursor-pointer items-center gap-1.5">
              <input
                type="checkbox"
                className="accent-accent"
                disabled={!owner || draft.mode !== 'adaptive'}
                checked={draft.escalate_on_prior_failure}
                onChange={(e) => patch({ escalate_on_prior_failure: e.target.checked })}
              />
              <span>Escalate after prior failure or reopen</span>
            </label>
            <label className="inline-flex cursor-pointer items-center gap-1.5">
              <input
                type="checkbox"
                className="accent-accent"
                disabled={!owner || draft.mode !== 'adaptive'}
                checked={draft.escalate_on_subtasks}
                onChange={(e) => patch({ escalate_on_subtasks: e.target.checked })}
              />
              <span>Escalate epics / issues with subtasks</span>
            </label>
            <label className="inline-flex cursor-pointer items-center gap-1.5">
              <input
                type="checkbox"
                className="accent-accent"
                disabled={!owner || draft.mode !== 'adaptive'}
                checked={draft.escalate_on_high_risk}
                onChange={(e) => patch({ escalate_on_high_risk: e.target.checked })}
              />
              <span>Escalate high provenance risk</span>
            </label>
          </div>

          <Field
            label="Always-escalate WQL query (optional)"
            hint="Issues matching this query escalate to structured stages in adaptive mode."
          >
            <Input
              disabled={!owner || draft.mode !== 'adaptive'}
              aria-label="Adaptive escalation WQL query"
              value={draft.match_query ?? ''}
              onChange={(e) => patch({ match_query: e.target.value })}
              placeholder="e.g. label:security OR priority:urgent"
            />
          </Field>

          <div className="space-y-2">
            <div className="text-[12px] font-medium text-muted">Stages</div>
            <ul className="divide-y divide-line rounded-lg border border-line">
              {draft.stages.map((st, idx) => (
                <li
                  key={st.id}
                  className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs"
                >
                  <div className="flex min-w-0 items-center gap-2">
                    <input
                      type="checkbox"
                      className="accent-accent"
                      disabled={!owner}
                      aria-label={`Enable stage ${st.name}`}
                      checked={st.enabled}
                      onChange={(e) => patchStage(idx, { enabled: e.target.checked })}
                    />
                    <span className={st.enabled ? 'font-medium' : 'text-subtle line-through'}>
                      {st.name}
                    </span>
                    {st.non_diff_review && <Badge>Plan review</Badge>}
                    {st.allow_red_tests && <Badge>Red TDD</Badge>}
                  </div>
                  <div className="flex flex-wrap items-center gap-3 text-[11px] text-subtle">
                    <label className="inline-flex cursor-pointer items-center gap-1">
                      <input
                        type="checkbox"
                        className="accent-accent"
                        disabled={!owner || !st.enabled}
                        checked={st.fresh_session}
                        onChange={(e) => patchStage(idx, { fresh_session: e.target.checked })}
                      />
                      <span>Fresh</span>
                    </label>
                    <label className="inline-flex cursor-pointer items-center gap-1">
                      <input
                        type="checkbox"
                        className="accent-accent"
                        disabled={!owner || !st.enabled}
                        checked={st.blind}
                        onChange={(e) => patchStage(idx, { blind: e.target.checked })}
                      />
                      <span>Blind</span>
                    </label>
                    <label className="inline-flex cursor-pointer items-center gap-1">
                      <input
                        type="checkbox"
                        className="accent-accent"
                        disabled={!owner || !st.enabled}
                        checked={st.review_enabled}
                        onChange={(e) => patchStage(idx, { review_enabled: e.target.checked })}
                      />
                      <span>Review</span>
                    </label>
                  </div>
                </li>
              ))}
            </ul>
          </div>

          {outcomes && outcomes.total > 0 && (
            <div className="space-y-1.5 border-t border-line pt-3">
              <div className="text-[12px] font-medium text-muted">
                Measured outcomes (last {outcomes.days} days · {outcomes.total} decisions)
              </div>
              <div className="grid gap-2 sm:grid-cols-2">
                {outcomes.buckets.map((b) => (
                  <div
                    key={b.strategy}
                    className="rounded-lg border border-line bg-sunken px-3 py-2 text-xs"
                  >
                    <div className="flex items-center justify-between font-medium">
                      <span className="capitalize">{b.strategy}</span>
                      <span>{Math.round(b.ship_rate * 100)}% shipped</span>
                    </div>
                    <div className="mt-1 text-[11px] text-subtle">
                      {b.shipped}/{b.total} shipped · avg risk {b.avg_risk_score.toFixed(1)} · avg
                      rounds {b.avg_review_rounds.toFixed(1)} · {b.total_findings} findings
                    </div>
                  </div>
                ))}
              </div>
            </div>
          )}
        </div>
      )}
    </section>
  )
}
