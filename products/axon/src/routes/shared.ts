// What the generation routes share: reading the request, running the engine, writing the stream.
import type { FastifyReply, FastifyRequest } from "fastify";
import { createHash, randomBytes } from "node:crypto";
import { type Answer, type CacheTtl, type Citation, Disconnected, type Engine, type Generation, HttpError, type Sink } from "../core.js";
import { errorBody, toHttpError } from "../http.js";
import type { Metrics } from "../metrics.js";
import { LruStore, type ResponseStore } from "../store.js";
import { chatToGeneration } from "../translate.js";

export interface RouteDeps {
  engine: Engine;
  ctx: { modelMap: Record<string, string>; cacheTtl: CacheTtl; defaultMaxTokens: number };
  /** What the callers have kept: responses, chat completions, files. Left out = in memory. */
  store?: ResponseStore;
  metrics?: Metrics;
  /** The context window told by /v1/models. */
  maxModelLen?: number;
}

export type Json = Record<string, unknown>;

export const isObject = (v: unknown): v is Json => typeof v === "object" && v !== null && !Array.isArray(v);

export const bad = (message: string, param: string | null, code = "invalid_request") => new HttpError(400, code, message, undefined, param);

export const nowSeconds = () => Math.floor(Date.now() / 1000);

export const newId = (prefix: string) => prefix + randomBytes(16).toString("hex");

export function bodyOf(request: FastifyRequest): Json {
  if (!isObject(request.body)) throw bad("The request body must be a JSON object.", null);
  return request.body;
}

export function organizationOf(request: FastifyRequest): string {
  const header = request.headers["x-openova-organization"];
  return typeof header === "string" ? header : "";
}

/** The one store of all routes. */
export const storeOf = (deps: RouteDeps): ResponseStore => (deps.store ??= new LruStore({ maxBytes: 64 * 1024 * 1024, ttlMs: 86400000 }));

/** An optional boolean field; null counts as absent, as at OpenAI. */
export function flag(body: Json, field: string, otherwise = false): boolean {
  const value = body[field] ?? otherwise;
  if (typeof value !== "boolean") throw bad(`Invalid type for '${field}': expected a boolean.`, field);
  return value;
}

/** stream and stream_options of the chat and completions routes. */
export function streamOf(body: Json): { stream: boolean; includeUsage: boolean; continuous: boolean } {
  const stream = flag(body, "stream");
  const options = body.stream_options ?? undefined;
  if (options === undefined) return { stream, includeUsage: false, continuous: false };
  if (!isObject(options)) throw bad("Invalid type for 'stream_options': expected an object.", "stream_options");
  if (!stream) throw bad("The 'stream_options' parameter is only allowed when 'stream' is enabled.", "stream_options");
  for (const key of ["include_usage", "continuous_usage_stats", "include_obfuscation"]) {
    if (typeof (options[key] ?? false) !== "boolean") throw bad(`Invalid type for 'stream_options.${key}': expected a boolean.`, `stream_options.${key}`);
  }
  const includeUsage = options.include_usage === true;
  return { stream, includeUsage, continuous: includeUsage && options.continuous_usage_stats === true };
}

/** Metadata as OpenAI takes it: up to 16 pairs of strings. */
export function metadataOf(value: unknown): Json {
  if (value === undefined || value === null) return {};
  if (!isObject(value)) throw bad("Invalid type for 'metadata': expected an object.", "metadata");
  const pairs = Object.entries(value);
  if (pairs.length > 16) throw bad("Invalid 'metadata': at most 16 pairs.", "metadata");
  for (const [k, v] of pairs) {
    if (k.length > 64 || typeof v !== "string" || v.length > 512) throw bad("Invalid 'metadata': keys of at most 64 characters, values strings of at most 512.", "metadata");
  }
  return value;
}

/** The request in chat form as a Generation, with the fields no chat rule looks at checked. */
export function toGeneration(deps: RouteDeps, request: FastifyRequest, chat: Json): Generation {
  for (const field of ["user", "safety_identifier", "service_tier"]) {
    if (typeof (chat[field] ?? "") !== "string") throw bad(`Invalid type for '${field}': expected a string.`, field);
  }
  metadataOf(chat.metadata);
  const organization = organizationOf(request);
  const principal = `${request.headers["x-openova-principal-kind"] ?? ""}/${request.headers["x-openova-principal"] ?? ""}`;
  return { ...chatToGeneration(chat as never, { ...deps.ctx, organization }), organization, principal };
}

