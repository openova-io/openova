/**
 * SharedKeyQuestion — "Is this key used by anything else?" (ADR-0060).
 *
 * Only an explicit "No" lets the Sovereign replace a key and end it, so no
 * answer is preselected and the form around it cannot be sent without one.
 */

import { useId, type Ref } from 'react'
import type { SharedAnswer } from '@/shared/types/sharedAnswer'

const ANSWERS: readonly (readonly [SharedAnswer, string])[] = [
  ['yes', 'Yes'],
  ['no', 'No'],
  ['unknown', 'I do not know'],
]

export interface SharedKeyQuestionProps {
  /** null: not answered yet. */
  value: SharedAnswer | null
  onChange: (answer: SharedAnswer) => void
  /** What each answer means. */
  hint: string
  /** The form was sent without an answer. */
  missing?: boolean
  firstRef?: Ref<HTMLInputElement>
  className?: string
}

export function SharedKeyQuestion({ value, onChange, hint, missing = false, firstRef, className }: SharedKeyQuestionProps) {
  const id = useId()
  return (
    <fieldset
      role="radiogroup"
      aria-required="true"
      aria-invalid={missing}
      aria-describedby={missing ? `${id}-error ${id}-hint` : `${id}-hint`}
      data-testid="shared-key-question"
      className={className}
    >
      <legend className="font-medium">Is this key used by anything else?</legend>
      <p id={`${id}-hint`} className="mt-1">
        {hint}
      </p>
      <div className="mt-1 flex flex-wrap gap-x-6">
        {ANSWERS.map(([answer, label], i) => (
          <label key={answer} className="flex min-h-6 cursor-pointer items-center gap-2 py-1">
            <input
              ref={i === 0 ? firstRef : undefined}
              type="radio"
              name={`${id}-shared`}
              checked={value === answer}
              onChange={() => onChange(answer)}
              data-testid={`shared-key-${answer}`}
              className="h-4 w-4"
            />
            {label}
          </label>
        ))}
      </div>
      {missing ? (
        <p id={`${id}-error`} className="mt-1 text-[var(--color-danger)]">
          Choose one of the three answers.
        </p>
      ) : null}
    </fieldset>
  )
}
