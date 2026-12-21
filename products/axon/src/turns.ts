// The turn chain: one upstream run kept open across HTTP requests while the
// caller's tool calls are outstanding. A run is never reused for another
// conversation.
import { DEFAULTS } from "./config.js";
import { render, textOf } from "./transcript.js";
import type { ImageType, PromptPart, Upstream, UpstreamEvent, UpstreamRun, UpstreamTool, Usage } from "./upstream.js";
import type { ChatCompletionRequest, ChatCompletionUsage, ChatMessage, ToolCall } from "./types/openai.js";

/**
 * Receives the upstream events of one step as they arrive (rule 7): role()
 * once, before the first delta; then text and tool-call deltas. The finish
 * and usage chunks are written from the StepResult.
 */
export interface StepSink {
  role(): void;
  text(delta: string): void;
  toolStart(index: number, id: string, name: string): void;
  toolArgs(index: number, json: string): void;
}

export interface StepResult {
  text: string;
  toolCalls: ToolCall[];
  finishReason: "stop" | "tool_calls" | "length" | "content_filter";
  usage: ChatCompletionUsage;
  emulated: string[];
}

export class HttpError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
    public retryAfter?: number,
  ) {
    super(message);
  }
}

/** The caller went away during a step; its chain is closed. Nothing is answered. */
export class Disconnected extends Error {
  constructor() {
    super("the caller closed the connection");
  }
}

export interface TurnManager {
  /**
   * Answers one chat completion request; throws HttpError. A sink receives the
   * deltas as they arrive; when signal aborts, the chain is closed and the step
   * throws Disconnected.
   */
  step(req: ChatCompletionRequest, organization: string, sink?: StepSink, signal?: AbortSignal): Promise<StepResult>;
  stats(): { active: number; parked: number; queued: number };
  counters(): Counters;
  /** Refuses new steps, answers every queued request and closes every chain. */
  shutdown(): Promise<void>;
}

/**
 * Since the start of the process (GET /stats): every request, resumed chains, new chains given
 * a transcript, 429s of the queue, and steps ended by a run error (rule 8) or the time-out.
 */
export interface Counters { requests: number; resumed: number; replayed: number; rejected429: number; upstreamErrors: number }

export interface TurnsOptions {
  upstream: Upstream;
  /** Upstream model name to the kit's model value. */
  modelMap: Record<string, string>;
  /** Longest wait for tool results before a parked run is closed. */
  parkTtlMs: number;
  /** The limits of config.ts; each one left out is its default. */
  maxActive?: number;
  maxParked?: number;
  queueMax?: number;
  queueWaitMs?: number;
  stepTimeoutMs?: number;
  /** The access token passed to each run; empty until the credential owner sets it. */
  accessToken?: () => string;
  /**
   * The pool of logins (src/pool.ts): the login and access token of each new run, and the
   * upstream errors of its runs. A new run that fails with 429 or a rejected credential before
   * anything reached the caller is started again on another login, up to once per login.
   */
  logins?: Logins;
}

export interface Logins {
  readonly size: number;
  acquire(): { name: string; token: string };
  failed(name: string, token: string, status?: number): void;
}

export const DEFAULT_SYSTEM_PROMPT = "You are a helpful assistant.";
export const NOT_EXECUTED = "Not executed: one tool call per step is allowed. Call it again if it is still needed.";
export const MAX_TOOL_NAME = 56;
/** At most this many image parts in one request. */
export const MAX_IMAGES = 16;
/**
 * The longest base64 data of one image, in the upstream's meaning: maxBase64Size 5242880 of the
 * image limits in the CLI that the agent kit of package.json bundles (kit 0.3.220, CLI 2.1.220),
 * which counts the base64 text and not the decoded bytes.
 */
export const MAX_IMAGE_BASE64 = 5 * 1024 * 1024;
/**
 * The body limit of a chat completion request: Fastify's default of 1 MiB, the limit every
 * request had before images, and each image at its limit with 1 KiB for its part's JSON.
 */
export const MAX_BODY_BYTES = 1024 * 1024 + MAX_IMAGES * (MAX_IMAGE_BASE64 + 1024);

const IMAGE_TYPES = new Set<string>(["image/png", "image/jpeg", "image/webp"]);
const DATA_URL = /^data:([a-z]+\/[a-z0-9.+-]+);base64,/;
const BASE64 = /^[A-Za-z0-9+/]+={0,2}$/;

