// The Responses API over the chat rules: items in, items out. A kept response holds only its own
// items; previous_response_id walks the chain, so the prompt of turn k is a prefix of turn k+1's
// and the provider's cache carries over.
import type { FastifyInstance, FastifyRequest } from "fastify";
import { randomBytes } from "node:crypto";
import { type Answer, HttpError, type Sink } from "../core.js";
import { LruStore, type ResponseStore } from "../store.js";
import { MAX_BODY_BYTES, normalizeSchema } from "../translate.js";
import { bad, bodyOf, callerGone, Events, failStream, flag, honesty, isObject, type Json, metadataOf, nowSeconds, organizationOf, type RouteDeps, run, toGeneration, tokensOf } from "./shared.js";

/** A normalised item: plain JSON, always with an id. */
type Item = Json & { type: string; id: string };

/** What the store keeps of one response. */
interface Kept { response: Json; input: Item[] }

const unsupported = (message: string, param: string) => bad(message, param, "unsupported_parameter");

// ── Ids ──────────────────────────────────────────────────────────────
// An item id holds the id of its response, so an item_reference is found without an index.

const RESPONSE_ID = /^resp_[0-9a-f]{48}$/;
const ITEM_ID = /^[a-z]+_([0-9a-f]{48})[0-9a-f]{6}$/;
/** Input items are numbered from here, output items from 0. */
const INPUT = 0x800000;

const PREFIX: Record<string, string> = { message: "msg", function_call: "fc", function_call_output: "fco", reasoning: "rs" };
const itemId = (response: string, type: string, n: number) => `${PREFIX[type]}_${response.slice(5)}${n.toString(16).padStart(6, "0")}`;

// ── Input items ──────────────────────────────────────────────────────

const ROLES = ["user", "assistant", "system", "developer"];

function text(value: unknown, param: string): string {
  if (typeof value !== "string") throw bad(`Invalid type for '${param}': expected a string.`, param);
  return value;
}

function contentPart(part: unknown, param: string, assistant: boolean): Json {
  if (!isObject(part)) throw bad(`Invalid type for '${param}': expected an object.`, param);
  switch (part.type) {
    case "input_text":
    case "output_text":
    case "text":
      return assistant
        ? { type: "output_text", text: text(part.text, `${param}.text`), annotations: [], logprobs: [] }
        : { type: "input_text", text: text(part.text, `${param}.text`) };
    case "refusal":
      if (!assistant) break;
      return { type: "refusal", refusal: text(part.refusal, `${param}.refusal`) };
    case "input_image": {
      if (part.file_id !== undefined && part.file_id !== null) throw bad("'file_id' is not supported: send the image in 'image_url'.", `${param}.file_id`, "unsupported_content");
      return { type: "input_image", detail: text(part.detail ?? "auto", `${param}.detail`), image_url: text(part.image_url, `${param}.image_url`) };
    }
    case "input_file": {
      if (part.file_id !== undefined && part.file_id !== null) throw bad("'file_id' is not supported: send the file in 'file_data' or 'file_url'.", `${param}.file_id`, "unsupported_content");
      const filename = part.filename === undefined || part.filename === null ? {} : { filename: text(part.filename, `${param}.filename`) };
      if (part.file_url !== undefined && part.file_url !== null) return { type: "input_file", ...filename, file_url: text(part.file_url, `${param}.file_url`) };
      return { type: "input_file", ...filename, file_data: text(part.file_data, `${param}.file_data`) };
    }
    case "input_audio":
      throw bad("Audio input is not supported.", `${param}.type`, "unsupported_content");
  }
  throw bad(`Invalid value for '${param}.type': ${JSON.stringify(String(part.type).slice(0, 64))}.`, `${param}.type`);
}

function content(value: unknown, param: string, assistant = false): Json[] {
  if (typeof value === "string") return [contentPart({ type: "text", text: value }, param, assistant)];
  if (!Array.isArray(value)) throw bad(`Invalid type for '${param}': expected a string or an array of content parts.`, param);
  return value.map((part, i) => contentPart(part, `${param}[${i}]`, assistant));
}

