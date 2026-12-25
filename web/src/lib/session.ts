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

/**
 * What to say about a sign-out that failed.
 *
 * With a code it is the server's own account of it: the cookie is gone from here
 * and the session is not. Anything else never got as far as the server deciding,
 * so the browser may still have the cookie, and a reload would show it.
 */
export function signOutFailure(error: unknown): string {
  if (error instanceof ApiError && error.code) return error.message
  return '로그아웃하지 못했습니다. 이 브라우저에 로그인이 남아 있을 수 있습니다. 새로고침해서 확인하고 다시 시도해 주세요.'
}

/**
 * What to say about a sign-in that failed.
 *
 * Everywhere else a 401 means nobody is signed in, and says so. On this page that
 * is no news; here it is the answer to the name and the password. One with a code
 * is about something else and has words of its own.
 */
export function signInFailure(error: unknown): string {
  if (error instanceof ApiError && error.status === 401 && !error.code) {
    return '이름 또는 비밀번호가 올바르지 않습니다.'
  }
  return error instanceof Error ? error.message : '로그인하지 못했습니다.'
}
