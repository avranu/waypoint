import { queryOptions, type QueryClient } from '@tanstack/react-query'
import { api, qs } from './api'
import type { Attachment } from './types'

export const issueTarget = (key: string) => `issue:${key}`
export const pageTarget = (id: number) => `page:${id}`
export const designTarget = (id: number) => `design:${id}`

export const attachmentsQuery = (target: string) =>
  queryOptions({
    queryKey: ['attachments', target],
    queryFn: () => api.get<Attachment[]>(`/attachments${qs({ target })}`),
    staleTime: 30_000,
  })

/** Uploads one file to a target. */
export function uploadAttachment(target: string, file: File, caption?: string) {
  const form = new FormData()
  form.append('file', file, file.name || 'pasted-image.png')
  if (caption) form.append('caption', caption)
  return api.post<Attachment>(`/attachments${qs({ target })}`, form)
}

/** Refetch what shows a target's files (an issue's come with the issue). */
export function refreshAttachments(qc: QueryClient, target: string) {
  qc.invalidateQueries({ queryKey: ['attachments', target] })
  if (target.startsWith('issue:')) {
    const key = target.slice('issue:'.length)
    qc.invalidateQueries({ queryKey: ['issue', key] })
    qc.invalidateQueries({ queryKey: ['comments', key] })
  }
}

export function fileSize(n: number) {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(n < 10 * 1024 ? 1 : 0)} KB`
  return `${(n / 1024 / 1024).toFixed(1)} MB`
}

/** Text previews load at most this much of a file. */
export const PREVIEW_BYTES = 256 * 1024

export const downloadURL = (a: Attachment) => `${a.url}?download=1`

/** A file name as a markdown link label: brackets and backslashes escaped, one line. */
export const markdownLabel = (name: string) => name.replace(/[\\[\]]/g, '\\$&').replace(/\s+/g, ' ')

const uploading = new Set<string>()

/**
 * The text that holds a file's place while it uploads. No two uploads under way
 * share one, so files of one name don't take each other's place; call done once
 * the place has been filled. It is markdown, the name escaped so a ] in it
 * can't end the label; `asText` gives it as the text a formatted editor shows
 * (which escapes it when it writes it out).
 */
export function uploadPlaceholder(name: string, { asText = false } = {}) {
  const shown = asText ? name.replace(/\s+/g, ' ') : markdownLabel(name)
  let text = `[Uploading ${shown}…]()`
  for (let n = 2; uploading.has(text); n++) text = `[Uploading ${shown} (${n})…]()`
  uploading.add(text)
  return { text, done: () => void uploading.delete(text) }
}
