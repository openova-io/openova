// The engine: a generation becomes n runs of the upstream, each on a login of the pool. It keeps
// the queue, the deadline and the caller's disconnect; it sends a conversation back to the login that
// holds its cache; it runs again elsewhere what a login or the provider could not serve while
// the caller saw nothing; and it learns which request fields a model refuses.
import {
  Disconnected,
  HttpError,
  type Answer,
  type AnswerToolCall,
  type CacheTtl,
  type Citation,
  type Engine,
  type EngineStats,
  type Generation,
  type Given,
  type Logins,
  type ProviderBody,
  type RunEvent,
  type RunSpec,
  type Sink,
  type Tier,
  type Upstream,
  type Usage,
  type WebSearch,
} from "./core.js";

export interface EngineOptions {
  upstream: Upstream;
  logins: Logins;
  /** Runs at once; requests waiting beyond them (then 429 at once); the longest wait (then 429). */
  maxActive: number;
  queueMax: number;
  queueWaitMs: number;
  /** The longest one answer may take, its retries included (then 504). */
  stepTimeoutMs: number;
  /** How long a conversation's login is remembered: as long as the provider keeps its cache. */
  affinityTtlMs?: Partial<Record<CacheTtl, number>>;
  affinityMax?: number;
  /** The middle of the jittered pause before a failed run is tried once more. */
  backoffMs?: number;
  now?: () => number;
}

const AFFINITY_TTL_MS: Record<CacheTtl, number> = { "5m": 300000, "1h": 3600000 };
const AFFINITY_MAX = 10000;
const BACKOFF_MS = 400;
/** A run that does not end when told to keeps its slot no longer than this. */
const CLOSE_GRACE_MS = 5000;

const busy = () => new HttpError(429, "rate_limit_exceeded", "the backend is at capacity", 5);
const shuttingDown = () => new HttpError(502, "backend_error", "the backend is shutting down");

/** The promise, or the signal's reason when it aborts first. */
function until<T>(promise: Promise<T>, signal: AbortSignal): Promise<T> {
  return new Promise((resolve, reject) => {
    const stop = () => reject(signal.reason);
    if (signal.aborted) stop();
    else signal.addEventListener("abort", stop, { once: true });
    promise.then(resolve, reject).finally(() => signal.removeEventListener("abort", stop));
  });
}

const pause = (ms: number, signal: AbortSignal): Promise<void> => {
  let timer: ReturnType<typeof setTimeout>;
  return until(new Promise<void>((resolve) => (timer = setTimeout(resolve, ms))), signal).finally(() => clearTimeout(timer));
};

// ---- What a model refuses

/** One change to a request body that a model asked for; undefined when it would change nothing. */
type Adaptation = { name: string; says: RegExp; ignored?: string; apply(body: ProviderBody): ProviderBody | undefined };

const NOT = "(deprecated|unsupported|not support|not allowed|not permitted)";

function without(body: ProviderBody, field: "temperature" | "top_p" | "top_k"): ProviderBody | undefined {
  if (body[field] === undefined) return undefined;
  const { [field]: _, ...rest } = body;
  return rest as ProviderBody;
}

