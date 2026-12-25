import { test } from 'node:test'
import assert from 'node:assert/strict'
import { DEFAULT_DAYS, LASTS, explainKey, keyName, nameProblem, untilText } from './keys.ts'

test('a name is taken as people write one', () => {
  assert.equal(keyName('  Backup Script '), 'backup-script')
  assert.equal(keyName('nas_backup.v2'), 'nas-backup-v2')
  assert.equal(nameProblem(keyName('Backup  Script'), []), '')
})

test('a name the service would refuse is refused while typing', () => {
  for (const bad of ['백업', '2nd', '-x', 'x-', 'a/b', 'a'.repeat(49)]) {
    assert.notEqual(nameProblem(keyName(bad), []), '', bad)
  }
  assert.match(nameProblem('backup', ['backup']), /이미/)
  // Nothing typed yet is not a mistake.
  assert.equal(nameProblem('', []), '')
})

test('every code the server answers has words here', () => {
  for (const code of ['unlinked', 'name', 'taken', 'waiting', 'unavailable', 'denied', 'lapsed', 'somebody-else', 'somebody-else-not-ended', 'none']) {
    assert.notEqual(explainKey(code, 'raw'), 'raw', code)
  }
  assert.match(explainKey('refused', 'you already have a key called that'), /이름/)
  assert.match(explainKey('refused', 'something new'), /something new/)
  assert.equal(explainKey('', 'raw'), 'raw')
})

// It still works, so whoever reads this has something left to do about it.
test('a key that could not be ended is not said to have been', () => {
  assert.match(explainKey('somebody-else', 'raw'), /다른 회사 계정으로 승인했습니다.*폐기했습니다/)
  const not = explainKey('somebody-else-not-ended', 'raw')
  assert.match(not, /다른 회사 계정으로 승인했습니다/)
  assert.match(not, /폐기하지 못했/)
  assert.match(not, /승인한 계정.*폐기해 주세요/)
  assert.doesNotMatch(not, /폐기했습니다/)
})

test('an end that is near says how near', () => {
  const now = new Date('2026-12-19T00:00:00Z')
  assert.equal(untilText(undefined, now), '만료 없음')
  assert.equal(untilText('2026-12-18T00:00:00Z', now), '만료됨')
  assert.match(untilText('2026-12-22T00:00:00Z', now), /3일 남음/)
  assert.doesNotMatch(untilText('2027-03-19T00:00:00Z', now), /남음/)
})

test('the default is one of the choices', () => {
  assert.ok(LASTS.some((v) => v.days === DEFAULT_DAYS))
})
