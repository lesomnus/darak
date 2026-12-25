import type { IconName } from '../components/Icon'
import type { Entry } from '../types'

export function formatSize(bytes: number): string {
  if (!bytes) return ''
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let n = bytes
  let i = 0
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024
    i++
  }
  const shown = i === 0 ? String(n) : n.toFixed(n < 10 ? 1 : 0)
  return `${shown} ${units[i]}`
}

// Built once, not per row.
//
// `toLocaleDateString` constructs a formatter on every call, and this runs once
// per rendered row: measured at 105µs a row against 4.1µs for a cached
// Intl.DateTimeFormat, for character-identical output. On a listing that is a
// tenth of a millisecond per row nobody was getting anything for.
const THIS_YEAR = new Intl.DateTimeFormat('ko-KR', { month: 'numeric', day: 'numeric' })
const OTHER_YEAR = new Intl.DateTimeFormat('ko-KR', {
  year: 'numeric',
  month: 'numeric',
  day: 'numeric',
})
const AT_TIME = new Intl.DateTimeFormat('ko-KR', { hour: '2-digit', minute: '2-digit' })

export function formatDate(iso: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  // Read per call rather than hoisted: a tab left open over New Year would
  // otherwise keep dropping the year from dates that now need it.
  const sameYear = d.getFullYear() === new Date().getFullYear()
  return `${(sameYear ? THIS_YEAR : OTHER_YEAR).format(d)} ${AT_TIME.format(d)}`
}

const DAY = new Intl.DateTimeFormat('ko-KR', { year: 'numeric', month: 'numeric', day: 'numeric' })

/**
 * The last day a share is in force, from the instant it ends. The roster says
 * "until 2027-03-31" meaning through that day, and the server is told the
 * instant after it, so the day to show is the one just before that instant.
 */
export function formatShareUntil(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return DAY.format(new Date(d.getTime() - 1))
}

