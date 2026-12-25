import { test } from 'node:test'
import assert from 'node:assert/strict'
import { formatShareUntil, isTrash } from './format.ts'

// The server is told the instant a share ends — the start of the day after the
// last one — and the interface shows that last day, the one the roster names.
test('a share shows the day the roster names, not the day after', () => {
  const end = new Date(2027, 3, 1, 0, 0, 0) // local midnight, 2027-04-01
  const last = new Intl.DateTimeFormat('ko-KR', { year: 'numeric', month: 'numeric', day: 'numeric' })
    .format(new Date(2027, 2, 31))
  assert.equal(formatShareUntil(end.toISOString()), last)
})

test('an unparseable end shows nothing rather than "Invalid Date"', () => {
  assert.equal(formatShareUntil('soon'), '')
})

test("only a domain's own trash is the trash", () => {
  assert.equal(isTrash('homes/alice/.trash', 'homes/alice'), true)
  assert.equal(isTrash('teams/design/.trash', 'teams/design'), true)
  // Just a folder that somebody, or some other tool, gave that name.
  assert.equal(isTrash('teams/design/sub/.trash', 'teams/design'), false)
  // A folder that was deleted, opened to look inside.
  assert.equal(isTrash('teams/design/.trash/old', 'teams/design'), false)
  assert.equal(isTrash('teams/design', 'teams/design'), false)
})

test('a shared folder has a trash of its own', () => {
  assert.equal(isTrash('teams/design/joint/.trash', 'teams/design/joint'), true)
  assert.equal(isTrash('teams/design/joint/sub/.trash', 'teams/design/joint'), false)
})

test('until the server has said the domain, the path decides', () => {
  assert.equal(isTrash('homes/alice/.trash', null), true)
  assert.equal(isTrash('teams/design/sub/.trash', null), false)
  assert.equal(isTrash('.trash', null), false)
  assert.equal(isTrash('', null), false)
})
