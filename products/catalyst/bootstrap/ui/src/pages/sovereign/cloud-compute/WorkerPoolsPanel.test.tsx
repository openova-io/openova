/**
 * WorkerPoolsPanel.test.tsx — the added pools of a Sovereign (SOV-710): the
 * list as Git holds it, a pool added from the modal, its count changed and
 * its removal, each one request to the pool route; a refusal shows the
 * route's own sentence and a failed read says so.
 */

import { describe, it, expect, afterEach, beforeEach } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

import { WorkerPoolsPanel } from './WorkerPoolsPanel'
import { boundsProblem, countProblem, poolNameProblem, readPools, refusalSentence } from './workerPools.api'

interface Sent {
  url: string
  method: string
  body: unknown
}

const LIST = {
  pack: 'huawei',
  primary: 'me-east-215-a',
  regions: ['me-east-215-a', 'me-east-215-b'],
  flavorRule: 'a cloud flavor such as c7n.xlarge.2',
  maxReplicas: 100,
  pools: [
    { region: 'me-east-215-a', name: 'batch', path: 'clusters/x/regions/me-east-215-a/platform/infrastructure/nodepools/batch.yaml', flavor: 'c7n.xlarge.2', zone: '', replicas: 2 },
    { region: 'me-east-215-a', name: 'idle', path: 'clusters/x/regions/me-east-215-a/platform/infrastructure/nodepools/idle.yaml', flavor: 'c7n.large.2', zone: 'me-east-215-a1', replicas: 0 },
    { region: 'me-east-215-a', name: 'broken', path: 'clusters/x/regions/me-east-215-a/platform/infrastructure/nodepools/broken.yaml', zone: '', replicas: 0, error: 'the file is not YAML' },
  ],
}

let sent: Sent[] = []
let writeAnswer: { status: number; body: unknown } = { status: 202, body: { commit: '0123456789abcdef', paths: ['p'] } }
let listAnswer: { status: number; body: unknown } = { status: 200, body: LIST }

function answer(a: { status: number; body: unknown }): Response {
  return {
    ok: a.status >= 200 && a.status < 300,
    status: a.status,
    text: () => Promise.resolve(JSON.stringify(a.body)),
  } as unknown as Response
}

beforeEach(() => {
  sent = []
  writeAnswer = { status: 202, body: { commit: '0123456789abcdef', paths: ['p'] } }
  listAnswer = { status: 200, body: LIST }
  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    const body = typeof init?.body === 'string' ? JSON.parse(init.body) : undefined
    sent.push({ url: String(input), method, body })
    return Promise.resolve(answer(method === 'GET' ? listAnswer : writeAnswer))
  }) as typeof fetch
})
afterEach(() => cleanup())

function renderPanel() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return render(
    <QueryClientProvider client={qc}>
      <WorkerPoolsPanel />
    </QueryClientProvider>,
  )
}

const writes = () => sent.filter((s) => s.method !== 'GET')
const lists = () => sent.filter((s) => s.method === 'GET')

