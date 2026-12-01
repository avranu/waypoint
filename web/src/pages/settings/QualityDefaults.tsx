import { useQuery } from '@tanstack/react-query'
import { q, useSaveUserPipelineDefaults } from '@/lib/queries'
import { Switch } from '@/components/ui/input'
import { Badge, LoadError, Skeleton } from '@/components/ui/misc'
import { toast, toastError } from '@/components/ui/toast'

export function QualityDefaultsTab() {
  const defQ = useQuery(q.userPipelineDefaults())
  const save = useSaveUserPipelineDefaults()

  const toggleExpanded = (next: boolean) => {
    if (!defQ.data) return
    save.mutate(
      {
        expected_version: defQ.data.version,
        expanded_checks: next,
      },
      {
        onSuccess: (res) => {
          toast(
            res.expanded_checks
              ? 'Opted in to expanded quality checks across all your repos'
              : 'Opted out of expanded quality checks by default',
          )
        },
        onError: toastError,
      },
    )
  }

  const toggleMultiModel = (next: boolean) => {
    if (!defQ.data) return
    const nextOverrides = structuredClone(defQ.data.overrides ?? {})
    nextOverrides.multi_model = { ...(nextOverrides.multi_model ?? {}), enabled: next }
    save.mutate(
      {
        expected_version: defQ.data.version,
        overrides: nextOverrides,
      },
      {
        onSuccess: (res) => {
          toast(
            res.overrides?.multi_model?.enabled
              ? 'Opted in to multi-model adversarial reviews across all your repos'
              : 'Opted out of multi-model adversarial reviews by default',
          )
        },
        onError: toastError,
      },
    )
  }

  const multiModelOn = !!defQ.data?.overrides?.multi_model?.enabled

  return (
    <div className="space-y-6">
      <section className="overflow-hidden rounded-xl border border-line bg-panel">
        <div className="border-b border-line px-4 py-3">
          <h2 className="text-sm font-semibold text-fg">Quality Pipeline Defaults</h2>
          <p className="mt-0.5 text-xs text-muted">
            Account-wide defaults applied across all of your projects and repositories. Any
            individual project or repository can override or opt out under Project Settings →
            Quality Pipeline.
          </p>
        </div>

        {defQ.isPending && (
          <div className="p-4">
            <Skeleton className="h-14" />
          </div>
        )}
        {defQ.isError && (
          <div className="p-4">
            <LoadError what="quality pipeline defaults" error={defQ.error} />
          </div>
        )}
        {defQ.data && (
          <div className="divide-y divide-line">
            <div className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
              <div className="space-y-1">
                <div className="flex flex-wrap items-center gap-2 text-sm font-medium text-fg">
                  <span>Enable expanded quality checks by default</span>
                  <Badge className="shrink-0 whitespace-nowrap">
                    {defQ.data.expanded_checks ? 'Opted in' : 'Opt-in (Off)'}
                  </Badge>
                </div>
                <p className="text-xs text-muted">
                  Turning this on opts in all of your repositories at once. You can still opt out or
                  customize checks for any single repository without affecting the rest.
                </p>
              </div>
              <Switch
                label="Enable expanded quality checks by default"
                checked={defQ.data.expanded_checks}
                disabled={save.isPending || defQ.isFetching}
                onChange={toggleExpanded}
              />
            </div>

            <div className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
              <div className="space-y-1">
                <div className="flex flex-wrap items-center gap-2 text-sm font-medium text-fg">
                  <span>Enable multi-model adversarial reviews by default</span>
                  <Badge className="shrink-0 whitespace-nowrap">
                    {multiModelOn ? 'Opted in' : 'Opt-in (Off)'}
                  </Badge>
                </div>
                <p className="text-xs text-muted">
                  Runs adversarial reviews from each configured model family (grok, gemini, claude,
                  mistral, deepseek) on high and elevated first review rounds—preferring another
                  model family first without excluding the author&apos;s family—reporting verdicts
                  to OpenLLMs and tracking per-family efficacy.
                </p>
              </div>
              <Switch
                label="Enable multi-model adversarial reviews by default"
                checked={multiModelOn}
                disabled={save.isPending || defQ.isFetching}
                onChange={toggleMultiModel}
              />
            </div>
          </div>
        )}
      </section>
    </div>
  )
}
