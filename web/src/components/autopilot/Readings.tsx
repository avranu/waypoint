import type { ReactNode } from 'react'
import clsx from 'clsx'
import { ChevronDown, Clock, Gauge, Layers, Plane, Wallet } from 'lucide-react'
import { useSetAutopilot } from '@/lib/queries'
import type { AutopilotLimits, AutopilotMeter, AutopilotQuotaPool } from '@/lib/autopilot'
import { relativeTime } from '@/lib/format'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/misc'
import { MenuList, Popover, usePopover, type MenuItem } from '@/components/ui/popover'
import { toastError } from '@/components/ui/toast'

const usd = (n: number) => `$${n >= 100 ? n.toFixed(0) : n.toFixed(2)}`
const pct = (n: number) => `${Math.round(n)}%`
const clamp01 = (n: number) => Math.min(1, Math.max(0, n))

interface BarMark {
  /** 0..1 along the bar */
  at: number
  tip: string
  tone: 'pace' | 'limit'
}

/**
 * A bar from 0 to its maximum. `max` is written at the right end (a tooltip
 * says what it is); marks sit on the bar with a tooltip each.
 */
function MeterBar({
  fraction,
  color,
  marks = [],
  maxLabel,
  maxTip,
  label,
}: {
  fraction: number
  color: string
  marks?: BarMark[]
  maxLabel?: string
  maxTip?: string
  label: string
}) {
  return (
    <div className="mt-2 flex items-center gap-2">
      <div className="relative min-w-0 flex-1 py-1">
        <div
          role="progressbar"
          aria-label={label}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={Math.round(clamp01(fraction) * 100)}
          className="h-2 overflow-hidden rounded-full bg-sunken"
        >
          <div
            className="h-full rounded-full transition-[width]"
            style={{ width: `${clamp01(fraction) * 100}%`, background: color }}
          />
        </div>
        {marks.map((m) => (
          <span
            key={m.tone + m.at}
            title={m.tip}
            aria-label={m.tip}
            className={clsx(
              'absolute top-0 h-4 w-2 -translate-x-1/2 cursor-help',
              'after:absolute after:left-1/2 after:top-0 after:h-4 after:-translate-x-1/2 after:rounded-full',
              m.tone === 'pace' ? 'after:w-0.5 after:bg-fg/70' : 'after:w-[3px] after:bg-warn',
            )}
            style={{ left: `${clamp01(m.at) * 100}%` }}
          />
        ))}
      </div>
      {maxLabel && (
        <span
          title={maxTip}
          className="shrink-0 cursor-help text-xs font-medium tabular-nums text-muted"
        >
          {maxLabel}
        </span>
      )}
    </div>
  )
}

function Card({
  icon,
  title,
  tip,
  aside,
  highlight,
  testId,
  children,
}: {
  icon: ReactNode
  title: string
  tip: string
  aside?: ReactNode
  highlight?: boolean
  testId?: string
  children: ReactNode
}) {
  return (
    <div
      data-testid={testId}
      className={clsx(
        'rounded-xl border bg-panel px-3.5 py-3',
        highlight ? 'border-accent/45' : 'border-line',
      )}
    >
      <div className="flex items-center justify-between gap-2">
        <div
          title={tip}
          className="flex min-w-0 cursor-help items-center gap-1.5 text-xs text-muted [&_svg]:size-3.5"
        >
          {icon}
          <span className="truncate font-medium text-fg/85">{title}</span>
        </div>
        {aside}
      </div>
      {children}
    </div>
  )
}

const Value = ({ children }: { children: ReactNode }) => (
  <span className="text-xl font-semibold tabular-nums">{children}</span>
)

const warn = 'var(--wp-warn)'

function poolSourceHint(pool: string): string {
  if (pool.startsWith('antigravity:'))
    return 'Synced periodically by your runner and Antigravity hooks via agy usage'
  return 'Reported by Claude Code’s status line while a session runs'
}