describe('WorkerPoolsPanel', () => {
  it('lists the pools the files hold, a file that is not a pool with its reason', async () => {
    renderPanel()
    expect((await screen.findByTestId('cloud-node-pools-added-row-me-east-215-a-batch-count')).textContent).toBe('2')
    expect(screen.getByTestId('cloud-node-pools-added-row-me-east-215-a-broken-error').textContent).toContain('the file is not YAML')
    expect(lists()[0].url).toMatch(/\/api\/v1\/sovereign\/pools$/)
  })

  it('adds a pool in the primary region with one PUT of its flavor, zone and count, then reads the list again', async () => {
    renderPanel()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-added-add'))
    expect(screen.getByTestId('infrastructure-modal-pool-add-primary')).toHaveProperty('disabled', true)
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-name'), { target: { value: 'gpu' } })
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-flavor'), { target: { value: 'p2s.2xlarge.8' } })
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-zone'), { target: { value: 'me-east-215-a2' } })
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-count'), { target: { value: '3' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-add-primary'))
    expect((await screen.findByTestId('cloud-node-pools-added-done')).textContent).toContain('0123456789ab')
    expect(writes()).toEqual([
      { url: expect.stringMatching(/\/api\/v1\/sovereign\/pools\/me-east-215-a\/gpu$/), method: 'PUT', body: { flavor: 'p2s.2xlarge.8', zone: 'me-east-215-a2', replicas: 3 } },
    ])
    await waitFor(() => expect(lists().length).toBe(2))
  })

  it('sends no zone for an empty one and offers the flavors of a pack that names them', async () => {
    listAnswer = { status: 200, body: { ...LIST, pack: 'local', flavorRule: 'small or medium', maxReplicas: 16, flavors: ['small', 'medium'], pools: [] } }
    renderPanel()
    expect(await screen.findByTestId('cloud-node-pools-added-empty')).toBeTruthy()
    fireEvent.click(screen.getByTestId('cloud-node-pools-added-add'))
    expect(screen.getByTestId('cloud-node-pools-added-flavor').tagName).toBe('SELECT')
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-name'), { target: { value: 'extra' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-add-primary'))
    await screen.findByTestId('cloud-node-pools-added-done')
    expect(writes()[0].body).toEqual({ flavor: 'small', replicas: 1 })
  })

  it('changes the count of a pool with a PUT of the count alone', async () => {
    renderPanel()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-added-row-me-east-215-a-batch-scale'))
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-count'), { target: { value: '0' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-count-primary'))
    await screen.findByTestId('cloud-node-pools-added-done')
    expect(writes()).toEqual([{ url: expect.stringMatching(/\/pools\/me-east-215-a\/batch$/), method: 'PUT', body: { replicas: 0 } }])
  })

  it('removes a pool at count 0 with a DELETE and holds Remove while the count is not 0', async () => {
    renderPanel()
    expect(await screen.findByTestId('cloud-node-pools-added-row-me-east-215-a-batch-remove')).toHaveProperty('disabled', true)
    fireEvent.click(screen.getByTestId('cloud-node-pools-added-row-me-east-215-a-idle-remove'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-remove-primary'))
    await screen.findByTestId('cloud-node-pools-added-done')
    expect(writes()).toEqual([{ url: expect.stringMatching(/\/pools\/me-east-215-a\/idle$/), method: 'DELETE', body: undefined }])
  })

  it('shows the route sentence of a refusal in the modal and keeps it open', async () => {
    writeAnswer = { status: 409, body: { error: 'name-taken', detail: 'A pool named batch is already in region me-east-215-a.' } }
    renderPanel()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-added-add'))
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-name'), { target: { value: 'batch' } })
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-flavor'), { target: { value: 'c7n.large.2' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-add-primary'))
    expect((await screen.findByTestId('cloud-node-pools-added-failed')).textContent).toBe('A pool named batch is already in region me-east-215-a.')
    expect(screen.getByTestId('infrastructure-modal-pool-add')).toBeTruthy()
    expect(screen.queryByTestId('cloud-node-pools-added-done')).toBeNull()
  })

  it('says a failed read in a sentence, never the raw body', async () => {
    listAnswer = { status: 500, body: { error: 'boom', detail: 'stack trace' } }
    renderPanel()
    expect((await screen.findByTestId('cloud-node-pools-added-read-failed')).textContent).toBe('The added pools could not be read: The server answered 500.')
  })

  it('holds Add on a pack without a pool template and says why', async () => {
    listAnswer = { status: 200, body: { ...LIST, pack: 'hetzner', flavorRule: '', pools: [] } }
    renderPanel()
    expect(await screen.findByTestId('cloud-node-pools-added-add')).toHaveProperty('disabled', true)
    expect(screen.getByTestId('cloud-node-pools-added-add-blocked').textContent).toContain('hetzner')
  })

  it('holds Add when the primary region is unknown and says why', async () => {
    listAnswer = { status: 200, body: { ...LIST, primary: '' } }
    renderPanel()
    expect(await screen.findByTestId('cloud-node-pools-added-add')).toHaveProperty('disabled', true)
    expect(screen.getByTestId('cloud-node-pools-added-add-blocked').textContent).toContain('primary region')
  })

  it('lets a file that is not a pool be removed whatever count it names', async () => {
    listAnswer = { status: 200, body: { ...LIST, pools: [{ ...LIST.pools[2], replicas: 2 }] } }
    renderPanel()
    expect(await screen.findByTestId('cloud-node-pools-added-row-me-east-215-a-broken-remove')).toHaveProperty('disabled', false)
  })

  it('holds Save of a count above the most the pack allows', async () => {
    renderPanel()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-added-row-me-east-215-a-batch-scale'))
    fireEvent.change(screen.getByTestId('cloud-node-pools-added-count'), { target: { value: '101' } })
    expect(screen.getByTestId('infrastructure-modal-pool-count-primary')).toHaveProperty('disabled', true)
  })
})

