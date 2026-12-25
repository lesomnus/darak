// Whether anything on the page has been edited and not saved.
//
// Kept apart from the hook that uses it so that this, which is pure, can be
// tested under Node.

/** The part of `window` this needs. */
interface Page {
  addEventListener: (type: 'beforeunload', fn: (e: Event) => void) => void
  removeEventListener: (type: 'beforeunload', fn: (e: Event) => void) => void
}

/**
 * Returns what an editor says it has unsaved edits with, or has none any more.
 *
 * While anything is unsaved the browser is made to ask before the page is left,
 * by a reload, another address or closing its tab. Only while: a page that
 * listens for this can be kept out of the back/forward cache, and people who
 * changed nothing would be asked about it.
 */
export function createUnsaved(page: Page): (editor: string, unsaved: boolean) => void {
  const editors = new Set<string>()
  let listening = false

  const ask = (e: Event) => {
    e.preventDefault()
    // For the browsers that go by this instead. The words are theirs to choose.
    ;(e as BeforeUnloadEvent).returnValue = true
  }

  return (editor, unsaved) => {
    if (unsaved) editors.add(editor)
    else editors.delete(editor)

    const wanted = editors.size > 0
    if (wanted === listening) return
    listening = wanted
    if (wanted) page.addEventListener('beforeunload', ask)
    else page.removeEventListener('beforeunload', ask)
  }
}
