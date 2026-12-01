import { generateHTML, generateJSON } from '@tiptap/core'
import { hasDefinitions, hasRawHtml, renderMarkdownForEdit } from '@/lib/markdown'
import { fromEditorHtml, toEditorHtml } from '@/lib/editor-html'
import { hasFrontMatter } from '@/lib/richtext'
import { schemaExtensions } from './schema'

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
