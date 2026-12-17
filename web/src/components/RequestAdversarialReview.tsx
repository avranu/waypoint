import clsx from 'clsx'
import { AlertTriangle, CheckCircle2, Lightbulb, OctagonAlert, RotateCw, Scale } from 'lucide-react'
import {
  useRetryRequestReview,
  type AdversarialReviewVerdict,
  type RequestAdversarialFinding,
  type RequestAdversarialReview,
  type WRequest,
} from '@/lib/requests'
import { dateTime, relativeTime } from '@/lib/format'
import { Button, Spinner } from '@/components/ui/button'
import { Badge } from '@/components/ui/misc'

const verdictMeta: Record<
  AdversarialReviewVerdict,
  {
    label: string
    short: string
    badgeClass: string
    borderClass: string
    icon: typeof CheckCircle2
  }
> = {
  appropriate: {
    label: 'Appropriate',
    short: 'Reviewed',
    badgeClass: 'bg-ok/15 text-ok',
    borderClass: 'border-ok/35',
    icon: CheckCircle2,
  },
  concerns: {
    label: 'Concerns',
    short: 'Concerns',
    badgeClass: 'bg-warn/15 text-warn',
    borderClass: 'border-warn/40',
    icon: AlertTriangle,
  },
  misdirected: {
    label: 'Misdirected',
    short: 'Misdirected',
    badgeClass: 'bg-danger/15 text-danger',
    borderClass: 'border-danger/40',
    icon: OctagonAlert,
  },
}

const severityMeta: Record<RequestAdversarialFinding['severity'], { label: string; cls: string }> =
  {
    high: { label: 'High', cls: 'bg-danger/15 text-danger' },
    medium: { label: 'Medium', cls: 'bg-warn/15 text-warn' },
    low: { label: 'Low', cls: 'bg-sunken text-muted' },
  }

const categoryLabel: Record<RequestAdversarialFinding['category'], string> = {
  root_cause: 'Root cause',
  calibration: 'Calibration',
  target: 'Target',
  risk: 'Risk',
  alternative: 'Alternative',
  completeness: 'Completeness',
}

/**
 * Compact status/verdict pill shown inside request list rows (Inbox Waiting on
 * you, Project Agents). Renders purely visual spans so list row button counts
 * and accessible labels remain untouched.
 */
export function AdversarialReviewBadge({
  review,
  open,
}: {
  review?: RequestAdversarialReview
  open: boolean
}) {
  if (!review) return null
  if (review.status === 'done' && review.verdict) {
    const meta = verdictMeta[review.verdict]
    if (!meta) return null
    const Icon = meta.icon
    const count = review.findings?.length ?? 0
    const title = review.summary
      ? `Adversarial review (${meta.label}): ${review.summary}`
      : `Adversarial review: ${meta.label}`
    return (
      <span
        data-review-verdict={review.verdict}
        title={title}
        className={clsx(
          'inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-md px-1.5 py-0.5 text-[11px] font-medium',
          meta.badgeClass,
        )}
      >
        <Icon className="size-3 shrink-0" />
        <span className="hidden sm:inline">
          {meta.short}
          {count > 0 ? ` · ${count}` : ''}
        </span>
      </span>
    )
  }
  if (open && (review.status === 'pending' || review.status === 'running')) {
    return (
      <span
        data-review-status={review.status}
        title="Adversarial review running in the background (does not block deciding)"
        className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-md bg-sunken px-1.5 py-0.5 text-[11px] text-muted"
      >
        <Spinner className="size-2.5" />
        <span className="hidden sm:inline">Reviewing</span>
      </span>
    )
  }
  return null
}

/**
 * Full adversarial review panel for the Request detail page and sheet (WP-2499).
 * Composes cleanly as its own <section> so sibling advisories (such as safety
 * classifier notices) stay visually and structurally independent.
 */
