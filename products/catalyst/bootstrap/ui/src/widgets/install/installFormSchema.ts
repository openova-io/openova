/**
 * installFormSchema.ts — pure helpers used by InstallForm. Lifted into
 * their own module so the React component file exports only the
 * component (per react-refresh/only-export-components).
 *
 * Per BLUEPRINT-AUTHORING.md §4 each schema field can carry a
 * `x-catalyst-ui-hint` extension that selects a custom widget:
 *
 *   x-catalyst-ui-hint: password         → masked input
 *   x-catalyst-ui-hint: domain-picker    → custom widget
 *   x-catalyst-ui-hint: application-ref  → existing-Applications dropdown
 *   x-catalyst-ui-hint: secret-ref       → K8s Secret reference
 *
 * Unknown hint values are tolerated (the field renders with the
 * default widget). The widget name strings (PasswordWidget,
 * DomainPickerWidget, ...) match the keys of the registry the
 * InstallForm component supplies to RJSF.
 */

import type { RJSFValidationError, UiSchema } from '@rjsf/utils'

import type { CatalogItem } from '@/lib/catalog.api'

/** UIHint values consumed by the install form. */
// `machine-image` and `machine-flavor` pick from the image catalogue and the
// cloud profile (INF-260); `hidden` marks a field the write route fills, which
// the dialog does not show.
export type UIHint =
  | 'password'
  | 'domain-picker'
  | 'application-ref'
  | 'secret-ref'
  | 'machine-image'
  | 'machine-flavor'
  | 'hidden'

const KNOWN_HINTS: ReadonlySet<UIHint> = new Set([
  'password',
  'domain-picker',
  'application-ref',
  'secret-ref',
  'machine-image',
  'machine-flavor',
  'hidden',
])

/**
 * widgetForHint maps a x-catalyst-ui-hint value to the registered
 * widget name. Returns undefined for unknown hints so the caller can
 * skip the UiSchema entry and let RJSF render the default widget.
 */
export function widgetForHint(hint: UIHint): string | undefined {
  switch (hint) {
    case 'password':
      return 'PasswordWidget'
    case 'domain-picker':
      return 'DomainPickerWidget'
    case 'application-ref':
      return 'ApplicationRefWidget'
    case 'secret-ref':
      return 'SecretRefWidget'
    case 'machine-image':
      return 'MachineImageWidget'
    case 'machine-flavor':
      return 'MachineFlavorWidget'
    case 'hidden':
      return 'hidden'
    default:
      return undefined
  }
}

/**
 * buildUiSchema — walk the configSchema recursively and project every
 * `x-catalyst-ui-hint: <hint>` field onto an RJSF UiSchema entry that
 * picks the corresponding widget name.
 */
export function buildUiSchema(schema: unknown): UiSchema {
  const out: UiSchema = {}
  walk(schema, out)
  return out
}

function walk(schema: unknown, ui: UiSchema): void {
  if (!schema || typeof schema !== 'object') return
  const obj = schema as Record<string, unknown>
  const props = obj.properties as Record<string, unknown> | undefined
  if (!props) return
  for (const [key, raw] of Object.entries(props)) {
    if (!raw || typeof raw !== 'object') continue
    const fieldSchema = raw as Record<string, unknown>
    const hintRaw = fieldSchema['x-catalyst-ui-hint']
    if (typeof hintRaw === 'string' && KNOWN_HINTS.has(hintRaw as UIHint)) {
      const widget = widgetForHint(hintRaw as UIHint)
      if (widget) ui[key] = { ...(ui[key] ?? {}), 'ui:widget': widget }
    }
    const limits = limitsText(fieldSchema)
    if (limits) ui[key] = { ...(ui[key] ?? {}), 'ui:help': limits }
    if ((fieldSchema.type as string | undefined) === 'object' && fieldSchema.properties) {
      const nested: UiSchema = ui[key] && typeof ui[key] === 'object' ? (ui[key] as UiSchema) : {}
      walk(fieldSchema, nested)
      if (Object.keys(nested).length > 0) ui[key] = nested
    }
  }
}

