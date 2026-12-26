import { useEffect, useRef, useState, type FormEvent } from 'react'
import { api } from '../api'
import { TRASH_DIR } from '../lib/format'
import { restoreFolders, restoreName } from '../lib/restoring'
import { useNotice } from '../lib/useNotice'
import { ApiError, type Entry } from '../types'

export function RestoreDialog({
  entry,
  domain,
  onClose,
  onDone,
  onError,
}: {
  entry: Entry
  domain: string
  onClose: () => void
  onDone: () => void
  onError: (message: string) => void
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const input = useRef<HTMLInputElement>(null)
  const [name, setName] = useState(() => restoreName(entry.name))
  const [dir, setDir] = useState(domain)
  const [folders, setFolders] = useState<string[] | null>(null)
  const [loadError, setLoadError] = useState('')
  const [notice, report] = useNotice(onError, { stays: true })
  const [busy, setBusy] = useState(false)

  useEffect(() => dialog.current?.showModal(), [])
  useEffect(() => {
    const controller = new AbortController()
    const signal = controller.signal
    async function list() {
      try {
        const listing = await api.list(dir, signal)
        if (!signal.aborted) setFolders(restoreFolders(listing, dir, domain))
      } catch (e) {
        if (!signal.aborted) setLoadError(e instanceof Error ? e.message : '폴더를 열지 못했습니다.')
      }
    }
    void list()
    return () => controller.abort()
  }, [dir, domain])

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (busy || !folders || !name.trim()) return
    setBusy(true)
    report('')
    try {
      await api.restore(`${domain}/${TRASH_DIR}/${entry.name}`, dir, name)
      onClose()
      onDone()
    } catch (e) {
      setBusy(false)
      if (e instanceof ApiError && e.code === 'restore-name-taken') {
        input.current?.focus()
        input.current?.select()
        report(e.message)
      } else if (e instanceof ApiError && e.status === 409) {
        report('공유 폴더 경계를 넘어 복원할 수 없습니다. 다른 폴더를 선택해 주세요.')
      } else if (e instanceof ApiError && e.code === 'through-a-link') {
        report('휴지통이나 복원할 폴더 경로에 링크가 있어 복원할 수 없습니다.')
      } else {
        report(e instanceof Error ? e.message : '복원하지 못했습니다.')
      }
    }
  }

  return (
    <dialog
      ref={dialog}
      className="app-dialog restore-dialog"
      aria-labelledby="restore-title"
      onCancel={(e) => {
        e.preventDefault()
        if (!busy) onClose()
      }}
    >
      <form onSubmit={(e) => void submit(e)} onChange={() => report('')}>
        <h3 id="restore-title">{entry.dir ? '폴더' : '파일'} 복원</h3>
        <p className="muted small dialog-message">{entry.name}</p>
        <p className="small">원래 위치는 기록되지 않습니다. 복원할 폴더와 이름을 확인해 주세요.</p>
        <label>
          복원할 폴더
          <select
            value={dir}
            disabled={busy || (!folders && !loadError)}
            onChange={(e) => {
              setFolders(null)
              setLoadError('')
              setDir(e.target.value)
            }}
          >
            <option value={dir}>{dir}</option>
            {dir !== domain && <option value={dir.slice(0, dir.lastIndexOf('/'))}>↑ 상위 폴더</option>}
            {folders?.map((f) => (
              <option key={f} value={`${dir}/${f}`}>↳ {f}</option>
            ))}
          </select>
        </label>
        {!folders && !loadError && <p className="muted small" role="status">폴더를 불러오는 중…</p>}
        <label>
          복원할 이름
          <input
            ref={input}
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            readOnly={busy}
            autoCapitalize="none"
            spellCheck={false}
          />
        </label>
        {(loadError || notice) && <p className="error small" role="alert">{loadError || notice}</p>}
        <div className="dialog-actions">
          <button type="button" className="ghost" disabled={busy} onClick={onClose}>
            취소
          </button>
          <button type="submit" disabled={busy || !folders || !name.trim()}>
            {busy ? '복원 중…' : '복원'}
          </button>
        </div>
      </form>
    </dialog>
  )
}
