import { test } from 'node:test'
import assert from 'node:assert/strict'
import { ApiError } from '../types.ts'
import { signOutFailure, whoamiFailure } from './session.ts'

test('a server that says nobody is signed in is believed', () => {
  assert.equal(whoamiFailure(new ApiError(401, '로그인이 필요합니다.')), 'out')
  // A refusal is an answer too, and signing in as somebody else can change it.
  assert.equal(whoamiFailure(new ApiError(403, '권한이 없습니다.')), 'out')
})

test('a server that cannot check the session has not signed anybody out', () => {
  assert.equal(whoamiFailure(new ApiError(503, '지금 로그인을 확인할 수 없습니다.')), 'unchecked')
})

test('a network that is down says nothing about the session', () => {
  // What fetch rejects with when there is no response.
  assert.equal(whoamiFailure(new TypeError('Failed to fetch')), 'unchecked')
})

test('a server or a proxy that failed says nothing about the session', () => {
  assert.equal(whoamiFailure(new ApiError(500, '요청이 실패했습니다 (500)')), 'unchecked')
  assert.equal(whoamiFailure(new ApiError(502, '요청이 실패했습니다 (502)')), 'unchecked')
})

test('a sign-out the server could not finish is told in its words', () => {
  assert.equal(signOutFailure(new ApiError(503, '세션을 닫지 못했습니다.', 'sign-out-not-recorded')), '세션을 닫지 못했습니다.')
})

test('a sign-out that never got there says the browser may still be signed in', () => {
  assert.match(signOutFailure(new TypeError('Failed to fetch')), /남아 있을 수 있습니다/)
  // What a proxy answers has nothing to say about the session either.
  assert.match(signOutFailure(new ApiError(502, '요청이 실패했습니다 (502)')), /남아 있을 수 있습니다/)
})
