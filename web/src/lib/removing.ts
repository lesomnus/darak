import type { ConfirmOptions } from './dialogs'
import { ApiError, type Entry } from '../types.ts'

// What a delete says before and after. In the trash it is for good, and for a
// folder there it takes everything inside along, which the name in the question
// does not show.

/** The question a delete asks first. */
export function removeQuestion(entry: Pick<Entry, 'name' | 'dir'>, inTrash: boolean): ConfirmOptions {
  if (!inTrash) {
    return {
      title: '휴지통으로 보낼까요?',
      message: `"${entry.name}"을(를) 휴지통으로 보냅니다.`,
      confirmLabel: '휴지통으로',
    }
  }
  return {
    title: '완전히 지울까요?',
    message: entry.dir
      ? `"${entry.name}" 폴더와 그 안에 있는 것을 모두 되돌릴 수 없이 지웁니다.`
      : `"${entry.name}"을(를) 되돌릴 수 없이 지웁니다.`,
    danger: true,
    confirmLabel: '완전히 지우기',
  }
}

/**
 * What a delete that failed says.
 *
 * A folder in the trash is the one that can fail half way: what could go has
 * gone, and the rest is still there. The usual words for a status are about a
 * request that did nothing, and a 409 there would be about a name.
 */
export function removeFailure(e: unknown, entry: Pick<Entry, 'dir'>, inTrash: boolean): string {
  const said = e instanceof Error ? e.message : '지우지 못했습니다.'
  if (inTrash && e instanceof ApiError && e.code === 'through-a-link') {
    return (
      '휴지통이나 그 위의 폴더가 다른 곳을 가리키는 링크로 바뀌어 있어 지우지 않았습니다. ' +
      '관리자에게 알려주세요.'
    )
  }
  if (!inTrash || !entry.dir) return said
  const again = '다시 지우면 남은 것부터 이어서 지웁니다.'
  // No answer at all, or a proxy that gave up waiting for one.
  if (!(e instanceof ApiError) || e.status === 0 || e.status === 502 || e.status === 504) {
    return `폴더를 지우는 중에 연결이 끊겼습니다. ${again}`
  }
  // In the trash the path is longer than it was, by the trash and the date, and
  // for a very deep folder that can be too long. A folder directly in the trash
  // has no renaming here, and a shorter name for it may not be enough. Those
  // inside it do have it.
  if (e.code === 'name-too-long') {
    return (
      '경로가 너무 길어 폴더를 다 지우지 못했습니다. ' +
      '이 폴더를 열어 안쪽 폴더의 이름을 짧게 바꾼 뒤, 돌아와 다시 지워 주세요.'
    )
  }
  switch (e.status) {
    case 403:
      return '폴더를 다 지우지 못했습니다. 지울 권한이 없는 것은 폴더와 함께 남아 있습니다.'
    case 409:
      return (
        '폴더를 다 지우지 못했습니다. 다른 팀과 공유 중인 폴더가 안에 있거나, ' +
        '지우는 동안 새 파일이 들어왔습니다.'
      )
    case 401:
    case 404:
    case 503:
      return said
    default:
      return `폴더를 다 지우지 못했습니다. ${again}`
  }
}
