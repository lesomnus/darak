import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '../api'
import { formatDate, formatShareUntil, formatSize } from '../lib/format'
import { useNotice } from '../lib/useNotice'
import { Icon } from './Icon'
import { UserKeysDialog } from './KeysDialog'
import { Identities } from './Identities'
import { LivePanel } from './LivePanel'
import { LiveProgressCard, useLiveProgress } from './LiveProgress'
import type {
  ActivityEvent,
  ActivityReport,
  AdminUser,
  DiskReport,
  DriftReport,
  Inventory,
  TeamChange,
  TeamsView,
  Grant,
  LiveDiff,
  Share,
  TeamView,
} from '../types'

/**
 * The operator page.
 *
 * What it can do is bounded by something outside the interface: roster.yaml is
 * a version-controlled, read-only input, and its git history is the record of
 * which uid was given to whom. So creating or removing an account is an edit to
 * that file and a restart — there is no button here for it, and its absence is
 * stated on the page rather than left to be discovered.
 *
 * What is here is the reversible half: suspending an SMB account and resetting
 * an SMB password, both of which live in tdbsam and leave the ledger untouched.
 * Either also closes the web sessions the account has open.
 */
export function Admin({
  me,
  isAdmin,
  sso,
  keys,
  onError,
}: {
  me: string
  /** Whether to fetch the administrator panels at all. A team owner is not an
   *  administrator and would get 404 from every one of them. */
  isAdmin: boolean
  /** Whether a sign-on provider is configured. Without one the identity panel
   *  has nothing to show and its routes answer 404. */
  sso: boolean
  /** Whether people have keys for scripts here. */
  keys: boolean
  onError: (message: string) => void
}) {
  const [inv, setInv] = useState<Inventory | null>(null)
  const [disk, setDisk] = useState<DiskReport | null>(null)
  const [drift, setDrift] = useState<DriftReport | null>(null)
  const [teams, setTeams] = useState<TeamsView | null>(null)
  const [busy, setBusy] = useState('')
  const [resetting, setResetting] = useState<string | null>(null)
  const [keysOf, setKeysOf] = useState<string | null>(null)

  const load = useCallback(
    (signal?: AbortSignal) => {
      // Independent panels: one backend being down should cost that panel, not
      // the page. An operator opens this when something is wrong.
      //
      // The teams panel is fetched for everyone; the rest only for an
      // administrator, because an owner gets 404 from them by design and an
      // error toast for each would be the page's first impression.
      api.teams(signal).then(setTeams).catch(handle)
      if (isAdmin) {
        api.adminUsers(signal).then(setInv).catch(handle)
        api.adminDisk(signal).then(setDisk).catch(handle)
        api.adminAudit(signal).then(setDrift).catch(handle)
      }

      function handle(e: unknown) {
        if (signal?.aborted) return
        onError(e instanceof Error ? e.message : '읽을 수 없습니다.')
      }
    },
    [onError, isAdmin],
  )

  useEffect(() => {
    const ac = new AbortController()
    load(ac.signal)
    return () => ac.abort()
  }, [load])

  async function setSmb(user: string, enabled: boolean) {
    setBusy(user)
    try {
      await api.adminSetSmb(user, enabled)
      load()
    } catch (e) {
      // Not reloaded: an account can be locked and its sessions still be open,
      // and the same button, still saying what it did, is the retry.
      onError(e instanceof Error ? e.message : '변경하지 못했습니다.')
    } finally {
      setBusy('')
    }
  }

  return (
    <main className="admin">
      <Capacity disk={disk} />
      <Drift drift={drift} />

      <Teams view={teams} isAdmin={isAdmin} onChanged={() => load()} onError={onError} />

      {isAdmin && <LivePanel users={inv?.users.map((u) => u.name) ?? []} me={me} onError={onError} />}

      {isAdmin && <Activity onError={onError} />}

      {isAdmin && (
      <section>
        <h2>
          <Icon name="team" size={18} />
          사용자 <span className="muted small">{inv ? `${inv.users.length}명` : ''}</span>
        </h2>
        {inv?.source === 'nss' && (
          <p className="muted small">
            이 배포는 usersync로 계정을 관리하지 않습니다. 목록은 시스템 이름 서비스에서 읽었으며,
            디렉터리 서비스가 제공하는 계정은 빠져 있을 수 있습니다(winbind는 기본적으로 열거에
            응답하지 않습니다).
          </p>
        )}
        {inv?.warnings?.map((w) => (
          <p className="warn" key={w}>
            {w}
          </p>
        ))}
        {/* The table scrolls sideways on a phone; the page does not. */}
        <div className="scroller">
          <table className="admin-table">
            <thead>
              <tr>
                <th>이름</th>
                <th className="num">uid</th>
                <th>팀</th>
                <th className="num">사용량</th>
                <th>SMB</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {inv?.users.map((u) => (
                <UserRow
                  key={u.name}
                  user={u}
                  self={u.name === me}
                  busy={busy === u.name}
                  onToggle={(enabled) => void setSmb(u.name, enabled)}
                  onReset={() => setResetting(u.name)}
                  onKeys={keys ? () => setKeysOf(u.name) : undefined}
                  onError={onError}
                />
              ))}
            </tbody>
          </table>
        </div>
        <p className="muted small">
          계정 생성·삭제와 uid는 여기서 하지 않습니다. <code>roster.yaml</code>을 고치고 커밋한 뒤
          재시작하면 반영됩니다 — 누구에게 어떤 uid를 줬는지의 기록이 곧 그 파일의 git 이력입니다.
          팀 소속은 위에서 바로 바꿀 수 있고, 그 편집도 같은 파일에 한 줄로 남습니다.
        </p>
      </section>
      )}


      {isAdmin && sso && <Identities onError={onError} />}

      {keysOf && <UserKeysDialog user={keysOf} onClose={() => setKeysOf(null)} />}
      {resetting && (
        <PasswordDialog
          user={resetting}
          onClose={() => setResetting(null)}
          onError={onError}
        />
      )}
    </main>
  )
}

