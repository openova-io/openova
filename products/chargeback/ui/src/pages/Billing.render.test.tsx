import { createElement } from 'react'
import { renderToString } from 'react-dom/server'
import { MemoryRouter } from 'react-router-dom'
import { describe, expect, it, vi } from 'vitest'

/**
 * The Billing settings page rendered: the saved document fills every
 * control, the rate reads as a percentage, and the reminder schedule is
 * spelled out under its field.
 */

const settings = {
  discount_rule: 'most-specific',
  invoice_prefix: 'INV',
  credit_note_prefix: 'CN',
  commercial_provider: 'internal',
  tax_rate: '0.050000',
  tax_registration_number: 'OM100200300',
  legal_name: 'Sovereign LLC',
  address: 'Muscat',
  reminder_days: [-3, 0, 7, 14, 30],
  escalation_days: 45,
  escalation_action: 'notify',
  modules: null as string[] | null,
  module_states: [
    { module: 'partners', label: 'Partners', enabled: true, source: 'default', reason: 'on by default because this Sovereign has partners, partner tiers or partner entries in the audit trail' },
    { module: 'capacity', label: 'Capacity', enabled: false, source: 'default', reason: 'off by default because this Sovereign has no capacity regions, resource classes, hand-entered shapes or capacity entries in the audit trail' },
    { module: 'contracts', label: 'Contracts', enabled: false, source: 'default', reason: 'off by default because this Sovereign has no contracts or contract entries in the audit trail' },
    { module: 'finance', label: 'Finance', enabled: false, source: 'default', reason: 'off by default because this Sovereign has no closed periods, reconciliations, an edited account map or finance entries in the audit trail' },
    { module: 'einvoice', label: 'E-invoicing', enabled: true, source: 'default', reason: 'on by default because the e-invoicing profile "oman" is configured' },
    { module: 'external-billing', label: 'External billing system', enabled: false, source: 'default', reason: 'off by default because this Sovereign has no documents in the commercial outbox or commercial entries in the audit trail' },
  ] as unknown[],
  modules_error: undefined as string | undefined,
  updated_at: '2026-09-01T00:00:00Z',
}

vi.mock('../lib/useQuery', () => ({
  useQuery: (path: string | null) => ({ data: path === '/billing-settings' ? settings : null, error: '', loading: false, reload: async () => {}, setData: () => {} }),
}))

import { Billing } from './Billing'

describe('Billing renders the settings', () => {
  it('fills every control from the document', () => {
    const html = renderToString(createElement(MemoryRouter, null, createElement(Billing))).replace(/<!-- -->/g, '')
    expect(html).not.toMatch(/NaN|undefined|\[object Object\]/)
    expect(html).toContain('value="INV"')
    expect(html).toContain('value="CN"')
    expect(html).toMatch(/aria-label="Tax rate"[^>]*value="5"|value="5"[^>]*aria-label="Tax rate"/)
    expect(html).toContain('value="OM100200300"')
    expect(html).toContain('value="Sovereign LLC"')
    expect(html).toContain('value="-3, 0, 7, 14, 30"')
    expect(html).toContain('Reads: 3 days before · on the due date · 7, 14, 30 days after.')
    expect(html).toContain('value="45"')
    expect(html).toContain('Notify the operator')
    expect(html).toContain('Suspend at the platform')
    expect(html).toContain('>Numbering<')
    expect(html).toContain('>Tax<')
    expect(html).toContain('>Collections<')
    expect(html).toContain('No changes')
  })

  // BSS-150: the six provider modules, each with its switch and the reason
  // the engine gives for its state, "on by default because ..." included.
  it('shows the six module switches with the engine\'s reason beside each', () => {
    const html = renderToString(createElement(MemoryRouter, null, createElement(Billing))).replace(/<!-- -->/g, '')
    expect(html).toContain('>Provider modules<')
    for (const st of settings.module_states as Array<{ label: string; enabled: boolean; reason: string }>) {
      const box = new RegExp(`<input type="checkbox"[^>]*aria-label="${st.label}"[^>]*>`).exec(html)
      expect(box, st.label).not.toBeNull()
      expect((box?.[0] ?? '').includes('checked=""'), st.label).toBe(st.enabled)
      expect(html).toContain(`<strong>${st.label}</strong> <span class="muted small">${st.reason.replace(/"/g, '&quot;')}</span>`)
    }
    expect(html).toContain('on by default because the e-invoicing profile &quot;oman&quot; is configured')
    expect(html).not.toContain('The engine did not report its provider modules')
  })

  it('says so when the engine reports no module, and shows a malformed setting\'s sentence', () => {
    const states = settings.module_states
    settings.module_states = []
    settings.modules_error = 'The module setting is malformed: it names "billing", which is not a module.'
    try {
      const html = renderToString(createElement(MemoryRouter, null, createElement(Billing))).replace(/<!-- -->/g, '')
      expect(html).toContain('The engine did not report its provider modules, so they cannot be switched here.')
      expect(html).toContain('The module setting is malformed: it names &quot;billing&quot;, which is not a module.')
    } finally {
      settings.module_states = states
      settings.modules_error = undefined
    }
  })

  // An unreadable setting refuses all six with every switch off: that is no
  // edit, so nothing is to save (a save would write an empty list, every
  // module off). A stored list naming an unknown module is the one case a
  // save repairs, so it counts as changed before any switch moves.
  it('writes the module list only to repair a malformed one, never for an unreadable setting', () => {
    const states = settings.module_states
    const refused = (settings.module_states as Array<{ module: string; label: string }>).map((st) => ({ module: st.module, label: st.label, enabled: false, source: 'refused', reason: `The ${st.label} module is refused because the module setting could not be read.` }))
    settings.module_states = refused
    settings.modules_error = "The module setting could not be read, so every provider module is refused. Try again; if it persists, the engine's database needs attention."
    try {
      const html = renderToString(createElement(MemoryRouter, null, createElement(Billing))).replace(/<!-- -->/g, '')
      expect(html).toContain('The module setting could not be read, so every provider module is refused.')
      expect(html).toContain('No changes')
      expect(html).not.toContain('field changed')
      expect(html).not.toContain('fields changed')

      settings.modules = ['partners', 'billing']
      settings.modules_error = 'The module setting is malformed: it names "billing", which is not a module.'
      const repair = renderToString(createElement(MemoryRouter, null, createElement(Billing))).replace(/<!-- -->/g, '')
      expect(repair).toContain('1 field changed')
      expect(repair).not.toContain('No changes')
    } finally {
      settings.module_states = states
      settings.modules_error = undefined
      settings.modules = null
    }
  })
})
