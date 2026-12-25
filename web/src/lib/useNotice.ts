import { useCallback, useEffect, useRef, useState } from 'react'

/**
 * A message that shows for a while, and the function that sets it.
 *
 * What covers the page has one of its own, because the page's is then behind it:
 * a save that failed was reported where nobody could read it. `behind` is the
 * page's, for what arrives when the thing in front is already gone.
 */
export function useNotice(behind?: (message: string) => void): [string, (message: string) => void] {
  const [notice, setNotice] = useState('')
  const shown = useRef(true)
  const fallback = useRef(behind)
  fallback.current = behind

  useEffect(() => {
    shown.current = true
    return () => {
      shown.current = false
    }
  }, [])

  const report = useCallback((message: string) => {
    if (!shown.current) {
      fallback.current?.(message)
      return
    }
    setNotice(message)
    // Long enough to read, short enough not to become furniture.
    window.setTimeout(() => setNotice((current) => (current === message ? '' : current)), 8000)
  }, [])

  return [notice, report]
}
