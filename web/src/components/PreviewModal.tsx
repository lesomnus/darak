import { useEffect, useMemo, useRef, useState } from 'react'
import { filesUrl } from '../api'
import { useDialogs } from '../lib/dialogs'
import { conflictQuestion } from '../lib/saving'
import { useNotice } from '../lib/useNotice'
import { useUnsaved } from '../lib/useUnsaved'
import { fetchBytes, resolveTheme } from '../preview/bytes'
import { renderersFor, toPreviewFile, type Cleanup } from '../preview/registry'
import type { Entry } from '../types'

/**
 * Previewing a file in place, without downloading it.
 *
 * A file has one or more views (highlighted code, plain text, image, edit,
 * sandboxed HTML). The one with the highest priority is shown first; the rest
 * are a button group. Each view is code-split, so its renderer — and heavy
 * things like Monaco or Shiki — loads only when picked.
 *
 * The React side owns only the chrome (dialog, switcher, save/download). The
 * renderers are imperative: they draw into a container element and return a
 * cleanup. That boundary is deliberate — Monaco and Shiki are imperative DOM
 * libraries, and wrapping each in React would fight them for no gain.
 */
export function PreviewModal({
  path,
  entry,
  onClose,
  onError: onPageError,
}: {
  path: string
  entry: Entry
  onClose: () => void
  onError: (message: string) => void
}) {
  const dialogs = useDialogs()
  const [notice, onError] = useNotice(onPageError)
  const ref = useRef<HTMLDialogElement>(null)
  const hostRef = useRef<HTMLDivElement>(null)

  const file = useMemo(() => toPreviewFile(path, entry), [path, entry])
  const renderers = useMemo(() => renderersFor(file), [file])
  const theme = useMemo(() => resolveTheme(), [])

  const [activeId, setActiveId] = useState(renderers[0]?.id ?? '')
  const [loading, setLoading] = useState(true)
  const [saver, setSaver] = useState<(() => Promise<void>) | null>(null)
  // For drawing only, and behind the editor by as long as that takes.
  const [dirty, setDirty] = useState(false)
  const [saving, setSaving] = useState(false)
  // Asked by another view as well: it takes the editor away as surely as closing
  // does.
  const { unsaved, mayLeave } = useUnsaved()

  useEffect(() => {
    ref.current?.showModal()
  }, [])

  // Mount the active renderer; clean it up when the view changes or the modal
  // closes. A load that is superseded mid-flight is discarded (cancelled).
  useEffect(() => {
    const renderer = renderers.find((r) => r.id === activeId)
    const host = hostRef.current
    if (!renderer || !host) return

    let cleanup: Cleanup | undefined
    let cancelled = false
    setLoading(true)
    setSaver(null)
    setDirty(false)
    host.replaceChildren()

    renderer
      .load()
      .then((mod) =>
        mod.mount({
          file,
          el: host,
          theme,
          fetchBytes: (max) => fetchBytes(path, max),
          onError,
          setSaver: (fn) => !cancelled && setSaver(() => fn),
          setDiffers: (differs) => !cancelled && unsaved.watch(path, differs),
          onEdited: () => !cancelled && setDirty(unsaved.changed(path)),
          askConflict: async (openable) =>
            (await dialogs.choose(conflictQuestion(entry.name, openable))) ?? 'cancel',
        }),
      )
      .then((c) => {
        if (cancelled) {
          c?.()
          return
        }
        cleanup = c
        setLoading(false)
      })
      .catch((e: unknown) => {
        if (cancelled) return
        setLoading(false)
        onError(e instanceof Error ? e.message : '미리보기를 열 수 없습니다.')
      })

    return () => {
      cancelled = true
      unsaved.watch(path, null)
      cleanup?.()
      host.replaceChildren()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeId, file])

  async function save() {
    if (!saver) return
    setSaving(true)
    try {
      await saver()
    } catch (e) {
      onError(e instanceof Error ? e.message : '저장하지 못했습니다.')
    } finally {
      setSaving(false)
    }
  }

  async function requestView(id: string) {
    if (id !== activeId && (await mayLeave())) setActiveId(id)
  }

  async function requestClose() {
    if (await mayLeave()) onClose()
  }

  return (
    <dialog
      ref={ref}
      className="preview-dialog"
      onCancel={(e) => {
        e.preventDefault()
        // A browser lets a page refuse Escape only so often: a second one with
        // nothing done in between arrives as one that cannot be prevented, and
        // the dialog is closed whatever is answered. That is onClose's.
        if (e.nativeEvent.cancelable) void requestClose()
      }}
      onClose={() => {
        if (unsaved.paths().length > 0) ref.current?.showModal()
        void requestClose()
      }}
    >
      <header className="preview-head">
        <span className="preview-name" title={file.name}>
          {file.name}
        </span>

        {renderers.length > 1 && (
          <div className="preview-views" role="tablist">
            {renderers.map((r) => (
              <button
                key={r.id}
                type="button"
                className={r.id === activeId ? '' : 'ghost'}
                aria-selected={r.id === activeId}
                onClick={() => void requestView(r.id)}
              >
                {r.label}
              </button>
            ))}
          </div>
        )}

        <span className="preview-actions">
          {saver && (
            <button type="button" disabled={!dirty || saving} onClick={() => void save()}>
              {saving ? '저장 중…' : '저장'}
            </button>
          )}
          {/* A plain link is a way off the page until the answer turns out to be a
              file, and would be asked about as one. */}
          <a className="button ghost" href={filesUrl(path)} download={file.name}>
            다운로드
          </a>
          <button type="button" className="icon" aria-label="닫기" onClick={() => void requestClose()}>
            ✕
          </button>
        </span>
      </header>

      {notice && (
        <p className="error bar" role="alert">
          {notice}
        </p>
      )}

      <div className="preview-body">
        {loading && <p className="muted preview-loading">불러오는 중…</p>}
        <div ref={hostRef} className="preview-host" />
      </div>
    </dialog>
  )
}
