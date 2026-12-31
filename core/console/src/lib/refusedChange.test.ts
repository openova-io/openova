// Run: cd core/console && node --test src/lib/refusedChange.test.ts
// (Node 22 strips the TypeScript types; refusedChange.ts has no imports.)
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { ORGANIZATION_BUSY, refusedChange } from './refusedChange.ts';

test('another change is still running: the sentence of the page, not the text of the server', () => {
  const e = new Error('503: {"code":"organization-busy","error":"words of the server"}\n');
  assert.equal(refusedChange(e, 'Save failed'), ORGANIZATION_BUSY);
  assert.doesNotMatch(ORGANIZATION_BUSY, /503|nothing was changed/i);
});

test('every other failure keeps what the page says about it', () => {
  for (const e of [
    new Error('503: {"error":"billing does not answer"}'),
    new Error('409: {"code":"organization-busy"}'),
    new Error('503: <html>'),
    new Error('503: null'),
    new Error('Failed to fetch'),
    undefined,
  ]) {
    assert.equal(refusedChange(e, 'Save failed'), 'Save failed');
  }
});

// The console has no component tests, so the pages are read: each catch of a
// change goes through refusedChange, and what it says is announced.
test('every page that changes an Organization words the refusal and announces it', () => {
  const page = (name: string) => readFileSync(new URL(`../components/${name}.svelte`, import.meta.url), 'utf8');
  for (const [name, changes] of [['TeamPage', 1], ['SettingsPage', 2], ['AppsPage', 2], ['AppDetail', 2]] as const) {
    assert.equal(page(name).match(/refusedChange\(e, /g)?.length, changes, name);
  }
  for (const [name, shown] of [
    ['TeamPage', /role="alert"[^>]*>\{inviteError\}/],
    ['SettingsPage', /role="alert"[^>]*>\{saveError\}/],
    ['SettingsPage', /role="alert"[^>]*>\{deleteError\}/],
    ['AppsPage', /class="toast-container" role="status"/],
    ['AppDetail', /<div role="status">\s*\{#if toast\}/],
  ] as const) {
    assert.match(page(name), shown, name);
  }
});
