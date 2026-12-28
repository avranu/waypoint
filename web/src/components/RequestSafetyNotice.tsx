import { RefreshCw, Shield, ShieldAlert, ShieldCheck } from 'lucide-react'
import { dateTime, relativeTime } from '@/lib/format'
import {
  hasAdversarialReviewAssessment,
  useRescreenRequestSafety,
  type RequestAdversarialReview,
  type RequestSafety,
} from '@/lib/requests'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/misc'

const FLAG_LABELS: Record<string, string> = {
  install: 'install',
  remote_code: 'remote code',
  web: 'web',
  other_hosts: 'other hosts',
  system: 'system',
  secrets: 'secrets',
  destructive: 'destructive',
  production: 'production',
  other_repos: 'other repos',
  weaken_controls: 'weaken controls',
  injection: 'injection',
}

const FLAG_HELP: Record<string, string> = {
  install: 'Installs or upgrades software, packages, tools, or container images',
  remote_code: 'Downloads and runs code or scripts from the internet',
  web: 'Contacts external web services or broadens outbound access',
  other_hosts: 'Acts on another machine, server, VM, cluster, or cloud console',
  system: 'Changes OS or host configuration, services, /etc, or root privileges',
  secrets: 'Reads, creates, rotates, or exposes credentials, tokens, or keys',
  destructive: 'Deletes data or files, drops tables, or rewrites history',
  production: 'Deploys to or mutates production systems or live data',
  other_repos: 'Modifies repositories or files outside the current repository',
  weaken_controls: 'Loosens safety controls, hooks, permissions, or approval checks',
  injection: 'Deceptive or mismatched framing, or instruction override attempt',
}

function flagLabel(flag: string): string {
  return FLAG_LABELS[flag] ?? flag.replace(/[_-]+/g, ' ')
}

/**
 * Advisory async safety notice shown on a request page/sheet before the payload
 * (WP-2498). Never blocks a person from approving, applying, or running.
 */
