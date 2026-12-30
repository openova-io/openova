// orgStream.test.ts — the state stream of an Organization replaces the timers
// of the storefront and the Organization console (CTL-710). A double plays
// the frames the gateway relays and the two ways an EventSource fails
// (CONNECTING, CLOSED) under vitest's fake timers.

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { latest, openOrgStream, orgStreamURL, type StreamSource } from './orgStream';

class FakeSource implements StreamSource {
  readyState = 0;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  closes = 0;
  constructor(public url: string) {}
  close() {
    this.closes++;
    this.readyState = 2;
  }
  frame(data: string) {
    this.readyState = 1;
    this.onmessage?.({ data } as MessageEvent);
  }
  ready() {
    this.frame('{"type":"ready","cluster":"c1","kinds":["organization","pod"],"at":"2026-12-07T10:00:00Z"}');
  }
  change(name = 'wp-0') {
    this.frame(JSON.stringify({ cluster: 'c1', kind: 'pod', type: 'MODIFIED', object: { metadata: { name, namespace: 'acme' } }, at: '2026-12-07T10:00:01Z' }));
  }
  fail(readyState: 0 | 2) {
    this.readyState = readyState;
    this.onerror?.({} as Event);
  }
}

function rig(token: () => string | null = () => 'tok-1') {
  const sources: FakeSource[] = [];
  const onChange = vi.fn();
  const close = openOrgStream({
    apiBase: '/api',
    orgId: 't-1',
    kinds: ['organization', 'pod'],
    token,
    onChange,
    eventSource: (url) => {
      const s = new FakeSource(url);
      sources.push(s);
      return s;
    },
  });
  return { sources, onChange, close, last: () => sources[sources.length - 1] };
}

const MIN = 60_000;

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

describe('orgStreamURL — the gateway route', () => {
  it('names the Organization, the kinds and the token', () => {
    expect(orgStreamURL('/api', 't-1', ['organization', 'pod'], 'tok-1')).toBe(
      '/api/stream/organizations/t-1?kinds=organization%2Cpod&access_token=tok-1',
    );
    expect(orgStreamURL('/nova/api', 'a b/c', [], 'x+y')).toBe('/nova/api/stream/organizations/a%20b%2Fc?access_token=x%2By');
  });
});

describe('openOrgStream — no read while the stream is connected', () => {
  it('reads once when ready and not again for ten minutes without a change', () => {
    const r = rig();
    expect(r.sources).toHaveLength(1);
    expect(r.sources[0].url).toBe('/api/stream/organizations/t-1?kinds=organization%2Cpod&access_token=tok-1');
    expect(r.onChange).not.toHaveBeenCalled();
    r.sources[0].ready();
    expect(r.onChange).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(10 * MIN);
    expect(r.onChange).toHaveBeenCalledTimes(1);
    r.close();
  });

  it('reads once per burst of changes, then once more when the record has settled', () => {
    const r = rig();
    r.sources[0].ready();
    r.onChange.mockClear();
    for (let i = 0; i < 5; i++) {
      r.sources[0].change(`wp-${i}`);
      vi.advanceTimersByTime(100);
    }
    expect(r.onChange).not.toHaveBeenCalled();
    vi.advanceTimersByTime(400);
    expect(r.onChange).toHaveBeenCalledTimes(1);
    // A change 20 s later moves the settle read: none at 35 s after the first burst.
    vi.advanceTimersByTime(20_000);
    r.sources[0].change();
    vi.advanceTimersByTime(500);
    expect(r.onChange).toHaveBeenCalledTimes(2);
    vi.advanceTimersByTime(34_499);
    expect(r.onChange).toHaveBeenCalledTimes(2);
    vi.advanceTimersByTime(1);
    expect(r.onChange).toHaveBeenCalledTimes(3);
    vi.advanceTimersByTime(10 * MIN);
    expect(r.onChange).toHaveBeenCalledTimes(3);
    r.close();
  });

  it('reads at most 2 s after the first frame of a burst that never pauses 500 ms', () => {
    const r = rig();
    r.sources[0].ready();
    r.onChange.mockClear();
    const start = Date.now();
    const reads: number[] = [];
    r.onChange.mockImplementation(() => reads.push(Date.now() - start));
    for (let i = 0; i < 25; i++) {
      r.sources[0].change(`wp-${i}`);
      vi.advanceTimersByTime(400);
    }
    expect(reads).toEqual([2_000, 4_000, 6_000, 8_000, 10_000]);
    r.close();
  });

  it('ignores a frame that is not JSON', () => {
    const r = rig();
    r.sources[0].ready();
    r.sources[0].frame('not json');
    vi.advanceTimersByTime(10 * MIN);
    expect(r.onChange).toHaveBeenCalledTimes(1);
    r.close();
  });
});

