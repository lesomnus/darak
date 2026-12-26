import {
  ApiError,
  type AccessKeys,
  type ActivityReport,
  type AdminWhoami,
  type AskedKey,
  type Branding,
  type DiskReport,
  type DriftReport,
  type Grant,
  type LiveState,
  type IdentityJournalEntry,
  type IdentityView,
  type Inventory,
  type Listing,
  type Me,
  type PublicFolder,
  type SSONotice,
  type SearchDone,
  type SearchHit,
  type TeamChange,
  type TeamsView,
  type TeamWhoami,
  type ShareLink,
} from './types.ts'

/**
 * Builds a URL for a path inside the served tree.
 *
 * Each segment is encoded separately so a slash keeps its meaning as a
 * separator. Nothing here normalises the path: what it means is decided by
 * openat2 in the helper, with the requesting user's credentials, and a second
 * opinion formed in the browser could only ever disagree with it.
 */
export function filesUrl(path: string): string {
  return '/api/files/' + path.split('/').map(encodeURIComponent).join('/')
}

function modeUrl(path: string): string {
  return '/api/mode/' + path.split('/').map(encodeURIComponent).join('/')
}

function dirsUrl(path: string): string {
  return '/api/dirs/' + path.split('/').map(encodeURIComponent).join('/')
}

function renameUrl(path: string): string {
  return '/api/rename/' + path.split('/').map(encodeURIComponent).join('/')
}

function moveUrl(path: string): string {
  return '/api/move/' + path.split('/').map(encodeURIComponent).join('/')
}

/** What a 503 means, also said on the page that stands in for the sign-in. */
export const SESSION_UNCHECKED = '지금 로그인을 확인할 수 없습니다. 관리자에게 알려주세요.'

/**
 * Turns the server's answer into something a person can act on.
 *
 * The server passes the kernel's verdict through untranslated, which is right:
 * it is the authority. Naming what each verdict means for the person reading it
 * is this layer's job.
 */
function explain(status: number, fallback: string): string {
  switch (status) {
    case 401:
      return '로그인이 필요합니다.'
    case 403:
      return '권한이 없습니다. 다른 사람의 폴더이거나, 소속되지 않은 팀입니다.'
    case 404:
      return '찾을 수 없습니다. 이미 지워졌거나 이름이 바뀌었을 수 있습니다.'
    case 409:
      return '같은 이름이 이미 있습니다.'
    case 412:
      return '다른 곳에서 바뀐 파일입니다.'
    case 413:
      return '파일이 너무 큽니다.'
    case 507:
      return '저장 공간이 부족합니다.'
    case 503:
      return SESSION_UNCHECKED
    default:
      return fallback
  }
}

/** Codes that mean the same whatever was asked, so that no caller has to know
 *  them. */
const SAID: Record<string, string | undefined> = {
  'cross-origin':
    '다른 사이트에서 보낸 요청이라 처리하지 않았습니다. 이 주소를 직접 연 화면에서 다시 시도하세요.',
}

/** The message a failed response carries, or the status explained. */
function errorOf(status: number, body: string): ApiError {
  let detail = `요청이 실패했습니다 (${status})`
  let code = ''
  try {
    const parsed = JSON.parse(body) as { error?: string; code?: string }
    if (parsed.error) detail = parsed.error
    if (parsed.code) code = parsed.code
  } catch {
    // Not JSON; the status is all there is.
  }
  // With a code, the caller has words for it and the server's sentence is the
  // fallback: what a status means for a file is not what it means here.
  return new ApiError(status, SAID[code] ?? (code ? detail : explain(status, detail)), code)
}

/**
 * PUTs one file, reporting bytes sent as they go.
 *
 * XMLHttpRequest rather than fetch(): fetch has no upload progress, and a
 * multi-gigabyte upload with a bar that only moves when a whole file finishes
 * reads as a hung page. Aborting the signal aborts the request, and the server
 * discards the partial write (the write protocol only publishes on success).
 */
export function uploadFile(
  path: string,
  file: Blob,
  onProgress: (sent: number) => void,
  signal?: AbortSignal,
): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(new DOMException('aborted', 'AbortError'))
      return
    }
    const xhr = new XMLHttpRequest()
    xhr.open('PUT', filesUrl(path))
    xhr.upload.onprogress = (e) => onProgress(e.loaded)
    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 300) {
        onProgress(file.size)
        resolve()
      } else {
        reject(errorOf(xhr.status, xhr.responseText))
      }
    }
    xhr.onerror = () => reject(new ApiError(0, '연결이 끊겼습니다.'))
    xhr.onabort = () => reject(new DOMException('aborted', 'AbortError'))
    const abort = () => xhr.abort()
    signal?.addEventListener('abort', abort, { once: true })
    xhr.onloadend = () => signal?.removeEventListener('abort', abort)
    xhr.send(file)
  })
}

