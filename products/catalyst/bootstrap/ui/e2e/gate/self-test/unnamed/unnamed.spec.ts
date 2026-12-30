// The self-test folder with a test that names no check (FND-658): SELF-G11 has a test that passes, SELF-G12 has none.
// Neither may pass, and the run fails.
import { test } from '../../fixtures.ts'

test('SELF-G11 a test that passes', () => {})

test('S10 a test that names no check of its folder', () => {})
