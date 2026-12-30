/**
 * e2e/gate/checks.ts — which gate checks the browser harness runs (FND-161).
 *
 * The harness reads the JSON export of the gate manifest
 * (`python3 scripts/acceptance-gate.py export`). The harness runs a check
 * when its implementation is a folder under one of the two harness roots, its
 * state is expected-fail or required (a not-built check is never recorded),
 * and it runs in the run's place (`runs_in`). A new check is a manifest entry
 * and its tests; nothing here changes for it.
 *
 * A folder may hold several checks (FND-658). It is one Playwright project, so
 * each of its tests runs once, and the first words of a test's title say whose
 * it is: 'ACC-G07 ...' counts for ACC-G07, 'ACC-G07 ACC-G08 ...' for both, and a
 * test whose title begins with no check of its folder counts for every check of
 * the folder that runs.
 *
 * The gate workflow lists the checks with this same selector:
 *
 *   node --experimental-strip-types e2e/gate/checks.ts <manifest.json> <run_in>
 *
 * prints one check id per line (none: no line) and exits 2 when the manifest
 * cannot be read.
 */

import { readFileSync } from 'node:fs'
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
  const out: BrowserCheck[] = []
  for (const c of manifest) {
    const folder = harnessFolder(c.implementation)
    if (folder === null) continue
    if (c.state !== 'expected-fail' && c.state !== 'required') continue
    if (!(c.runs_in ?? []).includes(runIn)) continue
    out.push({ id: c.id, folder })
  }
  return out
}

/** One folder of the run, a Playwright project: its tests run once, for every check that names the folder. */
export interface FolderRun {
  /** The project's name: the folder below the console's root, or marketplace/<folder>. */
  project: string
  folder: string
  /** The checks of this run that name the folder. */
  checks: string[]
  /** Every check of the manifest that names the folder, also one this run leaves out. */
  ids: string[]
}

/** The folders of the checks of one run, each once, in the order of the checks. */
export function folderRuns(manifest: ManifestCheck[], checks: BrowserCheck[]): FolderRun[] {
  const [consoleRoot, marketplaceRoot] = BROWSER_ROOTS
  return [...new Set(checks.map((c) => c.folder))].map((folder) => ({
    project: folder.startsWith(consoleRoot) ? folder.slice(consoleRoot.length) : `marketplace/${folder.slice(marketplaceRoot.length)}`,
    folder,
    checks: [...new Set(checks.filter((c) => c.folder === folder).map((c) => c.id))],
    ids: manifest.filter((c) => harnessFolder(c.implementation) === folder).map((c) => c.id),
  }))
}

/** The checks of the run a test counts for, by the first words of its title (its describe blocks' titles included). */
export function checksOf(run: FolderRun, title: string): string[] {
  const words = title.split(/\s+/)
  const end = words.findIndex((w) => !run.ids.includes(w))
  const owners = words.slice(0, end === -1 ? words.length : end)
  return owners.length === 0 ? run.checks : run.checks.filter((id) => owners.includes(id))
}

/**
 * The tests of a folder that count for a check of the run, as Playwright's grep (it reads the project, the file
 * and the titles, joined by spaces); undefined when the run leaves no check of the folder out.
 */
export function grepOf(run: FolderRun): RegExp | undefined {
  if (run.ids.every((id) => run.checks.includes(id))) return undefined
  const any = (ids: string[]) => `(?:${ids.map((id) => id.replace(/[^\w-]/g, '\\$&')).join('|')})(?= |$)`
  return new RegExp(`\\.spec\\.ts (?:(?:${any(run.ids)} )*${any(run.checks)}|(?!${any(run.ids)}))`)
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
