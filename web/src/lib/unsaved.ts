// Which open files have been edited and not saved.
//
// The editors are asked, each time it matters. What the page draws is a copy of
// their answer that is behind by as long as drawing takes, and a key pressed in
// that time threw away the one before it.
//
// Kept apart from the hook that uses it so that this, which is pure, can be
// tested under Node.

/** The part of `window` this needs. */
interface Page {
  addEventListener: (type: 'beforeunload', fn: (e: Event) => void) => void
  removeEventListener: (type: 'beforeunload', fn: (e: Event) => void) => void
}

export interface Unsaved {
  /** Takes what answers whether the editor of `path` holds unsaved edits, or null
   *  when that editor is gone. */
  watch: (path: string, differs: (() => boolean) | null) => void
  /** To be called by whoever changes the text of `path` or saves it, before
   *  anything else can happen. Answers whether it has unsaved edits. */
  changed: (path: string) => boolean
  /** The files with unsaved edits, now. */
  paths: () => string[]
}

/**
 * While anything is unsaved the browser is made to ask before the page is left,
 * by a reload, another address or closing its tab. Only while: a page that
 * listens for this can be kept out of the back/forward cache, and people who
 * changed nothing would be asked about it.
 */
export function createUnsaved(page: Page): Unsaved {
  const editors = new Map<string, () => boolean>()
  // Only for whether to listen, so that a key typed in one tab does not have the
  // text of every other compared.
  const edited = new Set<string>()
  let listening = false

  const paths = () => [...editors].filter(([, differs]) => differs()).map(([path]) => path)

  const ask = (e: Event) => {
    if (paths().length === 0) return
    e.preventDefault()
    // For the browsers that go by this instead. The words are theirs to choose.
    ;(e as BeforeUnloadEvent).returnValue = true
  }

  function changed(path: string): boolean {
    const differs = editors.get(path)?.() ?? false
    if (differs) edited.add(path)
    else edited.delete(path)

    const wanted = edited.size > 0
    if (wanted !== listening) {
      listening = wanted
      if (wanted) page.addEventListener('beforeunload', ask)
      else page.removeEventListener('beforeunload', ask)
    }
    return differs
  }

  return {
    watch(path, differs) {
      if (differs) editors.set(path, differs)
      else editors.delete(path)
      changed(path)
    },
    changed,
    paths,
  }
}
