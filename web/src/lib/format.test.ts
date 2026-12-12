import { test } from 'node:test'
import assert from 'node:assert/strict'
import { formatShareUntil } from './format.ts'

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