/** Synthesize a single pool when an older server returns no `pools` array. */
function resolvePools(meter: AutopilotMeter): AutopilotQuotaPool[] {
  if (meter.pools && meter.pools.length > 0) return meter.pools
  return [
    {
      pool: meter.active_pool || 'claude',
      label: 'Claude Code',
      active: true,
      week_percent: meter.week_percent,
      week_even: meter.week_even,
      week_resets_at: meter.week_resets_at,
      week_cap: meter.week_cap,
      five_cap: meter.five_cap,
      five_hour_percent: meter.five_hour_percent,
      five_hour_resets_at: meter.five_hour_resets_at,
      quota_sampled_at: meter.quota_sampled_at,
      quota_unknown: meter.quota_unknown,
      paused_because: meter.paused_because,
      quota_held: meter.quota_held,
    },
  ]
}

function PoolCard({
  pool,
  limits,
  quotaOff,
}: {
  pool: AutopilotQuotaPool
  limits: AutopilotLimits
  quotaOff: boolean
}) {
  // Pacing enforces only the active model's pool, so an inactive pool shows no pause threshold.
  const enforced = !quotaOff && !!pool.active
  const weekCap = enforced ? (pool.week_cap ?? limits.week_max ?? 0) : 0
  const fiveCap = enforced ? (pool.five_cap ?? limits.five_hour_max ?? 0) : 0
  const weekPct = pool.week_percent
  const even = pool.week_even
  const aheadLimit = enforced ? (limits.week_ahead ?? 0) : 0
  const ahead = weekPct !== undefined && even !== undefined ? weekPct - even : undefined
  const paceLine = even !== undefined && aheadLimit > 0 ? even + aheadLimit : 0
  const bites = [paceLine, weekCap].filter((n) => n > 0 && n < 100)
  const pauseAt = bites.length ? Math.min(...bites) : 0
  const weekOver =
    weekPct !== undefined &&
    ((weekCap > 0 && weekPct >= weekCap) || (paceLine > 0 && weekPct > paceLine))
  const weekPause = [
    paceLine > 0 &&
      paceLine < 100 &&
      `${aheadLimit} points ahead of an even pace (${pct(paceLine)} now)`,
    weekCap > 0 && `${pct(weekCap)} outright`,
  ].filter(Boolean)

  const weekMarks: BarMark[] = []
  if (even !== undefined)
    weekMarks.push({
      at: even / 100,
      tone: 'pace',
      tip: `Even pace ${pct(even)}${ahead === undefined ? '' : `: ${Math.abs(Math.round(ahead)) < 1 ? 'right on it' : `${Math.abs(Math.round(ahead))} points ${ahead > 0 ? 'ahead' : 'behind'}`}`}`,
    })
  if (pauseAt > 0 && pauseAt < 100)
    weekMarks.push({
      at: pauseAt / 100,
      tone: 'limit',
      tip: `Pauses at ${pct(pauseAt)}: ${weekPause.join(', or ')}, whichever comes first`,
    })

  const fiveShown = pool.five_hour_percent !== undefined
  const fiveOver = fiveShown && fiveCap > 0 && pool.five_hour_percent! >= fiveCap

  return (
    <Card
      icon={<Gauge />}
      title={pool.label}
      tip={`${pool.label} subscription quota. ${poolSourceHint(pool.pool)}.`}
      highlight={pool.active}
      testId={`quota-pool-${pool.pool}`}
      aside={
        <span className="flex shrink-0 items-center gap-1.5">
          {pool.active && (
            <Badge
              color="var(--wp-accent)"
              title="Autopilot’s selected model uses this quota pool and pauses on its limits"
            >
              active
            </Badge>
          )}
          {quotaOff && (
            <Badge title="You turned the quota limits off for a while">limits off</Badge>
          )}
        </span>
      }
    >
      <div className="mt-2 grid gap-3 sm:grid-cols-2">
        <div className="min-w-0">
          <div className="flex items-center justify-between gap-2 text-xs text-subtle">
            <span>Week’s quota</span>
            {pool.week_resets_at && (
              <span title={`Resets ${relativeTime(pool.week_resets_at)}`}>
                ↻ {relativeTime(pool.week_resets_at)}
              </span>
            )}
          </div>
          {weekPct !== undefined ? (
            <>
              <div className="mt-0.5 flex flex-wrap items-baseline gap-1.5">
                <Value>{pct(weekPct)}</Value>
                {ahead !== undefined && Math.abs(ahead) >= 0.5 && (
                  <Badge
                    color={weekOver ? warn : ahead > 0 ? undefined : 'var(--wp-ok)'}
                    title={`${Math.abs(Math.round(ahead))} points ${ahead > 0 ? 'ahead of' : 'behind'} an even pace (${pct(even ?? 0)})`}
                  >
                    {Math.abs(Math.round(ahead))} pts {ahead > 0 ? 'over' : 'under'}
                  </Badge>
                )}
              </div>
              <MeterBar
                label={`${pool.label} week’s quota used`}
                fraction={weekPct / 100}
                color={weekOver ? warn : 'var(--wp-accent)'}
                marks={weekMarks}
                maxLabel="100%"
                maxTip="The week’s whole quota"
              />
              {pauseAt > 0 && (
                <div
                  title={`Autopilot pauses when use passes ${weekPause.join(', or ')}: whichever comes first`}
                  className="mt-0.5 flex cursor-help items-center gap-1 text-xs text-muted"
                >
                  <Plane className="size-3 text-warn" />
                  Pauses at {pct(pauseAt)}
                </div>
              )}
              {pool.week_reset_at && (
                <div
                  title={`Allowance reset early from ${pool.week_reset_was !== undefined ? pct(pool.week_reset_was) : 'a higher level'} at ${new Date(pool.week_reset_at).toLocaleString()}; even pace measures from then`}
                  className="mt-0.5 cursor-help text-xs text-subtle"
                >
                  Reset early
                  {pool.week_reset_was !== undefined
                    ? ` from ${pct(pool.week_reset_was)}`
                    : ''}{' '}
                  {relativeTime(pool.week_reset_at)}
                </div>
              )}
            </>
          ) : (
            <div title={poolSourceHint(pool.pool)} className="mt-1 cursor-help">
              <span className="text-sm text-muted">No reading yet</span>
            </div>
          )}
        </div>

        <div className="min-w-0">
          <div className="flex items-center justify-between gap-2 text-xs text-subtle">
            <span className="inline-flex items-center gap-1">
              <Clock className="size-3" />
              Five hours
            </span>
            {fiveShown && pool.five_hour_resets_at && (
              <span title={`The window resets ${relativeTime(pool.five_hour_resets_at)}`}>
                ↻ {relativeTime(pool.five_hour_resets_at)}
              </span>
            )}
          </div>
          {fiveShown ? (
            <>
              <div className="mt-0.5 flex items-baseline gap-2">
                <Value>{pct(pool.five_hour_percent!)}</Value>
              </div>
              <MeterBar
                label={`${pool.label} five-hour window used`}
                fraction={pool.five_hour_percent! / 100}
                color={fiveOver ? warn : 'var(--wp-accent)'}
                marks={
                  fiveCap > 0 && fiveCap < 100
                    ? [
                        {
                          at: fiveCap / 100,
                          tone: 'limit',
                          tip: `Pauses at ${pct(fiveCap)} until the window resets`,
                        },
                      ]
                    : []
                }
                maxLabel="100%"
                maxTip="The window’s whole quota"
              />
            </>
          ) : (
            <div title={poolSourceHint(pool.pool)} className="mt-1 cursor-help">
              <span className="text-sm text-muted">No reading yet</span>
            </div>
          )}
        </div>
      </div>
    </Card>
  )
}

