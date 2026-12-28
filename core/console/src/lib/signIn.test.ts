// Run: node --test src/lib/signIn.test.ts
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { signInNote } from './signIn.ts';

test('a sign-in that is ready, or could not be read, gives no note', () => {
  for (const s of ['ready', 'unknown', '', 'anything']) assert.equal(signInNote(s), '');
});

test('each state that keeps an application closed is told apart', () => {
  assert.match(signInNote('pending'), /still being set up/);
  assert.match(signInNote('failed'), /could not be set up yet.*keeps trying/);
  assert.match(signInNote('failed'), /ask your provider/);
  assert.match(signInNote('off'), /no sign-in of its own/);
  for (const s of ['pending', 'failed', 'off']) assert.match(signInNote(s), /stays closed/);
});
