/**
 * Guard: no class takes a design token as a bare custom property in square
 * brackets.
 *
 * Tailwind 3 wrapped such a value in var(); Tailwind 4 copies it into the rule
 * as it stands and the browser drops the declaration, so the colour, border or
 * radius is silently missing. Write the token inside var(), as in
 * `bg-[var(--color-brand-500)]`.
 *
 * e2e/primary-button-contrast.spec.ts proves the result in a browser for the
 * primary button; this guard covers every other class of the tree.
 */

import { describe, it, expect } from 'vitest'
import { readdirSync, readFileSync } from 'node:fs'
import { join, relative, resolve } from 'node:path'

const SRC_ROOT = resolve(__dirname, '..')

/** A utility name, a hyphen, then a custom property alone in brackets. */
const BARE_TOKEN_CLASS = /[a-z]-\[--[a-z][a-z0-9-]*\]/

function sourceFiles(): string[] {
  return readdirSync(SRC_ROOT, { recursive: true, encoding: 'utf8' })
    .filter((name) => /\.tsx?$/.test(name))
    .map((name) => join(SRC_ROOT, name))
}

describe('design tokens in class names', () => {
  it('recognises the bare form and accepts the var() form', () => {
    const token = '--color-x'
    expect(`hover:bg-[${token}]/10`).toMatch(BARE_TOKEN_CLASS)
    expect(`hover:bg-[var(${token})]/10`).not.toMatch(BARE_TOKEN_CLASS)
  })

  it('never stand bare in square brackets', () => {
    const offenders = sourceFiles().flatMap((file) =>
      readFileSync(file, 'utf8')
        .split('\n')
        .flatMap((line, i) =>
          BARE_TOKEN_CLASS.test(line) ? [`${relative(SRC_ROOT, file)}:${i + 1}: ${line.trim()}`] : [],
        ),
    )
    expect(offenders).toEqual([])
  })
})
