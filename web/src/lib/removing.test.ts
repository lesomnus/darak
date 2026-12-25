import { test } from 'node:test'
import assert from 'node:assert/strict'
import { ApiError } from '../types.ts'
import { removeFailure, removeQuestion } from './removing.ts'

const folder = { name: '옛 자료', dir: true }
const file = { name: 'a.txt', dir: false }

test('deleting a folder for good says that what is in it goes too', () => {
  const q = removeQuestion(folder, true)
  assert.match(q.message ?? '', /"옛 자료" 폴더와 그 안에 있는 것을 모두 되돌릴 수 없이/)
  assert.equal(q.danger, true)
  // A file has nothing in it, and what goes to the trash can be had back.
  assert.doesNotMatch(removeQuestion(file, true).message ?? '', /폴더/)
  assert.equal(removeQuestion(folder, false).danger, undefined)
  assert.doesNotMatch(removeQuestion(folder, false).message ?? '', /되돌릴 수 없이/)
})

test('a folder that could not be removed whole says that part of it is left, and why', () => {
  const said = (status: number) => removeFailure(new ApiError(status, 'x'), folder, true)
  assert.match(said(403), /다 지우지 못했습니다.*권한이 없는/)
  assert.match(said(409), /다 지우지 못했습니다.*공유 중인/)
  // It is no argument about a name, which is what a 409 is elsewhere.
  assert.doesNotMatch(said(409), /같은 이름/)
  assert.match(said(500), /다시 지우면/)
})

test('a removal whose answer never came can be asked for again', () => {
  for (const e of [new TypeError('Failed to fetch'), new ApiError(504, 'x'), new ApiError(502, 'x')]) {
    assert.match(removeFailure(e, folder, true), /연결이 끊겼습니다.*이어서/)
  }
})

test('a path that is too long is not something that deleting again gets past', () => {
  const said = removeFailure(new ApiError(400, 'name too long', 'name-too-long'), folder, true)
  assert.match(said, /경로가 너무 길어.*안쪽 폴더의 이름을 짧게 바꾼/)
  assert.doesNotMatch(said, /이어서/)
})

test('a trash that is a link removes nothing, and says so for a file as well', () => {
  const e = new ApiError(400, 'the path goes through a link', 'through-a-link')
  for (const entry of [file, folder]) {
    const said = removeFailure(e, entry, true)
    assert.match(said, /링크.*지우지 않았습니다/)
    assert.doesNotMatch(said, /이어서/)
  }
})

test('any other failed delete keeps the words it had', () => {
  const e = new ApiError(403, '권한이 없습니다.')
  assert.equal(removeFailure(e, file, true), e.message)
  assert.equal(removeFailure(e, folder, false), e.message)
  assert.equal(removeFailure(new ApiError(404, '찾을 수 없습니다.'), folder, true), '찾을 수 없습니다.')
})
