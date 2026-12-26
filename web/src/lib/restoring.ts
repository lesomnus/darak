import { compareNames, isTrash } from './format.ts'
import type { Listing } from '../types'

// Suggest only what the timestamp tells us. A suffix that looks like a
// collision tag could be part of the original name. The user can edit it.
export function restoreName(stored: string): string {
  return stored.replace(/^\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}_/, '') || stored
}

// A share is a domain in its own right. Omit marked shares and check again
// when entering a directory, since a mark can be missing or out of date.
export function restoreFolders(listing: Listing, dir: string, domain: string): string[] {
  if (listing.path !== dir || listing.domain !== domain || !Array.isArray(listing.entries)) {
    throw new Error('같은 폴더 영역 안에서만 복원할 수 있습니다.')
  }
  return listing.entries
    .filter((e) => e.dir && !e.share && !isTrash(`${dir}/${e.name}`, domain))
    .map((e) => e.name)
    .sort(compareNames)
}