export function RequestAdversarialReviewSection({ r }: { r: WRequest }) {
  const rv = r.adversarial_review
  const retry = useRetryRequestReview(r.ref)

  if (!rv || rv.status === 'skipped') return null

  const open = r.state === 'open'
  const canRetry = open && r.can_decide && (rv.status === 'error' || rv.status === 'done')
  const meta = rv.status === 'done' && rv.verdict ? verdictMeta[rv.verdict] : undefined
  const VerdictIcon = meta?.icon

  return (
    <section
      aria-label="Adversarial review"
      className={clsx(
        'mt-5 overflow-hidden rounded-xl border bg-panel',
        meta ? meta.borderClass : 'border-line',
      )}
    >
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line bg-sunken/50 px-3.5 py-2.5">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <span className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wide text-subtle">
            <Scale className="size-3.5 shrink-0" />
            Adversarial review
          </span>
          {meta && VerdictIcon && (
            <span
              className={clsx(
                'inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-[11px] font-medium',
                meta.badgeClass,
              )}
            >
              <VerdictIcon className="size-3 shrink-0" />
              {meta.label}
            </span>
          )}
          {(rv.status === 'pending' || rv.status === 'running') && (
            <Badge className="gap-1">
              <Spinner className="size-2.5" />
              {rv.status === 'running' ? 'Reviewing…' : 'Queued'}
            </Badge>
          )}
          {rv.status === 'error' && (
            <span className="inline-flex items-center gap-1 rounded-md bg-warn/15 px-1.5 py-0.5 text-[11px] font-medium text-warn">
              <AlertTriangle className="size-3 shrink-0" />
              Unavailable
            </span>
          )}
        </div>
        <div className="flex min-w-0 items-center gap-2 text-[11px] text-subtle">
          {rv.model && (
            <span className="max-w-[180px] truncate font-mono sm:max-w-[260px]" title={rv.model}>
              {rv.model}
            </span>
          )}
          {rv.finished_at && (
            <span title={dateTime(rv.finished_at)} className="shrink-0">
              {relativeTime(rv.finished_at)}
            </span>
          )}
          {canRetry && (
            <Button
              size="sm"
              variant="ghost"
              disabled={retry.isPending}
              onClick={() => retry.mutate()}
              className="h-6 px-2 text-[11px]"
            >
              <RotateCw className={clsx('size-3', retry.isPending && 'animate-spin')} />
              {rv.status === 'error' ? 'Retry' : 'Re-run'}
            </Button>
          )}
        </div>
      </div>

      <div className="space-y-3 px-3.5 py-3 text-[13px]">
        {(rv.status === 'pending' || rv.status === 'running') && (
          <p className="text-muted">
            Checking root-cause fit, target scope, and calibration in the background. You can decide
            this request at any time.
          </p>
        )}

        {rv.status === 'error' && (
          <p className="text-muted">
            Could not complete adversarial review
            {rv.error ? `: ${rv.error}` : ''}. This does not block acting on the request.
          </p>
        )}

        {rv.status === 'done' && (
          <>
            {rv.summary && <p className="leading-relaxed text-fg break-words">{rv.summary}</p>}

            {!!rv.findings?.length && (
              <ul className="space-y-2">
                {rv.findings.map((f, idx) => {
                  const sm = severityMeta[f.severity] ?? severityMeta.medium
                  const cat = categoryLabel[f.category] ?? f.category
                  return (
                    <li
                      key={`${f.title}-${idx}`}
                      className="rounded-lg border border-line bg-sunken/40 px-3 py-2"
                    >
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span
                          className={clsx(
                            'inline-flex rounded px-1.5 py-0.5 text-[10px] font-semibold uppercase tracking-wide',
                            sm.cls,
                          )}
                        >
                          {sm.label}
                        </span>
                        <Badge>{cat}</Badge>
                        <span className="min-w-0 font-medium text-fg break-words">{f.title}</span>
                      </div>
                      {f.detail && (
                        <p className="mt-1 leading-relaxed text-muted break-words">{f.detail}</p>
                      )}
                    </li>
                  )
                })}
              </ul>
            )}

            {rv.suggested_alternative && (
              <div className="flex items-start gap-2 rounded-lg border border-line bg-sunken/60 px-3 py-2">
                <Lightbulb className="mt-0.5 size-3.5 shrink-0 text-accent" />
                <div className="min-w-0">
                  <div className="text-[11px] font-semibold uppercase tracking-wide text-subtle">
                    Suggested alternative
                  </div>
                  <p className="mt-0.5 leading-relaxed text-fg break-words">
                    {rv.suggested_alternative}
                  </p>
                </div>
              </div>
            )}
          </>
        )}
      </div>
    </section>
  )
}