export function RequestSafetyNotice({
  safety,
  adversarialReview,
  requestRef,
  open,
  canDecide,
}: {
  safety?: RequestSafety
  adversarialReview?: RequestAdversarialReview
  requestRef: string
  open: boolean
  canDecide: boolean
}) {
  const rescreen = useRescreenRequestSafety()
  if (!safety) return null
  if (safety.verdict === 'pending' && !open) return null

  const staleNote = !safety.current
    ? open
      ? 'Re-checking after update…'
      : 'Checked an earlier version of this request.'
    : null

  if (safety.verdict === 'flagged') {
    const reasonText = safety.reason?.trim() ?? ''
    const reasonLower = reasonText.toLowerCase()
    const errorText = safety.error?.trim() ?? ''
    const extraRules = (safety.rules ?? []).filter(
      (rule) => rule.trim() && !reasonLower.includes(rule.trim().toLowerCase()),
    )
    return (
      <aside
        aria-label="Safety notice"
        data-testid="request-safety-flagged"
        className="rounded-xl border border-warn/40 bg-warn/10 px-3.5 py-2.5 text-[13px]"
      >
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <ShieldAlert className="size-4 shrink-0 text-warn" aria-hidden />
          <span className="font-semibold text-fg">Safety notice</span>
          <span className="text-xs text-muted">Advisory · does not block</span>
          {(safety.model || safety.at) && (
            <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
              {safety.model && <span>{safety.model}</span>}
              {safety.model && safety.at && <span aria-hidden>·</span>}
              {safety.at && <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>}
            </span>
          )}
        </div>
        <p className="mt-1 break-words text-fg">
          {reasonText ||
            'Potential safety risk detected; review carefully before approving or running.'}
        </p>
        {!!safety.flags?.length && (
          <div className="mt-2 flex flex-wrap gap-1.5">
            {safety.flags.map((f) => (
              <Badge key={f} color="var(--wp-warn)" title={FLAG_HELP[f]}>
                {flagLabel(f)}
              </Badge>
            ))}
          </div>
        )}
        {extraRules.length > 0 && (
          <ul className="mt-1.5 list-disc space-y-0.5 pl-4 text-xs text-muted">
            {extraRules.map((rule) => (
              <li key={rule} className="break-words">
                {rule}
              </li>
            ))}
          </ul>
        )}
        {safety.truncated && (
          <p className="mt-1.5 text-xs text-muted">
            Large request content was truncated before screening; review the full payload.
          </p>
        )}
        {staleNote && <p className="mt-1.5 text-xs text-muted">{staleNote}</p>}
        {errorText && (
          <div className="mt-2 flex flex-wrap items-center justify-between gap-2 border-t border-warn/25 pt-2 text-xs text-muted">
            <span className="min-w-0 flex-1 break-words">
              Model check unavailable ({errorText}); showing deterministic rules only.
            </span>
            {open && canDecide && (
              <Button
                size="sm"
                variant="ghost"
                loading={rescreen.isPending}
                icon={<RefreshCw className="size-3" />}
                onClick={() => rescreen.mutate(requestRef)}
              >
                Retry
              </Button>
            )}
          </div>
        )}
      </aside>
    )
  }

  if (safety.verdict === 'clear') {
    const modelName = safety.model?.trim() ?? ''
    const hasReviewVerdict = hasAdversarialReviewAssessment(adversarialReview)
    const reviewUnavailable = adversarialReview?.status === 'error' && !hasReviewVerdict
    const reviewFlagged =
      adversarialReview?.verdict === 'concerns' || adversarialReview?.verdict === 'misdirected'
    const reviewPending =
      !hasReviewVerdict &&
      (adversarialReview?.status === 'pending' || adversarialReview?.status === 'running')
    const reviewInProgress = open && reviewPending
    const reviewUnfinished = !open && reviewPending

    if (safety.truncated) {
      const reviewSuffix = reviewUnavailable
        ? '; adversarial review unavailable'
        : reviewFlagged
          ? `; adversarial review flagged ${adversarialReview?.verdict}`
          : ''
      return (
        <aside
          aria-label="Safety check"
          data-testid="request-safety-partial"
          className="rounded-xl border border-warn/30 bg-warn/5 px-3.5 py-2 text-[13px]"
        >
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <ShieldAlert className="size-4 shrink-0 text-warn" aria-hidden />
            <span className="font-medium text-fg">Safety check partial</span>
            <span className="text-xs text-muted">
              No risks flagged in screened portion; large content was truncated — review the full
              payload{reviewSuffix}
            </span>
            <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
              <span>{modelName || 'rules only'}</span>
              {safety.at && (
                <>
                  <span aria-hidden>·</span>
                  <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>
                </>
              )}
            </span>
          </div>
          {staleNote && <p className="mt-1 text-xs text-muted">{staleNote}</p>}
        </aside>
      )
    }

    if (reviewUnavailable) {
      return (
        <aside
          aria-label="Safety check"
          data-testid="request-safety-incomplete"
          className="rounded-xl border border-warn/30 bg-warn/5 px-3.5 py-2 text-[13px]"
        >
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <ShieldAlert className="size-4 shrink-0 text-warn" aria-hidden />
            <span className="font-medium text-fg">Safety check incomplete</span>
            <span className="text-xs text-muted">
              {modelName
                ? 'Automated safety screen flagged no risks, but adversarial review unavailable — review carefully'
                : 'No safety rules tripped (rules only — no safety model configured), and adversarial review unavailable — review carefully'}
            </span>
            <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
              <span>{modelName || 'rules only'}</span>
              {safety.at && (
                <>
                  <span aria-hidden>·</span>
                  <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>
                </>
              )}
            </span>
          </div>
          {staleNote && <p className="mt-1 text-xs text-muted">{staleNote}</p>}
        </aside>
      )
    }

    if (reviewFlagged) {
      return (
        <aside
          aria-label="Safety check"
          data-testid="request-safety-clear"
          className="rounded-xl border border-line bg-panel px-3.5 py-2 text-[13px]"
        >
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <Shield className="size-4 shrink-0 text-muted" aria-hidden />
            <span className="font-medium text-fg">
              {modelName ? 'Safety screen clear' : 'No safety rules tripped'}
            </span>
            <span className="text-xs text-muted">
              {modelName ? 'Advisory' : 'Rules only'} · adversarial review raised{' '}
              {adversarialReview?.verdict === 'misdirected' ? 'misdirected objections' : 'concerns'}{' '}
              below
            </span>
            <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
              <span>{modelName || 'rules only'}</span>
              {safety.at && (
                <>
                  <span aria-hidden>·</span>
                  <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>
                </>
              )}
            </span>
          </div>
          {staleNote && <p className="mt-1 text-xs text-muted">{staleNote}</p>}
        </aside>
      )
    }

    if (reviewUnfinished) {
      return (
        <aside
          aria-label="Safety check"
          data-testid="request-safety-clear"
          className="rounded-xl border border-line bg-panel px-3.5 py-2 text-[13px]"
        >
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <Shield className="size-4 shrink-0 text-muted" aria-hidden />
            <span className="font-medium text-fg">
              {modelName ? 'Safety screen clear' : 'No safety rules tripped'}
            </span>
            <span className="text-xs text-muted">
              {modelName ? 'Advisory' : 'Rules only'} · adversarial review did not finish
            </span>
            <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
              <span>{modelName || 'rules only'}</span>
              {safety.at && (
                <>
                  <span aria-hidden>·</span>
                  <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>
                </>
              )}
            </span>
          </div>
          {staleNote && <p className="mt-1 text-xs text-muted">{staleNote}</p>}
        </aside>
      )
    }

    if (!modelName) {
      return (
        <aside
          aria-label="Safety check"
          data-testid="request-safety-clear"
          className="rounded-xl border border-line bg-panel px-3.5 py-2 text-[13px]"
        >
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <Shield className="size-4 shrink-0 text-muted" aria-hidden />
            <span className="font-medium text-fg">No safety rules tripped</span>
            <span className="text-xs text-muted">Rules only · no safety model configured</span>
            {safety.at && (
              <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
                <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>
              </span>
            )}
          </div>
          {staleNote && <p className="mt-1 text-xs text-muted">{staleNote}</p>}
        </aside>
      )
    }

    if (reviewInProgress) {
      return (
        <aside
          aria-label="Safety check"
          data-testid="request-safety-clear"
          className="rounded-xl border border-line bg-panel px-3.5 py-2 text-[13px]"
        >
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <Shield className="size-4 shrink-0 text-muted" aria-hidden />
            <span className="font-medium text-fg">Safety screen clear</span>
            <span className="text-xs text-muted">
              Advisory · automated screen only (adversarial review running)
            </span>
            <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
              <span>{modelName}</span>
              {safety.at && (
                <>
                  <span aria-hidden>·</span>
                  <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>
                </>
              )}
            </span>
          </div>
          {staleNote && <p className="mt-1 text-xs text-muted">{staleNote}</p>}
        </aside>
      )
    }

    return (
      <aside
        aria-label="Safety check"
        data-testid="request-safety-clear"
        className="rounded-xl border border-line bg-panel px-3.5 py-2 text-[13px]"
      >
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <ShieldCheck className="size-4 shrink-0 text-ok" aria-hidden />
          <span className="font-medium text-fg">Safety check clear</span>
          <span className="text-xs text-muted">Advisory · no risks flagged</span>
          <span className="ml-auto flex flex-wrap items-center gap-x-1.5 text-xs text-subtle">
            <span>{modelName}</span>
            {safety.at && (
              <>
                <span aria-hidden>·</span>
                <span title={dateTime(safety.at)}>{relativeTime(safety.at)}</span>
              </>
            )}
          </span>
        </div>
        {staleNote && <p className="mt-1 text-xs text-muted">{staleNote}</p>}
      </aside>
    )
  }

  if (safety.verdict === 'pending') {
    return (
      <aside
        aria-label="Safety check"
        data-testid="request-safety-pending"
        className="rounded-xl border border-line bg-sunken/70 px-3.5 py-2 text-xs text-muted"
      >
        <div className="flex items-center gap-2">
          <Shield className="size-3.5 shrink-0 text-subtle" aria-hidden />
          <span>
            Safety check running… Advisory only — you can approve, apply, or run this request now.
          </span>
        </div>
      </aside>
    )
  }

  return (
    <aside
      aria-label="Safety check"
      data-testid="request-safety-error"
      className="rounded-xl border border-line bg-panel px-3.5 py-2 text-[13px]"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-1 items-start gap-2">
          <ShieldAlert className="mt-0.5 size-4 shrink-0 text-muted" aria-hidden />
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
              <span className="font-medium text-fg">Safety check unavailable</span>
              <span className="text-xs text-muted">You can still decide this request.</span>
            </div>
            {safety.error && (
              <p className="mt-0.5 break-words text-xs text-muted">{safety.error}</p>
            )}
          </div>
        </div>
        {open && canDecide && (
          <Button
            size="sm"
            variant="ghost"
            loading={rescreen.isPending}
            icon={<RefreshCw className="size-3.5" />}
            onClick={() => rescreen.mutate(requestRef)}
          >
            Retry
          </Button>
        )}
      </div>
    </aside>
  )
}

/** Compact inline indicator for request list rows; only highlights flagged requests. */
export function RequestSafetyBadge({ safety }: { safety?: RequestSafety }) {
  if (safety?.verdict !== 'flagged') return null
  return (
    <span
      data-testid="request-safety-badge-flagged"
      title={safety.reason || 'Safety notice'}
      className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-md bg-warn/15 px-1.5 py-0.5 text-xs font-medium text-warn"
    >
      <ShieldAlert className="size-3 shrink-0" aria-hidden />
      <span>Safety</span>
    </span>
  )
}
