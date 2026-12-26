import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { api, filesUrl } from '../api'
import type { Entry } from '../types'
import { compareNames, domainRoot, formatSize, isTrash, sortEntriesBy, TRASH_DIR } from '../lib/format'
import { planFromEntries, planFromInput, takeEntries, topLevelNames, type UploadPlan } from '../lib/uploadPlan'
import { runUpload, type UploadProgress } from '../lib/upload'
import { foldOf, needleOf, scoreFolded, type Match } from '../lib/fuzzy'
import { useWindowVirtual } from '../lib/useVirtual'
import { useViewPrefs } from '../lib/useViewPrefs'
import { useDeepSearch } from '../lib/useDeepSearch'
import { latestFor } from '../lib/latest'
import { removeFailure, removeQuestion } from '../lib/removing'
import { DeepResults } from './DeepResults'
import { FileRow, type Row } from './FileRow'
import { ViewControls } from './ViewControls'
import { ModeDialog } from './ModeDialog'
import { RestoreDialog } from './RestoreDialog'
import { PreviewModal } from './PreviewModal'
import { previewable, toPreviewFile } from '../preview/registry'
import { useDialogs } from '../lib/dialogs'
import { Icon } from './Icon'

// The narrowest a grid card may get before another column would crowd it. Cols
// are computed in JS (not CSS auto-fill) because the virtualiser has to know how
// many items sit on a row to map an index to a position.
const GRID_CARD_MIN = 150

// While a dropped folder is still being read there is no total yet, only the
// fact that something is happening.
type UploadState = { reading: true } | ({ reading: false } & UploadProgress)

