import type { ChooseOptions, ConfirmOptions } from './dialogs'
import { ApiError } from '../types.ts'

// Saving over a file somebody else may have saved meanwhile. The server keeps no
// locks and the last write wins (nas-design.md ADR-6), so what this adds is that
// it is not done unknowingly: a save names the version the text was made from,
// and one that is refused is put to the person.
//
// Kept apart from the editor so that this, which is pure, can be tested under
// Node.

/** What to do about a file that was changed since it was opened. */
export type ConflictAnswer = 'overwrite' | 'reload' | 'cancel'

/**
 * What the person is asked, and in which words. `openable` is false once the
 * current version has turned out not to be: it was deleted, or is no longer text.
 */
export function conflictQuestion(name: string, openable: boolean): ChooseOptions<ConflictAnswer> {
  if (!openable) {
    return {
      title: '현재 버전을 열 수 없습니다',
      message:
        `${name} 파일이 지워졌거나 편집기로 열 수 없는 내용으로 바뀌었습니다. ` +
        '여기서 고친 내용은 그대로 있습니다.\n' +
        '그래도 저장하면 이 내용으로 저장합니다. 그 자리에 있던 판본은 휴지통으로 갑니다.',
      cancelLabel: '계속 편집',
      choices: [{ value: 'overwrite', label: '그래도 저장' }],
    }
  }
  return {
    title: '다른 곳에서 바뀐 파일입니다',
    message:
      `연 뒤에 다른 사람이나 다른 프로그램이 ${name} 파일을 바꾸거나 지웠습니다.\n` +
      '그래도 저장하면 그쪽에서 바꾼 판본은 휴지통으로 갑니다. ' +
      '현재 버전을 열면 여기서 고친 내용은 사라집니다.',
    cancelLabel: '계속 편집',
    choices: [
      { value: 'reload', label: '버리고 현재 버전 열기', danger: true },
      { value: 'overwrite', label: '그래도 저장' },
    ],
  }
}

/**
 * What the person is asked before edits that were not saved are let go of,
 * whichever way they are leaving them. `names` are the files, of which there is
 * at least one.
 */
export function discardQuestion(names: string[]): ConfirmOptions {
  const others = names.length - 1
  return {
    title: '저장하지 않은 변경이 있습니다',
    message: `${names[0]}${others > 0 ? ` 외 ${others}개 파일` : ''}에서 고친 내용이 사라집니다.`,
    cancelLabel: '계속 편집',
    confirmLabel: '버리기',
    danger: true,
  }
}

/**
 * The tag as If-Match can carry it, or undefined when there is none.
 *
 * If-Match compares strongly, and a weak tag never matches. The server makes
 * only strong ones, so a weak one is its own with a mark a proxy added when it
 * compressed the answer, and what is under the mark still names the version.
 */
export function matchable(tag: string | null): string | undefined {
  return tag?.replace(/^W\//, '') || undefined
}

export interface SaverParts {
  /** The text as it is now. */
  read: () => string
  /** Stores text, answering the tag of what was stored. */
  put: (text: string, ifMatch: string | undefined) => Promise<string | null>
  /** Asks, with `openable` as conflictQuestion takes it. */
  ask: (openable: boolean) => Promise<ConflictAnswer>
  /** Puts the current version in the editor, answering its tag. It throws, with
   *  the edit left alone, when that cannot be done. */
  reload: () => Promise<string | null>
  /** Told what was stored, which may be behind what has been typed since. */
  stored: (text: string) => void
}

/**
 * Returns a save function for a file opened as `tag`.
 *
 * One save runs at a time. The keyboard can ask for a second while the first is
 * on its way, and that would name a version the first is just replacing: the
 * file would be reported as changed elsewhere by the person's own save. It joins
 * the first instead, which goes again if there is newer text by then.
 */
export function createSaver(tag: string | null, parts: SaverParts): () => Promise<void> {
  let running: Promise<void> | null = null
  let again = false

  /** Reports whether the text was stored. */
  async function once(text: string): Promise<boolean> {
    const ifMatch = matchable(tag)
    try {
      tag = await parts.put(text, ifMatch)
    } catch (e) {
      // Without If-Match there was no condition to fail, so a 412 is then not
      // this server's answer and asking again would not change it.
      if (ifMatch === undefined || !(e instanceof ApiError && e.status === 412)) throw e
      let answer = await parts.ask(true)
      if (answer === 'reload') {
        try {
          tag = await parts.reload()
          return false
        } catch {
          answer = await parts.ask(false)
        }
      }
      if (answer !== 'overwrite') return false
      tag = await parts.put(text, undefined)
    }
    parts.stored(text)
    return true
  }

  async function run(): Promise<void> {
    for (;;) {
      again = false
      const text = parts.read()
      if (!(await once(text)) || !again || parts.read() === text) return
    }
  }

  return () => {
    if (running) {
      again = true
      return running
    }
    running = run().finally(() => {
      running = null
    })
    return running
  }
}
