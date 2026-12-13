// Copy text to the clipboard, with a fallback for non-secure (plain HTTP)
// contexts where navigator.clipboard is undefined. The appstore is typically
// served over http://<host-ip>:8088, which is not a secure context, so the
// async Clipboard API is unavailable and we must fall back to execCommand.
export function copyToClipboard(text: string): Promise<void> {
  if (navigator.clipboard && window.isSecureContext) {
    return navigator.clipboard.writeText(text)
  }
  return new Promise((resolve, reject) => {
    const previous = document.activeElement as HTMLElement | null
    const ta = document.createElement('textarea')
    ta.value = text
    // Keep it out of view and avoid scrolling the page on focus.
    ta.style.position = 'fixed'
    ta.style.top = '0'
    ta.style.left = '0'
    ta.style.opacity = '0'
    ta.setAttribute('readonly', '')
    try {
      document.body.appendChild(ta)
      ta.select()
      if (document.execCommand('copy')) resolve()
      else reject(new Error('copy command failed'))
    } catch (e) {
      reject(e)
    } finally {
      // The textarea may hold a secret: never leave it in the page.
      ta.remove()
      previous?.focus?.()
    }
  })
}
