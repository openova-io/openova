/**
 * e2e/gate/own-organization.ts — the names of the Organizations that the access checks create for themselves
 * (FND-658, ACC-659), and how a later run knows one that an earlier run left.
 *
 * The one place that makes such a name is the one that recognizes it: acc-<owner>-<stamp>, where the owner is one of
 * OWNERS and the stamp is the time of its making. Nothing weaker than the whole name counts, and the stamp must be
 * the time of a gate run: a word of eight letters is none.
 */

/** Who creates an Organization, with the label of what the check writes into its namespace beside grants and targets. */
export const OWNERS = {
  g08: 'acc-g08/part=database',
  g22: 'acc-g08/part=database',
  'g09-a': 'acc-check=acc-g09',
  'g09-b': 'acc-check=acc-g09',
} as const

export type Owner = keyof typeof OWNERS

/** Before this day no check named an Organization this way. */
const FIRST = Date.UTC(2026, 11, 1)

const NAME = new RegExp(`^acc-(${Object.keys(OWNERS).join('|')})-([0-9a-z]{8})$`)

export function ownSlug(owner: Owner, now = Date.now()): string {
  return `acc-${owner}-${now.toString(36)}`
}

/** Whose Organization a name is and when it was made; null for every other name. */
export function ownerOf(slug: string): { owner: Owner; madeAt: number } | null {
  const m = NAME.exec(slug)
  const madeAt = m ? parseInt(m[2], 36) : 0
  return m && madeAt >= FIRST ? { owner: m[1] as Owner, madeAt } : null
}

/** The longest a run can last: the harness's time limit, and twenty minutes for what lies around it. */
export function runLimitMs(): number {
  return ((Number(process.env.GATE_HARNESS_MINUTES) || 140) + 20) * 60_000
}

/** Whether a name is that of an Organization which no run that still lasts can own. */
export function leftByEarlierRun(slug: string, now = Date.now(), limitMs = runLimitMs()): boolean {
  const own = ownerOf(slug)
  return own !== null && now - own.madeAt > limitMs
}
