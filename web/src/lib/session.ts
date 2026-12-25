import { ApiError } from '../types.ts'

/**
 * What a failed whoami says about the session.
 *
 * `out` is the server's answer that there is none. `unchecked` is no answer:
 * there may well be a session, so the sign-in form would be asking for a
 * password that is not what is missing. A 503 is the server saying just that.
 * Any other 5xx is it, or a proxy in front of it, failing before it could say,
 * and something that is not an ApiError never got an answer at all, which is
 * how fetch reports a network that is down.
 */
export function whoamiFailure(error: unknown): 'out' | 'unchecked' {
  if (!(error instanceof ApiError)) return 'unchecked'
  return error.status >= 500 ? 'unchecked' : 'out'
}
