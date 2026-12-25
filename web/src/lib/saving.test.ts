import { test } from 'node:test'
import assert from 'node:assert/strict'
import { ApiError } from '../types.ts'
import { conflictQuestion, createSaver, discardQuestion, matchable, type ConflictAnswer } from './saving.ts'

/**
 * A server holding one file, and an editor over it. `answers` are what the
 * person picks each time they are asked; running out of them fails the test, so
 * a question that was not expected does too.
 */
function desk(answers: ConflictAnswer[] = []) {
  const server = { text: 'opened', version: 1, sent: [] as (string | undefined)[] }
  const editor = { text: 'opened', stored: [] as string[] }
  let asked = 0
  const tag = () => `"${server.version}"`
  const save = createSaver(tag(), {
    read: () => editor.text,
    put: async (text, ifMatch) => {
      server.sent.push(ifMatch)
      // What is on its way is not there yet, as with a real request.
      await Promise.resolve()
      if (ifMatch !== undefined && ifMatch !== tag()) throw new ApiError(412, 'changed')
      server.text = text
      server.version++
      return tag()
    },
    ask: async () => {
      const answer = answers[asked++]
      assert.ok(answer, 'asked once too often')
      return answer
    },
    reload: async () => {
      editor.text = server.text
      return tag()
    },
    stored: (text) => editor.stored.push(text),
  })
  return {
    server,
    editor,
    save,
    asked: () => asked,
    elsewhere: (text: string) => {
      server.text = text
      server.version++
    },
  }
}

test('saving again and again asks nothing when nobody else has saved', async () => {
  const d = desk()
  for (const text of ['one', 'two', 'three']) {
    d.editor.text = text
    await d.save()
    assert.equal(d.server.text, text)
  }
  // Each names what the one before it stored.
  assert.deepEqual(d.server.sent, ['"1"', '"2"', '"3"'])
})

test('a file changed elsewhere is not overwritten by cancelling', async () => {
  const d = desk(['cancel', 'cancel'])
  d.elsewhere('theirs')
  d.editor.text = 'mine'
  await d.save()
  assert.equal(d.server.text, 'theirs')
  assert.equal(d.editor.text, 'mine')
  assert.deepEqual(d.editor.stored, [])
  // Nothing was settled, so the next save asks again.
  await d.save()
  assert.equal(d.asked(), 2)
  assert.equal(d.server.text, 'theirs')
})

test('saving anyway overwrites, and the save after it is an ordinary one', async () => {
  const d = desk(['overwrite'])
  d.elsewhere('theirs')
  d.editor.text = 'mine'
  await d.save()
  assert.equal(d.server.text, 'mine')
  assert.deepEqual(d.editor.stored, ['mine'])
  d.editor.text = 'mine again'
  await d.save()
  assert.equal(d.server.text, 'mine again')
  assert.deepEqual(d.server.sent, ['"1"', undefined, '"3"'])
})

test('opening the current version writes nothing, and it can be saved over', async () => {
  const d = desk(['reload'])
  d.elsewhere('theirs')
  d.editor.text = 'mine'
  await d.save()
  assert.equal(d.server.text, 'theirs')
  assert.equal(d.editor.text, 'theirs')
  d.editor.text = 'theirs and mine'
  await d.save()
  assert.equal(d.server.text, 'theirs and mine')
  assert.equal(d.asked(), 1)
})

test('a current version that cannot be opened leaves the edit, and is asked about', async () => {
  const sent: (string | undefined)[] = []
  const asked: boolean[] = []
  const answers: ConflictAnswer[] = ['reload', 'cancel', 'reload', 'overwrite']
  const stored: string[] = []
  const save = createSaver('"1"', {
    read: () => 'mine',
    put: async (_text, ifMatch) => {
      sent.push(ifMatch)
      if (ifMatch !== undefined) throw new ApiError(412, 'changed')
      return '"9"'
    },
    ask: async (openable) => {
      asked.push(openable)
      return answers.shift() ?? assert.fail('asked once too often')
    },
    reload: async () => {
      throw new Error('gone')
    },
    stored: (text) => stored.push(text),
  })
  await save()
  assert.deepEqual(stored, [])
  await save()
  assert.deepEqual(stored, ['mine'])
  assert.deepEqual(asked, [true, false, true, false])
  assert.deepEqual(sent, ['"1"', '"1"', undefined])
  // Opening it is not offered a second time.
  const values = (openable: boolean) => conflictQuestion('a.txt', openable).choices.map((c) => c.value)
  assert.deepEqual(values(true), ['reload', 'overwrite'])
  assert.deepEqual(values(false), ['overwrite'])
})

test('a save asked for during another does not conflict with it', async () => {
  const d = desk()
  d.editor.text = 'one'
  const first = d.save()
  // Typed while the first was on its way, and saved with the keyboard, which
  // nothing disables.
  d.editor.text = 'two'
  await Promise.all([first, d.save()])
  assert.equal(d.server.text, 'two')
  assert.deepEqual(d.editor.stored, ['one', 'two'])
  assert.equal(d.asked(), 0)
})

test('pressing save twice stores the same text once', async () => {
  const d = desk()
  d.editor.text = 'one'
  await Promise.all([d.save(), d.save()])
  assert.deepEqual(d.server.sent, ['"1"'])
})

test('any other failure is the caller’s to show, and the version is kept', async () => {
  const sent: (string | undefined)[] = []
  const save = createSaver('"1"', {
    read: () => 'mine',
    put: async (_text, ifMatch) => {
      sent.push(ifMatch)
      throw new ApiError(507, 'full')
    },
    ask: async () => assert.fail('a full disk is not a conflict'),
    reload: async () => assert.fail('nothing to reload'),
    stored: () => assert.fail('nothing was stored'),
  })
  await assert.rejects(save(), /full/)
  await assert.rejects(save(), /full/)
  assert.deepEqual(sent, ['"1"', '"1"'])
})

test('a file whose version is not known is saved without naming one', async () => {
  const sent: (string | undefined)[] = []
  const save = createSaver(null, {
    read: () => 'mine',
    put: async (_text, ifMatch) => {
      sent.push(ifMatch)
      return null
    },
    ask: async () => assert.fail('asked nothing, so nothing was refused'),
    reload: async () => assert.fail('nothing to reload'),
    stored: () => {},
  })
  await save()
  await save()
  assert.deepEqual(sent, [undefined, undefined])
})

test('what would be lost is named, and how many files it is in', () => {
  assert.equal(discardQuestion(['a.txt']).message, 'a.txt에서 고친 내용이 사라집니다.')
  assert.equal(
    discardQuestion(['a.txt', 'b.txt', 'c.txt']).message,
    'a.txt 외 2개 파일에서 고친 내용이 사라집니다.',
  )
})

test('a tag weakened on the way is sent as the server made it', () => {
  // If-Match never matches a weak one, so sent as it came every save would ask.
  assert.equal(matchable('W/"a-b-c.d"'), '"a-b-c.d"')
  assert.equal(matchable('"a-b-c.d"'), '"a-b-c.d"')
  assert.equal(matchable(null), undefined)
  assert.equal(matchable(''), undefined)
})