function UserRow({
  user,
  self,
  busy,
  onToggle,
  onReset,
  onKeys,
  onError,
}: {
  user: AdminUser
  self: boolean
  busy: boolean
  onToggle: (enabled: boolean) => void
  onReset: () => void
  /** Absent where there are no keys to see. */
  onKeys?: () => void
  onError: (message: string) => void
}) {
  return (
    <tr>
      <td>
        {user.name}
        {user.full_name && <span className="muted small"> {user.full_name}</span>}
      </td>
      <td className="num muted">{user.uid}</td>
      <td>{user.groups.length ? user.groups.join(', ') : <span className="muted">—</span>}</td>
      <td className="num">
        {user.usage_bytes === undefined ? (
          <span className="muted">—</span>
        ) : (
          formatSize(user.usage_bytes) || '0 B'
        )}
      </td>
      <td>
        <SmbState smb={user.smb} />
      </td>
      <td className="actions">
        {user.smb && (
          <button
            type="button"
            className="ghost"
            disabled={busy || (self && user.smb.enabled)}
            title={
              !user.smb.enabled
                ? undefined
                : self
                  ? '자기 계정은 잠글 수 없습니다'
                  : 'SMB와 웹 로그인을 막고, 열려 있던 웹 로그인도 모두 닫습니다'
            }
            onClick={() => onToggle(!user.smb!.enabled)}
          >
            {user.smb.enabled ? '잠금' : '해제'}
          </button>
        )}
        <InitialPassword user={user.name} onError={onError} />
        <button type="button" className="ghost" disabled={busy} onClick={onReset}>
          재설정
        </button>
        {onKeys && (
          <button type="button" className="ghost" onClick={onKeys}>
            토큰
          </button>
        )}
      </td>
    </tr>
  )
}

/**
 * Reveals the seed-derived initial password, so onboarding somebody does not
 * mean a shell on the node.
 *
 * Two things this is careful about.
 *
 * It is fetched ON DEMAND, one user at a time, rather than being a column.
 * A table that renders everybody's credential is one screenshot away from
 * being a credential dump, and the server logs each reveal by name — which is
 * only meaningful if a reveal is an act rather than a page load.
 *
 * And it can come back empty. usersync recomputes the same value forever and
 * has no idea whether the person has since changed theirs, so the server
 * verifies it first and says nothing rather than something false. That case is
 * not an error; it is the normal state of anybody who followed the advice to
 * change their password.
 */
