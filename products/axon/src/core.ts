// The seams of Axon. A route turns an OpenAI-shaped request into a Generation, the engine runs
// it on a login of the pool, and the upstream is one child of the agent kit that makes exactly one
// request to the provider. Nothing here holds a conversation: every request carries its own.

/** An error in the OpenAI shape. */
export class HttpError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
    public retryAfter?: number,
    /** The request field at fault, as OpenAI's `param`. */
    public param: string | null = null,
  ) {
    super(message);
  }
}

/** The caller went away; nothing is answered. */
export class Disconnected extends Error {
  constructor() {
    super("the caller closed the connection");
  }
}

export interface Usage { input: number; cacheRead: number; cacheWrite: number; output: number; reasoning: number }

export type CacheTtl = "5m" | "1h";

/** The provider's request body fields Axon sets (merged over the kit's own body). Its system text is separate. */
export interface ProviderBody {
  messages: ProviderMessage[];
  max_tokens: number;
  tools?: Record<string, unknown>[];
  tool_choice?: Record<string, unknown>;
  thinking?: Record<string, unknown>;
  output_config?: Record<string, unknown>;
  stop_sequences?: string[];
  temperature?: number;
  top_p?: number;
  top_k?: number;
}
/** "system" is an instruction of the operator that comes later; only some models take it. */
export interface ProviderMessage { role: "user" | "assistant" | "system"; content: Record<string, unknown>[] }

/** One provider request. */
export interface RunSpec { model: string; system: string; body: ProviderBody; cacheTtl: CacheTtl }

/**
 * The provider's own word on a login's windows, from the kit's rate-limit messages. With `family`
 * ("opus") it is about the models of that family alone: those whose name contains it.
 */
export interface LimitInfo { window: "five_hour" | "seven_day"; family?: string; utilization?: number; resetsAt?: number; rejected: boolean }

/** A search the provider ran while it answered; `error` when it failed. */
export interface WebSearch { id: string; query: string; sources: { url: string; title: string }[]; error?: string }

/** The source of a part of the answer's text, from `start` up to `end`. */
export interface Citation { start: number; end: number; url: string; title: string }

export type RunEvent =
  | { kind: "text"; text: string }
  | { kind: "reasoning"; text: string }
  | { kind: "tool_start"; index: number; id: string; name: string }
  | { kind: "tool_args"; index: number; json: string }
  | { kind: "search"; search: WebSearch }
  /** After the text it is about. */
  | { kind: "cited"; citation: Citation }
  | { kind: "limit"; info: LimitInfo }
  /** The prompt's exact counts, before the answer: what is known of a run that is cut or aborted. No delta. */
  | { kind: "usage"; usage: Usage }
  /** Exactly one of end / error comes last. */
  | { kind: "end"; stopReason: string; stopSequence: string | null; usage: Usage }
  | { kind: "error"; status?: number; message: string };

export interface Upstream {
  /** One provider request on the given access token, or on a key when its place is given; ends the child when iteration ends or signal aborts. */
  run(spec: RunSpec, token: string, signal: AbortSignal, key?: KeyPlace): AsyncIterable<RunEvent>;
  stats(): { warm: number; warmHits: number; coldStarts: number };
  close(): Promise<void>;
}

/** Who goes first when places are short: OpenAI's service_tier, and last a run that nobody waits for. */
export type Tier = "priority" | "default" | "flex" | "background";

