import { readFileSync } from 'node:fs'
import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import { AuthShell } from './AuthLayout'

afterEach(cleanup)

describe('AuthShell', () => {
  it('names the product beside the form where the left panel is hidden', () => {
    render(<AuthShell>form</AuthShell>)
    const brand = screen.getByTestId('auth-compact-brand')
    expect(brand.textContent).toContain('OpenOva Sovereign')
    // Shown exactly where the left panel (hidden lg:flex) is not.
    expect(brand.classList.contains('lg:hidden')).toBe(true)
    expect(brand.classList.contains('hidden')).toBe(false)
  })
})

describe('the document of the console', () => {
  const html = readFileSync('index.html', 'utf8')

  it('is titled with the name of the console', () => {
    expect(html).toContain('<title>Catalyst console</title>')
  })

  it('asks no outside host, and the content policy allows no font host', () => {
    expect(html).not.toMatch(/(?:href|src)="(?:https?:)?\/\//)
    const policies = readFileSync('nginx.conf', 'utf8').match(/Content-Security-Policy "[^"]+"/g)!
    expect(policies.length).toBeGreaterThan(0)
    for (const policy of policies) {
      expect(policy).toMatch(/style-src 'self' 'unsafe-inline';/)
      expect(policy).toMatch(/font-src 'self' data:;/)
    }
  })
})
