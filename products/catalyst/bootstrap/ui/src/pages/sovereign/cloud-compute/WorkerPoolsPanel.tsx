/**
 * WorkerPoolsPanel — the added node pools of the Sovereign (SOV-710), under
 * the Node Pools list. A pool is added from the panel's button, its size (a
 * fixed count, or bounds between which the autoscaler counts) is changed and
 * it is removed from its row; each is one commit to the pool's
 * file in the primary region's folder, which the composition applies on its
 * next reconcile. The panel shows what Git holds: the machines follow, and
 * the list above shows them once they join.
 */

import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import {
  addPool,
  boundsProblem,
  countProblem,
  poolNameProblem,
  removePool,
  sentenceOf,
  setPoolSize,
  useWorkerPools,
  useWorkerPoolsRefresh,
  type PoolCommit,
  type PoolSize,
  type WorkerPool,
  type WorkerPools,
} from './workerPools.api'

const TEST_ID = 'cloud-node-pools-added'
const field = 'w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1'
const label = 'block text-xs text-[var(--color-text-dim)]'
const button = 'rounded border border-[var(--color-border)] px-2 py-0.5 text-xs disabled:opacity-50'

type Dialog = { kind: 'add' } | { kind: 'count'; pool: WorkerPool } | { kind: 'remove'; pool: WorkerPool }

/** A time of the route, 2027-01-01T08:00:00Z, as 2027-01-01 08:00 UTC. */
function utcMinute(at: string): string {
  return `${at.slice(0, 16).replace('T', ' ')} UTC`
}

/** Why no pool is added on this Sovereign, or '' when one may be. */
function addBlocked(p: WorkerPools): string {
  if (p.flavorRule === '') return `The provider pack ${p.pack || '(none)'} of this Sovereign offers no node pool template, so no pool is added here.`
  if (p.primary === '') return 'This console does not know the primary region of the Sovereign, where pools are added.'
  return ''
}

/** Why a pool is not removed now, or '' when it may be. */
function removeBlocked(p: WorkerPools, pool: WorkerPool): string {
  if (pool.error) return ''
  if (pool.bounds && pool.bounds.max !== 0 && (p.primary === '' || pool.region === p.primary)) {
    return 'Set both bounds to 0 and wait for the nodes to leave before removing the pool.'
  }
  if (pool.replicas !== 0 && (p.primary === '' || pool.region === p.primary)) {
    return 'Set the count to 0 and wait for the nodes to leave before removing the pool.'
  }
  return ''
}