/** What a route asks of the engine. */
export interface Generation {
  /** The real model name (already mapped from the served name). */
  spec: RunSpec;
  /** How many independent answers (OpenAI n). */
  n: number;
  /**
   * Keys of the conversation, longest prefix first: the login that last served one of them holds
   * its cache. `remember` is recorded for the login that serves this request.
   */
  affinity: string[];
  /** The one of the keys that many conversations may share (prompt_cache_key, or the system text and tools): it asks for a login only while that is no busier. */
  loose?: string;
  remember: string[];
  /** Stop strings the provider cannot take (white space only, or past its limit); cut by the engine. */
  localStops: string[];
  includeStop: boolean;
  /** "fences": strip a Markdown fence around the whole answer; "choice": the answer is {"choice": x}, answer x. */
  unwrap?: "fences" | "choice";
  /** Absent: default. */
  tier?: Tier;
  /** vLLM's priority: of one caller's requests of one tier the lower goes first. Absent: 0. */
  priority?: number;
  /** Whom it is for: the organizations take turns, and so do the callers of one (its keys and agents). */
  organization?: string;
  principal?: string;
  /** Part of a request that is answered already: it is not refused for want of a place. */
  further?: boolean;
  /** Names of the tools of type "custom": the arguments of their calls hold a text (see custom.ts). */
  custom?: string[];
  /** Fields honoured only in part, or not at all; named in response header x-openova-emulated / x-openova-ignored. */
  emulated: string[];
  ignored: string[];
}

export interface AnswerToolCall { id: string; name: string; arguments: string }

export interface Answer {
  text: string;
  reasoning: string;
  toolCalls: AnswerToolCall[];
  /** Only of an answer that searched the web. */
  searches?: WebSearch[];
  citations?: Citation[];
  finishReason: "stop" | "length" | "tool_calls" | "content_filter";
  /** The stop string that ended the answer, when one did (vLLM stop_reason). */
  stopReason: string | null;
  usage: Usage;
}

/** Receives deltas of answer `choice` as they arrive. Nothing but start() is called before the first real delta. */
export interface Sink {
  /** What it is told goes nowhere: until done() another run may take the place of one that failed. */
  unheard?: boolean;
  /** The first answer has left the queue. It may come again, when the request is asked anew. */
  start?(): void;
  text(choice: number, delta: string): void;
  reasoning(choice: number, delta: string): void;
  toolStart(choice: number, index: number, id: string, name: string): void;
  toolArgs(choice: number, index: number, json: string): void;
  /** A web search of the provider has ended; the text goes on. */
  searched?(choice: number, search: WebSearch): void;
  /** What was cited in the text so far; done() tells it all again. */
  cited?(choice: number, citation: Citation): void;
  /** Answer `choice` is complete. */
  done(choice: number, answer: Answer): void;
}

export interface EngineStats {
  active: number; queued: number; maxActive: number;
  warm: number; warmHits: number; coldStarts: number;
  requests: number; answered: number; rejected429: number; upstreamErrors: number; failovers: number;
  affinityHits: number; affinityMisses: number;
  tokens: Usage;
}

export interface Engine {
  /** Answers one generation, all n answers; throws HttpError or Disconnected. */
  generate(g: Generation, sink?: Sink, signal?: AbortSignal): Promise<Answer[]>;
  stats(): EngineStats;
  shutdown(): Promise<void>;
}

/** Where the key of a login is used, when the login is a key of the provider's API and not a sign-in. */
export type KeyPlace = { platform: "anthropic" } | { platform: "aws"; region: string; workspaceId: string };

/** What more is known of a login's refusal. */
export interface Why {
  /** Its account has nothing left to spend: until this time, or Infinity when the provider named none. */
  spentUntil?: number;
  /** The request may as well be the reason: the login goes on, and this is only logged. */
  doubtful?: boolean;
  /** The provider's words, for the log; without the token. */
  said?: string;
}

/** What one run gets of its login. `key` is set when the token is a key. */
export interface Given { name: string; token: string; key?: KeyPlace }

/** The pool as the engine sees it. */
export interface Logins {
  readonly size: number;
  /**
   * prefer: the login holding the conversation's cache; taken while it is usable and not far busier
   * than the others; with loose, only while its load is level with theirs. exclude: logins already tried. model: passes over logins whose limit for it is used up.
   */
  acquire(o?: { prefer?: string; loose?: boolean; exclude?: ReadonlySet<string>; model?: string; keysOnly?: boolean }): Given;
  /** One run of a login ended (whatever the outcome). */
  release(name: string): void;
  /** A run showed that the login itself cannot serve (401, 403, 429), not only this request. */
  failed(name: string, token: string, status?: number, model?: string, why?: Why): void;
  observe(name: string, info: LimitInfo): void;
}
