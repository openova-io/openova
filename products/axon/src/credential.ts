// The one owner of one login's credential in the Sovereign (one instance per owned
// login). The Axon parent process reads the document at start, or as soon as there is one, refreshes it with
// one timer, writes each refreshed document back to OpenBao with check-and-set, and hands
// the access token alone to each run. Nothing here logs any part of the document.
// A document may hold a key of the provider's API instead: that one is only read, shown to the
// provider once, and replaced as soon as another document stands in its place.
import { readFileSync } from "node:fs";
import type { CredentialConfig } from "./config.js";
import { HttpError, type KeyPlace } from "./core.js";

/** The key of the provider tool's credential document; the document is stored unchanged. */
export const DOCUMENT_KEY = "claudeAiOauth";
/** The member of a document that holds a key: {"key", "platform": "anthropic" or "aws", and for aws "region" and "workspaceId"}. */
export const KEY_MEMBER = "apiKey";
/** The token endpoint and the client identifier of the provider tool (moved here, not changed). */
export const TOKEN_URL = "https://console.anthropic.com/v1/oauth/token";
const CLIENT_ID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e";
/** The usage meter of one login: utilization of the five-hour and the seven-day windows. */
export const USAGE_URL = "https://api.anthropic.com/api/oauth/usage";
/** The projected service-account token (audience openbao) of the OpenBao login. */
export const SA_TOKEN_FILE = "/var/run/secrets/openova-token/token";
/** A failed refresh is retried after these delays, then every RETRY_LAST_MS. */
export const RETRY_MS = [60000, 120000, 240000];
export const RETRY_LAST_MS = 600000;
/** A failed write-back other than check-and-set is retried this often; the new token is used meanwhile. */
export const PERSIST_RETRY_MS = 30000;
/** While there is no document, or a key, its place is looked at again this often. */
export const LOOK_MS = 30000;
/** Where a key is shown to the provider; one that it has not accepted is shown again this often. */
export const MESSAGES_URL = "https://api.anthropic.com/v1/messages";
export const RECHECK_MS = 120000;
const REQUEST_TIMEOUT_MS = 30000;
/** setTimeout fires at once beyond this delay; a longer wait is armed again when it ends. */
const MAX_TIMER_MS = 2147483647;

export type CredentialState = "absent" | "valid" | "expired" | "rejected" | "conflict";

/** The credential object of GET /stats; the times are ISO strings, "" when not yet. */
export interface CredentialReport { state: CredentialState; expiresAt?: string; lastRefreshAt?: string; lastPersistAt?: string; lastPersistError?: string }

interface OAuth { accessToken: string; refreshToken: string; expiresAt: number; [field: string]: unknown }

export interface Timers { set(fn: () => void, ms: number): unknown; clear(handle: unknown): void }

export interface CredentialOptions extends CredentialConfig {
  /** The provider's models a new key is tried with, one word each; none: a key counts as valid until a run fails. */
  models?: string[];
  saTokenFile?: string;
  fetch?: typeof fetch;
  now?: () => number;
  /** The text of a file, or undefined when it does not exist. */
  readFile?: (path: string) => string | undefined;
  timers?: Timers;
  log?: (line: string) => void;
}

function readText(path: string): string | undefined {
  try {
    return readFileSync(path, "utf-8");
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return undefined;
    throw err;
  }
}

const realTimers: Timers = {
  set: (fn, ms) => setTimeout(fn, ms).unref(),
  clear: (handle) => clearTimeout(handle as ReturnType<typeof setTimeout>),
};

/** The OAuth object of a document, or undefined when the text is not one. A parse error quotes the text: never logged. */
function oauthOf(text: string): OAuth | undefined {
  let o: Record<string, unknown> | undefined;
  try {
    o = (JSON.parse(text) as Record<string, Record<string, unknown>> | null)?.[DOCUMENT_KEY];
  } catch {
    return undefined;
  }
  // the last moment a date can name
  if (typeof o !== "object" || o === null || !Number.isInteger(o.expiresAt) || (o.expiresAt as number) > 8.64e15) return undefined;
  const set = (v: unknown) => typeof v === "string" && v !== "";
  return set(o.accessToken) && set(o.refreshToken) ? (o as OAuth) : undefined;
}

