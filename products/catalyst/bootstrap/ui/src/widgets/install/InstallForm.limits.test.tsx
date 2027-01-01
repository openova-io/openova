/**
 * InstallForm.limits.test.tsx — the order form of the website, drawn from the
 * published Blueprint: it shows a customer's settings with their limits and
 * nothing else, takes each at its limit, and refuses the value beyond it with
 * a sentence.
 */

import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import { load } from 'js-yaml'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'

import type { CatalogItem } from '@/lib/catalog.api'
import { InstallForm } from './InstallForm'
import { visibleSchema } from './installFormSchema'

afterEach(() => cleanup())

const website: CatalogItem = {
  name: 'bp-wordpress-tenant',
  version: '1.0.0',
  card: { title: 'WordPress' },
  origin: 1,
  source: 'public',
  raw: load(
    readFileSync(resolve(process.cwd(), '../../../../platform/wordpress-tenant/blueprint.yaml'), 'utf8'),
  ) as CatalogItem['raw'],
}

const REPLICAS = 'root_wordpress_replicas'
const INSTANCES = 'root_database_cluster_instances'
const STORAGE = 'root_database_cluster_storageSize'
const STORAGE_SAYS =
  'From 10Gi to 250Gi for each copy, a whole number followed by Gi. It can grow later and never shrink.'

const input = (id: string) => document.getElementById(id) as HTMLInputElement
const say = (id: string) =>
  (input(id).getAttribute('aria-describedby') ?? '')
    .split(' ')
    .map((d) => document.getElementById(d)?.textContent ?? '')
    .join(' ')

function order(values: Record<string, string>, stored?: Record<string, unknown>) {
  const onSubmit = vi.fn()
  render(<InstallForm blueprint={website} onSubmit={onSubmit} initialFormData={stored} />)
  for (const [id, value] of Object.entries(values)) fireEvent.change(input(id), { target: { value } })
  fireEvent.click(screen.getByTestId('install-form-submit-btn'))
  return onSubmit
}

describe('the order form of the website', () => {
  it('shows exactly the settings of a customer, each labelled and with its limits', () => {
    render(<InstallForm blueprint={website} onSubmit={vi.fn()} />)
    expect([...document.querySelectorAll('input')].map((i) => i.id).sort()).toEqual([INSTANCES, STORAGE, REPLICAS])
    expect(screen.getByLabelText(/Copies of the website/)).toBe(input(REPLICAS))
    expect(screen.getByLabelText(/Database copies in each region/)).toBe(input(INSTANCES))
    expect(screen.getByLabelText(/Database storage/)).toBe(input(STORAGE))
    expect(say(REPLICAS)).toContain('From 1 to 8.')
    expect(say(INSTANCES)).toContain('From 1 to 5.')
    expect(say(STORAGE)).toContain(STORAGE_SAYS)
  })

  it('orders the defaults when nobody types', () => {
    expect(order({}).mock.calls).toEqual([
      [{ wordpress: { replicas: 1 }, database: { cluster: { instances: 1, storageSize: '10Gi' } } }],
    ])
  })

  it('takes each setting at its largest', () => {
    expect(order({ [REPLICAS]: '8', [INSTANCES]: '5', [STORAGE]: '250Gi' }).mock.calls).toEqual([
      [{ wordpress: { replicas: 8 }, database: { cluster: { instances: 5, storageSize: '250Gi' } } }],
    ])
  })

  it.each([
    [REPLICAS, '9', 'Copies of the website can be at most 8.'],
    [REPLICAS, '0', 'Copies of the website must be at least 1.'],
    [REPLICAS, '1.5', 'Copies of the website must be a whole number.'],
    [INSTANCES, '6', 'Database copies in each region can be at most 5.'],
    [STORAGE, '251Gi', `Database storage does not take this value. ${STORAGE_SAYS}`],
    [STORAGE, '9Gi', `Database storage does not take this value. ${STORAGE_SAYS}`],
  ])('refuses %s = %s with a sentence it announces', (id, value, sentence) => {
    expect(order({ [id]: value })).not.toHaveBeenCalled()
    expect(screen.getByRole('alert').textContent).toBe(sentence)
    expect(input(id).getAttribute('aria-invalid')).toBe('true')
    expect(say(id)).toContain(sentence)
    expect(document.activeElement).toBe(input(id))
  })

  it('keeps what the platform wrote when a stored website is saved', () => {
    const stored = { orgDomain: 'acme.example', adminUser: { email: 'owner@acme.example' }, wordpress: { replicas: 2 } }
    expect(order({ [REPLICAS]: '3' }, stored).mock.calls[0][0]).toMatchObject({
      orgDomain: 'acme.example',
      adminUser: { email: 'owner@acme.example' },
      wordpress: { replicas: 3 },
    })
  })
})

describe('visibleSchema', () => {
  it('leaves out a hidden field, its requirement and an object with nothing else in it', () => {
    const hidden = { type: 'string', 'x-catalyst-ui-hint': 'hidden' }
    const shown = { type: 'string' }
    expect(
      visibleSchema({
        type: 'object',
        required: ['a', 'b'],
        additionalProperties: false,
        properties: { a: hidden, b: shown, c: { type: 'object', properties: { d: hidden } } },
      }),
    ).toEqual({ type: 'object', required: ['b'], properties: { b: shown } })
  })
})
