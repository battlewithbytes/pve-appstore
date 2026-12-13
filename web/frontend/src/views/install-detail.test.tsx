// Output masking, copy and Configure behaviour of the install page.
// Adapted from the independent reviewer's reproductions.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { InstallDetailView } from './install-detail'
import { api } from '../api'
import { copyToClipboard } from '../lib/clipboard'

vi.mock('../api', () => ({ api: {
  installDetail: vi.fn(), app: vi.fn(), configDefaults: vi.fn(),
  reconfigure: vi.fn(), editInstall: vi.fn(),
} }))
vi.mock('../lib/clipboard', () => ({ copyToClipboard: vi.fn(() => Promise.resolve()) }))
vi.mock('../components/terminal', () => ({ TerminalModal: () => null }))

const detail = {
  id: 'i', app_id: 'a', app_name: 'App', app_version: '1.0.0', status: 'running', ctid: 150,
  node: 'zeus', storage: 'fast-pool', bridge: 'vmbr0', cores: 1, memory_mb: 512, disk_gb: 4, onboot: true,
  inputs: {}, devices: [], mount_points: [], outputs: {}, ip: '10.0.0.5',
}
const view = (id = 'i') => <InstallDetailView id={id} requireAuth={cb => cb()} />

beforeEach(() => {
  vi.clearAllMocks()
  vi.mocked(api.installDetail).mockResolvedValue(detail as never)
  vi.mocked(api.app).mockResolvedValue({ id: 'a', name: 'App', inputs: [], outputs: [] } as never)
  vi.mocked(api.configDefaults).mockResolvedValue({ bridges: ['vmbr0'] } as never)
  vi.stubGlobal('alert', vi.fn())
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

describe('install outputs', () => {
  it('masks outputs until the app metadata has loaded', async () => {
    vi.mocked(api.installDetail).mockResolvedValue({ ...detail, outputs: { bootstrap: 'secret-sentinel' } } as never)
    let finish: (v: unknown) => void = () => {}
    vi.mocked(api.app).mockReturnValue(new Promise(resolve => { finish = resolve }) as never)
    render(view())
    await screen.findByText('Service URLs & Outputs')
    expect(screen.queryByText('secret-sentinel')).toBeNull()
    finish({ id: 'a', name: 'App', inputs: [], outputs: [{ key: 'bootstrap', label: 'Bootstrap', secret: true }] })
    await waitFor(() => expect(api.app).toHaveBeenCalled())
    expect(screen.queryByText('secret-sentinel')).toBeNull()
  })

  it('shows and copies a stored value exactly, without filling in {{ip}}', async () => {
    vi.mocked(api.installDetail).mockResolvedValue({ ...detail, outputs: { result: 'X{{ip}}Y' } } as never)
    render(view())
    await screen.findByText('X{{ip}}Y')
    fireEvent.click(screen.getByTitle('Copy to clipboard'))
    await waitFor(() => expect(copyToClipboard).toHaveBeenCalledWith('X{{ip}}Y'))
  })

  it('does not use the previous install\'s app metadata after navigating', async () => {
    vi.mocked(api.installDetail).mockImplementation(async id => ({
      ...detail, id, app_id: id === 'old' ? 'old-app' : 'new-app', app_name: id === 'old' ? 'Old App' : 'New App',
      outputs: { bootstrap: id === 'old' ? 'public-value' : 'new-secret-value' },
    }) as never)
    vi.mocked(api.app).mockImplementation(async id => ({
      id, name: id, inputs: [], outputs: [{ key: 'bootstrap', label: 'Bootstrap', value: '', secret: id === 'new-app' }],
    }) as never)
    const r = render(view('old'))
    await screen.findByText('public-value')
    r.rerender(view('next'))
    await screen.findByRole('heading', { name: 'New App' })
    await waitFor(() => expect(api.app).toHaveBeenCalledWith('new-app'))
    expect(screen.queryByText('new-secret-value')).toBeNull()
  })

  it('starts another install\'s secret masked after revealing one', async () => {
    vi.mocked(api.installDetail).mockImplementation(async id => ({
      ...detail, id, app_name: id === 'old' ? 'Old App' : 'New App',
      outputs: { password: id === 'old' ? 'old-password-value' : 'new-password-value' },
    }) as never)
    vi.mocked(api.app).mockResolvedValue({ id: 'a', name: 'A', outputs: [{ key: 'password', secret: true }] } as never)
    const r = render(view('old'))
    fireEvent.click(await screen.findByRole('button', { name: 'show' }))
    await screen.findByText('old-password-value')
    r.rerender(view('next'))
    await screen.findByRole('heading', { name: 'New App' })
    expect(screen.queryByText('new-password-value')).toBeNull()
  })
})

describe('Configure with a rebuild', () => {
  it('sends onboot with the edit instead of applying it first', async () => {
    vi.mocked(api.editInstall).mockRejectedValue(new Error('refused'))
    render(view())
    fireEvent.click(await screen.findByRole('button', { name: 'Configure' }))
    fireEvent.change(screen.getAllByRole('spinbutton')[2], { target: { value: '8' } })
    fireEvent.click(screen.getByRole('checkbox', { name: 'Auto-start when Proxmox host boots' }))
    fireEvent.click(screen.getByRole('button', { name: /Apply/ }))
    await waitFor(() => expect(api.editInstall).toHaveBeenCalled())
    expect(api.reconfigure).not.toHaveBeenCalled()
    expect(vi.mocked(api.editInstall).mock.calls[0][1]).toMatchObject({ onboot: false, acknowledge_data_loss: true })
  })
})