export function Readings({
  meter,
  limits,
  anyEnabled = true,
}: {
  meter: AutopilotMeter
  limits: AutopilotLimits
  anyEnabled?: boolean
}) {
  const hourly = limits.max_hourly_usd ?? 0
  const quotaOff = !!meter.quota_off_until
  const spendOver = hourly > 0 && meter.hourly_usd >= hourly
  const pools = resolvePools(meter)

  const combinedPct = meter.combined_week_percent
  const combinedEven = meter.combined_week_even
  const combinedCount = meter.combined_pool_count ?? 0
  const combinedAhead =
    combinedPct !== undefined && combinedEven !== undefined ? combinedPct - combinedEven : undefined
  const combinedAheadLimit = quotaOff ? 0 : (limits.week_ahead ?? 0)
  const combinedOver =
    combinedAhead !== undefined && combinedAheadLimit > 0 && combinedAhead > combinedAheadLimit
  const combinedMarks: BarMark[] = []
  if (combinedEven !== undefined)
    combinedMarks.push({
      at: combinedEven / 100,
      tone: 'pace',
      tip: `Combined even pace ${pct(combinedEven)}${combinedAhead === undefined ? '' : `: ${Math.abs(Math.round(combinedAhead)) < 1 ? 'right on it' : `${Math.abs(Math.round(combinedAhead))} points ${combinedAhead > 0 ? 'ahead' : 'behind'}`}`}`,
    })
  const readingPools = pools.filter((p) => p.week_percent !== undefined)

  return (
    <section aria-label="Readings" className="space-y-2">
      <PauseBanner meter={meter} anyEnabled={anyEnabled} />
      <div className="grid gap-2 sm:grid-cols-2">
        <Card
          icon={<Wallet />}
          title="Last hour"
          tip="Claude Code spend at list price over the last 60 minutes (excludes flat-rate Antigravity, OpenCode, Codex, and Cursor sessions, which are governed by their own quota pools)"
        >
          <div className="mt-0.5 flex items-baseline gap-2">
            <Value>{usd(meter.hourly_usd)}</Value>
            {hourly <= 0 && <Badge title="No hourly limit set">no limit</Badge>}
          </div>
          {hourly > 0 && (
            <MeterBar
              label="Spend in the last hour"
              fraction={meter.hourly_usd / hourly}
              color={spendOver ? warn : 'var(--wp-accent)'}
              maxLabel={usd(hourly)}
              maxTip={`Hourly spend limit: autopilot pauses when the last hour reaches ${usd(hourly)}`}
            />
          )}
        </Card>

        <Card
          icon={<Layers />}
          title={
            combinedCount >= 2 ? `Combined weekly pace (${combinedCount} pools)` : 'Weekly pace'
          }
          tip="Combined weekly quota utilization and even pace across every subscription pool with a fresh reading (Claude Code and Antigravity/Gemini)"
          testId="combined-quota-card"
          aside={
            readingPools.length > 0 && (
              <span className="truncate text-xs text-subtle">
                {readingPools
                  .map(
                    (p) =>
                      `${p.pool === 'claude' ? 'Claude' : p.pool === 'antigravity:gemini' ? 'Gemini' : p.label} ${pct(p.week_percent!)}`,
                  )
                  .join(' · ')}
              </span>
            )
          }
        >
          {combinedPct !== undefined ? (
            <>
              <div className="mt-0.5 flex flex-wrap items-baseline gap-2">
                <Value>{pct(combinedPct)}</Value>
                {combinedAhead !== undefined && Math.abs(combinedAhead) >= 0.5 && (
                  <Badge
                    color={combinedOver ? warn : combinedAhead > 0 ? undefined : 'var(--wp-ok)'}
                    title={`${Math.abs(Math.round(combinedAhead))} points ${combinedAhead > 0 ? 'ahead of' : 'behind'} combined even pace (${pct(combinedEven ?? 0)})`}
                  >
                    {Math.abs(Math.round(combinedAhead))} pts {combinedAhead > 0 ? 'over' : 'under'}{' '}
                    pace
                  </Badge>
                )}
              </div>
              <MeterBar
                label="Combined weekly quota used"
                fraction={combinedPct / 100}
                color={combinedOver ? warn : 'var(--wp-accent)'}
                marks={combinedMarks}
                maxLabel="100%"
                maxTip="Combined capacity across active quota pools"
              />
            </>
          ) : (
            <div
              title="No recent quota reading: waiting for one from Claude Code’s status line or agy usage"
              className="mt-0.5 cursor-help"
            >
              <Value>–</Value>
            </div>
          )}
        </Card>
      </div>

      <div className={clsx('grid gap-2', pools.length > 1 && 'lg:grid-cols-2')}>
        {pools.map((pool) => (
          <PoolCard key={pool.pool} pool={pool} limits={limits} quotaOff={quotaOff} />
        ))}
      </div>
    </section>
  )
}

