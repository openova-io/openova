// The self-test project SELF-G09, in the folder of SELF-G08: its failure is its own.
import { test } from '../../fixtures.ts'

test('SELF-G09 another check of the shared folder fails', () => {
  throw new Error('the self-test fails here on purpose')
})
