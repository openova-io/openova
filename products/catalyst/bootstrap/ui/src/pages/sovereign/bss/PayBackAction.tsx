/**
 * PayBackAction — a sovereign-admin pays an order back whose launch failed for
 * good. The Organization and its data are deleted with it, so the page first
 * reads what the pay-back would do now, names the Organization, and asks for its
 * name and a reason. An order that changes a running Organization deletes
 * nothing: its change is withdrawn. Billing checks all of it again.
 */
import { useState, type FormEvent } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { payBackOrder, previewPayBack } from '@/lib/bss.api'

const MAX_REASON = 500

const BUTTON =
  'rounded border border-[var(--color-border)] px-2 py-0.5 text-xs text-[var(--color-text)] hover:border-[var(--color-accent)] disabled:opacity-50'
const INPUT =
  'rounded border border-[var(--color-border)] bg-[var(--color-surface)] px-2 py-1 text-xs text-[var(--color-text)]'

export function PayBackAction({ orderId }: { orderId: string }) {
  const [open, setOpen] = useState(false)
  const [reason, setReason] = useState('')
  const [typedName, setTypedName] = useState('')
  const queryClient = useQueryClient()
  const preview = useQuery({
    queryKey: ['bss-order-pay-back', orderId],
    queryFn: () => previewPayBack(orderId),
    enabled: open,
    staleTime: 0,
    gcTime: 0,
    retry: false,
    // Not under a form somebody is filling in; billing reads it again anyway.
    refetchOnWindowFocus: false,
  })
  const payBack = useMutation({
    mutationFn: () => payBackOrder(orderId, reason.trim(), typedName.trim()),
    onSuccess: () => setOpen(false),
    // Also after a refusal: the Organization may run by now.
    onSettled: () => queryClient.invalidateQueries({ queryKey: ['bss-orders'] }),
  })

  if (!open) {
    return (
      <button
        type="button"
        className={`${BUTTON} ml-2`}
        data-testid={`bss-orders-pay-back-${orderId}`}
        onClick={() => setOpen(true)}
      >
        Pay back
      </button>
    )
  }

  const close = () => {
    setTypedName('')
    payBack.reset()
    setOpen(false)
  }
  if (!preview.data || preview.isFetching) {
    return (
      <div className="mt-2 flex max-w-md flex-col gap-2">
        {preview.isError && !preview.isFetching ? (
          <p role="alert" className="text-xs text-[var(--color-error)]">
            {preview.error.message}
          </p>
        ) : (
          <p role="status" className="text-xs text-[var(--color-text-dim)]">
            Reading the Organization of this order…
          </p>
        )}
        <span className="flex gap-2">
          <button type="button" className={BUTTON} disabled={preview.isFetching} onClick={() => preview.refetch()}>
            Read again
          </button>
          <button type="button" className={BUTTON} onClick={close}>
            Cancel
          </button>
        </span>
      </div>
    )
  }
  const { refused, deletes, change, failedFor, organization, launchStartedAt } = preview.data
  if (refused) {
    return (
      <div className="mt-2 flex max-w-md flex-col gap-2">
        <p role="alert" className="text-xs text-[var(--color-text)]" data-testid={`bss-orders-pay-back-refused-${orderId}`}>
          This order cannot be paid back: {refused}.
          {failedFor ? ` The last try failed: ${failedFor}.` : ''}
        </p>
        <span>
          <button type="button" className={BUTTON} onClick={close}>
            Close
          </button>
        </span>
      </div>
    )
  }
  const named = !deletes || typedName.trim() === organization?.name.trim()

  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (reason.trim() && named) payBack.mutate()
  }
  return (
    <form className="mt-2 flex max-w-md flex-col gap-2" onSubmit={submit}>
      {deletes && organization ? (
        <p className="text-xs text-[var(--color-error)]" data-testid={`bss-orders-pay-back-deletes-${orderId}`}>
          The Organization <strong>{organization.name}</strong> ({organization.slug}) and all its data
          are deleted for good. This cannot be undone. No Application of it is ready now
          {launchStartedAt
            ? `, but its setup was started on ${new Date(launchStartedAt).toLocaleString()}: ask the customer whether anything in it is needed.`
            : ', and it was never set up.'}
        </p>
      ) : change && organization?.status !== 'deleted' ? (
        <p className="text-xs text-[var(--color-text)]" data-testid={`bss-orders-pay-back-withdraws-${orderId}`}>
          This order changes the Organization <strong>{organization?.name}</strong>, which runs. The change is not in
          force{failedFor ? `: ${failedFor}` : ''}. Paying back withdraws it for good; the Organization and its data
          stay as they are.
        </p>
      ) : (
        <p className="text-xs text-[var(--color-text-dim)]">The Organization of this order is already deleted.</p>
      )}
      <p className="text-xs text-[var(--color-text-dim)]">
        The whole payment goes back to the customer&apos;s credit, and a voucher used with the order
        gets its credit back where it can be redeemed again.
      </p>
      <input
        autoFocus
        required
        maxLength={MAX_REASON}
        value={reason}
        onChange={(e) => setReason(e.target.value)}
        placeholder="Reason, kept in the record"
        aria-label="Reason for the pay-back"
        data-testid={`bss-orders-pay-back-reason-${orderId}`}
        className={INPUT}
      />
      {deletes && organization ? (
        <label className="flex flex-col gap-1 text-xs text-[var(--color-text)]">
          Type the name of the Organization, {organization.name}, to confirm
          <input
            required
            autoComplete="off"
            value={typedName}
            onChange={(e) => setTypedName(e.target.value)}
            data-testid={`bss-orders-pay-back-name-${orderId}`}
            className={INPUT}
          />
        </label>
      ) : null}
      {payBack.isError ? (
        <p role="alert" className="text-xs text-[var(--color-error)]">
          {payBack.error.message}
        </p>
      ) : null}
      <span className="flex gap-2">
        <button
          type="submit"
          className={BUTTON}
          disabled={payBack.isPending || !reason.trim() || !named}
          data-testid={`bss-orders-pay-back-confirm-${orderId}`}
        >
          {payBack.isPending ? 'Paying back…' : deletes ? 'Delete the Organization and pay back' : 'Pay the order back'}
        </button>
        <button type="button" className={BUTTON} disabled={payBack.isPending} onClick={close}>
          Cancel
        </button>
      </span>
    </form>
  )
}