interface Chain {
  run: UpstreamRun;
  organization: string;
  /** Started with an output schema: the answer is the structured result of the run. */
  structured: boolean;
  state: "active" | "parked" | "closed";
  /** Tool calls returned to the caller and not yet answered. */
  pending: string[];
  /** Tool calls not returned; answered on resume with NOT_EXECUTED. */
  internal: string[];
  timer?: ReturnType<typeof setTimeout>;
  /** The login of the pool the run uses. */
  login?: { name: string; token: string };
  /** Something of this chain reached the caller's stream. */
  sent?: boolean;
}

const EFFORTS = new Set(["low", "medium", "high"]);

/** Rule 1: the longest run of tool messages at the end of the conversation. */
function trailingTools(messages: ChatMessage[]): ChatMessage[] {
  let i = messages.length;
  while (i > 0 && messages[i - 1].role === "tool") i--;
  return messages.slice(i);
}

/**
 * The system prompt: the caller's system messages joined with a blank line, and what is emulated by
 * instruction. A json_schema format is an instruction only beside tools; without tools it is the output schema.
 */
export function systemPrompt(req: ChatCompletionRequest, withTools: boolean): string {
  const parts = req.messages.filter((m) => m.role === "system").map((m) => textOf(m.content));
  let prompt = parts.length > 0 ? parts.join("\n\n") : DEFAULT_SYSTEM_PROMPT;
  const format = req.response_format;
  if (format?.type === "json_object") {
    prompt += "\n\nYou must respond with valid JSON only. No markdown, no explanation, just a JSON object.";
  } else if (format?.type === "json_schema" && withTools) {
    prompt += `\n\nYou must respond with valid JSON matching this schema:\n${JSON.stringify(format.json_schema, null, 2)}\nNo markdown, no explanation, just a JSON object matching the schema.`;
  }
  const named = namedTool(req.tool_choice);
  if (withTools && req.tool_choice === "required") {
    prompt += "\n\nYou must call one of the tools before you answer.";
  } else if (withTools && named !== undefined) {
    prompt += `\n\nYou must call the tool ${named}.`;
  }
  return prompt;
}

/** The function a tool_choice object names; undefined for a string, for null (the same as auto) and for an object that names none. */
function namedTool(choice: ChatCompletionRequest["tool_choice"]): string | undefined {
  if (choice === null || typeof choice !== "object") return undefined;
  const name = (choice as { function?: { name?: unknown } }).function?.name;
  return typeof name === "string" && name !== "" ? name : undefined;
}

/** What the request asks for that is emulated by instruction (the x-openova-emulated header). */
export function emulatedOf(req: ChatCompletionRequest): string[] {
  const choice = req.tool_choice;
  const withTools = Array.isArray(req.tools) && req.tools.length > 0;
  return withTools && (choice === "required" || namedTool(choice) !== undefined) ? ["tool_choice"] : [];
}

function isObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

/** The output schema of a run: the schema of a json_schema format when the run has no tools. */
export function outputSchemaOf(req: ChatCompletionRequest, withTools: boolean): Record<string, unknown> | undefined {
  const format = req.response_format;
  const schema = format?.type === "json_schema" ? format.json_schema?.schema : undefined;
  return !withTools && isObject(schema) ? schema : undefined;
}

function unsupported(message: string): HttpError {
  return new HttpError(400, "unsupported_content", message);
}

/** An image part as a run takes it. An image that cannot be passed as it is gets 400; a remote URL is never fetched. */
function imageOf(url: unknown): PromptPart {
  if (typeof url !== "string" || !url.startsWith("data:")) throw unsupported("an image must be a data: URL; remote images are not fetched");
  const m = DATA_URL.exec(url);
  if (!m || !IMAGE_TYPES.has(m[1])) throw unsupported("an image must be base64 data of type image/png, image/jpeg or image/webp");
  const data = url.slice(m[0].length);
  if (data.length > MAX_IMAGE_BASE64) throw unsupported(`an image may have at most ${MAX_IMAGE_BASE64} characters of base64 data`);
  if (data.length % 4 !== 0 || !BASE64.test(data)) throw unsupported("the data of an image is not base64");
  return { type: "image", mediaType: m[1] as ImageType, data };
}

