import { useEffect, useRef, useState, type FormEvent } from 'react'
import { flushSync } from 'react-dom'
import { api } from '../api'
import { useNotice } from '../lib/useNotice'
import { ApiError } from '../types'

/** Kept in step with auth.MinPasswordLength, so the form refuses what the
 *  server would refuse rather than asking and being told no. */
const MIN_LENGTH = 8

/** Whether what went wrong is the current password: that it is not the one, or
 *  that it has been got wrong too often or could not be checked. */
function aboutCurrent(e: unknown): boolean {
  if (!(e instanceof ApiError)) return false
  return e.status === 429 || e.code === 'wrong-password' || e.code === 'password-unchecked'
}

/**
 * Changing your own password.
 *
 * There is one password per person and it is Samba's, so this changes what the
 * explorer asks for too — the page says so, because "I changed it on the web
 * and now the drive won't mount" is otherwise the next thing that happens.
 *
 * The current password is asked for even though the person is signed in. A
 * session lasts twelve hours and is a bearer token; requiring the old password
 * is what makes this the account holder's act rather than the act of whoever
 * has the cookie.
 */
export function ChangePassword({
  onClose,
  onError: onPageError,
}: {
  onClose: () => void
  onError: (message: string) => void
}) {
  const [notice, onError] = useNotice(onPageError, { stays: true })
  // What the notice stands next to.
  const [about, setAbout] = useState<'current' | 'next' | 'initial'>('current')
  const ref = useRef<HTMLDialogElement>(null)
  const currentRef = useRef<HTMLInputElement>(null)
  const nextRef = useRef<HTMLInputElement>(null)
  const revealRef = useRef<HTMLButtonElement>(null)
  useEffect(() => ref.current?.showModal(), [])
  const [current, setCurrent] = useState('')
  const [next, setNext] = useState('')
  const [again, setAgain] = useState('')
  const [busy, setBusy] = useState(false)
  const [closed, setClosed] = useState<boolean | null>(null)
  const [initial, setInitial] = useState<{ still_initial: boolean; password?: string } | null>(null)
  const [revealing, setRevealing] = useState(false)

  async function reveal() {
    setRevealing(true)
    onError('')
    try {
      setInitial(await api.myInitialPassword())
    } catch (err) {
      setAbout('initial')
      onError(err instanceof Error ? err.message : '초기 비밀번호를 가져오지 못했습니다.')
    }
    // A button that is disabled loses the focus, and this one was while it asked.
    flushSync(() => setRevealing(false))
    revealRef.current?.focus()
  }

  const mismatch = again.length > 0 && next !== again
  const tooShort = next.length > 0 && next.length < MIN_LENGTH
  const ready = current.length > 0 && next.length >= MIN_LENGTH && next === again && !busy

  async function submit(e: FormEvent) {
    e.preventDefault()
    setBusy(true)
    onError('')
    try {
      const res = await api.changePassword(current, next)
      setClosed(res.sessions_closed)
    } catch (err) {
      const current = aboutCurrent(err)
      setAbout(current ? 'current' : 'next')
      onError(err instanceof Error ? err.message : '바꾸지 못했습니다.')
      // The button had the focus and lost it by being disabled, so without this
      // the next Tab starts from the top.
      const field = (current ? currentRef : nextRef).current
      field?.focus()
      field?.select()
    } finally {
      setBusy(false)
    }
  }

  const said = notice && (
    <p className="error small" role="alert">
      {notice}
    </p>
  )

  return (
    <dialog ref={ref} onClose={onClose} onCancel={onClose}>
      <form onSubmit={(e) => void submit(e)} onChange={() => onError('')}>
        <h3>비밀번호 변경</h3>

        {closed !== null ? (
          <>
            <p>바꿨습니다. 다음 로그인부터 새 비밀번호를 쓰세요.</p>
            <p className="muted small">
              탐색기(SMB)에 저장해 둔 비밀번호도 새 것으로 고쳐야 합니다. 저장된 자격 증명이 옛
              비밀번호로 계속 시도되면 계정이 잠길 수 있는 환경도 있습니다.
              {closed && ' 다른 기기에서 열려 있던 로그인은 모두 로그아웃됩니다.'}
            </p>
            {/* Somebody who changed it because it leaked would otherwise walk
                away thinking that whoever has it is out. */}
            {!closed && (
              <p className="error small" role="alert">
                다른 기기에서 열려 있던 로그인은 <strong>닫지 못했습니다</strong>. 그 기기들은 아직
                로그인된 상태입니다. 관리자에게 알려주세요.
              </p>
            )}
            <div className="dialog-actions">
              <button type="button" onClick={onClose}>
                닫기
              </button>
            </div>
          </>
        ) : (
          <>
            <p className="muted small">
              웹과 탐색기(SMB)가 <strong>같은 비밀번호</strong>를 씁니다. 여기서 바꾸면 양쪽 다
              바뀝니다.
            </p>

            <label>
              지금 비밀번호
              <input
                ref={currentRef}
                type="password"
                autoFocus
                autoComplete="current-password"
                value={current}
                onChange={(e) => setCurrent(e.target.value)}
              />
            </label>
            {about === 'current' && said}
            <label>
              새 비밀번호
              <input
                ref={nextRef}
                type="password"
                autoComplete="new-password"
                value={next}
                onChange={(e) => setNext(e.target.value)}
              />
            </label>
            <label>
              새 비밀번호 확인
              <input
                type="password"
                autoComplete="new-password"
                value={again}
                onChange={(e) => setAgain(e.target.value)}
              />
            </label>

            {/* Said up front rather than as a rejection: the only rule is a
                length floor, so there is nothing to guess at. */}
            <p className={tooShort ? 'error small' : 'muted small'}>
              {MIN_LENGTH}자 이상. 길이 말고 다른 제약은 없습니다.
            </p>
            {mismatch && (
              <p className="error small" role="alert">
                새 비밀번호가 서로 다릅니다.
              </p>
            )}
            {about === 'next' && said}

            {/* Self-service reveal of the seed-derived initial password, for
                someone who signed in with the company account and never received
                their SMB password. Only shown while it is still the initial one;
                a chosen password is never disclosed. */}
            <div className="initial-pw">
              {initial === null ? (
                <button
                  ref={revealRef}
                  type="button"
                  className="ghost small"
                  onClick={() => void reveal()}
                  disabled={revealing}
                >
                  {revealing ? '확인 중…' : '내 초기 비밀번호 보기'}
                </button>
              ) : initial.still_initial ? (
                <p className="muted small">
                  초기 비밀번호(아직 안 바꿈): <code>{initial.password}</code>
                  <br />
                  탐색기(SMB) 마운트에 이 값을 쓰거나, 위에서 지금 바꾸세요. 세션이 새면 이 값이
                  노출되니 바꾸는 것을 권장합니다.
                </p>
              ) : (
                <p className="muted small">
                  이미 비밀번호를 바꿨습니다 — 보여줄 초기 비밀번호가 없습니다.
                </p>
              )}
            </div>
            {about === 'initial' && said}

            <div className="dialog-actions">
              <button type="button" className="ghost" onClick={onClose}>
                취소
              </button>
              <button type="submit" disabled={!ready}>
                {busy ? '바꾸는 중…' : '바꾸기'}
              </button>
            </div>
          </>
        )}
      </form>
    </dialog>
  )
}
