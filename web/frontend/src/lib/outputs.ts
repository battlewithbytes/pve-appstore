import { useEffect, useState } from 'react'
import { api } from '../api'
import type { AppDetail } from '../types'

// Output keys that look like credentials even when the manifest does not say so.
const SECRET_KEY = /pass(word|wd)?|secret|token|credential|api[_-]?key/i

/**
 * Whether an output must be masked. Until the app's metadata has loaded (or if
 * it failed to load) every output is treated as secret, so a value the manifest
 * marks `secret: true` is never shown in plain text while we wait.
 */
export function isSecretOutput(key: string, app: AppDetail | null | undefined): boolean {
  if (!app) return true
  const spec = app.outputs?.find(o => o.key === key)
  return !!spec?.secret || SECRET_KEY.test(key)
}

/**
 * Loads app metadata for output masking. The value per app id is undefined
 * while loading and null if the request failed.
 */
export function useAppMetadata(appIds: string[]): Record<string, AppDetail | null | undefined> {
  const [apps, setApps] = useState<Record<string, AppDetail | null>>({})
  const key = [...new Set(appIds)].sort().join(',')
  useEffect(() => {
    let live = true
    for (const id of key ? key.split(',') : []) {
      api.app(id)
        .then(a => { if (live) setApps(prev => ({ ...prev, [id]: a })) })
        .catch(() => { if (live) setApps(prev => ({ ...prev, [id]: null })) })
    }
    return () => { live = false }
  }, [key])
  return apps
}

export const MASK = '••••••••••••'