function InitialPassword({ user, onError }: { user: string; onError: (m: string) => void }) {
  const [state, setState] = useState<'idle' | 'loading' | 'shown' | 'changed'>('idle')
  const [value, setValue] = useState('')

  async function reveal() {
    setState('loading')
    try {
      const res = await api.adminInitialPassword(user)
      if (res.still_initial && res.password) {
        setValue(res.password)
        setState('shown')
      } else {
        setState('changed')
      }
    } catch (e) {
      setState('idle')
      onError(e instanceof Error ? e.message : '읽지 못했습니다.')
    }
  }

  if (state === 'shown') {
    return (
      <span className="initial-pw">
        <code>{value}</code>
        <button
          type="button"
          className="icon"
          title="복사"
          onClick={() => void navigator.clipboard?.writeText(value)}
        >
          <Icon name="copy" size={16} />
        </button>
        <button type="button" className="icon" title="숨기기" onClick={() => setState('idle')}>
          <Icon name="close" size={16} />
        </button>
      </span>
    )
  }
  if (state === 'changed') {
    return (
      <span className="muted small" title="본인이 바꿨습니다. 지금 비밀번호는 아무도 볼 수 없습니다 — 재설정만 가능합니다.">
        변경됨
      </span>
    )
  }
  return (
    <button
      type="button"
      className="ghost"
      disabled={state === 'loading'}
      onClick={() => void reveal()}
    >
      {state === 'loading' ? '확인 중…' : '초기 비밀번호'}
    </button>
  )
}

/**
 * Three states, not two. "Samba could not be asked" must not render as
 * "disabled" — that would show a whole column of locked-out users and send
 * someone to fix an outage that is really a missing pdbedit.
 */
function SmbState({ smb }: { smb?: { enabled: boolean } }) {
  if (!smb) return <span className="muted" title="Samba에 물어보지 못했습니다">확인 불가</span>
  return smb.enabled ? (
    <span className="ok">사용</span>
  ) : (
    <span className="warn-text">잠김</span>
  )
}

function Capacity({ disk }: { disk: DiskReport | null }) {
  if (!disk) return null
  const { capacity: c, usage } = disk
  const used = c.total_bytes ? c.used_bytes / c.total_bytes : 0
  const inodesUsed = c.total_inodes ? 1 - c.free_inodes / c.total_inodes : 0

  return (
    <section>
      <h2>
        <Icon name="disk" size={18} />
        저장 공간
      </h2>
      <div className="meter" role="img" aria-label={`${Math.round(used * 100)}% 사용 중`}>
        <div className={barClass(used)} style={{ width: `${Math.min(used, 1) * 100}%` }} />
      </div>
      <p>
        <strong>{formatSize(c.free_bytes)}</strong> 남음
        <span className="muted small">
          {' '}
          / 전체 {formatSize(c.total_bytes)} · {c.path}
        </span>
      </p>
      {/* Running out of inodes fails writes while df still shows free space,
          so it gets its own line rather than being folded into the bar. */}
      {inodesUsed > 0.8 && (
        <p className="warn">
          inode {Math.round(inodesUsed * 100)}% 사용 — 공간이 남아 있어도 쓰기가 실패할 수
          있습니다.
        </p>
      )}
      <p className="muted small">
        사용량 집계: {usage.source === 'zfs' ? 'ZFS(스냅샷 포함)' : usage.source === 'du' ? '디렉터리 순회' : '아직 없음'}
        {usage.measured_at && !usage.measured_at.startsWith('0001') && ` · ${formatDate(usage.measured_at)}`}
        {usage.error && ` · 마지막 측정 실패: ${usage.error}`}
      </p>
    </section>
  )
}

function barClass(ratio: number): string {
  if (ratio >= 0.95) return 'fill danger'
  if (ratio >= 0.85) return 'fill warn-fill'
  return 'fill'
}

/**
 * The roster/system comparison. Once a directory service owns the accounts
 * (`mode: audit`), this is the only thing still checking that a name resolves
 * to the number the roster reserved for it.
 */
