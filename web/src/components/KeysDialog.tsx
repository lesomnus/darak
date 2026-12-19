import { useCallback, useEffect, useRef, useState, type FormEvent } from 'react'
import { api } from '../api'
import { ApiError, type AccessKey, type AccessKeys, type AskedKey } from '../types'
import { useDialogs } from '../lib/dialogs'
import { DEFAULT_DAYS, LASTS, explainKey, keyName, nameProblem, untilText } from '../lib/keys'
import { copyToClipboard } from './ShareDialog'

function said(e: unknown): string {
  if (e instanceof ApiError) return explainKey(e.code, e.message)
  return e instanceof Error ? e.message : '요청이 실패했습니다.'
}

type Step =
  | { at: 'list' }
  | { at: 'form' }
  | { at: 'asked'; asked: AskedKey; name: string; write: boolean }
  // The one place the secret is: this page's memory, until it is dismissed. Not
  // the address, not localStorage, not a log.
  | { at: 'made'; key: string; name: string; write: boolean }

/**
 * One's own keys, for scripts.
 *
 * A key acts as its person, so making one takes their yes at the company's
 * account page and not only a click here. That is a second page, and everything
 * about this dialog is arranged around not losing somebody between the two: the
 * link is a link (a window opened after a request is what popup blockers are
 * for), the code is on both pages, and this one is waiting when they come back.
 */
export function KeysDialog({ onClose }: { onClose: () => void }) {
  const ref = useRef<HTMLDialogElement>(null)
  const [view, setView] = useState<AccessKeys | null>(null)
  const [error, setError] = useState('')
  const [step, setStep] = useState<Step>({ at: 'list' })

  const load = useCallback(async () => {
    try {
      setView(await api.keys())
    } catch (e) {
      setError(said(e))
    }
  }, [])

  useEffect(() => {
    ref.current?.showModal()
    void load()
  }, [load])

  const back = useCallback(
    (why = '') => {
      setError(why)
      setStep({ at: 'list' })
      void load()
    },
    [load],
  )

  return (
    <dialog
      ref={ref}
      className="keys-dialog"
      onClose={onClose}
      onCancel={(e) => {
        // Escape on the one screen that cannot be shown again would be how a key
        // is lost. The button there says what closing means.
        if (step.at === 'made') e.preventDefault()
      }}
    >
      {step.at === 'made' ? (
        <Made made={step} onDone={() => back()} />
      ) : step.at === 'asked' ? (
        <Waiting
          asked={step.asked}
          name={step.name}
          onKey={(key) => setStep({ at: 'made', key, name: step.name, write: step.write })}
          onOver={back}
        />
      ) : step.at === 'form' ? (
        <NewKey
          taken={view?.keys.map((k) => k.name) ?? []}
          onAsked={(asked, name, write) => {
            setError('')
            setStep({ at: 'asked', asked, name, write })
          }}
          onCancel={() => back()}
        />
      ) : (
        <>
          <h2>내 토큰</h2>
          <p className="muted small">
            스크립트나 프로그램이 비밀번호 대신 쓰는 열쇠입니다. 내가 열 수 있는 파일만 열 수 있고,
            언제든 폐기할 수 있습니다.
          </p>
          {error && (
            <p className="error" role="alert">
              {error}
            </p>
          )}
          {view === null && !error && <p className="muted">불러오는 중…</p>}
          {view !== null && !view.linked && (
            <p className="notice">
              이 계정은 아직 회사 계정과 연결되지 않았습니다. 로그아웃한 뒤 <strong>회사 계정으로 로그인</strong>
              을 한 번 하면 토큰을 만들 수 있습니다.
            </p>
          )}
          {view?.linked && view.keys.length === 0 && <p className="muted">만든 토큰이 없습니다.</p>}
          {view?.linked && (
            <KeyList
              keys={view.keys}
              onEnd={(id) => api.endKey(id)}
              onChanged={load}
              onError={setError}
            />
          )}
          <menu>
            <button type="button" className="ghost" onClick={onClose}>
              닫기
            </button>
            {view?.linked && (
              <button
                type="button"
                onClick={() => {
                  setError('')
                  setStep({ at: 'form' })
                }}
              >
                새 토큰
              </button>
            )}
          </menu>
        </>
      )}
    </dialog>
  )
}

