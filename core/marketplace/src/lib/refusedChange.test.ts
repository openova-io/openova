// What the Organization console says when a change was refused. The console tree
// has no test runner of its own; its shared code is tested here, like orgStream.
// That each page shows the sentence: ../components/{teamPage,changeRefused}.test.ts.
import { expect, it } from 'vitest';
import { mayHaveLanded, ORGANIZATION_BUSY, refusedChange, refusedInvitation } from '../../../console/src/lib/refusedChange';

it('another change is still running: the sentence of the page, not the text of the server', () => {
  const e = new Error('503: {"code":"organization-busy","error":"words of the server"}\n');
  expect(refusedChange(e, 'Save failed')).toBe(ORGANIZATION_BUSY);
  expect(refusedInvitation(e, 'a@one.example')).toBe(ORGANIZATION_BUSY);
  expect(ORGANIZATION_BUSY).not.toMatch(/503|nothing was changed/i);
});

it('every other failure keeps what the page says about it', () => {
  for (const e of [
    new Error('503: {"error":"billing does not answer"}'),
    new Error('409: {"code":"organization-busy"}'),
    new Error('503: <html>'),
    new Error('503: null'),
    new Error('503: "organization-busy"'),
    new Error('Failed to fetch'),
    undefined,
  ]) {
    expect(refusedChange(e, 'Save failed')).toBe('Save failed');
  }
});

it('only a clear refusal says that the person was not added', () => {
  for (const status of [400, 403, 409]) expect(mayHaveLanded(new Error(`${status}: {}`))).toBe(false);
  for (const e of [new Error('500: {}'), new Error('503: <html>'), new Error('Failed to fetch')]) {
    expect(mayHaveLanded(e)).toBe(true);
  }
});
