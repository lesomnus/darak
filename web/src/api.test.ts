import { test } from 'node:test'
import assert from 'node:assert/strict'
import { registerHooks } from 'node:module'

// api.ts is written for Vite, which finds './types' without its extension.
registerHooks({
  resolve: (specifier, context, next) =>
    next(specifier === './types' ? './types.ts' : specifier, context),
})
const { api } = await import('./api.ts')

/** What a form shows, which is the error's message, for an answer. The sign-in's,
 *  where nothing else is said. */
async function told(status: number, body: object, ask = () => api.login('alice', 'pw') as Promise<unknown>): Promise<string> {
  const real = globalThis.fetch
  globalThis.fetch = async () => new Response(JSON.stringify(body), { status })
  try {
    await ask()
  } catch (e) {
    return (e as Error).message
  } finally {
    globalThis.fetch = real
  }
  throw new Error('it did not fail')
}

// A 403 is about a folder nearly everywhere, and this one is not: whoever is
// signing in would be told that it is somebody else's.
test('a request refused for where it came from says so, and not that a folder is closed', async () => {
  assert.equal(
    await told(403, { error: 'a page on another site asked for this, so it was not done', code: 'cross-origin' }),
    '다른 사이트에서 보낸 요청이라 처리하지 않았습니다. 이 주소를 직접 연 화면에서 다시 시도하세요.',
  )
  assert.match(await told(403, { error: 'not permitted' }), /^권한이 없습니다/)
  assert.equal(await told(503, { error: '서버의 말', code: 'sessions-open' }), '서버의 말')
})

// The password dialog shows the message as it is. The wait is the whole of what
// somebody there can act on, and the number is only in the server's sentence.
test('a password change that has to wait says how long', async () => {
  const wait = '비밀번호를 여러 번 틀렸습니다. 12초 뒤에 다시 시도해 주세요.'
  assert.equal(await told(429, { error: wait, code: 'wait' }, () => api.changePassword('old', 'a-new-password')), wait)
})

// A 401 is nearly everywhere that nobody is signed in. This one has a code,
// because the person is, and mistyped.
test('a wrong current password is said to be that, and an ended session that one', async () => {
  const change = () => api.changePassword('old', 'a-new-password')
  assert.equal(
    await told(401, { error: '지금 쓰는 비밀번호가 맞지 않습니다.', code: 'wrong-password' }, change),
    '지금 쓰는 비밀번호가 맞지 않습니다.',
  )
  assert.equal(await told(401, { error: 'session expired' }, change), '로그인이 필요합니다.')
})

test('restore asks for one move under the chosen name and requires a 204', async () => {
  const real = globalThis.fetch
  const source = 'teams/design/.trash/old #1%.txt'
  const dir = 'teams/design/회의 자료'
  const name = '보고서.txt'
  const calls: string[] = []
  globalThis.fetch = async (url, init) => {
    calls.push(`${init?.method} ${url}`)
    assert.deepEqual(JSON.parse(String(init?.body)), { dir, name })
    return new Response(null, { status: 204 })
  }
  try {
    await api.restore(source, dir, name)
    assert.deepEqual(calls, ['POST /api/restore/teams/design/.trash/old%20%231%25.txt'])
    globalThis.fetch = async () => new Response('<!doctype html>')
    await assert.rejects(api.restore(source, dir, name), /복원 결과/)
  } finally {
    globalThis.fetch = real
  }
})
