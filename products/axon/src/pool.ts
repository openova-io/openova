// Several subscription logins behind one Axon, and the rule that picks one for each new run.
// A login is either owned (Axon refreshes it and writes it back to OpenBao: credential.ts)
// or followed (another party renews it, for example the account store of a lab host;
// Axon only reads its file and never refreshes it, so the two never race on a refresh token).
// The pool reads each login's own usage meter, and a new run goes to a login picked by the
// strategy: least-utilized, fill-first or round-robin. Nothing here logs any part of a token.
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import type { Credential, CredentialReport, Timers } from "./credential.js";
import { DOCUMENT_KEY } from "./credential.js";
import { HttpError } from "./turns.js";

export const STRATEGIES = ["least-utilized", "fill-first", "round-robin"] as const;
export type Strategy = (typeof STRATEGIES)[number];

/** The usage meter of one login: utilization of the five-hour and the seven-day windows. */
export const USAGE_URL = "https://api.anthropic.com/api/oauth/usage";
const USAGE_BETA = "oauth-2025-04-20";
const REQUEST_TIMEOUT_MS = 20000;
/** A login that hit the rate limit without a known reset time rests this long. */
export const COOL_MS = 60000;

/** One login as the pool sees it. */
export interface Login {
  readonly name: string;
  /** The access token, or undefined when the login has no valid one now. */
  token(): string | undefined;
  state(): CredentialReport;
  /** The provider's account identifier, when the document carries one. */
  account(): string | undefined;
}

/** A login Axon owns: the credential owner of credential.ts. */
export class OwnedLogin implements Login {
  constructor(
    readonly name: string,
    private credential: Pick<Credential, "accessToken" | "state">,
  ) {}
  token(): string | undefined {
    try {
      return this.credential.accessToken();
    } catch {
      return undefined;
    }
  }
  state(): CredentialReport {
    return this.credential.state();
  }
  account(): string | undefined {
    return undefined;
  }
}

interface OAuthDoc { accessToken: string; expiresAt: number; accountUuid?: string }

/** The OAuth object of a document, or undefined; a parse error is never logged (it quotes the text). */
function oauthOf(text: string | undefined): OAuthDoc | undefined {
  if (text === undefined) return undefined;
  try {
    const o = (JSON.parse(text) as Record<string, Record<string, unknown>> | null)?.[DOCUMENT_KEY];
    if (typeof o?.accessToken !== "string" || o.accessToken === "" || !Number.isInteger(o.expiresAt)) return undefined;
    return { accessToken: o.accessToken, expiresAt: o.expiresAt as number, accountUuid: typeof o.accountUuid === "string" ? o.accountUuid : undefined };
  } catch {
    return undefined;
  }
}

export interface FileSystem {
  /** The text of a file, or undefined when it cannot be read. */
  read(path: string): string | undefined;
  /** A value that changes when the file changes, or undefined when it does not exist. */
  version(path: string): string | undefined;
  /** The folders in a folder. */
  folders(path: string): string[];
}

export const realFiles: FileSystem = {
  read(path) {
    try {
      return readFileSync(path, "utf-8");
    } catch {
      return undefined;
    }
  },
  version(path) {
    try {
      const s = statSync(path);
      return `${s.mtimeMs}:${s.size}`;
    } catch {
      return undefined;
    }
  },
  folders(path) {
    try {
      return readdirSync(path, { withFileTypes: true }).filter((d) => d.isDirectory()).map((d) => d.name).sort();
    } catch {
      return [];
    }
  },
};

/**
 * A login another party renews. It reads its files when they change and uses the newest
 * document of its own account among them: the account store keeps one copy, and the live
 * sign-in of the host may hold a fresher one of the same account. It never refreshes.
 */
export class FollowedLogin implements Login {
  private cache = new Map<string, { version: string; doc: OAuthDoc | undefined }>();

  constructor(
    readonly name: string,
    private files: string[],
    private accountUuid: string | undefined,
    private fs: FileSystem = realFiles,
    private now: () => number = Date.now,
  ) {}

