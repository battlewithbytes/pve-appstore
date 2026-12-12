import { describe, it, expect } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import { OutputRow } from './output-row'
import { MASK } from '../lib/outputs'

describe('OutputRow', () => {
  it('shows a value with braces exactly, not as unavailable', () => {
    render(<OutputRow label="Password" value="X{{ip}}Y" secret={false} />)
    expect(screen.getByTestId('output-value').textContent).toBe('X{{ip}}Y')
  })
  it('masks a secret until revealed, then shows it byte for byte', () => {
    render(<OutputRow label="Password" value="pre{{literal}}post" secret />)
    expect(screen.getByTestId('output-value').textContent).toBe(MASK)
    fireEvent.click(screen.getByRole('button', { name: 'show' }))
    expect(screen.getByTestId('output-value').textContent).toBe('pre{{literal}}post')
  })
  it('says not available only for an empty value', () => {
    render(<OutputRow label="Token" value="" secret />)
    expect(screen.getByText('not available')).toBeTruthy()
  })
})
