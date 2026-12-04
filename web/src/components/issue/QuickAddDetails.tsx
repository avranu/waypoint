import { Maximize2 } from 'lucide-react'
import { IconButton } from '@/components/ui/button'
import { openCreateIssue } from '@/components/CreateIssue'
import type { IssueInput } from '@/lib/queries'

/** Opens the new-issue dialog from a quick-add box with what's typed (WP-125). */
export const DETAILS_HINT = '⌘↵'

/** True for the key that opens details from a quick-add box: Ctrl or ⌘ with Enter. */
export const isDetailsKey = (e: React.KeyboardEvent) =>
  e.key === 'Enter' && (e.metaKey || e.ctrlKey)

export function openDetails(
  add: {
    text?: string
    latestText?: () => string
    details: (x?: Partial<IssueInput>) => Partial<IssueInput>
    restore?: (t: string) => boolean
  },
  extra?: Partial<IssueInput>,
  after?: () => void,
) {
  const raw = add.latestText ? add.latestText() : (add.text ?? '')
  const defaults = add.details(extra)
  const initTitle = defaults.title ?? ''
  const initDescription = defaults.description ?? ''
  openCreateIssue(defaults, {
    onAbandon: add.restore
      ? ({ title, description }) => {
          const t = title.trim()
          const d = description.trim()
          if (!t && !d) return false
          const restored =
            title === initTitle && description === initDescription && raw.trim()
              ? raw
              : !d
                ? t
                : !t
                  ? d
                  : d.startsWith(t)
                    ? d
                    : `${t} — ${d}`
          return add.restore!(restored)
        }
      : undefined,
  })
  after?.()
}

export function QuickAddDetailsButton({ onOpen }: { onOpen: () => void }) {
  return (
    <IconButton
      type="button"
      size="xs"
      label={`Add details (${DETAILS_HINT})`}
      icon={<Maximize2 className="size-3.5" />}
      onMouseDown={(e) => e.preventDefault()}
      onClick={onOpen}
    />
  )
}
