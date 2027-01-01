/**
 * e2e/gate/organizations/judge.ts — how FND-G22 judges what it read (FND-659). Plain values in, no import: the
 * self-test (self-test/judges.ts) runs the functions against recorded shapes without a cluster and without a browser.
 */

/** One namespace that carries the label openova.io/organization. */
export interface OrgNamespace {
  name: string
  organization: string
}

/**
 * Where the namespaces of Organizations differ from the Organizations. The writer region holds the Organization objects
 * and exactly one namespace for each; the other region has no such kind (its chart installs with the writer region's
 * control plane) and holds at most one namespace for an Organization that runs there too.
 */
export function orgNamespaceFaults(slugs: string[], writer: OrgNamespace[], other: OrgNamespace[]): string[] {
  const out: string[] = []
  const count = (all: OrgNamespace[], slug: string) => all.filter((n) => n.organization === slug).length
  for (const s of slugs) {
    if (count(writer, s) !== 1) out.push(`region a: ${count(writer, s)} namespaces of ${s}`)
    if (count(other, s) > 1) out.push(`region b: ${count(other, s)} namespaces of ${s}`)
  }
  for (const n of writer) if (!slugs.includes(n.organization)) out.push(`region a: ${n.name} belongs to no Organization`)
  for (const n of other) if (!slugs.includes(n.organization)) out.push(`region b: ${n.name} belongs to no Organization`)
  return out
}

/** What only code holds. The scan reads the bundle between two quotes, so half of what it catches lies between two texts. */
const CODE = /=>|\?\.|\?\?|&&|\|\||[=!]==?[^=\s]|\bfunction\b|\btypeof\b|\bvoid 0\b|[;,)}][A-Za-z_$]/

/** A text of one word that a page shows: capitalised (Tenants, Multi-Tenant) or an abbreviation (SME). */
const LABEL = /^\W*(?:[A-Z]{2,}s?|[A-Z][a-z]+(?:-[A-Za-z]+)*)\W*$/

/**
 * True for a string of the console bundle that a User can read with a banned word in it. The interface keeps the word in
 * names nobody reads on a page: the header X-Tenant-Host, the discovery address, the API fields tenants and topTenant,
 * and the minifier makes names of its own (sme, Sme).
 */
export function showsBannedWord(s: string, banned: RegExp): boolean {
  const said = s.replace(/\$\{[^{}]*\}/g, ' ').trim()
  if (!banned.test(said)) return false
  return /\s/.test(said) ? !CODE.test(said) : LABEL.test(said)
}
