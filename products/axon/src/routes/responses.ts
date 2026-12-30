// The Responses API over the chat rules: items in, items out. A kept response holds only its own
// items; previous_response_id walks the chain, so the prompt of turn k is a prefix of turn k+1's
// and the provider's cache carries over.
import type { FastifyInstance, FastifyRequest } from "fastify";
import { follow, type Kept, Log, patiently, Run, Runs } from "../background.js";
import { type Answer, type Citation, type Generation, HttpError, type Sink, type WebSearch } from "../core.js";
import { CustomInput } from "../custom.js";
import { toHttpError } from "../http.js";
import { costOf } from "../json.js";
import type { ResponseStore } from "../store.js";
import { MAX_BODY_BYTES, normalizeSchema } from "../translate.js";
import { append, type Conversation, Conversations, conversationsRoute, noConversation } from "./conversations.js";
import { type Files, withFiles } from "./files.js";
import {
  CONVERSATION_ID, current, INPUT, inputItem, isWhole, type Item, ITEM_ID, itemId, lastWords, lately, newOwner, opened, RESPONSE_ID, quoted, sealed, sealedWhole, seen, sinceWhole, sizeOfAll, spoken, text, tokensIn, toMessages, unanswered, usable,
} from "./items.js";
import { pageOf } from "./listed.js";
import { bad, bodyOf, callerGone, DEFAULT_MODEL_LEN, Events, failStream, flag, honesty, isObject, type Json, metadataOf, nowSeconds, organizationOf, placeOf, type RouteDeps, run as generate, shown, silent, storeOf, toGeneration, type Tokens, tokensOf } from "./shared.js";

const unsupported = (message: string, param: string) => bad(message, param, "unsupported_parameter");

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

const isSearch = (tool: unknown) => isObject(tool) && typeof tool.type === "string" && /^web_search(_preview)?(_\d{4}_\d{2}_\d{2})?$/.test(tool.type);

/** OpenAI's web search as it is told back; its rules are the chat's. */
function searchOf(tool: Json, at: string): Json {
  if (tool.external_web_access === false) throw unsupported("'external_web_access: false' is not supported: the search is always live.", `${at}.external_web_access`);
  const kinds = tool.search_content_types ?? ["text"];
  if (!Array.isArray(kinds) || kinds.some((k) => k !== "text")) throw unsupported("Only text can be searched for.", `${at}.search_content_types`);
  const { type, filters = null, user_location = null, search_context_size = "medium" } = tool;
  if (filters !== null && !isObject(filters)) throw bad(`Invalid type for '${at}.filters': expected an object.`, `${at}.filters`);
  return { type, filters, search_context_size, user_location };
}

/** The search in chat's form. A size that was not asked for is not named as emulated. The search is the one built-in tool, so `max_tool_calls` is its limit. */
function chatSearch({ tools, max_tool_calls }: Json): Json | undefined {
  const tool = Array.isArray(tools) ? tools.find(isSearch) : undefined;
  return tool && { search_context_size: tool.search_context_size, user_location: tool.user_location, allowed_domains: tool.filters?.allowed_domains, max_uses: max_tool_calls };
}

function toolsOf(tools: unknown, format: unknown): Json[] {
  if (tools === undefined || tools === null) return [];
  if (!Array.isArray(tools)) throw bad("Invalid type for 'tools': expected an array.", "tools");
  const all = tools.map((tool, i): Json => {
    if (!isObject(tool)) throw bad(`Invalid type for 'tools[${i}]': expected an object.`, `tools[${i}]`);
    if (tool.type === "custom") return { type: "custom", name: tool.name, description: tool.description ?? null, format: tool.format ?? { type: "text" } };
    if (isSearch(tool)) return searchOf(tool, `tools[${i}]`);
    if (tool.type !== "function") throw unsupported(`Tools of type ${shown(tool.type)} are not supported: only 'function', 'custom' and 'web_search' are.`, `tools[${i}].type`);
    return { type: "function", description: tool.description ?? null, name: tool.name, parameters: tool.parameters ?? null, strict: tool.strict ?? null };
  });
  settleStrict(all, format);
  return all;
}

/** The tool in chat's form, which nests what is flat here. */
function chatTool({ type, ...tool }: Json): Json {
  const description = tool.description ?? undefined;
  if (type === "custom") {
    const f = tool.format;
    const format = isObject(f) && f.type === "grammar" ? { type: "grammar", grammar: { syntax: f.syntax, definition: f.definition } } : f;
    return { type, custom: { name: tool.name, description, format } };
  }
  return { type, function: { name: tool.name, description, parameters: structuredClone(tool.parameters) ?? undefined, ...(tool.strict !== false && { strict: tool.strict }) } };
}

/** What the caller offers and how the model may choose, in chat's form. The search is no tool there: where it is allowed beside some of the functions, the others are left out here. */
function offer(body: Json, tools: Json[]): Json {
  const choice = body.tool_choice;
  const search = chatSearch(body);
  const own = tools.filter((t) => !isSearch(t));
  const allowed = isObject(choice) && choice.type === "allowed_tools" && Array.isArray(choice.tools) ? choice.tools : undefined;
  const form = (offered: Json[], tool_choice: unknown, searches = true): Json => ({
    ...(offered.length > 0 && { tools: offered.map(chatTool) }),
    ...(search && searches && { web_search_options: search }),
    tool_choice,
  });
  if (!search || !allowed) return form(own, chatToolChoice(choice));
  if (!allowed.some(isSearch)) return form(own, chatToolChoice(choice), false);
  const { mode } = choice as Json;
  if (mode !== "auto" && mode !== "required") throw bad("Invalid value for 'tool_choice.mode': supported values are 'auto' and 'required'.", "tool_choice");
  const named = allowed.filter((a) => !isSearch(a)).map((a) => own.find((t) => isObject(a) && a.type === t.type && a.name === t.name));
  if (named.includes(undefined)) throw bad("'tool_choice' allows a tool that is not among 'tools'.", "tool_choice");
  return form(own.filter((t) => named.includes(t)), mode);
}

