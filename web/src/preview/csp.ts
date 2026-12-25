// The policy an HTML preview is shown under, and where in the file it goes. Kept
// apart from ./renderers/html so that this, which is pure, can be tested under
// Node.

export const CSP_META =
  '<meta http-equiv="Content-Security-Policy" ' +
  'content="default-src \'none\'; img-src data:; style-src \'unsafe-inline\'; font-src data:">'

/**
 * Puts the meta CSP where the parser meets it before any content.
 *
 * A browser ignores one outside <head>, and looking for the <head> in the text
 * finds <header>, or one inside a comment. So nothing is looked for: a <meta>
 * ahead of everything else opens the head by itself, and a <head> tag further on
 * is then ignored. Only a doctype goes before it, since a page whose doctype is
 * not first is laid out in quirks mode.
 */
export function injectCSP(html: string): string {
  const at = doctypeEnd(html)
  return html.slice(0, at) + CSP_META + html.slice(at)
}

/**
 * The index just past the document's doctype, or 0 when it does not begin with
 * one.
 *
 * What may precede a doctype is read exactly as the HTML parser reads it,
 * because taking content for a comment would put the policy after that content.
 * Hence a comment that `<!-->` or `--!>` ends, and the five characters the
 * parser calls whitespace rather than \s, which has more. Anything unexpected
 * answers 0: that costs a layout mode and never the policy.
 */
function doctypeEnd(html: string): number {
  let at = 0
  for (;;) {
    while (at < html.length && '\t\n\f\r '.includes(html.charAt(at))) at++
    if (!html.startsWith('<!--', at)) break
    at += 4
    if (html.startsWith('>', at)) at += 1
    else if (html.startsWith('->', at)) at += 2
    else {
      const close = /--!?>/g
      close.lastIndex = at
      if (!close.test(html)) return 0
      at = close.lastIndex
    }
  }
  if (html.slice(at, at + 9).toLowerCase() !== '<!doctype') return 0
  // The first > ends it, inside a quoted identifier as well.
  return html.indexOf('>', at) + 1
}