/** The provider searches the web for users of some countries only, and refuses the others by name. */
const COUNTRY = /^[`'"]?tools\.\d+\.web_search\w*[`'"]?: Country code ([A-Z]{2}) is not supported/;

/** The body without the country of the user of a web search; undefined when it names none of these. */
function withoutCountry(body: ProviderBody, refused: ReadonlySet<string>): ProviderBody | undefined {
  let found = false;
  const tools = body.tools?.map((t) => {
    const { country, ...rest } = (t.user_location ?? {}) as Record<string, unknown>;
    if (typeof country !== "string" || !refused.has(country)) return t;
    found = true;
    const { user_location: _, ...tool } = t;
    return Object.keys(rest).length > 1 ? { ...tool, user_location: rest } : tool;
  });
  return found ? { ...body, tools } : undefined;
}

const EFFORT_BUDGET: Record<string, number> = { low: 2048, medium: 8192, high: 16384, xhigh: 16384, max: 16384 };

/**
 * The patterns are bound to the start of the provider's message or to words no caller supplies: a
 * message may quote the request, and a caller must not teach Axon anything about a model that others use.
 */
const ADAPTATIONS: Adaptation[] = [
  { name: "both", says: /^[`'"]?(temperature|top_p)[`'"]? and [`'"]?(temperature|top_p)[`'"]? cannot both/i, ignored: "top_p", apply: (b) => (b.temperature === undefined ? undefined : without(b, "top_p")) },
  ...(["temperature", "top_p", "top_k"] as const).map((f): Adaptation => ({
    name: f, says: new RegExp(`^([\`'"]?${f}\\b.*${NOT}|(this|the) model .{0,60}${NOT}.{0,30}\\b${f}\\b)`, "i"), ignored: f, apply: (b) => without(b, f),
  })),
  {
    name: "between_tools",
    says: /^.{0,80}\bthinking\b.*\bbetween_tools\b/i,
    // no thinking in the body leaves the kit's own, which is disabled
    apply: (b) => ((b.thinking?.type ?? "disabled") === "disabled" ? { ...b, thinking: { type: "between_tools" } } : undefined),
  },
  {
    name: "adaptive",
    says: new RegExp(`^(.{0,40}\\badaptive\\b[\`'"]?( thinking)? (is|are) ${NOT}|(this|the) model .{0,60}${NOT}.{0,30}\\badaptive\\b)`, "i"),
    apply: (b) => {
      if (b.thinking?.type !== "adaptive") return undefined;
      const budget = EFFORT_BUDGET[String(b.output_config?.effort)] ?? EFFORT_BUDGET.medium;
      return { ...b, thinking: { type: "enabled", budget_tokens: budget }, max_tokens: b.max_tokens > budget ? b.max_tokens : b.max_tokens + budget };
    },
  },
  {
    name: "effort",
    says: new RegExp(`^([\`'"]?(output_config\\.)?effort\\b.*${NOT}|(this|the) model .{0,60}${NOT}.{0,30}\\beffort\\b)`, "i"),
    ignored: "reasoning_effort",
    apply: (b) => {
      if (b.output_config?.effort === undefined) return undefined;
      const { effort: _, ...config } = b.output_config;
      const { output_config: __, ...rest } = b;
      return Object.keys(config).length > 0 ? { ...rest, output_config: config } : rest;
    },
  },
];

// ---- Provider errors

/** `limited`: the provider named a window of the login that is used up. */
interface RunError { status?: number; message: string; limited?: boolean }

/** What to do about a failed run: another login, one other login because its plan may allow it, the same once more, or tell the caller. */
type Kind = "limit" | "credential" | "request" | "transient" | "caller";

/** The provider's own sentence: without the kit's prefix, and out of its JSON when it came as such. */
export function plain(message: string): string {
  let text = message.replace(/^\s*(?:Failed to authenticate\.\s*)?API Error:\s*(\d{3}\b)?[\s:]*/i, "").trim();
  if (text.startsWith("{")) {
    try {
      const inner = (JSON.parse(text) as { error?: { message?: unknown } }).error?.message;
      if (typeof inner === "string") text = inner;
    } catch {
      // not JSON after all
    }
  }
  return text;
}

const TOO_LONG = /^(input is too long|prompt is too long|input length and .{0,20}max_tokens.{0,20} exceed)|^.{0,40}\bmaximum context\b/i;

/** A refusal of what was asked, in the dress of one of the login. */
const NOT_THE_LOGIN = /^extra usage is required|\b(not|n't) have access to (the |this )?(requested )?model\b/i;

/**
 * A 403 or 429 the provider puts on the login itself. Without such words it may as well be about the
 * request, and only another login that takes the same request shows which.
 */
const THE_LOGIN = /^you(r account does not have access to claude\b|r organization has disabled|'ve hit your)|\boauth\b|\btoken (has )?(been )?(expired|revoked)|^this organization has been disabled/i;
/** The same of a key: its role on AWS lacks the permission. */
const THE_KEY = /\bnot authorized to perform\b/i;

/** The account has nothing left to spend: its month is used up (429 by its tier, 400 by a limit of its owner), or its balance (400). */
const SPENT = /^(you have reached your (specified )?(workspace )?api usage limits|your credit balance|credit balance is too low)/i;

/** Until when a spent account rests, in the provider's words, or Infinity when it names no time; undefined when it is not spent. */
function spentUntil(status: number | undefined, text: string): number | undefined {
  if (status !== 402 && !SPENT.test(text)) return undefined;
  const [, day, time] = /\bregain access on (\d{4}-\d{2}-\d{2}) at (\d{2}:\d{2}) UTC\b/.exec(text) ?? [];
  return Date.parse(`${day}T${time}Z`) || Infinity;
}

function kindOf(status: number | undefined, text: string): Kind {
  if ((status === 403 || status === 429) && NOT_THE_LOGIN.test(text)) return "request";
  if (status === 429 || status === 402) return "limit";
  if (status === 401 || status === 403) return "credential";
  if (TOO_LONG.test(text)) return "caller";
  if (status === 400 || status === undefined) {
    // the login's fault in the dress of a bad request
    if (SPENT.test(text) || /^(you're out of|third-party apps)/i.test(text)) return "limit";
    if (/^this organization has been disabled/i.test(text)) return "credential";
  }
  return status === undefined || status >= 500 || status === 408 ? "transient" : "caller";
}

/** A text of the provider without the token. */
const hiding = (token: string, text: string) => (token ? text.replaceAll(token, "[redacted]") : text);

function errorFor(kind: Kind, status: number | undefined, text: string, login: Given, model: string): HttpError {
  if (kind === "limit") return new HttpError(429, "rate_limit_exceeded", "the upstream rate limit was hit", 30);
  if (kind === "credential") return new HttpError(503, "simulation_credential_invalid", "the simulation credential was rejected");
  if (kind === "transient") return new HttpError(502, "backend_error", "the backend failed");
  const literal = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const safe = hiding(login.token, text)
    .replace(/\bsk-ant-[\w-]+|\barn:\S+|\bwrkspc_\w+/g, "[redacted]")
    .replace(new RegExp(`(?<![\\w-])${literal(login.name)}(?![\\w-])`, "g"), "[redacted]")
    // the caller knows the served name only
    .replace(new RegExp(`(?<![\\w-])${literal(model.replace(/\[.*\]$/, ""))}(-\\d{8})?(?![\\w-])`, "g"), "this model")
    .slice(0, 2000);
  if (TOO_LONG.test(text)) return new HttpError(400, "context_length_exceeded", safe, undefined, "messages");
  if (status === 413) return new HttpError(413, "request_too_large", safe || "the request is too large");
  if (status === 404) return new HttpError(404, "model_not_found", "model not found", undefined, "model");
  // about a key the provider names its account, role or workspace
  if (status === 403) return new HttpError(403, "permission_denied", (!login.key && safe) || "the provider refused the request");
  return new HttpError(400, "invalid_request", safe || "the request was refused", undefined, /^max_tokens:/.test(text) ? "max_tokens" : null);
}

// ---- The text of an answer

/** Cuts at the first stop string to be complete, whatever pieces the text comes in, and holds back what may still become one. */
class Stops {
  private held = "";
  hit: string | undefined;
  constructor(
    private stops: string[],
    private include: boolean,
  ) {}

  push(delta: string): string {
    if (this.hit !== undefined) return "";
    if (this.stops.length === 0) return delta;
    const text = this.held + delta;
    let at = -1;
    for (const s of this.stops) {
      const i = text.indexOf(s);
      if (i < 0) continue;
      const end = i + s.length;
      const best = at + (this.hit?.length ?? 0);
      if (at < 0 || end < best || (end === best && i < at)) {
        at = i;
        this.hit = s;
      }
    }
    if (this.hit !== undefined) {
      this.held = "";
      return text.slice(0, at) + (this.include ? this.hit : "");
    }
    let keep = Math.min(text.length, Math.max(...this.stops.map((s) => s.length)) - 1);
    while (keep > 0 && !this.stops.some((s) => s.length > keep && s.startsWith(text.slice(-keep)))) keep--;
    this.held = keep > 0 ? text.slice(-keep) : "";
    return keep > 0 ? text.slice(0, -keep) : text;
  }

  flush(): string {
    const rest = this.held;
    this.held = "";
    return rest;
  }
}

/**
 * The JSON of an answer without the Markdown fence or the prose around it: from the bracket that opens
 * it to the one that closes it. It opens the answer, a line ("{" only) or a fence, and goes on as JSON
 * does, unlike "[Note]" or "{name}". An answer without
 * JSON stays whole. Each character is looked at once.
 */
class Fences {
  private held: string[] = [];
  /** Only white space so far in the answer, in its line. */
  private first = true;
  private blank = true;
  private ticks = 0;
  /** A fence has been opened and nothing but the word after it has followed. */
  private fence: "no" | "word" | "open" = "no";
  /** Within a fenced block: the next fence closes it. */
  private block = false;
  /** A bracket that may open the JSON, with the white space after it: the next character tells. */
  private bracket = "";
  private depth = 0;
  private quoted = false;
  private escaped = false;
  private state: "before" | "in" | "after" = "before";

  push(delta: string): string {
    if (this.state === "after") return "";
    if (this.state === "before") {
      const from = this.begin(delta);
      if (from < 0) {
        this.held.push(delta);
        return "";
      }
      this.state = "in";
      this.held = [];
      delta = this.bracket + delta.slice(from);
    }
    for (let i = 0; i < delta.length; i++) {
      const c = delta[i];
      if (this.escaped) this.escaped = false;
      else if (this.quoted) {
        if (c === "\\") this.escaped = true;
        else if (c === '"') this.quoted = false;
      } else if (c === '"') this.quoted = true;
      else if (c === "{" || c === "[") this.depth++;
      else if ((c === "}" || c === "]") && --this.depth === 0) {
        this.state = "after";
        return delta.slice(0, i + 1);
      }
    }
    return delta;
  }

  /** Where the JSON goes on in this delta, after `bracket`; -1: it has not begun. */
  private begin(delta: string): number {
    for (let i = 0; i < delta.length; i++) {
      const c = delta[i];
      if (this.bracket !== "") {
        if (c.trim() === "") {
          this.bracket += c;
          continue;
        }
        if ((this.bracket[0] === "{" ? /["}]/ : /[[\]{"\-\dtfn]/).test(c)) return i;
        this.bracket = "";
      }
      if ((c === "{" && (this.blank || this.fence !== "no")) || (c === "[" && (this.first || this.fence !== "no"))) this.bracket = c;
      this.ticks = c === "`" ? this.ticks + 1 : 0;
      if (c === "\n") {
        this.blank = true;
        if (this.fence === "word") this.fence = "open";
      } else if (this.ticks === 3) {
        this.block = !this.block;
        this.fence = this.block ? "word" : "no";
        this.first = false;
      }
      else if (c.trim() !== "") {
        this.first = this.blank = false;
        if (this.fence === "open") this.fence = "no";
      }
    }
    return -1;
  }

  /** What follows does not go on where the text stopped: the model did something else in between. */
  newline(): void {
    this.blank = true;
    if (this.fence === "word") this.fence = "open";
  }

  flush(): string {
    const rest = this.held.join("");
    this.held = [];
    return rest;
  }
}

/** The x of {"choice": x}; it is known only at the end. */
class Choice {
  private json = new Fences();
  private held = "";
  push(delta: string): string {
    this.held += this.json.push(delta);
    return "";
  }
  newline(): void {
    this.json.newline();
  }
  flush(): string {
    this.held += this.json.flush();
    try {
      const x = (JSON.parse(this.held) as { choice?: unknown } | null)?.choice;
      if (x !== undefined) return typeof x === "string" ? x : JSON.stringify(x);
    } catch {
      // cut off by the token limit: as much of the choice as there is
      const part = /^\s*\{\s*"choice"\s*:\s*"([^\\]*)/.exec(this.held)?.[1];
      if (part !== undefined) return part.replace(/".*$/s, "");
    }
    return this.held;
  }
}

function parses(json: string): boolean {
  try {
    JSON.parse(json);
    return true;
  } catch {
    return false;
  }
}

/** An estimate of what a prompt counts. */
export function promptTokens({ system, body: { messages, tools } }: RunSpec): number {
  let images = 0;
  // the data of an image or a document is no text: a flat amount each
  const asked = JSON.stringify([system, messages, tools], (key, v) => (key === "source" && v && typeof v === "object" && ("data" in v || "url" in v) ? (images++, undefined) : v));
  return Math.ceil(asked.length / 4) + images * 1500;
}

/** Builds one answer from the events of its run and passes the deltas on. */
class Assembler {
  /** Something reached the sink: the run can no longer be replaced. */
  sent = false;
  /** The provider's counts at the start of its answer. */
  begun: Usage | undefined;
  private text = "";
  private reasoning = "";
  private calls: AnswerToolCall[] = [];
  private searches: WebSearch[] = [];
  private citations: Citation[] = [];
  /** The upstream's index of a tool use to its place among the calls. */
  private places = new Map<number, number>();
  private unwrap: Fences | Choice | undefined;
  private stops: Stops;

  constructor(
    private choice: number,
    private g: Generation,
    private spec: RunSpec,
    private sink?: Sink,
  ) {
    this.unwrap = g.unwrap === "fences" ? new Fences() : g.unwrap === "choice" ? new Choice() : undefined;
    // an empty stop string would match everywhere
    this.stops = new Stops(g.localStops.filter((s) => s !== ""), g.includeStop);
  }

  /** Takes one event in; true when a stop string ended the answer. */
  on(e: RunEvent): boolean {
    if (e.kind === "text") {
      this.emit(this.stops.push(this.unwrap ? this.unwrap.push(e.text) : e.text));
      return this.stops.hit !== undefined;
    }
    if (e.kind === "search") {
      // the text before it is complete, unless an answer is still being unwrapped
      if (this.unwrap) this.unwrap.newline();
      else if (this.close()) return true;
      this.searches.push(e.search);
      if (this.sink?.searched) this.send((s) => s.searched!(this.choice, e.search));
    } else if (e.kind === "cited") {
      this.citations.push(e.citation);
      if (!this.unwrap && this.sink?.cited) this.send((s) => s.cited!(this.choice, e.citation));
    } else if (e.kind === "reasoning" && e.text !== "") {
      this.reasoning += e.text;
      this.send((s) => s.reasoning(this.choice, e.text));
    } else if (e.kind === "tool_start") {
      if (this.places.has(e.index)) return false;
      // the text before a call is complete, and a caller expects it before the call
      if (this.close()) return true;
      this.fillArguments();
      const place = this.calls.push({ id: e.id, name: e.name, arguments: "" }) - 1;
      this.places.set(e.index, place);
      this.send((s) => s.toolStart(this.choice, place, e.id, e.name));
    } else if (e.kind === "tool_args") {
      const place = this.places.get(e.index);
      if (place === undefined || e.json === "") return false;
      this.calls[place].arguments += e.json;
      this.send((s) => s.toolArgs(this.choice, place, e.json));
    }
    return false;
  }

  private send(to: (s: Sink) => void): void {
    if (!this.sink) return;
    if (!this.sink.unheard) this.sent = true;
    to(this.sink);
  }

  private emit(delta: string): void {
    if (delta === "") return;
    this.text += delta;
    this.send((s) => s.text(this.choice, delta));
  }

  /** Lets go of the text held back so far; true when a stop string came to light. */
  private close(): boolean {
    if (this.unwrap) this.emit(this.stops.push(this.unwrap.flush()));
    if (this.stops.hit !== undefined) return true;
    this.emit(this.stops.flush());
    return false;
  }

  /** A call without arguments has the arguments {}. */
  private fillArguments(): void {
    this.calls.forEach((c, place) => {
      if (c.arguments !== "") return;
      c.arguments = "{}";
      this.send((s) => s.toolArgs(this.choice, place, "{}"));
    });
  }

  /** The answer; `end` is missing when a local stop string cut the run. */
  finish(end?: Extract<RunEvent, { kind: "end" }>): Answer {
    if (end) this.close();
    let stopReason = this.stops.hit ?? null;
    if (stopReason === null && end?.stopReason === "stop_sequence") {
      stopReason = end.stopSequence;
      if (this.g.includeStop && stopReason) this.emit(stopReason);
    }
    // a call cut off in the middle is none, and the caller learns that the answer is cut
    const whole = end === undefined || !["max_tokens", "model_context_window_exceeded", "refusal", "schema_enforcement_failed", "pause_turn"].includes(end.stopReason);
    // what breaks its schema is not to be used, even where it parses
    const toolCalls = whole ? this.calls : this.calls.filter((c) => end.stopReason !== "schema_enforcement_failed" && parses(c.arguments));
    const dropped = toolCalls.length < this.calls.length;
    if (whole) this.fillArguments();
    const finishReason =
      end?.stopReason === "refusal" ? "content_filter"
      : toolCalls.length > 0 && !dropped ? "tool_calls"
      : !whole && this.stops.hit === undefined ? "length"
      : "stop";
    // the places in the text are the provider's: they hold while nothing was unwrapped, and up to a cut
    const citations = this.unwrap ? [] : this.citations.filter((c) => c.end <= this.text.length);
    const found = { ...(this.searches.length > 0 && { searches: this.searches }), ...(citations.length > 0 && { citations }) };
    return { text: this.text, reasoning: this.reasoning, toolCalls, ...found, finishReason, stopReason, usage: end?.usage ?? this.estimate() };
  }

  /** The provider counts its answer at the end; for a run cut before that, about four characters a token. The prompt too, when its counts are missing. */
  estimate(): Usage {
    const made = this.text.length + this.reasoning.length + this.calls.reduce((n, c) => n + c.name.length + c.arguments.length, 0);
    const answer = { output: Math.max(1, Math.ceil(made / 4)), reasoning: Math.ceil(this.reasoning.length / 4) };
    if (this.begun) return { ...this.begun, ...answer };
    return { input: promptTokens(this.spec), cacheRead: 0, cacheWrite: 0, ...answer };
  }
}

// ---- The engine

/** The order of the tiers. Those behind "default" take at most half of the places together. */
const RANKS: Record<Tier, number> = { priority: 0, default: 1, flex: 2, background: 3 };

/**
 * What a run asks of the queue. `further`: part of a request that has begun, so it is not refused; `overdue`: one of these
 * that has waited as long as a request may; `sibling`: a further answer to one prompt. The organization and the caller are
 * those of one tier: what they get in one takes no turn of theirs in another.
 */
interface Want { rank: number; low: boolean; further: boolean; sibling: boolean; overdue: boolean; priority: number; organization: string; caller: string }
interface Waiter { want: Want; grant(): void }

/** A background run that found no place within this time is refused. */
const PATIENCE_MS = 3600000;

export class AxonEngine implements Engine {
  private o: Required<Omit<EngineOptions, "affinityTtlMs">> & { affinityTtlMs: Record<CacheTtl, number> };
  private active = 0;
  private queue: Waiter[] = [];
  /** Runs at work of the tiers that take at most half of the places. */
  private lowActive = 0;
  /** The organizations and callers that wait, and when each had its last turn, or began to wait; counted in places given. */
  private turns = new Map<string, number>();
  private granted = 0;
  /** Who got the last place. */
  private last?: Want;
  /** One controller per generation at work; the shutdown aborts them. */
  private live = new Set<AbortController>();
  /** Runs told to end that have not ended yet. */
  private closing = new Set<Promise<void>>();
  private stopping = false;
  /** Conversation key to the login that holds its cache, the least recently used first. */
  private homes = new Map<string, { login: string; until: number }>();
  /** Per model, the names of the adaptations it asked for. */
  private learned = new Map<string, Set<string>>();
  private count = { requests: 0, answered: 0, rejected429: 0, upstreamErrors: 0, failovers: 0, affinityHits: 0, affinityMisses: 0 };
  private tokens: Usage = { input: 0, cacheRead: 0, cacheWrite: 0, output: 0, reasoning: 0 };

  constructor(options: EngineOptions) {
    this.o = { affinityMax: AFFINITY_MAX, backoffMs: BACKOFF_MS, now: Date.now, ...options, affinityTtlMs: { ...AFFINITY_TTL_MS, ...options.affinityTtlMs } };
  }

  stats(): EngineStats {
    return { active: this.active, queued: this.queue.length, maxActive: this.o.maxActive, ...this.o.upstream.stats(), ...this.count, tokens: { ...this.tokens } };
  }

  /** Refuses new requests, ends the queued and the running ones with an error, then closes the upstream. */
  async shutdown(): Promise<void> {
    this.stopping = true;
    for (const c of [...this.live]) c.abort(shuttingDown());
    // an aborted run enters `closing` a moment after its signal
    while (this.active > 0 || this.closing.size > 0) {
      await Promise.all(this.closing);
      await new Promise((resolve) => setImmediate(resolve));
    }
    await this.o.upstream.close();
  }

  async generate(g: Generation, sink?: Sink, signal?: AbortSignal): Promise<Answer[]> {
    if (signal?.aborted) throw new Disconnected();
    this.count.requests++;
    if (this.stopping) throw shuttingDown();
    // The first failure, the caller's leaving or the shutdown ends all runs of the request; its reason is the error.
    const all = new AbortController();
    const gone = () => all.abort(new Disconnected());
    signal?.addEventListener("abort", gone, { once: true });
    this.live.add(all);
    try {
      const shared: Shared = { g, sink, all: all.signal };
      const guard = (p: Promise<Answer>) => p.catch((err) => (all.abort(err), undefined));
      // The first answer writes the cache; the others start once it does, and read it.
      let begin = () => {};
      const begun = new Promise<void>((resolve) => (begin = resolve));
      const first = guard(this.answer(0, shared, begin)).finally(begin);
      const rest = Array.from({ length: g.n - 1 }, (_, i) => guard(begun.then(() => this.answer(i + 1, shared))));
      const answers = await Promise.all([first, ...rest]);
      if (all.signal.aborted) throw all.signal.reason;
      this.count.answered++;
      return answers as Answer[];
    } finally {
      this.live.delete(all);
      signal?.removeEventListener("abort", gone);
    }
  }

  /** One answer, from its slot to its end. */
  private async answer(choice: number, shared: Shared, begin?: () => void): Promise<Answer> {
    const want = this.wantOf(shared.g, choice);
    await this.slot(shared.all, want);
    if (choice === 0) shared.sink?.start?.();
    const own = new AbortController();
    const stop = () => own.abort(shared.all.reason);
    shared.all.addEventListener("abort", stop, { once: true });
    // it may have ended between the grant of the slot and this line
    if (shared.all.aborted) stop();
    const deadline = setTimeout(() => {
      this.count.upstreamErrors++;
      own.abort(new HttpError(504, "backend_timeout", `the answer took longer than ${this.o.stepTimeoutMs} ms`));
    }, this.o.stepTimeoutMs);
    const ended: Promise<void>[] = [];
    try {
      return await this.attempts(choice, shared, own.signal, ended, begin);
    } finally {
      clearTimeout(deadline);
      shared.all.removeEventListener("abort", stop);
      // The answer does not wait for its child to go, but the slot does: a slot is a child's memory.
      if (ended.length === 0) this.free(want);
      else void Promise.all(ended).then(() => this.free(want));
    }
  }

  private async attempts(choice: number, shared: Shared, signal: AbortSignal, ended: Promise<void>[], begin?: () => void): Promise<Answer> {
    const { g, sink } = shared;
    const tried = new Set<string>();
    let again = false;
    /** The last run's login could not serve it, and another takes over. */
    let refused: HttpError | undefined;
    let last: Kind | undefined;
    /** Refused with 403 without a word on whether the login or the request is at fault. */
    const doubted: Given[] = [];
    /** The answer when no login is left after two of them: it is about the request. */
    let denied: HttpError | undefined;
    /** A login has refused the request itself. */
    let asked = false;
    /** Sign-ins have; a key is another plan. */
    let keysOnly = false;
    let looked = choice > 0 || g.affinity.length === 0;
    for (;;) {
      if (signal.aborted) throw signal.reason;
      const home = shared.home === undefined ? this.homeOf(g) : { login: shared.home, loose: false };
      const prefer = home?.login;
      let login: Given;
      try {
        login = this.o.logins.acquire({ prefer, loose: home?.loose, exclude: tried, model: g.spec.model, keysOnly });
      } catch (err) {
        // The doubted ones do not rest: nobody showed that it was them.
        if (denied) throw denied;
        // The pool's error has the wait for a login that is back later. It is the answer unless a login refused the request.
        const later = err instanceof HttpError && err.retryAfter !== undefined && (last === "limit" || !asked);
        if (refused && !later) throw refused;
        if (err instanceof HttpError && err.status === 429) {
          err.retryAfter ??= 60;
          if (tried.size === 0) this.count.rejected429++;
        }
        throw err;
      }
      if (refused) {
        if (tried.has(login.name)) {
          this.o.logins.release(login.name);
          throw refused;
        }
        refused = undefined;
        this.count.failovers++;
      }
      if (!looked) {
        looked = true;
        this.count[login.name === prefer ? "affinityHits" : "affinityMisses"]++;
      }
      const applied = new Set<string>();
      const spec = { ...g.spec, body: this.adapted(g, applied) };
      const a = new Assembler(choice, g, spec, sink);
      let result: Answer | RunError | undefined;
      try {
        result = await this.read(spec, login, a, signal, ended, () => {
          // The request is good, so those that refused it are at fault themselves. But a key that takes it does not
          // show that of a sign-in: it may ask for what no subscription allows.
          for (const d of doubted.splice(0)) if (!d.key === !login.key) this.o.logins.failed(d.name, d.token, 403, g.spec.model);
          // the provider has begun to answer, so this login now holds the cache
          shared.home = login.name;
          this.remember(g, login.name);
          begin?.();
        });
      } finally {
        this.o.logins.release(login.name);
        // a run that failed or was aborted has been charged too, once the provider had begun
        const usage = result && "finishReason" in result ? result.usage : a.begun && a.estimate();
        if (usage) for (const k of Object.keys(this.tokens) as (keyof Usage)[]) this.tokens[k] += usage[k];
      }
      if ("finishReason" in result) {
        sink?.done(choice, result);
        return result;
      }

      const { status } = result;
      const text = plain(result.message);
      const kind = kindOf(status, text);
      if (kind === "limit" || kind === "credential") {
        const as = kind === "limit" ? 429 : status === 401 ? 401 : 403;
        const doubtful = status === 403 && !result.limited && !THE_LOGIN.test(text) && !(login.key && THE_KEY.test(text));
        if (doubtful) doubted.push(login);
        this.o.logins.failed(login.name, login.token, as, g.spec.model, { spentUntil: spentUntil(status, text), doubtful, said: hiding(login.token, text) });
      }
      // two logins with the same 403 make it one of the request; so does one with a key that has no permission
      const twice = status === 403 && (doubted.length > 1 || (doubted.length === 1 && doubted[0].name !== login.name && login.key !== undefined));
      const error = errorFor(twice ? "request" : kind, status, text, login, g.spec.model);
      if (twice) denied = error;
      this.count.upstreamErrors += kind === "caller" || kind === "request" ? 0 : 1;
      if (a.sent) throw error;
      if (kind === "caller") {
        if (status !== 400 || !this.learn(g.spec.model, text, spec.body, applied)) throw error;
      } else if (kind === "transient") {
        if (again) throw error;
        again = true;
        await pause(this.o.backoffMs * (0.5 + Math.random()), signal);
      } else {
        // Another plan may allow what this one does not; a second refusal of the kind is the answer, but for a key.
        if (kind === "request" && asked) {
          if (login.key) throw error;
          keysOnly = true;
        }
        asked ||= kind === "request";
        // The next acquire takes another login, or says itself why there is none: 429 with the wait, or 503.
        tried.add(login.name);
        if (shared.home === login.name) shared.home = undefined;
        refused = error;
        last = kind;
      }
    }
  }

  /** Reads one run to its end: the answer, or the provider's error. Throws the signal's reason. */
  private async read(spec: RunSpec, login: Given, a: Assembler, signal: AbortSignal, ended: Promise<void>[], began: () => void): Promise<Answer | RunError> {
    let events: AsyncIterator<RunEvent> | undefined;
    let first = true;
    let limited = false;
    try {
      for (;;) {
        let next: IteratorResult<RunEvent>;
        try {
          events ??= this.o.upstream.run(spec, login.token, signal, login.key)[Symbol.asyncIterator]();
          next = await until(events.next(), signal);
        } catch (err) {
          if (signal.aborted) throw signal.reason;
          return { message: String((err as Error)?.message ?? err) };
        }
        if (next.done) return { message: "the run ended without an end" };
        const e = next.value;
        if (e.kind === "limit") {
          this.o.logins.observe(login.name, e.info);
          limited ||= e.info.rejected;
          continue;
        }
        if (e.kind === "usage") {
          a.begun = e.usage;
          continue;
        }
        if (e.kind === "error") return { status: e.status, message: e.message, limited };
        if (first) {
          first = false;
          began();
        }
        if (e.kind === "end") return a.finish(e);
        if (a.on(e)) return a.finish();
      }
    } finally {
      if (events) ended.push(this.end(events));
    }
  }

  /** Tells a run to end; resolves when it has, or after the grace. */
  private end(events: AsyncIterator<RunEvent>): Promise<void> {
    let timer: ReturnType<typeof setTimeout>;
    const grace = new Promise<void>((resolve) => (timer = setTimeout(resolve, CLOSE_GRACE_MS)));
    const gone = (async () => void (await events.return?.()))().catch(() => {});
    const done = Promise.race([gone, grace]).finally(() => {
      clearTimeout(timer);
      this.closing.delete(done);
    });
    this.closing.add(done);
    return done;
  }

  // ---- The queue

  private wantOf(g: Generation, choice: number): Want {
    const { tier = "default", priority = 0, organization = "", principal = "" } = g;
    const [rank, sibling, own] = [RANKS[tier], choice > 0, `${tier}\n${organization}`];
    return { rank, low: rank > RANKS.default, further: sibling || g.further === true, sibling, overdue: false, priority, organization: own, caller: `${own}\n${principal}` };
  }

  /** Whether a place is free for it. Nobody who could have it waits then: each freed place is given on at once. */
  private hasRoom({ low }: Want): boolean {
    return this.active < this.o.maxActive && (!low || this.lowActive < Math.max(1, Math.floor(this.o.maxActive / 2)));
  }

  private take(want: Want): void {
    this.active++;
    if (want.low) this.lowActive++;
    this.granted++;
    for (const key of [want.organization, want.caller]) if (this.turns.has(key)) this.turns.set(key, this.granted);
    this.last = want;
  }

  /** Who begins to wait stands behind all who wait already, and before the one who was served last. */
  private join({ organization, caller }: Want): void {
    const last = [this.last?.organization, this.last?.caller];
    for (const key of [organization, caller]) if (!this.turns.has(key)) this.turns.set(key, last.includes(key) ? this.granted : this.granted - 0.5);
  }

  /**
   * The next one there is room for: by tier, but at most every second place goes to an overdue one before all tiers; then
   * the organizations take turns, and the callers of one; of one caller the further answers to a prompt, then by priority,
   * then the one that came first. A turn is one answer. What a caller has at work does not count: who has a long answer
   * would wait behind everybody else for as long as it takes.
   */
  private next(): Waiter | undefined {
    const rank = (w: Want) => (w.overdue && !this.last?.overdue ? -1 : w.rank);
    const turn = (key: string) => this.turns.get(key)!;
    const order = (a: Want, b: Want) =>
      rank(a) - rank(b) ||
      (a.organization !== b.organization ? turn(a.organization) - turn(b.organization)
        : a.caller !== b.caller ? turn(a.caller) - turn(b.caller)
        : Number(b.sibling) - Number(a.sibling) || a.priority - b.priority);
    return this.queue.filter((w) => this.hasRoom(w.want)).reduce<Waiter | undefined>((a, b) => (a && order(a.want, b.want) <= 0 ? a : b), undefined);
  }

  /** A slot, at once while one is free; else in order. After the longest wait a request is refused, and a further answer is overdue. */
  private slot(signal: AbortSignal, want: Want): Promise<void> {
    if (signal.aborted) return Promise.reject(signal.reason);
    if (this.hasRoom(want)) {
      this.take(want);
      return Promise.resolve();
    }
    const { rank, further } = want;
    if (!further && rank !== RANKS.background && this.queue.filter((w) => w.want.rank === rank && !w.want.further).length >= this.o.queueMax) {
      this.count.rejected429++;
      return Promise.reject(busy());
    }
    return new Promise((resolve, reject) => {
      const leave = () => {
        clearTimeout(timer);
        signal.removeEventListener("abort", gone);
        this.queue.splice(this.queue.indexOf(waiter), 1);
        for (const key of [want.organization, want.caller]) if (!this.queue.some((w) => w.want.organization === key || w.want.caller === key)) this.turns.delete(key);
      };
      const waiter: Waiter = {
        want,
        grant: () => {
          leave();
          this.take(want);
          resolve();
        },
      };
      const gone = () => {
        leave();
        reject(signal.reason);
      };
      const timer = setTimeout(() => {
        if (further) return void (want.overdue = true);
        leave();
        this.count.rejected429++;
        reject(busy());
      }, !further && rank === RANKS.background ? PATIENCE_MS : this.o.queueWaitMs);
      signal.addEventListener("abort", gone, { once: true });
      this.join(want);
      this.queue.push(waiter);
    });
  }

  private free({ low }: Want): void {
    this.active--;
    if (low) this.lowActive--;
    for (let next = this.next(); next; next = this.next()) next.grant();
  }

  // ---- Where a conversation lives

  /** The login that holds the longest known prefix of the conversation. */
  private homeOf(g: Generation): { login: string; loose: boolean } | undefined {
    for (const key of g.affinity) {
      const home = this.homes.get(key);
      if (home && home.until > this.o.now()) return { login: home.login, loose: key === g.loose };
      if (home) this.homes.delete(key);
    }
    return undefined;
  }

  private remember(g: Generation, login: string): void {
    const until = this.o.now() + this.o.affinityTtlMs[g.spec.cacheTtl];
    for (const key of g.remember) {
      this.homes.delete(key);
      this.homes.set(key, { login, until });
    }
    while (this.homes.size > this.o.affinityMax) this.homes.delete(this.homes.keys().next().value as string);
  }

  // ---- What the models taught

  /** The countries the provider has refused as a place to search from. */
  private countries = new Set<string>();

  /** The body with everything its model asked for; fields left out are named in g.ignored. */
  private adapted(g: Generation, applied: Set<string>): ProviderBody {
    const known = this.learned.get(g.spec.model);
    const placeless = withoutCountry(g.spec.body, this.countries);
    if (placeless && !g.ignored.includes("web_search_options.user_location")) g.ignored.push("web_search_options.user_location");
    let body = placeless ?? g.spec.body;
    for (const a of known ? ADAPTATIONS.filter((x) => known.has(x.name)) : []) {
      const changed = a.apply(body);
      if (!changed) continue;
      body = changed;
      applied.add(a.name);
      if (a.ignored && !g.ignored.includes(a.ignored)) g.ignored.push(a.ignored);
    }
    return body;
  }

  /** True when the refusal names something that can be left out or said otherwise, and this body did not do so yet. */
  private learn(model: string, text: string, body: ProviderBody, applied: Set<string>): boolean {
    const country = COUNTRY.exec(text)?.[1];
    // others may have learned it since this one was sent
    if (country && withoutCountry(body, new Set([country]))) {
      this.countries.add(country);
      return true;
    }
    if (/^[`'"]?(messages|tools|tool_choice|system|stop_sequences)\b/.test(text)) return false; // about the caller's own words
    const a = ADAPTATIONS.find((x) => !applied.has(x.name) && x.says.test(text) && x.apply(body) !== undefined);
    if (!a) return false;
    const known = this.learned.get(model) ?? new Set();
    this.learned.set(model, known.add(a.name));
    return true;
  }
}

/** What the answers of one generation have in common. */
interface Shared {
  g: Generation;
  sink?: Sink;
  all: AbortSignal;
  /** The login that holds the cache of this very request. */
  home?: string;
}
