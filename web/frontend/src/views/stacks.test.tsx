import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import { StackEditDialog } from './stacks'
import type { StackDetail } from '../types'

vi.mock('../api', () => ({
  api: { configDefaults: vi.fn(() => new Promise(() => {})) },
}))

const detail = {
  id: 's1', name: 'media', ctid: 115, cores: 2, memory_mb: 2048, disk_gb: 8, bridge: 'vmbr0',
} as unknown as StackDetail

describe('StackEditDialog', () => {
  it('tells the user the container contents are destroyed', () => {
    render(<StackEditDialog detail={detail} isRunning={false} onConfirm={vi.fn()} onCancel={vi.fn()} />)
    const warning = screen.getByRole('alert')
    expect(warning.textContent).toMatch(/destroys CT 115/)
    expect(warning.textContent).toMatch(/is lost/)
    expect(screen.queryByText(/Data volumes .* will be preserved/)).toBeNull()
  })

  it('sends the data-loss acknowledgement with the changes', () => {
    const onConfirm = vi.fn()
    render(<StackEditDialog detail={detail} isRunning={false} onConfirm={onConfirm} onCancel={vi.fn()} />)
    fireEvent.change(screen.getAllByRole('spinbutton')[0], { target: { value: '4' } })
    fireEvent.click(screen.getByRole('button', { name: 'Apply Changes' }))
    expect(onConfirm).toHaveBeenCalledWith({ acknowledge_data_loss: true, cores: 4 })
  })

  it('does not submit when nothing changed', () => {
    const onConfirm = vi.fn()
    render(<StackEditDialog detail={detail} isRunning={false} onConfirm={onConfirm} onCancel={vi.fn()} />)
    fireEvent.click(screen.getByRole('button', { name: 'Apply Changes' }))
    expect(onConfirm).not.toHaveBeenCalled()
  })
})