/** limitsText — what a number may be, shown under its field before anyone types. */
function limitsText(field: Record<string, unknown>): string | undefined {
  const { minimum, maximum } = field
  if (typeof minimum === 'number' && typeof maximum === 'number') return `From ${minimum} to ${maximum}.`
  if (typeof maximum === 'number') return `At most ${maximum}.`
  if (typeof minimum === 'number') return `At least ${minimum}.`
  return undefined
}

/**
 * visibleSchema — the configSchema without what the platform sets: fields with
 * the hint `hidden`, and objects in which nothing else is left. Leaving them
 * out, not just hiding them, also keeps a required field nobody can see from
 * stopping the order. The server checks the order against the whole schema.
 */
export function visibleSchema(schema: unknown): unknown {
  if (!schema || typeof schema !== 'object') return schema
  const obj = schema as Record<string, unknown>
  if (!obj.properties || typeof obj.properties !== 'object') return schema
  const properties: Record<string, unknown> = {}
  let dropped = false
  for (const [key, raw] of Object.entries(obj.properties)) {
    const field = raw as Record<string, unknown>
    if (field?.['x-catalyst-ui-hint'] === 'hidden') {
      dropped = true
      continue
    }
    const seen = visibleSchema(field) as Record<string, unknown>
    if (seen !== field && Object.keys(seen.properties as object).length === 0) {
      dropped = true
      continue
    }
    properties[key] = seen
  }
  const out: Record<string, unknown> = { ...obj, properties }
  if (dropped) {
    if (Array.isArray(obj.required)) out.required = obj.required.filter((k) => (k as string) in properties)
    // A stored Application carries the platform's values in its form data: a
    // closed object would refuse them here once their fields are gone.
    if (obj.additionalProperties === false) delete out.additionalProperties
  }
  return out
}

/** plainErrors — the validator's messages as sentences, in the server's words. */
export function plainErrors(schema: unknown, errors: RJSFValidationError[]): RJSFValidationError[] {
  return errors.map((error) => {
    const path = (error.property ?? '').split('.').filter(Boolean)
    const missing = error.name === 'required' ? String(error.params?.missingProperty ?? '') : ''
    if (missing && path[path.length - 1] !== missing) path.push(missing)
    const field = fieldAt(schema, path)
    const name = (field?.title as string | undefined) ?? path.join('.')
    let message = error.message
    if (missing) message = `${name} is needed.`
    else if (error.name === 'maximum') message = `${name} can be at most ${error.params?.limit}.`
    else if (error.name === 'minimum') message = `${name} must be at least ${error.params?.limit}.`
    else if (error.name === 'type' && field?.type === 'integer') message = `${name} must be a whole number.`
    else if (error.name === 'pattern' || error.name === 'format')
      message = `${name} does not take this value. ${field?.description ?? ''}`.trimEnd()
    else message = `${name}: ${message}`
    return { ...error, message, stack: message }
  })
}

function fieldAt(schema: unknown, path: string[]): Record<string, unknown> | undefined {
  let at = schema as Record<string, unknown> | undefined
  for (const key of path) {
    const props = at?.properties as Record<string, Record<string, unknown>> | undefined
    at = props?.[key] ?? (at?.items as Record<string, unknown> | undefined)
  }
  return at
}

/**
 * extractConfigSchema — pull `spec.configSchema` from a CatalogItem's
 * `raw` map. Returns null when the Blueprint has no configSchema.
 */
export function extractConfigSchema(bp: CatalogItem): unknown {
  if (!bp.raw || typeof bp.raw !== 'object') return null
  const spec = (bp.raw as Record<string, unknown>).spec as Record<string, unknown> | undefined
  if (!spec) return null
  const cs = spec.configSchema
  if (!cs || typeof cs !== 'object') return null
  return cs
}