export function Browser({
  path,
  query,
  isFavourite,
  onToggleFavourite,
  onNavigate,
  onError,
  onListed,
  onShare,
  onOpenWorkspace,
}: {
  path: string
  /** What was typed in the header's search box. Filters this listing only. */
  query: string
  isFavourite: (path: string) => boolean
  onToggleFavourite: (path: string) => void
  onNavigate: (path: string) => void
  onError: (message: string) => void
  /** Told the domain of each folder as it is listed, for the breadcrumbs: they
   *  are in the header, and a share's trash is not one by its path. */
  onListed: (listed: { path: string; domain: string | null }) => void
  /** Absent for an anonymous visitor: the share routes need a signed-in user. */
  onShare?: (path: string) => void
  /** Opens this directory in the workspace editor (tree + tabs). */
  onOpenWorkspace?: (path: string) => void
}) {
  const dialogs = useDialogs()
  const prefs = useViewPrefs()
  const [entries, setEntries] = useState<Entry[] | null>(null)
  // Where this folder's trash is, as the server reports it. Null until a
  // listing arrives, and then the path is the fallback.
  const [listedDomain, setDomain] = useState<string | null>(null)
  // A ref, so that `reload` does not depend on it: being told renders the parent,
  // and one that passed a new function each time would fetch without end.
  const listed = useRef(onListed)
  listed.current = onListed
  const [loadError, setLoadError] = useState('')
  const [upload, setUpload] = useState<UploadState | null>(null)
  const uploadAbort = useRef<AbortController | null>(null)
  const [dragging, setDragging] = useState(false)
  const [chmodding, setChmodding] = useState<{ path: string; entry: Entry } | null>(null)
  const [restoring, setRestoring] = useState<Entry | null>(null)
  const [previewing, setPreviewing] = useState<{ path: string; entry: Entry } | null>(null)

  // Sorted once per listing (or when the sort choice changes) rather than once
  // per render: at 50,000 entries a Korean-collation sort is not something to
  // redo because a drag started.
  const sorted = useMemo(
    () => (entries === null ? null : sortEntriesBy(entries, prefs.sortKey, prefs.sortDir)),
    [entries, prefs.sortKey, prefs.sortDir],
  )

  // Everything the matcher needs, computed ONCE per listing rather than once
  // per keystroke: normalising and folding 50,000 names is the expensive half,
  // and it does not depend on what has been typed.
  const index = useMemo<Row[] | null>(() => {
    if (sorted === null) return null
    return sorted.map((entry) => ({ entry, ...foldOf(entry.name), match: null }))
  }, [sorted])

  // Prepared once per keystroke rather than once per entry.
  const needle = useMemo(() => needleOf(query), [query])
  const filtering = needle.text !== ''
  const visible = useMemo<Row[] | null>(() => {
    if (index === null || !filtering) return index
    const out: Row[] = []
    for (const row of index) {
      const match = scoreFolded(row, needle)
      if (match) out.push({ ...row, match })
    }
    // Best first. Sorting a filtered list by name would bury the thing that
    // matched best under everything that merely matched, which is the whole
    // difference between a filter and a search.
    out.sort(
      (a, b) =>
        (b.match as Match).score - (a.match as Match).score ||
        (a.entry.dir === b.entry.dir
          ? compareNames(a.entry.name, b.entry.name)
          : a.entry.dir
            ? -1
            : 1),
    )
    return out
  }, [index, needle])

  // Grid columns are measured, not chosen by CSS auto-fill: the virtualiser has
  // to know how many cards sit on a row to map an item's index to a vertical
  // position. Measured off a wrapper that is always present.
  const gridWrapRef = useRef<HTMLDivElement>(null)
  const [gridCols, setGridCols] = useState(1)
  useEffect(() => {
    if (prefs.view !== 'grid') return
    const el = gridWrapRef.current
    if (!el) return
    const measure = () => setGridCols(Math.max(1, Math.floor(el.clientWidth / GRID_CARD_MIN)))
    measure()
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [prefs.view])

  const cols = prefs.view === 'grid' ? gridCols : 1
  const itemCount = visible?.length ?? 0
  // In grid mode the virtualiser counts ROWS of `cols` cards, and each rendered
  // grid-row carries the [data-row] it measures; in list mode a row IS an item.
  const rowCount = prefs.view === 'grid' ? Math.ceil(itemCount / cols) : itemCount

  // A filtered list is a DIFFERENT list, so the window goes back to its top --
  // otherwise typing while scrolled deep leaves you past the end of the result
  // and looking at nothing. View, column count and density change the row height
  // the virtualiser measured, so they reset it too.
  const virtual = useWindowVirtual({
    count: rowCount,
    // Separated by an escape that cannot occur in a path, so no pair of
    // (directory, query) can collide with another and skip the reset.
    resetKey: `${path}\u0000${needle.text}\u0000${prefs.view}\u0000${cols}\u0000${prefs.density}`,
  })
  useEffect(() => {
    window.scrollTo(0, 0)
  }, [needle.text])

  // And the other half of searching: a walk of the tree below here, on the
  // server. Two characters is the floor -- below that the server only accepts a
  // contiguous hit anyway, and walking twenty thousand entries for one letter
  // is work nobody asked for.
  const deep = useDeepSearch(path, needle.text, needle.text.length >= 2)

  // Windowing unmounts rows as they leave the viewport, and one of them may be
  // the row the keyboard is on. When that happens the browser drops focus to
  // <body> and the next Tab starts over from the top of the document -- so
  // scrolling with the keyboard loses your place entirely. Catching it here
  // puts focus on the list itself, which keeps Tab where the user was.
  const focusWasInList = useRef(false)
  useEffect(() => {
    const el = virtual.ref.current
    if (!el || !focusWasInList.current) return
    if (document.activeElement === document.body) {
      el.focus({ preventScroll: true })
      focusWasInList.current = false
    }
  })

  // By the domain and not by the name: this is what offers to delete for good,
  // and in a folder that is merely called .trash the server does not.
  const inTrash = isTrash(path, listedDomain)
  const starred = isFavourite(path)
  // A file can only be written inside a permission domain; the two top levels
  // are navigation, not places to put things.
  const canWrite = domainRoot(path) !== null

  // This component outlives a navigation, so an answer can arrive for a folder
  // that is no longer the one shown. Drawing it would put one folder's names
  // under another's path, and a delete builds its target out of the two.
  const listings = useRef(latestFor<string>()).current
  const reload = useCallback(async () => {
    const signal = listings.begin(path)
    if (signal === null) return
    setLoadError('')
    try {
      const listing = await api.list(path, signal)
      if (signal.aborted) return
      setEntries(listing.entries)
      setDomain(listing.domain ?? null)
      listed.current({ path, domain: listing.domain ?? null })
    } catch (e) {
      if (signal.aborted) return
      setEntries(null)
      setLoadError(e instanceof Error ? e.message : '불러오지 못했습니다.')
    }
  }, [listings, path])

  useEffect(() => {
    listings.open(path)
    setEntries(null)
    setDomain(null)
    setRestoring(null)
    // Opening a directory puts you at ITS top. Without this the window keeps
    // whatever offset the previous listing was scrolled to, which with
    // windowing means arriving in the middle of a list you have not seen the
    // start of -- and the virtualiser reads the window's scroll, so it would
    // faithfully render row 4,000 of a directory holding nine.
    window.scrollTo(0, 0)
    void reload()
    return () => listings.close()
  }, [listings, path, reload])

  // Leaving the page cancels whatever is in flight, and the browser asks first
  // only if something tells it to.
  useEffect(() => {
    if (!upload) return
    const warn = (e: BeforeUnloadEvent) => e.preventDefault()
    window.addEventListener('beforeunload', warn)
    return () => window.removeEventListener('beforeunload', warn)
  }, [upload])

  const startUpload = useCallback(
    async (getPlan: () => Promise<UploadPlan> | UploadPlan) => {
      if (uploadAbort.current) {
        onError('올리는 중입니다. 끝난 뒤에 다시 올려 주세요.')
        return
      }
      if (!canWrite) {
        onError('파일은 내 폴더나 팀 폴더 안에만 올릴 수 있습니다.')
        return
      }
      const abort = new AbortController()
      uploadAbort.current = abort
      try {
        setUpload({ reading: true })
        let plan: UploadPlan
        try {
          plan = await getPlan()
        } catch {
          onError('올릴 항목을 읽지 못했습니다.')
          return
        }
        if (abort.signal.aborted || (plan.files.length === 0 && plan.dirs.length === 0)) return

        // The server overwrites a file of the same name without asking, and a
        // folder of the same name is merged into. Both are worth one question
        // before the first byte rather than a surprise after the last.
        const existing = new Set((entries ?? []).map((e) => e.name))
        const taken = [...topLevelNames(plan)].filter((n) => existing.has(n))
        if (taken.length > 0) {
          const shown = taken.slice(0, 5).map((n) => `"${n}"`).join(', ')
          const more = taken.length > 5 ? ` 외 ${taken.length - 5}개` : ''
          setUpload(null)
          const ok = await dialogs.confirm({
            title: '같은 이름이 이미 있습니다',
            message: `${shown}${more}. 같은 이름의 파일은 덮어쓰고, 폴더는 그 안에 합칩니다.`,
            confirmLabel: '덮어쓰기',
            danger: true,
          })
          if (!ok) return
        }

        const failures = await runUpload(path, plan, (p) => setUpload({ reading: false, ...p }), abort.signal)
        if (abort.signal.aborted) onError('올리기를 취소했습니다. 끝나지 않은 파일은 저장되지 않았습니다.')
        else if (failures.length === 1) onError(`${failures[0]?.rel}: ${failures[0]?.message}`)
        else if (failures.length > 1)
          onError(
            `${failures.length}개를 올리지 못했습니다 — ` +
              failures
                .slice(0, 3)
                .map((f) => `${f.rel}: ${f.message}`)
                .join(' / ') +
              (failures.length > 3 ? ' …' : ''),
          )
      } finally {
        uploadAbort.current = null
        setUpload(null)
        await reload()
      }
    },
    [canWrite, dialogs, entries, onError, path, reload],
  )

  async function remove(entry: Entry) {
    if (!(await dialogs.confirm(removeQuestion(entry, inTrash)))) return
    try {
      await api.remove(path + '/' + entry.name)
      await reload()
    } catch (e) {
      onError(removeFailure(e, entry, inTrash))
    }
  }

  // Move a dragged entry into a folder in this listing. The destination is a
  // directory PATH; the server keeps the entry's own name. A drop onto the
  // folder the entry already sits in is a no-op, not a round trip.
  async function moveInto(from: string, toDir: string) {
    const base = from.slice(from.lastIndexOf('/') + 1)
    if (`${toDir}/${base}` === from) return
    try {
      await api.move(from, toDir)
      await reload()
    } catch (e) {
      onError(e instanceof Error ? e.message : '옮기지 못했습니다.')
    }
  }

  async function mkdir() {
    const name = await dialogs.prompt({ title: '새 폴더', placeholder: '폴더 이름', confirmLabel: '만들기' })
    if (!name) return
    try {
      await api.mkdir(path + '/' + name.trim())
      await reload()
    } catch (e) {
      onError(e instanceof Error ? e.message : '만들지 못했습니다.')
    }
  }

  async function rename(entry: Entry) {
    // Prefilled with the current name so a small edit is a small gesture; the
    // server keeps it in this folder, so this only ever changes the name.
    const answer = await dialogs.prompt({ title: '이름 변경', initial: entry.name, confirmLabel: '변경' })
    if (answer === null) return
    const next = answer.trim()
    if (!next || next === entry.name) return
    try {
      await api.rename(path + '/' + entry.name, next)
      await reload()
    } catch (e) {
      onError(e instanceof Error ? e.message : '이름을 바꾸지 못했습니다.')
    }
  }

  function openTrash() {
    // The server's answer when it gave one: inside a share the trash is the
    // share's own, which the path alone cannot tell.
    const domain = listedDomain ?? domainRoot(path)
    if (!domain) {
      onError('휴지통은 내 폴더나 팀 폴더 안에서 볼 수 있습니다.')
      return
    }
    onNavigate(`${domain}/${TRASH_DIR}`)
  }

  // One row, rendered the same way whether it sits in the list or the grid —
  // only the variant (and, for the list, which columns show) differs, so the
  // action wiring is not written twice.
  const renderCell = (row: Row, variant: 'row' | 'card') => {
    const entry = row.entry
    const child = path + '/' + entry.name
    return (
      <FileRow
        key={entry.name}
        row={row}
        path={child}
        domain={listedDomain}
        variant={variant}
        columns={prefs.columns}
        inTrash={inTrash}
        favourite={isFavourite(child)}
        onOpen={() => {
          if (entry.dir) onNavigate(child)
          // Previewable in place; otherwise a download, where the browser
          // streams it and Range/resume come from the server.
          else if (previewable(toPreviewFile(child, entry))) setPreviewing({ path: child, entry })
          else window.location.href = filesUrl(child)
        }}
        onShare={onShare ? () => onShare(child) : undefined}
        onDelete={() => void remove(entry)}
        onToggleFavourite={() => onToggleFavourite(child)}
        onChmod={() => setChmodding({ path: child, entry })}
        onRename={() => void rename(entry)}
        onRestore={inTrash && listedDomain ? () => setRestoring(entry) : undefined}
        // Drag a row onto a folder to move it there. Only offered where a write
        // could succeed (inside a permission domain, not the trash); the kernel
        // still has the final say on the drop.
        onMove={canWrite && !inTrash ? moveInto : undefined}
      />
    )
  }

  return (
    <div
      className={dragging ? 'browser dragging' : 'browser'}
      onDragOver={(e) => {
        // Only files dragged in from the OS raise the upload hint. An internal
        // row being dragged onto a folder carries our own type instead, and is
        // handled by the row it lands on -- reacting to it here would flash the
        // whole-folder "drop to upload" overlay over a move.
        if (!canWrite || !e.dataTransfer.types.includes('Files')) return
        e.preventDefault()
        setDragging(true)
      }}
      onDragLeave={(e) => {
        // Only when the pointer has actually left this element, or moving over a
        // child would flicker the hint off and on.
        if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false)
      }}
      onDrop={(e) => {
        if (!e.dataTransfer.types.includes('Files')) return
        e.preventDefault()
        setDragging(false)
        // Taken NOW: the DataTransfer is emptied as soon as this handler returns,
        // and a folder can only be read through its entries.
        const dropped = takeEntries(e.dataTransfer)
        const files = [...e.dataTransfer.files]
        void startUpload(() => (dropped ? planFromEntries(dropped) : planFromInput(files)))
      }}
    >
      <div className="toolbar">
        <label className="button">
          <Icon name="upload" size={17} />
          파일 올리기
          <input
            type="file"
            multiple
            hidden
            onChange={(e) => {
              const files = [...(e.target.files ?? [])]
              e.target.value = ''
              void startUpload(() => planFromInput(files))
            }}
          />
        </label>
        <label className="button ghost">
          <Icon name="folder" size={17} />
          폴더 올리기
          <input
            type="file"
            hidden
            // Not in React's attribute types, and the browser only honours it
            // as an attribute; the picked folder arrives with its own name on
            // every file's webkitRelativePath.
            ref={(el) => el?.setAttribute('webkitdirectory', '')}
            onChange={(e) => {
              const files = [...(e.target.files ?? [])]
              e.target.value = ''
              void startUpload(() => planFromInput(files))
            }}
          />
        </label>
        <button type="button" className="ghost" onClick={() => void mkdir()} disabled={!canWrite}>
          <Icon name="folder-plus" size={17} />새 폴더
        </button>
        <button type="button" className="ghost" onClick={openTrash}>
          <Icon name="trash" size={17} />
          휴지통
        </button>
        {/* Open the whole folder in the editor. Only where it makes sense: a
            real directory in the tree, never the trash (you edit things on
            their way in, not on their way out). */}
        {onOpenWorkspace && !inTrash && canWrite && (
          <button type="button" className="ghost" onClick={() => onOpenWorkspace(path)}>
            <Icon name="pencil" size={17} />
            편집기로 열기
          </button>
        )}
        {/* On the toolbar rather than only in a row's menu, because the folder
            you want to keep is usually the one you are standing in -- you got
            here, and now you want to get back. */}
        <button
          type="button"
          className="ghost"
          aria-pressed={starred}
          title={starred ? '즐겨찾기에서 빼기' : '첫 화면에 즐겨찾기로 두기'}
          onClick={() => onToggleFavourite(path)}
        >
          <Icon name={starred ? 'star-on' : 'star'} size={17} />
          즐겨찾기
        </button>

        {/* View, density, sort and column controls, pushed to the right so the
            file actions stay on the left where the eye starts. */}
        <ViewControls prefs={prefs} />
      </div>

      {dragging && <div className="drop-hint">여기에 놓으면 올라갑니다</div>}

      {upload && (
        <div className="progress">
          {/* The bar needs a track behind it, or a 10%-done upload reads as a
              stray blue dash rather than as progress through something. Bytes,
              not files: one large video among a hundred notes would otherwise
              sit at 99% for most of the wait. */}
          <div
            className="track"
            role="progressbar"
            aria-label="올리는 중"
            aria-valuenow={upload.reading ? undefined : upload.sent}
            aria-valuemax={upload.reading ? undefined : upload.total}
          >
            <div
              className={upload.reading ? 'bar indeterminate' : 'bar'}
              style={upload.reading ? undefined : { width: `${upload.total ? (upload.sent / upload.total) * 100 : 100}%` }}
            />
          </div>
          <span className="muted small progress-label">
            {upload.reading
              ? '올릴 항목을 읽는 중…'
              : `${upload.current} — ${upload.filesDone.toLocaleString('ko-KR')}/${upload.filesTotal.toLocaleString('ko-KR')}개 · ${bytesOf(upload.sent)} / ${bytesOf(upload.total)}`}
          </span>
          <button type="button" className="ghost" onClick={() => uploadAbort.current?.abort()}>
            취소
          </button>
        </div>
      )}

      <main>
        {/* aria-live sits on the STATUS only. It used to wrap the rows, which
            with windowing would make a screen reader announce the list again
            on every scroll -- the DOM changes constantly by design. */}
        <div aria-live="polite">
          {loadError && <p className="empty error">{loadError}</p>}
          {!loadError && entries === null && <Skeleton />}
          {!loadError && entries !== null && entries.length === 0 && (
            <p className="empty">{inTrash ? '휴지통이 비어 있습니다.' : '비어 있습니다.'}</p>
          )}
          {/* A folder that HAS files and is showing none is a different state
              from an empty one, and saying "비어 있습니다" here would be a lie
              that hides the filter causing it. */}
          {!loadError && filtering && sorted !== null && sorted.length > 0 && visible?.length === 0 && (
            <p className="empty">
              “{query.trim()}”에 맞는 이름이 없습니다.
              <br />
              <span className="small">이 폴더 안에서만 찾습니다.</span>
            </p>
          )}
          {/* A directory that loaded WITH files used to say nothing at all: the
              live region wrapped the rows before, and taking it off them (the
              windowed list rewrites itself on every scroll, which a screen
              reader would read out) removed the only announcement there was.
              The count is the useful sentence anyway -- the rows themselves are
              navigable once you know they arrived. */}
          {!loadError && sorted !== null && visible !== null && visible.length > 0 && (
            <p className="sr-only">
              {filtering
                ? `${sorted.length.toLocaleString('ko-KR')}개 중 ${visible.length.toLocaleString('ko-KR')}개 일치`
                : `${visible.length.toLocaleString('ko-KR')}개 항목`}
            </p>
          )}
        </div>

        {/* Above the list, not below it. Below, it sits after the spacer that
            stands in for every row not rendered -- which on the listings this
            notice exists for is several hundred thousand pixels down. */}
        {(virtual.active || filtering) && sorted && visible && visible.length > 0 && (
          <p className="muted small count">
            {filtering
              ? `${sorted.length.toLocaleString('ko-KR')}개 중 ${visible.length.toLocaleString('ko-KR')}개`
              : `${visible.length.toLocaleString('ko-KR')}개`}
            {virtual.active &&
              ' — 화면에 보이는 만큼만 그립니다. 브라우저의 페이지 내 찾기(Ctrl+F)는 보이는 범위에서만 동작합니다.'}
          </p>
        )}

        {visible !== null && (
          <div ref={gridWrapRef} className={`listing ${prefs.view} density-${prefs.density}`}>
            <div
              ref={virtual.ref}
              // Focusable so there is somewhere to put focus when the row that
              // held it is scrolled out and unmounted. Without this, focus falls
              // to <body> and the next Tab restarts from the top of the page.
              tabIndex={-1}
              onFocusCapture={() => {
                focusWasInList.current = true
              }}
            >
              {/* Spacers stand in for the rows (grid ROWS, in grid mode) that are
                  not rendered, so the scrollbar describes the whole directory
                  rather than the part currently in the document. */}
              {virtual.padTop > 0 && <div style={{ height: virtual.padTop }} aria-hidden="true" />}
              {prefs.view === 'grid'
                ? // Each rendered grid-row holds `cols` cards and carries the
                  // [data-row] the virtualiser measures, so windowing counts rows
                  // of cards rather than cards.
                  Array.from({ length: virtual.end - virtual.start }, (_, i) => {
                    const r = virtual.start + i
                    const slice = visible.slice(r * cols, r * cols + cols)
                    return (
                      <div
                        key={r}
                        data-row
                        className="grid-row"
                        style={{ gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))` }}
                      >
                        {slice.map((row) => renderCell(row, 'card'))}
                      </div>
                    )
                  })
                : visible.slice(virtual.start, virtual.end).map((row) => renderCell(row, 'row'))}
              {virtual.padBottom > 0 && (
                <div style={{ height: virtual.padBottom }} aria-hidden="true" />
              )}
            </div>
          </div>
        )}

        {/* Below the folder's own rows, and outside the windowed container:
            these come from a walk of the tree, they each live somewhere else,
            and the virtualiser measures a row inside that container to work out
            how tall the rest of THIS listing would be. */}
        {needle.text.length >= 2 && (
          <DeepResults
            search={deep}
            path={path}
            domain={listedDomain}
            query={query.trim()}
            onNavigate={onNavigate}
          />
        )}
      </main>

      {previewing && (
        <PreviewModal
          path={previewing.path}
          entry={previewing.entry}
          onClose={() => setPreviewing(null)}
          onError={onError}
        />
      )}
      {restoring && inTrash && listedDomain && (
        <RestoreDialog
          entry={restoring}
          domain={listedDomain}
          onClose={() => setRestoring(null)}
          onDone={() => void reload()}
          onError={onError}
        />
      )}
      {chmodding && (
        <ModeDialog
          path={chmodding.path}
          entry={chmodding.entry}
          onClose={() => setChmodding(null)}
          onDone={() => void reload()}
          onError={onError}
        />
      )}
    </div>
  )
}

// formatSize leaves 0 blank, which is right for a listing's size column and
// wrong for a progress count that has not started yet.
function bytesOf(n: number): string {
  return formatSize(n) || '0 B'
}

/**
 * Placeholder rows while the listing loads.
 *
 * The text "불러오는 중…" was one line in the middle of an empty page, so the
 * whole list jumped into place underneath it when the response landed. Rows of
 * the right height mean the only thing that changes is their contents.
 *
 * Six of them: enough to fill the fold on a phone, few enough that a directory
 * with two files does not flash a wall of grey.
 */
function Skeleton() {
  return (
    <div aria-hidden="true">
      {[0, 1, 2, 3, 4, 5].map((i) => (
        <div className="row skeleton-row" key={i}>
          <span className="icon">
            <span className="skeleton" />
          </span>
          <span className="name">
            {/* Varied widths -- six identical bars read as a loading graphic,
                varied ones read as filenames that have not arrived. */}
            <span className="skeleton" style={{ width: `${[58, 34, 71, 45, 62, 39][i]}%` }} />
          </span>
        </div>
      ))}
    </div>
  )
}
