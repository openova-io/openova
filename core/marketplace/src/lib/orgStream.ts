// orgStream.ts — the state stream of an Organization (CTL-710).
//
// The gateway route GET /api/stream/organizations/{id} (core/services/gateway/
// stream.go) relays catalyst-api's stream of the Organization: a frame tells
// THAT something of it changed (the Organization, an Application, a pod, its
// provision record); the page then reads its state through its own routes.
// openOrgStream calls onChange: on each ready frame (the first read of the
// page, and a change missed while connecting); debounceMs after a burst of
// frames, maxWaitMs at most after its first; settleMs after the last frame
// (the provision record follows the pods by up to 30 s); once at once when
// the stream fails before its first ready frame; and every fallbackMs while
// not connected, never while connected. The token travels as access_token
// (an EventSource sends no header); a refused stream is reopened after 5 s,
// doubling to 60, with the token read again. Byte-identical in core/console;
// orgStream.test.ts holds the two copies equal.

export interface StreamSource {
  readonly readyState: number;
  onmessage: ((ev: MessageEvent) => void) | null;
  onerror: ((ev: Event) => void) | null;
  close(): void;
}

export type StreamSourceFactory = (url: string) => StreamSource;

export interface OrgStreamOptions {
  apiBase: string;
  orgId: string;
  kinds: string[];
  token: () => string | null;
  onChange: () => void;
  eventSource?: StreamSourceFactory;
  debounceMs?: number;
  maxWaitMs?: number;
  settleMs?: number;
  fallbackMs?: number;
}

export const DEBOUNCE_MS = 500;
export const MAX_WAIT_MS = 2_000;
export const SETTLE_MS = 35_000;
export const FALLBACK_MS = 60_000;
export const REOPEN_MIN_MS = 5_000;
export const REOPEN_MAX_MS = 60_000;

// EventSource.CLOSED; read as a number so a test double needs no class.
const CLOSED = 2;

export function orgStreamURL(apiBase: string, orgId: string, kinds: string[], token: string): string {
  const q = new URLSearchParams();
  if (kinds.length) q.set('kinds', kinds.join(','));
  q.set('access_token', token);
  return `${apiBase}/stream/organizations/${encodeURIComponent(orgId)}?${q.toString()}`;
}

// Opens the stream and returns the function that closes it and stops every
// timer it holds.
export function openOrgStream(opts: OrgStreamOptions): () => void {
  const debounceMs = opts.debounceMs ?? DEBOUNCE_MS;
  const maxWaitMs = opts.maxWaitMs ?? MAX_WAIT_MS;
  const settleMs = opts.settleMs ?? SETTLE_MS;
  const fallbackMs = opts.fallbackMs ?? FALLBACK_MS;
  const factory: StreamSourceFactory = opts.eventSource ?? ((url) => new EventSource(url));

  let source: StreamSource | null = null;
  let closed = false;
  let first = true;
  let burstAt: number | null = null;
  let reopenMs = REOPEN_MIN_MS;
  let fallback: ReturnType<typeof setInterval> | null = null;
  let debounce: ReturnType<typeof setTimeout> | null = null;
  let settle: ReturnType<typeof setTimeout> | null = null;
  let reopen: ReturnType<typeof setTimeout> | null = null;

  const change = () => {
    first = false;
    if (!closed) opts.onChange();
  };

  // The page does not read by itself: a stream that fails before its first
  // ready frame reads once at once.
  const firstRead = () => {
    if (first) change();
  };

  const disconnected = () => {
    if (fallback === null) fallback = setInterval(change, fallbackMs);
  };

  const connected = () => {
    if (fallback !== null) {
      clearInterval(fallback);
      fallback = null;
    }
  };

  const scheduleReopen = () => {
    if (closed || reopen !== null) return;
    const wait = reopenMs;
    reopenMs = Math.min(reopenMs * 2, REOPEN_MAX_MS);
    reopen = setTimeout(() => {
      reopen = null;
      open();
    }, wait);
  };

  const onFrame = (ev: MessageEvent) => {
    let frame: { type?: unknown } | null = null;
    try {
      frame = JSON.parse(String(ev.data));
    } catch {
      return;
    }
    if (frame?.type === 'ready') {
      connected();
      reopenMs = REOPEN_MIN_MS;
      change();
      return;
    }
    const now = Date.now();
    burstAt ??= now;
    if (debounce !== null) clearTimeout(debounce);
    debounce = setTimeout(
      () => {
        debounce = burstAt = null;
        change();
      },
      Math.min(debounceMs, burstAt + maxWaitMs - now),
    );
    if (settle !== null) clearTimeout(settle);
    settle = setTimeout(() => {
      settle = null;
      change();
    }, settleMs);
  };

  const onError = () => {
    disconnected();
    firstRead();
    // CONNECTING: the browser retries by itself and the next ready frame
    // ends the fallback. CLOSED: the stream refused; reopen it ourselves.
    if (source && source.readyState === CLOSED) {
      source.onmessage = null;
      source.onerror = null;
      source = null;
      scheduleReopen();
    }
  };

  function open() {
    if (closed) return;
    // Not connected until the ready frame arrives.
    disconnected();
    const token = opts.token();
    if (!token) {
      firstRead();
      scheduleReopen();
      return;
    }
    let s: StreamSource;
    try {
      s = factory(orgStreamURL(opts.apiBase, opts.orgId, opts.kinds, token));
    } catch {
      firstRead();
      scheduleReopen();
      return;
    }
    s.onmessage = onFrame;
    s.onerror = onError;
    source = s;
  }

  open();

  return () => {
    closed = true;
    if (source) {
      source.onmessage = null;
      source.onerror = null;
      source.close();
      source = null;
    }
    connected();
    for (const t of [debounce, settle, reopen]) if (t !== null) clearTimeout(t);
    debounce = settle = reopen = null;
  };
}

// latest numbers the reads of a page: start() before a read gives the test
// that its answer is still the newest, so a late answer never overwrites a
// newer one.
export function latest(): () => () => boolean {
  let n = 0;
  return () => {
    const mine = ++n;
    return () => mine === n;
  };
}