/** A conversation that is more than one user message reaches a new run as a transcript. */
function replays(messages: ChatMessage[]): boolean {
  const conversation = messages.filter((m) => m.role !== "system");
  return conversation.length !== 1 || conversation[0].role !== "user";
}

/** The prompt: one user message as it is, its parts when it carries an image; any longer conversation as a transcript. */
export function promptOf(messages: ChatMessage[]): string | PromptPart[] {
  if (replays(messages)) return render(messages);
  const content = messages.filter((m) => m.role !== "system")[0].content;
  if (!Array.isArray(content) || content.every((p) => p.type === "text")) return textOf(content);
  return content.map((p): PromptPart => (p.type === "text" ? { type: "text", text: p.text } : imageOf(p.image_url?.url)));
}

/** Rule 6: the usage of the model messages of one step, in the contract's fields. */
function usageOf(u: Usage): ChatCompletionUsage {
  const prompt = u.input + u.cacheRead + u.cacheWrite;
  return {
    prompt_tokens: prompt,
    completion_tokens: u.output,
    total_tokens: prompt + u.output,
    prompt_tokens_details: { cached_tokens: u.cacheRead, cache_write_tokens: u.cacheWrite },
  };
}

function finishOf(stopReason: string): StepResult["finishReason"] {
  if (stopReason === "max_tokens") return "length";
  if (stopReason === "refusal") return "content_filter";
  return "stop";
}

/** Rule 8: an upstream error, as the contract's error. */
function upstreamError(error?: { status?: number; message: string }): HttpError {
  if (error?.status === 429) return new HttpError(429, "rate_limit_exceeded", "the upstream rate limit was hit", 30);
  if (error?.status === 401) return new HttpError(503, "simulation_credential_invalid", "the simulation credential was rejected");
  return new HttpError(502, "backend_error", "the backend failed");
}

/** Rule 3: the queue is full or the wait ran out. */
function busy(): HttpError {
  return new HttpError(429, "rate_limit_exceeded", "the backend is at capacity", 5);
}

/** A step refused or ended because Axon is shutting down. */
function shuttingDown(): HttpError {
  return new HttpError(502, "backend_error", "the backend is shutting down");
}

/** The step deadline ran out. */
class StepTimeout extends Error {}

interface Waiter {
  grant(): void;
  fail(err: Error): void;
}

export class Turns implements TurnManager {
  private chains = new Set<Chain>();
  private parked = new Map<string, Chain>();
  /** Parked chains, the oldest first. */
  private parkedChains = new Set<Chain>();
  /** Active slots taken: chains in state active, and requests granted a slot that start one. */
  private active = 0;
  private queue: Waiter[] = [];
  private stopping = false;
  private count: Counters = { requests: 0, resumed: 0, replayed: 0, rejected429: 0, upstreamErrors: 0 };
  private max: Required<Pick<TurnsOptions, "maxActive" | "maxParked" | "queueMax" | "queueWaitMs" | "stepTimeoutMs">>;

  constructor(private o: TurnsOptions) {
    this.max = { ...DEFAULTS, ...o };
  }

  async step(req: ChatCompletionRequest, organization: string, sink?: StepSink, signal?: AbortSignal): Promise<StepResult> {
    if (signal?.aborted) throw new Disconnected();
    this.count.requests++;
    if (this.stopping) throw shuttingDown();
    const { model, tools, images } = this.validate(req);
    let chain = this.resume(req, organization);
    const fresh = !chain;
    if (chain) {
      this.count.resumed++;
    } else {
      // An image reaches a run only as part of its first message; a transcript cannot carry one.
      if (images > 0 && replays(req.messages)) throw unsupported("an image is supported only in a request that is one user message");
      chain = await this.open(req, model, tools, organization, signal);
    }
    for (let attempt = 1; ; attempt++) {
      try {
        return await this.read(chain, req, emulatedOf(req), sink, signal);
      } catch (err) {
        // another login takes over a new run that its login could not serve, while the caller saw nothing
        const loginError = err instanceof HttpError && (err.status === 429 || err.code === "simulation_credential_invalid");
        if (!fresh || !loginError || chain.sent || !chain.login || attempt >= (this.o.logins?.size ?? 1)) throw err;
        chain = await this.open(req, model, tools, organization, signal);
      }
    }
  }