  private doc(path: string): OAuthDoc | undefined {
    const version = this.fs.version(path);
    if (version === undefined) return undefined;
    const hit = this.cache.get(path);
    if (hit && hit.version === version) return hit.doc;
    const doc = oauthOf(this.fs.read(path));
    this.cache.set(path, { version, doc });
    return doc;
  }

  /** The newest document of this login's account. */
  private current(): OAuthDoc | undefined {
    let best: OAuthDoc | undefined;
    for (const f of this.files) {
      const d = this.doc(f);
      if (!d || (this.accountUuid && d.accountUuid && d.accountUuid !== this.accountUuid)) continue;
      if (this.accountUuid && !d.accountUuid && f !== this.files[0]) continue;
      if (!best || d.expiresAt > best.expiresAt) best = d;
    }
    return best;
  }

  token(): string | undefined {
    const d = this.current();
    return d && this.now() < d.expiresAt ? d.accessToken : undefined;
  }

  state(): CredentialReport {
    const d = this.current();
    if (!d) return { state: "absent" };
    return { state: this.now() < d.expiresAt ? "valid" : "expired", expiresAt: new Date(d.expiresAt).toISOString() };
  }

  account(): string | undefined {
    return this.accountUuid;
  }
}

/**
 * The followed logins of an account store: one per folder holding a `.credentials.json`,
 * one per account (a second folder of the same account joins the first), plus the extra
 * files (such as the host's live sign-in), which join whichever account they hold.
 */
export function followedLogins(dir: string, extra: string[] = [], exclude: string[] = [], fs: FileSystem = realFiles, now: () => number = Date.now): FollowedLogin[] {
  const byAccount = new Map<string, { name: string; uuid?: string; files: string[] }>();
  for (const folder of fs.folders(dir)) {
    if (exclude.includes(folder)) continue;
    const file = join(dir, folder, ".credentials.json");
    const doc = oauthOf(fs.read(file));
    if (!doc) continue;
    const key = doc.accountUuid ?? `folder:${folder}`;
    const group = byAccount.get(key);
    if (group) group.files.push(file);
    else byAccount.set(key, { name: folder, uuid: doc.accountUuid, files: [file] });
  }
  // an extra file joins an account only through its identifier, so it needs one
  return [...byAccount.values()].map((g) => new FollowedLogin(g.name, g.uuid ? [...g.files, ...extra] : g.files, g.uuid, fs, now));
}

/** What the meter last said about one login. */
export interface Meter { fiveHour?: number; week?: number; fiveHourResetsAt?: number; weekResetsAt?: number; readAt?: number; error?: string }

export interface LoginReport {
  name: string;
  account?: string;
  credential: CredentialReport;
  usable: boolean;
  /** Why the login is passed over, when it is. */
  reason?: string;
  fiveHour?: number;
  week?: number;
  fiveHourResetsAt?: string;
  weekResetsAt?: string;
  meterReadAt?: string;
  meterError?: string;
  coolingUntil?: string;
  runs: number;
  rateLimited: number;
}

export interface PoolReport { strategy: Strategy; order: string[]; capFiveHour: number; capWeek: number; logins: LoginReport[] }

export interface PoolOptions {
  strategy: Strategy;
  /** The fill-first order (and the tie order of every strategy); names left out follow by name. */
  order?: string[];
  /** A login at or above either cap (percent) gets no new run. */
  capFiveHour: number;
  capWeek: number;
  usagePollMs: number;
  fetch?: typeof fetch;
  now?: () => number;
  timers?: Timers;
  log?: (line: string) => void;
}

interface Slot { login: Login; meter: Meter; coolingUntil: number; rejectedToken?: string; runs: number; rateLimited: number }

const iso = (ms: number | undefined) => (ms === undefined ? undefined : new Date(ms).toISOString());

const realTimers: Timers = {
  set: (fn, ms) => setTimeout(fn, ms).unref(),
  clear: (handle) => clearTimeout(handle as ReturnType<typeof setTimeout>),
};

export class Pool {
  private slots: Slot[];
  private strategy: Strategy;
  private cursor = -1;
  private timer: unknown;
  private stopped = false;
  private o: Required<Omit<PoolOptions, "order">>;

