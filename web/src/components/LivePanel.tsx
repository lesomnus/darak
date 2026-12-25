import { useCallback, useEffect, useState } from 'react'
import { api } from '../api'
import { formatDate } from '../lib/format'
import type { LiveIssue, LiveState } from '../types'
import { Icon } from './Icon'
import { LiveProgressCard, PodLine, useLiveProgress } from './LiveProgress'

/**
 * The live layer, for administrators.
 *
 * Three things an operator needs when permissions are changed from the web:
 * a way to stop an account NOW (suspension), whether every pod has applied
 * what was written, and the roster as it actually is — git with the live layer
 * on top, each line saying where it came from. The last is usersync's own
 * rendering, shown verbatim: the merge has one implementation, and a second one
 * here could disagree with what is applied.
 */
export function LivePanel({
  users,
  me,
  onError,
}: {
  users: string[]
  me: string
  onError: (message: string) => void
}) {
  const [st, setSt] = useState<LiveState | null>(null)
  const [pick, setPick] = useState('')
  const [reason, setReason] = useState('')
  const [busy, setBusy] = useState(false)
  const [showEffective, setShowEffective] = useState(false)

  const load = useCallback(
    (signal?: AbortSignal) => {
      api
        .adminLive(signal)
        .then(setSt)
        .catch((e: unknown) => {
          if (!signal?.aborted) onError(e instanceof Error ? e.message : '읽을 수 없습니다.')
        })
    },
    [onError],
  )
  const { progress, follow } = useLiveProgress(() => load())

  useEffect(() => {
    const ac = new AbortController()
    load(ac.signal)
    return () => ac.abort()
  }, [load])

  async function suspend(user: string, on: boolean) {
    if (on && !window.confirm(`${user} 계정을 지금 정지할까요? 웹 세션과 SMB 연결이 즉시 끊깁니다.`)) return
    setBusy(true)
    try {
      const { generation } = await api.adminSuspend(user, on, on ? reason : '')
      follow(generation)
      setPick('')
      setReason('')
      load()
    } catch (e) {
      // Not reloaded, and the form is left filled in. A suspension can be recorded
      // and still fail to close the account's sessions; doing it again is the
      // retry, and an account already listed as suspended cannot be picked.
      onError(e instanceof Error ? e.message : '변경하지 못했습니다.')
    } finally {
      setBusy(false)
    }
  }

  if (!st) return null

  const suspended = st.overlay?.users ?? []
  const issues = st.source?.issues ?? []
  const candidates = users.filter((u) => u !== me && !suspended.some((s) => s.name === u))

  return (
    <section className="live-panel">
      <h2>
        <Icon name="shield" size={18} />
        실시간 권한
        {st.enabled && <span className="muted small"> live #{st.generation}</span>}
      </h2>

      {!st.enabled && (
        <p className="muted small">
          이 서버에는 live 레이어가 설정되어 있지 않습니다(<code>-live-overlay</code>). 권한은
          roster에서만 바꿀 수 있습니다.
        </p>
      )}

      {st.enabled && (
        <>
          <h3>계정 정지</h3>
          {suspended.length === 0 ? (
            <p className="muted small">웹에서 정지한 계정이 없습니다.</p>
          ) : (
            <ul className="suspended">
              {suspended.map((u) => (
                <li key={u.name}>
                  <strong>{u.name}</strong>
                  <span className="muted small">
                    {' '}
                    · {u.by} · {formatDate(u.at)}
                    {u.reason && ` · ${u.reason}`}
                  </span>
                  <button type="button" className="ghost tiny" disabled={busy} onClick={() => void suspend(u.name, false)}>
                    해제
                  </button>
                </li>
              ))}
            </ul>
          )}
          <form
            className="suspend-form"
            onSubmit={(e) => {
              e.preventDefault()
              if (pick) void suspend(pick, true)
            }}
          >
            <select value={pick} onChange={(e) => setPick(e.target.value)} aria-label="정지할 계정">
              <option value="">정지할 계정…</option>
              {candidates.map((u) => (
                <option key={u} value={u}>
                  {u}
                </option>
              ))}
            </select>
            <input
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              placeholder="사유 (선택)"
              aria-label="사유"
            />
            <button type="submit" className="danger" disabled={!pick || busy}>
              지금 정지
            </button>
          </form>
          <p className="muted small">
            정지는 웹 세션·SMB 연결을 즉시 끊고 로그인을 막습니다. 해제는 여기서 정지한 것만 할 수
            있습니다 — roster(git)에서 정지된 계정은 roster를 고쳐야 다시 열립니다.
          </p>
        </>
      )}

      {progress && <LiveProgressCard progress={progress} />}

      <h3>반영 상태</h3>
      {st.pods.length === 0 ? (
        <p className="muted small">반영 상태를 보고하는 곳이 없습니다(<code>-live-status</code>).</p>
      ) : (
        <ul className="pods">
          {st.pods.map((p) => (
            <PodLine key={p.name} pod={p} generation={st.generation} />
          ))}
        </ul>
      )}

      {issues.length > 0 && (
        <>
          <h3>적용되지 않은 항목</h3>
          <ul className="findings">
            {issues.map((is, i) => (
              <li key={i}>
                {describeIssue(is)}
                {is.detail && <span className="muted small"> — {is.detail}</span>}
              </li>
            ))}
          </ul>
        </>
      )}

      <h3>
        effective roster{' '}
        <button type="button" className="ghost tiny" onClick={() => setShowEffective((v) => !v)}>
          {showEffective ? '접기' : '펼치기'}
        </button>
        {st.overlay && (
          <button
            type="button"
            className="ghost tiny"
            title="live 레이어만 복사 — 오래 갈 권한을 roster PR로 옮길 때"
            onClick={() => void navigator.clipboard.writeText(JSON.stringify(st.overlay, null, 2))}
          >
            live 레이어 복사
          </button>
        )}
      </h3>
      {st.source && (
        <p className="muted small">
          git <code>{st.source.roster_sha256.slice(0, 12)}</code> + live #{st.source.overlay_generation}
        </p>
      )}
      {showEffective &&
        (st.effective_error ? (
          <p className="warn small">usersync가 보여주지 못했습니다: {st.effective_error}</p>
        ) : (
          <pre className="effective-roster">{st.effective}</pre>
        ))}
    </section>
  )
}

function describeIssue(is: LiveIssue): string {
  const what = is.user || is.field === 'status'
    ? `계정 ${is.user ?? is.name ?? ''}`
    : `${is.group ?? ''}${is.field ? `.${is.field}` : ''}${is.name ? ` ${is.name}` : ''}`
  switch (is.kind) {
    case 'dangling':
      return `${what}: roster에 더 이상 없는 대상을 가리킵니다`
    case 'redundant':
      return `${what}: 이미 roster(git)와 같습니다 — 다음 변경 때 정리됩니다`
    case 'invalid':
      return `${what}: 적용할 수 없는 변경입니다`
    default:
      return `${what}: ${is.kind}`
  }
}
