// Run: cd core/console && node --test src/lib/team.test.ts

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { failureText, listState, memberName, memberTitle, SIGN_IN_NOTE, withMember, withoutMember, type TeamMember } from './team.ts';

const anna = { id: '1', email: 'anna@example.com', role: 'admin' };

test('a list that could not be read is never shown as an empty list', () => {
  assert.equal(listState(false, 'The members could not be read.', []), 'failed');
  assert.equal(listState(true, '', []), 'loading');
  assert.equal(listState(false, '', []), 'empty');
  assert.equal(listState(false, '', [anna]), 'filled');
});

test('a failure carries the words of the service and never the raw answer', () => {
  assert.equal(failureText('Not invited.', new Error('400: {"error":"email is required"}')), 'Not invited. The server says: email is required.');
  assert.equal(failureText('Not invited.', new Error('502: {"error":"Try again."}')), 'Not invited. The server says: Try again.');
  assert.equal(failureText('Not invited.', new Error('502: <html>bad gateway</html>')), 'Not invited. The server answered with error 502.');
  assert.match(failureText('Not invited.', new Error('403: {"error":"forbidden"}')), /Only an owner or an administrator/);
  assert.match(failureText('Not invited.', new TypeError('Failed to fetch')), /did not answer/);
});

test('an invitation adds a person once and a second one changes the role', () => {
  const ben = { id: '2', email: 'ben@example.com', role: 'viewer' };
  assert.deepEqual(withMember([anna], ben), [anna, ben]);
  const again = { id: '1', email: 'Anna@Example.com', role: 'viewer' };
  assert.deepEqual(withMember([anna, ben], again), [again, ben]);
});

test('a removal takes every row of the person and nobody else', () => {
  const ben = { id: '2', email: 'ben@example.com', role: 'viewer' };
  assert.deepEqual(withoutMember([anna, ben, { ...anna, id: '3', email: 'ANNA@example.com' }], anna), [ben]);
});

test('two rows without an address are two persons', () => {
  const owner = { id: '7', email: '', role: 'owner' };
  const other = { id: '8', email: '', role: 'viewer' };
  assert.deepEqual(withoutMember([owner, other, anna], other), [owner, anna]);
  assert.deepEqual(withoutMember([owner, anna], anna), [owner]);
  assert.deepEqual(withMember([owner], other), [owner, other]);
});

test('a row without an address is named in words', () => {
  assert.equal(memberName(anna), 'anna@example.com');
  assert.equal(memberTitle(anna), 'anna@example.com');
  assert.equal(memberName({ id: '7', email: ' ', role: 'owner' }), 'the owner');
  assert.equal(memberTitle({ id: '7', email: '', role: 'owner' }), 'The owner');
  // An answer of the service that leaves the field out.
  assert.equal(memberName({ id: '8', role: 'viewer' } as unknown as TeamMember), 'a member without an address');
});

test('the page says that an invitation gives the sign-in to the applications and a removal takes it', () => {
  assert.match(SIGN_IN_NOTE, /signs in to this console and to the applications/);
  assert.match(SIGN_IN_NOTE, /Removing the person here takes both away/);
});
