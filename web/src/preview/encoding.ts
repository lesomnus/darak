// What the editor reads out of a file and what it writes back. Kept apart from
// ./bytes so that this, which is pure, can be tested under Node.
//
// A view may decode loosely: a wrong character on the screen costs nothing. The
// editor may not, because saving rewrites the WHOLE file from the text it holds,
// so anything lost in decoding is lost from the file.

/** A file's text as the editor holds it. */
export interface EditableText {
  text: string
  /** The file began with a UTF-8 byte order mark, which is not in `text`. */
  bom: boolean
}

const BOM = [0xef, 0xbb, 0xbf] as const

/**
 * Decodes a file for editing, or returns null when it is not valid UTF-8 and so
 * could not be saved back as it was: CP949 or Latin-1 text, say, where the
 * ordinary decoder would put U+FFFD for each sequence it cannot read.
 *
 * The BOM is taken off here rather than left to the editor, whose own idea of
 * what to do with one is not something a file's bytes should depend on.
 */
export function decodeForEdit(bytes: Uint8Array): EditableText | null {
  const bom = BOM.every((b, i) => bytes[i] === b)
  try {
    // ignoreBOM means "do not strip it": the one that counts is gone already,
    // and a second one is content.
    const decoder = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true })
    return { text: decoder.decode(bom ? bytes.subarray(BOM.length) : bytes), bom }
  } catch {
    return null
  }
}

/** The bytes to save: the text as UTF-8, behind the BOM if the file had one. */
export function encodeForSave(text: string, bom: boolean): Uint8Array<ArrayBuffer> {
  const body = new TextEncoder().encode(text)
  if (!bom) return body
  const out = new Uint8Array(BOM.length + body.length)
  out.set(BOM)
  out.set(body, BOM.length)
  return out
}
