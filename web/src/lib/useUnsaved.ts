import { useCallback, useEffect, useId } from 'react'
import { useDialogs } from './dialogs'
import { baseName } from './format'
import { discardQuestion } from './saving'
import { createUnsaved } from './unsaved'

const tell = createUnsaved(window)

/**
 * Takes the files an editor has unsaved edits in, and answers for them both ways
 * they can be lost: the browser asks before the page is left, and what is
 * returned asks before the editor lets go of them -- all of them, or only
 * `leaving` where the rest stays open.
 */
export function useUnsaved(paths: string[]): (leaving?: string) => Promise<boolean> {
  const dialogs = useDialogs()
  const key = useId()
  const any = paths.length > 0

  useEffect(() => {
    tell(key, any)
    return () => tell(key, false)
  }, [key, any])

  // By content, since the caller makes a new list each time it draws. No path
  // has a NUL in it.
  const list = paths.join('\0')
  return useCallback(
    async (leaving?: string) => {
      const lost = (list ? list.split('\0') : []).filter((p) => leaving === undefined || p === leaving)
      return lost.length === 0 || dialogs.confirm(discardQuestion(lost.map(baseName)))
    },
    [dialogs, list],
  )
}
