import { useCallback, useEffect, useRef, useState } from 'react'
import type { LiveProgress, PodStatus } from '../types'

/**
 * Following a live change as each pod applies it.
 *
 * A change made from the web is written to the live layer at once; what takes
 * time is every pod that serves data merging it and applying it — the web pod's
 * accounts, the SMB pod's accounts, tdbsam, mounts, and closing the SMB
 * sessions of anyone whose access narrowed. Each pod reports the generation it
 * applied, and the server streams those reports. So this shows what actually
 * happened where, not a spinner and a guess.
 */
export function useLiveProgress(onApplied?: () => void) {
  const [progress, setProgress] = useState<LiveProgress | null>(null)
  const es = useRef<EventSource | null>(null)
  const applied = useRef(onApplied)
  applied.current = onApplied

  useEffect(() => () => es.current?.close(), [])

  const follow = useCallback((generation: number) => {
    es.current?.close()
    setProgress({ stage: 'pending', generation, pods: [] })
    const src = new EventSource(`/api/teams/status?generation=${generation}`)
    es.current = src
    src.onmessage = (ev) => {
      try {
        const p = JSON.parse(ev.data) as LiveProgress
        setProgress(p)
        if (p.stage !== 'pending') {
          src.close()
          if (p.stage === 'applied') applied.current?.()
        }
      } catch {
        // A malformed frame is skipped; the next one replaces the state anyway.
      }
    }
    // The stream ends at the server's deadline and EventSource would reconnect
    // and start over; the last state shown is the honest one, so stop there.
    src.onerror = () => src.close()
  }, [])

  return { progress, follow, clear: () => setProgress(null) }
}

const STAGE_TEXT: Record<LiveProgress['stage'], string> = {
  pending: '반영하는 중입니다…',
  applied: '모든 곳에 반영되었습니다.',
  failed: '반영하지 못한 곳이 있습니다.',
  unknown: '기록했습니다. 반영 상태를 보고하는 곳이 없어 확인할 수는 없습니다.',
}

export function LiveProgressCard({ progress }: { progress: LiveProgress }) {
  const tone = progress.stage === 'failed' ? 'error' : 'notice'
  return (
    <div className={`live-progress ${tone}`} role="status" aria-live="polite">
      <p>
        {STAGE_TEXT[progress.stage]}{' '}
        <span className="muted small">#{progress.generation}</span>
      </p>
      {progress.pods.length > 0 && (
        <ul className="pods">
          {progress.pods.map((p) => (
            <PodLine key={p.name} pod={p} generation={progress.generation} />
          ))}
        </ul>
      )}
    </div>
  )
}

/** One pod: has it reached the generation, did it work, whose sessions closed. */
export function PodLine({ pod, generation }: { pod: PodStatus; generation?: number }) {
  const reached = generation === undefined || pod.generation >= generation
  const state = !reached ? 'pending' : pod.ok ? 'ok' : 'failed'
  return (
    <li data-state={state}>
      <span className="pod-mark" aria-hidden>
        {state === 'ok' ? '✓' : state === 'failed' ? '✗' : '…'}
      </span>
      <strong>{podLabel(pod.name)}</strong>
      <span className="muted small"> #{pod.generation}</span>
      {state === 'failed' && pod.error && <span className="small"> — {pod.error}</span>}
      {reached && pod.closed_sessions && pod.closed_sessions.length > 0 && (
        <span className="small"> · SMB 세션 종료: {pod.closed_sessions.join(', ')}</span>
      )}
    </li>
  )
}

function podLabel(name: string): string {
  if (name.includes('smb')) return `SMB (${name})`
  if (name === 'darak') return `웹 (${name})`
  return name
}
