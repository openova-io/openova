import { createElement } from 'react'
import { renderToString } from 'react-dom/server'
import { MemoryRouter } from 'react-router-dom'
import { describe, expect, it, vi } from 'vitest'

/**
 * BSS-302 — where this instance reports its usage, on the Billing page: the
 * parent's address, whether a link secret is stored (never the secret), the
 * id the parent registered this instance under, and each reported day with
 * where it stands at the parent.
 */

const uplink = {
  mode: 'push' as 'push' | 'none',
  url: 'https://billing.parent.example',
  secret_set: true,
  instance_id: '7d1c2a90-0b4e-4f6a-9d3e-2c1b0a987654',
  updated_at: '2026-09-18T08:00:00Z',
  days: [
    { day: '2026-09-19', revision: 2, queued_at: '2026-09-20T01:00:00Z', closed: false },
    { day: '2026-09-18', revision: 1, queued_at: '2026-09-19T01:00:00Z', accepted_at: '2026-09-19T01:00:03Z', closed: false },
    { day: '2026-08-31', revision: 4, queued_at: '2026-09-19T09:00:00Z', closed: true },
  ] as Array<{ day: string; revision: number; queued_at: string; accepted_at?: string; closed: boolean }>,
}

vi.mock('../lib/useQuery', () => ({
  useQuery: (path: string | null) => ({ data: path === '/billing-settings/uplink' ? uplink : null, error: '', loading: false, reload: async () => {}, setData: () => {} }),
}))

import { BillingUplink, dayState, validateUplink, yesterday } from './BillingUplink'

function html(): string {
  const out = renderToString(createElement(MemoryRouter, null, createElement(BillingUplink))).replace(/<!-- -->/g, '')
  expect(out).not.toMatch(/NaN|undefined|\[object Object\]/)
  return out
}

describe('BillingUplink renders the uplink', () => {
  it('shows the parent, the stored secret as a fact, this instance and every day with its state', () => {
    const out = html()
    expect(out).toContain('>Usage reporting<')
    expect(out).toContain('to the parent at <span class="mono">https://billing.parent.example</span>')
    expect(out).toContain('<dt>Link secret</dt><dd>stored</dd>')
    expect(out).toContain('7d1c2a90-0b4e-4f6a-9d3e-2c1b0a987654')
    expect(out).toContain('href="/finance/outbox"')
    expect(out).toContain('2026-09-19')
    expect(out).toContain('waiting for the parent')
    expect(out).toContain('accepted 2026-09-19 01:00Z')
    expect(out).toContain('the parent closed that month')
    expect(out).toMatch(/<button type="button">Change<\/button>/)
    expect(out).toMatch(/<button type="button">Report a day now<\/button>/)
    // The editors are closed until a button opens them.
    expect(out).not.toContain('aria-label="Link secret"')
    expect(out).not.toContain('aria-label="Day"')
  })

  it('says reporting is off, and offers no report, when the mode is none', () => {
    const saved = { ...uplink, days: [...uplink.days] }
    uplink.mode = 'none'
    uplink.secret_set = false
    uplink.days = []
    try {
      const out = html()
      expect(out).toContain('off — this instance reports its usage to no parent')
      expect(out).toContain('<dt>Link secret</dt><dd>none stored</dd>')
      expect(out).toMatch(/<button type="button" disabled="">Report a day now<\/button>/)
      expect(out).toContain('No day reported yet')
      expect(out).toContain('Reporting is off.')
    } finally {
      Object.assign(uplink, saved)
    }
  })
})

describe('validateUplink', () => {
  const cases: Array<{ name: string; form: { mode: 'push' | 'none'; url: string; secret: string }; secretSet: boolean; want: Record<string, string> }> = [
    { name: 'push with an address and a new secret', form: { mode: 'push', url: 'https://billing.parent.example', secret: 's3cr3t' }, secretSet: false, want: {} },
    { name: 'push keeping the stored secret', form: { mode: 'push', url: 'https://billing.parent.example/', secret: '' }, secretSet: true, want: {} },
    { name: 'push without an address', form: { mode: 'push', url: '  ', secret: 's' }, secretSet: false, want: { url: "The parent's address is needed to report to it." } },
    { name: 'push to http', form: { mode: 'push', url: 'http://billing.parent.example', secret: 's' }, secretSet: false, want: { url: 'The address must be https://, with a host.' } },
    { name: 'push without a host', form: { mode: 'push', url: 'https://', secret: 's' }, secretSet: false, want: { url: 'The address must be https://, with a host.' } },
    { name: 'push with no secret and none stored', form: { mode: 'push', url: 'https://p.example', secret: '' }, secretSet: false, want: { secret: 'The link secret the parent issued for this instance is needed.' } },
    { name: 'a secret with spaces around it', form: { mode: 'push', url: 'https://p.example', secret: ' s ' }, secretSet: true, want: { secret: 'Paste the secret as the parent issued it, without spaces around it.' } },
    { name: 'off with nothing', form: { mode: 'none', url: '', secret: '' }, secretSet: false, want: {} },
    { name: 'off with a malformed address', form: { mode: 'none', url: 'ftp://p.example', secret: '' }, secretSet: false, want: { url: 'The address must be https://, with a host.' } },
  ]
  for (const c of cases) {
    it(c.name, () => {
      expect(validateUplink(c.form, c.secretSet)).toEqual(c.want)
    })
  }
})

describe('dayState and yesterday', () => {
  it('reads closed before accepted, and queued otherwise', () => {
    expect(dayState({ day: '2026-08-31', revision: 1, queued_at: '2026-09-01T01:00:00Z', accepted_at: '2026-09-01T01:00:01Z', closed: true }).badge).toBe('closed')
    expect(dayState({ day: '2026-08-31', revision: 1, queued_at: '2026-09-01T01:00:00Z', accepted_at: '2026-09-01T01:00:01Z', closed: false })).toEqual({ badge: 'accepted', kind: 'ok', text: 'accepted 2026-09-01 01:00Z' })
    expect(dayState({ day: '2026-08-31', revision: 1, queued_at: '2026-09-01T01:00:00Z', closed: false })).toEqual({ badge: 'queued', kind: 'warn', text: 'waiting for the parent' })
  })
  it('is the UTC day before', () => {
    expect(yesterday(new Date('2026-09-20T00:30:00Z'))).toBe('2026-09-19')
    expect(yesterday(new Date('2026-03-01T23:59:00Z'))).toBe('2026-02-28')
  })
})
