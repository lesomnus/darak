import { useCallback, useEffect, useState } from 'react'
import { api } from '../api'
import { formatDate } from '../lib/format'
import { Icon } from './Icon'
import type { IdentityRow, IdentityView } from '../types'

/**
 * Who signs in to which account with a company account.
 *
 * Nothing here decides it. The roster does: the name in the person's address is
 * the account, and where the roster gives an account's `sso_subject`, only that
 * person gets in (both have to match). What this panel adds is the other half —
 * who last signed in to each account — so that a subject can be copied into the
 * roster, and a sign-in by somebody new to an account can be seen.
 *
 * The record is also what a key is matched to its account by. Forgetting one
 * stops that person's keys reaching the account until they sign in again; it
 * does not stop a session or SMB.
 */
export function Identities({ onError }: { onError: (message: string) => void }) {
  const [view, setView] = useState<IdentityView | null>(null)
  const [busy, setBusy] = useState('')

  const load = useCallback(
    (signal?: AbortSignal) => {
      api
        .adminIdentities(signal)
        .then(setView)
        .catch((e: unknown) => {
          if (signal?.aborted) return
          onError(e instanceof Error ? e.message : '읽을 수 없습니다.')
        })
    },
    [onError],
  )

  useEffect(() => {
    const ac = new AbortController()
    load(ac.signal)
    return () => ac.abort()
  }, [load])

  async function forget(account: string) {
    setBusy(account)
    try {
      await api.forgetIdentity(account)
      load()
    } catch (e) {
      onError(e instanceof Error ? e.message : '지우지 못했습니다.')
    } finally {
      setBusy('')
    }
  }

  const declared = view?.accounts.filter((a) => a.declared).length ?? 0

  return (
    <section>
      <h2>
        <Icon name="team" size={18} />
        회사 계정(SSO){' '}
        <span className="muted small">
          {view ? `로그인 ${view.accounts.filter((a) => a.login).length} · 번호 지정 ${declared}` : ''}
        </span>
      </h2>

      <p className="muted small">
        회사 주소의 <code>@</code> 앞부분이 계정 이름입니다. roster에서 계정에{' '}
        <code>sso_subject</code>를 적으면 그 사람만 들어옵니다 — 이름과 번호가 둘 다 맞아야 합니다.
        번호는 아래 &lsquo;최근 로그인&rsquo;에서 옮겨 적으면 됩니다.
      </p>

      <div className="scroller">
        <table className="admin-table">
          <thead>
            <tr>
              <th>계정</th>
              <th>roster의 번호</th>
              <th>최근 로그인</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {view?.accounts.map((a) => (
              <Row key={a.account} row={a} busy={busy === a.account} onForget={() => void forget(a.account)} />
            ))}
          </tbody>
        </table>
      </div>

      <p className="muted small">
        번호를 적지 않은 계정은 그 주소를 가진 사람이면 누구나 들어옵니다. 회사가 주소를 다른
        사람에게 다시 주면 새 사람이 이 계정으로 들어오므로, 퇴사 때는 roster에서{' '}
        <code>status: disabled</code>로 바꾸고, 주소를 다시 줄 때는 새 계정 이름을 주거나 번호를
        적으세요. 다른 사람이 같은 계정에 로그인하면 서버 기록에 남습니다.
      </p>
      <p className="muted small">
        &lsquo;기록 지우기&rsquo;는 그 사람의 키가 이 계정에 닿지 않게 할 뿐, 세션이나 SMB는 그대로입니다.
      </p>
    </section>
  )
}

function Row({ row, busy, onForget }: { row: IdentityRow; busy: boolean; onForget: () => void }) {
  const { login, declared } = row
  // A record from before the roster named somebody else: that person's
  // sign-ins and keys are refused, and the record says only who it was.
  const other = declared && login && login.subject !== declared
  return (
    <tr>
      <td>
        {row.account}
        {row.status !== 'active' && <div className="muted small">{statusText(row.status)}</div>}
      </td>
      <td>{declared ? <code className="small">{declared}</code> : <span className="muted small">이름만</span>}</td>
      <td>
        {login ? (
          <>
            <code className="small">{login.subject}</code>
            {declared && !other && <span className="ok small"> 일치</span>}
            {other && <p className="warn small">roster의 번호와 다른 사람입니다. 이 사람의 로그인과 키는 거절됩니다.</p>}
            <div className="muted small">
              {formatDate(login.since)}부터 · 마지막 {formatDate(login.last)}
            </div>
          </>
        ) : (
          <span className="muted small">없음</span>
        )}
      </td>
      <td className="actions">
        {login && (
          <button type="button" className="ghost" disabled={busy} onClick={onForget}>
            기록 지우기
          </button>
        )}
      </td>
    </tr>
  )
}

function statusText(status: string): string {
  switch (status) {
    case 'disabled':
      return '정지됨'
    case 'reserved':
      return '예약됨(퇴사)'
    case '':
      return 'roster에 없음'
    default:
      return status
  }
}