  /** A slot and a new chain in it. */
  private async open(req: ChatCompletionRequest, model: string, tools: UpstreamTool[], organization: string, signal?: AbortSignal): Promise<Chain> {
    await this.slot(signal);
    try {
      if (this.stopping) throw shuttingDown();
      return this.start(req, model, tools, organization);
    } catch (err) {
      this.release();
      throw err;
    }
  }

  stats(): { active: number; parked: number; queued: number } {
    return { active: this.active, parked: this.parkedChains.size, queued: this.queue.length };
  }

  counters(): Counters {
    return { ...this.count };
  }

  async shutdown(): Promise<void> {
    this.stopping = true;
    for (const w of [...this.queue]) w.fail(shuttingDown());
    await Promise.all([...this.chains].map((c) => this.close(c)));
  }

  /**
   * Rule 3: an active slot for a new chain. Taken at once while one is free and
   * nobody waits; otherwise the request waits in the queue, in order, up to
   * queueWaitMs. A full queue or a wait that runs out answers 429.
   */
  private slot(signal?: AbortSignal): Promise<void> {
    if (this.active < this.max.maxActive && this.queue.length === 0) {
      this.active++;
      return Promise.resolve();
    }
    if (this.queue.length >= this.max.queueMax) {
      this.count.rejected429++;
      return Promise.reject(busy());
    }
    return new Promise((resolve, reject) => {
      const leave = () => {
        clearTimeout(timer);
        signal?.removeEventListener("abort", gone);
        const i = this.queue.indexOf(waiter);
        if (i >= 0) this.queue.splice(i, 1);
      };
      const waiter: Waiter = {
        grant: () => {
          leave();
          this.active++;
          resolve();
        },
        fail: (err) => {
          leave();
          reject(err);
        },
      };
      const gone = () => waiter.fail(new Disconnected());
      const timer = setTimeout(() => {
        this.count.rejected429++;
        waiter.fail(busy());
      }, this.max.queueWaitMs);
      signal?.addEventListener("abort", gone, { once: true });
      this.queue.push(waiter);
    });
  }

  /** An active slot is free again: the first queued request takes it. */
  private release(): void {
    this.active--;
    while (this.active < this.max.maxActive && this.queue.length > 0) this.queue[0].grant();
  }

  private validate(req: ChatCompletionRequest): { model: string; tools: UpstreamTool[]; images: number } {
    if (!Array.isArray(req.messages) || req.messages.length === 0) {
      throw new HttpError(400, "invalid_request", "messages is required and must not be empty");
    }
    if (typeof req.model !== "string" || !Object.hasOwn(this.o.modelMap, req.model)) {
      throw new HttpError(404, "model_not_found", "model not found");
    }
    const model = this.o.modelMap[req.model];
    let images = 0;
    for (const m of req.messages) {
      for (const p of Array.isArray(m.content) ? m.content : []) {
        if (p?.type === "text") continue;
        if (p?.type !== "image_url") throw unsupported("only text and image_url parts are supported");
        if (m.role !== "user") throw unsupported("an image is supported only in a user message");
        if (++images > MAX_IMAGES) throw unsupported(`a request may carry at most ${MAX_IMAGES} images`);
        imageOf(p.image_url?.url);
      }
    }
    const format = req.response_format;
    if (format?.type === "json_schema" && !isObject(format.json_schema?.schema)) {
      throw new HttpError(400, "invalid_request", "response_format json_schema needs json_schema.schema, a JSON Schema object");
    }
    const tools: UpstreamTool[] = [];
    for (const t of req.tools ?? []) {
      if (typeof t?.function?.name !== "string" || t.function.name === "") {
        throw new HttpError(400, "invalid_request", "every tool needs a function name");
      }
      if (t.function.name.length > MAX_TOOL_NAME) {
        throw new HttpError(400, "tool_name_too_long", `a tool name may have at most ${MAX_TOOL_NAME} characters`);
      }
      tools.push({
        name: t.function.name,
        description: t.function.description,
        inputSchema: t.function.parameters ?? { type: "object" },
      });
    }
    const choice = req.tool_choice;
    if (choice !== null && typeof choice === "object" && namedTool(choice) === undefined) {
      throw new HttpError(400, "invalid_request", "a tool_choice object must name a function");
    }
    return { model, tools: req.tool_choice === "none" ? [] : tools, images };
  }

