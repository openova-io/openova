// @vitest-environment happy-dom
import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Customer } from '../api/types'

const { post } = vi.hoisted(() => ({ post: vi.fn(async () => ({})) }))
vi.mock('../api/client', async (orig) => ({ ...(await orig<typeof import('../api/client')>()), api: { post } }))

import { OrganizationIdentityNotice } from './OrganizationIdentityNotice'

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const base = { id: 'c1', slug: 'acme', name: 'ACME LLC', status: 'active', org_slug: 'acme' } as Customer
const undecided = { ...base, org_candidate_uid: 'uid-2', org_candidate_since: '2026-09-01T00:00:00Z' } as Customer

describe('OrganizationIdentityNotice', () => {
  let host: HTMLDivElement
  let root: Root
  const changed = vi.fn(async () => {})
  const show = async (customer: Customer, canDecide = true) =>
    act(async () => root.render(createElement(OrganizationIdentityNotice, { customer, canDecide, onChanged: changed })))
  const click = async (label: string) => {
    const b = [...document.querySelectorAll('button')].find((x) => x.textContent?.trim() === label)
    if (!b) throw new Error(`no button ${label}`)
    await act(async () => b.click())
  }

  beforeEach(() => {
    post.mockClear()
    changed.mockClear()
    host = document.body.appendChild(document.createElement('div'))
    root = createRoot(host)
  })
  afterEach(async () => {
    await act(async () => root.unmount())
    host.remove()
  })

  it('says nothing on a record that is decided', async () => {
    await show(base)
    expect(host.textContent).toBe('')
  })

  it('sends the answer with the identity the page showed', async () => {
    await show(undecided)
    expect(host.textContent).toContain('Nothing is billed for it until this is decided')
    await click('A new Organization')
    expect(post).not.toHaveBeenCalled()
    await click('Close this record')
    expect(post).toHaveBeenCalledWith('/customers/c1/organization-identity', { decision: 'close', candidate: 'uid-2' })
    expect(changed).toHaveBeenCalled()
  })

  it('continues the record when it is the same Organization', async () => {
    await show(undecided)
    await click('Same Organization')
    await click('Continue this record')
    expect(post).toHaveBeenCalledWith('/customers/c1/organization-identity', { decision: 'continue', candidate: 'uid-2' })
  })

  it('shows the refusal and keeps the question open', async () => {
    post.mockRejectedValueOnce(new Error('the Organization has changed'))
    await show(undecided)
    await click('Same Organization')
    await click('Continue this record')
    expect(document.body.textContent).toContain('the Organization has changed')
    expect(changed).not.toHaveBeenCalled()
  })

  it('offers no answer to a reader who may not decide', async () => {
    await show(undecided, false)
    expect(host.querySelectorAll('button')).toHaveLength(0)
  })

  it('says whose closed record it is', async () => {
    await show({ ...base, slug: 'acme-closed-1', org_slug: null, org_former_slug: 'acme', org_closed_at: '2026-09-02T00:00:00Z' } as Customer)
    expect(host.textContent).toContain('closed record of an earlier Organization acme')
  })
})
