/**
 * e2e/gate/self-test/names.ts — which Organizations the sweep at the start of a run may take (FND-658): one that
 * own-organization.ts named, older than a run can last. Run by run.sh; exits 1 on a wrong answer.
 */

import { leftByEarlierRun, ownerOf, ownSlug, OWNERS, type Owner } from '../own-organization.ts'

const now = Date.UTC(2027, 0, 15)
const limit = 160 * 60_000
const old = now - limit - 60_000
const wrong: string[] = []
const expectTaken = (want: boolean, slug: string) => {
  if (leftByEarlierRun(slug, now, limit) !== want) wrong.push(`${slug} is ${want ? 'not taken' : 'taken'}`)
}

for (const owner of Object.keys(OWNERS) as Owner[]) {
  const slug = ownSlug(owner, old)
  if (ownerOf(slug)?.owner !== owner || ownerOf(slug)?.madeAt !== old) wrong.push(`${slug} is not read back`)
  expectTaken(true, slug)
  expectTaken(false, ownSlug(owner, now - limit + 60_000)) // a run that may still last
  expectTaken(false, ownSlug(owner, now + 60_000)) // a clock ahead
  for (const other of [`x${slug}`, `${slug}x`, `${slug}-a`, `my-${slug}`, slug.toUpperCase(), slug.slice(0, -1), `${slug}\n`]) expectTaken(false, other)
}
const stamp = old.toString(36)
for (const other of ['', 'acme', 'acc', 'acc-g08', 'acc-g08-', 'acc-g08-customer', 'acc-g22-accounts', 'acc-g09-b-partners', 'acc-g08-00000000',
  `acc-g09-${stamp}`, `acc-g07-${stamp}`, `acc-g080-${stamp}`, `g08-${stamp}`, 'gate-g22-ext', 'gate-g22-int']) expectTaken(false, other)
if (wrong.length > 0) {
  console.error(wrong.join('\n'))
  process.exit(1)
}