  /** Rule 2: the parked chain these tool results answer, moved to active (it does not queue); undefined when there is none. */
  private resume(req: ChatCompletionRequest, organization: string): Chain | undefined {
    const results = trailingTools(req.messages);
    const chain = results.map((m) => this.parked.get(m.tool_call_id ?? "")).find((c) => c !== undefined);
    if (!chain) return undefined;
    if (chain.organization !== organization) throw new HttpError(404, "model_not_found", "model not found");
    const byId = new Map(results.map((m) => [m.tool_call_id ?? "", textOf(m.content)]));
    const missing = chain.pending.filter((id) => !byId.has(id));
    if (missing.length > 0) {
      throw new HttpError(400, "missing_tool_results", `no tool result for: ${missing.join(", ")}`);
    }
    this.unpark(chain);
    chain.state = "active";
    this.active++;
    for (const id of chain.pending) chain.run.resolveTool(id, byId.get(id) as string);
    for (const id of chain.internal) chain.run.resolveTool(id, NOT_EXECUTED);
    chain.pending = [];
    chain.internal = [];
    return chain;
  }

  /** Rule 3: a new chain, one new upstream run. */
  private start(req: ChatCompletionRequest, model: string, tools: UpstreamTool[], organization: string): Chain {
    const effort = req.reasoning_effort;
    const outputSchema = outputSchemaOf(req, tools.length > 0);
    const login = this.o.logins?.acquire();
    const run = this.o.upstream.start({
      model,
      systemPrompt: systemPrompt(req, tools.length > 0),
      prompt: promptOf(req.messages),
      tools,
      effort: effort && EFFORTS.has(effort) ? (effort as "low" | "medium" | "high") : undefined,
      ...(outputSchema ? { outputSchema } : {}),
      accessToken: login?.token ?? this.o.accessToken?.() ?? "",
    });
    if (replays(req.messages)) this.count.replayed++;
    const chain: Chain = { run, organization, structured: outputSchema !== undefined, state: "active", pending: [], internal: [], login };
    this.chains.add(chain);
    return chain;
  }

  /** Rule 8, counted; a run closed by the shutdown is not an upstream error. */
  private failed(error?: { status?: number; message: string }, chain?: Chain): HttpError {
    if (this.stopping) return shuttingDown();
    this.count.upstreamErrors++;
    if (chain?.login && (error?.status === 429 || error?.status === 401)) this.o.logins?.failed(chain.login.name, chain.login.token, error.status);
    return upstreamError(error);
  }

  /**
   * The next upstream event. When the caller goes away first, the chain is
   * closed and the step throws Disconnected. When the step deadline runs out
   * first, the chain is closed and the step answers 504.
   */
  private async next(chain: Chain, deadline: AbortSignal, signal?: AbortSignal): Promise<UpstreamEvent> {
    let gone = () => {};
    let late = () => {};
    const stop = new Promise<never>((_, reject) => {
      gone = () => reject(new Disconnected());
      late = () => reject(new StepTimeout());
      if (signal?.aborted) gone();
      else if (deadline.aborted) late();
      else {
        signal?.addEventListener("abort", gone, { once: true });
        deadline.addEventListener("abort", late, { once: true });
      }
    });
    try {
      return await Promise.race([chain.run.next(), stop]);
    } catch (err) {
      if (err instanceof Disconnected) await this.close(chain);
      if (!(err instanceof StepTimeout)) throw err;
      void this.close(chain);
      this.count.upstreamErrors++;
      throw new HttpError(504, "backend_timeout", `the model step took longer than ${this.max.stepTimeoutMs} ms`);
    } finally {
      signal?.removeEventListener("abort", gone);
      deadline.removeEventListener("abort", late);
    }
  }

