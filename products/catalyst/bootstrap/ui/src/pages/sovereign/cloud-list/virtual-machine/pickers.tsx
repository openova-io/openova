/**
 * pickers.tsx — the image and flavor pickers of the install dialog of
 * bp-virtual-machine (INF-260).
 *
 * The configSchema of bp-virtual-machine marks `image` with the hint
 * `machine-image` and `flavor` with the hint `machine-flavor`. The generic
 * install dialog maps those hints to the two widgets below:
 *
 *   - MachineImageWidget lists the names of the image catalogue,
 *     `GET /api/v1/sovereign/machine-images` (INF-250). The intent writer
 *     resolves the picked name against the same catalogue when it commits.
 *   - MachineFlavorWidget lists the flavors of the cloud profile,
 *     `GET /api/v1/sovereign/cloud-profile` (the profile's spec, so the
 *     flavors are `compute.flavors`), that carry the role `virtual-machine`.
 *
 * A read that fails shows its error and falls back to a text input, so the
 * dialog never blocks on a picker: the write route refuses an unknown name.
 * A list that reads but holds no name says why, with the same text input.
 */
import { useEffect, useState } from 'react'
import type { WidgetProps } from '@rjsf/utils'

import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'

/** The role a flavor of the cloud profile carries to size a virtual machine. */
export const VM_FLAVOR_ROLE = 'virtual-machine'

interface ImageEntry {
  name?: string
}
interface FlavorEntry {
  name?: string
  roles?: string[]
}

export async function fetchMachineImageNames(): Promise<string[]> {
  const r = await authedFetch(`${API_BASE}/v1/sovereign/machine-images`)
  if (!r.ok) throw new Error(`machine-images: HTTP ${r.status}`)
  const body = (await r.json()) as { images?: ImageEntry[] }
  return (body.images ?? []).map((i) => i.name ?? '').filter((n) => n !== '')
}

export async function fetchMachineFlavorNames(): Promise<string[]> {
  const r = await authedFetch(`${API_BASE}/v1/sovereign/cloud-profile`)
  if (!r.ok) throw new Error(`cloud-profile: HTTP ${r.status}`)
  // The route answers the profile's spec: the flavors sit under compute.
  const body = (await r.json()) as { compute?: { flavors?: FlavorEntry[] } }
  return (body.compute?.flavors ?? [])
    .filter((f) => (f.roles ?? []).includes(VM_FLAVOR_ROLE))
    .map((f) => f.name ?? '')
    .filter((n) => n !== '')
}

const inputClass =
  'w-full rounded-md border border-[var(--color-border)] bg-[var(--color-bg)] px-3 py-2 text-sm text-[var(--color-text)] focus:border-[var(--color-accent)] focus:outline-none'

/** What a picker says when its list reads but holds no name. */
export const EMPTY_IMAGES = 'The image catalogue holds no image; type the name.'
export const EMPTY_FLAVORS = `The cloud profile gives no flavor the role ${VM_FLAVOR_ROLE}; type the name.`

function NamePicker({ props, load, testid, empty }: { props: WidgetProps; load: () => Promise<string[]>; testid: string; empty: string }) {
  const { id, value, required, disabled, readonly, onChange } = props
  const [names, setNames] = useState<string[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  useEffect(() => {
    let live = true
    load().then(
      (n) => live && setNames(n),
      (e: unknown) => live && setError(e instanceof Error ? e.message : String(e)),
    )
    return () => {
      live = false
    }
  }, [load])
  const change = (v: string) => onChange(v === '' ? undefined : v)
  if (names === null || names.length === 0) {
    return (
      <div>
        <input type="text" id={id} disabled={disabled} readOnly={readonly} required={required} value={value ?? ''} onChange={(e) => change(e.target.value)} className={inputClass} data-testid={`${testid}-input`} />
        <p className="mt-1 text-xs text-[var(--color-text-dim)]" data-testid={`${testid}-status`}>
          {names !== null ? empty : error ? `The list could not be read (${error}); type the name.` : 'Reading the list…'}
        </p>
      </div>
    )
  }
  return (
    <select id={id} disabled={disabled || readonly} required={required} value={value ?? ''} onChange={(e) => change(e.target.value)} className={inputClass} data-testid={`${testid}-select`}>
      <option value="">—</option>
      {names.map((n) => (
        <option key={n} value={n}>
          {n}
        </option>
      ))}
    </select>
  )
}

export function MachineImageWidget(props: WidgetProps) {
  return <NamePicker props={props} load={fetchMachineImageNames} testid="install-form-machine-image" empty={EMPTY_IMAGES} />
}

export function MachineFlavorWidget(props: WidgetProps) {
  return <NamePicker props={props} load={fetchMachineFlavorNames} testid="install-form-machine-flavor" empty={EMPTY_FLAVORS} />
}