/** Somebody's keys, for an administrator: the same list, and no way to make one. */
export function UserKeysDialog({ user, onClose }: { user: string; onClose: () => void }) {
  const ref = useRef<HTMLDialogElement>(null)
  const [view, setView] = useState<AccessKeys | null>(null)
  const [error, setError] = useState('')

  const load = useCallback(async () => {
    try {
      setView(await api.adminKeys(user))
    } catch (e) {
      setError(said(e))
    }
  }, [user])

  useEffect(() => {
    ref.current?.showModal()
    void load()
  }, [load])

  return (
    <dialog ref={ref} className="keys-dialog" onClose={onClose}>
      <h2>{user}의 토큰</h2>
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
      {view === null && !error && <p className="muted">불러오는 중…</p>}
      {view !== null && !view.linked && (
        <p className="muted">회사 계정으로 로그인한 적이 없어 토큰이 없습니다.</p>
      )}
      {view?.linked && view.keys.length === 0 && <p className="muted">만든 토큰이 없습니다.</p>}
      {view?.linked && (
        <KeyList
          keys={view.keys}
          onEnd={(id) => api.adminEndKey(user, id)}
          onChanged={load}
          onError={setError}
        />
      )}
      <menu>
        <button type="button" onClick={onClose}>
          닫기
        </button>
      </menu>
    </dialog>
  )
}

function KeyList({
  keys,
  onEnd,
  onChanged,
  onError,
}: {
  keys: AccessKey[]
  onEnd: (id: string) => Promise<void>
  onChanged: () => Promise<void>
  onError: (message: string) => void
}) {
  const dialogs = useDialogs()
  const [busy, setBusy] = useState('')
  const now = new Date()

  async function end(key: AccessKey) {
    const ok = await dialogs.confirm({
      title: key.ended ? '목록에서 지울까요?' : '토큰을 폐기할까요?',
      message: key.ended
        ? `"${key.name}"은(는) 이미 쓸 수 없는 토큰입니다.`
        : `"${key.name}"을(를) 쓰는 스크립트와 프로그램은 바로 멈춥니다. 되돌릴 수 없습니다.`,
      danger: !key.ended,
      confirmLabel: key.ended ? '지우기' : '폐기',
    })
    if (!ok) return
    setBusy(key.id)
    onError('')
    try {
      await onEnd(key.id)
    } catch (e) {
      onError(said(e))
    } finally {
      setBusy('')
      await onChanged()
    }
  }

  return (
    <>
      {keys.map((k) => (
        <div key={k.id} className={k.ended ? 'key-item ended' : 'key-item'}>
          <div className="key-what">
            <div>
              <strong>{k.name}</strong>{' '}
              <span className="muted small">{k.write ? '읽기·쓰기' : '읽기 전용'}</span>
            </div>
            <div className="muted small">
              {k.ended ? '더 이상 쓸 수 없음' : untilText(k.expires, now)} ·{' '}
              {k.used ? `${new Date(k.used).toLocaleDateString('ko-KR')}에 마지막으로 씀` : '쓴 적 없음'}
            </div>
          </div>
          <button type="button" className="ghost" disabled={busy !== ''} onClick={() => void end(k)}>
            {busy === k.id ? '폐기 중…' : k.ended ? '지우기' : '폐기'}
          </button>
        </div>
      ))}
    </>
  )
}

function NewKey({
  taken,
  onAsked,
  onCancel,
}: {
  taken: string[]
  onAsked: (asked: AskedKey, name: string, write: boolean) => void
  onCancel: () => void
}) {
  const [typed, setTyped] = useState('')
  const [write, setWrite] = useState(false)
  const [days, setDays] = useState(DEFAULT_DAYS)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const name = keyName(typed)
  const problem = nameProblem(name, taken)

  async function submit(e: FormEvent) {
    e.preventDefault()
    setBusy(true)
    setError('')
    try {
      onAsked(await api.askKey(name, write, days), name, write)
    } catch (err) {
      setError(said(err))
      setBusy(false)
    }
  }

  return (
    <form onSubmit={(e) => void submit(e)}>
      <h2>새 토큰</h2>
      <label>
        이름 <span className="muted small">(무엇에 쓰는지 알아볼 수 있게)</span>
        <input
          type="text"
          autoFocus
          autoComplete="off"
          autoCapitalize="off"
          spellCheck={false}
          placeholder="backup-script"
          value={typed}
          onChange={(e) => setTyped(e.target.value)}
        />
      </label>
      {problem ? (
        <p className="error small" role="alert">
          {problem}
        </p>
      ) : (
        name !== typed.trim() && name !== '' && <p className="muted small">{name} 으로 만듭니다.</p>
      )}
      <fieldset className="key-access">
        <legend>할 수 있는 일</legend>
        <label>
          <input type="radio" name="access" checked={!write} onChange={() => setWrite(false)} />
          <span>
            읽기 전용 <span className="muted small">목록 보기, 내려받기, 찾기</span>
          </span>
        </label>
        <label>
          <input type="radio" name="access" checked={write} onChange={() => setWrite(true)} />
          <span>
            읽기·쓰기 <span className="muted small">올리기, 옮기기, 지우기까지</span>
          </span>
        </label>
      </fieldset>
      <label>
        유효 기간
        <select value={days} onChange={(e) => setDays(Number(e.target.value))}>
          {LASTS.map((v) => (
            <option key={v.days} value={v.days}>
              {v.label}
            </option>
          ))}
        </select>
      </label>
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
      <menu>
        <button type="button" className="ghost" onClick={onCancel}>
          취소
        </button>
        <button type="submit" disabled={busy || name === '' || problem !== ''}>
          {busy ? '요청하는 중…' : '만들기'}
        </button>
      </menu>
    </form>
  )
}

