import { useState } from 'react'
import { api } from '../api'
import type { AppDetail } from '../types'
import { FormInput } from './ui'
import { useEscapeKey } from '../hooks/useEscapeKey'

export function LoginForm({ onSuccess }: { onSuccess: () => void }) {
  const [password, setPassword] = useState('')
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    setLoading(true); setError('')
    try {
      await api.login(password)
      onSuccess()
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : 'Login failed')
      setLoading(false)
    }
  }

  return (
    <form onSubmit={handleSubmit}>
      <FormInput value={password} onChange={setPassword} type="password" placeholder="Password" />
      {error && <div role="alert" className="text-status-stopped text-sm mt-2 font-mono">{error}</div>}
      <button type="submit" disabled={loading || !password} className="w-full mt-4 px-5 py-2.5 text-sm font-semibold border-none rounded-lg cursor-pointer bg-primary text-bg-primary hover:shadow-[0_0_20px_rgba(0,255,157,0.3)] transition-all disabled:opacity-50 font-mono">
        {loading ? 'Logging in...' : 'Login'}
      </button>
    </form>
  )
}

export function LoginModal({ onSuccess, onClose }: { onSuccess: () => void; onClose: () => void }) {
  useEscapeKey(onClose)

  return (
    <div className="fixed inset-0 bg-black/70 flex items-center justify-center z-[200]" role="dialog" aria-modal="true" aria-labelledby="modal-title-login">
      <div className="w-full max-w-[380px]">
        <div className="bg-bg-card border border-border rounded-xl p-8">
          <h2 id="modal-title-login" className="text-lg font-bold text-text-primary mb-2 font-mono">Login Required</h2>
          <p className="text-sm text-text-muted mb-5">Enter your password to perform this action.</p>
          <LoginForm onSuccess={onSuccess} />
          <div className="flex justify-end mt-3">
            <button type="button" onClick={onClose} className="px-5 py-2.5 text-sm font-semibold border border-border rounded-lg cursor-pointer text-text-secondary bg-transparent hover:border-text-secondary transition-colors font-mono">Cancel</button>
          </div>
        </div>
      </div>
    </div>
  )
}

export function TestInstallModal({ app, ctid, onConfirm, onClose }: { app: AppDetail; ctid?: number; onConfirm: (keepVolumes: string[]) => void; onClose: () => void }) {
  useEscapeKey(onClose)
  const bindVolumes = (app.volumes || []).filter(v => v.type === 'bind')
  const managedVolumes = (app.volumes || []).filter(v => (v.type || 'volume') === 'volume')


  return (
    <div className="fixed inset-0 bg-black/70 flex items-center justify-center z-[200]" onClick={onClose} role="dialog" aria-modal="true" aria-labelledby="modal-title-test-install">
      <div className="bg-bg-card border border-border rounded-xl p-8 w-full max-w-[520px]" onClick={e => e.stopPropagation()}>
        <h2 id="modal-title-test-install" className="text-lg font-bold text-yellow-400 mb-1 font-mono flex items-center gap-2">
          <span className="text-xl">&#9888;</span> Test Install
        </h2>
        <p className="text-sm text-text-muted mb-5">
          This will replace the existing install{ctid ? ` (CT ${ctid})` : ''} with a fresh container using your dev version of <span className="text-text-primary font-semibold">{app.name}</span>.
        </p>

        <div className="space-y-3 mb-6">
          <div className="flex items-start gap-3 p-3 rounded-lg bg-red-500/5 border border-red-500/20">
            <span className="text-red-400 text-lg mt-0.5">&#10005;</span>
            <div>
              <div className="text-sm font-semibold text-red-400 mb-0.5">Container destroyed</div>
              <div className="text-xs text-text-muted">The existing container, OS, installed packages, and all config files (e.g. <span className="font-mono">/etc</span>) will be destroyed.</div>
            </div>
          </div>

          {managedVolumes.length > 0 && (
            <div className="flex items-start gap-3 p-3 rounded-lg bg-red-500/5 border border-red-500/20">
              <span className="text-red-400 text-lg mt-0.5">&#10005;</span>
              <div>
                <div className="text-sm font-semibold text-red-400 mb-0.5">Can't replace yet</div>
                <div className="text-xs text-text-muted" role="alert">
                  This install has managed volumes ({managedVolumes.map(v => v.name).join(', ')}). Proxmox deletes them when the container is destroyed, so replacing it is refused to protect that data. Uninstall it first if the data can go.
                </div>
              </div>
            </div>
          )}

          {bindVolumes.length > 0 && (
            <div className="flex items-start gap-3 p-3 rounded-lg bg-primary/5 border border-primary/20">
              <span className="text-primary text-lg mt-0.5">&#10003;</span>
              <div>
                <div className="text-sm font-semibold text-primary mb-0.5">Bind mounts safe</div>
                <div className="text-xs text-text-muted">Host-path bind mounts are unaffected — data stays on the host filesystem.</div>
              </div>
            </div>
          )}

          <div className="flex items-start gap-3 p-3 rounded-lg bg-blue-500/5 border border-blue-500/20">
            <span className="text-blue-400 text-lg mt-0.5">&#9432;</span>
            <div>
              <div className="text-sm font-semibold text-blue-400 mb-0.5">Fresh container</div>
              <div className="text-xs text-text-muted">Your dev install script will run on a new container. Previous resource settings will be pre-filled in the wizard.</div>
            </div>
          </div>
        </div>

        <div className="flex gap-3 justify-end">
          <button onClick={onClose} className="px-5 py-2.5 text-sm font-semibold border border-border rounded-lg cursor-pointer text-text-secondary bg-transparent hover:border-text-secondary transition-colors font-mono">Cancel</button>
          <button onClick={() => onConfirm([])} disabled={managedVolumes.length > 0} className="px-5 py-2.5 text-sm font-semibold border-none rounded-lg cursor-pointer bg-yellow-400 text-bg-primary hover:shadow-[0_0_20px_rgba(250,204,21,0.3)] transition-all font-mono disabled:opacity-50 disabled:cursor-not-allowed">Replace &amp; Install</button>
        </div>
      </div>
    </div>
  )
}
