/**
 * ClusterClassChooser.test.tsx — NET-328: the cluster class of a region is a
 * choice, and features follow its capabilities (ADR-0037).
 *
 *   - Every admitted class is listed; a class that cannot host the chosen role
 *     stays listed, disabled, with the reason; it is never hidden.
 *   - The panel of the chosen class lists every feature; a feature whose
 *     capability is false shows as not available with the reason and offers
 *     no control.
 *   - A failed read shows its error; an empty list says so; the route is read
 *     at /v1/sovereign/cluster-classes and its detail reaches the error.
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'

import { ClusterClassChooser } from './ClusterClassChooser'
import { fetchClusterClasses, type AdmittedClusterClasses, type ClusterClass } from './clusterClasses.api'

const all = (available: boolean, without: Record<string, string> = {}) =>
  ['control-plane', 'organization-workloads', 'multi-region', 'gateway', 'encryption-in-transit'].map((id) => ({
    id,
    title: `Title of ${id}`,
    available: available && !(id in without),
    ...(id in without ? { reason: without[id] } : {}),
  }))

const reference: ClusterClass = {
  name: 'reference-k3s-cilium',
  kind: 'reference',
  provider: 'any',
  distribution: 'k3s',
  mayHostControlPlane: true,
  capabilities: { 'mesh.cilium': true },
  features: all(true),
}

const managed: ClusterClass = {
  name: 'cce-standard-vpc',
  kind: 'managed-byo-cilium',
  provider: 'huawei',
  distribution: 'cce',
  mayHostControlPlane: false,
  capabilities: { 'mesh.cilium': false },
  notes: 'A managed class.',
  features: all(true, {
    'control-plane': 'the class file sets mayHostControlPlane to false',
    'multi-region': 'mesh.cilium is false on this class: one region only',
    'encryption-in-transit': 'encryption.wireguard is false on this class',
  }),
}

// A class refused for Organization workloads: policy.cilium is false.
const opaque: ClusterClass = {
  name: 'opaque-k8s',
  kind: 'managed-opaque',
  provider: 'huawei',
  distribution: 'cce',
  mayHostControlPlane: false,
  capabilities: { 'policy.cilium': false },
  features: all(true, {
    'control-plane':
      'the class file sets mayHostControlPlane to false; false on this class: policy.cilium; the control plane needs every capability',
    'organization-workloads': 'policy.cilium is false on this class: the class is refused for Organizations',
  }),
}

const admitted: AdmittedClusterClasses = { provider: 'huawei', classes: [reference, managed, opaque] }

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('ClusterClassChooser', () => {
  it('lists every admitted class and shows the features of the chosen one, not available ones with the reason', async () => {
    let resolve: (a: AdmittedClusterClasses) => void = () => {}
    const pending = new Promise<AdmittedClusterClasses>((r) => {
      resolve = r
    })
    render(<ClusterClassChooser load={() => pending} />)
    expect(screen.getByTestId('cluster-class-loading').textContent).toBe('Loading cluster classes…')
    resolve(admitted)
    expect(await screen.findByTestId('cluster-class')).toBeTruthy()
    expect(screen.queryByTestId('cluster-class-loading')).toBeNull()
    expect(screen.getByTestId('cluster-class-limit').textContent).toBe(
      'Creating a region on the chosen class is not yet offered from this page.',
    )
    // Organization workloads is the default role: the reference and the
    // managed class may host it; the opaque class stays listed, refused.
    expect((screen.getByTestId('cluster-class-role-organization-workloads') as HTMLInputElement).checked).toBe(true)
    expect((screen.getByTestId('cluster-class-radio-reference-k3s-cilium') as HTMLInputElement).disabled).toBe(false)
    expect((screen.getByTestId('cluster-class-radio-cce-standard-vpc') as HTMLInputElement).disabled).toBe(false)
    expect(screen.queryByTestId('cluster-class-refused-cce-standard-vpc')).toBeNull()
    expect(screen.getByTestId('cluster-class-option-opaque-k8s').getAttribute('data-eligible')).toBe('false')
    expect((screen.getByTestId('cluster-class-radio-opaque-k8s') as HTMLInputElement).disabled).toBe(true)
    expect(screen.getByTestId('cluster-class-refused-opaque-k8s').textContent).toBe(
      'Refused for Organization workloads: policy.cilium is false on this class: the class is refused for Organizations',
    )
    expect(screen.getByTestId('cluster-class-prompt')).toBeTruthy()

    fireEvent.click(screen.getByTestId('cluster-class-radio-cce-standard-vpc'))
    const panel = screen.getByTestId('cluster-class-features')
    expect(panel.querySelectorAll('li')).toHaveLength(managed.features.length)
    const multi = screen.getByTestId('cluster-class-feature-multi-region')
    expect(multi.getAttribute('data-available')).toBe('false')
    expect(multi.textContent).toContain('Not available on this class: mesh.cilium is false on this class: one region only')
    // A feature that is not available offers no control.
    expect(multi.querySelector('input, button, select')).toBeNull()
    const gateway = screen.getByTestId('cluster-class-feature-gateway')
    expect(gateway.getAttribute('data-available')).toBe('true')
    expect(gateway.textContent).toContain('Available')
    expect(gateway.textContent).not.toContain('Not available')
    expect(screen.getByTestId('cluster-class-feature-control-plane').getAttribute('data-available')).toBe('false')
  })

  it('keeps a class that cannot host the control plane listed, disabled, with the reason', async () => {
    render(<ClusterClassChooser load={() => Promise.resolve(admitted)} />)
    fireEvent.click(await screen.findByTestId('cluster-class-radio-cce-standard-vpc'))
    expect(screen.getByTestId('cluster-class-features')).toBeTruthy()

    fireEvent.click(screen.getByTestId('cluster-class-role-control-plane'))
    const option = screen.getByTestId('cluster-class-option-cce-standard-vpc')
    expect(option.getAttribute('data-eligible')).toBe('false')
    expect((screen.getByTestId('cluster-class-radio-cce-standard-vpc') as HTMLInputElement).disabled).toBe(true)
    expect(screen.getByTestId('cluster-class-refused-cce-standard-vpc').textContent).toBe(
      'Refused for the Sovereign control plane: the class file sets mayHostControlPlane to false',
    )
    expect(screen.getByTestId('cluster-class-refused-opaque-k8s').textContent).toBe(
      'Refused for the Sovereign control plane: the class file sets mayHostControlPlane to false; false on this class: policy.cilium; the control plane needs every capability',
    )
    // The managed class is not shown as chosen; the reference class still may be.
    expect(screen.queryByTestId('cluster-class-features')).toBeNull()
    expect((screen.getByTestId('cluster-class-radio-cce-standard-vpc') as HTMLInputElement).checked).toBe(false)
    expect(screen.queryByTestId('cluster-class-refused-reference-k3s-cilium')).toBeNull()
    // The choice comes back with the role.
    fireEvent.click(screen.getByTestId('cluster-class-role-organization-workloads'))
    expect(screen.getByTestId('cluster-class-features').querySelector('h3')?.textContent).toBe(
      'Features of cce-standard-vpc',
    )
    expect((screen.getByTestId('cluster-class-radio-cce-standard-vpc') as HTMLInputElement).checked).toBe(true)
    fireEvent.click(screen.getByTestId('cluster-class-role-control-plane'))
    fireEvent.click(screen.getByTestId('cluster-class-radio-reference-k3s-cilium'))
    expect(screen.getByTestId('cluster-class-feature-multi-region').getAttribute('data-available')).toBe('true')
  })

  it('shows the error of a failed read and says when no class is admitted', async () => {
    render(<ClusterClassChooser load={() => Promise.reject(new Error('cluster-classes: HTTP 503'))} />)
    expect((await screen.findByRole('alert')).textContent).toBe(
      'The cluster classes could not be read: cluster-classes: HTTP 503',
    )
    cleanup()
    render(<ClusterClassChooser load={() => Promise.resolve({ provider: 'hetzner', classes: [] })} />)
    expect((await screen.findByTestId('cluster-class-empty')).textContent).toBe('No cluster class is admitted on hetzner.')
  })

  it('reads the route and carries its detail into the error', async () => {
    const seen: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        seen.push(typeof input === 'string' ? input : input.toString())
        return new Response('{"error":"cloud-provider-missing","detail":"CLOUD_PROVIDER is not set"}', { status: 503 })
      }),
    )
    await expect(fetchClusterClasses()).rejects.toThrow('cluster-classes: HTTP 503 — CLOUD_PROVIDER is not set')
    expect(seen.some((u) => u.endsWith('/v1/sovereign/cluster-classes'))).toBe(true)

    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify(admitted), { status: 200 })))
    // The body is taken as the route answers it: nothing is added or filled in.
    expect(await fetchClusterClasses()).toEqual(admitted)
  })
})
