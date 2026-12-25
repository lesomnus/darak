import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createUnsaved } from './unsaved.ts'

/** Stands for the window: whether leaving it would raise the browser's prompt,
 *  and whether anything is listening at all. */
function page() {
  const target = new EventTarget()
  let listeners = 0
  return {
    target: {
      addEventListener: (type: string, fn: (e: Event) => void) => {
        listeners++
        target.addEventListener(type, fn)
      },
      removeEventListener: (type: string, fn: (e: Event) => void) => {
        listeners--
        target.removeEventListener(type, fn)
      },
    },
    listeners: () => listeners,
    asks: () => !target.dispatchEvent(new Event('beforeunload', { cancelable: true })),
  }
}

/** An editor that can be typed in, and that tells of it as the real one does. */
function editor(unsaved: ReturnType<typeof createUnsaved>, path: string) {
  let text = 'opened'
  const differs = () => text !== 'opened'
  unsaved.watch(path, differs)
  return {
    type: (now: string) => {
      text = now
      unsaved.changed(path)
    },
    /** Changed with nobody told yet. */
    slip: (now: string) => {
      text = now
    },
  }
}

test('leaving is asked about only while something is unsaved', () => {
  const p = page()
  const unsaved = createUnsaved(p.target)
  const a = editor(unsaved, 'a.txt')
  assert.equal(p.listeners(), 0)
  assert.equal(p.asks(), false)
  a.type('edited')
  assert.equal(p.asks(), true)
  assert.deepEqual(unsaved.paths(), ['a.txt'])
  a.type('opened')
  assert.equal(p.asks(), false)
  assert.deepEqual(unsaved.paths(), [])
  // Not merely quiet: a page that listens can be kept out of the back/forward cache.
  assert.equal(p.listeners(), 0)
})

test('one editor being saved does not speak for another', () => {
  const p = page()
  const unsaved = createUnsaved(p.target)
  const a = editor(unsaved, 'a.txt')
  const b = editor(unsaved, 'b.txt')
  a.type('edited')
  b.type('edited')
  assert.equal(p.listeners(), 1)
  assert.deepEqual(unsaved.paths(), ['a.txt', 'b.txt'])
  a.type('opened')
  assert.equal(p.asks(), true)
  assert.deepEqual(unsaved.paths(), ['b.txt'])
  b.type('opened')
  assert.equal(p.listeners(), 0)
})

test('the editor is asked at that moment, not remembered', () => {
  const p = page()
  const unsaved = createUnsaved(p.target)
  const a = editor(unsaved, 'a.txt')
  a.slip('edited')
  assert.deepEqual(unsaved.paths(), ['a.txt'])
  a.type('edited')
  a.slip('opened')
  assert.deepEqual(unsaved.paths(), [])
  assert.equal(p.asks(), false)
})

test('an editor that is gone has nothing unsaved', () => {
  const p = page()
  const unsaved = createUnsaved(p.target)
  const a = editor(unsaved, 'a.txt')
  a.type('edited')
  unsaved.watch('a.txt', null)
  assert.deepEqual(unsaved.paths(), [])
  assert.equal(p.listeners(), 0)
})