/** The key of a document, what is wrong with it, or undefined when the document holds none. The message never quotes a value. */
function keyOf(text: string): { key: string; place: KeyPlace } | { wrong: string } | undefined {
  let o: Record<string, unknown> | string | null | undefined;
  try {
    o = (JSON.parse(text) as Record<string, typeof o> | null)?.[KEY_MEMBER];
  } catch {
    return undefined;
  }
  if (o === undefined) return undefined;
  if (typeof o !== "object" || o === null) return { wrong: "it is no object with a member key" };
  const { platform = "anthropic", region, workspaceId } = o;
  const key = typeof o.key === "string" ? o.key.trim() : "";
  // it becomes a header of the request
  if (!/^[\x21-\x7e]+$/.test(key)) return { wrong: "key is missing or has a character no key has" };
  if (platform === "anthropic") return { key, place: { platform } };
  if (platform !== "aws") return { wrong: "platform is neither anthropic nor aws" };
  // the region becomes a part of the host name
  if (typeof region !== "string" || !/^[a-z]{2,}(-[a-z]+)+-[0-9]+$/.test(region)) return { wrong: "region is missing or is no region of AWS" };
  if (typeof workspaceId !== "string" || !/^[A-Za-z0-9_-]+$/.test(workspaceId)) return { wrong: "workspaceId is missing or malformed" };
  return { key, place: { platform, region, workspaceId } };
}

const iso = (ms: number | undefined) => (ms === undefined ? "" : new Date(ms).toISOString());

/** A failed request; its message names the step and the status, never a body. */
class Failed extends Error {}

export class Credential {
  private oauth: OAuth | undefined;
  /** Something stands in the document's place, whether it can be used or not. */
  stored = false;
  /** What stood there when it was last read, while it is no document. */
  private seen: string | undefined;
  /** Set when the document holds a key: nothing is refreshed or written back, and it has no known end. */
  private apiKey: { key: string; place: KeyPlace } | undefined;
  /** The provider said no to the key itself or to its account. */
  private refused = false;
  /** When the key was last shown to the provider that then said yes or no to it. */
  private checkedAt: number | undefined;
  private nextCheckAt = 0;
  /** The KV version that was last looked at in OpenBao, whether it was deleted there, and why the last look failed. */
  private looked: { version: number; gone: boolean } | undefined;
  private lookError = "";
  /** Refreshing has stopped, until a key takes the place of the sign-in. */
  private halted: "rejected" | "conflict" | undefined;
  /** The KV version last read or written; check-and-set is done on it. */
  private version: number | undefined;
  private nextRefreshAt = 0;
  /** Set while the document in use is not yet written back. */
  private nextPersistAt: number | undefined;
  private failures = 0;
  private lastRefreshAt: number | undefined;
  private lastPersistAt: number | undefined;
  private lastPersistError = "";
  private timer: unknown;
  private busy = false;
  private started = false;
  private stopped = false;
  private o: Required<CredentialOptions>;

  constructor(options: CredentialOptions) {
    this.o = { models: [], saTokenFile: SA_TOKEN_FILE, fetch, now: Date.now, readFile: readText, timers: realTimers, log: () => {}, ...options };
  }

  /** Reads the document. No file, an empty file or a malformed document: state absent. */
  load(): void {
    const { text, wrong } = this.read();
    this.take(text, wrong);
  }

