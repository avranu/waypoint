import { useCallback, useEffect, useMemo, useState } from 'react'

/** Projects with no activity for this many days count as quiet in the sidebar (WP-894). */
export const QUIET_PROJECT_DAYS = 30
const QUIET_PROJECT_MS = QUIET_PROJECT_DAYS * 86_400_000
const STORAGE_KEY = 'wp:sidebar-projects'

export type QuietProjectMode = 'collapse' | 'dim' | 'off'

export interface SidebarProjectPrefs {
  quiet: QuietProjectMode
  /** Project IDs explicitly tucked away by this person. */
  hidden: number[]
  /** Quiet project IDs explicitly kept in the main sidebar list. */
  shown: number[]
}

export interface ProjectTreeNode<P> {
  project: P
  depth: number
  hasChildren: boolean
  ancestors: number[]
}

export interface SidebarProjectNode<P> extends ProjectTreeNode<P> {
  /** True when the project (and its visible descendants) has been inactive for QUIET_PROJECT_DAYS+. */
  quiet: boolean
  /** True when explicitly hidden by the user (or inside a hidden parent). */
  hidden: boolean
  /** True when shown at reduced emphasis. */
  dimmed: boolean
}

export interface SidebarProjectPartition<P> {
  main: SidebarProjectNode<P>[]
  tucked: SidebarProjectNode<P>[]
  /** Short label for the tucked accordion toggle, e.g. "3 quiet", "2 hidden", "5 less used". */
  tuckedLabel: string
  /** Accessible label with noun & singular/plural, e.g. "1 quiet project", "2 less used projects". */
  tuckedAriaLabel: string
  /** Number of existing projects explicitly hidden by the user. */
  hiddenCount: number
}

const DEFAULT_PREFS: SidebarProjectPrefs = {
  quiet: 'collapse',
  hidden: [],
  shown: [],
}

function normalizePrefs(raw: unknown): SidebarProjectPrefs {
  if (!raw || typeof raw !== 'object') return DEFAULT_PREFS
  const obj = raw as Partial<SidebarProjectPrefs>
  const quiet: QuietProjectMode =
    obj.quiet === 'collapse' || obj.quiet === 'dim' || obj.quiet === 'off'
      ? obj.quiet
      : DEFAULT_PREFS.quiet
  const toIds = (v: unknown) =>
    Array.isArray(v) ? [...new Set(v.filter((x): x is number => typeof x === 'number'))] : []
  return {
    quiet,
    hidden: toIds(obj.hidden),
    shown: toIds(obj.shown),
  }
}

function readStoredPrefs(): SidebarProjectPrefs {
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    return raw === null ? DEFAULT_PREFS : normalizePrefs(JSON.parse(raw))
  } catch {
    return DEFAULT_PREFS
  }
}

function writeStoredPrefs(prefs: SidebarProjectPrefs) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(prefs))
  } catch {}
}

type ActivityProject = {
  id: number
  parent_id?: number | null
  role?: string
  active_at?: string
  updated_at?: string
  created_at?: string
}

function projectActivityMs(p: ActivityProject): number {
  return Date.parse(p.active_at || p.updated_at || p.created_at || '') || 0
}

/**
 * Recompute depth, ancestors and hasChildren within a section so a child moved
 * out from under a visible parent sits cleanly at depth 0, and a parent with all
 * children moved out has no dead fold chevron.
 */
function reindexSection<P extends { id: number }>(
  nodes: SidebarProjectNode<P>[],
): SidebarProjectNode<P>[] {
  const present = new Set(nodes.map((n) => n.project.id))
  const hasChild = new Set<number>()
  const ancestorsOf = nodes.map((n) => n.ancestors.filter((a) => present.has(a)))
  for (const anc of ancestorsOf) {
    const parent = anc.at(-1)
    if (parent !== undefined) hasChild.add(parent)
  }
  return nodes.map((n, i) => ({
    ...n,
    ancestors: ancestorsOf[i],
    depth: ancestorsOf[i].length,
    hasChildren: hasChild.has(n.project.id),
  }))
}

/**
 * Splits the sidebar project tree into primary (`main`) and collapsed (`tucked`)
 * lists based on explicit hides and 30-day inactivity (WP-894).
 */
