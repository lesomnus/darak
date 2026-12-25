import { test } from 'node:test'
import assert from 'node:assert/strict'
import { decodeForEdit, encodeForSave } from './encoding.ts'

const utf8 = (s: string) => new TextEncoder().encode(s)

function roundTrip(bytes: Uint8Array): Uint8Array {
  const decoded = decodeForEdit(bytes)
  assert.ok(decoded, 'refused')
  return encodeForSave(decoded.text, decoded.bom)
}

test('text in another encoding is refused rather than decoded with holes in it', () => {
  // "회의록을 저장했습니다." in CP949, as Notepad on a Korean Windows saved it.
  const cp949 = Buffer.from('c8b8c0c7b7cfc0bb20c0fac0e5c7dfbdc0b4cfb4d92e', 'hex')
  assert.equal(decodeForEdit(cp949), null)
  // "café" in Latin-1: one bad byte is enough.
  assert.equal(decodeForEdit(Uint8Array.of(0x63, 0x61, 0x66, 0xe9)), null)
})

test('a character cut in half at the end is refused', () => {
  assert.equal(decodeForEdit(utf8('회의록').subarray(0, 8)), null)
})

test('UTF-8 goes back byte for byte', () => {
  // A U+FFFD that is really in the file is text like any other.
  const bytes = utf8('회의록\r\n\tcafé 🙂 \ufffd\n')
  assert.deepEqual(roundTrip(bytes), bytes)
  assert.equal(decodeForEdit(bytes)?.bom, false)
})

test('a BOM is kept out of the text and put back on save', () => {
  const bytes = utf8('\ufeff이름,금액\r\n')
  assert.deepEqual([...bytes.subarray(0, 3)], [0xef, 0xbb, 0xbf])
  assert.deepEqual(decodeForEdit(bytes), { text: '이름,금액\r\n', bom: true })
  assert.deepEqual(roundTrip(bytes), bytes)
})

test('only the first BOM is the mark; a second one is content', () => {
  const bytes = utf8('\ufeff\ufeffa')
  assert.deepEqual(decodeForEdit(bytes), { text: '\ufeffa', bom: true })
  assert.deepEqual(roundTrip(bytes), bytes)
})

test('an empty file is editable, and stays empty', () => {
  assert.deepEqual(decodeForEdit(new Uint8Array()), { text: '', bom: false })
  assert.equal(encodeForSave('', false).length, 0)
})