/** The same for every answer of one model map, as OpenAI's names one back-end configuration. */
export function fingerprint(modelMap: Record<string, string>): string {
  const entries = Object.entries(modelMap).sort(([a], [b]) => (a < b ? -1 : 1));
  return `fp_${createHash("sha256").update(JSON.stringify(entries)).digest("hex").slice(0, 10)}`;
}

/** The context of a model in tokens, unless the operator says otherwise. */
export const DEFAULT_MODEL_LEN = 200000;

export interface Tokens { prompt: number; cached: number; written: number; completion: number; reasoning: number }

/** The answers of one prompt: the prompt counts once (choice 0), the output of every answer. */
export function tokensOf(answers: Answer[]): Tokens {
  const p = answers[0]?.usage ?? { input: 0, cacheRead: 0, cacheWrite: 0 };
  const t = { prompt: p.input + p.cacheRead + p.cacheWrite, cached: p.cacheRead, written: p.cacheWrite, completion: 0, reasoning: 0 };
  for (const a of answers) {
    t.completion += a.usage.output;
    t.reasoning += a.usage.reasoning;
  }
  return t;
}

/** The usage object of chat and completions. */
export function usageOf(t: Tokens) {
  return {
    prompt_tokens: t.prompt,
    completion_tokens: t.completion,
    total_tokens: t.prompt + t.completion,
    prompt_tokens_details: { cached_tokens: t.cached, cache_write_tokens: t.written, audio_tokens: 0 },
    completion_tokens_details: { reasoning_tokens: t.reasoning, audio_tokens: 0, accepted_prediction_tokens: 0, rejected_prediction_tokens: 0 },
  };
}

/** Aborts when the caller closes the connection before the answer is written. */
export function callerGone(reply: FastifyReply): AbortController {
  const gone = new AbortController();
  const check = () => {
    if (!reply.raw.writableFinished) gone.abort();
  };
  reply.raw.on("close", check);
  if (reply.raw.destroyed) check();
  return gone;
}

/** x-openova-emulated / x-openova-ignored: the fields honoured in part or not at all. */
export function honesty(gs: Generation[]): Record<string, string> {
  const names = (pick: (g: Generation) => string[]) => [...new Set(gs.flatMap(pick))].filter((n) => /^[\w.[\]-]+$/.test(n)).join(",");
  const emulated = names((g) => g.emulated);
  const ignored = names((g) => g.ignored);
  return { ...(emulated && { "x-openova-emulated": emulated }), ...(ignored && { "x-openova-ignored": ignored }) };
}

/**
 * Runs one generation with the measures taken, and evens out what the sink sees: tool calls are
 * numbered 0.. per choice, empty deltas are left out, and what the finished answer has beyond the
 * deltas (an answer the engine held back whole, the "{}" of a call without arguments) follows as
 * a last delta. done() comes for every choice.
 */
export async function run(deps: RouteDeps, model: string, g: Generation, sink: Sink, signal: AbortSignal): Promise<Answer[]> {
  const measure = deps.metrics?.begin(model);
  interface Seen { text: number; reasoning: number; tools: Map<number, { index: number; id: string; args: number }>; done: boolean }
  const all = new Map<number, Seen>();
  const seen = (choice: number) => {
    let s = all.get(choice);
    if (!s) all.set(choice, (s = { text: 0, reasoning: 0, tools: new Map(), done: false }));
    return s;
  };
  const text = (kind: "text" | "reasoning") => (choice: number, delta: string) => {
    if (delta === "") return;
    measure?.first();
    seen(choice)[kind] += delta.length;
    sink[kind](choice, delta);
  };
  const even: Sink = {
    unheard: sink.unheard,
    start: () => sink.start?.(),
    // the engine asks whether there is one: an answer that nobody was told of can still be asked anew
    searched: sink.searched && ((choice, search) => sink.searched!(choice, search)),
    cited: sink.cited && ((choice, citation) => sink.cited!(choice, citation)),
    text: text("text"),
    reasoning: text("reasoning"),
    toolStart(choice, index, id, name) {
      measure?.first();
      const { tools } = seen(choice);
      const tool = { index: tools.size, id, args: 0 };
      tools.set(index, tool);
      sink.toolStart(choice, tool.index, id, name);
    },
    toolArgs(choice, index, json) {
      const tool = seen(choice).tools.get(index);
      if (!tool || json === "") return;
      tool.args += json.length;
      sink.toolArgs(choice, tool.index, json);
    },
    done(choice, answer) {
      const s = seen(choice);
      if (s.done) return;
      s.done = true;
      measure?.first();
      if (answer.reasoning.length > s.reasoning) sink.reasoning(choice, answer.reasoning.slice(s.reasoning));
      if (answer.text.length > s.text) sink.text(choice, answer.text.slice(s.text));
      const tools = [...s.tools.values()];
      for (const call of answer.toolCalls) {
        let tool = tools.find((t) => t.id === call.id);
        if (!tool) {
          tools.push((tool = { index: tools.length, id: call.id, args: 0 }));
          sink.toolStart(choice, tool.index, call.id, call.name);
        }
        if (call.arguments.length > tool.args) sink.toolArgs(choice, tool.index, call.arguments.slice(tool.args));
      }
      sink.done(choice, answer);
    },
  };
  try {
    const answers = await deps.engine.generate(g, even, signal);
    answers.forEach((a, i) => even.done(i, a));
    measure?.answered(answers);
    return answers;
  } catch (err) {
    measure?.failed(err);
    throw err;
  }
}