function Drift({ drift }: { drift: DriftReport | null }) {
  if (!drift) return null

  // Nothing to compare against is not a problem to report. Showing a failed
  // exec here told the operator something was broken when the deployment
  // simply does not manage accounts this way.
  if (!drift.available) return null

  if (drift.ok) {
    return (
      <section>
        <h2>
          <Icon name="check" size={18} />
          선언 대조
        </h2>
        <p className="ok">roster.yaml과 실제 시스템이 일치합니다.</p>
      </section>
    )
  }
  return (
    <section>
      <h2>
        <Icon name="shield" size={18} />
        선언 대조
      </h2>
      {drift.error && (
        <p className="warn">
          usersync가 대조에 실패했습니다. roster와 시스템이 어긋났는지 알 수 없는 상태입니다.
          <br />
          <code className="small">{drift.error}</code>
        </p>
      )}
      <ul className="findings">
        {drift.findings.map((f, i) => (
          <li key={`${f.kind}-${f.name}-${i}`}>
            <code>{f.name}</code> <span className="muted small">{f.kind}</span> — {explainDrift(f.code)}
            {f.want !== undefined && <span className="muted small"> (선언 {f.want}</span>}
            {f.got !== undefined && <span className="muted small">, 실제 {f.got}</span>}
            {f.want !== undefined && <span className="muted small">)</span>}
          </li>
        ))}
      </ul>
    </section>
  )
}

function explainDrift(code: string): string {
  switch (code) {
    case 'missing':
      return '선언돼 있는데 시스템에 없습니다'
    case 'id_mismatch':
      return '이름이 선언과 다른 번호로 해석됩니다'
    case 'tombstone_live':
      return '예약(reserved)인데 실제 계정이 살아 있습니다'
    case 'undeclared':
      return '관리 대역 안인데 roster에 없습니다'
    case 'collision':
      return '두 이름이 같은 번호를 씁니다'
    default:
      return code
  }
}

const changeKey = (team: string, user: string) => `${team} ${user}`

/**
 * The shares a team is on either end of. Read-only: a share is declared in the
 * roster, because it is made as a mount when the server starts, and ending it
 * is removing the line there — so the panel says what is in force and when it
 * ends, and leaves the change to whoever edits the roster.
 */
function TeamShares({ team, shares }: { team: string; shares: Share[] }) {
  return (
    <div className="team-shares">
      <p className="muted small">같이 쓰는 폴더</p>
      <ul className="small">
        {shares.map((s) => {
          const giving = s.team === team
          const until = s.until ? formatShareUntil(s.until) : ''
          return (
            <li key={`${s.team}/${s.path}>${s.to}`} data-expired={s.expired || undefined}>
              {giving ? (
                <>
                  <code>{s.path}</code> → <strong>{s.to}</strong>
                  <span className="muted"> ({s.to}/{s.at})</span>
                </>
              ) : (
                <>
                  <strong>{s.team}</strong>/<code>{s.path}</code> → <code>{s.at}</code>
                </>
              )}
              {s.expired ? (
                <span className="muted"> · {until} 만료됨 — roster에서 지워도 됩니다</span>
              ) : (
                until && <span className="muted"> · {until}까지</span>
              )}
            </li>
          )
        })}
      </ul>
    </div>
  )
}

/**
 * Team membership, staged and applied together.
 *
 * Driven by /api/teams, which returns only the teams the caller may change --
 * all of them for an admin, theirs for an owner, none for anyone else. That is
 * also why it does not read the inventory: an owner is not an administrator and
 * cannot fetch it.
 *
 * Changes are collected in the page and confirmed together, as one write of the
 * live layer; the card then follows each pod applying it. Every name says
 * where it comes from: the roster in git, or the live layer. A member git
 * declared can be taken out here too — that is a revocation, shown struck
 * through with a way back, and it stays until it is lifted or git agrees. The
 * controls being drawn is a rendering decision; the server re-checks every
 * change, so a browser that lies to itself gains nothing.
 */
