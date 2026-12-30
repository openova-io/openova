/**
 * e2e/gate/reporter.ts — one result file per check (FND-161).
 *
 * For every check of the run it writes <outputDir>/<check id>.json in the form scripts/acceptance-gate.py
 * merge-check reads (the form of FND-036):
 *
 *   {"id": "<check>", "status": "PASS" | "FAIL", "steps": [<one step per test>]}
 *
 * A step has the fields of a step of the gate record: journey (the check),
 * id (the first word of the test's title: the ledger row id), name (the
 * title), status, started_at, finished_at, duration_ms, evidence (the spec
 * file and line, the files of the failure) and error. A check is judged by its
 * own tests (ownersOf in checks.ts): a test counts for each check its title
 * names. A check passes only when every one of its tests ran and passed: a
 * skipped test, a test marked to fail and an error of the run each make it FAIL.
 *
 * The files are written when the run begins and again as each test ends, each
 * replaced whole, so that a run stopped at any moment leaves valid files and
 * loses only what did not run. Until all tests of a check have run and none has
 * failed, its file says so in the words of NOT_RUN, as does the file of a check
 * that owns no test: gate-parent-job.sh not-run records such a check as not run.
 * A failure that was measured stays a FAIL.
 *
 * A test of a folder of several checks that names none of them would count for
 * nothing: it fails the run and every check of its folder.
 */

import { mkdirSync, renameSync, writeFileSync } from 'node:fs'
import { join, relative } from 'node:path'
import type { FullConfig, Reporter, Suite, TestCase, TestError, TestResult } from '@playwright/test/reporter'
import { lateProject, ownersOf, type FolderRun } from './checks.ts'

/** How the error of a check that did not run begins; scripts/gate-parent-job.sh knows these words. */
const NOT_RUN = 'the tests of the check did not all run'

interface Step {
  journey: string
  id: string
  name: string
  status: 'PASS' | 'FAIL' | 'SKIP'
  started_at: string
  finished_at: string
  duration_ms: number
  evidence?: Record<string, unknown>
  error?: string
}

const ANSI = new RegExp(String.fromCharCode(27) + '\\[[0-9;]*m', 'g')

function firstLine(text: string | undefined): string {
  return (text ?? '').replace(ANSI, '').split('\n').map((l) => l.trim()).find((l) => l !== '') ?? ''
}

/** The titles of a test, from its outermost describe block (behind the project and the file). */
const titleOf = (test: TestCase, separator: string) => test.titlePath().slice(3).join(separator) || test.title

export default class GateResults implements Reporter {
  private readonly outputDir: string
  private readonly repoRoot: string
  private readonly runs: FolderRun[]
  private readonly outputDirs = new Map<string, string>()
  private readonly last = new Map<string, TestResult>()
  private planned: TestCase[] = []
  private readonly errors: string[] = []
  private started = new Date()

  constructor(options: { outputDir: string; repoRoot: string; runs: FolderRun[] }) {
    this.outputDir = options.outputDir
    this.repoRoot = options.repoRoot
    this.runs = options.runs
  }

  onBegin(config: FullConfig, suite: Suite): void {
    for (const p of config.projects) this.outputDirs.set(p.name, p.outputDir)
    this.started = new Date()
    this.planned = suite.allTests()
    for (const run of this.runs) for (const t of this.unnamed(run)) console.log(`HARNESS SELF-CHECK FAILED: ${this.namesNone(run, t)}`)
    this.write()
  }

  onTestEnd(test: TestCase, result: TestResult): void {
    // A retry replaces the attempt before it: the last attempt is the test's result.
    this.last.set(test.id, result)
    this.write()
  }

  onError(error: TestError): void {
    this.errors.push(firstLine(error.message ?? error.value) || 'an error outside a test')
    this.write()
  }

  onEnd(): Promise<{ status: 'failed' } | undefined> {
    this.write()
    return Promise.resolve(this.runs.some((run) => this.unnamed(run).length > 0) ? { status: 'failed' as const } : undefined)
  }

  /** The planned tests of a folder. */
  private testsOf(run: FolderRun): TestCase[] {
    return this.planned.filter((t) => [run.project, lateProject(run)].includes(t.parent.project()?.name ?? ''))
  }

  private unnamed(run: FolderRun): TestCase[] {
    return this.testsOf(run).filter((t) => ownersOf(run, titleOf(t, ' ')).length === 0)
  }

  private namesNone(run: FolderRun, test: TestCase): string {
    return `the title of the test "${titleOf(test, ' › ')}" begins with none of the checks of ${run.folder}: ${run.ids.join(', ')}`
  }

  private write(): void {
    mkdirSync(this.outputDir, { recursive: true })
    const now = new Date().toISOString()
    for (const [run, check] of this.runs.flatMap((r) => r.checks.map((id) => [r, id] as const))) {
      const own = this.testsOf(run).filter((t) => ownersOf(run, titleOf(t, ' ')).includes(check))
      const steps: Step[] = []
      for (const t of own) {
        const r = this.last.get(t.id)
        // A test the end of the run interrupted did not run.
        if (r && r.status !== 'interrupted') steps.push(this.step(check, t.parent.project()?.name ?? '', t, r))
      }
      const ran = steps.length
      const fail = (name: string, error: string): Step => ({
        journey: check, id: '-', name, status: 'FAIL', started_at: this.started.toISOString(),
        finished_at: now, duration_ms: Math.max(0, Date.now() - this.started.getTime()), error,
      })
      for (const t of this.unnamed(run)) steps.push(fail('every test of the folder names a check', this.namesNone(run, t)))
      for (const e of this.errors) steps.push(fail('the harness ran without an error', e))
      if (ran === 0 || ran < own.length) {
        const count = own.length === 0 ? 'it has none' : `${ran} of ${own.length}`
        const measured = ran > 0 && steps.some((s) => s.status !== 'PASS')
        steps.push(fail('the check ran its tests', measured ? `only ${count} tests of the check ran` : `${NOT_RUN}: ${count}`))
      }
      const status = steps.every((s) => s.status === 'PASS') ? 'PASS' : 'FAIL'
      const file = join(this.outputDir, `${check}.json`)
      writeFileSync(`${file}.tmp`, JSON.stringify({ id: check, status, steps }, null, 2) + '\n')
      renameSync(`${file}.tmp`, file)
    }
  }

  private step(check: string, project: string, test: TestCase, r: TestResult): Step {
    const start = r.startTime
    const passed = r.status === 'passed' && test.expectedStatus === 'passed'
    const step: Step = {
      journey: check,
      id: test.title.split(/\s+/)[0] || '-',
      name: titleOf(test, ' › '),
      status: passed ? 'PASS' : r.status === 'skipped' ? 'SKIP' : 'FAIL',
      started_at: start.toISOString(),
      finished_at: new Date(start.getTime() + r.duration).toISOString(),
      duration_ms: Math.max(0, Math.round(r.duration)),
      evidence: {
        file: relative(this.repoRoot, test.location.file),
        line: test.location.line,
        retry: r.retry,
        // The files of a failure, from the folder of the test results (GATE_OUTPUT), which the workflow uploads.
        files: r.attachments.filter((a) => a.path).map((a) => relative(this.outputDirs.get(project) ?? this.repoRoot, a.path as string)),
      },
    }
    if (!passed) {
      step.error = firstLine(r.error?.message ?? r.error?.value) ||
        (r.status === 'skipped' ? 'the test was skipped' : test.expectedStatus !== 'passed' ? `the test is marked ${test.expectedStatus}` : `the test ended ${r.status}`)
    }
    return step
  }
}
