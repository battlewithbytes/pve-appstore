import { useState } from 'react'
import { copyToClipboard } from '../lib/clipboard'
import { MASK } from '../lib/outputs'

/**
 * One output with masking, reveal and copy. The value is shown and copied
 * exactly as stored; it is never re-templated here.
 */
export function OutputRow({ label, value, secret }: { label: string; value: string; secret: boolean }) {
  const [revealed, setRevealed] = useState(false)
  const [copied, setCopied] = useState(false)

  const copy = () => {
    copyToClipboard(value).then(() => {
      setCopied(true)
      setTimeout(() => setCopied(false), 1200)
    }).catch(() => {})
  }

  return (
    <div className="flex items-center justify-between gap-3 py-2 border-b border-border last:border-0">
      <span className="text-sm text-text-muted font-mono shrink-0">{label}</span>
      {value === '' ? (
        <span className="text-sm text-text-muted font-mono italic">not available</span>
      ) : (
        <div className="flex items-center gap-2 min-w-0">
          <span className="text-sm text-text-primary font-mono truncate" data-testid="output-value">
            {secret && !revealed ? MASK : value}
          </span>
          {secret && (
            <button onClick={() => setRevealed(r => !r)} title={revealed ? 'Hide' : 'Show'}
              className="text-xs font-mono text-primary bg-transparent border-none cursor-pointer hover:underline shrink-0">
              {revealed ? 'hide' : 'show'}
            </button>
          )}
          <button onClick={copy} title="Copy to clipboard"
            className="text-xs font-mono text-text-muted bg-transparent border-none cursor-pointer hover:text-primary shrink-0">
            {copied ? 'copied' : 'copy'}
          </button>
        </div>
      )}
    </div>
  )
}
