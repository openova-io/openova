// The self-test folder of a run that is stopped in the middle (FND-658): SELF-G13 has run whole, SELF-G14 failed and
// has a test left, SELF-G15 passed one of two, SELF-G16 has not begun when the harness is killed without a warning.
//
// A test's result travels from the worker to the harness, which then writes the result files; the next test begins
// without waiting for that. So the last test stops the run only when the file of its check holds the result before it.
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { test, expect } from '../../fixtures.ts'

test('SELF-G13 the only test of its check', () => {})

test('SELF-G14 a test that fails', () => {
  expect('failing', 'the self-test fails here on purpose').toBe('passing')
})

test('SELF-G15 a test that passes', () => {})

test('SELF-G15 the test the run is stopped in', async () => {
  const file = join(process.env.GATE_RESULTS ?? '', 'SELF-G15.json')
  const written = () => (JSON.parse(readFileSync(file, 'utf8')) as { steps: { name: string; status: string }[] }).steps
    .some((s) => s.name === 'SELF-G15 a test that passes' && s.status === 'PASS')
  await expect.poll(written, { message: 'the result of the test before is written while the run goes on', timeout: 60_000 }).toBe(true)
  process.kill(process.ppid, 'SIGKILL')
  await new Promise(() => {})
})

test('SELF-G14 a test that does not run', () => {})

test('SELF-G16 another that does not run', () => {})