/** One item of `input` checked and normalised; a reference comes back as { type: "item_reference" }. */
function inputItem(raw: unknown, param: string, id: (type: string) => string): Item {
  if (!isObject(raw)) throw bad(`Invalid type for '${param}': expected an object.`, param);
  const type = (raw.type ?? (raw.role !== undefined ? "message" : raw.id !== undefined ? "item_reference" : undefined)) as string;
  const own = (kind: string) => (raw.id === undefined || raw.id === null ? id(kind) : text(raw.id, `${param}.id`));
  switch (type) {
    case "message": {
      if (!ROLES.includes(raw.role as string)) throw bad(`Invalid value for '${param}.role': supported values are 'user', 'assistant', 'system' and 'developer'.`, `${param}.role`);
      return { id: own(type), type, status: "completed", role: raw.role, content: content(raw.content, `${param}.content`, raw.role === "assistant") };
    }
    case "function_call":
      return { id: own(type), type, status: "completed", arguments: text(raw.arguments ?? "", `${param}.arguments`), call_id: text(raw.call_id, `${param}.call_id`), name: text(raw.name, `${param}.name`) };
    case "function_call_output": {
      const output = typeof raw.output === "string" ? raw.output : content(raw.output, `${param}.output`);
      return { id: own(type), type, status: "completed", call_id: text(raw.call_id, `${param}.call_id`), output };
    }
    case "reasoning":
      return { id: own(type), type, summary: [] };
    case "item_reference":
      return { type, id: text(raw.id, `${param}.id`) };
  }
  throw bad(`Items of type ${JSON.stringify(String(type).slice(0, 64))} are not supported.`, `${param}.type`, type === undefined ? "invalid_request" : "unsupported_parameter");
}

// ── Items to chat messages ───────────────────────────────────────────

const chatPart = (p: Json): Json => {
  if (p.type === "input_image") return { type: "image_url", image_url: { url: p.image_url, detail: p.detail } };
  if (p.type === "input_file") return { type: "file", file: { filename: p.filename, file_data: p.file_data, file_url: p.file_url } };
  return p.type === "refusal" ? p : { type: "text", text: p.text };
};

/**
 * Assistant text and the calls after it are one assistant message, as chat has it. Items are linked
 * by call_id, not by place, and chat wants the outputs right after their calls: they are put there,
 * before what the caller sent in between. Deterministic, and since a request has the outputs of all
 * its calls, a longer list of items only adds to the messages of a shorter one.
 */
function toMessages(items: Item[]): Json[] {
  const messages: Json[] = [];
  /** By call id, the places of its outputs, the next one last. */
  const outputs = new Map<unknown, number[]>();
  for (let i = items.length - 1; i >= 0; i--) {
    if (items[i].type !== "function_call_output") continue;
    const places = outputs.get(items[i].call_id);
    if (places) places.push(i);
    else outputs.set(items[i].call_id, [i]);
  }
  const placed = new Set<number>();
  let open: unknown[] = [];
  const answerCalls = () => {
    for (const id of open) {
      const place = outputs.get(id)?.pop();
      if (place === undefined) throw bad(`No tool output found for function call ${String(id).slice(0, 80)}.`, "input", "missing_tool_results");
      placed.add(place);
      const { output } = items[place];
      messages.push({ role: "tool", tool_call_id: id, content: typeof output === "string" ? output : (output as Json[]).map(chatPart) });
    }
    open = [];
  };
  const assistant = (): Json => {
    const last = messages.at(-1);
    if (last?.role === "assistant") return last;
    const m: Json = { role: "assistant", content: null };
    messages.push(m);
    return m;
  };
  // Lists grow in place: a copy per item would make a long input quadratic.
  for (const [i, item] of items.entries()) {
    if (item.type === "function_call") {
      ((assistant().tool_calls ??= []) as Json[]).push({ id: item.call_id, type: "function", function: { name: item.name, arguments: item.arguments } });
      open.push(item.call_id);
    } else if (item.type === "function_call_output") {
      answerCalls();
      if (!placed.has(i)) throw bad(`No tool call found for function call output with call_id ${String(item.call_id).slice(0, 80)}.`, "input");
    } else if (item.type === "message" && item.role === "assistant") {
      const parts = (assistant().content ??= []) as Json[];
      for (const p of item.content as Json[]) parts.push(chatPart(p));
    } else if (item.type === "message") {
      answerCalls();
      messages.push({ role: item.role, content: (item.content as Json[]).map(chatPart) });
    }
  }
  answerCalls();
  return messages;
}