  constructor(logins: Login[], options: PoolOptions) {
    if (logins.length === 0) throw new Error("the pool needs at least one login");
    const order = options.order ?? [];
    const rank = (n: string) => (order.includes(n) ? order.indexOf(n) : order.length);
    const sorted = [...logins].sort((a, b) => rank(a.name) - rank(b.name) || a.name.localeCompare(b.name));
    this.slots = sorted.map((login) => ({ login, meter: {}, coolingUntil: 0, runs: 0, rateLimited: 0 }));
    this.strategy = options.strategy;
    this.o = { fetch, now: Date.now, timers: realTimers, log: () => {}, ...options };
  }

  get size(): number {
    return this.slots.length;
  }

  setStrategy(strategy: string): Strategy {
    if (!(STRATEGIES as readonly string[]).includes(strategy)) {
      throw new HttpError(400, "invalid_request", `strategy must be one of ${STRATEGIES.join(", ")}`);
    }
    this.strategy = strategy as Strategy;
    this.o.log(`strategy is now ${strategy}`);
    return this.strategy;
  }

  /** Why a login gets no new run now, or undefined when it can take one. */
  private blocked(s: Slot): string | undefined {
    const token = s.login.token();
    if (token === undefined) return `credential ${s.login.state().state}`;
    if (token === s.rejectedToken) return "credential rejected";
    if (this.o.now() < s.coolingUntil) return "rate limited";
    if ((s.meter.fiveHour ?? 0) >= this.o.capFiveHour) return `five-hour window at ${s.meter.fiveHour}%`;
    if ((s.meter.week ?? 0) >= this.o.capWeek) return `week at ${s.meter.week}%`;
    return undefined;
  }

  /** How full a login is, 0..1 and more: the fuller of its two windows, each against its cap. */
  private pressure(s: Slot): number {
    return Math.max((s.meter.fiveHour ?? 0) / this.o.capFiveHour, (s.meter.week ?? 0) / this.o.capWeek);
  }

  /** Fails fast when no login has a valid credential (503), before a request takes a slot. */
  check(): void {
    if (!this.slots.some((s) => s.login.token() !== undefined && s.login.token() !== s.rejectedToken)) {
      throw new HttpError(503, "simulation_credential_invalid", "no login of the pool has a valid credential");
    }
  }

  /** The login for one new run and its access token. */
  acquire(): { name: string; token: string } {
    this.check();
    const open = this.slots.map((s, i) => ({ s, i })).filter(({ s }) => this.blocked(s) === undefined);
    if (open.length === 0) {
      const now = this.o.now();
      const waits = this.slots.map((s) => {
        const resets = [s.coolingUntil, (s.meter.fiveHour ?? 0) >= this.o.capFiveHour ? s.meter.fiveHourResetsAt : 0, (s.meter.week ?? 0) >= this.o.capWeek ? s.meter.weekResetsAt : 0];
        return Math.max(...resets.map((r) => r ?? 0)) - now;
      }).filter((ms) => ms > 0);
      const retry = waits.length ? Math.max(5, Math.ceil(Math.min(...waits) / 1000)) : 60;
      throw new HttpError(429, "rate_limit_exceeded", "every login of the pool is at its limit", retry);
    }
    let pick: { s: Slot; i: number };
    if (this.strategy === "fill-first") {
      pick = open[0];
    } else if (this.strategy === "round-robin") {
      pick = open.find(({ i }) => i > this.cursor) ?? open[0];
    } else {
      // least-utilized: the lowest pressure; between equals, fewer runs since the meter was read, then the order
      pick = open.reduce((a, b) => {
        const d = this.pressure(b.s) - this.pressure(a.s);
        return d < 0 || (d === 0 && b.s.runs < a.s.runs) ? b : a;
      });
    }
    this.cursor = pick.i;
    pick.s.runs++;
    return { name: pick.s.login.name, token: pick.s.login.token() as string };
  }

