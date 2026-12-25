import * as monaco from 'monaco-editor'
// The worker paths deliberately DROP the classic `esm/vs/` prefix.
//
// monaco-editor 0.56 added an exports map with `"./*.js": "./esm/vs/*.js"`, so
// the specifier every Monaco+Vite guide still shows —
// `monaco-editor/esm/vs/editor/editor.worker.js` — now resolves to a DOUBLED
// `./esm/vs/esm/vs/...` that does not exist. rolldown honours the exports map
// strictly (old esbuild-Vite resolved the file directly and hid the bug), so
// the correct specifier is `monaco-editor/editor/editor.worker.js`, which the
// map rewrites back to `./esm/vs/editor/editor.worker.js`.
//
// `?worker` makes Vite bundle each worker LOCALLY — no CDN. That matters more
// here than usual: the whole project is arranged so a clean build needs nothing
// fetched at runtime, and a CDN worker would quietly break that (and fail on a
// VPN-only deployment).
import editorWorker from 'monaco-editor/editor/editor.worker.js?worker'
import jsonWorker from 'monaco-editor/language/json/json.worker.js?worker'
import cssWorker from 'monaco-editor/language/css/css.worker.js?worker'
import htmlWorker from 'monaco-editor/language/html/html.worker.js?worker'
import tsWorker from 'monaco-editor/language/typescript/ts.worker.js?worker'

import { api } from '../../api'
import { createSaver } from '../../lib/saving'
import { binaryNotice, notUtf8Notice } from '../binary'
import { looksBinary } from '../bytes'
import { decodeForEdit, encodeForSave } from '../encoding'
import { language, type RenderCtx, type RendererModule } from '../registry'

// Save reuses PUT /api/files, the write protocol: temp file, fsync, the old
// inode linked into the trash, one rename. So a save is atomic and the previous
// version is recoverable. No locking (ADR-6, last-write-wins), but a save says
// which version it was made from, and asks before it replaces another.
;(self as unknown as { MonacoEnvironment: unknown }).MonacoEnvironment = {
  getWorker(_workerId: string, label: string) {
    switch (label) {
      case 'json':
        return new jsonWorker()
      case 'css':
      case 'scss':
      case 'less':
        return new cssWorker()
      case 'html':
      case 'handlebars':
      case 'razor':
        return new htmlWorker()
      case 'typescript':
      case 'javascript':
        return new tsWorker()
      default:
        return new editorWorker()
    }
  },
}

// Monaco's language ids overlap Shiki's but not exactly; an unknown id just
// renders as plain text, so only the ones that differ need mapping.
function monacoLang(lang: string): string {
  switch (lang) {
    case 'tsx':
    case 'jsx':
      return 'typescript'
    case 'bash':
      return 'shell'
    case 'hcl':
    case 'text':
      return 'plaintext'
    default:
      return lang
  }
}

const mod: RendererModule = {
  async mount(ctx: RenderCtx) {
    const bytes = await ctx.fetchBytes() // the whole file — you edit all of it
    const buf = new Uint8Array(await bytes.arrayBuffer())

    // Editing a binary as UTF-8 text and PUTting it back would corrupt the file.
    // Refuse rather than let a save mangle it — the same reason VS Code will not
    // open a binary in the text editor.
    if (looksBinary(buf)) {
      binaryNotice(ctx.el, '편집할')
      return () => ctx.el.replaceChildren()
    }

    // Text in another encoding is refused for the same reason, and told apart
    // because the person can see that it is text.
    const decoded = decodeForEdit(buf)
    if (decoded === null) {
      notUtf8Notice(ctx.el)
      return () => ctx.el.replaceChildren()
    }
    const { text: original } = decoded
    let { bom } = decoded

    const host = document.createElement('div')
    host.className = 'preview-editor'
    ctx.el.appendChild(host)

    const editor = monaco.editor.create(host, {
      value: original,
      language: monacoLang(language(ctx.file.ext, ctx.file.name)),
      theme: ctx.theme === 'dark' ? 'vs-dark' : 'vs',
      automaticLayout: true,
      minimap: { enabled: false },
      scrollBeyondLastLine: false,
      fontSize: 13,
    })

    // As the editor gives it back, which has one kind of line ending where the
    // file may have two: a file nobody touched is not an edited one.
    let saved = editor.getValue()
    // A disposed editor reads as empty. A save can outlast its editor, waiting
    // for the server or for an answer, and must not then store that.
    let last: string | null = null
    const read = () => last ?? editor.getValue()
    // The one answer to whether anything would be lost.
    const differs = () => read() !== saved

    const doSave = createSaver(bytes.etag, {
      read,
      put: (text, ifMatch) =>
        api.upload(
          ctx.file.path,
          new File([encodeForSave(text, bom)], ctx.file.name, { type: 'text/plain' }),
          ifMatch,
        ),
      ask: ctx.askConflict,
      // Fetched and decoded before anything is let go of: a version that cannot
      // be opened leaves the edit where it was.
      reload: async () => {
        const now = await ctx.fetchBytes()
        const buf = new Uint8Array(await now.arrayBuffer())
        const decoded = looksBinary(buf) ? null : decodeForEdit(buf)
        if (decoded === null) throw new Error('not text the editor can hold')
        if (last === null) {
          bom = decoded.bom
          editor.setValue(decoded.text)
          saved = editor.getValue()
          ctx.onEdited?.()
        }
        return now.etag
      },
      stored: (text) => {
        saved = text
        ctx.onEdited?.()
      },
    })
    // Ctrl/Cmd-S saves without leaving the keyboard. An action and not a command:
    // addCommand's shortcut is every editor's on the page, and the last one opened
    // has it, so in a workspace it saved another tab than the one typed in. An
    // action's is only for the editor that has the focus, and goes when it does.
    const shortcut = editor.addAction({
      id: 'darak.save',
      label: '저장',
      keybindings: [monaco.KeyMod.CtrlCmd | monaco.KeyCode.KeyS],
      run: () =>
        doSave().catch((e: unknown) =>
          ctx.onError(e instanceof Error ? e.message : '저장하지 못했습니다.'),
        ),
    })

    ctx.setDiffers?.(differs)
    const sub = editor.onDidChangeModelContent(() => ctx.onEdited?.())
    ctx.setSaver?.(doSave)

    return () => {
      ctx.setSaver?.(null)
      sub.dispose()
      shortcut.dispose()
      last = editor.getValue()
      editor.dispose()
      host.remove()
    }
  },
}

export default mod
