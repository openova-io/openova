// Responses generated in the background: they go on when their caller has gone, and are told to whoever asks.
import type { FastifyReply } from "fastify";
import type { ServerResponse } from "node:http";
import { setTimeout as sleep } from "node:timers/promises";
import { HttpError } from "./core.js";
import type { Item } from "./routes/items.js";
import { DRAIN_MS, type Events, type Json } from "./routes/shared.js";

/** What the store keeps of one response. */
export interface Kept { response: Json; input: Item[] }

/** Runs at once, waiting ones too, and the bytes of their requests and events. One organization has at most half of each. */
export const MAX_RUNS = 64;
export const MAX_RUN_BYTES = 128 * 1024 * 1024;
/** A run that found no place at the backend within this time has failed. */
const MAX_QUEUED_MS = 3600000;

/** The events of one stream, each a line of JSON; line n has the sequence_number n. */
export class Log {
  bytes = 0;
  private next!: Promise<void>;
  private resolve!: () => void;

  constructor(readonly lines: string[] = [], public ended = false) {
    this.renew();
  }

  push(line: string): void {
    this.lines.push(line);
    this.bytes += line.length;
    this.wake();
  }

  end(): void {
    this.ended = true;
    this.wake();
  }

  /** Every follower looks again. */
  wake(): void {
    const { resolve } = this;
    this.renew();
    resolve();
  }

  /** The next line, or the end. */
  changed(): Promise<void> {
    return this.next;
  }

  private renew(): void {
    this.next = new Promise((resolve) => (this.resolve = resolve));
  }
}

export class Run {
  readonly abort = new AbortController();
  /** Settles once the outcome is kept. */
  done: Promise<void> = Promise.resolve();
  cancelled = false;

  /** `request`: the bytes it holds of the request; `told`: those its events will have at least. */
  constructor(readonly organization: string, readonly kept: Kept, private request: number, readonly log?: Log, private told = 0) {}

  get bytes(): number {
    return this.request + (this.log ? Math.max(this.told, this.log.bytes) : 0);
  }

  /** Ends it, unless its answer is there already. */
  cancel(): Promise<void> {
    this.cancelled = true;
    this.abort.abort();
    return this.done;
  }
}

export class Runs {
  private live = new Map<string, Run>();
  private closed = false;

  get(organization: string, id: string): Run | undefined {
    const run = this.live.get(id);
    return run?.organization === organization ? run : undefined;
  }

  /** Resolves when `begin` has; `work` follows by itself, and the run is live until it is done. Nobody waits for it any more: what goes wrong then is told to `failed`. */
  async start(id: string, run: Run, begin: () => Promise<void>, work: () => Promise<void>, failed: (err: unknown) => void): Promise<void> {
    if (this.closed) throw new HttpError(502, "backend_error", "the backend is shutting down");
    const all = [...this.live.values()];
    const own = all.filter((r) => r.organization === run.organization);
    const full = (runs: Run[], share: number) => runs.length >= MAX_RUNS / share || runs.reduce((n, r) => n + r.bytes, run.bytes) > MAX_RUN_BYTES / share;
    // One run alone may take more than the half: a large file does.
    if (full(all, 1) || (own.length > 0 && full(own, 2))) {
      throw new HttpError(429, "rate_limit_exceeded", "Too many responses are under way in the background.", 5);
    }
    this.live.set(id, run);
    const begun = begin();
    run.done = begun.then(() => work().catch(failed), () => {}).finally(() => {
      this.live.delete(id);
      run.log?.end();
    });
    await begun;
  }

  /** Ends every run; each keeps that it failed. */
  async close(): Promise<void> {
    this.closed = true;
    const all = [...this.live.values()];
    for (const run of all) run.abort.abort();
    await Promise.all(all.map((run) => run.done));
  }
}

/** Asks again while the backend has no place for it: the caller of a background run is not kept waiting. */
export async function patiently<T>(attempt: () => Promise<T>, begun: () => boolean, signal: AbortSignal): Promise<T> {
  const end = Date.now() + MAX_QUEUED_MS;
  for (;;) {
    try {
      return await attempt();
    } catch (err) {
      const wait = err instanceof HttpError && err.status === 429 ? (err.retryAfter ?? 5) * 1000 : Infinity;
      if (begun() || Date.now() + wait > end) throw err;
      await sleep(wait, undefined, { signal });
    }
  }
}

/** A reader that takes nothing for a while is cut off: the events would stay in memory for it. */
const drained = (raw: ServerResponse, patience: number) =>
  new Promise<void>((resolve) => {
    const late = setTimeout(() => raw.destroy(), patience);
    const go = () => {
      clearTimeout(late);
      raw.off("drain", go);
      raw.off("close", go);
      resolve();
    };
    raw.on("drain", go);
    raw.on("close", go);
  });

/** Sends the events from number `from` on, and the new ones as they come, until the last one or until the reader leaves. */
export async function follow(log: Log, from: number, reply: FastifyReply, events: Events, patience = DRAIN_MS): Promise<void> {
  const { raw } = reply;
  raw.once("close", () => log.wake());
  for (let next = from; !raw.destroyed; ) {
    if (next < log.lines.length) {
      const line = log.lines[next++];
      events.send(line, /^\{"type":"([^"]+)"/.exec(line)![1]);
      if (raw.writableNeedDrain) await drained(raw, patience);
    } else if (log.ended) break;
    else await log.changed();
  }
  events.end();
}