const HOUR = 3_600_000

/** The hourly limit guards against a runaway; only the quota ones can be turned off for a while. */
const quotaPause = (why: string) => !why.startsWith('the last hour')

/**
 * Why autopilot is paused, with a way to turn the quota limits off for a
 * while; or, while they are off, until when, and a way to turn them back on.
 */
function PauseBanner({
  meter,
  anyEnabled = true,
}: {
  meter: AutopilotMeter
  anyEnabled?: boolean
}) {
  const set = useSetAutopilot()
  const pop = usePopover()
  const setOff = (until: Date) =>
    set.mutate(
      { limits: {}, merge: true, quota_off_until: until.toISOString() },
      { onError: (e) => toastError(e) },
    )
  const off = meter.quota_off_until
  if (!meter.paused_because && !off) return null
  const now = new Date(meter.measured_at).getTime()
  const reset = meter.week_resets_at ? new Date(meter.week_resets_at).getTime() : 0
  const choices: MenuItem[] = [
    { label: 'For an hour', onSelect: () => setOff(new Date(now + HOUR)) },
    { label: 'For five hours', onSelect: () => setOff(new Date(now + 5 * HOUR)) },
    ...(reset > now && reset - now <= 7 * 24 * HOUR
      ? [
          {
            label: 'Until the week resets',
            hint: relativeTime(meter.week_resets_at!),
            onSelect: () => setOff(new Date(reset)),
          },
        ]
      : []),
  ]
  return (
    <div
      role="status"
      className="flex flex-wrap items-center gap-x-2 gap-y-1.5 rounded-lg border border-warn/40 bg-warn/10 px-3 py-2 text-[13px]"
    >
      <Plane className="size-4 shrink-0 text-warn" />
      <span
        className="min-w-0 flex-1 basis-60"
        title={
          meter.paused_because
            ? anyEnabled
              ? 'It resumes by itself when the reading drops back.'
              : 'Autopilot is off in every project; your default limits would pause it if turned on (projects with custom limits may differ).'
            : 'Autopilot goes on whatever the quota reads; the hourly limit still holds.'
        }
      >
        {meter.paused_because ? (
          <>
            <b className="font-medium">
              {anyEnabled ? 'Autopilot is paused:' : 'Would pause by your defaults if on:'}
            </b>{' '}
            {meter.paused_because}
          </>
        ) : (
          <>
            <b className="font-medium">Quota limits are off</b> until{' '}
            <time dateTime={off} title={new Date(off!).toLocaleString()}>
              {new Date(off!).toLocaleString(undefined, {
                weekday: 'short',
                hour: 'numeric',
                minute: '2-digit',
              })}
            </time>
            , so autopilot keeps starting tasks
            {meter.quota_held ? `. It would pause otherwise: ${meter.quota_held}.` : '.'}
          </>
        )}
      </span>
      {off ? (
        <Button
          size="xs"
          loading={set.isPending}
          onClick={() => setOff(new Date(0))}
          className="ml-auto"
        >
          Turn back on
        </Button>
      ) : (
        meter.paused_because &&
        quotaPause(meter.paused_because) && (
          <>
            <Button
              ref={pop.anchor}
              size="xs"
              loading={set.isPending}
              onClick={pop.toggle}
              aria-expanded={pop.open}
              className="ml-auto"
            >
              Turn quota limits off
              <ChevronDown className="size-3" />
            </Button>
            <Popover open={pop.open} onClose={pop.close} anchor={pop.anchor} align="end">
              <MenuList items={choices} onClose={pop.close} />
            </Popover>
          </>
        )
      )}
    </div>
  )
}