describe('WorkerPoolsPanel, pools with bounds', () => {
  const row = 'cloud-node-pools-added-row-eu-a-burst'
  const SCALED = {
    ...LIST,
    pack: 'aws',
    primary: 'eu-a',
    regions: ['eu-a'],
    bounds: true,
    pools: [
      { region: 'eu-a', name: 'burst', path: 'p/burst.yaml', flavor: 'm7i.xlarge', zone: '', replicas: 1, minReplicas: 1, maxReplicas: 4 },
      { region: 'eu-a', name: 'gone', path: 'p/gone.yaml', flavor: 'm7i.xlarge', zone: '', replicas: 0, minReplicas: 0, maxReplicas: 0 },
      { region: 'eu-a', name: 'resting', path: 'p/resting.yaml', flavor: 'm7i.xlarge', zone: '', replicas: 0, minReplicas: 0, maxReplicas: 4 },
    ],
  }
  const type = (id: string, value: string) => fireEvent.change(screen.getByTestId(`cloud-node-pools-added-${id}`), { target: { value } })

  it('adds a pool with two bounds, starting at the smallest', async () => {
    listAnswer = { status: 200, body: SCALED }
    renderPanel()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-added-add'))
    type('name', 'more')
    type('flavor', 'm7i.xlarge')
    fireEvent.click(screen.getByTestId('cloud-node-pools-added-scaled'))
    expect(screen.queryByTestId('cloud-node-pools-added-count')).toBeNull()
    type('min', '3')
    expect(screen.getByTestId('infrastructure-modal-pool-add-primary')).toHaveProperty('disabled', true)
    expect(screen.getByTestId('cloud-node-pools-added-problem').textContent).toBe('The smallest size is not above the largest.')
    type('max', '5')
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-add-primary'))
    await screen.findByTestId('cloud-node-pools-added-done')
    expect(writes()[0].body).toEqual({ flavor: 'm7i.xlarge', replicas: 3, minReplicas: 3, maxReplicas: 5 })
  })

  it('shows the bounds in the row and changes them with one PUT, the count inside them', async () => {
    listAnswer = { status: 200, body: SCALED }
    renderPanel()
    expect((await screen.findByTestId(`${row}-count`)).textContent).toBe('1 to 4, set by the autoscaler')
    fireEvent.click(screen.getByTestId(`${row}-scale`))
    type('min', '2')
    type('max', '6')
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-count-primary'))
    await screen.findByTestId('cloud-node-pools-added-done')
    expect(writes()).toEqual([{ url: expect.stringMatching(/\/pools\/eu-a\/burst$/), method: 'PUT', body: { replicas: 2, minReplicas: 2, maxReplicas: 6 } }])
  })

  it('holds Remove until the largest size is 0', async () => {
    listAnswer = { status: 200, body: SCALED }
    renderPanel()
    expect(await screen.findByTestId('cloud-node-pools-added-row-eu-a-resting-remove')).toHaveProperty('disabled', true)
    expect(screen.getByTestId('cloud-node-pools-added-row-eu-a-gone-remove')).toHaveProperty('disabled', false)
  })

  it('offers no bounds on a pack without them', async () => {
    renderPanel()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-added-add'))
    expect(screen.queryByTestId('cloud-node-pools-added-scaled')).toBeNull()
    expect(screen.queryByTestId('cloud-node-pools-added-bounds-refused')).toBeNull()
  })

  it('says why bounds are refused in place of the choice, and a fixed pool is still added', async () => {
    const why = 'Its machines join with a token that ends, and this installation does not make one.'
    listAnswer = { status: 200, body: { ...SCALED, bounds: false, boundsRefused: why } }
    renderPanel()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-added-add'))
    expect(screen.getByTestId('cloud-node-pools-added-bounds-refused').textContent).toBe(why)
    expect(screen.queryByTestId('cloud-node-pools-added-scaled')).toBeNull()
    type('name', 'more')
    type('flavor', 'm7i.xlarge')
    fireEvent.click(screen.getByTestId('infrastructure-modal-pool-add-primary'))
    await screen.findByTestId('cloud-node-pools-added-done')
    expect(writes()[0].body).toEqual({ flavor: 'm7i.xlarge', replicas: 1 })
  })
})

