import { describe, it, expect, vi, afterEach } from 'vitest'
import { copyToClipboard } from './clipboard'

describe('copyToClipboard fallback', () => {
  afterEach(() => vi.restoreAllMocks())

  function useFallback(exec: () => boolean) {
    Object.defineProperty(window, 'isSecureContext', { value: false, configurable: true })
    Object.defineProperty(document, 'execCommand', { value: vi.fn(exec), configurable: true })
  }

  it('removes the textarea when copying succeeds', async () => {
    useFallback(() => true)
    await copyToClipboard('s3cret')
    expect(document.querySelectorAll('textarea')).toHaveLength(0)
  })

  it('removes the textarea and rejects when copying throws', async () => {
    useFallback(() => { throw new Error('blocked') })
    await expect(copyToClipboard('s3cret')).rejects.toThrow('blocked')
    expect(document.querySelectorAll('textarea')).toHaveLength(0)
  })

  it('restores focus to the element that had it', async () => {
    useFallback(() => true)
    const button = document.createElement('button')
    document.body.appendChild(button)
    button.focus()
    await copyToClipboard('x')
    expect(document.activeElement).toBe(button)
    button.remove()
  })
})
