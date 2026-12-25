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

test('leaving is asked about only while something is unsaved', () => {
  const p = page()
  const tell = createUnsaved(p.target)
  assert.equal(p.listeners(), 0)
  assert.equal(p.asks(), false)
  tell('pane', true)
  assert.equal(p.asks(), true)
  tell('pane', false)
  assert.equal(p.asks(), false)
  // Not merely quiet: a page that listens can be kept out of the back/forward cache.
  assert.equal(p.listeners(), 0)
})

test('one editor being saved does not speak for another', () => {
  const p = page()
  const tell = createUnsaved(p.target)
  tell('pane', true)
  tell('workspace', true)
  assert.equal(p.listeners(), 1)
  tell('pane', false)
  assert.equal(p.asks(), true)
  tell('workspace', false)
  assert.equal(p.listeners(), 0)
})
