import * as Menu from '@radix-ui/react-dropdown-menu'
import { useState, type KeyboardEvent, type MouseEvent, type ReactNode } from 'react'
import type { Entry, ShareMark } from '../types'
import type { Folded, Match } from '../lib/fuzzy'
import { formatDate, formatShareUntil, formatSize, iconFor, TRASH_DIR } from '../lib/format'
import { Icon } from './Icon'

/**
 * One listing entry, with everything the search needed precomputed.
 *
 * The extra strings are built once per listing (see Browser) rather than once
 * per keystroke, which is what keeps typing in a 50,000-entry directory
 * responsive.
 */
export interface Row extends Folded {
  entry: Entry
  /** Null when nothing is being searched for. */
  match: Match | null
}

const DRAG_TYPE = 'application/x-darak-path'

export function FileRow({
  row,
  path,
  variant = 'row',
  columns = { size: true, date: true },
  inTrash,
  favourite,
  onOpen,
  onShare,
  onDelete,
  onToggleFavourite,
  onChmod,
  onRename,
  onMove,
}: {
  row: Row
  /** This entry's full path from the served root. */
  path: string
  /** 'row' in the list, 'card' in the grid. Only the list carries the [data-row]
   *  the virtualiser measures; a card sits inside a grid-row that carries it. */
  variant?: 'row' | 'card'
  /** Which meta columns the list shows. Ignored by a card (it shows only its
   *  name and, for a file, its size). */
  columns?: { size: boolean; date: boolean }
  inTrash: boolean
  favourite: boolean
  onOpen: () => void
  /** Absent for an anonymous visitor: sessionless sharing is not offered. */
  onShare?: () => void
  onDelete: () => void
  onToggleFavourite: () => void
  onChmod: () => void
  onRename: () => void
  /** Move `from` into a directory `toDir`. Absent where a move cannot land here
   *  (an anonymous or read-only listing, the trash); when present, this row is a
   *  drag source, and a directory row is also a drop target. */
  onMove?: (from: string, toDir: string) => void
}) {
  const entry = row.entry
  const isCard = variant === 'card'
  const [dropActive, setDropActive] = useState(false)
  const isDropTarget = Boolean(onMove) && entry.dir && !inTrash
  // Whether this row's dropdown machinery has been built yet, and whether it is
  // showing. See the comment at the trigger below.
  const [armed, setArmed] = useState(false)
  const [open, setOpen] = useState(false)

  function onKeyDown(ev: KeyboardEvent) {
    // Only when the row itself has the keyboard.
    //
    // Without this, Enter on the ⋯ button opens the menu AND bubbles up to
    // here, which opens the folder underneath it -- so the menu you just asked
    // for is unmounted by the navigation in the same keystroke. The click
    // handler has always had the equivalent guard (the button stops
    // propagation); this one did not, so the control was reachable by keyboard
    // and unusable by it.
    if (ev.target !== ev.currentTarget) return
    if (ev.key === 'Enter' || ev.key === ' ') {
      ev.preventDefault()
      onOpen()
    }
  }

  const isTrashFolder = entry.name === TRASH_DIR
  const kind = iconFor(entry)
  // A directory has nothing to download or share, and the trash folder is the
  // one thing that cannot be thrown away or kept as a shortcut -- together that
  // leaves the menu with no items, and a button that opens an empty box is
  // worse than no button.
  const hasMenu = !(entry.dir && isTrashFolder)

  return (
    // In the list, data-row is what the virtualiser measures. In the grid the
    // grid-row wrapper carries it instead, so a card must NOT — or the
    // virtualiser would size a listing by one card and lay cards over each other.
    <div
      className={isCard ? 'row card' : 'row'}
      data-row={!isCard || undefined}
      // Only the teams root sets accessible; a false means this user is not in
      // the team (nor a reader), so the folder is shown locked and dimmed. It
      // stays clickable — the kernel is the real gate, this is only the hint.
      data-locked={entry.accessible === false || undefined}
      role="button"
      tabIndex={0}
      // A drag source when moving is possible here. The dragged path travels in
      // a private type, so the page's OS-file-drop handler ignores it and only a
      // folder row (below) treats it as a move.
      draggable={Boolean(onMove) && !inTrash}
      data-drop={dropActive || undefined}
      onDragStart={
        onMove
          ? (ev) => {
              ev.dataTransfer.setData(DRAG_TYPE, path)
              ev.dataTransfer.effectAllowed = 'move'
            }
          : undefined
      }
      onDragOver={
        isDropTarget
          ? (ev) => {
              if (!ev.dataTransfer.types.includes(DRAG_TYPE)) return
              ev.preventDefault()
              ev.dataTransfer.dropEffect = 'move'
              setDropActive(true)
            }
          : undefined
      }
      onDragLeave={isDropTarget ? () => setDropActive(false) : undefined}
      onDrop={
        isDropTarget && onMove
          ? (ev) => {
              ev.preventDefault()
              ev.stopPropagation()
              setDropActive(false)
              const from = ev.dataTransfer.getData(DRAG_TYPE)
              // Not itself, and not a no-op onto its own folder (the mover also
              // guards the latter).
              if (from && from !== path) onMove(from, path)
            }
          : undefined
      }
      onClick={onOpen}
      onKeyDown={onKeyDown}
      // Right-click opens the same actions menu the ⋯ button does, since that
      // is the gesture people reach for. It anchors to the ⋯ trigger (the row's
      // right edge) rather than the cursor -- the same menu, one fewer place to
      // aim. Arming mounts the Radix machinery exactly as a click on ⋯ would.
      onContextMenu={
        hasMenu
          ? (ev) => {
              ev.preventDefault()
              setArmed(true)
              setOpen(true)
            }
          : undefined
      }
    >
      <span className="icon" data-kind={kind}>
        <Icon name={kind} />
      </span>
      <span className="name">
        <Marked text={row.nfc} positions={row.alignable ? row.match?.positions : undefined} />
        {entry.accessible === false && (
          <span className="lock" title="이 팀의 멤버가 아니라 열 수 없습니다">
            <Icon name="lock" size={14} aria-label="접근 권한 없음" />
          </span>
        )}
        {entry.share && <ShareBadge mark={entry.share} />}
      </span>
      {/* Wrapped so the two can move together. On a wide screen the wrapper is
          `display: contents` and they are columns of the row; on a narrow one it
          becomes a line of its own under the name. Without something to move as
          a unit the name was being squeezed to two characters to keep them on
          the same line. */}
      {/* A card shows only its size (folders none); the list shows whichever
          columns are turned on. Hiding a column removes it from the DOM rather
          than the layout, so a narrow list is not paying to lay out text it was
          told not to show. */}
      <span className="metas">
        {(isCard || columns.size) && (
          <span className="meta size">{entry.dir ? '' : formatSize(entry.size)}</span>
        )}
        {!isCard && columns.date && <span className="meta date">{formatDate(entry.mod_time)}</span>}
      </span>

      <span className="actions">
        {/* One menu instead of a row of always-visible buttons. Two icons per
            row was already crowding the name at 34rem; every action added
            after this one would have taken more of it. The menu costs one
            click and gives the actions room to be named. */}
        {hasMenu && !armed && (
          // A plain button until somebody reaches for it.
          //
          // Radix's DropdownMenu.Root is not free: measured at ~1.85ms per row
          // to mount, which is 0.7s for a 400-file directory and, once search
          // arrived, 0.3s of every keystroke that narrows a big listing down to
          // a few hundred rows -- all of it spent building menus for rows
          // nobody will click. Deferring the machinery to the row that is
          // actually being used costs one extra render of one row.
          <button
            type="button"
            className="icon reveal"
            aria-haspopup="menu"
            aria-label={`${entry.name} 작업`}
            onClick={(ev: MouseEvent) => {
              // The row itself is the open-this control, so a click meant for
              // the menu must not also open what it is a menu for.
              ev.stopPropagation()
              // Mounted already open: to the person clicking, this is the same
              // single click that used to open it.
              setArmed(true)
              setOpen(true)
            }}
          >
            <Icon name="more" size={18} />
          </button>
        )}
        {hasMenu && armed && (
          <Menu.Root open={open} onOpenChange={setOpen}>
            <Menu.Trigger asChild>
              <button
                type="button"
                className="icon reveal"
                aria-label={`${entry.name} 작업`}
                onClick={(ev: MouseEvent) => ev.stopPropagation()}
              >
                <Icon name="more" size={18} />
              </button>
            </Menu.Trigger>

            <Menu.Portal>
              <Menu.Content
                className="menu"
                align="end"
                sideOffset={4}
                // Radix restores focus to the trigger on close, which sits inside
                // the row; without this the row's own handler fires on the way.
                onClick={(ev) => ev.stopPropagation()}
              >
                {!entry.dir && (
                  <>
                    <Menu.Item className="menu-item" onSelect={onOpen}>
                      <Icon name="download" size={18} />
                      다운로드
                    </Menu.Item>
                    {onShare && (
                      <Menu.Item className="menu-item" onSelect={onShare}>
                        <Icon name="link" size={18} />
                        공유 링크 만들기
                      </Menu.Item>
                    )}
                  </>
                )}
                {/* Only folders. A favourite is somewhere to GO -- starring a
                    file would put a row on the start page that downloads
                    something when clicked, which is not what a list of places
                    is for. */}
                {entry.dir && (
                  <Menu.Item className="menu-item" onSelect={onToggleFavourite}>
                    <Icon name={favourite ? 'star-on' : 'star'} size={18} />
                    {favourite ? '즐겨찾기에서 빼기' : '즐겨찾기'}
                  </Menu.Item>
                )}
                {/* Not in the trash: renaming or re-permissioning something on
                    its way out is busywork, and the trash is the one place where
                    the answer to "who can read this" stopped mattering. */}
                {!inTrash && (
                  <Menu.Item className="menu-item" onSelect={onRename}>
                    <Icon name="pencil" size={18} />
                    이름 변경
                  </Menu.Item>
                )}
                {!inTrash && (
                  <Menu.Item className="menu-item" onSelect={onChmod}>
                    <Icon name="key" size={18} />
                    권한 변경
                  </Menu.Item>
                )}
                <Menu.Separator className="menu-sep" />
                <Menu.Item className="menu-item danger" onSelect={onDelete}>
                  <Icon name="trash" size={18} />
                  {/* Inside the trash there is nowhere further to move
                      something, so the same action really deletes -- and says
                      so. */}
                  {inTrash ? '완전히 지우기' : '휴지통으로 보내기'}
                </Menu.Item>
              </Menu.Content>
            </Menu.Portal>
          </Menu.Root>
        )}
      </span>
    </div>
  )
}

