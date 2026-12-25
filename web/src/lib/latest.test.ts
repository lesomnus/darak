import { test } from 'node:test'
import assert from 'node:assert/strict'
import { latestFor } from './latest.ts'

/** An answer that arrives when the test says so. */
function later() {
  let resolve!: (path: string) => void
  let reject!: (e: Error) => void
  const promise = new Promise<string>((ok, no) => {
    resolve = ok
    reject = no
  })
  return { promise, resolve, reject }
}

/** Loads the way Browser does, noting what it would have drawn. */
function lister() {
  const latest = latestFor<string>()
  const drawn: string[] = []
  return {
    latest,
    drawn,
    async load(path: string, answer: Promise<string>) {
      const signal = latest.begin(path)
      if (!signal) return
      try {
        const got = await answer
        if (!signal.aborted) drawn.push(got)
      } catch {
        if (!signal.aborted) drawn.push('error')
      }
    },
  }
}

test('a slow folder does not land under the one opened after it', async () => {
  const { latest, drawn, load } = lister()
  const slow = later()
  latest.open('a')
  const a = load('a', slow.promise)
  latest.close()
  latest.open('b')
  await load('b', Promise.resolve('b'))
  slow.resolve('a')
  await a
  assert.deepEqual(drawn, ['b'])
})

test('a failure that arrives late does not replace what came after it', async () => {
  const { latest, drawn, load } = lister()
  const slow = later()
  latest.open('a')
  const first = load('a', slow.promise)
  await load('a', Promise.resolve('a, after a delete'))
  slow.reject(new Error('timed out'))
  await first
  assert.deepEqual(drawn, ['a, after a delete'])
})

// A delete in one folder can finish after the person has gone to another, and
// what it does then is reload the folder it was in.
test('a reload for a folder already left does not start, nor stop the current one', async () => {
  const { latest, drawn, load } = lister()
  const listing = later()
  latest.open('a')
  latest.close()
  latest.open('b')
  const b = load('b', listing.promise)
  await load('a', Promise.resolve('a'))
  listing.resolve('b')
  await b
  assert.deepEqual(drawn, ['b'])
})

test('nothing starts once closed, and opening again works', () => {
  const latest = latestFor<string>()
  latest.open('a')
  const signal = latest.begin('a')
  latest.close()
  assert.equal(signal?.aborted, true)
  assert.equal(latest.begin('a'), null)
  // React's StrictMode runs an effect, its cleanup, and the effect again.
  latest.open('a')
  assert.equal(latest.begin('a')?.aborted, false)
})
