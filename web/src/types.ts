// Mirrors of what the Go handlers emit. They are written out rather than
// inferred so a change on either side shows up as a type error here instead of
// as an empty column in the browser.

/** One row of a directory listing (server.Entry). */
export interface Entry {
  name: string
  dir: boolean
  size: number
  /** RFC 3339. */
  mod_time: string
  /** Four octal digits, e.g. "0660". */
  mode: string
  /** Only set at the `teams` root: whether this user may enter the folder,
   *  computed from the roster. Absent elsewhere; `false` shows a lock. */
  accessible?: boolean
  /** Set when this folder is one end of a share: a folder its team shares with
   *  another, or where another team's folder is mounted. A label; the mount is
   *  what grants the access. */
  share?: ShareMark
}

/** server: admin.ShareMark. */
export interface ShareMark {
  /** The team whose folder it is. */
  owner: string
  /** The other end: who it is shared with, or (at a mount) the owner. */
  with: string[]
  /** RFC 3339 — the instant it ends, i.e. the start of the day after the last
   *  day. Absent when it does not expire. */
  until?: string
}

export interface Listing {
  path: string
  entries: Entry[]
  /** The permission domain this folder is in — where its trash is. Usually
   *  homes/<user> or teams/<team>, but a share is a domain of its own. */
  domain?: string
}

/** One line of the search stream (server.searchHit). */
export interface SearchHit {
  /** Relative to the directory that was searched. */
  path: string
  /** The entry's own name, in NFC — what `pos` indexes and what is drawn. */
  name: string
  dir: boolean
  score: number
  /** Matched characters, as UTF-16 code unit offsets into `name`. */
  pos: number[]
}

/**
 * The stream's last line.
 *
 * `truncated` is the whole reason it exists: a list cut short by a budget looks
 * exactly like a complete list of everything there is, and those are opposite
 * answers.
 */
export interface SearchDone {
  done: true
  visited: number
  matches: number
  truncated: boolean
  /** Set when the walk failed after the response had already started. */
  error?: string
}

/** An issued capability link (server.shareView). */
export interface ShareLink {
  token: string
  url: string
  path: string
  name: string
  created: string
  expires: string
  protected: boolean
}

export interface Me {
  user: string
  /**
   * True when the server answered as the anonymous account rather than a
   * signed-in user: the visitor is browsing the public folders without a
   * session. The interface then offers a sign-in instead of a personal home,
   * and hides everything that belongs to an account.
   */
  anonymous?: boolean
}

/** One folder the roster opens to anonymous visitors (GET /api/public). */
export interface PublicFolder {
  name: string
  description?: string
  /** True when anyone may write, not only read (anonymous:write). */
  write?: boolean
}

/**
 * What this installation calls itself (server.Brand).
 *
 * `logo` says whether GET /api/branding/logo has anything to serve. Asking
 * first, rather than pointing an <img> at it and letting it fail, is what keeps
 * a broken-image glyph out of the corner of every page on a default install.
 */
export interface Branding {
  name: string
  logo: boolean
  /**
   * Whether a provider is CONFIGURED, not whether it is reachable. The button
   * is drawn either way: an outage explains itself far better than a missing
   * button does.
   */
  sso: boolean
  /** Whether people make their own keys here, for scripts. */
  keys: boolean
}

/**
 * A one-off message from the sign-on callback.
 *
 * Fetched by id rather than read out of the URL, so the text is the server's
 * and not something a link can choose.
 */
export interface SSONotice {
  /** '' when there is nothing to say; 'unknown' (no account here) or 'error'. */
  kind: string
  message?: string
  /** The address the provider asserted, so the person can quote it. */
  address?: string
}

/** Who last signed in to an account with the company account. */
export interface IdentityLogin {
  account: string
  issuer: string
  /** The provider's `sub` for the person. */
  subject: string
  /** When this person first signed in to the account. */
  since: string
  last: string
}

/**
 * One account, as the roster says and as people have signed in to it. An
 * account is listed when the roster names its person or somebody has signed in.
 */
export interface IdentityRow {
  account: string
  /** The roster's status, or '' when the roster does not know the account. */
  status: string
  /** The roster's sso_subject: whose this account is. */
  declared?: string
  login?: IdentityLogin
}

export interface IdentityView {
  issuer: string
  accounts: IdentityRow[]
}

export interface IdentityJournalEntry {
  at: string
  /** Empty when the server did it itself, which is what a sign-in is. */
  by?: string
  /** sign-in, import or forget; older entries say approve, pin, link and so on. */
  action: string
  account?: string
  issuer?: string
  subject?: string
  emails?: string[]
  /** The subject the account answered to before a sign-in by another. */
  was?: string
  /** The roster names this subject for the account. */
  declared?: boolean
}

/**
 * A failed request.
 *
 * `status` is kept because the server answers with the kernel's verdict, and the
 * difference between "not permitted" and "not found" is the only thing a person
 * can act on.
 */
export class ApiError extends Error {
  readonly status: number
  /** What went wrong, where the server names it: for a page with words of its own. */
  readonly code: string

  constructor(status: number, message: string, code = '') {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
  }
}

/** One of somebody's keys, as the server lists it. It has nothing of the secret. */
export interface AccessKey {
  id: string
  name: string
  read: boolean
  write: boolean
  created: string
  /** Absent for one that does not end. */
  expires?: string
  /** Absent for one never used. */
  used?: string
  /** No longer works, and is still in the list. */
  ended: boolean
}

export interface AccessKeys {
  /** False for an account that never signed in with the company account. */
  linked: boolean
  keys: AccessKey[]
}

