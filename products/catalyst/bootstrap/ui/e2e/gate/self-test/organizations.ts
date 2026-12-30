/**
 * e2e/gate/self-test/organizations.ts — the Organizations of the stand-in Sovereign (FND-658): as much of the console
 * API and of kubectl (organization/kubectl asks /kube) as the removal of a check's own Organization reads. A removed
 * one is gone a second later; the ones of ACC-G09 never go, so that the harness has something to report.
 */

import type { IncomingMessage, ServerResponse } from 'node:http'
import { ownSlug, runLimitMs } from '../own-organization.ts'

const old = Date.now() - runLimitMs() - 3_600_000
const goneAt = new Map<string, number>([
  ownSlug('g08', old), // left by an earlier run
  ownSlug('g09-a', old), // the same, and it does not go
  ownSlug('g22'), // of a run beside this one
  'acc-g08-customer', // not a name of the checks
  `x${ownSlug('g08', old)}`,
  `${ownSlug('g08', old)}-b`,
].map((slug) => [slug, Infinity]))

const left = () => [...goneAt].filter(([, at]) => at > Date.now()).map(([slug]) => slug)

/** Answers a request for the stand-in's Organizations; false for any other. */
export function answerOrganizations(req: IncomingMessage, res: ServerResponse): boolean {
  const url = new URL(req.url ?? '/', 'http://stand-in')
  const send = (status: number, body?: object) => {
    res.writeHead(status, { 'content-type': 'application/json' })
    res.end(body === undefined ? undefined : JSON.stringify(body))
  }
  if (url.pathname === '/kube') {
    const kind = url.searchParams.get('kind')
    send(200, { items: (kind === 'organizations.orgs.openova.io' || kind === 'namespaces' ? left() : [])
      .map((slug) => ({ metadata: { name: slug, labels: { 'openova.io/organization': slug } } })) })
    return true
  }
  if (!url.pathname.startsWith('/api/v1/organizations')) return false
  if (req.method === 'POST') {
    let body = ''
    req.on('data', (c) => { body += c })
    req.on('end', () => {
      const slug = (JSON.parse(body) as { subdomain: string }).subdomain
      goneAt.set(slug, Infinity)
      console.log(`stand-in: created ${slug}`)
      send(202, { org_tenant_id: slug, tenant_namespace: slug })
    })
  } else if (req.method === 'DELETE') {
    const slug = decodeURIComponent(url.pathname.split('/').pop() ?? '')
    console.log(`stand-in: removal of ${slug}`)
    if (goneAt.get(slug) === Infinity && !slug.startsWith('acc-g09-')) goneAt.set(slug, Date.now() + 1_000)
    send(204)
  } else {
    send(200, { items: left().map((slug) => ({ org_tenant_id: slug, subdomain: slug, state: 'done' })) })
  }
  return true
}

export const sayOrganizations = () => console.log(`stand-in: at the end there are ${left().sort().join(' ')}`)
