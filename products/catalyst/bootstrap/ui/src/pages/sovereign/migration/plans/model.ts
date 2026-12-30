/**
 * model.ts — what the Plans pages compute without drawing anything: the form
 * of a plan and its problems and spec, the maps of one source, the cells of a
 * plan in the list, and the machines the controller inspected with their
 * concerns. The pages and the dialog import it; the tests read it directly.
 */
import { conditionOf, nameProblem, pinnedImage, readyText, rec, str, type MigrationObject } from '../sources/migration.api'
import { intOf } from '../sources/model'

export interface PlanMachine {
  id: string
  name: string
  flavor: string
  group: string
}

export interface PlanHook {
  name: string
  phase: 'PreCutover' | 'PostCutover'
  image: string
  args: string
  scope: 'PerVM' | 'PerMigration'
  timeout: string
  onFailure: 'Abort' | 'Continue'
}

export interface PlanForm {
  name: string
  provider: string
  network: string
  storage: string
  type: 'cold' | 'warm'
  precopy: string
  lagFactor: string
  grace: string
  region: string
  zone: string
  organization: string
  vms: PlanMachine[]
  hooks: PlanHook[]
}

export const EMPTY_PLAN: PlanForm = {
  name: '',
  provider: '',
  network: '',
  storage: '',
  type: 'cold',
  precopy: '60',
  lagFactor: '3',
  grace: '300',
  region: '',
  zone: '',
  organization: '',
  vms: [],
  hooks: [],
}

export const EMPTY_HOOK: PlanHook = {
  name: '',
  phase: 'PreCutover',
  image: '',
  args: '',
  scope: 'PerVM',
  timeout: '600',
  onFailure: 'Abort',
}

/** Whether the text is a whole number from lo to hi. */
function within(s: string, lo: number, hi: number): boolean {
  const n = intOf(s)
  return Number.isInteger(n) && n >= lo && n <= hi
}

/**
 * The problems of a plan form, given the type of the chosen source. A plan of
 * disk image files names the disks of every machine, which no machine search
 * can list: the dialog builds plans of a vCenter server.
 */
export function planProblems(f: PlanForm, sourceType: string): string[] {
  const out: string[] = []
  const n = nameProblem(f.name)
  if (n) out.push(n)
  if (!f.provider) out.push('Choose the source.')
  else if (sourceType === 'image')
    out.push('A plan of disk image files names the disks of each machine; it is written in Git, not in this dialog.')
  if (!f.network) out.push('Choose the network map.')
  if (!f.storage) out.push('Choose the storage map.')
  if (f.type === 'warm') {
    if (!within(f.precopy, 5, 1440)) out.push('The pre-copy interval is a whole number of minutes from 5 to 1440.')
    if (!within(f.lagFactor, 2, 24)) out.push('The lag alarm factor is a whole number from 2 to 24.')
  }
  if (!within(f.grace, 0, 3600)) out.push('The shutdown grace is a whole number of seconds from 0 to 3600.')
  if (!f.region.trim()) out.push('Give the region the machines land in.')
  if (!f.organization.trim()) out.push('Give the Organization the machines land in.')
  if (!f.vms.length) out.push('Add at least one machine.')
  if (f.vms.length > 200) out.push('A plan names at most 200 machines.')
  for (const v of f.vms) if (!v.flavor.trim()) out.push(`Give the flavor of ${v.name || v.id}.`)
  if (f.hooks.length > 10) out.push('A plan runs at most 10 hooks.')
  f.hooks.forEach((h, i) => {
    const label = h.name || `hook ${i + 1}`
    const hn = nameProblem(h.name)
    if (hn) out.push(`Hook ${i + 1}: ${hn}`)
    else if (f.hooks.findIndex((o) => o.name === h.name) < i) out.push(`Hook ${i + 1}: an earlier hook has the name ${h.name}.`)
    if (!pinnedImage(h.image.trim())) out.push(`The image of ${label} is pinned by digest: it ends in @sha256: and 64 hex digits.`)
    if (!within(h.timeout, 10, 7200)) out.push(`The timeout of ${label} is a whole number of seconds from 10 to 7200.`)
  })
  return out
}