  /** A run of a login ended with an upstream error: 429 rests the login, 401 sets its token aside. */
  failed(name: string, token: string, status?: number): void {
    const s = this.slots.find((x) => x.login.name === name);
    if (!s) return;
    if (status === 401) {
      s.rejectedToken = token;
      this.o.log(`login ${name}: the provider rejected its credential; passed over until its credential changes`);
    } else if (status === 429) {
      s.rateLimited++;
      s.coolingUntil = this.o.now() + COOL_MS;
      this.o.log(`login ${name}: rate limited; rests for ${COOL_MS / 1000} s, then its meter decides`);
      // the meter is read again at once: a window at its cap keeps the login out until that window resets
      void this.read(s);
    }
  }

  /** Reads one login's meter. A login without a valid token is not read. */
  private async read(s: Slot): Promise<void> {
    const token = s.login.token();
    if (token === undefined || token === s.rejectedToken) return;
    try {
      const res = await this.o.fetch(USAGE_URL, {
        headers: { authorization: `Bearer ${token}`, "anthropic-beta": USAGE_BETA },
        signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
      });
      if (!res.ok) {
        s.meter = { ...s.meter, error: `HTTP ${res.status}` };
        return;
      }
      const body = (await res.json().catch(() => ({}))) as Record<string, { utilization?: unknown; resets_at?: unknown } | null>;
      const pct = (w: { utilization?: unknown } | null | undefined) => (typeof w?.utilization === "number" ? w.utilization : undefined);
      const at = (w: { resets_at?: unknown } | null | undefined) => (typeof w?.resets_at === "string" && !Number.isNaN(Date.parse(w.resets_at)) ? Date.parse(w.resets_at) : undefined);
      const before = `${s.meter.fiveHour}/${s.meter.week}`;
      s.meter = { fiveHour: pct(body.five_hour), week: pct(body.seven_day), fiveHourResetsAt: at(body.five_hour), weekResetsAt: at(body.seven_day), readAt: this.o.now() };
      s.runs = 0;
      if (before !== `${s.meter.fiveHour}/${s.meter.week}`) {
        this.o.log(`login ${s.login.name}: five-hour ${s.meter.fiveHour ?? "-"}%, week ${s.meter.week ?? "-"}%`);
      }
    } catch {
      s.meter = { ...s.meter, error: "the meter was not reached" };
    }
  }

  /** Reads every meter now. */
  async poll(): Promise<void> {
    await Promise.all(this.slots.map((s) => this.read(s)));
  }

  /** Reads the meters at once, then every usagePollMs. */
  async start(): Promise<void> {
    if (this.stopped) return;
    await this.poll();
    const again = () => {
      if (this.stopped) return;
      this.timer = this.o.timers.set(() => void this.poll().finally(again), this.o.usagePollMs);
    };
    again();
  }

  stop(): void {
    this.stopped = true;
    if (this.timer !== undefined) this.o.timers.clear(this.timer);
  }

  report(): PoolReport {
    return {
      strategy: this.strategy,
      order: this.slots.map((s) => s.login.name),
      capFiveHour: this.o.capFiveHour,
      capWeek: this.o.capWeek,
      logins: this.slots.map((s) => {
        const reason = this.blocked(s);
        return {
          name: s.login.name,
          account: s.login.account()?.slice(0, 8),
          credential: s.login.state(),
          usable: reason === undefined,
          ...(reason ? { reason } : {}),
          fiveHour: s.meter.fiveHour,
          week: s.meter.week,
          fiveHourResetsAt: iso(s.meter.fiveHourResetsAt),
          weekResetsAt: iso(s.meter.weekResetsAt),
          meterReadAt: iso(s.meter.readAt),
          ...(s.meter.error ? { meterError: s.meter.error } : {}),
          ...(s.coolingUntil > this.o.now() ? { coolingUntil: iso(s.coolingUntil) } : {}),
          runs: s.runs,
          rateLimited: s.rateLimited,
        };
      }),
    };
  }

  /** The credential object of GET /stats: valid while any login is valid, else the first login's state. */
  credentialSummary(): CredentialReport {
    const valid = this.slots.find((s) => s.login.state().state === "valid");
    return valid ? valid.login.state() : this.slots[0].login.state();
  }
}