// ── Request ──────────────────────────────────────────────────────────

/** Every object closed and every property required, as OpenAI's strict mode has it. */
function strictReady(s: unknown): boolean {
  if (!isObject(s)) return false;
  const parts = (v: unknown) => (v === undefined ? [] : isObject(v) ? Object.values(v) : [undefined]);
  const all = [...parts(s.properties), ...parts(s.$defs), ...parts(s.definitions)];
  if (s.items !== undefined) all.push(s.items);
  if (s.anyOf !== undefined) all.push(...(Array.isArray(s.anyOf) ? s.anyOf : [undefined]));
  if (["type", "$ref", "anyOf", "enum", "const"].every((k) => s[k] === undefined)) return false;
  if (["oneOf", "allOf", "not", "patternProperties"].some((k) => s[k] !== undefined) || (s.additionalProperties ?? false) !== false) return false;
  const required = new Set(Array.isArray(s.required) ? s.required : []);
  return Object.keys(isObject(s.properties) ? s.properties : {}).every((k) => required.has(k)) && all.every(strictReady);
}

/** The provider's limits on the strict schemas of one request. */
const MAX_STRICT_TOOLS = 20;
const MAX_UNIONS = 16;

/**
 * A tool that does not say is strict when its schema allows it, as at OpenAI. Only while the whole
 * request is within the provider's limits: a tool that asked to be strict must not lose it to one
 * that did not.
 */
