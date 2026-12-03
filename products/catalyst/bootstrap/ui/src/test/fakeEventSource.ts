/**
 * fakeEventSource — a stand-in for the browser's EventSource in unit tests
 * (jsdom has none). A test installs it, drives each connection by hand
 * (open, emit, fail) and reads which connections exist.
 */

type Handler = (e: MessageEvent) => void

export class FakeEventSource {
  static instances: FakeEventSource[] = []

  readonly url: string
  readonly withCredentials: boolean
  readyState = 0
  closed = false
  onopen: ((e: Event) => void) | null = null
  onerror: ((e: Event) => void) | null = null
  private handlers = new Map<string, Set<Handler>>()

  constructor(url: string, init?: EventSourceInit) {
    this.url = url
    this.withCredentials = init?.withCredentials === true
    FakeEventSource.instances.push(this)
  }

  addEventListener(type: string, fn: Handler): void {
    const set = this.handlers.get(type) ?? new Set<Handler>()
    set.add(fn)
    this.handlers.set(type, set)
  }

  removeEventListener(type: string, fn: Handler): void {
    this.handlers.get(type)?.delete(fn)
  }

  close(): void {
    this.closed = true
    this.readyState = 2
  }

  /** The server answered 200 text/event-stream. */
  open(): void {
    this.readyState = 1
    this.onopen?.(new Event('open'))
  }

  /** One frame: `event: <type>` (message for none) with `data` as JSON. */
  emit(type: string, data: unknown): void {
    const ev = new MessageEvent(type, { data: typeof data === 'string' ? data : JSON.stringify(data) })
    for (const fn of [...(this.handlers.get(type) ?? [])]) fn(ev)
  }

  /** The connection failed (an HTTP error closes an EventSource for good). */
  fail(): void {
    this.readyState = 2
    this.onerror?.(new Event('error'))
  }

  /** Puts the fake in place of the global EventSource; returns the undo. */
  static install(): () => void {
    const g = globalThis as { EventSource?: unknown }
    const before = g.EventSource
    FakeEventSource.instances = []
    g.EventSource = FakeEventSource
    return () => {
      g.EventSource = before
      FakeEventSource.instances = []
    }
  }

  /** The connections not closed. */
  static live(): FakeEventSource[] {
    return FakeEventSource.instances.filter((i) => !i.closed)
  }
}
