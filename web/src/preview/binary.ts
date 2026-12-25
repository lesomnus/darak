// binaryNotice renders the "this is a binary file" message a text/code/edit
// view shows instead of decoding a binary as text. Mirrors VS Code refusing to
// display a binary; here it also protects the editor from a corrupting save.
export function binaryNotice(el: HTMLElement, verb: string): void {
  notice(el, `바이너리 파일이라 ${verb} 수 없습니다. 다운로드해서 여세요.`)
}

// notUtf8Notice is the editor's other refusal: this IS text, and the read-only
// views will show it, but saving it from here would damage it.
export function notUtf8Notice(el: HTMLElement): void {
  notice(
    el,
    'UTF-8이 아닌 텍스트 파일이라 편집할 수 없습니다. 여기서 저장하면 글자가 깨집니다. 다운로드해서 여세요.',
  )
}

function notice(el: HTMLElement, message: string): void {
  const p = document.createElement('p')
  p.className = 'muted preview-notice'
  p.textContent = message
  el.appendChild(p)
}