/** The spec a valid plan form commits. */
export function planSpec(f: PlanForm): Record<string, unknown> {
  const target: Record<string, unknown> = { route: 'cloud-server', region: f.region.trim() }
  if (f.zone.trim()) target.zone = f.zone.trim()
  target.organization = f.organization.trim()
  const spec: Record<string, unknown> = {
    provider: f.provider,
    target,
    map: { network: f.network, storage: f.storage },
    type: f.type,
  }
  if (f.type === 'warm') spec.warm = { precopyIntervalMinutes: intOf(f.precopy), lagAlarmFactor: intOf(f.lagFactor) }
  spec.shutdownGraceSeconds = intOf(f.grace)
  spec.vms = f.vms.map((v) => {
    const vm: Record<string, unknown> = { id: v.id, name: v.name, flavor: v.flavor.trim() }
    if (v.group.trim()) vm.group = v.group.trim()
    return vm
  })
  if (f.hooks.length)
    spec.hooks = f.hooks.map((h) => {
      const hook: Record<string, unknown> = { name: h.name, phase: h.phase, image: h.image.trim() }
      const args = h.args
        .split('\n')
        .map((a) => a.trim())
        .filter(Boolean)
      if (args.length) hook.args = args
      hook.scope = h.scope
      hook.timeoutSeconds = intOf(h.timeout)
      hook.onFailure = h.onFailure
      return hook
    })
  return spec
}

/** The maps of a kind that belong to one source. */
export function mapsOf(maps: MigrationObject[], provider: string): MigrationObject[] {
  return maps.filter((m) => str(m.spec?.provider) === provider)
}

/** The size of a disk total, for the machine search. */
export function bytesText(b: number | undefined): string {
  if (typeof b !== 'number' || !Number.isFinite(b) || b < 0) return '—'
  const gib = b / 2 ** 30
  return gib >= 1024 ? `${(gib / 1024).toFixed(1)} TiB` : `${gib.toFixed(gib < 10 ? 1 : 0)} GiB`
}

export interface Concern {
  category: string
  code: string
  message: string
}

export interface InspectedMachine {
  id: string
  name: string
  firmware: string
  guestFamily: string
  disks: number | undefined
  nics: number | undefined
  concerns: Concern[]
}

const RANK: Record<string, number> = { Critical: 0, Warning: 1, Information: 2 }

/** The concerns in the order a person reads them: critical, warning, information, then by code. */
export function sortedConcerns(cs: Concern[]): Concern[] {
  return [...cs].sort((a, b) => (RANK[a.category] ?? 3) - (RANK[b.category] ?? 3) || a.code.localeCompare(b.code))
}

function countOf(v: unknown): number | undefined {
  if (Array.isArray(v)) return v.length
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined
}

/** The inspected machines of a plan's status, or null when the plan carries none yet. */
export function inspectedOf(o: MigrationObject): InspectedMachine[] | null {
  const vms = o.status?.vms
  if (!Array.isArray(vms)) return null
  return vms.map((raw) => {
    const v = rec(raw)
    const concerns = Array.isArray(v.concerns)
      ? v.concerns.map((c) => {
          const r = rec(c)
          return { category: str(r.category), code: str(r.code), message: str(r.message) }
        })
      : []
    return {
      id: str(v.id),
      name: str(v.name),
      firmware: str(v.firmware),
      guestFamily: str(v.guestFamily),
      disks: countOf(v.disks),
      nics: countOf(v.nics),
      concerns: sortedConcerns(concerns),
    }
  })
}

/** The counts of the concerns of a plan, by category. */
export function concernCounts(o: MigrationObject): { critical: number; warning: number; information: number } | null {
  const vms = inspectedOf(o)
  if (!vms) return null
  const out = { critical: 0, warning: 0, information: 0 }
  for (const v of vms)
    for (const c of v.concerns) {
      if (c.category === 'Critical') out.critical++
      else if (c.category === 'Warning') out.warning++
      else if (c.category === 'Information') out.information++
    }
  return out
}

/** The sentence of the Validated condition. */
export function validatedText(o: MigrationObject): string {
  const c = conditionOf(o, 'Validated')
  if (!c) return 'not validated yet'
  const at = str(o.status?.validatedAt)
  if (c.status === 'True') return at ? `validated at ${at}` : 'validated'
  return c.reason ? `not valid: ${c.reason}` : 'not valid'
}

/** The cells of one plan after its name, in the order of the columns. */
export function planCells(o: MigrationObject): string[] {
  const spec = o.spec ?? {}
  const target = rec(spec.target)
  const counts = concernCounts(o)
  return [
    str(spec.provider) || '—',
    str(spec.type) || '—',
    String(Array.isArray(spec.vms) ? spec.vms.length : 0),
    [str(target.region), str(target.organization)].filter(Boolean).join(' / ') || '—',
    readyText(o),
    counts ? `${counts.critical} critical, ${counts.warning} warning` : 'not inspected yet',
  ]
}
