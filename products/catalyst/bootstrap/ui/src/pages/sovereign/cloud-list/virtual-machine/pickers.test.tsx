/**
 * pickers.test.tsx — INF-260: the image and flavor pickers of the install
 * dialog of bp-virtual-machine.
 *
 *   - The image picker lists the names of the image catalogue.
 *   - The flavor picker lists only the flavors of the cloud profile that carry
 *     the role virtual-machine.
 *   - A read that fails shows its error and a text input, never a dead picker.
 *   - A list that reads empty says why and shows the text input.
 *   - The install form maps the hints machine-image, machine-flavor and hidden,
 *     and renders both pickers, so it registers both widgets.
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import type { WidgetProps } from '@rjsf/utils'

import { EMPTY_FLAVORS, EMPTY_IMAGES, MachineFlavorWidget, MachineImageWidget } from './pickers'
import { buildUiSchema, widgetForHint } from '@/widgets/install/installFormSchema'
import { InstallForm } from '@/widgets/install/InstallForm'
import type { CatalogItem } from '@/lib/catalog.api'

function stub(status: number, body: unknown) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString()
      if (status !== 200) return new Response('{"error":"cloud-profile-missing"}', { status })
      if (url.endsWith('/v1/sovereign/machine-images') || url.endsWith('/v1/sovereign/cloud-profile')) return new Response(JSON.stringify(body), { status: 200 })
      return new Response('{}', { status: 404 })
    }),
  )
}

const props = (onChange: (v: unknown) => void) => ({ id: 'root_flavor', value: undefined, onChange }) as unknown as WidgetProps
const options = (testid: string) => Array.from((screen.getByTestId(testid) as HTMLSelectElement).options).map((o) => o.value)

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('install dialog pickers of bp-virtual-machine', () => {
  it('lists the names of the image catalogue', async () => {
    stub(200, { images: [{ name: 'ubuntu-24.04', osFamily: 'linux' }, { name: 'rocky-9' }] })
    const onChange = vi.fn()
    render(<MachineImageWidget {...props(onChange)} />)
    await screen.findByTestId('install-form-machine-image-select')
    expect(options('install-form-machine-image-select')).toEqual(['', 'ubuntu-24.04', 'rocky-9'])
    fireEvent.change(screen.getByTestId('install-form-machine-image-select'), { target: { value: 'rocky-9' } })
    expect(onChange).toHaveBeenCalledWith('rocky-9')
  })

  it('lists only the flavors of the role virtual-machine', async () => {
    // The route answers the profile's spec, so the flavors sit under compute.
    stub(200, {
      region: 'me-east-215-a',
      compute: { flavors: [{ name: 's3.medium', vcpu: 2, memoryGiB: 4, roles: ['virtual-machine', 'worker'] }, { name: 'c7.large', roles: ['worker'] }, { name: 's3.large', roles: ['virtual-machine'] }] },
    })
    render(<MachineFlavorWidget {...props(vi.fn())} />)
    await screen.findByTestId('install-form-machine-flavor-select')
    expect(options('install-form-machine-flavor-select')).toEqual(['', 's3.medium', 's3.large'])
  })

  it('shows the error of a failed read and falls back to a text input', async () => {
    stub(503, null)
    render(<MachineFlavorWidget {...props(vi.fn())} />)
    expect((await screen.findByText(/cloud-profile: HTTP 503/)).textContent).toContain('type the name')
    expect(screen.getByTestId('install-form-machine-flavor-input')).toBeTruthy()
  })

  it('says why a list that reads empty holds no name and keeps the text input', async () => {
    stub(200, { images: [], compute: { flavors: [{ name: 'c7.large', roles: ['worker'] }] } })
    const onChange = vi.fn()
    render(<MachineImageWidget {...props(onChange)} />)
    render(<MachineFlavorWidget {...props(vi.fn())} />)
    // The status line is there from the first render ('Reading the list…'), so
    // finding it does not wait for the read: wait for the text the read leads to.
    await waitFor(() => expect(screen.getByTestId('install-form-machine-image-status').textContent).toBe(EMPTY_IMAGES))
    await waitFor(() => expect(screen.getByTestId('install-form-machine-flavor-status').textContent).toBe(EMPTY_FLAVORS))
    expect(screen.queryByTestId('install-form-machine-image-select')).toBeNull()
    expect(screen.queryByTestId('install-form-machine-flavor-select')).toBeNull()
    fireEvent.change(screen.getByTestId('install-form-machine-image-input'), { target: { value: 'my-image' } })
    expect(onChange).toHaveBeenCalledWith('my-image')
  })

  it('maps the hints to the widgets the install form registers', async () => {
    expect([widgetForHint('machine-image'), widgetForHint('machine-flavor'), widgetForHint('hidden')]).toEqual(['MachineImageWidget', 'MachineFlavorWidget', 'hidden'])
    const configSchema = {
      type: 'object',
      properties: {
        image: { type: 'string', 'x-catalyst-ui-hint': 'machine-image' },
        flavor: { type: 'string', 'x-catalyst-ui-hint': 'machine-flavor' },
        resolvedImage: { type: 'object', 'x-catalyst-ui-hint': 'hidden' },
      },
    }
    const ui = buildUiSchema(configSchema)
    expect(ui).toMatchObject({ image: { 'ui:widget': 'MachineImageWidget' }, flavor: { 'ui:widget': 'MachineFlavorWidget' }, resolvedImage: { 'ui:widget': 'hidden' } })
    // The install form renders both pickers, so it registers both widgets by those names.
    stub(200, { images: [{ name: 'ubuntu-24.04' }], compute: { flavors: [{ name: 's3.medium', roles: ['virtual-machine'] }] } })
    const blueprint = { name: 'bp-virtual-machine', version: '1.0.0', card: { title: 'Virtual machine' }, origin: 1, source: 'public', raw: { spec: { version: '1.0.0', configSchema } } } as unknown as CatalogItem
    render(<InstallForm blueprint={blueprint} onSubmit={vi.fn()} />)
    await screen.findByTestId('install-form-machine-image-select')
    await screen.findByTestId('install-form-machine-flavor-select')
    expect(options('install-form-machine-image-select')).toEqual(['', 'ubuntu-24.04'])
    expect(options('install-form-machine-flavor-select')).toEqual(['', 's3.medium'])
  })
})