  /** Puts a document in use, in place of whatever was in use before. */
  private take(text: string, wrong?: string): void {
    Object.assign(this, { apiKey: undefined, oauth: undefined, refused: false, checkedAt: undefined, nextCheckAt: 0, halted: undefined, started: false, version: undefined, nextPersistAt: undefined, failures: 0 });
    this.seen = wrong ?? text;
    this.stored = wrong !== undefined || text.trim() !== "";
    if (wrong) return this.o.log(`${this.o.file} ${wrong}: this login gets no run`);
    const found = keyOf(text);
    if (found && "wrong" in found) return this.o.log(`the ${KEY_MEMBER} at ${this.o.file} cannot be used (${found.wrong}): this login gets no run`);
    this.apiKey = found;
    if (found) return this.o.log(`a key loaded, for ${found.place.platform === "aws" ? `the provider's platform on AWS in ${found.place.region}` : "the provider's API"}`);
    this.oauth = oauthOf(text);
    if (!this.oauth) return this.o.log(`no credential document at ${this.o.file}: this login gets no run`);
    this.nextRefreshAt = this.oauth.expiresAt - this.o.refreshMarginMs;
    this.o.log(`credential loaded, valid until ${iso(this.oauth.expiresAt)}`);
  }

  /** The document's text, empty when there is no file, or why it cannot be read. */
  private read(): { text: string; wrong?: string } {
    try {
      return { text: this.o.readFile(this.o.file) ?? "" };
    } catch (err) {
      return { text: "", wrong: `cannot be read (${(err as NodeJS.ErrnoException).code})` };
    }
  }

  /** Where the key is used, when the credential is a key. */
  get key(): KeyPlace | undefined {
    return this.apiKey?.place;
  }

  state(): CredentialReport {
    if (!this.oauth) return { state: this.current(), ...(this.checkedAt === undefined ? {} : { lastRefreshAt: iso(this.checkedAt) }) };
    const { lastRefreshAt, lastPersistAt, lastPersistError } = this;
    return { state: this.current(), expiresAt: iso(this.oauth.expiresAt), lastRefreshAt: iso(lastRefreshAt), lastPersistAt: iso(lastPersistAt), lastPersistError };
  }

  /** The access token, or the key, for one run; 503 simulation_credential_invalid unless the state is valid. */
  accessToken(): string {
    const state = this.current();
    if (state !== "valid") throw new HttpError(503, "simulation_credential_invalid", `the simulation credential is ${state}`);
    return this.apiKey?.key ?? (this.oauth as OAuth).accessToken;
  }

  /**
   * Asks OpenBao first: a container that starts again finds its old mount, and a sign-in there may be spent.
   * Then it arms the one refresh timer. Without a document it waits for one, with a key for another, and
   * with a sign-in of the mount for the first answer of OpenBao: it is used meanwhile, but not refreshed.
   */
  async start(): Promise<void> {
    if (this.stopped || this.started) return;
    if (this.looked === undefined) await this.follow();
    if (this.apiKey) await this.check(this.apiKey);
    if (!this.oauth || this.looked === undefined) return this.look();
    this.started = true;
    this.version = this.looked.version;
    this.arm();
  }

  /** Loads the document once something else stands in its place, so that storing a login needs no restart. */
  private look(): void {
    this.disarm();
    if (this.stopped) return;
    this.timer = this.o.timers.set(() => {
      this.timer = undefined;
      void this.follow().then(() => (this.halted ? this.look() : this.start()));
    }, LOOK_MS);
  }

  /** Puts a newer document in use. A sign-in that has ended waits for a key alone: another sign-in there belongs to another writer. */
  private async follow(): Promise<void> {
    const found = await this.newest();
    if (!found || this.stopped) return;
    const key = keyOf(found.text);
    if (!this.halted || (key && !("wrong" in key))) this.take(found.text, found.wrong);
  }

  /**
   * The document as OpenBao holds it, undefined when it is the one looked at before. The mount follows
   * only within the hour, so it counts as long as OpenBao was never read, and not after: it could be older.
   */
  private async newest(): Promise<{ text: string; wrong?: string } | undefined> {
    try {
      const token = await this.login();
      const at = await this.place(token);
      if (at.version === this.looked?.version && at.gone === this.looked.gone) return undefined;
      const res = at.version === 0 || at.gone ? undefined : await this.request(`${this.o.openbaoAddr}/v1/${this.o.kvPath}`, { headers: { "x-vault-token": token } });
      const text = !res || res.status === 404 ? "" : res.ok ? ((await res.json().catch(() => ({}))) as { data?: { data?: { document?: unknown } } }).data?.data?.document : undefined;
      if (typeof text !== "string") throw new Failed(`document read failed: HTTP ${res?.status}`);
      const first = this.looked === undefined;
      if (first) this.o.log(`the document's place in OpenBao was read, version ${at.version}`);
      this.looked = at;
      this.lookError = "";
      return first && text === this.seen ? undefined : { text };
    } catch (err) {
      const why = err instanceof Failed ? err.message : "OpenBao was not reached";
      const until = this.looked ? "the document in use stays" : this.oauth ? "the sign-in is not refreshed before it answers" : "a new document is found once the mount shows it";
      if (why !== this.lookError) this.o.log(`${why}: ${until}`);
      this.lookError = why;
      const mount = this.read();
      return this.looked === undefined && (mount.wrong ?? mount.text) !== this.seen ? mount : undefined;
    }
  }

  /** Shows a key to the provider, so that whoever stored it learns at once what a product would meet first. */
  private async check(shown: { key: string; place: KeyPlace }): Promise<void> {
    if (shown.place.platform !== "anthropic" || this.o.models.length === 0 || this.o.now() < this.nextCheckAt) return;
    this.nextCheckAt = Infinity;
    const asked = this.o.now();
    const said = await Promise.all(this.o.models.map((model) => this.ask(shown.key, model)));
    if (this.apiKey !== shown) return;
    const all = said.every((s) => s === "answered");
    const refused = !said.includes("answered") && said.includes("refused");
    // a provider that is busy changes nothing of what it said before
    if (refused || said.includes("answered")) this.refused = refused;
    // the time of the question: what is stored or fails while it is open is newer than the answer
    if (refused || all) this.checkedAt = asked;
    if (!all) this.nextCheckAt = this.o.now() + RECHECK_MS;
  }

  /** When each model last answered to the key in use; undefined when it was refused since. */
  acceptedAt(): number | undefined {
    return this.refused ? undefined : this.checkedAt;
  }

  /** The provider refused a run of this key, or its account is spent: it is shown again at the next look. */
  doubt(key: string): void {
    if (this.apiKey?.key === key) this.nextCheckAt = 0;
  }

  /** One word of one model. Only a no to the key or to its account is a refusal: a busy provider says nothing about the key. */
  private async ask(key: string, model: string): Promise<"answered" | "refused" | "open"> {
    const res = await this.request(MESSAGES_URL, {
      method: "POST",
      headers: { "content-type": "application/json", "anthropic-version": "2023-06-01", "x-api-key": key },
      body: JSON.stringify({ model, max_tokens: 1, messages: [{ role: "user", content: "Say yes." }] }),
    }).catch(() => undefined);
    const text = await res?.text().catch(() => "");
    if (res?.ok) {
      this.o.log(`the provider accepts the key: ${model} answered`);
      return "answered";
    }
    const refused = res !== undefined && ([401, 402, 403].includes(res.status) || /usage limits|credit balance/i.test(text ?? ""));
    const type = /"type"\s*:\s*"([a-z_]+_error)"/.exec(text ?? "")?.[1];
    this.o.log(`the key was tried with ${model}: ${res ? `HTTP ${res.status}${type ? ` ${type}` : ""}` : "the provider was not reached"}`);
    return refused ? "refused" : "open";
  }

  stop(): void {
    this.stopped = true;
    this.disarm();
  }

  private current(): CredentialState {
    if (this.apiKey) return this.refused ? "rejected" : "valid";
    if (!this.oauth) return "absent";
    return this.halted ?? (this.o.now() >= this.oauth.expiresAt ? "expired" : "valid");
  }

  private disarm(): void {
    if (this.timer !== undefined) this.o.timers.clear(this.timer);
    this.timer = undefined;
  }

  /** The one timer: at the next refresh, or at the next write-back retry when that comes first. */
  private arm(): void {
    this.disarm();
    if (this.stopped || this.halted || this.busy || !this.oauth) return;
    const at = Math.min(this.nextRefreshAt, this.nextPersistAt ?? Infinity);
    this.timer = this.o.timers.set(() => {
      this.timer = undefined;
      void this.tick();
    }, Math.min(Math.max(0, at - this.o.now()), MAX_TIMER_MS));
  }

  private async tick(): Promise<void> {
    if (this.busy || this.halted || this.stopped || !this.oauth) return;
    this.busy = true;
    try {
      const now = this.o.now();
      if (now >= this.nextRefreshAt) await this.refresh(this.oauth);
      else if (this.nextPersistAt !== undefined && now >= this.nextPersistAt) await this.persist(this.oauth);
    } finally {
      this.busy = false;
      if (this.halted) this.look();
      else this.arm();
    }
  }

  private async refresh(old: OAuth): Promise<void> {
    const body = JSON.stringify({ grant_type: "refresh_token", refresh_token: old.refreshToken, client_id: CLIENT_ID });
    const res = await this.request(TOKEN_URL, { method: "POST", headers: { "content-type": "application/json" }, body }).catch(() => undefined);
    if (res?.status === 400 || res?.status === 401) {
      this.halted = "rejected";
      return this.o.log(`the provider refused the refresh token (HTTP ${res.status}): refreshing stops, this login gets no run`);
    }
    if (!res?.ok) return this.refreshFailed(res ? `HTTP ${res.status}` : "not reached");
    const data = (await res.json().catch(() => ({}))) as { access_token?: unknown; refresh_token?: unknown; expires_in?: unknown };
    if (typeof data.access_token !== "string" || data.access_token === "" || typeof data.expires_in !== "number") {
      return this.refreshFailed("no token in the answer");
    }
    const next: OAuth = { ...old, accessToken: data.access_token, expiresAt: this.o.now() + data.expires_in * 1000 };
    if (typeof data.refresh_token === "string" && data.refresh_token !== "") next.refreshToken = data.refresh_token;
    this.failures = 0;
    this.lastRefreshAt = this.o.now();
    this.o.log(`credential refreshed, valid until ${iso(next.expiresAt)}`);
    await this.persist(next);
  }

  private refreshFailed(why: string): void {
    const delay = RETRY_MS[this.failures++] ?? RETRY_LAST_MS;
    this.nextRefreshAt = this.o.now() + delay;
    this.o.log(`refresh failed (${why}); next try in ${delay / 1000} s`);
  }

  /** Writes next back with check-and-set, then puts it in use. Only a lost check-and-set keeps it out. */
  private async persist(next: OAuth): Promise<void> {
    try {
      const document = JSON.stringify({ [DOCUMENT_KEY]: next });
      const res = await this.request(`${this.o.openbaoAddr}/v1/${this.o.kvPath}`, {
        method: "POST",
        headers: { "content-type": "application/json", "x-vault-token": await this.login() },
        body: JSON.stringify({ options: { cas: this.version }, data: { document } }),
      });
      if (res.status === 400 && (await res.text().catch(() => "")).includes("check-and-set")) {
        this.halted = "conflict";
        return this.o.log("the write-back lost check-and-set, another writer exists: refreshing stops, this login gets no run");
      }
      const version = res.ok ? ((await res.json().catch(() => ({}))) as { data?: { version?: unknown } }).data?.version : undefined;
      if (typeof version !== "number") throw new Failed(`write failed: HTTP ${res.status}`);
      this.version = version;
      this.looked = { version, gone: false };
      this.lastPersistAt = this.o.now();
      this.lastPersistError = "";
      this.nextPersistAt = undefined;
      this.o.log(`credential written back, version ${version}`);
    } catch (err) {
      this.persistFailed(err);
      this.nextPersistAt = this.o.now() + PERSIST_RETRY_MS;
    }
    this.oauth = next;
    this.nextRefreshAt = next.expiresAt - this.o.refreshMarginMs;
  }

  private persistFailed(err: unknown): void {
    this.lastPersistError = err instanceof Failed ? err.message : "OpenBao was not reached";
    this.o.log(this.lastPersistError);
  }

  /** The KV version of the document, 0 when there is none, and whether that version was deleted: its number stays then. */
  private async place(token: string): Promise<{ version: number; gone: boolean }> {
    const path = this.o.kvPath.replace("/data/", "/metadata/");
    const res = await this.request(`${this.o.openbaoAddr}/v1/${path}`, { headers: { "x-vault-token": token } });
    if (res.status === 404) return { version: 0, gone: false };
    type Metadata = { current_version?: unknown; versions?: Record<string, { deletion_time?: string; destroyed?: boolean }> };
    const data = res.ok ? ((await res.json().catch(() => ({}))) as { data?: Metadata }).data : undefined;
    const version = data?.current_version;
    if (typeof version !== "number") throw new Failed(`version read failed: HTTP ${res.status}`);
    const { deletion_time, destroyed } = data?.versions?.[version] ?? {};
    // the time may lie ahead: a version can be stored with an end
    return { version, gone: destroyed === true || (!!deletion_time && Date.parse(deletion_time) <= this.o.now()) };
  }

  private async login(): Promise<string> {
    const jwt = this.o.readFile(this.o.saTokenFile)?.trim();
    if (!jwt) throw new Failed("login failed: no service-account token");
    const body = JSON.stringify({ role: this.o.role, jwt });
    const res = await this.request(`${this.o.openbaoAddr}/v1/auth/kubernetes/login`, { method: "POST", headers: { "content-type": "application/json" }, body });
    const token = res.ok ? ((await res.json().catch(() => ({}))) as { auth?: { client_token?: unknown } }).auth?.client_token : undefined;
    if (typeof token !== "string") throw new Failed(`login failed: HTTP ${res.status}`);
    return token;
  }

  private request(url: string, init: RequestInit): Promise<Response> {
    const f = this.o.fetch;
    return f(url, { ...init, signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS) });
  }
}
