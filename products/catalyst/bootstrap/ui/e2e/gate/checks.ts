/**
 * e2e/gate/checks.ts — which gate checks the browser harness runs (FND-161).
 *
 * The harness reads the JSON export of the gate manifest
 * (`python3 scripts/acceptance-gate.py export`). A check is one of its
 * projects when its implementation is a folder under one of the two harness
 * roots, its state is expected-fail or required (a not-built check is never
 * recorded), and it runs in the run's place (`runs_in`). The project is named
 * by the check id and runs every `*.spec.ts` of that folder. When several
 * checks of the manifest name one folder, each runs only its own files: those
 * with a test whose title starts with the check id. A new project is a new
 * folder and a manifest entry; nothing here changes for it.
 *
 * The gate workflow lists the checks with this same selector:
 *
 *   node --experimental-strip-types e2e/gate/checks.ts <manifest.json> <run_in>
 *
 * prints one check id per line (none: no line) and exits 2 when the manifest
 * cannot be read.
 */

import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'

/** The folders of the browser harness, as rule 3 of scripts/acceptance-gate.py names them. */
export const BROWSER_ROOTS = ['products/catalyst/bootstrap/ui/e2e/gate/', 'core/marketplace/e2e/gate/']

export interface ManifestCheck {
  id: string
  state: string
  runs_in?: string[]
  implementation?: string
}

export interface BrowserCheck {
  id: string
  /** The folder of specifications, from the repository root, without a trailing slash. */
  folder: string
  /** Another check of the manifest, whatever its state and place, names the same folder. */
  shared: boolean
}

export function readManifest(file: string): ManifestCheck[] {
  const parsed: unknown = JSON.parse(readFileSync(file, 'utf8'))
  const checks = (parsed as { checks?: unknown }).checks
  if (!Array.isArray(checks)) throw new Error(`${file} has no list "checks"`)
  return checks as ManifestCheck[]
}

/** The folder of a check when its implementation is a folder of the harness, else null. */
export function harnessFolder(implementation: string | undefined): string | null {
  if (!implementation) return null
  const folder = implementation.replace(/\/+$/, '')
  if (folder.split('/').includes('..')) return null
  return BROWSER_ROOTS.some((root) => (folder + '/').startsWith(root) && folder + '/' !== root) ? folder : null
}

/** The checks the harness runs in the place runIn, in the manifest's order. */
export function browserChecks(manifest: ManifestCheck[], runIn: string): BrowserCheck[] {
  const named = new Map<string, number>()
  for (const c of manifest) {
    const folder = harnessFolder(c.implementation)
    if (folder !== null) named.set(folder, (named.get(folder) ?? 0) + 1)
  }
  const out: BrowserCheck[] = []
  for (const c of manifest) {
    const folder = harnessFolder(c.implementation)
    if (folder === null) continue
    if (c.state !== 'expected-fail' && c.state !== 'required') continue
    if (!(c.runs_in ?? []).includes(runIn)) continue
    out.push({ id: c.id, folder, shared: (named.get(folder) ?? 0) > 1 })
  }
  return out
}

/**
 * The checks of one run: all of browserChecks, or the ones named (the
 * command line of e2e/gate/run.sh). A name that is not one of them stops the
 * run: a check that cannot run is never silently left out.
 */
export function selectChecks(all: BrowserCheck[], named: string[]): BrowserCheck[] {
  if (named.length === 0) return all
  const byId = new Map(all.map((c) => [c.id, c]))
  return named.map((id) => {
    const c = byId.get(id)
    if (!c) throw new Error(`${id} is not a check the harness runs (a folder of the harness, expected-fail or required, in this place)`)
    return c
  })
}

/** The first word of the title of each test of a specification: test('ACC-G04 ...', and test.skip and its like. */
const TITLES = /^\s*test(?:\.[a-z]+)*\(\s*['"`]([^\s'"`]+)/gm

/**
 * The testMatch of a check's project. A folder of its own: every specification
 * of it. A shared folder: the files with a test whose title starts with the
 * check id; with no such file it matches nothing, and the reporter makes the
 * check FAIL.
 */
export function specMatch(check: BrowserCheck, repoRoot: string): string | string[] | RegExp {
  if (!check.shared) return '**/*.spec.ts'
  const dir = join(repoRoot, check.folder)
  const own = readdirSync(dir, { recursive: true, encoding: 'utf8' })
    .filter((f) => f.endsWith('.spec.ts'))
    .filter((f) => [...readFileSync(join(dir, f), 'utf8').matchAll(TITLES)].some((m) => m[1] === check.id))
  return own.length > 0 ? own.map((f) => `**/${f}`) : /^$/
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [file, runIn] = process.argv.slice(2)
  if (!file || !runIn) {
    console.error('usage: node --experimental-strip-types e2e/gate/checks.ts <manifest.json> <run_in>')
    process.exit(2)
  }
  try {
    for (const c of browserChecks(readManifest(file), runIn)) console.log(c.id)
  } catch (e) {
    console.error(`checks.ts: ${(e as Error).message}`)
    process.exit(2)
  }
}