describe('openOrgStream — the 60-second fallback while disconnected', () => {
  it('reads every 60 seconds until the stream is ready, then stops', () => {
    const r = rig();
    vi.advanceTimersByTime(MIN - 1);
    expect(r.onChange).toHaveBeenCalledTimes(0);
    vi.advanceTimersByTime(1);
    expect(r.onChange).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(MIN);
    expect(r.onChange).toHaveBeenCalledTimes(2);
    r.sources[0].ready();
    expect(r.onChange).toHaveBeenCalledTimes(3);
    vi.advanceTimersByTime(10 * MIN);
    expect(r.onChange).toHaveBeenCalledTimes(3);
    r.close();
  });

  it('falls back while the browser reconnects by itself and stops on the next ready frame', () => {
    const r = rig();
    r.sources[0].ready();
    r.sources[0].fail(0);
    vi.advanceTimersByTime(2 * MIN);
    expect(r.onChange).toHaveBeenCalledTimes(3);
    expect(r.sources).toHaveLength(1);
    r.sources[0].ready();
    expect(r.onChange).toHaveBeenCalledTimes(4);
    vi.advanceTimersByTime(10 * MIN);
    expect(r.onChange).toHaveBeenCalledTimes(4);
    r.close();
  });

  it('reopens a refused stream with the token read again, after 5 s doubling to 60 s', () => {
    const tokens = ['tok-1', 'tok-2', 'tok-3', 'tok-4', 'tok-5', 'tok-6', 'tok-7', 'tok-8'];
    let n = 0;
    const r = rig(() => tokens[n++]);
    const waits: number[] = [];
    for (let i = 0; i < 6; i++) {
      r.last().fail(2);
      const before = r.sources.length;
      let waited = 0;
      while (r.sources.length === before) {
        vi.advanceTimersByTime(1_000);
        waited += 1_000;
      }
      waits.push(waited);
    }
    expect(waits).toEqual([5_000, 10_000, 20_000, 40_000, 60_000, 60_000]);
    expect(r.sources.map((s) => new URL(s.url, 'https://x').searchParams.get('access_token'))).toEqual(tokens.slice(0, 7));
    // The ready frame of the reopened stream resets the wait to 5 s.
    r.last().ready();
    r.last().fail(2);
    vi.advanceTimersByTime(5_000);
    expect(r.sources).toHaveLength(8);
    r.close();
  });

  it('reads every 60 seconds while a refused stream waits to reopen', () => {
    const r = rig();
    r.sources[0].ready();
    r.sources[0].fail(2);
    vi.advanceTimersByTime(MIN);
    // the ready read, then one fallback read; the reopened streams are not ready
    expect(r.onChange).toHaveBeenCalledTimes(2);
    r.close();
  });

  it('waits for a token without opening a stream, and falls back meanwhile', () => {
    let token: string | null = null;
    const r = rig(() => token);
    expect(r.sources).toHaveLength(0);
    // the first read, at once
    expect(r.onChange).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(MIN);
    expect(r.onChange).toHaveBeenCalledTimes(2);
    token = 'tok-9';
    vi.advanceTimersByTime(MIN);
    expect(r.sources).toHaveLength(1);
    expect(r.sources[0].url).toContain('access_token=tok-9');
    r.close();
  });
});

describe('openOrgStream — the first read', () => {
  it('reads once at once when the stream fails before its first ready frame, and not on later failures', () => {
    const r = rig();
    r.sources[0].fail(0);
    expect(r.onChange).toHaveBeenCalledTimes(1);
    r.sources[0].fail(0);
    expect(r.onChange).toHaveBeenCalledTimes(1);
    r.sources[0].ready();
    expect(r.onChange).toHaveBeenCalledTimes(2);
    r.close();
  });
});

describe('latest — a late answer never overwrites a newer one', () => {
  it('keeps the answer of the newest read when two answer out of order', async () => {
    const start = latest();
    let shown = '';
    const read = async (answer: Promise<string>) => {
      const current = start();
      const v = await answer;
      if (current()) shown = v;
    };
    let older!: (v: string) => void;
    let newer!: (v: string) => void;
    const a = read(new Promise((res) => (older = res)));
    const b = read(new Promise((res) => (newer = res)));
    newer('new');
    await b;
    older('old');
    await a;
    expect(shown).toBe('new');
  });
});

describe('openOrgStream — closing', () => {
  it('closes the source and stops every timer', () => {
    const r = rig();
    r.sources[0].ready();
    r.sources[0].change();
    r.close();
    expect(r.sources[0].closes).toBe(1);
    r.sources[0].fail(2);
    vi.advanceTimersByTime(10 * MIN);
    expect(r.onChange).toHaveBeenCalledTimes(1);
    expect(r.sources).toHaveLength(1);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('stops the fallback and the reopen of a refused stream', () => {
    const r = rig();
    r.sources[0].fail(2);
    r.close();
    vi.advanceTimersByTime(10 * MIN);
    // only the first read, at the failure
    expect(r.onChange).toHaveBeenCalledTimes(1);
    expect(r.sources).toHaveLength(1);
    expect(vi.getTimerCount()).toBe(0);
  });
});

describe('the two front ends run the same stream client', () => {
  it('core/console/src/lib/orgStream.ts is byte-identical to this tree', () => {
    const here = readFileSync(join(__dirname, 'orgStream.ts'), 'utf8');
    const consoleCopy = readFileSync(join(__dirname, '..', '..', '..', 'console', 'src', 'lib', 'orgStream.ts'), 'utf8');
    expect(consoleCopy).toBe(here);
  });
});
