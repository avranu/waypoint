import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { AlertTriangle, ExternalLink, MessageSquare, X } from 'lucide-react'
import { q } from '@/lib/queries'
import { IconButton } from '@/components/ui/button'
import { LoadError, PageHeader, Section, Skeleton } from '@/components/ui/misc'

function parseSafeOrigin(raw: string): URL | null {
  try {
    const parsed = new URL(raw)
    if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') return null
    return parsed
  } catch {
    return null
  }
}

export function ChatPage() {
  const chat = useQuery(q.chatConfig())
  const [dismissed, setDismissed] = useState(false)

  if (chat.isPending) {
    return (
      <div className="flex h-full min-h-0 flex-1 flex-col">
        <Skeleton className="m-4 flex-1 sm:m-6" />
      </div>
    )
  }

  if (chat.isError) {
    return (
      <div className="flex h-full min-h-0 flex-1 flex-col">
        <LoadError what="Chat configuration" error={chat.error} />
      </div>
    )
  }

  const parsed = chat.data.enabled && chat.data.url ? parseSafeOrigin(chat.data.url) : null

  if (!parsed) {
    return (
      <div className="flex h-full min-h-0 flex-1 flex-col overflow-y-auto">
        <PageHeader
          title="Chat"
          subtitle="Embed wp-chat directly inside Waypoint"
          icon={<MessageSquare className="size-5 text-muted" />}
        />
        <div className="px-4 pb-8 sm:px-6">
          <Section title="Embedded chat is not configured">
            <div className="space-y-3 p-4 text-[13px] leading-relaxed text-muted">
              <p>
                Set{' '}
                <code className="rounded bg-sunken px-1.5 py-0.5 font-mono text-xs text-fg">
                  WAYPOINT_CHAT_URL
                </code>{' '}
                on the Waypoint server to your self-hosted{' '}
                <code className="rounded bg-sunken px-1.5 py-0.5 font-mono text-xs text-fg">
                  wp-chat
                </code>{' '}
                origin (for example{' '}
                <code className="rounded bg-sunken px-1.5 py-0.5 font-mono text-xs text-fg">
                  https://chat.waypoint.example.com
                </code>{' '}
                or{' '}
                <code className="rounded bg-sunken px-1.5 py-0.5 font-mono text-xs text-fg">
                  http://localhost:3773
                </code>
                ), and restart Waypoint.
              </p>
              <p>
                On{' '}
                <code className="rounded bg-sunken px-1.5 py-0.5 font-mono text-xs text-fg">
                  wp-chat
                </code>
                , allow this Waypoint origin to frame it by setting{' '}
                <code className="rounded bg-sunken px-1.5 py-0.5 font-mono text-xs text-fg">
                  T3CODE_ALLOWED_FRAME_ANCESTORS
                </code>{' '}
                to Waypoint&rsquo;s origin (for example{' '}
                <code className="rounded bg-sunken px-1.5 py-0.5 font-mono text-xs text-fg">
                  https://waypoint.example.com
                </code>
                ).
              </p>
            </div>
          </Section>
        </div>
      </div>
    )
  }

  const url = chat.data.url

  return (
    <div className="flex h-full min-h-0 flex-1 flex-col">
      <div className="flex shrink-0 items-center justify-between gap-2 border-b border-line bg-panel px-3 py-1.5 sm:px-4">
        <div className="flex min-w-0 items-center gap-2">
          <MessageSquare className="size-4 shrink-0 text-muted" />
          <h1 className="text-[13px] font-semibold text-fg">Chat</h1>
          <span className="hidden truncate text-xs text-subtle sm:inline">{parsed.host}</span>
        </div>
        <a
          href={url}
          target="_blank"
          rel="noopener noreferrer"
          className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md border border-line bg-panel px-2.5 text-xs font-medium text-fg shadow-card transition-colors hover:bg-hover"
        >
          <ExternalLink className="size-3.5 text-muted" />
          <span>Open in new tab</span>
        </a>
      </div>

      {!chat.data.same_site && !dismissed && (
        <div
          role="alert"
          className="flex shrink-0 items-start gap-2.5 border-b border-warn/30 bg-warn/10 px-3 py-2 text-xs text-fg sm:px-4"
        >
          <AlertTriangle className="mt-0.5 size-4 shrink-0 text-warn" />
          <p className="min-w-0 flex-1 leading-relaxed">
            Chat is hosted on a different site from Waypoint. Browsers withhold{' '}
            <code className="rounded bg-sunken px-1 py-0.5 font-mono text-[11px]">
              SameSite=Lax
            </code>{' '}
            session cookies in cross-site frames, so pairing may not stay signed in here. Use{' '}
            <a
              href={url}
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium underline decoration-warn/60 underline-offset-2 hover:text-accent"
            >
              Open in new tab
            </a>{' '}
            or host{' '}
            <code className="rounded bg-sunken px-1 py-0.5 font-mono text-[11px]">wp-chat</code> on
            a same-site subdomain (for example{' '}
            <code className="rounded bg-sunken px-1 py-0.5 font-mono text-[11px]">
              chat.waypoint.example.com
            </code>
            ).
          </p>
          <IconButton
            label="Dismiss cross-site warning"
            size="xs"
            onClick={() => setDismissed(true)}
            icon={<X className="size-3.5" />}
            className="shrink-0"
          />
        </div>
      )}

      <iframe
        src={url}
        title="Waypoint Chat"
        allow="clipboard-read; clipboard-write"
        className="min-h-0 w-full flex-1 border-0 bg-bg"
      />
    </div>
  )
}
