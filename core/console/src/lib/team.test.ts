// Run: cd core/console && node --test src/lib/team.test.ts

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { failureText, listState, SIGN_IN_NOTE } from './team.ts';

const anna = { id: '1', email: 'anna@example.com', role: 'admin' };

test('a list that could not be read is never shown as an empty list', () => {
  assert.equal(listState(false, 'The members could not be read.', []), 'failed');
  assert.equal(listState(true, '', []), 'loading');
  assert.equal(listState(false, '', []), 'empty');
  assert.equal(listState(false, '', [anna]), 'filled');
});

test('a failure carries the words of the service and never the raw answer', () => {
  assert.equal(failureText('Not invited.', new Error('400: {"error":"email is required"}')), 'Not invited. The server says: email is required.');
  assert.equal(failureText('Not invited.', new Error('502: <html>bad gateway</html>')), 'Not invited. The server answered with error 502.');
  assert.match(failureText('Not invited.', new Error('403: {"error":"forbidden"}')), /Only an owner or an administrator/);
  assert.match(failureText('Not invited.', new TypeError('Failed to fetch')), /did not answer/);
});

test('the page says that an invitation is not a sign-in to the applications', () => {
  assert.match(SIGN_IN_NOTE, /does not yet give a sign-in to the applications/);
});
