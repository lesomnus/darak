import { test } from 'node:test'
import assert from 'node:assert/strict'
import { describePath, formatShareUntil, hasRowMenu, iconFor, isTrash, segmentLabel } from './format.ts'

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

const trashDir = { name: '.trash', dir: true }

test('only the trash of the domain has the icon of the trash', () => {
  assert.equal(iconFor(trashDir, 'homes/alice/.trash', 'homes/alice'), 'trash')
  assert.equal(iconFor(trashDir, 'homes/alice/browser/.trash', 'homes/alice'), 'folder')
  assert.equal(iconFor(trashDir, 'teams/design/.trash', 'teams/design'), 'trash')
  assert.equal(iconFor(trashDir, 'teams/design/sub/.trash', 'teams/design'), 'folder')
  assert.equal(iconFor(trashDir, 'teams/design/joint/.trash', 'teams/design/joint'), 'trash')
  // A search hit or anything else that comes without a domain.
  assert.equal(iconFor(trashDir, 'homes/alice/.trash', null), 'trash')
  assert.equal(iconFor(trashDir, 'homes/alice/browser/.trash', null), 'folder')
})

test('only the trash of the domain is called the trash in the breadcrumbs', () => {
  const last = (path: string, domain: string | null) => {
    const parts = path.split('/')
    return segmentLabel(parts[parts.length - 1]!, parts.length - 1, parts, 'alice', domain)
  }
  assert.equal(last('homes/alice/.trash', 'homes/alice'), '휴지통')
  assert.equal(last('homes/alice/browser/.trash', 'homes/alice'), '.trash')
  assert.equal(last('teams/design/.trash', 'teams/design'), '휴지통')
  assert.equal(last('teams/design/sub/.trash', 'teams/design'), '.trash')
  assert.equal(last('teams/design/joint/.trash', 'teams/design/joint'), '휴지통')
  assert.equal(last('homes/alice/.trash', null), '휴지통')
  assert.equal(last('homes/alice/browser/.trash', null), '.trash')
})

test('the trash keeps its name in the crumb above a folder that was deleted', () => {
  const parts = ['homes', 'alice', '.trash', 'old', '.trash']
  assert.equal(segmentLabel('.trash', 2, parts, 'alice', 'homes/alice'), '휴지통')
  assert.equal(segmentLabel('.trash', 4, parts, 'alice', 'homes/alice'), '.trash')
})

test('a saved place is called the trash by its path', () => {
  assert.equal(describePath('homes/alice/.trash', 'alice').name, '휴지통')
  assert.equal(describePath('homes/alice/browser/.trash', 'alice').name, '.trash')
})

test('a folder merely named .trash has a menu, and the trash has none', () => {
  assert.equal(hasRowMenu(trashDir, 'homes/alice/browser/.trash', 'homes/alice'), true)
  assert.equal(hasRowMenu(trashDir, 'homes/alice/.trash', 'homes/alice'), false)
  assert.equal(hasRowMenu(trashDir, 'teams/design/sub/.trash', 'teams/design'), true)
  assert.equal(hasRowMenu(trashDir, 'teams/design/.trash', 'teams/design'), false)
  assert.equal(hasRowMenu(trashDir, 'teams/design/joint/.trash', 'teams/design/joint'), false)
  // A file of that name is a file.
  assert.equal(hasRowMenu({ dir: false }, 'homes/alice/.trash', 'homes/alice'), true)
})
