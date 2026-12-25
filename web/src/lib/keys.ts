/** What the key pages say, apart from the pages so that it can be tested. */

/** Kept in step with token.Name and token.MaxName on the server. */
const NAME = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/
const MAX_NAME = 48

/** How long a key lasts. There is no "forever": a key nobody has to think about
 *  again is one nobody remembers to end. */
export const LASTS = [
  { days: 7, label: '7일' },
  { days: 30, label: '30일' },
  { days: 90, label: '90일' },
  { days: 365, label: '1년' },
]

export const DEFAULT_DAYS = 90

/** What somebody typed, as the name it would be. Spaces and capitals are how
 *  people write names and not a mistake to be told about. */
export function keyName(typed: string): string {
  return typed
    .trim()
    .toLowerCase()
    .replace(/[\s_.-]+/g, '-')
}

/** Why a name cannot be used, or '' if it can. */
export function nameProblem(name: string, taken: readonly string[]): string {
  if (name === '') return ''
  if (!NAME.test(name)) return '영문 소문자로 시작하고, 영문 소문자·숫자·하이픈(-)만 쓸 수 있습니다.'
  if (name.length > MAX_NAME) return `${MAX_NAME}자까지 쓸 수 있습니다.`
  if (taken.includes(name)) return '같은 이름의 토큰이 이미 있습니다.'
  return ''
}

/** What went wrong, for the code the server gave it. */
export function explainKey(code: string, fallback: string): string {
  switch (code) {
    case 'unlinked':
      return '회사 계정으로 한 번 로그인하면 토큰을 만들 수 있습니다.'
    case 'name':
      return '쓸 수 없는 이름입니다.'
    case 'taken':
      return '같은 이름의 토큰이 이미 있습니다.'
    case 'waiting':
      return '승인을 기다리는 토큰이 너무 많습니다. 15분쯤 뒤에 다시 해 주세요.'
    case 'unavailable':
      return '지금은 토큰을 관리하는 서비스에 연결할 수 없습니다. 잠시 뒤에 다시 해 주세요.'
    case 'denied':
      return '승인하지 않아 토큰을 만들지 않았습니다.'
    case 'lapsed':
      return '승인 시간이 지났습니다. 다시 만들어 주세요.'
    case 'somebody-else':
      return '지금 로그인한 계정이 아닌 다른 회사 계정으로 승인했습니다. 만들어진 토큰은 폐기했습니다.'
    case 'somebody-else-not-ended':
      return '지금 로그인한 계정이 아닌 다른 회사 계정으로 승인했습니다. 만들어진 토큰을 지금은 폐기하지 못했고, 잠시 뒤에 한 번 더 시도합니다. 승인한 계정의 토큰 목록에 아직 남아 있으면 그 계정에서 폐기해 주세요.'
    case 'refused':
      // The service's own sentence for the one that happens: names are unique
      // across every app, and the others' keys are not ours to list.
      return fallback.includes('already have a key')
        ? '같은 이름의 토큰이 이미 있습니다. 다른 앱에서 만든 토큰과도 이름이 겹칠 수 없습니다.'
        : `토큰을 만들지 못했습니다: ${fallback}`
    case 'none':
      return '이미 폐기된 토큰입니다.'
    default:
      return fallback
  }
}

/** When a key stops, as a person plans by it. */
export function untilText(expires: string | undefined, now: Date): string {
  if (!expires) return '만료 없음'
  const end = new Date(expires)
  const days = Math.ceil((end.getTime() - now.getTime()) / 86_400_000)
  if (days <= 0) return '만료됨'
  const on = end.toLocaleDateString('ko-KR')
  return days <= 14 ? `${on}까지 (${days}일 남음)` : `${on}까지`
}