const IMAGE = ['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'heic', 'avif']
const VIDEO = ['mp4', 'mov', 'avi', 'mkv', 'webm']
const AUDIO = ['mp3', 'wav', 'flac', 'm4a', 'ogg']
const ARCHIVE = ['zip', 'tar', 'gz', 'tgz', '7z', 'rar']
const SHEET = ['xlsx', 'xls', 'csv']
const DOC = ['docx', 'doc', 'hwp', 'hwpx', 'txt', 'md', 'rtf']

/**
 * Which icon an entry gets, and with it which tone: the categories below are
 * the reason a listing can be skimmed rather than read. The extension is the
 * only signal available -- the server does not sniff content, and asking it to
 * would mean opening every file in a listing.
 *
 * `path` is the entry's own, and `domain` as in isTrash: a folder's name does
 * not say whether it is the trash.
 */
export function iconFor(
  entry: Pick<Entry, 'name' | 'dir'>,
  path: string,
  domain: string | null,
): IconName {
  if (entry.dir) return isTrash(path, domain) ? 'trash' : 'folder'
  const ext = entry.name.split('.').pop()?.toLowerCase() ?? ''
  if (IMAGE.includes(ext)) return 'image'
  if (VIDEO.includes(ext)) return 'video'
  if (AUDIO.includes(ext)) return 'audio'
  if (ext === 'pdf') return 'pdf'
  if (ARCHIVE.includes(ext)) return 'archive'
  if (SHEET.includes(ext)) return 'sheet'
  if (DOC.includes(ext)) return 'doc'
  return 'file'
}

/**
 * One collator, built once.
 *
 * `a.localeCompare(b, 'ko')` constructs a collator on every call, and a sort of
 * 50,000 names makes about 780,000 of them: measured at 34ms against 7ms for a
 * shared instance. It is the same comparison, done once instead of per pair.
 *
 * `numeric` is a deliberate change of behaviour and an improvement: without it
 * `file-10` sorts before `file-2`, which is wrong to everyone who has ever
 * numbered a file. It costs about 4ms per 50,000.
 */
const collator = new Intl.Collator('ko', { numeric: true })

/** Compares two filenames the way the listing orders them. */
export const compareNames = collator.compare

/**
 * Folders first, then by name in Korean collation — what a file manager is
 * expected to do, and not what the server returns (it sorts by name alone,
 * because that is what the listing's resume cursor needs).
 */
export function sortEntries(entries: Entry[]): Entry[] {
  return sortEntriesBy(entries, 'name', 'asc')
}

/** What a listing can be ordered by. */
export type SortKey = 'name' | 'mtime' | 'size'
export type SortDir = 'asc' | 'desc'

/**
 * Folders always come first — a file manager that scatters folders through the
 * files by size or date is not one anybody wants — and the chosen key orders
 * within each group. `desc` flips only that within-group comparison, so folders
 * stay on top either way.
 */
export function sortEntriesBy(entries: Entry[], key: SortKey, dir: SortDir): Entry[] {
  const sign = dir === 'desc' ? -1 : 1
  return [...entries].sort((a, b) => {
    if (a.dir !== b.dir) return a.dir ? -1 : 1
    let cmp: number
    switch (key) {
      case 'mtime':
        // A directory has no meaningful size, so date is the only non-name key
        // it sorts by; string compare on RFC 3339 is chronological.
        cmp = a.mod_time < b.mod_time ? -1 : a.mod_time > b.mod_time ? 1 : 0
        break
      case 'size':
        cmp = a.size - b.size
        break
      default:
        cmp = compareNames(a.name, b.name)
    }
    // Ties (and equal folders under a size/date sort) fall back to name, so the
    // order is always total and stable rather than however the sort landed.
    if (cmp === 0) return compareNames(a.name, b.name)
    return cmp * sign
  })
}

export const TRASH_DIR = '.trash'

/**
 * What one path segment is called in the words people use.
 *
 * Shared with the breadcrumbs so the same folder is not "homes" in one place
 * and "내 폴더" in another. Returns null for a segment that should be dropped
 * entirely: your own username under `homes/`, which repeats what the crumb
 * before it already said.
 *
 * `domain` is the one the listing of the whole path reported, or null where
 * there is none to ask, as in isTrash.
 */
export function segmentLabel(
  part: string,
  index: number,
  parts: string[],
  user: string,
  domain: string | null,
): string | null {
  if (index === 0 && part === 'homes') return '내 폴더'
  if (index === 0 && part === 'teams') return '팀 폴더'
  // Not a directory -- the operator page's stand-in location (App.ADMIN_PATH).
  // `admin` is not a valid first segment of the served tree, so this cannot
  // shadow a real folder.
  if (index === 0 && part === 'admin' && parts.length === 1) return '관리'
  if (index === 1 && parts[0] === 'homes' && part === user) return null
  if (isTrash(parts.slice(0, index + 1).join('/'), domain)) return '휴지통'
  return part
}

/**
 * A path as a name and the way to it: `teams/design/2026` becomes
 * `{ name: '2026', trail: '팀 폴더 / design' }`.
 *
 * The saved-places lists need both. The last segment on its own is ambiguous --
 * three teams can each have a `문서` -- and the whole path as one line is
 * unreadable at the width of a list row.
 *
 * A saved place is only a path, with no listing to say its domain, so what is
 * the trash is decided by the path.
 */
export function describePath(path: string, user: string): { name: string; trail: string } {
  const parts = path.split('/').filter(Boolean)
  const labels = parts
    .map((part, i) => segmentLabel(part, i, parts, user, null))
    .filter((l): l is string => l !== null)
  return {
    name: labels[labels.length - 1] ?? '처음',
    trail: labels.slice(0, -1).join(' / '),
  }
}

/**
 * The permission domain a path belongs to: the first two segments, `homes/<user>`
 * or `teams/<team>`. It is where that domain's trash lives, and it mirrors
 * vfs.DomainRoot on the server.
 */
export function domainRoot(path: string): string | null {
  const parts = path.split('/').filter(Boolean)
  if (parts.length < 2) return null
  if (parts[0] !== 'homes' && parts[0] !== 'teams') return null
  return `${parts[0]}/${parts[1]}`
}

/**
 * Whether a folder is its domain's trash, where a delete is for good.
 *
 * The name alone does not say so: a `.trash` anywhere else is an ordinary folder
 * to the server, and what is deleted in it goes to the domain's trash. `domain`
 * is the one the listing reported, since a shared folder is a domain of its own
 * and its path does not show it; null, before there is a listing, falls back to
 * the path.
 */
export function isTrash(path: string, domain: string | null): boolean {
  const root = domain ?? domainRoot(path)
  return root !== null && path === `${root}/${TRASH_DIR}`
}

/**
 * Whether a row in a listing has a menu of actions.
 *
 * The trash has none: it is a directory, so there is nothing to download or
 * share, and it is the one folder that cannot be thrown away or kept as a
 * shortcut. A button that opens an empty box is worse than no button. A folder
 * that only has the trash's name is renamed and deleted like any other, and
 * this menu is the only way to do either.
 */
export function hasRowMenu(
  entry: Pick<Entry, 'dir'>,
  path: string,
  domain: string | null,
): boolean {
  return !(entry.dir && isTrash(path, domain))
}

/** The last name in a path. */
export function baseName(path: string): string {
  const i = path.lastIndexOf('/')
  return i < 0 ? path : path.slice(i + 1)
}
