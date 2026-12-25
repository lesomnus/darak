/**
 * Lets only the newest request for the thing on the screen touch the state.
 *
 * `begin` aborts the request before it, so the signal it returns answers both
 * questions a response has to ask: an aborted one was either superseded or left
 * behind, and there is no separate count to compare. A caller still has to look
 * at it after awaiting, because an answer can already be in when it is aborted.
 */
export interface Latest<K> {
  /** `key` is what is on the screen from now on. */
  open: (key: K) => void
  /**
   * Starts a request for `key`, or returns null when that is not what is on the
   * screen: a delete that finishes after the person has moved on reloads the
   * folder it was in, which must not stop the listing of the one they are in.
   */
  begin: (key: K) => AbortSignal | null
  /** Nothing is on the screen; whatever is in flight is dropped. */
  close: () => void
}

export function latestFor<K>(): Latest<K> {
  let shown: { key: K } | null = null
  let current: AbortController | null = null
  return {
    open(key) {
      shown = { key }
    },
    begin(key) {
      if (shown === null || shown.key !== key) return null
      current?.abort()
      current = new AbortController()
      return current.signal
    },
    close() {
      shown = null
      current?.abort()
    },
  }
}
