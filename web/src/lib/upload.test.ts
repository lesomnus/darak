import { test } from 'node:test'
import assert from 'node:assert/strict'
import { ApiError } from '../types.ts'
import { runUpload, type UploadProgress } from './upload.ts'
import type { UploadPlan } from './uploadPlan.ts'

const item = (rel: string) => ({ rel, file: new File(['abcd'], rel) })
type Target = NonNullable<Parameters<typeof runUpload>[4]>

function upload(plan: UploadPlan, target: Partial<Target>, signal = new AbortController().signal) {
  const progress: UploadProgress[] = []
  const done = runUpload('teams/art', plan, (p) => progress.push(p), signal, {
    mkdir: async () => assert.fail('unexpected mkdir'),
    modeInfo: async () => assert.fail('unexpected mode check'),
    uploadFile: async () => assert.fail('unexpected upload'),
    ...target,
  })
  return { done, progress }
}

test('only a folder can be merged, even when the dropped folder is empty', async () => {
  const checked: string[] = []
  const written: string[] = []
  const { done } = upload(
    { dirs: ['work', 'work/archive', 'work/empty'], files: [item('work/report.txt')] },
    {
      async mkdir(path) {
        if (path.endsWith('/empty')) written.push(path)
        else throw new ApiError(409, 'exists')
      },
      async modeInfo(path) {
        checked.push(path)
        return { dir: path === 'teams/art/work', mode: '0660', acl: false }
      },
      async uploadFile(path) {
        written.push(path)
      },
    },
  )
  const failures = await done
  assert.deepEqual(checked, ['teams/art/work', 'teams/art/work/archive'])
  assert.deepEqual(written, ['teams/art/work/empty', 'teams/art/work/report.txt'])
  assert.equal(failures.length, 1)
  assert.equal(failures[0]?.rel, 'work/archive/')
  assert.match(failures[0]?.message ?? '', /같은 이름의 파일.*폴더/)
})

test('a failed type check is reported once, skipping just its subtree', async () => {
  const calls: string[] = []
  const { done, progress } = upload(
    { dirs: ['old', 'old/sub'], files: [item('old/sub/f'), item('older')] },
    {
      async mkdir(path) {
        calls.push(path)
        throw new ApiError(409, 'exists')
      },
      async modeInfo() {
        throw new ApiError(403, 'forbidden')
      },
      async uploadFile(path) {
        calls.push(path)
      },
    },
  )
  assert.deepEqual(await done, [{ rel: 'old/', message: 'forbidden' }])
  assert.deepEqual(calls, ['teams/art/old', 'teams/art/older'])
  assert.equal(progress.at(-1)?.filesDone, 2)
  assert.equal(progress.at(-1)?.sent, 4) // only the sibling, with no progress event
})

test('cancelling a merge check stops directory and file requests', async () => {
  const cancel = new AbortController()
  const requests: string[] = []
  const { done } = upload(
    { dirs: ['a', 'b'], files: [item('c')] },
    {
      async mkdir(path, signal) {
        assert.equal(signal, cancel.signal)
        requests.push(path)
        throw new ApiError(409, 'exists')
      },
      async modeInfo(path, signal) {
        assert.equal(signal, cancel.signal)
        requests.push(path)
        cancel.abort()
        throw new DOMException('aborted', 'AbortError')
      },
    },
    cancel.signal,
  )
  assert.deepEqual(await done, [])
  assert.deepEqual(requests, ['teams/art/a', 'teams/art/a'])
})

test('each request contributes just its new bytes, whichever finishes first', async () => {
  const active: { report: (n: number) => void; finish: () => void; fail: (e: Error) => void }[] = []
  const { done, progress } = upload(
    { dirs: [], files: [item('a'), item('b'), item('c')] },
    {
      uploadFile: (_path, _file, report) =>
        new Promise<void>((finish, fail) => active.push({ report, finish, fail })),
    },
  )
  const [a, b, c] = active
  assert.ok(a && b && c)
  b.report(2)
  a.report(1)
  b.report(4)
  b.report(4) // the last progress event and the XHR load event
  assert.equal(progress.at(-1)?.sent, 5)
  assert.equal(progress.at(-1)?.current, 'b')
  b.finish()
  c.report(2)
  c.fail(new ApiError(507, 'full'))
  a.report(4)
  a.finish()
  assert.deepEqual(await done, [{ rel: 'c', message: 'full' }])
  // Only the two bytes c reported made it onto the wire.
  assert.deepEqual(progress.slice(-3).map((p) => [p.filesDone, p.sent]), [[1, 10], [2, 10], [3, 10]])
})

test('aborting mid-file keeps the partial count and starts no further requests', async () => {
  const cancel = new AbortController()
  const started: string[] = []
  const { done, progress } = upload(
    { dirs: [], files: [item('first'), item('second')] },
    {
      async uploadFile(path, _file, report, signal) {
        started.push(path)
        report(2)
        cancel.abort()
        signal?.throwIfAborted()
      },
    },
    cancel.signal,
  )
  assert.deepEqual(await done, [])
  assert.deepEqual(started, ['teams/art/first'])
  assert.equal(progress.at(-1)?.sent, 2)
  assert.equal(progress.at(-1)?.filesDone, 0)
})

test('work summing progress grows linearly with the number of small files', async () => {
  const file = new File(['x'], 'x')
  for (const count of [1000, 5000, 10000]) {
    // Count uses of a progress value in arithmetic, without timing the test.
    // Re-summing completed transfers would read the first value thousands of times.
    let reads = 0
    const one = {
      valueOf() {
        reads++
        return 1
      },
    } as unknown as number
    const files = Array.from({ length: count }, (_, i) => ({ rel: String(i), file }))
    const { done, progress } = upload({ dirs: [], files }, {
      async uploadFile(_path, _file, report) {
        report(one)
      },
    })
    assert.deepEqual(await done, [])
    assert.ok(reads <= 4 * count, `${reads} uses for ${count} files`)
    assert.equal(progress.length, 3 * count) // start, progress, finish
    assert.equal(progress.at(-1)?.sent, count)
    assert.equal(progress.at(-1)?.filesDone, count)
  }
})
