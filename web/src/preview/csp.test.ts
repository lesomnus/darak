import { test } from 'node:test'
import assert from 'node:assert/strict'
import { CSP_META, injectCSP } from './csp.ts'

/** Asserts that the meta was put into `before + after` exactly between them. */
function assertMetaBetween(before: string, after: string, why?: string) {
  assert.equal(injectCSP(before + after), before + CSP_META + after, why)
}

test('a <header> is not a <head>', () => {
  assertMetaBetween('', '<header class="top">제목</header><img src="https://example.com/a.png">')
  assertMetaBetween('<!doctype html>', '<html><body><header>제목</header></body></html>')
})

test('a <head> inside a comment is not a <head>', () => {
  assertMetaBetween('', '<!-- <head> --><html><head></head><body></body></html>')
  assertMetaBetween('<!doctype html>', '<!-- <head> --><html><head></head><body></body></html>')
})

test('an ordinary document keeps its doctype first', () => {
  assertMetaBetween('<!DOCTYPE html>', '\n<html lang="ko"><head><title>제목</title></head><body></body></html>')
  assertMetaBetween(
    '<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Strict//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-strict.dtd">',
    '<html><head></head></html>',
  )
})

test('whitespace and comments may come before the doctype', () => {
  assertMetaBetween('\r\n\t <!-- saved from <head> -->\n<!-- 둘 --><!doctype html>', '<html></html>')
  // Every way the parser ends a comment.
  for (const comment of ['<!---->', '<!-->', '<!--->', '<!-- a --!>', '<!-- a -- b --->']) {
    assertMetaBetween(comment + '<!doctype html>', '<p>', comment)
  }
})

test('a fragment gets it first', () => {
  assertMetaBetween('', '<p>안녕</p>')
  assertMetaBetween('', '')
  // A doctype after content is one the parser ignores.
  assertMetaBetween('', '<p>안녕</p><!doctype html>')
})

// The parser ends these comments sooner than they look, so the image is content
// and the doctype after it is not one. A meta placed there would be in the body.
test('content dressed as a comment does not move it', () => {
  for (const start of ['<!-->', '<!--->', '<!-- a --!>']) {
    assertMetaBetween('', start + '<img src="https://example.com/a.png"> --><!doctype html>', start)
  }
})

test('what only looks like space, or never ends, counts as content', () => {
  assertMetaBetween('', '\u00a0<!doctype html>')
  assertMetaBetween('', '\ufeff<!doctype html>')
  assertMetaBetween('', '<!-- <!doctype html><html></html>')
  assertMetaBetween('', '<!doctype html')
})
