import { generateHTML, generateJSON } from '@tiptap/core'
import { hasRawHtml, renderMarkdownForEdit } from '@/lib/markdown'
import { fromEditorHtml, toEditorHtml } from '@/lib/editor-html'
import { hasFrontMatter } from '@/lib/richtext'
import { schemaExtensions } from './schema'

/**
 * A link reference or footnote definition, which renders as nothing and so
 * would be dropped unseen; in a quote too (its > markers are read past).
 */
export function hasDefinitions(md: string): boolean {
  let fence = ''
  for (const raw of md.split(/\r?\n/)) {
    const line = raw.replace(/^(?: {0,3}> ?)+/, '')
    const f = /^ {0,3}(`{3,}|~{3,})(.*)$/.exec(line)
    if (f) {
      if (!fence) {
        if (f[1][0] === '`' && f[2].includes('`')) {
          if (/^ {0,3}\[[^\]]+\]:/.test(line)) return true
          continue
        }
        fence = f[1]
      } else if (f[1][0] === fence[0] && f[1].length >= fence.length && /^[ \t]*$/.test(f[2])) {
        fence = ''
      }
      continue
    }
    if (!fence && /^ {0,3}\[[^\]]+\]:/.test(line)) return true
  }
  return false
}

// Whitespace counts only inside a block of code, where it is the text.
const norm = (html: string) =>
  html.replace(/(<pre[\s>][\s\S]*?<\/pre>)|\s+/g, (_m, pre?: string) => pre ?? ' ').trim()

/**
 * Whether markdown can be opened in the formatted editor without losing
 * anything. Editing re-spells untouched markdown into the editor's canonical
 * form (`__x__` becomes `**x**`, a `+` bullet `-`, and so on), so this checks
 * what the text renders as, not its bytes: it must render the same after a
 * round trip through the editor's schema. Raw HTML (comments included) fails
 * outright, since the sanitiser would drop it from both sides of that
 * comparison and the first edit would delete it; whatever else the schema
 * can't hold (footnotes, definition lists, an image that isn't on the web or
 * this site) fails by the comparison.
 */
export function survivesRichEdit(md: string, { blob = false } = {}): boolean {
  if (hasRawHtml(md) || hasFrontMatter(md) || hasDefinitions(md)) return false
  const extensions = schemaExtensions({ blob })
  const kept = generateHTML(generateJSON(toEditorHtml(md, { blob }), extensions), extensions)
  return (
    norm(renderMarkdownForEdit(fromEditorHtml(kept), { blob })) ===
    norm(renderMarkdownForEdit(md, { blob }))
  )
}