/**
 * Shows which characters the search matched.
 *
 * Exported because the recursive results draw the same highlight from positions
 * the SERVER computed -- which is only safe because internal/fuzzy and
 * lib/fuzzy agree on what a position means (UTF-16 code units into the NFC
 * name), and testdata/vectors.json is what holds them to it.
 *
 * Without this a fuzzy result list is a set of assertions with no evidence:
 * `ㅎㅇㄹ` returns 회의록 and nobody can see why, and a scattered match looks
 * like a bug rather than a match. Marking the characters turns the ranking into
 * something a person can agree or disagree with.
 *
 * Adjacent positions are merged into one <mark>, which matters more than it
 * sounds: a run of eight highlighted characters as eight elements is eight
 * inline boxes for the text shaper to break between.
 */
export function Marked({ text, positions }: { text: string; positions?: number[] }) {
  if (!positions || positions.length === 0) return <>{text}</>

  const out: ReactNode[] = []
  let at = 0
  for (let i = 0; i < positions.length; ) {
    const start = positions[i] as number
    let end = start
    while (i + 1 < positions.length && positions[i + 1] === end + 1) {
      end++
      i++
    }
    i++
    if (start > at) out.push(text.slice(at, start))
    out.push(<mark key={start}>{text.slice(start, end + 1)}</mark>)
    at = end + 1
  }
  if (at < text.length) out.push(text.slice(at))
  return <>{out}</>
}

/**
 * Says a folder is one end of a share, and with whom. The other team reads and
 * writes it too, which is worth knowing before deleting something in it — and
 * the date is when they stop being able to.
 */
function ShareBadge({ mark }: { mark: ShareMark }) {
  const with_ = mark.with.join(', ')
  const until = mark.until ? formatShareUntil(mark.until) : ''
  const title =
    `${with_} 팀과 같이 쓰는 폴더입니다` +
    (until ? ` (${until}까지)` : '') +
    ' — 양쪽 팀 모두 읽고 쓸 수 있습니다'
  return (
    <span className="share-badge" title={title}>
      <Icon name="team" size={13} aria-hidden />
      {with_}
      {until && <span className="until">~{until}</span>}
    </span>
  )
}