/** A key waiting for its person to say yes, at `approve`. */
export interface AskedKey {
  id: string
  approve: string
  /** What that page shows them, so that they can see it is this one. */
  code: string
  expires: string
}

// --- operator surface (internal/admin) ---

export interface AdminWhoami {
  admin: boolean
  /** The POSIX group that grants access, so the page can name it. */
  group: string
}

export interface SMBAccount {
  enabled: boolean
}

export interface AdminUser {
  name: string
  uid: number
  gid: number
  home: string
  groups: string[]
  full_name?: string
  /**
   * Absent means Samba could not be asked — which is NOT the same as having no
   * account, so the page renders the two differently.
   */
  smb?: SMBAccount
  usage_bytes?: number
}

export interface AdminGroup {
  name: string
  gid: number
  members: string[]
}

export interface Inventory {
  users: AdminUser[]
  groups: AdminGroup[]
  /**
   * 'usersync' or 'nss'. The NSS listing answers a weaker question — winbind
   * declines to enumerate — so the page says which one it is looking at.
   */
  source: string
  /** Why a field is missing, so an absence never reads as data. */
  warnings?: string[]
}

export interface Capacity {
  path: string
  total_bytes: number
  free_bytes: number
  used_bytes: number
  total_inodes: number
  free_inodes: number
}

export interface UsageReport {
  /** "zfs" counts everything a uid owns; "du" counts what is reachable now. */
  source: string
  measured_at: string
  by_uid: Record<string, number>
  error?: string
}

export interface DiskReport {
  capacity: Capacity
  usage: UsageReport
}

export interface Drift {
  kind: string
  name: string
  code: string
  want?: number
  got?: number
}

export interface DriftReport {
  findings: Drift[]
  ok: boolean
  /**
   * False when usersync is not installed. That is a property of the deployment,
   * not a failure — there is no roster here to compare against.
   */
  available: boolean
  /** Set only when usersync EXISTS and could not answer. */
  error?: string
}

/** Which teams the signed-in user may manage the membership of. */
export interface TeamWhoami {
  teams: string[]
}

export interface TeamView {
  name: string
  gid: number
  description?: string
  owners: string[]
  members: string[]
  readers: string[]
  /** What the live layer changed on top of git; absent when nothing. The lists
   *  above already include it. */
  live?: GroupLive
  /** Every user of a cohort; its members are not edited. */
  all?: boolean
  /** Shares this team is on either end of. */
  shares?: Share[]
}

/** server: admin.Share — one team's subdirectory mounted in another's folder. */
export interface Share {
  /** The team that owns the folder. */
  team: string
  /** The folder, relative to teams/<team>. */
  path: string
  /** The team it is shared with. */
  to: string
  /** Where it is mounted, relative to teams/<to>. */
  at: string
  /** RFC 3339, the instant it ends. */
  until?: string
  /** Its end has passed; the roster line is left over. */
  expired?: boolean
}

/** What the team panel renders from. Available to owners, who cannot read the
 *  full inventory. */
export interface TeamsView {
  teams: TeamView[]
  users: string[]
}

/** One staged membership change: add user to team, or remove them. The page
 *  accumulates these and applies them together. */
export interface TeamChange {
  team: string
  user: string
  member: boolean
}

/** One recorded change (internal/activity.Event). */
export interface ActivityEvent {
  at: string
  user: string
  action: 'create' | 'write' | 'delete' | 'rename' | 'mkdir'
  path: string
  to?: string
  /** 'smb' includes a mounted share — a cifs mount is still SMB underneath. */
  source: 'smb' | 'web'
  from?: string
  /** The key a web request came with, when it was a script and not the person. */
  key?: string
  /** The app it was done through, for somebody signed in to it. */
  app?: string
}

export interface ActivityReport {
  events: ActivityEvent[]
  /** False when no activity directory is configured. */
  enabled: boolean
}

/** What the live layer did to one of a group's lists (usersync's `live`). */
export interface LiveDiff {
  added?: string[]
  /** Revoked: git gives them, the live layer takes them away. */
  removed?: string[]
}

export interface GroupLive {
  members: LiveDiff
  owners: LiveDiff
  readers: LiveDiff
}

/** One pod's report of what it last applied (usersync watch --status-dir). */
export interface PodStatus {
  name: string
  generation: number
  roster_sha256?: string
  at?: string
  ok: boolean
  error?: string
  /** Accounts whose SMB sessions were closed because their access narrowed. */
  closed_sessions?: string[]
}

/** One frame of GET /api/teams/status. */
export interface LiveProgress {
  stage: 'pending' | 'applied' | 'failed' | 'unknown'
  generation: number
  pods: PodStatus[]
}

export interface LiveEntry {
  name: string
  op: 'add' | 'remove'
  by: string
  at: string
  reason?: string
}

export interface LiveUser {
  name: string
  status: string
  by: string
  at: string
  reason?: string
}

export interface LiveOverlay {
  generation: number
  groups: { name: string; members?: LiveEntry[]; owners?: LiveEntry[]; readers?: LiveEntry[] }[]
  users: LiveUser[]
}

export interface LiveIssue {
  kind: string
  group?: string
  user?: string
  field?: string
  name?: string
  detail?: string
}

/** GET /api/admin/live. */
export interface LiveState {
  enabled: boolean
  generation: number
  source?: { roster_sha256: string; overlay_generation: number; issues?: LiveIssue[] }
  pods: PodStatus[]
  overlay?: LiveOverlay
  effective: string
  effective_error?: string
}

/** One change to owners, readers or members (POST /api/teams/grants). */
export interface Grant {
  team: string
  field: 'members' | 'owners' | 'readers'
  name: string
  on: boolean
}
