// Several subscription logins behind one Axon, and the rule that picks one for each new run.
// A login is either owned (Axon refreshes it and writes it back to OpenBao: credential.ts)
// or followed (another party renews it, for example the account store of a lab host;
// Axon only reads its file and never refreshes it, so the two never race on a refresh token).
// The pool reads each login's own usage meter, and a new run goes to the login that holds the
// conversation's cache, else to one picked by the strategy: least-utilized, fill-first or
// round-robin. Nothing here logs any part of a token.
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import type { Credential, CredentialReport, Timers } from "./credential.js";
import { DOCUMENT_KEY, USAGE_URL } from "./credential.js";
import { HttpError, type Given, type KeyPlace, type LimitInfo, type Logins, type Why } from "./core.js";

export const STRATEGIES = ["least-utilized", "fill-first", "round-robin"] as const;
export type Strategy = (typeof STRATEGIES)[number];

const USAGE_BETA = "oauth-2025-04-20";
const REQUEST_TIMEOUT_MS = 20000;
/** A login that hit the rate limit without a known reset time rests this long. */
export const COOL_MS = 60000;
/** A key's limits are per minute and fill up all the time, so it rests for a shorter while. */
export const KEY_COOL_MS = 10000;
/** A key whose account has nothing left to spend is tried again this often: its owner may raise the limit any time, and a refusal costs nothing. */
export const KEY_SPENT_MS = 600000;
/** A login refused with 403 is tried again after this long: unlike a 401, a new token may not be what it needs. */
export const FORBIDDEN_MS = 300000;
/** A token this close to its end gets no new run while another login can take it. */
export const EXPIRY_MARGIN_MS = 60000;
/** Two logins this close in pressure (2 points) count as equal; the runs in flight then decide. */
const LEVEL = 0.02;
/** What a run is taken to add to the pressure until the meter is read again (0.3 points): a guess that only has to spread the runs of one interval. */
const RUN_COST = 0.003;
/** A login keeps its conversations until it has this many more runs in flight than the least busy usable one. */
export const STICKY_RUNS = 3;
/** Runs since the meter was read that a login may be ahead of the others for a shared beginning. */
const LOOSE_RUNS = 8;
/** The usage endpoint refused a read with 429: the first pause without its own word, doubled up to the last. */
const METER_PAUSE_MS = 300000;
const METER_PAUSE_MAX_MS = 3600000;
const WINDOW_MS = { five_hour: 5 * 3600000, seven_day: 7 * 86400000 };

/** One login as the pool sees it. */
export interface Login {
  readonly name: string;
  /** The access token, or undefined when the login has no valid one now. */
  token(): string | undefined;
  state(): CredentialReport;
  /** The provider's account identifier, when the document carries one. */
  account(): string | undefined;
  /**
   * Set when the login is a key and not a sign-in: where the key is used. Each of its runs is paid
   * for, and it has no windows and no meter, so it takes a run only when no sign-in can.
   */
  readonly key?: KeyPlace;
  /** When the provider last accepted a key that is tried apart from the runs. */
  acceptedAt?(): number | undefined;
  /** The provider refused a run of this key: it is to be tried again apart from the runs. */
  doubt?(key: string): void;
}

