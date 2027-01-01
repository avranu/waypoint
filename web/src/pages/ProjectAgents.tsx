import { lazy, Suspense, useState, type ReactNode } from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ChevronDown,
  ChevronRight,
  CirclePause,
  CirclePlay,
  GitPullRequest,
  Scale,
  Settings2,
} from 'lucide-react'
import { api, enc } from '@/lib/api'
import { invalidateProject } from '@/lib/queries'
import { agentLabel } from '@/lib/agents'
import { plural, relativeTime } from '@/lib/format'
import { kindLabel, requestsQuery, type WRequest } from '@/lib/requests'
import { pullsQuery } from '@/lib/pulls'
import { sessionsQuery } from '@/lib/sessions'
import type { Project } from '@/lib/types'
import { Button } from '@/components/ui/button'
import { toast, toastError } from '@/components/ui/toast'
import { requestIcon } from '@/components/request-icons'
import { RequestSafetyBadge } from '@/components/RequestSafetyNotice'
import { AdversarialReviewBadge } from '@/components/RequestAdversarialReview'
import { RequestAge } from '@/components/WaitingOnYou'
import { QueueTab } from './agents/Queue'
import { ProjectAutopilot } from './agents/Autopilot'
import { SessionRow } from './agents/Overview'
import { MergeFacts } from './agents/Pulls'
import { DEFAULT_DAYS, type HubFilters } from './agents/search'
import { useProject } from './Project'

const RequestSheet = lazy(() => import('./Request').then((m) => ({ default: m.RequestSheet })))

export function ProjectAgentsPage() {
  const project = useProject()
  const [request, setRequest] = useState<string | null>(null)
  const filters: HubFilters = { agent: '', project: project.key, days: DEFAULT_DAYS }
  const canEdit = project.role === 'owner' || project.role === 'editor'
  return (
    <div className="min-h-0 flex-1 overflow-y-auto pb-16">
      <div className="mx-auto w-full max-w-5xl space-y-6 px-4 pt-4 sm:px-6">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-[15px] font-semibold tracking-tight">Agents</h2>
          <div className="flex items-center gap-1">
            {canEdit && <PauseButton project={project} />}
            <Link
              to="/p/$key/settings"
              params={{ key: project.key }}
              search={{ tab: 'bots' }}
              className="inline-flex h-8 items-center gap-1.5 rounded-lg px-2 text-[13px] text-muted hover:bg-hover hover:text-fg"
            >
              <Settings2 className="size-3.5" /> Bots
            </Link>
          </div>
        </div>
        <Requests project={project.key} onOpen={setRequest} />
        {canEdit && (
          <Block title="Autopilot">
            <ProjectAutopilot projectKey={project.key} />
          </Block>
        )}
        <Sessions project={project.key} />
        <Block title="Queue">
          <QueueTab filters={filters} setFilters={() => {}} embedded />
        </Block>
        <Pulls project={project.key} />
      </div>
      {request && (
        <Suspense fallback={null}>
          <RequestSheet code={request} onClose={() => setRequest(null)} />
        </Suspense>
      )}
    </div>
  )
}

function Block({
  title,
  count,
  action,
  children,
}: {
  title: string
  count?: number
  action?: ReactNode
  children: ReactNode
}) {
  return (
    <section aria-label={title} className="space-y-2">
      <div className="flex items-center justify-between gap-2">
        <h3 className="flex items-center gap-2 text-xs font-semibold uppercase tracking-wide text-subtle">
          {title}
          {count != null && <span className="font-normal normal-case">{count}</span>}
        </h3>
        {action}
      </div>
      {children}
    </section>
  )
}

/** Agents may take new work here: the project's own switch (General settings). */
function PauseButton({ project }: { project: Project }) {
  const qc = useQueryClient()
  const paused = !!project.settings.agents_paused
  const toggle = useMutation({
    mutationFn: () =>
      api.patch<Project>(`/projects/${enc(project.key)}`, {
        settings: { ...project.settings, agents_paused: !paused },
      }),
    onSuccess: (p) => {
      qc.setQueryData(['project', p.key], p)
      invalidateProject(qc, project.key)
      qc.invalidateQueries({ queryKey: ['agents'] })
      toast(paused ? 'Agents take work here again' : 'Agents paused in this project')
    },
    onError: toastError,
  })
  return (
    <Button
      size="sm"
      icon={paused ? <CirclePlay className="size-3.5" /> : <CirclePause className="size-3.5" />}
      loading={toggle.isPending}
      onClick={() => toggle.mutate()}
    >
      {paused ? 'Resume agents' : 'Pause agents'}
    </Button>
  )
}

function ProjectRequestRow({ r, onOpen }: { r: WRequest; onOpen: (ref: string) => void }) {
  return (
    <li className="border-b border-line last:border-b-0">
      <button
        onClick={() => onOpen(r.ref)}
        className="flex w-full items-center gap-3 px-4 py-3 text-left hover:bg-hover"
      >
        <span className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-accent-soft text-fg [&>svg]:size-4">
          {requestIcon[r.kind]}
        </span>
        <span className="min-w-0 flex-1">
          <span className="block truncate text-[14px] font-medium">{r.title}</span>
          <span className="block truncate text-xs text-muted">
            {kindLabel[r.kind]}
            {r.agent ? ` · ${agentLabel(r.agent)}` : ''}
          </span>
        </span>
        <RequestSafetyBadge safety={r.safety} />
        <AdversarialReviewBadge review={r.adversarial_review} open={r.state === 'open'} />
        <RequestAge r={r} />
      </button>
    </li>
  )
}

