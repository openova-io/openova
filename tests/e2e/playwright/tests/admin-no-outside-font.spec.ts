// The admin pages load no font from an outside host (ACC-614).
//
// A stylesheet of another host in the page head blocks the first paint until
// the browser gives up on it, so on a Sovereign that reaches no outside host
// every admin page opens late. The pages name the fonts of the system instead.
//
// The test reads the sources of core/admin: it needs no running admin app, so
// it never skips itself.

import { test, expect } from '@playwright/test'
import { readdirSync, readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join, resolve } from 'node:path'

const __dirname = dirname(fileURLToPath(import.meta.url))
const ADMIN_SRC = resolve(__dirname, '../../../../core/admin/src')

// A <link>, @import or url() that names a host: https://, http:// or //.
const OUTSIDE_LOAD = [
  /<link\b[^>]*\bhref\s*=\s*\{?["'`](?:https?:)?\/\/[^>]*>/gi,
  /@import\s+(?:url\(\s*)?["']?(?:https?:)?\/\/[^;]*/gi,
  /\burl\(\s*["']?(?:https?:)?\/\/[^)]*\)/gi,
]

test.describe('admin pages and outside hosts', () => {
  test('no page or stylesheet of the admin app loads from an outside host', () => {
    const files = readdirSync(ADMIN_SRC, { recursive: true, encoding: 'utf8' })
      .filter((f) => /\.(astro|svelte|css)$/.test(f))
    expect(files).toContain(join('layouts', 'Layout.astro'))
    expect(files).toContain(join('styles', 'global.css'))

    const found = files.flatMap((f) => {
      const text = readFileSync(join(ADMIN_SRC, f), 'utf8')
      return OUTSIDE_LOAD.flatMap((re) => text.match(re) ?? []).map((m) => `${f}: ${m}`)
    })
    expect(found).toEqual([])
  })

  test('the admin font falls back to the font of the system', () => {
    const css = readFileSync(join(ADMIN_SRC, 'styles', 'global.css'), 'utf8')
    expect(css).toMatch(/--font-sans:[^;]*\bsystem-ui\b[^;]*;/)
  })
})