interface RequestOptions {
  method?: string
  body?: unknown
  ifMatch?: string
  signal?: AbortSignal
}

/** Sends a request and answers its response, or throws what a refusal says. */
async function send(url: string, opts: RequestOptions): Promise<Response> {
  const headers: Record<string, string> = {}
  const init: RequestInit = { method: opts.method ?? 'GET', headers, signal: opts.signal }
  if (opts.ifMatch !== undefined) headers['If-Match'] = opts.ifMatch
  if (opts.body instanceof Blob) {
    init.body = opts.body
  } else if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json'
    init.body = JSON.stringify(opts.body)
  }

  const res = await fetch(url, init)
  if (!res.ok) throw errorOf(res.status, await res.text().catch(() => ''))
  return res
}

async function request<T>(url: string, opts: RequestOptions = {}): Promise<T> {
  const res = await send(url, opts)
  if (res.status === 204) return undefined as T
  const type = res.headers.get('Content-Type') ?? ''
  return (type.includes('json') ? await res.json() : await res.text()) as T
}

export const api = {
  whoami: () => request<Me>('/api/whoami'),

  // The folders open to anonymous visitors, for the not-signed-in landing page.
  publicFolders: (signal?: AbortSignal) =>
    request<{ folders: PublicFolder[] }>('/api/public', { signal }),

  // No session required: the login page carries the mark as well.
  branding: () => request<Branding>('/api/branding'),

  /**
   * Changes this person's own password.
   *
   * The current one is required by the server even though a session exists; see
   * internal/server/password.go. Answers with whether the other sessions were
   * closed. False is worth showing: the password was changed all the same, and
   * whoever else is signed in still is.
   */
  changePassword: (current: string, next: string) =>
    request<{ sessions_closed: boolean }>('/api/password', {
      method: 'POST',
      body: { current, new: next },
    }),

  // The caller's own seed-derived initial password — returned only while it is
  // still the initial one (still_initial=false once they have changed it).
  myInitialPassword: () =>
    request<{ still_initial: boolean; password?: string }>('/api/password/initial'),

  login: (user: string, password: string) =>
    request<Me>('/api/login', { method: 'POST', body: { user, password } }),

  logout: () => request<void>('/api/logout', { method: 'POST' }),

  list: (path: string, signal?: AbortSignal) =>
    request<Listing>(filesUrl(path), { signal }),

  /**
   * Stores a file and answers the tag of what was stored. With `ifMatch`, only
   * over the version that names; anything else there is a 412.
   */
  upload: async (path: string, file: File, ifMatch?: string): Promise<string | null> => {
    const res = await send(filesUrl(path), { method: 'PUT', body: file, ifMatch })
    return res.headers.get('ETag')
  },

  remove: (path: string) => request<void>(filesUrl(path), { method: 'DELETE' }),

  mkdir: (path: string, signal?: AbortSignal) =>
    request<void>(dirsUrl(path), { method: 'POST', signal }),

  /**
   * Rename in place. `name` is a bare new basename; the server keeps the file in
   * the same directory, so this can only change what it is called, never move it.
   * A name already taken fails (409) rather than overwriting.
   */
  rename: (path: string, name: string) =>
    request<void>(renameUrl(path), { method: 'POST', body: { name } }),

  /**
   * Moves a file or directory INTO another directory, keeping its name. `dir` is
   * the destination directory; the server appends the source's basename. The
   * move cannot cross a permission domain (home <-> team) and never overwrites an
   * existing name (409). This is what a drag-and-drop onto a folder calls.
   */
  move: (path: string, dir: string) =>
    request<void>(moveUrl(path), { method: 'POST', body: { dir } }),

  /** Restore from the trash in one move, even when the name also changes. */
  restore: async (path: string, dir: string, name: string): Promise<void> => {
    const url = '/api/restore/' + path.split('/').map(encodeURIComponent).join('/')
    const res = await send(url, { method: 'POST', body: { dir, name } })
    // An older deployment might answer an unknown URL with the app's HTML.
    if (res.status !== 204) throw new Error('서버에서 복원 결과를 확인하지 못했습니다.')
  },

  /**
   * Walks below `path` and yields the names that match, as they are found.
   *
   * Not request(): this response is NDJSON and arrives over seconds, because
   * the walk is the slow part and streaming is what hides it. Abort the signal
   * to stop the walk -- the server drops it when the connection goes, so a
   * superseded search stops costing anything almost immediately.
   */
  search: async function* (
    path: string,
    query: string,
    signal: AbortSignal,
  ): AsyncGenerator<SearchHit | SearchDone> {
    const url =
      '/api/search/' +
      path.split('/').map(encodeURIComponent).join('/') +
      '?q=' +
      encodeURIComponent(query)
    const res = await fetch(url, { signal })
    if (!res.ok || !res.body) {
      let detail = `요청이 실패했습니다 (${res.status})`
      try {
        const body = (await res.json()) as { error?: string }
        if (body.error) detail = body.error
      } catch {
        // Not JSON; the status is all there is.
      }
      throw new ApiError(res.status, explain(res.status, detail))
    }

    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader()
    let buffer = ''
    try {
      for (;;) {
        const { done, value } = await reader.read()
        if (done) break
        buffer += value
        // A chunk boundary lands wherever the network put it, which is regularly
        // in the middle of a line. Everything up to the last newline is whole;
        // the remainder waits for more bytes.
        let nl: number
        while ((nl = buffer.indexOf('\n')) >= 0) {
          const line = buffer.slice(0, nl)
          buffer = buffer.slice(nl + 1)
          if (line) yield JSON.parse(line) as SearchHit | SearchDone
        }
      }
    } finally {
      // On an abort or an early return, stop the body so the server sees the
      // connection go and abandons its walk.
      void reader.cancel().catch(() => {})
    }
  },

  shares: () => request<{ links: ShareLink[] }>('/api/shares'),

  createShare: (path: string, password: string, ttlHours: number) =>
    request<ShareLink>('/api/shares', {
      method: 'POST',
      body: { path, password, ttl_hours: ttlHours },
    }),

  revokeShare: (token: string) =>
    request<void>('/api/shares/' + encodeURIComponent(token), { method: 'DELETE' }),

  // --- one's own keys, for scripts ---
  keys: () => request<AccessKeys>('/api/keys'),

  askKey: (name: string, write: boolean, days: number) =>
    request<AskedKey>('/api/keys', { method: 'POST', body: { name, write, days } }),

  /**
   * Waits for the yes, for as long as the server holds one request, and answers
   * the key — once, so whoever calls this must have somewhere to show it.
   */
  awaitKey: (id: string, signal: AbortSignal) =>
    request<{ key?: string; waiting?: boolean }>('/api/keys/asked/' + encodeURIComponent(id), {
      method: 'POST',
      signal,
    }),

  dropKey: (id: string) =>
    request<void>('/api/keys/asked/' + encodeURIComponent(id), { method: 'DELETE' }),

  endKey: (id: string) =>
    request<void>('/api/keys/' + encodeURIComponent(id), { method: 'DELETE' }),

  adminKeys: (user: string) =>
    request<AccessKeys>(`/api/admin/users/${encodeURIComponent(user)}/keys`),

  adminEndKey: (user: string, id: string) =>
    request<void>(`/api/admin/users/${encodeURIComponent(user)}/keys/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  // --- operator surface ---
  //
  // Everything but adminWhoami answers 404 to a non-admin, deliberately: the
  // server does not confirm that an operator API exists at this path. So a
  // failure here is not something to explain away in the interface -- it means
  // the caller should not have asked.
  adminWhoami: () => request<AdminWhoami>('/api/admin/whoami'),

  /**
   * Changes a file's permission bits.
   *
   * Octal as a STRING: a JSON number would arrive as 640 decimal, which is 1200
   * octal — a mode nobody asked for, with a setuid bit in it.
   */
  chmod: (path: string, mode: string) =>
    request<void>(modeUrl(path), { method: 'POST', body: { mode } }),

  /**
   * What the permission dialog needs to warn accurately: the current mode, and
   * whether the file carries a POSIX ACL that narrowing the mode could hide.
   * `acl` is not derivable from the listing — it is not in the mode bits.
   */
  modeInfo: (path: string, signal?: AbortSignal) =>
    request<{ mode: string; dir: boolean; acl: boolean }>(modeUrl(path), { signal }),

  adminUsers: (signal?: AbortSignal) => request<Inventory>('/api/admin/users', { signal }),

  adminDisk: (signal?: AbortSignal) => request<DiskReport>('/api/admin/disk', { signal }),

  adminAudit: (signal?: AbortSignal) => request<DriftReport>('/api/admin/audit', { signal }),

  adminActivity: (params: { user?: string; path?: string; action?: string; days?: number }, signal?: AbortSignal) => {
    const q = new URLSearchParams()
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== '') q.set(k, String(v))
    }
    const qs = q.toString()
    return request<ActivityReport>('/api/admin/activity' + (qs ? `?${qs}` : ''), { signal })
  },

  /**
   * Locks an account, or unlocks it. Locking closes its web sessions as well. A
   * 503 with the code `sessions-open` means it was locked and they could not be
   * closed; asking again is the retry.
   */
  adminSetSmb: (user: string, enabled: boolean) =>
    request<void>(`/api/admin/users/${encodeURIComponent(user)}/smb`, {
      method: 'POST',
      body: { enabled },
    }),

  /**
   * The seed-derived INITIAL password for a user.
   *
   * `still_initial: false` and no value means they have changed it — usersync
   * would still print the derived one, and it would be wrong. There is no way
   * to read a current password: tdbsam holds an NT hash.
   */
  adminInitialPassword: (user: string) =>
    request<{ still_initial: boolean; password?: string }>(
      `/api/admin/users/${encodeURIComponent(user)}/initial-password`,
    ),

  /** Resets a password and closes the account's web sessions; fails as adminSetSmb does. */
  adminSetPassword: (user: string, password: string) =>
    request<void>(`/api/admin/users/${encodeURIComponent(user)}/password`, {
      method: 'POST',
      body: { password },
    }),

  // --- single sign-on ---
  //
  // Starting a sign-in is a NAVIGATION, not a fetch: the browser has to follow
  // the redirect to the provider and come back with cookies of its own, which
  // an XHR cannot do. So there is no method for it here — the login page sets
  // location.href — and what is left is reading the message the callback left
  // behind.
  ssoNotice: (id: string) =>
    request<SSONotice>(`/api/sso/notice?id=${encodeURIComponent(id)}`),

  adminIdentities: (signal?: AbortSignal) =>
    request<IdentityView>('/api/admin/identities', { signal }),

  adminIdentityJournal: (signal?: AbortSignal) =>
    request<{ entries: IdentityJournalEntry[] }>('/api/admin/identities/journal', { signal }),

  forgetIdentity: (account: string) =>
    request<void>(`/api/admin/identities/${encodeURIComponent(account)}`, { method: 'DELETE' }),

  // --- team ownership ---
  //
  // A separate axis from the admin group: an owner may change their own team's
  // membership and nothing else. Every signed-in user may ask what they own;
  // the answer for most is an empty list.
  teamWhoami: () => request<TeamWhoami>('/api/teams/whoami'),

  teams: (signal?: AbortSignal) => request<TeamsView>('/api/teams', { signal }),

  setTeamMember: (team: string, user: string, member: boolean) =>
    request<{ generation: number }>(`/api/teams/${encodeURIComponent(team)}/members`, {
      method: 'POST',
      body: { user, member },
    }),

  // Write several staged membership changes to the live layer as one
  // generation. The generation is followed over /api/teams/status (an
  // EventSource) to watch each pod apply it.
  applyTeamChanges: (changes: TeamChange[]) =>
    request<{ generation: number }>('/api/teams/apply', {
      method: 'POST',
      body: { changes },
    }),

  // Owners and readers (and members), live. Administrators only.
  teamGrants: (grants: Grant[], reason = '') =>
    request<{ generation: number }>('/api/teams/grants', {
      method: 'POST',
      body: { grants, reason },
    }),

  adminLive: (signal?: AbortSignal) => request<LiveState>('/api/admin/live', { signal }),

  /**
   * Suspends an account, or lifts that. A 503 with the code `sessions-open` means
   * it was suspended and its web sessions could not be closed; asking again is
   * the retry.
   */
  adminSuspend: (user: string, suspended: boolean, reason = '') =>
    request<{ generation: number }>(`/api/admin/users/${encodeURIComponent(user)}/suspend`, {
      method: 'POST',
      body: { suspended, reason },
    }),
}
