import { test } from 'node:test'
import assert from 'node:assert/strict'
import { restoreFolders, restoreName } from './restoring.ts'

test('the restore suggestion removes one trash timestamp and leaves the rest editable', () => {
  const stamp = '2026-12-26T01-02-03_'
  for (const name of ['보고서 #1.xlsx', 'old.txt-5xtbghp3ejsdzc4e', stamp + '작업']) {
    assert.equal(restoreName(stamp + name), name)
  }
  assert.equal(restoreName('옛 자료'), '옛 자료')
  assert.equal(restoreName(stamp), stamp)
})

test('the destination picker stays inside the domain the listing reports', () => {
  const domain = 'teams/design/proj'
  const folder = { dir: true, size: 0, mod_time: '', mode: '2770' }
  const listing = {
    domain, path: domain,
    entries: [
      { ...folder, name: '기록' },
      { ...folder, name: '.trash' },
      { ...folder, name: 'plan.txt', dir: false },
      { ...folder, name: 'shared', share: { owner: 'design', with: ['ops'] } },
    ],
  }
  assert.deepEqual(restoreFolders(listing, domain, domain), ['기록'])
  const path = domain + '/기록'
  const nested = restoreFolders({ ...listing, path }, path, domain)
  assert.ok(nested.includes('.trash')) // an ordinary subfolder with the same name
  assert.throws(() => restoreFolders(listing, domain, 'teams/design'))
  assert.throws(() => restoreFolders(listing, path, domain))
})