/** A login Axon owns: the credential owner of credential.ts. */
export class OwnedLogin implements Login {
  constructor(
    readonly name: string,
    private credential: Pick<Credential, "accessToken" | "state"> & Partial<Pick<Credential, "key" | "acceptedAt" | "doubt">>,
  ) {}
  get key(): KeyPlace | undefined {
    return this.credential.key;
  }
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
  acceptedAt(): number | undefined {
    return this.credential.acceptedAt?.();
  }
  doubt(key: string): void {
    this.credential.doubt?.(key);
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
  /** Where the login's key is used, when it is a key. */
  key?: KeyPlace["platform"];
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
  /** Model families whose own weekly limit is used up, and until when. */
  families?: Record<string, string>;
  /** Runs going on now. */
  inflight: number;
  /** Runs since the last poll that read the meter, those going on then included. */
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
  /** The logins as they are now (followed folders), asked before every poll: an added login joins, a removed one leaves. */
  source?: () => Login[];
  fetch?: typeof fetch;
  now?: () => number;
  timers?: Timers;
  log?: (line: string) => void;
}

interface Slot {
  login: Login;
  /** Whether what is known below is of a key; a key can take the place of a sign-in, and the other way round. */
  keyed: boolean;
  /** Names the login had before; a run that started under one is still released. */
  aliases: Set<string>;
  meter: Meter;
  coolingUntil: number;
  /** The window that caused the rest, when the provider dated it, and when it said so. */
  dated?: { window: LimitInfo["window"]; at: number };
  /** Model families at their own weekly limit. */
  families: Map<string, { until: number; at: number }>;
  rejected?: { token: string; until: number };
  /** The key that rests or was refused, and since when. */
  restOf?: { key: string; at: number };
  inflight: number;
  runs: number;
  /** The place of its last run among all runs of the pool. */
  lastRun: number;
  rateLimited: number;
  /** Rescans in a row that did not show the login. */
  missed: number;
  /** The usage endpoint is not asked before this time. */
  meterPausedUntil: number;
  meterRefusals: number;
  reading?: Promise<void>;
}

/** What is known of a login's limits, when nothing is. */
const unknown = () => ({ meter: {}, coolingUntil: 0, dated: undefined, families: new Map(), rejected: undefined, restOf: undefined, meterPausedUntil: 0, meterRefusals: 0 });

const newSlot = (login: Login): Slot => ({ login, keyed: login.key !== undefined, aliases: new Set(), ...unknown(), inflight: 0, runs: 0, lastRun: 0, rateLimited: 0, missed: 0 });

const iso = (ms: number | undefined) => (ms === undefined ? undefined : new Date(ms).toISOString());

const realTimers: Timers = {
  set: (fn, ms) => setTimeout(fn, ms).unref(),
  clear: (handle) => clearTimeout(handle as ReturnType<typeof setTimeout>),
};

export class Pool implements Logins {
  /** In the pool's order. */
  private slots: Slot[] = [];
  private strategy: Strategy;
  /** The last login round-robin gave. */
  private last: Slot | undefined;
  private runCount = 0;
  /** The logins of the runs going on, by the name each run was given: the name may move to another account meanwhile. */
  private running = new Map<string, Slot[]>();
  private timer: unknown;
  private stopped = false;
  private o: Required<Omit<PoolOptions, "source">> & Pick<PoolOptions, "source">;

  constructor(logins: Login[], options: PoolOptions) {
    if (logins.length === 0 && !options.source) throw new Error("the pool needs at least one login");
    this.strategy = options.strategy;
    this.o = { fetch, now: Date.now, timers: realTimers, log: () => {}, ...options, order: options.order ?? [] };
    this.slots = this.sorted(logins.map(newSlot));
  }

  private sorted(slots: Slot[]): Slot[] {
    const order = this.o.order;
    const rank = (n: string) => (order.includes(n) ? order.indexOf(n) : order.length);
    return slots.sort((a, b) => rank(a.login.name) - rank(b.login.name) || a.login.name.localeCompare(b.login.name));
  }

