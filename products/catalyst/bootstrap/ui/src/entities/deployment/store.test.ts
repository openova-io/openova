/**
 * store.test.ts — vitest coverage for the wizard store mutations introduced
 * by #169 (BYO domain).
 */

import { describe, it, expect, beforeEach } from 'vitest'
import { useWizardStore } from './store'
import { INITIAL_WIZARD_STATE } from './model'

beforeEach(() => {
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
})

describe('wizard store — domain mode', () => {
  it('clears pool subdomain when switching to byo-manual', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      sovereignSubdomain: 'omantel-prod',
    })
    useWizardStore.getState().setSovereignDomainMode('byo-manual')
    expect(useWizardStore.getState().sovereignSubdomain).toBe('')
  })

  it('clears registrar credentials when switching to pool', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      sovereignDomainMode: 'byo-api',
      sovereignByoDomain: 'acme.com',
      registrarType: 'cloudflare',
      registrarToken: 'secret-cf-token',
      registrarTokenValidated: true,
    })
    useWizardStore.getState().setSovereignDomainMode('pool')
    const s = useWizardStore.getState()
    expect(s.sovereignByoDomain).toBe('')
    expect(s.registrarType).toBeNull()
    expect(s.registrarToken).toBe('')
    expect(s.registrarTokenValidated).toBe(false)
  })

  it('keeps the typed BYO domain when switching from byo-manual to byo-api', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      sovereignDomainMode: 'byo-manual',
      sovereignByoDomain: 'acme.com',
    })
    useWizardStore.getState().setSovereignDomainMode('byo-api')
    expect(useWizardStore.getState().sovereignByoDomain).toBe('acme.com')
  })
})

describe('wizard store — registrar credentials', () => {
  it('invalidates the validated flag on every token edit', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      sovereignDomainMode: 'byo-api',
      registrarType: 'cloudflare',
      registrarToken: 'old',
      registrarTokenValidated: true,
    })
    useWizardStore.getState().setRegistrarToken('new')
    expect(useWizardStore.getState().registrarTokenValidated).toBe(false)
  })

  it('invalidates the validated flag on registrar swap', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      sovereignDomainMode: 'byo-api',
      registrarType: 'cloudflare',
      registrarToken: 'cf-token',
      registrarTokenValidated: true,
    })
    useWizardStore.getState().setRegistrarType('godaddy')
    expect(useWizardStore.getState().registrarTokenValidated).toBe(false)
  })

  it('clearRegistrarCredentials wipes all three fields', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      sovereignDomainMode: 'byo-api',
      registrarType: 'cloudflare',
      registrarToken: 'cf-token',
      registrarTokenValidated: true,
    })
    useWizardStore.getState().clearRegistrarCredentials()
    const s = useWizardStore.getState()
    expect(s.registrarType).toBeNull()
    expect(s.registrarToken).toBe('')
    expect(s.registrarTokenValidated).toBe(false)
  })
})

describe('wizard store — marketplace mode (#710 wave 3a)', () => {
  // TBD-V4 (issue #1968, 2026-05-19): default flipped false → true at source
  // so franchised Sovereigns provision marketplace-enabled out of the box.
  // The wizard's StepMarketplace toggle is now an opt-OUT control. PR #1967
  // already flipped the chart-side slot fallback to `${MARKETPLACE_ENABLED:-
  // true}`; this test mirrors the matching source-side default flip on the
  // wizard store + INITIAL_WIZARD_STATE (model.ts:496).
  it('defaults marketplaceEnabled to true and brand to empty strings', () => {
    const s = useWizardStore.getState()
    expect(s.marketplaceEnabled).toBe(true)
    expect(s.marketplaceBrand).toEqual({ name: '', tagline: '', primaryColor: '' })
  })

  it('setMarketplaceEnabled flips the flag without touching the brand', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      marketplaceBrand: { name: 'Acme', tagline: 'Apps for the regulated cloud', primaryColor: '#38BDF8' },
    })
    useWizardStore.getState().setMarketplaceEnabled(true)
    const s = useWizardStore.getState()
    expect(s.marketplaceEnabled).toBe(true)
    expect(s.marketplaceBrand).toEqual({
      name: 'Acme',
      tagline: 'Apps for the regulated cloud',
      primaryColor: '#38BDF8',
    })
  })

  it('setMarketplaceBrand merges partial updates into the existing brand', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      marketplaceBrand: { name: 'Acme', tagline: 'old tagline', primaryColor: '#000000' },
    })
    useWizardStore.getState().setMarketplaceBrand({ tagline: 'new tagline' })
    expect(useWizardStore.getState().marketplaceBrand).toEqual({
      name: 'Acme',
      tagline: 'new tagline',
      primaryColor: '#000000',
    })
  })
})

describe('wizard store — persistence hygiene', () => {
  it('drops registrarToken and registrarTokenValidated from the persist payload', () => {
    useWizardStore.setState({
      ...INITIAL_WIZARD_STATE,
      sovereignDomainMode: 'byo-api',
      registrarType: 'cloudflare',
      registrarToken: 'super-secret-token',
      registrarTokenValidated: true,
    })
    const raw = window.localStorage.getItem('openova-catalyst-wizard')
    expect(raw).toBeTruthy()
    if (raw) {
      const parsed = JSON.parse(raw) as { state: Record<string, unknown> }
      expect('registrarToken' in parsed.state).toBe(false)
      expect('registrarTokenValidated' in parsed.state).toBe(false)
      expect(parsed.state.registrarType).toBe('cloudflare')
    }
  })

  it('never keeps the answer on the cloud key, and forgets it with the key', () => {
    useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
    expect(useWizardStore.getState().credentialShared).toBeNull()
    useWizardStore.getState().setCredentialShared(false)
    const raw = window.localStorage.getItem('openova-catalyst-wizard')
    expect(raw).toBeTruthy()
    expect('credentialShared' in (JSON.parse(raw!) as { state: object }).state).toBe(false)
    useWizardStore.getState().setCredential('access_key', 'another')
    expect(useWizardStore.getState().credentialShared).toBeNull()
  })
})