function Waiting({
  asked,
  name,
  onKey,
  onOver,
}: {
  asked: AskedKey
  name: string
  onKey: (key: string) => void
  onOver: (why?: string) => void
}) {
  const [opened, setOpened] = useState(false)
  // What the effect calls, so that a parent drawing again does not start the
  // waiting again.
  const told = useRef({ onKey, onOver })
  told.current = { onKey, onOver }

  useEffect(() => {
    const stop = new AbortController()
    void (async () => {
      while (!stop.signal.aborted) {
        try {
          const r = await api.awaitKey(asked.id, stop.signal)
          if (stop.signal.aborted) return
          if (r.key) {
            told.current.onKey(r.key)
            return
          }
        } catch (e) {
          if (stop.signal.aborted) return
          // The server answers everything it has an answer for with a code. One
          // without is a connection that dropped, and the yes may still come.
          if (e instanceof ApiError && e.code) {
            told.current.onOver(said(e))
            return
          }
          if (e instanceof ApiError && e.status === 401) {
            told.current.onOver('로그인이 끝났습니다. 다시 로그인한 뒤 만들어 주세요.')
            return
          }
          if (Date.now() > new Date(asked.expires).getTime()) {
            told.current.onOver(explainKey('lapsed', ''))
            return
          }
          await new Promise((r) => setTimeout(r, 2000))
        }
      }
    })()
    return () => stop.abort()
  }, [asked])

  return (
    <>
      <h2>승인해 주세요</h2>
      <p>
        토큰은 나를 대신하므로, 회사 계정 페이지에서 본인이 한 번 승인해야 만들어집니다. 승인하면 이
        창에 토큰이 나타납니다.
      </p>
      {/* The buttons over there, by the names they have: the page is the service's
          and is not in Korean. And it forgets the code while somebody signs in
          with the company account, which is a trip to another site and back. */}
      <p className="muted small">
        열린 페이지에서 <strong>look it up</strong>을 눌러 내용을 확인하고, <strong>sign it in</strong>을
        누르면 승인됩니다. 로그인부터 하라고 나오면 로그인한 뒤, 이 창에서 승인 페이지를 다시 여세요.
      </p>
      <p className="key-code">
        <span className="muted small">
          {name} — 승인 페이지에 이 코드가 보이는지 확인하세요
        </span>
        <code>{asked.code}</code>
      </p>
      <p>
        <a
          className="button"
          href={asked.approve}
          target="_blank"
          rel="noopener noreferrer"
          onClick={() => setOpened(true)}
        >
          {opened ? '승인 페이지 다시 열기' : '승인 페이지 열기'}
        </a>
      </p>
      <p className="muted small" aria-live="polite">
        {opened ? '승인을 기다리는 중… 이 창을 닫지 마세요.' : '이 창을 닫으면 토큰을 받을 수 없습니다.'}
      </p>
      <menu>
        <button
          type="button"
          className="ghost"
          onClick={() => {
            // Not waited for: the server ends whatever this makes either way.
            void api.dropKey(asked.id).catch(() => {})
            onOver()
          }}
        >
          그만두기
        </button>
      </menu>
    </>
  )
}

function Made({
  made,
  onDone,
}: {
  made: { key: string; name: string; write: boolean }
  onDone: () => void
}) {
  const [copied, setCopied] = useState(false)
  const at = `${location.origin}/api/files/`
  return (
    <>
      <h2>토큰을 만들었습니다</h2>
      <p>
        <strong>지금 한 번만 보입니다.</strong> 안전한 곳에 저장하세요. 잃어버리면 폐기하고 새로
        만들면 됩니다.
      </p>
      <div className="share-url">
        <input
          readOnly
          aria-label="토큰"
          value={made.key}
          onFocus={(e) => e.currentTarget.select()}
        />
        <button type="button" onClick={async () => setCopied(await copyToClipboard(made.key))}>
          {copied ? '복사됨' : '복사'}
        </button>
      </div>
      <p className="muted small">쓰는 법 — 토큰을 환경 변수 NAS_TOKEN 에 넣었을 때:</p>
      <pre className="key-usage">
        {`# 목록\ncurl -H "Authorization: Bearer $NAS_TOKEN" ${at}teams\n`}
        {`# 받기\ncurl -H "Authorization: Bearer $NAS_TOKEN" -O ${at}teams/팀/파일`}
        {made.write && `\n# 올리기\ncurl -H "Authorization: Bearer $NAS_TOKEN" -T 파일 ${at}teams/팀/파일`}
      </pre>
      <menu>
        <button type="button" onClick={onDone}>
          저장했습니다
        </button>
      </menu>
    </>
  )
}