export function WorkerPoolsPanel() {
  const q = useWorkerPools(true)
  const refresh = useWorkerPoolsRefresh()
  const [dialog, setDialog] = useState<Dialog | null>(null)
  const [done, setDone] = useState('')

  const onCommitted = (what: string) => (c: PoolCommit) => {
    setDone(`${what}: committed ${c.commit.slice(0, 12)}; the composition applies it on its next reconcile.`)
    refresh()
  }

  let body
  if (q.isLoading) {
    body = (
      <p data-testid={`${TEST_ID}-loading`} className="text-sm text-[var(--color-text-dim)]">
        Reading the added pools…
      </p>
    )
  } else if (q.error || !q.data) {
    body = (
      <p data-testid={`${TEST_ID}-read-failed`} className="text-sm">
        The added pools could not be read: {sentenceOf(q.error)}
      </p>
    )
  } else {
    const p = q.data
    const blocked = addBlocked(p)
    body = (
      <>
        <div className="flex items-center gap-2">
          <button type="button" data-testid={`${TEST_ID}-add`} className={button} disabled={blocked !== ''} onClick={() => setDialog({ kind: 'add' })}>
            Add pool
          </button>
          {blocked ? (
            <span data-testid={`${TEST_ID}-add-blocked`} className="text-xs text-[var(--color-text-dim)]">
              {blocked}
            </span>
          ) : null}
        </div>
        {p.boundsRefused !== '' && p.pools.some((pool) => pool.bounds) ? (
          // A renewal that fails is told while the machines of these pools still join.
          <p role="alert" data-testid={`${TEST_ID}-join-token`} className="text-sm">
            {p.joinTokenExpires ? `The pools with bounds get no new machine after ${utcMinute(p.joinTokenExpires)}. ` : 'The pools with bounds get no new machine. '}
            {p.boundsRefused}
          </p>
        ) : null}
        {p.pools.length === 0 ? (
          <p data-testid={`${TEST_ID}-empty`} className="text-sm text-[var(--color-text-dim)]">
            No pool has been added. The pools of the base install are not listed here.
          </p>
        ) : (
          <table className="cloud-list-table" data-testid={`${TEST_ID}-table`}>
            <thead>
              <tr>
                <th>Name</th>
                <th>Region</th>
                <th>Machine type</th>
                <th>Zone</th>
                <th>Count</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {p.pools.map((pool) => {
                const why = removeBlocked(p, pool)
                return (
                  <tr key={`${pool.region}/${pool.name}`} className="cloud-list-row" data-testid={`${TEST_ID}-row-${pool.region}-${pool.name}`}>
                    <td className="cloud-list-cell cloud-list-cell-mono">{pool.name}</td>
                    <td className="cloud-list-cell">{pool.region}</td>
                    {pool.error ? (
                      <td colSpan={3} className="cloud-list-cell" data-testid={`${TEST_ID}-row-${pool.region}-${pool.name}-error`}>
                        The file is not a pool this console reads: {pool.error}
                      </td>
                    ) : (
                      <>
                        <td className="cloud-list-cell cloud-list-cell-mono">{pool.flavor}</td>
                        <td className="cloud-list-cell">{pool.zone || 'the region’s'}</td>
                        <td className="cloud-list-cell" data-testid={`${TEST_ID}-row-${pool.region}-${pool.name}-count`}>
                          {pool.bounds ? `${pool.bounds.min} to ${pool.bounds.max}, set by the autoscaler` : pool.replicas}
                        </td>
                      </>
                    )}
                    <td className="cloud-list-cell">
                      {pool.error ? null : (
                        <button type="button" className={button} data-testid={`${TEST_ID}-row-${pool.region}-${pool.name}-scale`} onClick={() => setDialog({ kind: 'count', pool })}>
                          {pool.bounds ? 'Set bounds' : 'Set count'}
                        </button>
                      )}{' '}
                      <button
                        type="button"
                        className={button}
                        data-testid={`${TEST_ID}-row-${pool.region}-${pool.name}-remove`}
                        disabled={why !== ''}
                        title={why || undefined}
                        onClick={() => setDialog({ kind: 'remove', pool })}
                      >
                        Remove
                      </button>
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        )}
        {done ? (
          <p data-testid={`${TEST_ID}-done`} className="text-xs">
            {done}
          </p>
        ) : null}
        {dialog?.kind === 'add' ? <AddDialog pools={p} onClose={() => setDialog(null)} onDone={onCommitted('Pool added')} /> : null}
        {dialog?.kind === 'count' ? <CountDialog pools={p} pool={dialog.pool} onClose={() => setDialog(null)} onDone={onCommitted(`${dialog.pool.bounds ? 'Bounds' : 'Count'} of ${dialog.pool.name} set`)} /> : null}
        {dialog?.kind === 'remove' ? <RemoveDialog pool={dialog.pool} onClose={() => setDialog(null)} onDone={onCommitted(`Pool ${dialog.pool.name} removed`)} /> : null}
      </>
    )
  }

  return (
    <section data-testid={TEST_ID} className="my-3 space-y-2">
      <h2 className="text-sm font-semibold">Added pools</h2>
      <p className="text-xs text-[var(--color-text-dim)]">
        A pool is a file in the primary region’s folder of this Sovereign’s Git. Adding it, changing its size and removing it are each one commit; the machines follow on the next reconcile.
      </p>
      {body}
    </section>
  )
}

interface DialogProps {
  onClose: () => void
  onDone: (c: PoolCommit) => void
}

/** Runs a write and keeps the dialog open with the sentence of a refusal. */
function useWrite(onDone: (c: PoolCommit) => void, onClose: () => void) {
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const run = async (write: () => Promise<PoolCommit>) => {
    setBusy(true)
    setFailed('')
    try {
      onDone(await write())
      onClose()
    } catch (e) {
      setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }
  return { busy, failed, run }
}

function Failed({ text }: { text: string }) {
  return text ? (
    <p data-testid={`${TEST_ID}-failed`} className="text-xs">
      {text}
    </p>
  ) : null
}

/** The inputs of a size as typed. */
interface TypedSize {
  scaled: boolean
  count: string
  min: string
  max: string
}

function sizeOf(t: TypedSize): PoolSize {
  return t.scaled ? { bounds: { min: Number(t.min), max: Number(t.max) } } : { count: Number(t.count) }
}

function sizeProblem(t: TypedSize, most: number): string {
  return t.scaled ? boundsProblem(t.min, t.max, most) : countProblem(t.count, most)
}

/** The count of a fixed pool, or the two bounds of a scaled one. */
function SizeFields({ value, most, onChange }: { value: TypedSize; most: number; onChange: (t: TypedSize) => void }) {
  const inputs = value.scaled
    ? ([
        ['min', 'Smallest size'],
        ['max', 'Largest size'],
      ] as const)
    : ([['count', 'Count']] as const)
  return (
    <>
      {inputs.map(([key, text]) => (
        <label key={key} className="block">
          <span className={label}>
            {text} (0 to {most})
          </span>
          <input
            data-testid={`${TEST_ID}-${key}`}
            className={field}
            inputMode="numeric"
            value={value[key]}
            onChange={(e) => onChange({ ...value, [key]: e.target.value })}
          />
        </label>
      ))}
    </>
  )
}

function AddDialog({ pools, onClose, onDone }: DialogProps & { pools: WorkerPools }) {
  const [name, setName] = useState('')
  const [flavor, setFlavor] = useState(pools.flavors[0] ?? '')
  const [zone, setZone] = useState('')
  const [size, setSize] = useState<TypedSize>({ scaled: false, count: '1', min: '1', max: '2' })
  const w = useWrite(onDone, onClose)
  const problem = poolNameProblem(name) || (flavor.trim() === '' ? 'Name the machine type of the pool.' : '') || sizeProblem(size, pools.maxReplicas)
  return (
    <ModalShell
      id="pool-add"
      open
      title="Add pool"
      subtitle={`In region ${pools.primary}. The machine type, the zone and whether the autoscaler sizes it are fixed once the pool is added.`}
      onClose={onClose}
      primary={{
        label: 'Add',
        onClick: () => void w.run(() => addPool(pools.primary, name, flavor.trim(), zone.trim(), sizeOf(size))),
        loading: w.busy,
        disabled: w.busy || problem !== '',
      }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <div className="space-y-2 text-sm">
        <label className="block">
          <span className={label}>Name</span>
          <input data-testid={`${TEST_ID}-name`} className={field} value={name} onChange={(e) => setName(e.target.value)} />
        </label>
        <label className="block">
          <span className={label}>Machine type ({pools.flavorRule})</span>
          {pools.flavors.length > 0 ? (
            <select data-testid={`${TEST_ID}-flavor`} className={field} value={flavor} onChange={(e) => setFlavor(e.target.value)}>
              {pools.flavors.map((f) => (
                <option key={f} value={f}>
                  {f}
                </option>
              ))}
            </select>
          ) : (
            <input data-testid={`${TEST_ID}-flavor`} className={field} value={flavor} onChange={(e) => setFlavor(e.target.value)} />
          )}
        </label>
        <label className="block">
          <span className={label}>Zone (empty: the region’s)</span>
          <input data-testid={`${TEST_ID}-zone`} className={field} value={zone} onChange={(e) => setZone(e.target.value)} />
        </label>
        {pools.bounds ? (
          <label className="flex items-center gap-2">
            <input type="checkbox" data-testid={`${TEST_ID}-scaled`} checked={size.scaled} onChange={(e) => setSize({ ...size, scaled: e.target.checked })} />
            <span className="text-xs">Add and remove machines by need, between two bounds</span>
          </label>
        ) : pools.boundsRefused ? (
          <p data-testid={`${TEST_ID}-bounds-refused`} className="text-xs text-[var(--color-text-dim)]">
            {pools.boundsRefused}
          </p>
        ) : null}
        <SizeFields value={size} most={pools.maxReplicas} onChange={setSize} />
        {problem && (name !== '' || size.count !== '1' || size.scaled) ? (
          <p data-testid={`${TEST_ID}-problem`} className="text-xs">
            {problem}
          </p>
        ) : null}
        <Failed text={w.failed} />
      </div>
    </ModalShell>
  )
}

function CountDialog({ pools, pool, onClose, onDone }: DialogProps & { pools: WorkerPools; pool: WorkerPool }) {
  const [size, setSize] = useState<TypedSize>({
    scaled: pool.bounds !== undefined,
    count: String(pool.replicas),
    min: String(pool.bounds?.min ?? 0),
    max: String(pool.bounds?.max ?? 0),
  })
  const w = useWrite(onDone, onClose)
  const problem = sizeProblem(size, pools.maxReplicas)
  return (
    <ModalShell
      id="pool-count"
      open
      title={`Set the ${size.scaled ? 'bounds' : 'count'} of ${pool.name}`}
      subtitle={
        size.scaled
          ? 'Between the bounds the autoscaler drains a machine before it removes it. A largest size below the number of machines that run removes the rest without draining them.'
          : 'A lower count removes machines without draining them first.'
      }
      onClose={onClose}
      primary={{
        label: 'Save',
        onClick: () => void w.run(() => setPoolSize(pool, sizeOf(size))),
        loading: w.busy,
        disabled: w.busy || problem !== '',
      }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <div className="space-y-2 text-sm">
        <SizeFields value={size} most={pools.maxReplicas} onChange={setSize} />
        {problem ? (
          <p data-testid={`${TEST_ID}-problem`} className="text-xs">
            {problem}
          </p>
        ) : null}
        <Failed text={w.failed} />
      </div>
    </ModalShell>
  )
}

function RemoveDialog({ pool, onClose, onDone }: DialogProps & { pool: WorkerPool }) {
  const w = useWrite(onDone, onClose)
  return (
    <ModalShell
      id="pool-remove"
      open
      title={`Remove ${pool.name}`}
      subtitle={`Removes the file ${pool.path}.`}
      onClose={onClose}
      primary={{ label: 'Remove', danger: true, onClick: () => void w.run(() => removePool(pool.region, pool.name)), loading: w.busy, disabled: w.busy }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <div className="space-y-2 text-sm">
        <p>The pool’s file is removed in one commit.</p>
        <Failed text={w.failed} />
      </div>
    </ModalShell>
  )
}