/** The place of a citation as OpenAI counts it: in code points, not in UTF-16 units. */
export function placeOf(text: string, { start, end }: Pick<Citation, "start" | "end">): { start_index: number; end_index: number } {
  const start_index = [...text.slice(0, start)].length;
  return { start_index, end_index: start_index + [...text.slice(start, end)].length };
}

/** For an answer sent whole. */
export const silent: Sink = { unheard: true, text() {}, reasoning() {}, toolStart() {}, toolArgs() {}, done() {} };

/** A caller that reads this much slower than the answer comes is cut off, so that it cannot fill the memory. */
export const MAX_UNREAD = 16 * 1024 * 1024;
/** And one that does not take the rest of a finished stream within this time. */
export const DRAIN_MS = 60000;

/**
 * Server-sent events. The response opens at the first event, so an error that comes first still
 * gets its own status, and the headers name what the engine learned until then.
 */
export class Events {
  opened = false;

  constructor(private reply: FastifyReply, private headers: () => Record<string, string>, private drainMs = DRAIN_MS) {}

  send(data: unknown, event?: string): void {
    this.write(`${event ? `event: ${event}\n` : ""}data: ${typeof data === "string" ? data : JSON.stringify(data)}\n\n`);
  }

  end(): void {
    const raw = this.reply.raw;
    this.open();
    if (raw.destroyed || raw.writableEnded) return;
    const timer = setTimeout(() => raw.destroy(), this.drainMs);
    timer.unref();
    raw.once("close", () => clearTimeout(timer));
    raw.once("finish", () => clearTimeout(timer));
    raw.end();
  }

  private open(): void {
    if (this.opened) return;
    this.opened = true;
    const set = this.reply.getHeaders() as Record<string, string>;
    const ms = String(Math.round(this.reply.elapsedTime));
    this.reply.hijack();
    if (this.reply.raw.destroyed) return;
    this.reply.raw.writeHead(200, { ...set, "openai-processing-ms": ms, "content-type": "text/event-stream; charset=utf-8", "cache-control": "no-cache", ...this.headers() });
  }

  private write(chunk: string): void {
    this.open();
    const raw = this.reply.raw;
    if (raw.destroyed || raw.writableEnded) return;
    raw.write(chunk);
    if (raw.writableLength > MAX_UNREAD) raw.destroy();
  }
}

/** A value of the caller for a message: any but a string is told by its kind. */
export const shown = (value: unknown): string => JSON.stringify(typeof value === "string" ? value.slice(0, 64) : typeof value);

/** An error after the stream opened: told to `tell`, then the stream ends. Before that it is thrown on, with its own status. */
export function failStream(events: Events | undefined, err: unknown, request: FastifyRequest, reply: FastifyReply, tell?: (err: HttpError) => void): void {
  if (!events?.opened) throw err;
  if (err instanceof Disconnected) return void reply.raw.destroy();
  if (!(err instanceof HttpError)) request.log.error(err);
  const error = toHttpError(err);
  if (tell) tell(error);
  else events.send(errorBody(error));
  events.end();
}