function Teams({
  view,
  isAdmin,
  onChanged,
  onError,
}: {
  view: TeamsView | null
  isAdmin: boolean
  onChanged: () => void
  onError: (message: string) => void
}) {
  // Staged edits, keyed by team+user, each the DESIRED membership. Only entries
  // that differ from what the server returned are kept, so toggling back to the
  // original state drops the entry and a no-op apply is impossible to submit.
  const [pending, setPending] = useState<Record<string, boolean>>({})
  const [applying, setApplying] = useState(false)
  const { progress, follow } = useLiveProgress(onChanged)

  if (!view?.teams.length) return null

  const isMember = (g: TeamView, user: string) => {
    const k = changeKey(g.name, user)
    return k in pending ? pending[k] : g.members.includes(user)
  }

  // Toggle towards `member`. Landing back on the original state removes the entry
  // rather than storing a no-op.
  const toggle = (team: string, user: string, member: boolean, original: boolean) => {
    setPending((prev) => {
      const next = { ...prev }
      const k = changeKey(team, user)
      if (member === original) delete next[k]
      else next[k] = member
      return next
    })
  }

  const changes: TeamChange[] = Object.entries(pending).map(([k, member]) => {
    const sep = k.indexOf(' ')
    return { team: k.slice(0, sep), user: k.slice(sep + 1), member }
  })

  const discard = () => setPending({})

  async function apply() {
    setApplying(true)
    try {
      const { generation } = await api.applyTeamChanges(changes)
      setPending({})
      follow(generation)
      onChanged()
    } catch (e) {
      onError(e instanceof Error ? e.message : '적용하지 못했습니다.')
    } finally {
      setApplying(false)
    }
  }

  // Owners and readers are changed one at a time and at once: they are rarer,
  // administrators' only, and a reader revocation is the kind of thing done in
  // a hurry.
  async function grant(g: Grant) {
    try {
      const { generation } = await api.teamGrants([g])
      follow(generation)
      onChanged()
    } catch (e) {
      onError(e instanceof Error ? e.message : '변경하지 못했습니다.')
    }
  }

  return (
    <section>
      <h2>
        <Icon name="team" size={18} />팀
      </h2>
      {view.teams.map((g) => {
        const revoked = g.live?.members.removed ?? []
        const added = g.live?.members.added ?? []
        const outside = view.users.filter((u) => !isMember(g, u) && !revoked.includes(u))
        // Everyone who is a member now, is staged either way, or was revoked
        // from git — so a removal shows struck-through with a way back rather
        // than vanishing.
        const shown = view.users.filter(
          (u) => g.members.includes(u) || isMember(g, u) || revoked.includes(u),
        )
        shown.sort()
        return (
          <div className="team" key={g.name}>
            <h3>
              {g.name}
              <span className="muted small"> gid {g.gid}</span>
              {g.description && <span className="muted small"> · {g.description}</span>}
            </h3>
            <GrantList
              label="관리자"
              names={g.owners}
              diff={g.live?.owners}
              candidates={isAdmin ? view.users : undefined}
              onSet={(name, on) => void grant({ team: g.name, field: 'owners', name, on })}
            />
            <GrantList
              label="읽기 그룹"
              names={g.readers ?? []}
              diff={g.live?.readers}
              candidates={isAdmin ? view.teams.map((t) => t.name).filter((t) => t !== g.name) : undefined}
              onSet={(name, on) => void grant({ team: g.name, field: 'readers', name, on })}
            />
            {g.all ? (
              <p className="muted small">모든 사용자(또는 한 프로필의 모든 사용자)가 자동으로 속하는 그룹입니다.</p>
            ) : (
              <ul className="members">
                {shown.length === 0 && <li className="muted">비어 있음</li>}
                {shown.map((m) => {
                  const original = g.members.includes(m)
                  const member = isMember(g, m)
                  const staged = member !== original
                  const isRevoked = revoked.includes(m) && !member
                  const origin = added.includes(m) ? 'live' : 'git'
                  return (
                    <li
                      key={m}
                      data-staged={staged ? (member ? 'add' : 'remove') : undefined}
                      data-revoked={isRevoked || undefined}
                    >
                      <span className={(staged && !member) || isRevoked ? 'struck' : undefined}>{m}</span>
                      <OriginBadge origin={isRevoked ? 'revoked' : origin} />
                      <button
                        type="button"
                        className="ghost tiny"
                        title={
                          isRevoked
                            ? `${m}의 회수를 풀어 git 선언대로 되돌리기`
                            : member
                              ? `${m}을(를) ${g.name}에서 제외`
                              : `${m} 제외 되돌리기`
                        }
                        onClick={() => toggle(g.name, m, !member, original)}
                      >
                        {isRevoked ? '복구' : member ? '제외' : '되돌리기'}
                      </button>
                    </li>
                  )
                })}
              </ul>
            )}
            {!g.all && outside.length > 0 && (
              <AddMember
                team={g.name}
                candidates={outside}
                onAdd={(user) => toggle(g.name, user, true, g.members.includes(user))}
              />
            )}
            {g.shares && g.shares.length > 0 && <TeamShares team={g.name} shares={g.shares} />}
          </div>
        )
      })}

      {changes.length > 0 && (
        <div className="team-apply">
          <p className="small">
            <strong>{changes.length}건</strong>의 변경이 대기 중입니다.
          </p>
          <div className="actions">
            <button type="button" onClick={() => void apply()} disabled={applying}>
              적용
            </button>
            <button type="button" className="ghost" onClick={discard} disabled={applying}>
              취소
            </button>
          </div>
        </div>
      )}

      {progress && <LiveProgressCard progress={progress} />}

      <p className="muted small">
        여기서 바꾼 권한은 roster(git) 위에 덮어쓰는 <strong>live 레이어</strong>에 기록되고 몇
        초 안에 웹과 SMB 모두에 반영됩니다. <span className="origin" data-origin="git">git</span>은{' '}
        <code>roster.yaml</code>에 선언된 것, <span className="origin" data-origin="live">live</span>는
        여기서 더한 것입니다. git에 있는 사람도 제외할 수 있고(회수), 복구하면 git 선언대로
        돌아갑니다. 계정 생성과 uid는 roster에서만 합니다.
      </p>
    </section>
  )
}

