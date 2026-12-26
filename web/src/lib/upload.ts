import { api, uploadFile } from '../api.ts'
import { ApiError } from '../types.ts'
import type { UploadPlan } from './uploadPlan.ts'

export interface UploadProgress {
  /** Bytes sent across every file so far. Includes partial transfers. */
  sent: number
  total: number
  /** Files dealt with, including failures and files below a failed folder. */
  filesDone: number
  filesTotal: number
  /** What is being sent right now, for the status line. */
  current: string
}

export interface UploadFailure {
  rel: string
  message: string
}

// Three at a time. The helper multiplexes one user's requests, so a slow large
// file does not hold up the small ones behind it; more than this mostly adds
// contention on the same disk and the same uplink.
const CONCURRENCY = 3
const server = { mkdir: api.mkdir, modeInfo: api.modeInfo, uploadFile }

/**
 * Sends a plan into `base`. Directories first, in order; then files, a few at a
 * time. A directory that already exists is fine (that is a merge); any other
 * failure is recorded against what it was for, and the rest carries on — one
 * unreadable file should not cost the other two thousand.
 *
 * Aborting the signal stops everything in flight and starts nothing new.
 */
export async function runUpload(
  base: string,
  plan: UploadPlan,
  onProgress: (p: UploadProgress) => void,
  signal: AbortSignal,
  target = server,
): Promise<UploadFailure[]> {
  const failures: UploadFailure[] = []
  const failedDirs = new Set<string>()
  const total = plan.files.reduce((n, f) => n + f.file.size, 0)
  let sent = 0
  let filesDone = 0
  const report = (current: string) => {
    onProgress({ sent, total, filesDone, filesTotal: plan.files.length, current })
  }

  // Only report the first folder we couldn't make, once for the whole subtree.
  const blocked = (rel: string) => {
    if (failedDirs.size === 0) return false
    for (let i = rel.indexOf('/'); i >= 0; i = rel.indexOf('/', i + 1)) {
      if (failedDirs.has(rel.slice(0, i))) return true
    }
    return false
  }

  async function ensureDir(path: string) {
    try {
      await target.mkdir(path, signal)
    } catch (e) {
      if (signal.aborted || !(e instanceof ApiError && e.status === 409)) throw e
      // A file gets the same 409 as a folder. Check just its type without
      // downloading its contents — an empty folder has no later PUT to fail.
      if (!(await target.modeInfo(path, signal)).dir) {
        throw new Error('같은 이름의 파일이 있어 폴더를 만들 수 없습니다.')
      }
    }
  }

  for (const dir of plan.dirs) {
    if (signal.aborted) return failures
    if (blocked(dir)) continue
    report(dir + '/')
    try {
      await ensureDir(`${base}/${dir}`)
    } catch (e) {
      if (signal.aborted) return failures
      failedDirs.add(dir)
      failures.push({ rel: dir + '/', message: messageOf(e) })
    }
  }

  // Take one item before yielding, without shifting the rest of a large queue.
  let next = 0
  async function worker() {
    while (!signal.aborted) {
      const item = plan.files[next++]
      if (!item) return
      const { rel, file } = item
      if (!blocked(rel)) {
        // XHR reports a cumulative count per request. Only the difference is
        // new, even when the final byte count comes again on load.
        let loaded = 0
        report(rel)
        try {
          await target.uploadFile(
            `${base}/${rel}`,
            file,
            (n) => {
              sent += n - loaded
              loaded = n
              report(rel)
            },
            signal,
          )
          // A success accounts for the whole body even if the final progress
          // event was missing. For a failure only the reported bytes count.
          sent += file.size - loaded
        } catch (e) {
          if (signal.aborted) return
          failures.push({ rel, message: messageOf(e) })
        }
      }
      filesDone++
      report(rel)
    }
  }

  await Promise.all(Array.from({ length: Math.min(CONCURRENCY, plan.files.length) }, worker))
  return failures
}

function messageOf(e: unknown): string {
  return e instanceof Error ? e.message : '올리지 못했습니다.'
}
