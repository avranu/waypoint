import { useEffect, useMemo, useRef, useState } from 'react'
import { useNavigate } from '@tanstack/react-router'
import clsx from 'clsx'
import { Button } from '@/components/ui/button'
import { useQuery } from '@tanstack/react-query'
import { renderMarkdown, toggleTask } from '@/lib/markdown'
import { refsQuery } from '@/lib/knowledge'
import type { TextRef } from '@/lib/types'
import { MarkdownInput } from './MarkdownInput'
import { DESCRIPTION_BOX } from '@/components/editor/styles'
import { readMode, writeMode } from '@/components/editor/mode'
import {
  EDITOR_NOT_LOADED,
  loadedEditor,
  preloadEditor,
  tryLoadEditor,
} from '@/components/editor/lazy'
import { clearDraft, readDraft, tracked, useUnsaved, writeDraft } from '@/lib/drafts'
import { hasPendingUploads, issueTarget, waitForUploads } from '@/lib/attachments'

// How long typing pauses before an autosave goes out.
const AUTOSAVE_MS = 1800
const CANT_KEEP = "Opened as markdown: this text has formatting the editor can't keep."

type SaveState = 'idle' | 'saving' | 'saved' | 'error'

/** Markdown text that becomes an editor on click; task checkboxes toggle in place. */
export function MarkdownEditor({
  value,
  onSave,
  placeholder = 'Add a description…',
  editable = true,
  minRows = 4,
  autoEdit = false,
  onCancel,
  issueKey,
  attachTo,
  project,
  draftKey,
  autosave = false,
  batchedRefs,
  rich = true,
  ariaLabel,
}: {
  value: string
  onSave: (v: string) => Promise<unknown> | void
  placeholder?: string
  editable?: boolean
  minRows?: number
  autoEdit?: boolean
  onCancel?: () => void
  /** Lets files pasted or dropped while editing upload to this issue. */
  issueKey?: string
  /** Same for a page or design note: page:12, design:3. */
  attachTo?: string
  /**
   * Edits with formatting shown in place (WP-628); false opens the markdown.
   * The value is still markdown, so everything that reads it is unchanged.
   */
  rich?: boolean
  /** Names the editor for assistive tech, e.g. "Description". */
  ariaLabel?: string
  /** The project [[wikilinks]] are looked up in. */
  project?: string
  /** Keeps an open edit in this browser until it's saved (WP-68). */
  draftKey?: string
  /**
   * Saves after a pause in typing and when focus leaves, instead of on a Save
   * button; the draft stays until the server has it (WP-81). For in-place
   * edits of something that already exists: editing it again is cheap.
   */
  autosave?: boolean
  /**
   * The parent resolves the codes of many editors in one call (WP-184); pass
   * its answer (undefined while loading) instead of asking per editor.
   */
  batchedRefs?: { refs: TextRef[] | undefined }
}) {
  const navigate = useNavigate()
  const [stored] = useState(() => (draftKey ? readDraft<string>(draftKey) : null))
  const [restored, setRestored] = useState(stored !== null && stored !== value)
  const [editing, setEditing] = useState(autoEdit || restored)
  const [clicked, setClicked] = useState<{ x: number; y: number } | undefined>()
  useEffect(() => {
    if (!editing) setClicked(undefined)
  }, [editing])
  const [shown, setShown] = useState(value)
  useEffect(() => setShown(value), [value])
  const [draft, setDraftState] = useState(restored ? stored! : value)
  const [kept, setKept] = useState(true)
  useEffect(() => {
    if (!editing) setDraftState(shown)
  }, [shown, editing])
  const setDraft = (v: string) => {
    if (autosave && !latest.current.editing) {
      latest.current.draft = v
      setDraftState(v)
      void flush()
      return
    }
    // settle reads it before the next render can.
    latest.current.draft = v
    setDraftState(v)
    if (draftKey) setKept(writeDraft(draftKey, v !== shown ? v : null))
  }
  const forget = () => {
    if (draftKey) clearDraft(draftKey)
    setKept(true)
    setRestored(false)
  }
  useUnsaved(editing && draft !== shown && !kept)
  const own = useQuery({
    ...refsQuery(shown, project),
    placeholderData: (p) => p,
    enabled: !batchedRefs,
  }).data
  const refs = batchedRefs ? batchedRefs.refs : own
  const html = useMemo(() => renderMarkdown(shown, { project, refs }), [shown, project, refs])

  const target = attachTo ?? (issueKey ? issueTarget(issueKey) : undefined)
  const [saving, setSaving] = useState(false)
  const savingRef = useRef(false)
  const save = async () => {
    if (savingRef.current) return
    if (hasPendingUploads(target)) {
      savingRef.current = true
      setSaving(true)
      await waitForUploads(target)
      savingRef.current = false
      setSaving(false)
      if (!latest.current.editing) return
    }
    const text = latest.current.draft
    setEditing(false)
    if (text === shown) return (forget(), onCancel?.())
    setShown(text)
    try {
      await onSave(text)
      forget()
    } catch {
      setShown(value)
      setDraft(text)
      setEditing(true)
    }
  }

  const cancel = () => {
    forget()
    setDraftState(shown)
    setEditing(false)
    onCancel?.()
  }

  const [state, setState] = useState<SaveState>('idle')
  const latest = useRef({ draft, onSave, draftKey, editing })
  latest.current = { draft, onSave, draftKey, editing }
  const base = useRef(value)
  const sent = useRef(new Set<string>())
  const failedSave = useRef<string | null>(null)
  const queue = useRef<Promise<unknown>>(Promise.resolve())
  const wasEditing = useRef(editing)
  if (editing && !wasEditing.current)
    ((base.current = value), sent.current.clear(), (failedSave.current = null))
  wasEditing.current = editing
  const conflict =
    autosave && editing && value !== base.current && !sent.current.has(value) && value !== draft

  const flush = (): Promise<boolean> => {
    const run = async () => {
      const text = latest.current.draft
      if (text === base.current) return true
      setState('saving')
      sent.current.add(text)
      setShown(text)
      try {
        await tracked(Promise.resolve(latest.current.onSave(text)))
        base.current = text
        if (failedSave.current === text) failedSave.current = null
        if (latest.current.draft === text) {
          const key = latest.current.draftKey
          if (key && readDraft<string>(key) === text) clearDraft(key)
          setKept(true)
          setRestored(false)
        }
        setState('saved')
        return true
      } catch {
        failedSave.current = text
        setShown(base.current)
        setState('error')
        return false
      }
    }
    const p = queue.current.then(run)
    queue.current = p
    return p
  }
  // Closing waits for the text as it is when the save lands: an upload that
  // finishes while the save is in flight changes the draft, and closing on the
  // first save would drop that change. Each pass saves what came in during
  // the one before, so this ends once the text stops changing, and closes
  // only on a save of the text as it is (a failed one stays open).
  const settle = async () => {
    let ok = await flush()
    while (ok && latest.current.draft !== base.current) ok = await flush()
    if (ok) (setEditing(false), onCancel?.())
  }
  const dirty = autosave && editing && draft !== base.current
  useEffect(() => {
    if (!dirty || conflict) return
    const t = setTimeout(() => void flush(), AUTOSAVE_MS)
    return () => clearTimeout(t)
    // eslint-disable-next-line react-hooks/exhaustive-deps -- flush reads refs
  }, [draft, dirty, conflict])
  useEffect(
    () => () => {
      const { draft: d, onSave: f, draftKey: key, editing: on } = latest.current
      if (
        autosave &&
        on &&
        d !== base.current &&
        (!sent.current.has(d) || failedSave.current === d)
      ) {
        sent.current.add(d)
        failedSave.current = null
        void tracked(Promise.resolve(f(d)))
          .then(() => {
            if (key && readDraft<string>(key) === d) clearDraft(key)
          })
          .catch(() => {})
      }
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps -- only on unmount
    [],
  )

  // The formatted editor is a chunk of its own: the app fetches it when an
  // editable description mounts (idle), and opening an edit waits for it only
  // if it hasn't arrived, the rendered text staying on screen meanwhile.
  const [mod, setMod] = useState(loadedEditor)
  const [failed, setFailed] = useState(false)
  useEffect(() => {
    if (rich && editable) preloadEditor()
  }, [rich, editable])
  useEffect(() => {
    if (rich && editing && !mod && !failed) {
      void tryLoadEditor().then((m) => (m ? setMod(m) : setFailed(true)))
    }
  }, [rich, editing, mod, failed])
  const opening = useMemo(
    () => {
      if (!rich || !editing) return null
      if (readMode() === 'md') return { mode: 'md' as const, note: null }
      if (!mod) return failed ? { mode: 'md' as const, note: null } : null
      return mod.survivesRichEdit(draft)
        ? { mode: 'rich' as const, note: null }
        : { mode: 'md' as const, note: CANT_KEEP }
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps -- decided once per edit
    [rich, editing, mod, failed],
  )
  const [picked, setPicked] = useState<{ mode: 'rich' | 'md'; note: string | null } | null>(null)
  useEffect(() => {
    if (!editing) (setPicked(null), setFailed(false))
  }, [editing])
  const editor = picked ?? opening
  // The click that opened the editor placed its caret once; a later switch of
  // mode must not reuse the point, the layout under it having changed.
  const toRich = async () => {
    setClicked(undefined)
    const m = mod ?? (await tryLoadEditor())
    // The click is answered beside the button, whether or not a toast said
    // so a moment ago (tryLoadEditor shows one per few seconds).
    if (!m) return setPicked({ mode: 'md', note: EDITOR_NOT_LOADED })
    setMod(m)
    if (m.survivesRichEdit(latest.current.draft)) {
      writeMode('rich')
      setPicked({ mode: 'rich', note: null })
    } else setPicked({ mode: 'md', note: CANT_KEEP })
  }
  const toMarkdown = () => {
    setClicked(undefined)
    writeMode('md')
    setPicked({ mode: 'md', note: null })
  }

  const editorKeyDown = (e: React.KeyboardEvent) => {
    // Enter or Escape in an IME composition confirms or clears a candidate, in
    // either editor: it neither saves nor closes. Safari reports it as 229.
    if (e.nativeEvent.isComposing || e.keyCode === 229) return
    if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
      e.preventDefault()
      if (autosave) void settle()
      else save()
    } else if (e.key === 'Escape') {
      e.preventDefault()
      e.stopPropagation()
      if (autosave && !conflict) void settle()
      else cancel()
    }
  }

  const uploads = !!(issueKey || attachTo)
  // The save state shows in the rich editor's toolbar, so nothing opens under
  // the text; a conflict is a question and still gets its own row below.
  const inToolbar = autosave && !conflict && rich && editor?.mode === 'rich'
  const saveState = (
    <>
      <button
        type="button"
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => void settle()}
        className="rounded-md px-1.5 py-0.5 text-xs text-subtle hover:bg-hover hover:text-fg"
      >
        Done
      </button>
      {restored && state === 'idle' && (
        <span className="whitespace-nowrap text-xs text-muted">Unsaved edit restored</span>
      )}
      {state === 'error' && (
        <button
          type="button"
          onClick={() => void flush()}
          className="whitespace-nowrap text-xs text-danger underline"
        >
          Not saved: retry
        </button>
      )}
    </>
  )
  if (editing && rich && !editor) {
    return <div className={DESCRIPTION_BOX} dangerouslySetInnerHTML={{ __html: html }} />
  }
  if (editing) {
    return (
      <div className="space-y-2" onBlur={autosave && !conflict ? () => void flush() : undefined}>
        {rich && editor?.mode === 'rich' && mod ? (
          <mod.RichTextInput
            autoFocus
            value={draft}
            onValueChange={setDraft}
            issueKey={issueKey}
            attachTo={attachTo}
            onKeyDown={editorKeyDown}
            ariaLabel={ariaLabel}
            getValue={() => latest.current.draft}
            placeholder={`Write here. Type @ to mention someone${uploads ? '; paste or drop files to attach them.' : '.'}`}
            onSource={toMarkdown}
            caretAt={clicked}
            trailing={inToolbar ? saveState : undefined}
          />
        ) : (
          <MarkdownInput
            autoFocus
            autoGrow
            rows={minRows}
            value={draft}
            onValueChange={setDraft}
            issueKey={issueKey}
            attachTo={attachTo}
            onKeyDown={editorKeyDown}
            getValue={() => latest.current.draft}
            aria-label={ariaLabel}
            placeholder={`Markdown supported: **bold**, - [ ] tasks, \`code\`, links, WAY-12 references, [[wikilinks]], @mentions${uploads ? '; paste or drop files' : ''}`}
            className="font-[450]"
          />
        )}
        {rich && editor?.mode === 'md' && (
          <div className="flex flex-wrap items-center gap-2 text-xs">
            {editor.note && (
              <span role="status" className="text-subtle">
                {editor.note}
              </span>
            )}
            <button
              type="button"
              onClick={() => void toRich()}
              className="ml-auto rounded-md px-1.5 py-0.5 text-subtle hover:bg-hover hover:text-fg"
            >
              Edit formatted
            </button>
          </div>
        )}
        {inToolbar ? null : autosave ? (
          <div className="flex items-center gap-2">
            {conflict ? (
              <>
                <span className="text-xs text-warn">Changed elsewhere since you started</span>
                <Button
                  size="sm"
                  variant="primary"
                  onClick={() => {
                    base.current = value
                    void flush()
                  }}
                >
                  Overwrite
                </Button>
                <Button size="sm" variant="ghost" onClick={cancel}>
                  Discard mine
                </Button>
              </>
            ) : (
              saveState
            )}
          </div>
        ) : (
          <div className="flex items-center gap-2">
            <Button size="sm" variant="primary" loading={saving} onClick={() => void save()}>
              Save
            </Button>
            <Button size="sm" variant="ghost" onClick={cancel}>
              Cancel
            </Button>
            {restored && <span className="text-xs text-muted">Unsaved edit restored</span>}
            {draft !== shown && (
              <span className="text-xs text-subtle">
                {kept && draftKey ? 'Not saved yet · draft kept here' : 'Not saved yet'}
              </span>
            )}
          </div>
        )}
      </div>
    )
  }

  const onClick = (e: React.MouseEvent) => {
    const t = e.target as HTMLElement
    const a = t.closest('a')
    if (a) {
      const href = a.getAttribute('href') ?? ''
      if (/^\/(?![/\\])/.test(href) && !e.metaKey && !e.ctrlKey) {
        e.preventDefault()
        navigate({ to: href })
      }
      return
    }
    if (t instanceof HTMLInputElement && t.type === 'checkbox') {
      e.preventDefault()
      if (!editable) return
      const boxes = Array.from((e.currentTarget as HTMLElement).querySelectorAll('input.task'))
      const next = toggleTask(shown, boxes.indexOf(t), boxes.length)
      if (next === null) {
        setEditing(true)
        return
      }
      setShown(next)
      Promise.resolve(onSave(next)).catch(() => setShown(value))
      return
    }
    if (editable && !window.getSelection()?.toString()) {
      setClicked(e.detail > 0 ? { x: e.clientX, y: e.clientY } : undefined)
      setEditing(true)
    }
  }

  if (!shown.trim()) {
    return (
      <button
        disabled={!editable}
        onClick={() => setEditing(true)}
        // The editor's box (RichTextInput), so opening it moves nothing; the
        // box is -mx-1 wider than its parent, and a button has to say so.
        className={clsx(
          DESCRIPTION_BOX,
          'block w-[calc(100%+0.5rem)] text-left text-subtle hover:bg-hover disabled:hover:bg-transparent',
        )}
      >
        {editable ? placeholder : 'No description.'}
      </button>
    )
  }
  return (
    <div
      onClick={onClick}
      tabIndex={editable ? 0 : undefined}
      onKeyDown={(e) => {
        if (editable && e.key === 'Enter' && e.target === e.currentTarget) {
          e.preventDefault()
          setEditing(true)
        }
      }}
      title={editable ? 'Click or press Enter to edit' : undefined}
      className={clsx(DESCRIPTION_BOX, editable && 'cursor-text hover:bg-hover/50')}
      dangerouslySetInnerHTML={{ __html: html }}
    />
  )
}