function AddMember({
  team,
  candidates,
  onAdd,
}: {
  team: string
  candidates: string[]
  onAdd: (user: string) => void
}) {
  const [pick, setPick] = useState('')
  return (
    <form
      className="add-member"
      onSubmit={(e) => {
        e.preventDefault()
        if (pick) onAdd(pick)
        setPick('')
      }}
    >
      <select value={pick} onChange={(e) => setPick(e.target.value)} aria-label={`${team}에 추가`}>
        <option value="">추가할 사람…</option>
        {candidates.map((c) => (
          <option key={c} value={c}>
            {c}
          </option>
        ))}
      </select>
      <button type="submit" className="ghost tiny" disabled={!pick}>
        추가
      </button>
    </form>
  )
}

/**
 * Setting a password, not showing one.
 *
 * The value is typed here and sent once; nothing stores it and nothing reads it
 * back. On the server it travels on stdin so it never reaches an argv, which
 * anyone who can list processes could read.
 */
function PasswordDialog({
  user,
  onClose,
  onError: onPageError,
}: {
  user: string
  onClose: () => void
  onError: (message: string) => void
}) {
  const [notice, onError] = useNotice(onPageError, { stays: true })
  const inputRef = useRef<HTMLInputElement>(null)
  const [value, setValue] = useState('')
  const [busy, setBusy] = useState(false)
  const [done, setDone] = useState(false)

  async function submit(e: React.FormEvent) {
    e.preventDefault()
    setBusy(true)
    onError('')
    try {
      await api.adminSetPassword(user, value)
      setDone(true)
    } catch (err) {
      onError(err instanceof Error ? err.message : '변경하지 못했습니다.')
      // The button lost the focus by being disabled.
      inputRef.current?.focus()
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="backdrop" onClick={onClose}>
      <form className="dialog" onClick={(e) => e.stopPropagation()} onSubmit={(e) => void submit(e)}>
        <h3>{user} SMB 비밀번호 재설정</h3>
        {done ? (
          <>
            <p>변경했습니다. 이 값을 본인에게 직접 전달하세요 — 다시 볼 수 없습니다.</p>
            <div className="dialog-actions">
              <button type="button" onClick={onClose}>
                닫기
              </button>
            </div>
          </>
        ) : (
          <>
            <p className="muted small">
              유닉스 로그인 비밀번호가 아니라 SMB 비밀번호입니다. 사용자는 이후 직접 바꿀 수
              있습니다. 바꾸면 이 계정으로 열려 있던 웹 로그인은 지금 이 화면을 빼고 모두 닫힙니다.
            </p>
            <input
              ref={inputRef}
              type="password"
              autoFocus
              autoComplete="new-password"
              value={value}
              onChange={(e) => {
                setValue(e.target.value)
                onError('')
              }}
              placeholder="새 비밀번호"
            />
            {notice && (
              <p className="error small" role="alert">
                {notice}
              </p>
            )}
            <div className="dialog-actions">
              <button type="button" className="ghost" onClick={onClose}>
                취소
              </button>
              <button type="submit" disabled={busy || value.length === 0}>
                변경
              </button>
            </div>
          </>
        )}
      </form>
    </div>
  )
}

/**
 * Who changed what.
 *
 * Two sources, and the column says which: SMB (including a mounted share — a
 * cifs mount is still SMB underneath) and the web interface. Worth showing,
 * because "it wasn't me, I only use the web page" is a real thing people say
 * and the two paths are separately explainable.
 *
 * The window is rolling. Permanent retention is a backup's job, and the store
 * is dated JSONL files precisely so that copying the directory is the whole of
 * it — the page says so rather than implying it remembers everything.
 */
function Activity({ onError }: { onError: (message: string) => void }) {
  const [report, setReport] = useState<ActivityReport | null>(null)
  const [filter, setFilter] = useState<{ user: string; path: string; action: string }>({
    user: '',
    path: '',
    action: '',
  })
  const [loading, setLoading] = useState(false)

  const load = useCallback(
    (f: typeof filter, signal?: AbortSignal) => {
      setLoading(true)
      api
        .adminActivity({ ...f, days: 30 }, signal)
        .then(setReport)
        .catch((e) => {
          if (signal?.aborted) return
          onError(e instanceof Error ? e.message : '읽을 수 없습니다.')
        })
        .finally(() => setLoading(false))
    },
    [onError],
  )

  useEffect(() => {
    const ac = new AbortController()
    load(filter, ac.signal)
    return () => ac.abort()
    // Refetch on filter changes only; `load` is stable.
  }, [load, filter])

  if (report && !report.enabled) {
    return (
      <section>
        <h2>활동</h2>
        <p className="muted small">
          기록이 꺼져 있습니다(<code>-activity</code>가 비어 있음).
        </p>
      </section>
    )
  }

  return (
    <section>
      <h2>
        <Icon name="clock" size={18} />
        활동 <span className="muted small">최근 30일</span>
      </h2>

      <div className="filters">
        <input
          placeholder="사용자"
          value={filter.user}
          onChange={(e) => setFilter({ ...filter, user: e.target.value })}
        />
        <input
          placeholder="경로 일부"
          value={filter.path}
          onChange={(e) => setFilter({ ...filter, path: e.target.value })}
        />
        <select
          value={filter.action}
          onChange={(e) => setFilter({ ...filter, action: e.target.value })}
          aria-label="동작"
        >
          <option value="">전체</option>
          <option value="delete">삭제</option>
          <option value="rename">이름변경</option>
          <option value="create">생성</option>
          <option value="write">쓰기</option>
          <option value="mkdir">폴더 생성</option>
        </select>
      </div>

      {report && report.events.length === 0 && (
        <p className="muted small">{loading ? '읽는 중…' : '해당하는 기록이 없습니다.'}</p>
      )}

      {report && report.events.length > 0 && (
        <div className="scroller">
          <table className="admin-table">
            <thead>
              <tr>
                <th>시각</th>
                <th>사용자</th>
                <th>동작</th>
                <th>경로</th>
                <th>경로(from)</th>
              </tr>
            </thead>
            <tbody>
              {report.events.map((e, i) => (
                <tr key={`${e.at}-${e.path}-${i}`}>
                  <td className="muted small nowrap">{formatDate(e.at)}</td>
                  <td>
                    {e.user}
                    <span className="muted small" title={e.from ? `from ${e.from}` : e.app ? `app ${e.app}` : e.key ? `key ${e.key}` : undefined}>
                      {' '}
                      {e.source === 'smb' ? 'SMB' : e.app ? `앱 · ${e.app}` : e.key ? '웹 · 키' : '웹'}
                    </span>
                  </td>
                  <td>
                    <span className={actionClass(e.action)}>{actionLabel(e.action)}</span>
                  </td>
                  <td className="path">{e.to ?? e.path}</td>
                  <td className="path muted small">{e.to ? e.path : ''}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <p className="muted small">
        보관 기간이 지난 기록은 지워집니다. 영구 보관이 필요하면 서버의 활동 디렉터리를 백업하세요 —
        날짜별 JSONL 파일이라 복사만 하면 됩니다.
      </p>
    </section>
  )
}

function actionLabel(a: ActivityEvent['action']): string {
  switch (a) {
    case 'delete':
      return '삭제'
    case 'rename':
      return '이름변경'
    case 'create':
      return '생성'
    case 'write':
      return '쓰기'
    case 'mkdir':
      return '폴더 생성'
  }
}

/** Deletion and rename are the ones people come here looking for. */
function actionClass(a: ActivityEvent['action']): string {
  if (a === 'delete') return 'warn-text'
  if (a === 'rename') return 'muted'
  return ''
}

/** Where a name comes from: the git roster, the live layer, or revoked by it. */
function OriginBadge({ origin }: { origin: 'git' | 'live' | 'revoked' }) {
  const label = origin === 'revoked' ? '회수됨' : origin
  const title =
    origin === 'git'
      ? 'roster.yaml(git)에 선언됨'
      : origin === 'live'
        ? '웹에서 더함 (live 레이어)'
        : 'git에는 있지만 live 레이어에서 회수됨'
  return (
    <span className="origin" data-origin={origin} title={title}>
      {label}
    </span>
  )
}

/**
 * Owners or readers of one team: each name with where it comes from, and —
 * for an administrator — a way to revoke it, restore a revoked one, or add one.
 */
function GrantList({
  label,
  names,
  diff,
  candidates,
  onSet,
}: {
  label: string
  names: string[]
  diff?: LiveDiff
  /** Absent: shown, not editable. */
  candidates?: string[]
  onSet: (name: string, on: boolean) => void
}) {
  const [pick, setPick] = useState('')
  const revoked = diff?.removed ?? []
  const added = diff?.added ?? []
  if (names.length === 0 && revoked.length === 0 && !candidates) return null
  const addable = (candidates ?? []).filter((c) => !names.includes(c) && !revoked.includes(c))
  return (
    <div className="grant-list small">
      <span className="muted">{label}:</span>
      {names.length === 0 && revoked.length === 0 && <span className="muted"> 없음</span>}
      {names.map((n) => (
        <span key={n} className="grant">
          {n}
          <OriginBadge origin={added.includes(n) ? 'live' : 'git'} />
          {candidates && (
            <button type="button" className="ghost tiny" title={`${n} 회수`} onClick={() => onSet(n, false)}>
              ×
            </button>
          )}
        </span>
      ))}
      {revoked.map((n) => (
        <span key={n} className="grant" data-revoked>
          <span className="struck">{n}</span>
          <OriginBadge origin="revoked" />
          {candidates && (
            <button type="button" className="ghost tiny" onClick={() => onSet(n, true)}>
              복구
            </button>
          )}
        </span>
      ))}
      {candidates && addable.length > 0 && (
        <form
          className="inline-add"
          onSubmit={(e) => {
            e.preventDefault()
            if (pick) onSet(pick, true)
            setPick('')
          }}
        >
          <select value={pick} onChange={(e) => setPick(e.target.value)} aria-label={`${label} 추가`}>
            <option value="">추가…</option>
            {addable.map((c) => (
              <option key={c} value={c}>
                {c}
              </option>
            ))}
          </select>
          <button type="submit" className="ghost tiny" disabled={!pick}>
            추가
          </button>
        </form>
      )}
    </div>
  )
}
