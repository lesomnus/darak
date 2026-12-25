import { useCallback, useState } from 'react'
import { useDialogs } from './dialogs'
import { baseName } from './format'
import { discardQuestion } from './saving'
import { createUnsaved, type Unsaved } from './unsaved'

/**
 * For what holds editors: `unsaved` is where they report to, which has the
 * browser ask before the page is left, and `mayLeave` asks before the editors let
 * go of their edits -- all of them, or only `leaving` where the rest stays open.
 */
export function useUnsaved(): {
  unsaved: Unsaved
  mayLeave: (leaving?: string) => Promise<boolean>
} {
  const dialogs = useDialogs()
  const [unsaved] = useState(() => createUnsaved(window))

  const mayLeave = useCallback(
    async (leaving?: string) => {
      const lost = unsaved.paths().filter((p) => leaving === undefined || p === leaving)
      return lost.length === 0 || dialogs.confirm(discardQuestion(lost.map(baseName)))
    },
    [dialogs, unsaved],
  )
  return { unsaved, mayLeave }
}