function settleStrict(tools: Json[], format: unknown): void {
  const unset = tools.filter((t) => t.strict === null);
  const fits = (t: Json) => {
    if (!isObject(t.parameters) || t.parameters.type !== "object" || !strictReady(t.parameters)) return false;
    try {
      return !normalizeSchema(t.parameters, "tools").open;
    } catch {
      return false; // The chat rules tell what is wrong with it.
    }
  };
  const ready = tools.length > MAX_STRICT_TOOLS ? [] : unset.filter(fits);
  const unions = ready.length === 0 ? 0 : (JSON.stringify([tools, format]).match(/"(anyOf|oneOf)":|"type":\[/g)?.length ?? 0);
  for (const t of unset) t.strict = unions <= MAX_UNIONS && ready.includes(t);
}

function toolsOf(tools: unknown, format: unknown): Json[] {
  if (tools === undefined || tools === null) return [];
  if (!Array.isArray(tools)) throw bad("Invalid type for 'tools': expected an array.", "tools");
  const all = tools.map((tool, i): Json => {
    if (!isObject(tool)) throw bad(`Invalid type for 'tools[${i}]': expected an object.`, `tools[${i}]`);
    if (tool.type !== "function") throw unsupported(`Tools of type ${JSON.stringify(String(tool.type).slice(0, 64))} are not supported: only 'function' is.`, `tools[${i}].type`);
    return { type: "function", description: tool.description ?? null, name: tool.name, parameters: tool.parameters ?? null, strict: tool.strict ?? null };
  });
  settleStrict(all, format);
  return all;
}

function chatToolChoice(choice: unknown): unknown {
  if (!isObject(choice)) return choice ?? undefined;
  const named = (c: unknown) => (isObject(c) && c.type === "function" ? { type: "function", function: { name: c.name } } : c);
  if (choice.type === "function") return named(choice);
  if (choice.type === "allowed_tools") return { type: "allowed_tools", allowed_tools: { mode: choice.mode, tools: Array.isArray(choice.tools) ? choice.tools.map(named) : choice.tools } };
  throw unsupported("'tool_choice' may name a function; built-in tools are not supported.", "tool_choice");
}

function chatFormat(format: unknown): unknown {
  if (format === undefined || format === null) return undefined;
  if (!isObject(format)) throw bad("Invalid type for 'text.format': expected an object.", "text.format");
  if (format.type !== "json_schema") return { type: format.type };
  text(format.name ?? "", "text.format.name");
  text(format.description ?? "", "text.format.description");
  if (typeof (format.strict ?? false) !== "boolean") throw bad("Invalid type for 'text.format.strict': expected a boolean.", "text.format.strict");
  if (!isObject(format.schema)) throw bad("Missing required parameter: 'text.format.schema'.", "text.format.schema");
  return { type: "json_schema", json_schema: { name: format.name, description: format.description ?? undefined, schema: format.schema, strict: format.strict ?? undefined } };
}

function objectOf(body: Json, field: string): Json {
  const value = body[field] ?? {};
  if (!isObject(value)) throw bad(`Invalid type for '${field}': expected an object.`, field);
  return value;
}

/** Passed on under their own name; the chat rules check them. */
const SAME = [
  "temperature", "top_p", "parallel_tool_calls", "user", "safety_identifier", "service_tier", "moderation", "prompt_cache_key", "prompt_cache_retention", "prompt_cache_options",
  "top_k", "min_p", "seed", "presence_penalty", "frequency_penalty", "repetition_penalty", "logit_bias", "stop", "include_stop_str_in_output", "stop_token_ids", "min_tokens", "ignore_eos",
  "priority", "structured_outputs", "chat_template_kwargs",
];
const SUMMARIES = ["auto", "concise", "detailed"];
const INCLUDES = /^(reasoning\.encrypted_content|message\.input_image\.image_url|file_search_call\.results|web_search_call\.(results|action\.sources)|computer_call_output\.output\.image_url|code_interpreter_call\.outputs)$/;

/** The name a chat field has here. */
const nameHere = (field: string) =>
  field
    .replace(/^messages.*/s, "input")
    .replace(/^(tools\[\d+\])\.function/, "$1")
    .replace(/^response_format\.json_schema/, "text.format")
    .replace(/^response_format/, "text.format")
    .replace(/^reasoning_effort/, "reasoning.effort")
    .replace(/^max(_completion)?_tokens/, "max_output_tokens");

function renamed(err: unknown): unknown {
  return err instanceof HttpError && err.param !== null ? new HttpError(err.status, err.code, err.message, err.retryAfter, nameHere(err.param)) : err;
}

// ── Output ───────────────────────────────────────────────────────────

/** Builds the output items from the deltas, and tells each step as an event of the typed stream. */
class Output implements Sink {
  readonly items: Item[] = [];
  /** The reasoning or message item that still grows. */
  private open?: Item;
  private tools = new Map<number, Item>();

  constructor(private id: string, private summary: boolean, private emit: (type: string, fields: Json) => void) {}

  reasoning(_choice: number, delta: string): void {
    if (this.open?.type !== "reasoning") {
      this.close("completed");
      this.open = this.add({ type: "reasoning", summary: [] });
      if (this.summary) {
        (this.open.summary as Json[]).push({ type: "summary_text", text: "" });
        this.tell("response.reasoning_summary_part.added", this.open, { summary_index: 0, part: { type: "summary_text", text: "" } });
      }
    }
    if (!this.summary) return;
    (this.open!.summary as { text: string }[])[0].text += delta;
    this.tell("response.reasoning_summary_text.delta", this.open!, { summary_index: 0, delta });
  }

  text(_choice: number, delta: string): void {
    if (this.open?.type !== "message") {
      this.close("completed");
      this.open = this.add({ type: "message", status: "in_progress", role: "assistant", content: [] });
      const part = { type: "output_text", annotations: [], logprobs: [], text: "" };
      this.tell("response.content_part.added", this.open, { content_index: 0, part: { ...part } });
      (this.open.content as Json[]).push(part);
    }
    if (delta === "") return;
    (this.open!.content as { text: string }[])[0].text += delta;
    this.tell("response.output_text.delta", this.open!, { content_index: 0, delta, logprobs: [] });
  }

  toolStart(_choice: number, index: number, call_id: string, name: string): void {
    this.close("completed");
    this.tools.set(index, this.add({ type: "function_call", status: "in_progress", arguments: "", call_id, name }));
  }

  toolArgs(_choice: number, index: number, delta: string): void {
    const item = this.tools.get(index);
    if (!item) return;
    item.arguments += delta;
    this.tell("response.function_call_arguments.delta", item, { delta });
  }

  done(_choice: number, a: Answer): void {
    // An answer always has a message or a call, even when the model said nothing.
    if (!this.items.some((i) => i.type !== "reasoning")) this.text(0, "");
    this.finish(a.finishReason === "length" || a.finishReason === "content_filter", new Set(a.toolCalls.map((c) => c.id)));
  }

  /** Closes what is open; a call that is not in `whole` was cut off. */
  finish(cut: boolean, whole: Set<unknown> = new Set()): void {
    this.close(cut ? "incomplete" : "completed");
    for (const item of this.tools.values()) {
      item.status = whole.has(item.call_id) ? "completed" : "incomplete";
      this.tell("response.function_call_arguments.done", item, { name: item.name, arguments: item.arguments });
      this.itemDone(item);
    }
    this.tools.clear();
  }

  private add(fields: Json & { type: string }): Item {
    const item = { id: itemId(this.id, fields.type, this.items.length), ...fields } as Item;
    this.items.push(item);
    this.emit("response.output_item.added", { output_index: this.items.length - 1, item: structuredClone(item) });
    return item;
  }

  private close(status: string): void {
    const item = this.open;
    if (!item) return;
    this.open = undefined;
    if (item.type === "reasoning") {
      const part = (item.summary as Json[])[0];
      if (part) {
        this.tell("response.reasoning_summary_text.done", item, { summary_index: 0, text: part.text });
        this.tell("response.reasoning_summary_part.done", item, { summary_index: 0, part });
      }
    } else {
      item.status = status;
      const part = (item.content as Json[])[0];
      this.tell("response.output_text.done", item, { content_index: 0, text: part.text, logprobs: [] });
      this.tell("response.content_part.done", item, { content_index: 0, part });
    }
    this.itemDone(item);
  }

  private itemDone(item: Item): void {
    this.emit("response.output_item.done", { output_index: this.items.indexOf(item), item });
  }

  private tell(type: string, item: Item, fields: Json): void {
    this.emit(type, { item_id: item.id, output_index: this.items.indexOf(item), ...fields });
  }
}

/** What later turns see of an output: a call that was cut off cannot be answered. */
const usable = (item: Item) => item.type === "message" || (item.type === "function_call" && item.status === "completed");

interface Loaded { kept: Kept; size: number; items?: Map<string, Item> }

/** References in one request. */
export const MAX_REFERENCES = 4096;

/** The kept responses one request names: each is read once, and what they add to the request is bounded. */
class Reader {
  private loaded = new Map<string, Loaded | undefined>();
  private sizes = new Map<Item, number>();
  private references = 0;
  private added = 0;

  constructor(private store: ResponseStore, private request: FastifyRequest) {}

  async load(id: string): Promise<Loaded | undefined> {
    if (!this.loaded.has(id)) this.loaded.set(id, await this.read(id));
    return this.loaded.get(id);
  }

  private async read(id: string): Promise<Loaded | undefined> {
    if (!RESPONSE_ID.test(id)) return undefined;
    const value = await this.store.get(organizationOf(this.request), id);
    if (value === undefined) return undefined;
    this.request.reserve(value.length);
    try {
      return { kept: JSON.parse(value) as Kept, size: value.length };
    } catch {
      // A file cut short by a crash counts as lost.
      return undefined;
    }
  }

  private add(size: number, param: string, what: string): void {
    this.added += size;
    if (this.added > MAX_BODY_BYTES) throw bad(`${what} too long.`, param, "context_length_exceeded");
  }

  async found(): Promise<Kept> {
    const { id } = this.request.params as { id: string };
    const loaded = await this.load(id);
    if (!loaded) throw new HttpError(404, "response_not_found", `Response with id '${id.slice(0, 100)}' not found.`);
    return loaded.kept;
  }

  /** Every item before this turn, oldest first. */
  async history(id: string): Promise<Item[]> {
    const turns: Item[][] = [];
    for (let next: string | null = id; next !== null; ) {
      const loaded = await this.load(next);
      if (!loaded) throw bad(`Previous response with id '${id.slice(0, 100)}' not found.`, "previous_response_id", "previous_response_not_found");
      this.add(loaded.size, "previous_response_id", "The conversation of 'previous_response_id' is");
      const { response, input } = loaded.kept;
      turns.push([...input, ...(response.output as Item[]).filter(usable)]);
      next = response.previous_response_id as string | null;
    }
    return turns.reverse().flat();
  }

  /** The item a reference names. Every repeat counts: each is sent to the provider and kept again. */
  async resolve(id: string, param: string): Promise<Item> {
    if (++this.references > MAX_REFERENCES) throw bad(`Invalid 'input': at most ${MAX_REFERENCES} item references.`, "input");
    const response = ITEM_ID.exec(id)?.[1];
    const loaded = response === undefined ? undefined : await this.load(`resp_${response}`);
    if (loaded && !loaded.items) {
      loaded.items = new Map();
      for (const item of [...loaded.kept.input, ...(loaded.kept.response.output as Item[])]) if (!loaded.items.has(item.id)) loaded.items.set(item.id, item);
    }
    const target = loaded?.items?.get(id);
    if (!target) throw new HttpError(404, "item_not_found", `Item with id '${id.slice(0, 100)}' not found. Items are not persisted when 'store' is set to false.`, undefined, param);
    let size = this.sizes.get(target);
    if (size === undefined) this.sizes.set(target, (size = JSON.stringify(target).length));
    this.add(size, "input", "The items 'input' refers to are");
    this.request.reserve(size);
    return target;
  }
}

export async function responsesRoute(app: FastifyInstance, deps: RouteDeps): Promise<void> {
  const store: ResponseStore = deps.store ?? new LruStore({ maxBytes: 64 * 1024 * 1024, ttlMs: 86400000 });

  app.post("/v1/responses", { bodyLimit: MAX_BODY_BYTES }, async (request, reply) => {
    const body = bodyOf(request);
    const organization = organizationOf(request);
    const id = `resp_${randomBytes(24).toString("hex")}`;

    const stream = flag(body, "stream");
    const keep = flag(body, "store", true);
    if (flag(body, "background")) throw unsupported("'background' is not supported.", "background");
    for (const field of ["conversation", "prompt", "context_management"]) {
      if (body[field] !== undefined && body[field] !== null) throw unsupported(`'${field}' is not supported.`, field);
    }
    if ((body.top_logprobs ?? 0) !== 0) throw unsupported("'top_logprobs' is not supported with this model.", "top_logprobs");
    const include = body.include ?? [];
    if (!Array.isArray(include)) throw bad("Invalid type for 'include': expected an array.", "include");
    for (const what of include) {
      if (what === "message.output_text.logprobs") throw unsupported("Log probabilities are not supported with this model.", "include");
      if (typeof what !== "string" || !INCLUDES.test(what)) throw bad("Invalid value in 'include'.", "include");
    }
    const truncation = body.truncation ?? "disabled";
    if (truncation !== "auto" && truncation !== "disabled") throw bad("Invalid value for 'truncation': supported values are 'auto' and 'disabled'.", "truncation");
    const maxToolCalls = body.max_tool_calls ?? null;
    if (maxToolCalls !== null && (!Number.isInteger(maxToolCalls) || (maxToolCalls as number) < 1)) throw bad("Invalid 'max_tool_calls': expected an integer of at least 1.", "max_tool_calls");
    const instructions = body.instructions === undefined || body.instructions === null ? null : text(body.instructions, "instructions");
    const previous = body.previous_response_id === undefined || body.previous_response_id === null ? null : text(body.previous_response_id, "previous_response_id");
    const metadata = metadataOf(body.metadata);
    const reasoning = objectOf(body, "reasoning");
    const summary = reasoning.summary ?? reasoning.generate_summary ?? null;
    if (summary !== null && !SUMMARIES.includes(summary as string)) throw bad("Invalid value for 'reasoning.summary': supported values are 'auto', 'concise' and 'detailed'.", "reasoning.summary");
    const textOptions = objectOf(body, "text");
    const verbosity = textOptions.verbosity ?? "medium";
    if (!["low", "medium", "high"].includes(verbosity as string)) throw bad("Invalid value for 'text.verbosity': supported values are 'low', 'medium' and 'high'.", "text.verbosity");
    const tools = toolsOf(body.tools, textOptions.format);
    const streamOptions = objectOf(body, "stream_options");
    if (typeof (streamOptions.include_obfuscation ?? false) !== "boolean") throw bad("Invalid type for 'stream_options.include_obfuscation': expected a boolean.", "stream_options.include_obfuscation");

    if (body.input === undefined || body.input === null) {
      if (previous === null) throw bad("Missing required parameter: 'input'.", "input");
    } else if (typeof body.input !== "string" && !Array.isArray(body.input)) {
      throw bad("Invalid type for 'input': expected a string or an array of items.", "input");
    }
    const raw = typeof body.input === "string" ? [{ role: "user", content: body.input }] : ((body.input as unknown[] | null | undefined) ?? []);
    const reader = new Reader(store, request);
    const input: Item[] = [];
    for (const [i, value] of raw.entries()) {
      const param = `input[${i}]`;
      const item = inputItem(value, param, (type) => itemId(id, type, INPUT + i));
      input.push(item.type === "item_reference" ? await reader.resolve(item.id, param) : item);
    }
    const before = previous === null ? [] : await reader.history(previous);

    const messages = toMessages([...before, ...input]);
    if (instructions !== null) messages.unshift({ role: "system", content: instructions });
    const chat: Json = {
      model: body.model,
      messages,
      ...(tools.length > 0 && {
        tools: tools.map(({ type, ...f }) => ({ type, function: { name: f.name, description: f.description ?? undefined, parameters: structuredClone(f.parameters) ?? undefined, ...(f.strict !== false && { strict: f.strict }) } })),
      }),
      tool_choice: chatToolChoice(body.tool_choice),
      response_format: chatFormat(textOptions.format),
      reasoning_effort: reasoning.effort ?? undefined,
      max_completion_tokens: body.max_output_tokens ?? undefined,
      ...Object.fromEntries(SAME.filter((f) => body[f] !== undefined && body[f] !== null).map((f) => [f, body[f]])),
    };
    let g: ReturnType<typeof toGeneration>;
    try {
      g = toGeneration(deps, request, chat);
    } catch (err) {
      throw renamed(err);
    }
    g.emulated = g.emulated.map(nameHere);
    g.ignored = g.ignored.map(nameHere);
    if (streamOptions.include_obfuscation === true) g.ignored.push("stream_options.include_obfuscation");
    if (summary === "concise" || summary === "detailed") g.emulated.push("reasoning.summary");
    if (truncation === "auto") g.ignored.push("truncation");
    if (maxToolCalls !== null) g.ignored.push("max_tool_calls");
    if (verbosity !== "medium") g.ignored.push("text.verbosity");
    if (include.length > 0) g.ignored.push("include");

    const model = body.model as string;
    const created_at = nowSeconds();
    const response = (status: string, output: Item[], rest: Json = {}): Json => ({
      id,
      object: "response",
      created_at,
      status,
      background: false,
      completed_at: null,
      error: null,
      incomplete_details: null,
      instructions,
      max_output_tokens: body.max_output_tokens ?? null,
      max_tool_calls: maxToolCalls,
      model,
      output,
      parallel_tool_calls: body.parallel_tool_calls ?? true,
      previous_response_id: previous,
      prompt_cache_key: body.prompt_cache_key ?? null,
      prompt_cache_retention: body.prompt_cache_retention ?? null,
      reasoning: { effort: reasoning.effort ?? null, summary },
      safety_identifier: body.safety_identifier ?? null,
      service_tier: "default",
      store: keep,
      temperature: body.temperature ?? 1,
      text: { format: textOptions.format ?? { type: "text" }, verbosity },
      tool_choice: body.tool_choice ?? "auto",
      tools,
      top_logprobs: 0,
      top_p: body.top_p ?? 1,
      truncation,
      usage: null,
      user: body.user ?? null,
      metadata,
      ...rest,
    });

    const gone = callerGone(reply);
    const events = stream ? new Events(reply, () => honesty([g])) : undefined;
    let sequence_number = 0;
    const emit = (type: string, fields: Json) => {
      if (!events) return;
      const send = (t: string, f: Json) => events.send({ type: t, sequence_number: sequence_number++, ...f }, t);
      if (sequence_number === 0) {
        send("response.created", { response: response("in_progress", []) });
        send("response.in_progress", { response: response("in_progress", []) });
      }
      send(type, fields);
    };
    const save = (r: Json) => (keep ? store.put(organization, id, JSON.stringify({ response: r, input } satisfies Kept)) : undefined);

    const output = new Output(id, summary !== null, emit);
    let answer: Answer;
    try {
      [answer] = await run(deps, model, g, output, gone.signal);
    } catch (err) {
      let failed: Json | undefined;
      failStream(events, renamed(err), request, reply, (e) => {
        output.finish(true);
        failed = response("failed", output.items, { error: { code: e.status === 429 ? "rate_limit_exceeded" : "server_error", message: e.message } });
        emit("response.failed", { response: failed });
      });
      if (failed) await save(failed);
      return reply;
    }

    const t = tokensOf([answer]);
    const reason = answer.finishReason === "length" ? "max_output_tokens" : answer.finishReason === "content_filter" ? "content_filter" : undefined;
    const status = reason ? "incomplete" : "completed";
    const final = response(status, output.items, {
      ...(reason ? { incomplete_details: { reason } } : { completed_at: nowSeconds() }),
      usage: {
        input_tokens: t.prompt,
        input_tokens_details: { cached_tokens: t.cached, cache_write_tokens: t.written },
        output_tokens: t.completion,
        output_tokens_details: { reasoning_tokens: t.reasoning },
        total_tokens: t.prompt + t.completion,
      },
    });
    // Kept before it is told: the caller's next turn may name it at once.
    await save(final);
    if (!events) {
      reply.headers(honesty([g]));
      return final;
    }
    emit(`response.${status}`, { response: final });
    events.end();
    return reply;
  });

  app.get("/v1/responses/:id", async (request) => {
    if ((request.query as Json).stream === "true") throw unsupported("Streaming a kept response is not supported.", "stream");
    return (await new Reader(store, request).found()).response;
  });

  app.delete("/v1/responses/:id", async (request) => {
    const { id } = request.params as { id: string };
    if (!RESPONSE_ID.test(id) || !(await store.delete(organizationOf(request), id))) {
      throw new HttpError(404, "response_not_found", `Response with id '${id.slice(0, 100)}' not found.`);
    }
    return { id, object: "response", deleted: true };
  });

  app.post("/v1/responses/:id/cancel", async (request) => {
    await new Reader(store, request).found();
    throw bad("Cannot cancel a synchronous response.", null);
  });

  // Everything the model was given: the items of earlier responses of the chain too, newest first.
  app.get("/v1/responses/:id/input_items", async (request) => {
    const reader = new Reader(store, request);
    const { response, input } = await reader.found();
    const previous = response.previous_response_id as string | null;
    const query = request.query as Record<string, unknown>;
    const order = query.order ?? "desc";
    if (order !== "asc" && order !== "desc") throw bad("Invalid value for 'order': supported values are 'asc' and 'desc'.", "order");
    const limit = query.limit === undefined ? 20 : Number(query.limit);
    if (!Number.isInteger(limit) || limit < 1 || limit > 100) throw bad("Invalid 'limit': expected an integer from 1 to 100.", "limit");
    const all = [...(previous === null ? [] : await reader.history(previous)), ...input];
    if (order === "desc") all.reverse();
    let start = 0;
    if (query.after !== undefined) {
      start = all.findIndex((i) => i.id === query.after) + 1;
      if (start === 0) throw bad("Invalid 'after': no such item.", "after");
    }
    const data = all.slice(start, start + limit);
    return { object: "list", data, first_id: data[0]?.id ?? null, last_id: data.at(-1)?.id ?? null, has_more: start + limit < all.length };
  });
}
