/**
 * catalogChoice — the client check of one catalogue choice of Settings → Capabilities (SVC-300). The server
 * refuses the same: a choice offers at least one implementation and its default is one of the offered.
 */

import type { CatalogChoice } from '@/lib/catalog.api'

/** choiceProblem is the reason a choice cannot be saved, or ''. */
export function choiceProblem(c: CatalogChoice): string {
  if (c.offered.length === 0) return 'offer at least one implementation'
  if (!c.offered.includes(c.default)) return 'the default must be one of the offered implementations'
  return ''
}
