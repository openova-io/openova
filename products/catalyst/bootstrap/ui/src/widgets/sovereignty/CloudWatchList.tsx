/**
 * CloudWatchList — for each cloud of the Sovereign: does it still stand as the
 * Sovereign declares it, and if not, which resources differ. It only tells; the
 * Sovereign changes nothing at a cloud because of it.
 */

import { useCloudWatch, type CloudChange, type CloudFinding, type CloudStood } from './cloudWatch'

function timeOf(iso: string): string {
  const t = Date.parse(iso)
  return Number.isNaN(t) ? iso : new Date(t).toLocaleString(undefined, { hour12: false })
}

const nameOf = (c: CloudFinding) =>
  (c.cloud === 'first' ? 'First cloud' : `Further cloud ${c.cloud}`) + (c.provider ? ` (${c.provider})` : '')

function Changes({ changes, more }: { changes: readonly CloudChange[]; more: number }) {
  return (
    <ul className="mt-1 list-disc space-y-1 pl-5">
      {changes.map((c) => (
        <li key={c.address}>
          <span className="break-all font-mono text-[var(--color-text-strong)]">{c.address}</span>: would be {c.action}
        </li>
      ))}
      {more > 0 ? <li>and {more} more</li> : null}
    </ul>
  )
}

function Stood({ stood }: { stood: readonly CloudStood[] }) {
  return (
    <>
      <p>
        These resources stood otherwise at the cloud than after the last apply. Some are the Sovereign&apos;s own, such as a
        rule made after its firewall. Compare each firewall and route table listed here with the cloud itself once: a port
        opened before this look does not show. Only what changes after this is named as a difference.
      </p>
      <ul className="mt-1 list-disc space-y-1 pl-5">
        {stood.map((s) => (
          <li key={s.address}>
            <span className="break-all font-mono text-[var(--color-text-strong)]">{s.address}</span>:{' '}
            {s.attributes.length > 0 ? s.attributes.join(', ') : 'gone at the cloud'}
          </li>
        ))}
      </ul>
    </>
  )
}

function Cloud({ c }: { c: CloudFinding }) {
  return (
    <li
      data-testid={`cloud-watch-${c.cloud}`}
      data-result={c.result}
      className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg)] p-3 text-sm text-[var(--color-text)]"
    >
      <h4 className="font-semibold text-[var(--color-text-strong)]">{nameOf(c)}</h4>
      {c.result === 'no-change' ? (
        <p>No difference from what the Sovereign declares, as of {timeOf(c.checkedAt)}. Watched since {timeOf(c.watchedSince)}.</p>
      ) : null}
      {c.result === 'difference' ? (
        <>
          <p>
            This cloud differs from what the Sovereign declares, as of {timeOf(c.checkedAt)}. Somebody changed it beside the
            Sovereign, or a release declares something new that is not applied yet. The Sovereign changed nothing at the cloud.
            {c.watchedSince ? '' : ' The watch of this cloud has not begun: it begins with a plan that changes nothing.'}
          </p>
          <Changes changes={c.changes} more={c.more} />
        </>
      ) : null}
      {c.result === 'not-known' ? (
        <p>
          Whether this cloud differs is not known{c.checkedAt ? `, as of ${timeOf(c.checkedAt)}` : ''}.{c.reason ? ` Reason: ${c.reason}.` : ''}
        </p>
      ) : null}
      {c.stood.length > 0 ? (
        <details className="mt-1" data-testid={`cloud-watch-${c.cloud}-stood`}>
          <summary className="cursor-pointer py-1">Already changed at the cloud at the first look: {c.stood.length}</summary>
          <Stood stood={c.stood} />
        </details>
      ) : null}
      {c.waits.length > 0 ? (
        <details className="mt-1" data-testid={`cloud-watch-${c.cloud}-waits`}>
          <summary className="cursor-pointer py-1">Declared and not applied, accepted by an owner: {c.waits.length}</summary>
          <p>
            The Sovereign declares these resources otherwise than they stand at the cloud, and an owner accepted that they
            wait for an apply. They are named as a difference again when what an apply would change is something else.
          </p>
          <ul className="mt-1 list-disc space-y-1 pl-5">
            {c.waits.map((address) => (
              <li key={address} className="break-all font-mono text-[var(--color-text-strong)]">
                {address}
              </li>
            ))}
          </ul>
        </details>
      ) : null}
      {c.result !== 'difference' && c.last ? (
        <details className="mt-1" data-testid={`cloud-watch-${c.cloud}-last`}>
          <summary className="cursor-pointer py-1">A difference was last seen on {timeOf(c.last.at)}</summary>
          <Changes changes={c.last.changes} more={c.last.more} />
        </details>
      ) : null}
    </li>
  )
}

/** Nothing for a reader who may not see it, and before the Sovereign watches its clouds. */
export function CloudWatchList() {
  const { clouds, unreadable } = useCloudWatch()
  if (!clouds && !unreadable) return null
  return (
    <section aria-labelledby="cloud-watch-title" data-testid="cloud-watch" className="my-4">
      <h3 id="cloud-watch-title" className="text-sm font-semibold text-[var(--color-text-strong)]">
        Changes at your clouds
      </h3>
      {unreadable ? (
        <p className="mt-1 text-sm text-[var(--color-text)]">
          What the Sovereign found at its clouds cannot be read now. This page tries again when you come back to it.
        </p>
      ) : null}
      {clouds ? <ul className="mt-2 flex flex-col gap-2">{clouds.map((c) => <Cloud key={c.cloud} c={c} />)}</ul> : null}
    </section>
  )
}
