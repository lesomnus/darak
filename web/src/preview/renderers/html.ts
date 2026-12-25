import { injectCSP } from '../csp'
import type { RenderCtx, RendererModule } from '../registry'

// Rendering an HTML file — the one genuinely dangerous view, so it is opt-in
// (never the default) and locked down hard.
//
// The file goes into an <iframe sandbox> with NO allow-scripts and NO
// allow-same-origin: the content lands in a unique opaque origin where scripts
// cannot run and cannot reach this page's DOM or cookies. A <meta> CSP of
// default-src 'none' inside it blocks any outbound load (trackers, beacons), so
// what shows is an inert visual of the markup and inline CSS.
//
// Small files go in via srcdoc; larger ones via a blob: URL src, because
// stuffing hundreds of KB into a DOM attribute is what makes the browser
// struggle. Either way the sandbox is what provides the isolation, not the
// delivery mechanism.
const SRCDOC_MAX = 256 * 1024

const mod: RendererModule = {
  async mount(ctx: RenderCtx) {
    const bytes = await ctx.fetchBytes()
    const html = injectCSP(await bytes.text())

    const note = document.createElement('p')
    note.className = 'muted small'
    note.textContent =
      '샌드박스에서 렌더합니다 — 스크립트와 외부 요청은 차단됩니다(레이아웃·인라인 CSS만).'

    let blobUrl: string | null = null
    if (html.length > SRCDOC_MAX) {
      // The charset is said because a blob: document without one takes whatever
      // the file declares, and in another encoding the bytes ahead of the policy
      // need not read as what injectCSP saw.
      blobUrl = URL.createObjectURL(new Blob([html], { type: 'text/html;charset=utf-8' }))
    }

    const draw = () => {
      const frame = document.createElement('iframe')
      frame.className = 'preview-frame'
      // Empty sandbox: no scripts, no same-origin, no top navigation, no forms.
      frame.setAttribute('sandbox', '')
      frame.setAttribute('referrerpolicy', 'no-referrer')
      if (blobUrl) frame.src = blobUrl
      else frame.srcdoc = html

      // A link in the page is stopped by the interface's own frame-src
      // (internal/ui), so no request leaves, but the browser puts its error page
      // where the preview was. The first load is the file; any other is that, and
      // the file is drawn again. In a new frame, because the old one's history
      // would otherwise be in the way of the Back button.
      let loaded = false
      frame.addEventListener('load', () => {
        if (!loaded) {
          loaded = true
          return
        }
        current = draw()
        frame.replaceWith(current)
      })
      return frame
    }
    let current = draw()

    ctx.el.appendChild(note)
    ctx.el.appendChild(current)

    return () => {
      current.remove()
      note.remove()
      if (blobUrl) URL.revokeObjectURL(blobUrl)
    }
  },
}

export default mod