  /**
   * Takes over the logins the source shows now. A login keeps its meter, rest and runs through a
   * rescan, by account first and then by name. One that is gone leaves at the second rescan without it and
   * once its runs have ended: a file seen in the middle of a write is no removal.
   */
  private rescan(): void {
    if (!this.o.source) return;
    let found: Login[];
    try {
      found = this.o.source();
    } catch {
      return this.o.log("the logins could not be listed: the known ones stay");
    }
    const free = new Set(this.slots);
    const pairs = new Map<Login, Slot>();
    const match = (same: (l: Login, s: Slot) => boolean) => {
      for (const l of found) {
        if (pairs.has(l)) continue;
        const slot = [...free].find((s) => same(l, s));
        if (!slot) continue;
        free.delete(slot);
        pairs.set(l, slot);
      }
    };
    match((l, s) => l.account() !== undefined && l.account() === s.login.account());
    match((l, s) => l.name === s.login.name);
    const kept: Slot[] = [];
    for (const l of found) {
      const s = pairs.get(l);
      if (!s) {
        this.o.log(`login ${l.name} joined the pool`);
        kept.push(newSlot(l));
        continue;
      }
      // the same folder now holds another account: what is known is of the old one
      if (s.login.account() !== l.account()) Object.assign(s, unknown());
      if (s.login.name !== l.name) s.aliases.add(s.login.name);
      s.login = l;
      s.missed = 0;
      kept.push(s);
    }
    for (const s of free) {
      if (++s.missed < 2 || s.inflight > 0) kept.push(s);
      else this.o.log(`login ${s.login.name} left the pool`);
    }
    this.slots = this.sorted(kept);
  }

