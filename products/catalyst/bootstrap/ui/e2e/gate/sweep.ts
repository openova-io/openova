/**
 * e2e/gate/sweep.ts — the global setup of a gate run (FND-658): once, before the first test, it removes the
 * Organizations that an earlier run left because it was cut. It takes only a name that own-organization.ts makes, and
 * only one older than a run can last, so that a run beside this one keeps its own. It never stops the run: what it
 * could not do is one line each.
 */

import { request } from '@playwright/test'
import { stateOf } from './fixtures.ts'
import { removalMs, settleOrganizations } from './access/helpers.ts'
import { orgCRs, slugOf } from './organizations/lib.ts'
import { leftByEarlierRun } from './own-organization.ts'

export default async function sweep(): Promise<void> {
  try {
    const slugs = [...new Set((await orgCRs()).map(slugOf))].filter((s) => leftByEarlierRun(s))
    console.log(`sweep: Organizations an earlier gate run left: ${slugs.join(', ') || 'none'}`)
    if (slugs.length === 0) return
    const api = await request.newContext({ storageState: stateOf('run') })
    try {
      const left = await settleOrganizations({ request: api }, slugs, removalMs(10 * 60_000))
      for (const line of left) console.log(`sweep: LEFT BEHIND: ${line}`)
    } finally {
      await api.dispose()
    }
  } catch (e) {
    console.log(`sweep: the Organizations of earlier gate runs could not be looked for: ${String(e).split('\n')[0]}`)
  }
}