export function partitionSidebarProjects<P extends ActivityProject>(
  tree: ProjectTreeNode<P>[],
  rawPrefs: SidebarProjectPrefs,
  now = Date.now(),
): SidebarProjectPartition<P> {
  const prefs = normalizePrefs(rawPrefs)
  const hiddenSet = new Set(prefs.hidden)
  const shownSet = new Set(prefs.shown)

  const isExplicitlyHidden = (n: ProjectTreeNode<P>) =>
    hiddenSet.has(n.project.id) || n.ancestors.some((a) => hiddenSet.has(a))

  // Roll up latest activity across each subtree (tree is preorder, so walk backwards).
  // Hidden children don't roll up into a visible parent so hiding an active sub-project
  // doesn't distort its parent's quiet state. Guest projects omit shared-issue activity
  // on the server, so exempt them from auto-quiet.
  const subtreeActive = new Map<number, number>()
  const guestNode = new Set<number>()
  for (const n of tree) {
    subtreeActive.set(n.project.id, projectActivityMs(n.project))
    if (n.project.role === 'guest') guestNode.add(n.project.id)
  }
  for (let i = tree.length - 1; i >= 0; i--) {
    const n = tree[i]
    const parent = n.ancestors.at(-1)
    if (parent === undefined) continue
    if (hiddenSet.has(n.project.id)) continue
    const cur = subtreeActive.get(parent) ?? 0
    const child = subtreeActive.get(n.project.id) ?? 0
    if (child > cur) subtreeActive.set(parent, child)
    if (guestNode.has(n.project.id)) guestNode.add(parent)
  }

  const isQuiet = (id: number) => {
    if (guestNode.has(id)) return false
    const t = subtreeActive.get(id) ?? 0
    return t > 0 && now - t >= QUIET_PROJECT_MS
  }

  // Track which root subtrees have any explicitly pinned ("shown") project.
  const rootOf = (n: ProjectTreeNode<P>) => n.ancestors[0] ?? n.project.id
  const pinnedRoots = new Set<number>()
  for (const n of tree) {
    if (!isExplicitlyHidden(n) && shownSet.has(n.project.id)) pinnedRoots.add(rootOf(n))
  }

  // Only auto-collapse quiet roots when at least one root is genuinely active
  // (by activity, independent of user hides or pins): returning to an all-quiet
  // workspace never collapses everything, pinning one quiet project doesn't
  // suddenly collapse the rest, and hiding the last active project doesn't
  // un-collapse quiet ones.
  let hasGenuineActiveRoot = false
  const quietRoots = new Set<number>()
  for (const n of tree) {
    if (n.depth !== 0) continue
    if (!isQuiet(n.project.id)) hasGenuineActiveRoot = true
    if (
      !isExplicitlyHidden(n) &&
      prefs.quiet !== 'off' &&
      isQuiet(n.project.id) &&
      !pinnedRoots.has(n.project.id)
    ) {
      quietRoots.add(n.project.id)
    }
  }

  const collapseQuiet = prefs.quiet === 'collapse' && hasGenuineActiveRoot

  const mainRaw: SidebarProjectNode<P>[] = []
  const tuckedRaw: SidebarProjectNode<P>[] = []
  let tuckedHiddenCount = 0
  let tuckedQuietCount = 0

  for (const n of tree) {
    const hidden = isExplicitlyHidden(n)
    const quiet = isQuiet(n.project.id)
    const explicitlyShown = shownSet.has(n.project.id) || n.ancestors.some((a) => shownSet.has(a))
    const inQuietRoot = quietRoots.has(rootOf(n))

    if (hidden) {
      tuckedHiddenCount++
      tuckedRaw.push({ ...n, quiet, hidden: true, dimmed: true })
      continue
    }

    if (collapseQuiet && inQuietRoot) {
      tuckedQuietCount++
      tuckedRaw.push({ ...n, quiet: true, hidden: false, dimmed: true })
      continue
    }

    const dimmed = prefs.quiet !== 'off' && !explicitlyShown && (inQuietRoot || quiet)
    mainRaw.push({ ...n, quiet, hidden: false, dimmed })
  }

  const main = reindexSection(mainRaw)
  const tucked = reindexSection(tuckedRaw)
  const existingIds = new Set(tree.map((n) => n.project.id))
  const hiddenCount = prefs.hidden.filter((id) => existingIds.has(id)).length

  let tuckedLabel = ''
  let tuckedAriaLabel = ''
  if (tucked.length > 0) {
    const noun = tucked.length === 1 ? 'project' : 'projects'
    if (tuckedHiddenCount > 0 && tuckedQuietCount === 0) {
      tuckedLabel = `${tucked.length} hidden`
      tuckedAriaLabel = `${tucked.length} hidden ${noun}`
    } else if (tuckedQuietCount > 0 && tuckedHiddenCount === 0) {
      tuckedLabel = `${tucked.length} quiet`
      tuckedAriaLabel = `${tucked.length} quiet ${noun}`
    } else {
      tuckedLabel = `${tucked.length} less used`
      tuckedAriaLabel = `${tucked.length} less used ${noun}`
    }
  }

  return { main, tucked, tuckedLabel, tuckedAriaLabel, hiddenCount }
}

/**
 * Sidebar project visibility state (WP-894): persisted in localStorage, synced
 * across browser tabs, and shared between the desktop sidebar and mobile sheet.
 */
export function useSidebarProjects<P extends ActivityProject>(tree: ProjectTreeNode<P>[]) {
  const [prefs, setPrefsState] = useState<SidebarProjectPrefs>(readStoredPrefs)

  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (e.key === STORAGE_KEY || e.key === null) setPrefsState(readStoredPrefs())
    }
    window.addEventListener('storage', onStorage)
    return () => window.removeEventListener('storage', onStorage)
  }, [])

  const updatePrefs = useCallback((fn: (cur: SidebarProjectPrefs) => SidebarProjectPrefs) => {
    // Re-read storage so another tab's write isn't clobbered by stale state.
    const next = normalizePrefs(fn(readStoredPrefs()))
    writeStoredPrefs(next)
    setPrefsState(next)
  }, [])

  const partition = useMemo(() => partitionSidebarProjects(tree, prefs), [tree, prefs])

  return {
    ...partition,
    quietMode: prefs.quiet,
    setQuietMode: (quiet: QuietProjectMode) => updatePrefs((cur) => ({ ...cur, quiet })),
    hideProject: (id: number) =>
      updatePrefs((cur) => ({
        ...cur,
        hidden: cur.hidden.includes(id) ? cur.hidden : [...cur.hidden, id],
        shown: cur.shown.filter((x) => x !== id),
      })),
    showProject: (id: number, ancestors: number[], quiet: boolean) =>
      updatePrefs((cur) => {
        const clear = new Set([id, ...ancestors])
        return {
          ...cur,
          hidden: cur.hidden.filter((x) => !clear.has(x)),
          shown: quiet && !cur.shown.includes(id) ? [...cur.shown, id] : cur.shown,
        }
      }),
    unhideAll: () => updatePrefs((cur) => ({ ...cur, hidden: [] })),
  }
}
