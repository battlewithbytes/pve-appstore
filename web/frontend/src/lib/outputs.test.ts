import { describe, it, expect } from 'vitest'
import { isSecretOutput } from './outputs'
import type { AppDetail } from '../types'

const app = { outputs: [{ key: 'bootstrap', label: 'Bootstrap', value: '', secret: true }, { key: 'url', label: 'URL', value: '' }] } as unknown as AppDetail

describe('isSecretOutput', () => {
  it('masks everything until metadata has loaded or when it failed', () => {
    expect(isSecretOutput('url', undefined)).toBe(true)
    expect(isSecretOutput('url', null)).toBe(true)
  })
  it('follows the manifest once loaded', () => {
    expect(isSecretOutput('bootstrap', app)).toBe(true)
    expect(isSecretOutput('url', app)).toBe(false)
  })
  it('masks credential-looking keys the manifest does not declare', () => {
    expect(isSecretOutput('admin_password', app)).toBe(true)
    expect(isSecretOutput('api_key', app)).toBe(true)
  })
})
