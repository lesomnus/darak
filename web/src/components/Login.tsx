import { useEffect, useState, type FormEvent } from 'react'
import { api } from '../api'
import type { Branding, Me, SSONotice } from '../types'
import { signInFailure } from '../lib/session'

export function Login({
  brand,
  failure,
  onSignedIn,
  onCancel,
}: {
  brand: Branding
  /** What went wrong on the way here: a sign-out that did not take. */
  failure?: string
  onSignedIn: (me: Me) => void
  /** When set, the page offers a way back — for an anonymous visitor who opened
   *  it from the public folders and decided not to sign in after all. */
  onCancel?: () => void
}) {
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [broken, setBroken] = useState(false)
  const [notice, setNotice] = useState<SSONotice | null>(null)
  const [wantsPassword, setWantsPassword] = useState(false)

  // Where there is a company sign-on, the password is the other way in: kept,
  // because SMB uses the same one and the provider can be down, and folded, so
  // that it is not what people reach for. An attempt that did not work unfolds
  // it — that is the moment it is needed.
  const passwordShown = !brand.sso || wantsPassword || notice !== null

  // A sign-on attempt that did not end in a session comes back here with an id
  // to collect its message by. The id is single-use and the text comes from the
  // server, so a shared or edited link says nothing.
  useEffect(() => {
    const id = new URLSearchParams(window.location.search).get('sso')
    if (!id) return
    // Take it out of the address bar immediately: it is spent, and leaving it
    // there means a refresh looks like a failure that just happened again.
    window.history.replaceState(null, '', window.location.pathname)
    api
      .ssoNotice(id)
      .then((n) => n.kind && setNotice(n))
      .catch(() => {
        // Nothing to say beyond what the page already says.
      })
  }, [])

  async function submit(ev: FormEvent<HTMLFormElement>) {
    ev.preventDefault()
    const form = new FormData(ev.currentTarget)
    setBusy(true)
    setError('')
    try {
      onSignedIn(
        await api.login(String(form.get('user') ?? ''), String(form.get('password') ?? '')),
      )
    } catch (e) {
      setError(signInFailure(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <section className="login">
      <form onSubmit={submit}>
        {/* The mark belongs here more than anywhere else: this is the page that
            has to answer "what am I signing in to" before anyone has agreed to
            type a password into it. Which is why /api/branding takes no
            session. */}
        {brand.logo && !broken && (
          <img
            className="login-logo"
            src="/api/branding/logo"
            alt=""
            onError={() => setBroken(true)}
          />
        )}
        <h1>{brand.name}</h1>
        <p className="muted">회사 계정으로 로그인하세요.</p>

        {failure && (
          <p className="error" role="alert">
            {failure}
          </p>
        )}

        {/* What the sign-on attempt ended in. Having no account here is not an
            error — the person did nothing wrong and there is something they can
            do right now, which is the last line of it. */}
        {notice ? (
          <div className={notice.kind === 'unknown' ? 'notice' : 'error'} role="alert">
            <p>{notice.message}</p>
            {notice.address && (
              <p className="small">
                인식된 주소: <code>{notice.address}</code>
              </p>
            )}
            {notice.kind === 'unknown' && (
              <p className="small">계정이 있다면 지금도 아이디와 비밀번호로 로그인할 수 있습니다.</p>
            )}
          </div>
        ) : null}

        {/* A link, not a fetch: the browser has to follow the redirect to the
            provider and come back with its own cookies. */}
        {brand.sso && (
          <>
            {/* With the page they opened, so a link to a folder ends at the
                folder: the password form stays where it is and needs none. */}
            <a
              className="button sso"
              href={`/api/sso/login?return=${encodeURIComponent(window.location.pathname)}`}
            >
              회사 계정(SSO)으로 로그인
            </a>
            {passwordShown ? (
              <p className="divider">
                <span>또는</span>
              </p>
            ) : (
              <button type="button" className="ghost" onClick={() => setWantsPassword(true)}>
                비밀번호로 로그인
              </button>
            )}
          </>
        )}

        {passwordShown && (
          <>
            <label>
              아이디
              <input
                name="user"
                autoComplete="username"
                autoCapitalize="none"
                autoCorrect="off"
                spellCheck={false}
                required
                autoFocus
              />
            </label>
            <label>
              비밀번호
              <input name="password" type="password" autoComplete="current-password" required />
            </label>

            {error && (
              <p className="error" role="alert">
                {error}
              </p>
            )}
            <button type="submit" disabled={busy}>
              {busy ? '확인 중…' : '로그인'}
            </button>
          </>
        )}
        {onCancel && (
          <button type="button" className="ghost" onClick={onCancel}>
            공개 폴더 계속 둘러보기
          </button>
        )}
        {/* The one credential, shared with SMB — worth saying, because it is the
            question people ask first. */}
        {passwordShown && <p className="muted small">탐색기에서 쓰는 비밀번호와 같습니다.</p>}
      </form>
    </section>
  )
}
