import { useCallback, useEffect, useState } from 'react'
import { api } from '../api'
import { formatDate } from '../lib/format'
import { Icon } from './Icon'
import type { AdminUser, IdentityRequest, IdentityView } from '../types'

/**
 * Who may sign in with a company account, and who has asked to.
 *
 * This panel exists because the alternative is an administrator typing people's
 * addresses in from memory, in advance. What the provider actually asserts —
 * which claim, which capitalisation, which of somebody's several addresses —
 * is not knowable ahead of time, and getting it wrong produces a sign-in
 * failure that looks exactly like a wrong password. So the person signs in
 * once, that identity is recorded, and the decision made here is the one a
 * human can actually make: which account is this.
 *
 * Nothing here creates an account or grants access to a file. Approving binds
 * an identity to an account that already exists in roster.yaml; whether that
 * account may sign in at all is asked of tdbsam on every single sign-in, so
 * `status: disabled` still closes this along with SMB.
 */
export function Identities({
  users,
  onError,
}: {
  /** The managed accounts, for the approval picker. */
  users: AdminUser[]
  onError: (message: string) => void
}) {
  const [view, setView] = useState<IdentityView | null>(null)
  const [busy, setBusy] = useState('')

  const load = useCallback(
    (signal?: AbortSignal) => {
      const handle = (e: unknown) => {
        if (signal?.aborted) return
        onError(e instanceof Error ? e.message : '읽을 수 없습니다.')
      }
      api.adminIdentities(signal).then(setView).catch(handle)
    },
    [onError],
  )

  useEffect(() => {
    const ac = new AbortController()
    load(ac.signal)
    return () => ac.abort()
  }, [load])

  async function act(key: string, fn: () => Promise<unknown>) {
    setBusy(key)
    try {
      await fn()
      load()
    } catch (e) {
      onError(e instanceof Error ? e.message : '변경하지 못했습니다.')
    } finally {
      setBusy('')
    }
  }

  const pinnedElsewhere = (account: string) =>
    view?.mappings.find((m) => m.account === account && m.subject)

  return (
    <section>
      <h2>
        <Icon name="team" size={18} />
        회사 계정(SSO){' '}
        <span className="muted small">
          {view ? `승인 ${view.mappings.length} · 대기 ${view.pending.length}` : ''}
        </span>
      </h2>

      {view?.warning && <p className="warn">{view.warning}</p>}
      {view?.problems.map((p) => (
        <p className="warn" key={p.account}>
          {p.account}: {problemText(p.code)}
        </p>
      ))}

      <h3>승인 대기</h3>
      {view && view.pending.length === 0 ? (
        <p className="muted small">
          대기 중인 요청이 없습니다. 아직 등록되지 않은 사람이 SSO로 로그인하면 여기에 나타납니다 —
          로그인은 되지 않고, 요청만 기록됩니다.
        </p>
      ) : (
        <div className="scroller">
          <table className="admin-table">
            <thead>
              <tr>
                <th>사람</th>
                <th>주소</th>
                <th>요청</th>
                <th>계정</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {view?.pending.map((p) => (
                <PendingRow
                  key={`${p.issuer} ${p.subject}`}
                  request={p}
                  users={users}
                  busy={busy === p.subject}
                  pinned={pinnedElsewhere}
                  onApprove={(account) =>
                    void act(p.subject, () => api.approveIdentity(account, p.issuer, p.subject))
                  }
                  onDiscard={() =>
                    void act(p.subject, () => api.discardIdentityRequest(p.issuer, p.subject))
                  }
                />
              ))}
            </tbody>
          </table>
        </div>
      )}

      <h3>승인된 매핑</h3>
      <div className="scroller">
        <table className="admin-table">
          <thead>
            <tr>
              <th>계정</th>
              <th>주소</th>
              <th>고정됨</th>
              <th>승인</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {view?.mappings.map((m) => (
              <tr key={m.account}>
                <td>{m.account}</td>
                <td>
                  {m.emails.map((e) => (
                    <div key={e}>{e}</div>
                  ))}
                </td>
                <td>
                  {/* Pinned means the provider's immutable id is on file, and it
                      is that id — not the address — that signs this person in
                      from now on. */}
                  {m.subject ? (
                    <span className="ok small">예</span>
                  ) : (
                    <span className="muted small">첫 로그인 대기</span>
                  )}
                </td>
                <td className="muted small">
                  {m.approved_by ?? '—'}
                  {m.approved_at && <div>{formatDate(m.approved_at)}</div>}
                </td>
                <td className="actions">
                  <button
                    type="button"
                    className="ghost"
                    disabled={busy === m.account}
                    onClick={() => void act(m.account, () => api.forgetIdentity(m.account))}
                  >
                    삭제
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <p className="muted small">
        매핑을 지워도 그 사람의 SMB 접근이나 비밀번호 로그인은 그대로입니다. 퇴사 처리는{' '}
        <code>roster.yaml</code>의 <code>status: disabled</code>이고, 그 한 줄이 SMB와 웹을 함께
        닫습니다.
      </p>
    </section>
  )
}


function problemText(code: string): string {
  switch (code) {
    case 'unknown':
      return 'roster에 없는 계정을 가리키고 있습니다. 지워도 됩니다 — 로그인은 이미 막혀 있습니다.'
    case 'disabled':
      return '정지된 계정입니다. 매핑은 남아 있지만 로그인은 되지 않습니다.'
    case 'reserved':
      return '퇴사자로 예약된 이름입니다. 주소가 재할당되었을 수 있으니 확인하세요.'
    default:
      return code
  }
}

function PendingRow({
  request,
  users,
  busy,
  pinned,
  onApprove,
  onDiscard,
}: {
  request: IdentityRequest
  users: AdminUser[]
  busy: boolean
  pinned: (account: string) => { subject?: string } | undefined
  onApprove: (account: string) => void
  onDiscard: () => void
}) {
  // Suggested, never pre-selected. The suggestion is right almost every time,
  // which is exactly why the one time it is wrong has to survive a click:
  // approving binds a directory identity to somebody's files.
  const suggestion = suggest(request, users)
  const [account, setAccount] = useState('')
  const chosen = account || ''
  const clash = chosen ? pinned(chosen) : undefined

  return (
    <tr>
      <td>
        {request.name ?? <span className="muted">—</span>}
        <div className="muted small">{formatDate(request.first_seen)}</div>
      </td>
      <td>
        {request.emails.map((e) => (
          <div key={e}>{e}</div>
        ))}
      </td>
      <td className="muted small">
        {request.count}회
        <div>{formatDate(request.last_seen)}</div>
      </td>
      <td>
        <select value={chosen} onChange={(e) => setAccount(e.target.value)}>
          <option value="">계정 선택…</option>
          {users.map((u) => (
            <option key={u.name} value={u.name}>
              {u.name}
              {u.full_name ? ` (${u.full_name})` : ''}
              {suggestion === u.name ? ' — 추천' : ''}
            </option>
          ))}
        </select>
        {/* The one case worth stopping for: this account already answers to a
            different directory object. Usually that means the address was
            reassigned after somebody left. */}
        {clash && <p className="warn small">이 계정에는 이미 다른 신원이 고정되어 있습니다.</p>}
      </td>
      <td className="actions">
        <button type="button" disabled={busy || !chosen} onClick={() => onApprove(chosen)}>
          승인
        </button>
        <button type="button" className="ghost" disabled={busy} onClick={onDiscard}>
          무시
        </button>
      </td>
    </tr>
  )
}

/**
 * Guesses which account a request belongs to, by local part.
 *
 * A hint for the eye and nothing more — it is offered in the list, never
 * chosen. The guess is right whenever the account name and the address agree,
 * which is most of the time and is precisely why it must not be automatic.
 */
function suggest(request: IdentityRequest, users: AdminUser[]): string | undefined {
  const locals = request.emails.map((e) => e.split('@')[0]?.toLowerCase())
  return users.find((u) => locals.includes(u.name.toLowerCase()))?.name
}