  /**
   * Rule 4: read upstream events until the model message ends. Rule 7: each
   * event reaches the sink as it arrives, the role first; an error before the
   * first delta is still answered with its own status. The whole step has one
   * deadline, stepTimeoutMs; it delays nothing. A chain with an output schema
   * answers the structured result of its run, as one content delta, and none of the model's text.
   */
  private async read(
    chain: Chain,
    req: ChatCompletionRequest,
    emulated: string[],
    sink?: StepSink,
    signal?: AbortSignal,
  ): Promise<StepResult> {
    const deadline = AbortSignal.timeout(this.max.stepTimeoutMs);
    const total: Usage = { input: 0, cacheRead: 0, cacheWrite: 0, output: 0 };
    let text = "";
    let opened = false;
    const open = () => {
      if (sink && !opened) {
        opened = true;
        chain.sent = true;
        sink.role();
      }
    };
    // With parallel_tool_calls false only the first call is returned, so only its deltas are sent.
    const sent = (index: number) => req.parallel_tool_calls !== false || index === 0;
    for (;;) {
      const e = await this.next(chain, deadline, signal);
      if (e.kind === "text_delta") {
        if (chain.structured) continue;
        text += e.text;
        if (sink && e.text !== "") {
          open();
          sink.text(e.text);
        }
      } else if (e.kind === "tool_start") {
        if (sink && sent(e.index)) {
          open();
          sink.toolStart(e.index, e.id, e.name);
        }
      } else if (e.kind === "tool_args_delta") {
        if (sink && sent(e.index)) {
          open();
          sink.toolArgs(e.index, e.json);
        }
      } else if (e.kind === "run_end") {
        void this.close(chain);
        if (!chain.structured || e.error) throw this.failed(e.error, chain);
        if (e.structured === undefined) throw this.failed({ message: "the run ended without a structured result" });
        const content = JSON.stringify(e.structured);
        open();
        sink?.text(content);
        return { text: content, toolCalls: [], finishReason: "stop", usage: usageOf(total), emulated };
      } else if (e.kind === "message_end") {
        total.input += e.usage.input;
        total.cacheRead += e.usage.cacheRead;
        total.cacheWrite += e.usage.cacheWrite;
        total.output += e.usage.output;
        // With an output schema the kit answers its own output tool, and asks the model again when the
        // result does not match; the result comes with the end of the run.
        if (chain.structured) continue;
        if (e.stopReason === "tool_use") {
          // A call to a tool outside the caller's list is answered by the kit itself; the model goes on.
          if (e.toolUses.length === 0) continue;
          const calls: ToolCall[] = e.toolUses.map((u) => ({
            id: u.id,
            type: "function",
            function: { name: u.name, arguments: JSON.stringify(u.input ?? {}) },
          }));
          const returned = req.parallel_tool_calls === false ? calls.slice(0, 1) : calls;
          this.park(chain, returned.map((c) => c.id), calls.slice(returned.length).map((c) => c.id));
          open();
          return { text, toolCalls: returned, finishReason: "tool_calls", usage: usageOf(total), emulated };
        }
        // The last model message. A tool use in it was cut off (max_tokens): its arguments are
        // incomplete, so it is not returned, and the run is closed at once because the kit may
        // wait for its result. Otherwise the step waits for the end of the run and its error.
        if (e.toolUses.length === 0) {
          let end = await this.next(chain, deadline, signal);
          while (end.kind !== "run_end") end = await this.next(chain, deadline, signal);
          if (end.error) {
            void this.close(chain);
            throw this.failed(end.error, chain);
          }
        }
        void this.close(chain);
        open();
        return { text, toolCalls: [], finishReason: finishOf(e.stopReason), usage: usageOf(total), emulated };
      }
    }
  }

  /** Frees the active slot; beyond maxParked the oldest parked chain is closed. */
  private park(chain: Chain, pending: string[], internal: string[]): void {
    chain.state = "parked";
    chain.pending = pending;
    chain.internal = internal;
    for (const id of pending) this.parked.set(id, chain);
    this.parkedChains.add(chain);
    const timer = setTimeout(() => void this.close(chain), this.o.parkTtlMs);
    if (typeof timer === "object" && typeof timer.unref === "function") timer.unref();
    chain.timer = timer;
    if (this.parkedChains.size > this.max.maxParked) void this.close(this.parkedChains.values().next().value as Chain);
    this.release();
  }

  private unpark(chain: Chain): void {
    if (chain.timer !== undefined) clearTimeout(chain.timer);
    chain.timer = undefined;
    for (const id of chain.pending) this.parked.delete(id);
    this.parkedChains.delete(chain);
  }

  /** Resolves once the run is interrupted. An active chain frees its slot at once. */
  private close(chain: Chain): Promise<void> {
    if (chain.state === "closed") return Promise.resolve();
    const active = chain.state === "active";
    this.unpark(chain);
    chain.state = "closed";
    this.chains.delete(chain);
    const closing = chain.run.close();
    if (active) this.release();
    return closing;
  }
}