function chatToolChoice(choice: unknown): unknown {
  if (!isObject(choice)) return choice ?? undefined;
  const named = (c: unknown) => (isObject(c) && (c.type === "function" || c.type === "custom") ? { type: c.type, [c.type]: { name: c.name } } : c);
  if (choice.type === "function" || choice.type === "custom" || isSearch(choice)) return named(choice);
  if (choice.type === "allowed_tools") return { type: "allowed_tools", allowed_tools: { mode: choice.mode, tools: Array.isArray(choice.tools) ? choice.tools.map(named) : choice.tools } };
  throw unsupported("'tool_choice' may name a function, a custom tool or the web search; other built-in tools are not supported.", "tool_choice");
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

/** The size in tokens from which the context is compacted; without one, three quarters of what the model takes. */
function thresholdOf(value: unknown, longest: number): number | null {
  if (value === undefined || value === null) return null;
  const at = "context_management";
  if (!Array.isArray(value) || value.length === 0) throw bad(`Invalid '${at}': expected a list with at least one entry.`, at);
  return Math.min(...value.map((entry, i) => {
    if (!isObject(entry) || entry.type !== "compaction") throw bad(`Invalid value for '${at}[${i}].type': the supported value is 'compaction'.`, `${at}[${i}].type`);
    const threshold = entry.compact_threshold ?? Math.floor(longest * 0.75);
    if (!Number.isInteger(threshold) || (threshold as number) < 1000) throw bad(`Invalid '${at}[${i}].compact_threshold': expected an integer of at least 1000.`, `${at}[${i}].compact_threshold`);
    return threshold as number;
  }));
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
/** What a request for a summary keeps of these. */
const SAME_FOR_SUMMARY = ["user", "safety_identifier", "service_tier", "priority", "prompt_cache_key", "prompt_cache_retention", "prompt_cache_options"];
/** Known at OpenAI, without a meaning here. */
const UNUSED = ["access_programs", "storage_routing", "image"];
/** A response is generated as soon as there is a place for it, which is within each of these. */
const COMPLETION_WINDOWS = ["soonest", "2h", "8h"];
const SUMMARIES = ["auto", "concise", "detailed"];
const SOURCES = "web_search_call.action.sources";
const INCLUDES = /^(reasoning\.encrypted_content|message\.input_image\.image_url|file_search_call\.results|web_search_call\.(results|action\.sources)|computer_call_output\.output\.image_url|code_interpreter_call\.outputs)$/;

/** The name a chat field has here. */
const nameHere = (field: string) =>
  field
    .replace(/^messages.*/s, "input")
    .replace(/^(tools\[\d+\])\.(function|custom)/, "$1")
    .replace(/^(tools\[\d+\]\.format)\.grammar/, "$1")
    .replace(/^web_search_options\.allowed_domains/, "tools.filters.allowed_domains")
    .replace(/^web_search_options/, "tools")
    .replace(/^verbosity/, "text.verbosity")
    .replace(/^response_format\.json_schema/, "text.format")
    .replace(/^response_format/, "text.format")
    .replace(/^reasoning_effort/, "reasoning.effort")
    .replace(/^max(_completion)?_tokens/, "max_output_tokens");

/** The honesty headers. The engine may add to them until the answer begins, in chat's names. */
const headersOf = (g: Generation) => honesty([{ ...g, emulated: g.emulated.map(nameHere), ignored: g.ignored.map(nameHere) }]);

function renamed(err: unknown): unknown {
  return err instanceof HttpError && err.param !== null ? new HttpError(err.status, err.code, err.message, err.retryAfter, nameHere(err.param)) : err;
}

// ── Output ───────────────────────────────────────────────────────────

/** Builds the output items from the deltas, and tells each step as an event of the typed stream. */
class Output implements Sink {
  start?: () => void;
  readonly items: Item[] = [];
  /** The reasoning or message item that still grows. */
  private open?: Item;
  /** The calls of the answer; `text` reads the input of a custom tool out of the arguments. */
  private tools = new Map<number, { item: Item; args: string; text?: CustomInput }>();
  /** The text of the closed messages: a citation's place is counted over all of them. */
  private before = 0;
  private citations: Citation[] = [];
  private compaction?: Item;

  constructor(private asked: Pick<Asked, "id" | "summary" | "sources" | "g">, private emit: (type: string, fields: Json) => void) {}

  /** The item for the context before this answer. It is told with the first item of the answer: until then a failure is one of HTTP. */
  compacted(item: Item): void {
    this.compaction = item;
  }

  tellCompaction(): void {
    const item = this.compaction;
    if (!item) return;
    this.compaction = undefined;
    this.items.push(item);
    this.emit("response.output_item.added", { output_index: 0, item: { ...item, encrypted_content: "" } });
    this.tell("response.compaction.compacting", item, {});
    this.itemDone(item);
  }

  reasoning(_choice: number, delta: string): void {
    if (this.open?.type !== "reasoning") {
      this.close("completed");
      this.open = this.add({ type: "reasoning", summary: [] });
      if (this.asked.summary) {
        (this.open.summary as Json[]).push({ type: "summary_text", text: "" });
        this.tell("response.reasoning_summary_part.added", this.open, { summary_index: 0, part: { type: "summary_text", text: "" } });
      }
    }
    if (!this.asked.summary) return;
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

  searched(_choice: number, { query, sources, error }: WebSearch): void {
    this.close("completed");
    const item = this.add({ type: "web_search_call", status: "in_progress", action: { type: "search", query, queries: [query] } });
    this.tell("response.web_search_call.in_progress", item, {});
    this.tell("response.web_search_call.searching", item, {});
    this.tell("response.web_search_call.completed", item, {});
    item.status = error === undefined ? "completed" : "failed";
    if (this.asked.sources) (item.action as Json).sources = sources.map(({ url }) => ({ type: "url", url }));
    this.itemDone(item);
  }

  cited(_choice: number, citation: Citation): void {
    this.citations.push(citation);
  }

  toolStart(_choice: number, index: number, call_id: string, name: string): void {
    this.close("completed");
    const custom = this.asked.g.custom?.includes(name);
    const item = this.add(custom ? { type: "custom_tool_call", status: "in_progress", call_id, name, input: "" } : { type: "function_call", status: "in_progress", arguments: "", call_id, name });
    this.tools.set(index, { item, args: "", ...(custom && { text: new CustomInput() }) });
  }

  toolArgs(_choice: number, index: number, delta: string): void {
    const call = this.tools.get(index);
    if (!call) return;
    call.args += delta;
    if (call.text) return this.input(call.item, call.text.push(delta));
    call.item.arguments = call.args;
    this.tell("response.function_call_arguments.delta", call.item, { delta });
  }

  done(_choice: number, a: Answer): void {
    // An answer always has a message or a call, even when the model said nothing.
    if (this.items.every((i) => ["reasoning", "web_search_call", "compaction"].includes(i.type))) this.text(0, "");
    this.finish(a.finishReason === "length" || a.finishReason === "content_filter", new Set(a.toolCalls.map((c) => c.id)));
  }

  /** Closes what is open; a call that is not in `whole` was cut off. */
  finish(cut: boolean, whole: Set<unknown> = new Set()): void {
    this.close(cut ? "incomplete" : "completed");
    for (const { item, args, text } of this.tools.values()) {
      const complete = whole.has(item.call_id);
      if (text && complete) this.input(item, text.rest(args));
      item.status = complete ? "completed" : "incomplete";
      if (text) this.tell("response.custom_tool_call_input.done", item, { input: item.input });
      else this.tell("response.function_call_arguments.done", item, { name: item.name, arguments: item.arguments });
      this.itemDone(item);
    }
    this.tools.clear();
  }

  private input(item: Item, delta: string): void {
    if (delta === "") return;
    item.input += delta;
    this.tell("response.custom_tool_call_input.delta", item, { delta });
  }

  private add(fields: Json & { type: string }): Item {
    this.tellCompaction();
    const item = { id: itemId(this.asked.id, fields.type, this.items.length), ...fields } as Item;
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
      const part = (item.content as (Json & { text: string; annotations: Json[] })[])[0];
      const from = this.before;
      this.before += part.text.length;
      for (const c of this.citations.filter((c) => c.start >= from && c.end <= this.before)) {
        const annotation = { type: "url_citation", ...placeOf(part.text, { start: c.start - from, end: c.end - from }), url: c.url, title: c.title };
        const annotation_index = part.annotations.push(annotation) - 1;
        this.tell("response.output_text.annotation.added", item, { content_index: 0, annotation_index, annotation });
      }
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

/** Gives the events their sequence_number, and each as one line of JSON. */
function numbered(write: (line: string, type: string) => void): (type: string, fields: Json) => void {
  let sequence_number = 0;
  return (type, fields) => write(JSON.stringify({ type, sequence_number: sequence_number++, ...fields }), type);
}

/** The tokens of several runs, each with a prompt of its own. */
function sumOf(runs: Answer[]): Tokens {
  const sum = tokensOf([]);
  for (const t of runs.map((run) => tokensOf([run]))) for (const k of Object.keys(sum) as (keyof Tokens)[]) sum[k] += t[k];
  return sum;
}

const usageOf = (t: Tokens): Json => ({
  input_tokens: t.prompt,
  input_tokens_details: { cached_tokens: t.cached, cache_write_tokens: t.written },
  output_tokens: t.completion,
  output_tokens_details: { reasoning_tokens: t.reasoning },
  total_tokens: t.prompt + t.completion,
});

const failure = (err: HttpError): Json => ({
  error: { code: err.status === 429 ? "rate_limit_exceeded" : err.status === 400 ? "invalid_prompt" : "server_error", message: err.message },
});

// ── What is kept ─────────────────────────────────────────────────────

/** Where the events of a response are, when it was streamed in the background. */
const eventsOf = (id: string) => `${id}_events`;

const underWay = (response: Json) => response.status === "queued" || response.status === "in_progress";

/** A kept response is under way, but no run of this process: Axon was restarted meanwhile. */
const settled = (response: Json): Json =>
  underWay(response) ? { ...response, status: "failed", error: { code: "server_error", message: "The server was restarted while it generated this response." } } : response;

/** A response or a conversation, with all its items. */
interface Loaded { cost: number; items: Item[]; kept?: Kept; byId?: Map<string, Item> }

/** References in one request. */
export const MAX_REFERENCES = 4096;

/** The responses and the conversation one request names: each is read once, and what they add to the request is bounded. */
class Reader {
  private loaded = new Map<string, Loaded | undefined>();
  private sizes = new Map<Item, number>();
  private references = 0;
  /** Of the items this turn goes on from; in a conversation also of those that a compaction stands for. */
  readonly ids = new Set<string>();
  private added = 0;

  constructor(private store: ResponseStore, private runs: Runs, private request: FastifyRequest) {}

  private async load(id: string): Promise<Loaded | undefined> {
    if (!this.loaded.has(id)) this.loaded.set(id, await this.read(id));
    return this.loaded.get(id);
  }

  private async read(id: string): Promise<Loaded | undefined> {
    if (!RESPONSE_ID.test(id) && !CONVERSATION_ID.test(id)) return undefined;
    const organization = organizationOf(this.request);
    // First the runs: one leaves them when its outcome is in the store.
    const run = this.runs.get(organization, id);
    if (run) return { cost: 0, items: run.kept.input, kept: run.kept };
    const value = await this.store.get(organization, id);
    if (value === undefined) return undefined;
    const cost = costOf(value);
    this.request.reserve(cost);
    try {
      const it = JSON.parse(value) as Kept | Conversation;
      if ("items" in it) return { cost, items: it.items };
      return { cost, items: [...it.input, ...(it.response.output as Item[])], kept: { ...it, response: settled(it.response) } };
    } catch {
      // A file cut short by a crash counts as lost.
      return undefined;
    }
  }

  /** What the model is to read of them; the instructions of the earlier turns, for one, it does not. */
  private add(size: number, param: string, what: string): void {
    this.added += size;
    if (this.added > MAX_BODY_BYTES) throw bad(`${what} too long.`, param, "context_length_exceeded");
  }

  async found(): Promise<Kept> {
    const { id } = this.request.params as { id: string };
    const kept = (await this.load(id))?.kept;
    if (!kept) throw new HttpError(404, "response_not_found", `Response with id '${id.slice(0, 100)}' not found.`);
    return kept;
  }

  /** What the model is to see of the turns before this one, oldest first; `all`: every item, as far back as there is something. */
  async history(id: string, all = false): Promise<Item[]> {
    const turns: Item[][] = [];
    for (let next: string | null = id; next !== null; ) {
      const loaded: Loaded | undefined = await this.load(next);
      if (!loaded?.kept && all) break;
      if (!loaded?.kept) throw bad(`Previous response with id '${id.slice(0, 100)}' not found.`, "previous_response_id", "previous_response_not_found");
      const { response, input } = loaded.kept;
      const items = [...input, ...(response.output as Item[]).filter(usable)];
      const turn = all ? items : sinceWhole(items);
      for (const item of turn) this.ids.add(item.id);
      const value = JSON.stringify(turn);
      this.add(value.length, "previous_response_id", "The conversation of 'previous_response_id' is");
      // The rest of it goes: a long chain has the same tools and instructions in each of its turns.
      this.loaded.delete(next);
      this.request.reserve(costOf(value) - loaded.cost);
      if (underWay(response)) throw bad(`The response '${next}' is still under way: continue it when it has ended.`, "previous_response_id");
      // Its own items alone would be a conversation with a hole.
      if (response.conversation) throw bad(`The response '${next}' belongs to a conversation: continue that with 'conversation'.`, "previous_response_id");
      turns.push(turn);
      next = !all && turn.length > 0 && isWhole(turn[0]) ? null : (response.previous_response_id as string | null);
    }
    return turns.reverse().flat();
  }

  async conversation(id: string): Promise<Item[]> {
    const loaded = CONVERSATION_ID.test(id) ? await this.load(id) : undefined;
    if (!loaded) throw noConversation(id, "conversation");
    const every = loaded.items.filter(seen);
    for (const item of every) this.ids.add(item.id);
    const items = sinceWhole(every);
    const value = JSON.stringify(items);
    this.add(value.length, "conversation", "The conversation is");
    // The rest of it goes; what it took is needed again when the answer is added to it.
    this.loaded.delete(id);
    this.request.reserve(costOf(value));
    return items;
  }

  /** The item a reference names. Every repeat counts: each is sent to the provider and kept again. */
  async resolve(id: string, param: string, conversation: string | null): Promise<Item> {
    if (++this.references > MAX_REFERENCES) throw bad(`Invalid 'input': at most ${MAX_REFERENCES} item references.`, "input");
    const owner = ITEM_ID.exec(id)?.[1];
    let target: Item | undefined;
    // An item of the conversation may have an id of the caller's own.
    for (const place of [...(owner ? [`resp_${owner}`, `conv_${owner}`] : []), ...(conversation === null ? [] : [conversation])]) {
      const loaded = await this.load(place);
      if (loaded && !loaded.byId) {
        loaded.byId = new Map();
        for (const item of loaded.items) if (!loaded.byId.has(item.id)) loaded.byId.set(item.id, item);
      }
      target = loaded?.byId?.get(id);
      if (target) break;
    }
    if (!target) throw new HttpError(404, "item_not_found", `Item with id '${id.slice(0, 100)}' not found. Items are not persisted when 'store' is set to false.`, undefined, param);
    let size = this.sizes.get(target);
    if (size === undefined) this.sizes.set(target, (size = JSON.stringify(target).length));
    this.add(size, "input", "The items 'input' refers to are");
    this.request.reserve(size);
    return target;
  }
}

/** One request, checked and ready to run. */
interface Asked {
  id: string;
  organization: string;
  g: Generation;
  stream: boolean;
  keep: boolean;
  background: boolean;
  /** The items of this turn, and the whole context as the model sees it. */
  input: Item[];
  context: Item[];
  /** What instructions and tools add to the context, in tokens. */
  fixed: number;
  /** The request to the model with these items; with an `order` it is one for a summary. */
  build(items: Item[], order?: string): Promise<Generation>;
  /** Compact the context when it is larger than this, or in any case: then nothing else is asked. */
  threshold: number | null;
  compactOnly: boolean;
  /** Drop the beginning of a context that is too long. */
  truncate: boolean;
  /** The runs before the answer: a summary. */
  spent: Answer[];
  conversation: string | null;
  /** The reasoning is told as a summary. */
  summary: boolean;
  /** A web search is told with all it found. */
  sources: boolean;
  response(status: string, output: Item[], rest?: Json): Json;
}

const summarize = (kept: string) =>
  `Write a summary of this conversation for whoever continues it without having seen it. ${kept} ` +
  "what was done and found, what the tools returned, what was decided and why, the names, numbers, paths and code that will be needed again, and what is still open. Answer with the summary alone.";
const SUMMARIZE = summarize("The messages of the user stay available word for word, so tell what else is needed:");
const SUMMARIZE_ALL = summarize("Only the latest messages of the user stay available word for word, so tell all that is needed, what the user asked for and told earlier included:");

/** The parts of the model's context that are tried one after another when a conversation is too long. */
const SHARES = [0.9, 0.7, 0.5, 0.3, 0.15];

/** A summary with a hole would lose the conversation without a word. What it took counts all the same. */
class NoSummary extends HttpError {
  constructor(readonly answer: Answer) {
    super(502, "backend_error", "The model did not finish the summary of the conversation.");
  }
}

const tooLong = (err: unknown) => err instanceof HttpError && err.code === "context_length_exceeded";

export async function responsesRoute(app: FastifyInstance, deps: RouteDeps): Promise<void> {
  const store = storeOf(deps);
  const conversations = new Conversations(store);
  const runs = new Runs();
  const longest = deps.maxModelLen ?? DEFAULT_MODEL_LEN;
  // Before the server closes: it waits for the callers that follow a run.
  app.addHook("preClose", () => runs.close());

  async function ask(request: FastifyRequest, body: Json, order?: string): Promise<Asked> {
    const id = newOwner("resp");
    const stream = flag(body, "stream");
    const keep = flag(body, "store", true);
    const background = flag(body, "background");
    if (background && !keep) throw bad("'background' needs 'store': a response generated in the background is read from there.", "background");
    if (body.prompt !== undefined && body.prompt !== null) throw unsupported("'prompt' is not supported: this server keeps no prompt templates.", "prompt");
    const threshold = thresholdOf(body.context_management, longest);
    const within = objectOf(body, "background_options").completion_window ?? "soonest";
    if (!COMPLETION_WINDOWS.includes(within as string)) throw bad("Invalid value for 'background_options.completion_window': supported values are 'soonest', '2h' and '8h'.", "background_options.completion_window");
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
    const named = (field: string, value = body[field]) => (value === undefined || value === null ? null : text(value, field));
    const instructions = named("instructions");
    const previous = named("previous_response_id");
    const conversation = named("conversation", isObject(body.conversation) ? text(body.conversation.id, "conversation.id") : body.conversation);
    if (previous !== null && conversation !== null) throw bad("'previous_response_id' and 'conversation' exclude each other.", "conversation");
    const metadata = metadataOf(body.metadata);
    const reasoning = objectOf(body, "reasoning");
    const summary = reasoning.summary ?? reasoning.generate_summary ?? null;
    if (summary !== null && !SUMMARIES.includes(summary as string)) throw bad("Invalid value for 'reasoning.summary': supported values are 'auto', 'concise' and 'detailed'.", "reasoning.summary");
    const textOptions = objectOf(body, "text");
    const tools = toolsOf(body.tools, textOptions.format);
    const streamOptions = objectOf(body, "stream_options");
    if (typeof (streamOptions.include_obfuscation ?? false) !== "boolean") throw bad("Invalid type for 'stream_options.include_obfuscation': expected a boolean.", "stream_options.include_obfuscation");

    if (body.input === undefined || body.input === null) {
      if (previous === null && conversation === null) throw bad("Missing required parameter: 'input'.", "input");
    } else if (typeof body.input !== "string" && !Array.isArray(body.input)) {
      throw bad("Invalid type for 'input': expected a string or an array of items.", "input");
    }
    let raw = typeof body.input === "string" ? [{ role: "user", content: body.input }] : ((body.input as unknown[] | null | undefined) ?? []);
    const last = raw.at(-1);
    const compactOnly = isObject(last) && last.type === "compaction_trigger";
    if (compactOnly) raw = raw.slice(0, -1);
    const reader = new Reader(store, runs, request);
    const reserve = (bytes: number) => request.reserve(bytes);
    const input: Item[] = [];
    for (const [i, value] of raw.entries()) {
      const param = `input[${i}]`;
      const item = inputItem(value, param, (type) => itemId(id, type, INPUT + i), reserve);
      input.push(item.type === "item_reference" ? await reader.resolve(item.id, param, conversation) : item);
    }
    const before = previous !== null ? await reader.history(previous) : conversation !== null ? await reader.conversation(conversation) : [];
    for (const { id } of input) {
      if (reader.ids.has(id)) throw bad(`Duplicate item found with id ${id}. Remove duplicate items from your input and try again.`, "input");
      reader.ids.add(id);
    }
    const context = current([...before, ...input], reserve);
    if (compactOnly && context.length === 0) throw bad("There is no conversation to compact.", "input");

    const same = (fields: string[]) => Object.fromEntries(fields.filter((f) => body[f] !== undefined && body[f] !== null).map((f) => [f, body[f]]));
    const files: Files = new Map();
    const build = async (items: Item[], order?: string): Promise<Generation> => {
      const messages = toMessages(items);
      if (instructions !== null) messages.unshift({ role: "system", content: instructions });
      if (order !== undefined) messages.push({ role: "developer", content: order });
      const chat: Json = {
        model: body.model,
        messages,
        stream,
        // With the tools of the answer: its cache is read where the system text stays the same too.
        ...offer(order === undefined ? body : { ...body, tool_choice: "none" }, tools),
        reasoning_effort: reasoning.effort ?? undefined,
        ...(order === undefined
          ? {
              response_format: chatFormat(textOptions.format),
              verbosity: textOptions.verbosity ?? undefined,
              max_completion_tokens: body.max_output_tokens ?? undefined,
              ...same(SAME),
            }
          : same(SAME_FOR_SUMMARY)),
      };
      let g: Generation;
      try {
        await withFiles(deps, request, messages, files);
        g = toGeneration(deps, request, chat);
      } catch (err) {
        throw renamed(err);
      }
      if (streamOptions.include_obfuscation === true) g.ignored.push("stream_options.include_obfuscation");
      if (summary === "concise" || summary === "detailed") g.emulated.push("reasoning.summary");
      if (include.some((what) => what !== SOURCES)) g.ignored.push("include");
      g.ignored.push(...UNUSED.filter((f) => body[f] !== undefined && body[f] !== null));
      if (background) {
        // nobody waits for it: it cannot go first
        if (g.tier === "priority") g.ignored.push("service_tier");
        g.tier = "background";
      }
      return g;
    };
    const g = await build(context, compactOnly ? SUMMARIZE_ALL : order);
    const service_tier = g.tier !== "background" ? (g.tier ?? "default") : body.service_tier === "flex" ? "flex" : "default";

    const created_at = nowSeconds();
    const response = (status: string, output: Item[], rest: Json = {}): Json => ({
      id,
      object: "response",
      created_at,
      status,
      background,
      completed_at: null,
      ...(conversation !== null && { conversation: { id: conversation } }),
      error: null,
      incomplete_details: null,
      instructions,
      max_output_tokens: body.max_output_tokens ?? null,
      max_tool_calls: maxToolCalls,
      model: body.model,
      output,
      parallel_tool_calls: body.parallel_tool_calls ?? true,
      previous_response_id: previous,
      prompt_cache_key: body.prompt_cache_key ?? null,
      prompt_cache_retention: body.prompt_cache_retention ?? null,
      reasoning: { effort: reasoning.effort ?? null, summary },
      safety_identifier: body.safety_identifier ?? null,
      service_tier,
      store: keep,
      temperature: body.temperature ?? 1,
      text: { format: textOptions.format ?? { type: "text" }, verbosity: textOptions.verbosity ?? "medium" },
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
    return {
      id, organization: organizationOf(request), g, stream, keep, background, input, context, fixed: tokensIn([instructions, tools]), build, threshold, compactOnly, truncate: truncation === "auto", spent: [], conversation,
      summary: summary !== null, sources: include.includes(SOURCES), response,
    };
  }

  const summaryBy = async (g: Generation, model: string, signal: AbortSignal, start?: () => void): Promise<Answer> => {
    const [answer] = await generate(deps, model, g, { ...silent, start }, signal);
    if (answer.text.trim() === "" || answer.finishReason !== "stop") throw new NoSummary(answer);
    return answer;
  };

  /** Puts one item in the place of the context, where it is larger than the caller wants it. */
  const compact = async (a: Asked, model: string, output: Output, signal: AbortSignal): Promise<void> => {
    if (a.spent.length > 0 || (a.threshold === null && !a.compactOnly)) return;
    const limit = a.threshold ?? Math.floor(longest * 0.75);
    const end = unanswered(a.context);
    const said = lastWords(a.context.slice(0, end), limit / 4);
    // Not where it would save little: it would be done again at every turn. A summary that is there already saves nothing.
    const saved = sizeOfAll(a.context.slice(0, end).filter((item) => item.type !== "compaction")) - sizeOfAll(said);
    if (!a.compactOnly && (sizeOfAll(a.context) + a.fixed <= limit || saved < limit / 4)) return;
    let answer: Answer;
    try {
      answer = await summaryBy(a.compactOnly ? a.g : await a.build(a.context, SUMMARIZE_ALL), model, signal, output.start);
    } catch (err) {
      if (a.compactOnly || !(err instanceof NoSummary || tooLong(err))) throw err;
      // The answer can do without: the context may still fit, or lose its beginning.
      if (err instanceof NoSummary) a.spent.push(err.answer);
      a.threshold = null;
      a.g.ignored.push("context_management");
      return;
    }
    a.spent.push(answer);
    // As messages the user's words would stand there like questions without an answer, and the model would begin again.
    const asked = said.filter((i) => i.role === "user");
    const summary = asked.length === 0 ? answer.text : `${answer.text}\n\nWhat the user wrote before, word for word, and what has been dealt with:\n${quoted(asked)}`;
    const whole = { said: said.filter((i) => i.role !== "user"), summary, open: a.context.slice(end).filter(spoken) };
    const item: Item = { id: itemId(a.id, "compaction", 0), type: "compaction", encrypted_content: sealedWhole(whole) };
    output.compacted(item);
    a.context = opened(item, whole);
    if (!a.compactOnly) a.g = await a.build(a.context);
    a.g.emulated.push("context_management");
  };

  /** Everything the model is asked for one response. Asked again, it goes on where it was refused. */
  const respond = async (a: Asked, model: string, output: Output, signal: AbortSignal): Promise<Answer> => {
    await compact(a, model, output, signal);
    if (a.compactOnly) {
      output.tellCompaction();
      return a.spent.pop()!;
    }
    const attempt = async () => (await generate(deps, model, a.g, output, signal))[0];
    const again = (err: unknown) => a.truncate && tooLong(err) && output.items.length === 0;
    try {
      return await attempt();
    } catch (err) {
      if (!again(err)) throw err;
      for (const share of SHARES) {
        const rest = lately(a.context, share * longest - a.fixed);
        if (rest.length === a.context.length) continue;
        a.context = rest;
        const { emulated, ignored } = a.g;
        a.g = await a.build(rest);
        a.g.emulated.push(...emulated, "truncation");
        a.g.ignored.push(...ignored);
        try {
          return await attempt();
        } catch (next) {
          if (!again(next)) throw next;
        }
      }
      throw err;
    }
  };

  const save = async (a: Asked, response: Json): Promise<void> => {
    if (a.keep) await store.put(a.organization, a.id, JSON.stringify({ response, input: a.input } satisfies Kept));
  };

  /** The response of a finished answer. Kept, and in its conversation, before it is told: the caller's next turn may name either at once. */
  const complete = async (a: Asked, output: Item[], answer: Answer): Promise<Json> => {
    const reason = answer.finishReason === "length" ? "max_output_tokens" : answer.finishReason === "content_filter" ? "content_filter" : undefined;
    const response = a.response(reason ? "incomplete" : "completed", output, {
      ...(reason ? { incomplete_details: { reason } } : { completed_at: nowSeconds() }),
      usage: usageOf(sumOf([...a.spent, answer])),
    });
    if (a.conversation !== null) await conversations.change(a.organization, a.conversation, (c) => append(c, [...a.input, ...output]));
    await save(a, response);
    return response;
  };

  /** Starts the run and leaves it to itself. */
  const inBackground = async (a: Asked, model: string, request: FastifyRequest): Promise<Run> => {
    const { log: errors } = request;
    const response = a.response("queued", []);
    // Four of its events have the whole response.
    const run = new Run(a.organization, { response, input: a.input }, request.held() + JSON.stringify(a.g.spec).length, a.stream ? new Log() : undefined, 4 * JSON.stringify(response).length);
    const { log, kept, abort: { signal } } = run;
    const tell = log ? numbered((line) => log.push(line)) : () => {};
    const output = new Output(a, tell);
    output.start = () => {
      if (kept.response.status !== "queued") return;
      kept.response = a.response("in_progress", []);
      tell("response.in_progress", { response: kept.response });
    };
    const outcome = async (): Promise<Json> => {
      try {
        const answer = await patiently(() => respond(a, model, output, signal), () => output.items.length > 0, signal);
        return await complete(a, output.items, answer);
      } catch (err) {
        output.finish(true);
        if (!signal.aborted && !(err instanceof HttpError)) errors.error(err);
        const stopped = new HttpError(502, "backend_error", "The server was stopped while it generated this response.");
        const response = run.cancelled ? a.response("cancelled", output.items) : a.response("failed", output.items, failure(signal.aborted ? stopped : toHttpError(err)));
        await save(a, response);
        return response;
      }
    };
    const begin = async () => {
      tell("response.created", { response: kept.response });
      tell("response.queued", { response: kept.response });
      await save(a, kept.response);
    };
    await runs.start(a.id, run, begin, async () => {
      const response = await outcome();
      kept.response = response;
      // OpenAI has no event for a cancelled response: its stream just ends.
      if (response.status !== "cancelled") tell(`response.${response.status}`, { response });
      if (log) await store.put(a.organization, eventsOf(a.id), log.lines.join("\n"));
    }, (err) => errors.error(err));
    return run;
  };

  app.post("/v1/responses", { bodyLimit: MAX_BODY_BYTES }, async (request, reply) => {
    const body = bodyOf(request);
    const a = await ask(request, body);
    const model = body.model as string;
    const headers = () => headersOf(a.g);

    if (a.background) {
      const { log } = await inBackground(a, model, request);
      if (log) {
        await follow(log, 0, reply, new Events(reply, headers));
        return reply;
      }
      reply.headers(headers());
      return a.response("queued", []);
    }

    const gone = callerGone(reply);
    const events = a.stream ? new Events(reply, headers) : undefined;
    const tell = numbered((line, type) => events?.send(line, type));
    let told = false;
    const emit = (type: string, fields: Json) => {
      if (!events) return;
      if (!told) {
        told = true;
        tell("response.created", { response: a.response("in_progress", []) });
        tell("response.in_progress", { response: a.response("in_progress", []) });
      }
      tell(type, fields);
    };
    const output = new Output(a, emit);
    let final: Json;
    try {
      final = await complete(a, output.items, await respond(a, model, output, gone.signal));
    } catch (err) {
      let failed: Json | undefined;
      failStream(events, renamed(err), request, reply, (e) => {
        output.finish(true);
        failed = a.response("failed", output.items, failure(e));
        emit("response.failed", { response: failed });
      });
      // The caller has been told: nothing is left to say when this fails too.
      if (failed) await save(a, failed).catch((e) => request.log.error(e));
      return reply;
    }

    if (!events) {
      reply.headers(headers());
      return final;
    }
    emit(`response.${final.status}`, { response: final });
    events.end();
    return reply;
  });

  app.post("/v1/responses/input_tokens", { bodyLimit: MAX_BODY_BYTES }, async (request, reply) => {
    const { model, input, previous_response_id, conversation, instructions, tools, tool_choice, parallel_tool_calls, text, reasoning, truncation, service_tier, priority } = bodyOf(request);
    const { g } = await ask(request, { model, input, previous_response_id, conversation, instructions, tools, tool_choice, parallel_tool_calls, text, reasoning, truncation, service_tier, priority });
    // The provider tells the size of a prompt it answers. One token is answer enough; a budget for thinking would ask for more.
    const { body } = g.spec;
    body.max_tokens = 1;
    if (body.thinking?.type === "enabled") body.thinking = { type: "disabled" };
    let answers: Answer[];
    try {
      answers = await generate(deps, model as string, g, silent, callerGone(reply).signal);
    } catch (err) {
      throw renamed(err);
    }
    g.emulated.push("input_tokens");
    reply.headers(headersOf(g));
    return { object: "response.input_tokens", input_tokens: tokensOf(answers).prompt };
  });

  // What the user and the operator said stays word for word, as at OpenAI; the model writes the rest as a summary.
  app.post("/v1/responses/compact", { bodyLimit: MAX_BODY_BYTES }, async (request, reply) => {
    const { model, input, previous_response_id, instructions, tools, reasoning, safety_identifier, service_tier, priority, prompt_cache_key, prompt_cache_retention, prompt_cache_options } = bodyOf(request);
    const asked = { model, input, previous_response_id, instructions, tools, reasoning, safety_identifier, service_tier, priority, prompt_cache_key, prompt_cache_retention, prompt_cache_options };
    const a = await ask(request, asked, SUMMARIZE);
    let answer: Answer;
    try {
      answer = await summaryBy(a.g, model as string, callerGone(reply).signal);
    } catch (err) {
      throw renamed(err);
    }
    a.g.emulated.push("compaction");
    reply.headers(headersOf(a.g));
    const said = lastWords(a.context, Infinity);
    return {
      id: a.id,
      object: "response.compaction",
      created_at: nowSeconds(),
      output: [...said, { id: itemId(a.id, "compaction", 0), type: "compaction", encrypted_content: sealed(answer.text) }],
      safety_identifier: safety_identifier ?? null,
      service_tier: a.g.tier ?? "default",
      usage: usageOf(tokensOf([answer])),
    };
  });

  app.get("/v1/responses/:id", async (request, reply) => {
    const query = request.query as Json;
    const { response } = await new Reader(store, runs, request).found();
    if (query.stream !== "true") return response;
    const from = query.starting_after === undefined ? 0 : Number(query.starting_after) + 1;
    if (!Number.isInteger(from) || from < 0) throw bad("Invalid 'starting_after': expected the sequence_number of an event.", "starting_after");
    const id = response.id as string;
    const organization = organizationOf(request);
    let log = runs.get(organization, id)?.log;
    if (!log) {
      const value = await store.get(organization, eventsOf(id));
      if (value === undefined) throw bad("This response cannot be streamed: only one created with 'background' and 'stream' can, for as long as its events are kept.", "stream");
      request.reserve(value.length);
      log = new Log(value.split("\n"), true);
    }
    await follow(log, from, reply, new Events(reply, () => ({})));
    return reply;
  });

  app.delete("/v1/responses/:id", async (request) => {
    const { id } = request.params as { id: string };
    const organization = organizationOf(request);
    // It would keep itself again at its end.
    await runs.get(organization, id)?.cancel();
    if (!RESPONSE_ID.test(id) || !(await store.delete(organization, id))) {
      throw new HttpError(404, "response_not_found", `Response with id '${id.slice(0, 100)}' not found.`);
    }
    await store.delete(organization, eventsOf(id));
    return { id, object: "response.deleted", deleted: true };
  });

  app.post("/v1/responses/:id/cancel", async (request) => {
    const run = runs.get(organizationOf(request), (request.params as { id: string }).id);
    if (run) {
      await run.cancel();
      return run.kept.response;
    }
    const { response } = await new Reader(store, runs, request).found();
    if (response.background !== true) throw bad("Cannot cancel a synchronous response.", null);
    return response;
  });

  // Everything the model was given: the items of earlier responses of the chain too, newest first.
  app.get("/v1/responses/:id/input_items", async (request) => {
    const reader = new Reader(store, runs, request);
    const { response, input } = await reader.found();
    const previous = response.previous_response_id as string | null;
    const all = [...(previous === null ? [] : await reader.history(previous, true)), ...input];
    // A turn after a compaction may bring back an item that this stands for.
    const once = [...new Map(all.map((item) => [item.id, item])).values()];
    return pageOf(once, request.query as Json, { limit: 20, max: 100, order: "desc" }, async (i) => i);
  });

  await conversationsRoute(app, conversations);
}