describe('the join token of the pools with bounds', () => {
  const why = 'Its machines join with a token that ends, and it is not renewed.'
  const alert = 'cloud-node-pools-added-join-token'

  it('tells a renewal that fails, and until when machines still join', async () => {
    listAnswer = { status: 200, body: { ...SCALED, bounds: false, boundsRefused: why, joinTokenExpires: '2027-01-01T19:05:00Z' } }
    renderPanel()
    expect((await screen.findByTestId(alert)).textContent).toBe(`The pools with bounds get no new machine after 2027-01-01 19:05 UTC. ${why}`)
  })

  it('says nothing while it is renewed or no pool has bounds', async () => {
    listAnswer = { status: 200, body: { ...SCALED, joinTokenExpires: '2027-01-01T19:05:00Z' } }
    const first = renderPanel()
    await screen.findByTestId('cloud-node-pools-added-table')
    expect(screen.queryByTestId(alert)).toBeNull()
    first.unmount()
    listAnswer = { status: 200, body: { ...SCALED, pools: [], bounds: false, boundsRefused: why } }
    renderPanel()
    await screen.findByTestId('cloud-node-pools-added-empty')
    expect(screen.queryByTestId(alert)).toBeNull()
  })
})

describe('workerPools.api', () => {
  it('words a refusal: not allowed, the route sentence of a caller mistake, else the status', () => {
    expect(refusalSentence(403, 'forbidden', 'x')).toBe('You are not allowed to change the pools of this Sovereign.')
    expect(refusalSentence(401, 'unauthenticated', 'x')).toBe('You are not allowed to change the pools of this Sovereign.')
    expect(refusalSentence(400, 'reserved-name', 'The name sovereign-base is the base install’s.')).toBe('The name sovereign-base is the base install’s.')
    expect(refusalSentence(409, 'pool-not-empty', 'Set the count to 0 first.')).toBe('Set the count to 0 first.')
    expect(refusalSentence(409, 'head-moved', 'pools/gpu.yaml: the file changed since it was read; send the request again')).toBe('pools/gpu.yaml: the file changed since it was read; send the request again')
    expect(refusalSentence(500, 'reserved-name', 'leak')).toBe('The server answered 500.')
    expect(refusalSentence(400, 'something-else', 'leak')).toBe('The server answered 400.')
    expect(refusalSentence(400, 'bad-name', '')).toBe('The server answered 400.')
  })

  it('reads a list with absent fields at their empty values', () => {
    expect(readPools({})).toEqual({ pack: '', primary: '', regions: [], flavorRule: '', maxReplicas: 0, flavors: [], bounds: false, boundsRefused: '', joinTokenExpires: '', pools: [] })
  })

  it('checks a name and a count as the route does', () => {
    expect(poolNameProblem('gpu-a')).toBe('')
    expect(poolNameProblem('')).not.toBe('')
    expect(poolNameProblem('1gpu')).not.toBe('')
    expect(poolNameProblem('gpu-')).not.toBe('')
    expect(poolNameProblem('a'.repeat(21))).not.toBe('')
    expect(countProblem('16', 16)).toBe('')
    expect(countProblem('17', 16)).not.toBe('')
    expect(countProblem('-1', 16)).not.toBe('')
    expect(countProblem('1.5', 16)).not.toBe('')
    expect(boundsProblem('0', '16', 16)).toBe('')
    expect(boundsProblem('2', '2', 16)).toBe('')
    expect(boundsProblem('3', '2', 16)).not.toBe('')
    expect(boundsProblem('1', '17', 16)).not.toBe('')
    expect(boundsProblem('', '2', 16)).not.toBe('')
  })
})