function Requests({ project, onOpen }: { project: string; onOpen: (ref: string) => void }) {
  const [flaggedOpen, setFlaggedOpen] = useState(false)
  const list =
    useQuery(requestsQuery({ project, state: 'open', review: 'unheld' })).data?.requests ?? []
  const flaggedPage = useQuery(requestsQuery({ project, state: 'open', review: 'held' })).data
  const flagged = flaggedPage?.requests ?? []
  const flaggedCount = flaggedPage?.total ?? flagged.length
  if (!list.length && !flaggedCount) return null
  return (
    <div className="space-y-3">
      {list.length > 0 && (
        <Block title="Needs you" count={list.length}>
          <ul className="overflow-hidden rounded-xl border border-line bg-panel">
            {list.map((r) => (
              <ProjectRequestRow key={r.id} r={r} onOpen={onOpen} />
            ))}
          </ul>
        </Block>
      )}
      {flaggedCount > 0 && (
        <section aria-label="Flagged by adversarial review">
          <div className="overflow-hidden rounded-xl border border-line bg-panel">
            <button
              type="button"
              aria-expanded={flaggedOpen}
              onClick={() => setFlaggedOpen((v) => !v)}
              className="flex w-full items-center gap-3 px-4 py-2.5 text-left hover:bg-hover"
            >
              <span className="flex size-7 shrink-0 items-center justify-center rounded-lg bg-warn/15 text-warn [&>svg]:size-3.5">
                <Scale />
              </span>
              <span className="min-w-0 flex-1">
                <span className="block text-[13px] font-medium text-fg">
                  {plural(flaggedCount, 'request')} held by adversarial review
                </span>
                <span className="block text-[12px] text-muted">
                  Flagged as concerns or misdirected; active agents were notified to revise. Click
                  to inspect or decide anyway.
                </span>
              </span>
              {flaggedOpen ? (
                <ChevronDown className="size-4 shrink-0 text-subtle" />
              ) : (
                <ChevronRight className="size-4 shrink-0 text-subtle" />
              )}
            </button>
            {flaggedOpen && (
              <>
                {flagged.length > 0 ? (
                  <ul className="border-t border-line">
                    {flagged.map((r) => (
                      <ProjectRequestRow key={r.id} r={r} onOpen={onOpen} />
                    ))}
                  </ul>
                ) : (
                  <p className="border-t border-line px-4 py-2.5 text-[12px] text-subtle">
                    No held requests loaded on this page.
                  </p>
                )}
                {flagged.length > 0 && flaggedCount > flagged.length && (
                  <p className="border-t border-line px-4 py-2 text-[12px] text-subtle">
                    Showing the newest {flagged.length} of {flaggedCount} held requests.
                  </p>
                )}
              </>
            )}
          </div>
        </section>
      )}
    </div>
  )
}

function Sessions({ project }: { project: string }) {
  const data = useQuery(sessionsQuery({ project, state: 'active', limit: 10 })).data
  if (!data?.sessions.length) return null
  return (
    <Block
      title="Sessions now"
      count={data.total}
      action={
        <Link
          to="/agents"
          search={{ tab: 'sessions', project }}
          className="text-xs text-muted hover:text-fg"
        >
          All sessions
        </Link>
      }
    >
      <ul
        className="divide-y divide-line overflow-hidden rounded-xl border border-line bg-panel"
        aria-label="Sessions"
      >
        {data.sessions.map((s) => (
          <li key={s.id}>
            <SessionRow s={s} showWhere />
          </li>
        ))}
      </ul>
    </Block>
  )
}

function Pulls({ project }: { project: string }) {
  const all = useQuery(pullsQuery({ project, agent: '', days: DEFAULT_DAYS, state: 'open', q: '' }))
    .data?.pulls
  const pulls = (all ?? []).filter((p) => p.agents.length > 0)
  if (!pulls.length) return null
  return (
    <Block
      title="Agent pull requests"
      count={pulls.length}
      action={
        <Link
          to="/agents"
          search={{ tab: 'pulls', project }}
          className="text-xs text-muted hover:text-fg"
        >
          All pull requests
        </Link>
      }
    >
      <ul className="divide-y divide-line overflow-hidden rounded-xl border border-line bg-panel">
        {pulls.map((pr) => (
          <li key={pr.id}>
            <Link
              to="/agents"
              search={{ tab: 'pulls', pr: pr.id, project }}
              className="flex items-start gap-3 px-4 py-3 hover:bg-hover"
            >
              <GitPullRequest className="mt-0.5 size-4 shrink-0 text-subtle" />
              <span className="min-w-0 flex-1">
                <span className="block truncate text-[13px] font-medium">{pr.title}</span>
                <span className="block truncate text-xs text-subtle">
                  {pr.repo}#{pr.number} · {agentLabel(pr.agents[0])}
                  {pr.state === 'draft' && ' · draft'}
                </span>
                <span className="mt-0.5 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">
                  <MergeFacts pr={pr} />
                </span>
              </span>
              <span className="shrink-0 pt-0.5 text-xs text-subtle">
                {relativeTime(pr.last_activity)}
              </span>
            </Link>
          </li>
        ))}
      </ul>
    </Block>
  )
}