  private find(name: string): Slot | undefined {
    return this.slots.find((s) => s.login.name === name) ?? this.slots.find((s) => s.aliases.has(name));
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

  /**
   * A login's token now. What a key rests for ends with that key, and when the provider has accepted it since;
   * the windows of a sign-in end with it when a key takes its place.
   */
  private tokenOf(s: Slot): string | undefined {
    const keyed = s.login.key !== undefined;
    if (keyed !== s.keyed) Object.assign(s, unknown(), { keyed });
    const token = s.login.token();
    if (s.restOf && token !== undefined && (token !== s.restOf.key || (s.login.acceptedAt?.() ?? 0) > s.restOf.at)) Object.assign(s, { coolingUntil: 0, rejected: undefined, restOf: undefined });
    return token;
  }

  private rejected(s: Slot, token: string): boolean {
    return s.rejected?.token === token && this.o.now() < s.rejected.until;
  }

  /** A login's state. Nobody but the provider can say that a key has failed, so a refused one is rejected. */
  private stateOf(s: Slot): CredentialReport {
    const token = s.login.key && this.tokenOf(s);
    return token !== undefined && this.rejected(s, token) ? { state: "rejected" } : s.login.state();
  }

  /** The two windows as they stand now: one whose reset has passed since it was read is empty again. */
  private windows(s: Slot): { five: number | undefined; week: number | undefined } {
    const now = this.o.now();
    const m = s.meter;
    const live = (value: number | undefined, resetsAt: number | undefined) => (value !== undefined && resetsAt !== undefined && now >= resetsAt ? 0 : value);
    return { five: live(m.fiveHour, m.fiveHourResetsAt), week: live(m.week, m.weekResetsAt) };
  }

  /** The end of the rest of a model's family on a login; 0 when there is none. */
  private familyRest(s: Slot, model: string | undefined): number {
    if (model === undefined) return 0;
    return Math.max(0, ...[...s.families].filter(([f, r]) => model.includes(f) && r.until > this.o.now()).map(([, r]) => r.until));
  }

  /** Why a login gets no new run (of a model) now, or undefined when it can take one. */
  private blocked(s: Slot, token: string | undefined, model?: string): string | undefined {
    if (token === undefined) return `credential ${s.login.state().state}`;
    if (this.rejected(s, token)) return "credential rejected";
    if (this.o.now() < s.coolingUntil || this.familyRest(s, model) > 0) return "rate limited";
    const { five, week } = this.windows(s);
    if ((five ?? 0) >= this.o.capFiveHour) return `five-hour window at ${five}%`;
    if ((week ?? 0) >= this.o.capWeek) return `week at ${week}%`;
    return undefined;
  }

  /** How full a login is, 0..1 and more: the fuller of its two windows, each against its cap. */
  private pressure(s: Slot): number {
    const { five, week } = this.windows(s);
    return Math.max((five ?? 0) / this.o.capFiveHour, (week ?? 0) / this.o.capWeek);
  }

  /**
   * The pressure with what was started since the meter was read, or undefined when the meter says
   * nothing about now: it was never read, or its window has ended and it can no longer be read.
   */
  private load(s: Slot): number | undefined {
    const { five, week } = this.windows(s);
    const ended = this.o.now() >= (s.meter.fiveHourResetsAt ?? Infinity);
    if ((five === undefined && week === undefined) || (ended && s.meter.error)) return undefined;
    return this.pressure(s) + (ended ? s.inflight : s.runs) * RUN_COST;
  }

  private expiresSoon(s: Slot): boolean {
    const at = Date.parse(s.login.state().expiresAt ?? "");
    return at - this.o.now() < EXPIRY_MARGIN_MS; // false for NaN: no known end
  }

  /** Fails fast when no login has a valid credential (503), before a request takes a slot. */
  check(): void {
    const valid = (s: Slot) => {
      const token = this.tokenOf(s);
      return token !== undefined && !this.rejected(s, token);
    };
    if (!this.slots.some(valid)) throw new HttpError(503, "simulation_credential_invalid", "no login of the pool has a valid credential");
  }

  /** Seconds until the first login that rests can take a run again; undefined when none does. */
  private retryAfter(model: string | undefined): number | undefined {
    const now = this.o.now();
    const waits = this.slots.flatMap((s) => {
      const token = this.tokenOf(s);
      const refused = token !== undefined && this.rejected(s, token) ? s.rejected!.until : 0;
      if (token === undefined || refused === Infinity) return [];
      const { five, week } = this.windows(s);
      const ends = [refused, s.coolingUntil, this.familyRest(s, model), (five ?? 0) >= this.o.capFiveHour ? s.meter.fiveHourResetsAt : 0, (week ?? 0) >= this.o.capWeek ? s.meter.weekResetsAt : 0];
      const wait = Math.max(...ends.map((e) => e ?? now + COOL_MS)) - now;
      return wait > 0 ? [wait] : [];
    });
    return waits.length ? Math.max(5, Math.ceil(Math.min(...waits) / 1000)) : undefined;
  }

  /**
   * The login for one new run and its access token; release() ends the run. A usable `prefer` is
   * taken whatever the strategy says, for its cached conversation costs less than a level pool gains;
   * but no further than STICKY_RUNS, or a busy conversation would hold a single login.
   * A `loose` one is a hint of many conversations: it holds only where the strategy is to level the
   * load, and while its login is level with the others. LOOSE_RUNS bounds it where meters are not known.
   */
  acquire(o: { prefer?: string; loose?: boolean; exclude?: ReadonlySet<string>; model?: string; keysOnly?: boolean } = {}): Given {
    this.check();
    const tried = new Set([...(o.exclude ?? [])].map((n) => this.find(n)));
    // each token is read once: its file may change between two looks
    const tokens = new Map<Slot, string>();
    let open = this.slots.filter((s) => {
      const token = this.tokenOf(s);
      if (token === undefined || tried.has(s) || (o.keysOnly && !s.login.key) || this.blocked(s, token, o.model) !== undefined) return false;
      return tokens.set(s, token);
    });
    if (open.length === 0) throw new HttpError(429, "rate_limit_exceeded", "every login of the pool is at its limit", this.retryAfter(o.model) ?? (tried.size > 0 ? undefined : COOL_MS / 1000));
    const signedIn = open.filter((s) => !s.login.key);
    if (signedIn.length > 0) open = signedIn;
    const lasting = open.filter((s) => !this.expiresSoon(s));
    if (lasting.length > 0) open = lasting;
    const home = o.prefer === undefined ? undefined : this.find(o.prefer);
    const lead = home && open.includes(home) ? home.inflight - Math.min(...open.map((s) => s.inflight)) : Infinity;
    const level = o.loose ? this.level(open) : [];
    const keep = home && (o.loose
      ? this.strategy === "least-utilized" && lead < 1 && level.includes(home) && home.runs - Math.min(...level.map((s) => s.runs)) < LOOSE_RUNS
      : lead < STICKY_RUNS);
    const pick = keep ? home : this.choose(open);
    pick.inflight++;
    pick.runs++;
    pick.lastRun = ++this.runCount;
    const name = pick.login.name;
    this.running.set(name, [...(this.running.get(name) ?? []), pick]);
    const { key } = pick.login;
    return { name, token: tokens.get(pick)!, ...(key ? { key } : {}) };
  }

  private choose(open: Slot[]): Slot {
    if (this.strategy === "fill-first") return open[0];
    if (this.strategy === "round-robin") {
      // a login taken for its cache does not move the turn
      const at = this.last ? this.slots.indexOf(this.last) : -1;
      this.last = open.find((s) => this.slots.indexOf(s) > at) ?? open[0];
      return this.last;
    }
    // least-utilized: the fewest runs in flight, then the longest without a run
    return this.level(open).reduce((a, b) => ((b.inflight - a.inflight || b.lastRun - a.lastRun) < 0 ? b : a));
  }

  /** Those level with the lowest load. A login whose meter is not known counts as the mean of the others, not as empty. */
  private level(open: Slot[]): Slot[] {
    const known = open.flatMap((s) => this.load(s) ?? []);
    const mean = known.length ? known.reduce((a, b) => a + b, 0) / known.length : 0;
    const loads = new Map(open.map((s) => [s, this.load(s) ?? mean + s.inflight * RUN_COST]));
    const lowest = Math.min(...loads.values());
    return open.filter((s) => loads.get(s)! <= lowest + LEVEL);
  }

  release(name: string): void {
    const runs = this.running.get(name);
    const s = runs?.shift();
    if (s) s.inflight--;
    if (runs?.length === 0) this.running.delete(name);
  }

  /** The login a run was given under a name. */
  private ran(name: string): Slot | undefined {
    return this.running.get(name)?.[0] ?? this.find(name);
  }

  /** A run of a login ended with an upstream error: 429 rests the login, 401 and 403 set its token aside. */
  failed(name: string, token: string, status?: number, model?: string, why: Why = {}): void {
    const s = this.slots.find((x) => x.login.token() === token) ?? this.ran(name);
    if (!s) return;
    // a run of a key that was replaced meanwhile says nothing about the new one
    if (s.login.key && s.login.token() !== token) return;
    const now = this.o.now();
    if (s.login.key && !why.doubtful && (status === 401 || status === 403 || status === 429)) {
      s.restOf = { key: token, at: now };
      if (status !== 429 || why.spentUntil !== undefined) s.login.doubt?.(token);
    }
    if (status === 401 || status === 403) {
      const said = why.said ? ` (${JSON.stringify(why.said.slice(0, 300))})` : "";
      if (why.doubtful) return this.o.log(`login ${name}: the provider refused a request with ${status}${said}; the login goes on`);
      // a key may be good again (an account that is topped up, a right that is given back), so it is tried again
      const rest = status === 403 || s.login.key ? FORBIDDEN_MS : Infinity;
      s.rejected = { token, until: now + rest };
      this.o.log(`login ${name}: the provider ${status === 401 ? "rejected its credential" : "refused it"}${said}; passed over ${rest === Infinity ? "until its credential changes" : `for ${rest / 1000} s`}`);
    } else if (status === 429) {
      s.rateLimited++;
      // the family's limit was the reason (observe): other models go on
      if (this.familyRest(s, model) > 0) return;
      if (s.login.key) {
        const spent = why.spentUntil;
        s.coolingUntil = Math.max(s.coolingUntil, Math.min(Math.max(spent ?? 0, now + KEY_COOL_MS), now + KEY_SPENT_MS));
        const until = spent === undefined || spent === Infinity ? "" : ` until ${iso(spent)}`;
        return this.o.log(`login ${name}: ${spent === undefined ? "rate limited" : `its account has nothing left to spend${until}`}; the key is tried again at ${iso(s.coolingUntil)}`);
      }
      // a rest the provider dated itself (observe) stands
      if (s.coolingUntil <= now) Object.assign(s, { coolingUntil: now + COOL_MS, dated: undefined });
      this.o.log(`login ${name}: rate limited; rests until ${iso(s.coolingUntil)}, then its meter decides`);
      // the meter is read again at once: a window at its cap keeps the login out until that window resets
      void this.read(s);
    }
  }

  /**
   * The provider's own word on a window, at the end of a run: newer than any read of the meter.
   * In the kit's units: utilization as a fraction (1 = full), resetsAt in seconds; milliseconds are taken too.
   */
  observe(name: string, info: LimitInfo): void {
    const s = this.ran(name);
    // a key has no windows: this is the late word of a run of the sign-in before it
    if (!s || s.login.key) return;
    const now = this.o.now();
    const [value, reset] = info.window === "five_hour" ? (["fiveHour", "fiveHourResetsAt"] as const) : (["week", "weekResetsAt"] as const);
    let at = typeof info.resetsAt === "number" && Number.isFinite(info.resetsAt) ? (info.resetsAt < 1e11 ? info.resetsAt * 1000 : info.resetsAt) : undefined;
    // a senseless time says nothing: a reset is ahead, and no further than the window is long
    at = at !== undefined && at > now ? Math.min(at, now + WINDOW_MS[info.window]) : undefined;
    if (info.family !== undefined) {
      if (!info.rejected) return;
      s.families.set(info.family, { until: at ?? now + COOL_MS, at: now });
      return this.o.log(`login ${name}: its week for ${info.family} models is used up; they rest until ${iso(at ?? now + COOL_MS)}`);
    }
    const known = typeof info.utilization === "number" && Number.isFinite(info.utilization) && info.utilization >= 0;
    // the value before is taken as it stands now, so a passed window does not come back with the new reset time
    const { five, week } = this.windows(s);
    const before = info.window === "five_hour" ? five : week;
    s.meter = { ...s.meter, [value]: known ? Math.round((info.utilization as number) * 1000) / 10 : before, [reset]: at ?? ((s.meter[reset] ?? 0) > now ? s.meter[reset] : undefined) };
    if (!info.rejected) return;
    const until = s.meter[reset];
    const dated = until !== undefined && until > now;
    const rest = dated ? until : now + COOL_MS;
    if (rest >= s.coolingUntil) Object.assign(s, { coolingUntil: rest, dated: dated ? { window: info.window, at: now } : undefined });
    this.o.log(`login ${name}: its ${info.window === "five_hour" ? "five-hour window" : "week"} is used up; rests until ${iso(s.coolingUntil)}`);
  }

  /** Reads one login's meter; a read already going on is shared. A login without a valid token is not read. */
  private read(s: Slot): Promise<void> {
    s.reading ??= this.readNow(s).finally(() => (s.reading = undefined));
    return s.reading;
  }

  private async readNow(s: Slot): Promise<void> {
    const login = s.login;
    if (login.key) return;
    const token = login.token();
    const asked = this.o.now();
    if (token === undefined || this.rejected(s, token) || asked < s.meterPausedUntil) return;
    // whatever goes wrong, the last values stand
    const fail = (error: string) => {
      s.meter = { ...s.meter, error };
    };
    try {
      const res = await this.o.fetch(USAGE_URL, {
        headers: { authorization: `Bearer ${token}`, "anthropic-beta": USAGE_BETA },
        signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
      });
      if (res.status === 429) {
        const said = Number(res.headers.get("retry-after") ?? NaN) * 1000;
        const pause = said > 0 ? said : METER_PAUSE_MS * 2 ** s.meterRefusals++;
        s.meterPausedUntil = this.o.now() + Math.min(pause, METER_PAUSE_MAX_MS);
      }
      if (!res.ok) return fail(`HTTP ${res.status}`);
      type Window = { utilization?: unknown; resets_at?: unknown } | null | undefined;
      const body = (await res.json().catch(() => undefined)) as Record<string, Window> | null | undefined;
      if (typeof body !== "object" || body === null || !("five_hour" in body || "seven_day" in body)) return fail("the meter answered something else");
      if (s.login.account() !== login.account() || s.login.key) return; // the folder changed hands meanwhile
      const pct = (w: Window) => (typeof w?.utilization === "number" && w.utilization >= 0 ? w.utilization : undefined);
      const at = (w: Window) => (typeof w?.resets_at === "string" && !Number.isNaN(Date.parse(w.resets_at)) ? Date.parse(w.resets_at) : undefined);
      const before = `${s.meter.fiveHour}/${s.meter.week}`;
      s.meter = { fiveHour: pct(body.five_hour), week: pct(body.seven_day), fiveHourResetsAt: at(body.five_hour), weekResetsAt: at(body.seven_day), readAt: this.o.now() };
      s.meterRefusals = 0;
      // Newer than the word that caused a rest, by enough for the meter to have caught up, and below the cap: the window was reset early.
      const lifts = (at: number, used: number | undefined, cap: number) => asked - at >= COOL_MS && used !== undefined && used < cap;
      const five = s.dated?.window === "five_hour";
      if (s.dated && lifts(s.dated.at, five ? s.meter.fiveHour : s.meter.week, five ? this.o.capFiveHour : this.o.capWeek)) {
        s.coolingUntil = 0;
        s.dated = undefined;
      }
      for (const [f, rest] of s.families) if (lifts(rest.at, pct(body[`seven_day_${f}`]), this.o.capWeek)) s.families.delete(f);
      if (before !== `${s.meter.fiveHour}/${s.meter.week}`) {
        this.o.log(`login ${login.name}: five-hour ${s.meter.fiveHour ?? "-"}%, week ${s.meter.week ?? "-"}%`);
      }
    } catch {
      fail("the meter was not reached");
    }
  }

  /** Looks for added and removed logins, then reads every meter. */
  async poll(): Promise<void> {
    this.rescan();
    const from = this.o.now();
    await Promise.all(this.slots.map(async (s) => {
      await this.read(s);
      // Only here, where all are read: one login counted from anew beside the others would look the emptiest.
      if (s.login.key || (s.meter.readAt ?? -1) >= from) s.runs = s.inflight;
    }));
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
        const reason = this.blocked(s, this.tokenOf(s));
        const families = [...s.families].filter(([, r]) => r.until > this.o.now());
        const { five, week } = this.windows(s);
        return {
          name: s.login.name,
          account: s.login.account()?.slice(0, 8),
          credential: this.stateOf(s),
          ...(s.login.key ? { key: s.login.key.platform } : {}),
          usable: reason === undefined,
          ...(reason ? { reason } : {}),
          fiveHour: five,
          week,
          fiveHourResetsAt: iso(s.meter.fiveHourResetsAt),
          weekResetsAt: iso(s.meter.weekResetsAt),
          meterReadAt: iso(s.meter.readAt),
          ...(s.meter.error ? { meterError: s.meter.error } : {}),
          ...(s.coolingUntil > this.o.now() ? { coolingUntil: iso(s.coolingUntil) } : {}),
          ...(families.length ? { families: Object.fromEntries(families.map(([f, r]) => [f, iso(r.until)!])) } : {}),
          inflight: s.inflight,
          runs: s.runs,
          rateLimited: s.rateLimited,
        };
      }),
    };
  }

  /** The credential object of GET /stats: valid while any login is valid, else the first login's state. */
  credentialSummary(): CredentialReport {
    const states = this.slots.map((s) => this.stateOf(s));
    return states.find((c) => c.state === "valid") ?? states[0] ?? { state: "absent" };
  }
}
