// The self-test folder of a run that is stopped in the middle (FND-658): SELF-G13 has run whole, SELF-G14 failed and
// has a test left, SELF-G15 passed one of two, SELF-G16 has not begun when the harness is killed without a warning.
import { test, expect } from '../../fixtures.ts'

test('SELF-G13 the only test of its check', () => {})

test('SELF-G14 a test that fails', () => {
  expect('failing', 'the self-test fails here on purpose').toBe('passing')
})

test('SELF-G15 a test that passes', () => {})

test('SELF-G15 the test the run is stopped in', async () => {
  process.kill(process.ppid, 'SIGKILL')
  await new Promise(() => {})
})

test('SELF-G14 a test that does not run', () => {})

test('SELF-G16 another that does not run', () => {})
