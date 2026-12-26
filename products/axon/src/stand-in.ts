// The stand-in: an upstream that asks nobody. While no login is stored it answers in the place of a
// model (AXON_STAND_IN), so that a product can prove its whole way through the gateway. It knows
// nothing. It says that it is a stand-in, fills a form with as little as the form allows, and calls a
// tool only when it must or when the last message names the tool. The errors a product has to live
// with come at a word in the last message, such as "stand-in:429" (README, "The stand-in").
import { createHash, randomUUID } from "node:crypto";
import { setTimeout as sleep } from "node:timers/promises";
import { createContext, runInContext } from "node:vm";
import { HttpError, type Logins, type ProviderMessage, type RunEvent, type RunSpec, type Upstream, type Usage } from "./core.js";
import { promptTokens } from "./engine.js";
import { CONSTRAINTS, isObject, merge, refTarget } from "./schema.js";
import { CALL_ONE, callThis, JSON_INSTRUCTION, SCHEMA_FOLLOWS } from "./translate.js";

type Json = Record<string, unknown>;

/** An answer comes in at most this many pieces of at least this many characters, with this pause between them. */
const PIECES = 60;
const PIECE_CHARS = 8;
const PAUSE_MS = 20;
/** "stand-in:slow" waits this long before the first piece: longer than a person does. */
export const SLOW_MS = 20000;
/** Refused requests that are remembered, to be answered when they come again. */
const REFUSED_MAX = 1000;
const QUOTED_CHARS = 200;
/** The last characters of a message, in which the name of a tool is looked for. */
const NEAR = 100_000;

// ---- A value of a given form

const WORD = "stand-in";
const FORMATS: Record<string, string> = {
  "date-time": "2026-01-01T00:00:00Z",
  date: "2026-01-01",
  time: "00:00:00Z",
  duration: "P1D",
  email: "stand-in@example.com",
  hostname: "example.com",
  uri: "https://example.com/stand-in",
  ipv4: "192.0.2.1",
  ipv6: "2001:db8::1",
  uuid: "00000000-0000-4000-8000-000000000000",
};
/** Tried on a pattern. */
const TRIES = [WORD, "standin", "STANDIN", "a", "A", "1", "en", "US", "en-US", "USD", "2026", "12:00", "2026-01-01", "#000000", "1.0.0", "+15550100"];
/** Unions deeper than this take the shorter way, and lists end: a form may contain itself. */
const DEEP = 12;
/**
 * A caller's form may ask for any size, and its pattern for any time. One that needs more than this is refused: half
 * of a value would break the form. The time ends a pattern that is being tried, too.
 */
const MAX_DEPTH = 200;
const MAX_CHARS = 100_000;
const MAX_MS = 200;
const tooLarge = () => new HttpError(400, "invalid_request", "The stand-in cannot make a value of this form: it asks for too much.");

const numeric = (v: unknown): v is number => typeof v === "number" && Number.isFinite(v);
const textOf = (v: unknown) => (typeof v === "string" ? v : undefined);

/** What the provider's grammar cannot hold stands as words in the description (schema.ts): here it counts again. */
function whole(s: Json): Json {
  const said = textOf(s.description) ?? "";
  const at = said.lastIndexOf(CONSTRAINTS);
  if (at < 0) return s;
  try {
    const more: unknown = JSON.parse(said.slice(at + CONSTRAINTS.length));
    return isObject(more) ? { ...s, ...more } : s;
  } catch {
    return s;
  }
}

function text(s: Json, i: number): string {
  let value = FORMATS[textOf(s.format) ?? ""] ?? (i > 0 ? `${WORD} ${i + 1}` : WORD);
  if (typeof s.pattern === "string" && s.format === undefined) {
    try {
      const pattern = new RegExp(s.pattern, "u");
      value = TRIES.find((t) => pattern.test(t)) ?? value;
    } catch {
      // no pattern of this language
    }
  }
  if (numeric(s.maxLength)) value = value.slice(0, s.maxLength);
  if (!numeric(s.minLength)) return value;
  if (s.minLength > MAX_CHARS) throw tooLarge();
  return value.padEnd(s.minLength, ".");
}

/** The middle of its bounds; else 1, which is also a share or a confidence. Whole numbers count up: they may be names. */
function number(s: Json, i: number, integer: boolean): number {
  const [least, most] = [s.minimum ?? s.exclusiveMinimum, s.maximum ?? s.exclusiveMaximum];
  let v = integer ? 1 + i : 1;
  if (numeric(least) && numeric(most)) v = (least + most) / 2;
  else if (numeric(least)) v = Math.max(v, least + 1);
  else if (numeric(most)) v = Math.min(v, most - 1);
  if (numeric(s.multipleOf) && s.multipleOf > 0) v = Math.round(v / s.multipleOf) * s.multipleOf;
  if (!integer) return v;
  const down = Math.floor(v);
  return numeric(least) && (down < least || (down === least && s.minimum === undefined)) ? Math.ceil(v) : down;
}

/**
 * A value of the form: only what the form requires, so that a product is told nothing it would act on. A list has one
 * entry, or one for each name that its entries may carry (a score for each dimension); a list of bare numbers stays
 * empty, because they would point at something of the caller's. Throws 400 when it would be too large.
 */
export function sample(root: Json, room = { left: MAX_CHARS }): unknown {
  const spend = (characters: number) => {
    room.left -= characters;
    if (room.left < 0) throw tooLarge();
  };
  /** The schema that a reference names, with its parts in one. */
  const follow = (s: unknown, depth = 0): Json => {
    for (let n = 0; isObject(s) && typeof s.$ref === "string" && n < DEEP; n++) s = refTarget(root, s.$ref);
    if (!isObject(s)) return {};
    const { allOf, ...rest } = whole(s);
    return Array.isArray(allOf) && depth < DEEP ? allOf.map((part) => follow(part, depth + 1)).reduce(merge, rest) : rest;
  };
  const given = (value: unknown) => {
    spend(JSON.stringify(value)?.length ?? 0);
    return value;
  };
  const typeOf = (s: Json): unknown => {
    const types = Array.isArray(s.type) ? s.type : [s.type];
    const guess = isObject(s.properties) ? "object" : s.items !== undefined || s.prefixItems !== undefined ? "array" : undefined;
    return types.find((t) => t !== undefined && t !== "null") ?? types[0] ?? guess;
  };
  const points = (s: Json, depth = 0): boolean => {
    const type = typeOf(s);
    if (type === "array") return depth < DEEP && points(follow(s.items), depth + 1);
    return (type === "integer" || type === "number") && s.enum === undefined && s.const === undefined;
  };
  const names = (s: Json): number => {
    const { properties } = s;
    if (!isObject(properties) || !Array.isArray(s.required)) return 1;
    return Math.max(1, ...s.required.map((k) => follow(properties[String(k)]).enum).map((e) => (Array.isArray(e) ? e.length : 1)));
  };

  const make = (schema: unknown, i: number, depth: number): unknown => {
    if (depth > MAX_DEPTH) throw tooLarge();
    spend(1);
    const s = follow(schema);
    if (s.const !== undefined) return given(s.const);
    if (Array.isArray(s.enum)) {
      const values = s.enum.filter((v) => v !== null);
      return values.length > 0 ? given(values[i % values.length]) : null;
    }
    const union = s.anyOf ?? s.oneOf;
    if (Array.isArray(union) && union.length > 0) {
      const { anyOf: _, oneOf: __, ...rest } = s;
      const options = union.map((o) => follow(o));
      const values = options.filter((o) => o.type !== "null");
      if (values.length === 0 || (depth > DEEP && values.length < options.length)) return null;
      return make(merge(rest, depth > DEEP ? values.at(-1)! : values[0]), i, depth + 1);
    }
    const type = typeOf(s);
    if (type === "object") {
      const properties = isObject(s.properties) ? s.properties : {};
      const required = Array.isArray(s.required) ? s.required.map(String) : [];
      return Object.fromEntries(required.map((k) => [given(k), make(properties[k], i, depth + 1)]));
    }
    if (type === "array") {
      const first = Array.isArray(s.prefixItems) ? s.prefixItems : [];
      const item = follow(s.items);
      const wanted = first.length > 0 || depth > DEEP || points(item) ? first.length : names(item);
      const length = Math.min(Math.max(wanted, numeric(s.minItems) ? s.minItems : 0), numeric(s.maxItems) ? s.maxItems : Infinity);
      const list: unknown[] = [];
      while (list.length < length) list.push(make(first[list.length] ?? s.items, list.length, depth + 1));
      return list;
    }
    if (type === "number" || type === "integer") return number(s, i, type === "integer");
    if (type === "boolean") return false;
    return type === "null" ? null : given(text(s, i));
  };
  return make(root, 0, 0);
}

const shell = createContext({ work: undefined as unknown });

/** A value of each form as JSON; throws 400 when together they ask for too many characters or for too much time. */
export function fill(forms: Json[]): string[] {
  shell.work = () => {
    const room = { left: MAX_CHARS };
    return forms.map((form) => JSON.stringify(sample(form, room)));
  };
  try {
    return runInContext("work()", shell, { timeout: MAX_MS }) as string[];
  } catch (err) {
    const late = (err as NodeJS.ErrnoException).code === "ERR_SCRIPT_EXECUTION_TIMEOUT";
    throw late || err instanceof RangeError ? tooLarge() : err;
  } finally {
    shell.work = undefined;
  }
}

// ---- What was asked

/** The last message of the user: its text without what the operator or Axon put in, what a tool answered, and how many files came with it. */
function lastOf(messages: ProviderMessage[]): { said: string; tool: string | undefined; files: number } {
  const content = messages.filter((m) => m.role === "user").at(-1)?.content ?? [];
  const texts = (blocks: unknown) => (Array.isArray(blocks) ? blocks : []).filter((b) => b.type === "text").map((b) => String(b.text)).join("\n");
  const results = content.filter((b) => b.type === "tool_result");
  return {
    said: texts(content.filter((b) => !String(b.text).startsWith("<operator-message"))),
    tool: results.length > 0 ? texts(results.flatMap((b) => b.content as unknown[])) : undefined,
    files: content.filter((b) => b.type === "image" || b.type === "document").length,
  };
}

const wordIn = (said: string) => /\bstand-in:([a-z0-9]+)/.exec(said)?.[1];

function quote(said: string): string {
  const characters = [...said.slice(0, 4 * QUOTED_CHARS)];
  return `"${characters.slice(0, QUOTED_CHARS).join("")}${characters.length > QUOTED_CHARS ? "..." : ""}"`;
}

/** The form the answer must have: the provider's own field, or the one that Axon asks for in words. */
function formOf({ system, body }: RunSpec): Json | undefined {
  const { format } = (body.output_config ?? {}) as { format?: { schema?: unknown } };
  if (isObject(format?.schema)) return format.schema;
  const at = system.lastIndexOf(SCHEMA_FOLLOWS);
  if (at < 0) return undefined;
  try {
    const schema: unknown = JSON.parse(system.slice(at + SCHEMA_FOLLOWS.length).split("\n", 1)[0]);
    return isObject(schema) ? schema : undefined;
  } catch {
    return undefined;
  }
}

/** Whether the name stands in the text as a word of its own. */
function isNamed(said: string, name: string): boolean {
  for (let at = said.indexOf(name); at >= 0; at = said.indexOf(name, at + 1)) {
    if (!/[\w-]/.test((said[at - 1] ?? " ") + (said[at + name.length] ?? " "))) return true;
  }
  return false;
}

/** The tools to call: the one the caller forces, else those the last message names, else the first when one must be. */
function callsOf({ body }: RunSpec, said: string): Json[] {
  const choice = (body.tool_choice ?? { type: "auto" }) as { type: string; name?: string; disable_parallel_tool_use?: boolean };
  // the web search is the provider's own and has no form
  const tools = (body.tools ?? []).filter((t) => isObject(t.input_schema));
  if (choice.type === "none" || tools.length === 0) return [];
  const forced = tools.find((t) => (choice.type === "tool" ? t.name === choice.name : said.endsWith(callThis(String(t.name)))));
  if (choice.type === "tool" || forced) return forced ? [forced] : [];
  const near = said.slice(-NEAR);
  const named = tools.filter((t) => isNamed(near, String(t.name)));
  const calls = named.length > 0 || (choice.type !== "any" && !said.endsWith(CALL_ONE)) ? named : tools.slice(0, 1);
  return choice.disable_parallel_tool_use ? calls.slice(0, 1) : calls;
}

// ---- The errors at a word

interface Refusal {
  /** The same request is answered when it comes again. */
  once?: boolean;
  error(): HttpError;
}

const REFUSALS = new Map<string, Refusal>([
  ["429", { once: true, error: () => new HttpError(429, "rate_limit_exceeded", "the backend is at capacity", 2) }],
  ["quota", { error: () => new HttpError(429, "rate_limit_exceeded", "every login of the pool is at its limit", 3600) }],
  ["502", { once: true, error: () => new HttpError(502, "backend_error", "the backend failed") }],
  ["503", { error: () => new HttpError(503, "simulation_credential_invalid", "no login of the pool has a valid credential") }],
  ["context", { error: () => new HttpError(400, "context_length_exceeded", "prompt is too long", undefined, "messages") }],
]);

/** It asks nobody, so its one login is always there. */
export const NO_LOGINS: Logins = { size: 1, acquire: () => ({ name: WORD, token: "" }), release() {}, failed() {}, observe() {} };

export class StandIn implements Upstream {
  /** Requests refused once. */
  private refused = new Set<string>();

  stats = () => ({ warm: 0, warmHits: 0, coldStarts: 0 });
  async close(): Promise<void> {}

  /** The forms that were filled, for the further answers to a request. */
  private filled = new WeakMap<Json, string>();

  private fill(form: Json): string {
    if (!this.filled.has(form)) this.filled.set(form, fill([form])[0]);
    return this.filled.get(form)!;
  }

  /** Throws the error that the last message asks for, or 400 for a form that cannot be filled. */
  check(spec: RunSpec): void {
    const { system, body } = spec;
    const { said } = lastOf(body.messages);
    const refusal = REFUSALS.get(wordIn(said) ?? "");
    if (!refusal) {
      const calls = callsOf(spec, said).map((t) => t.input_schema as Json);
      const form = calls.length > 0 ? undefined : formOf(spec);
      const forms = form ? [form] : calls;
      for (const [i, value] of fill(forms).entries()) this.filled.set(forms[i], value);
      return;
    }
    if (refusal.once) {
      const key = createHash("sha256").update(JSON.stringify([system, body.messages])).digest("hex");
      if (this.refused.delete(key)) return;
      this.refused.add(key);
      if (this.refused.size > REFUSED_MAX) this.refused.delete(this.refused.values().next().value as string);
    }
    throw refusal.error();
  }

  async *run(spec: RunSpec, _token: string, signal: AbortSignal): AsyncGenerator<RunEvent> {
    const { body } = spec;
    const { said, tool, files } = lastOf(body.messages);
    const word = wordIn(said);
    const usage: Usage = { input: promptTokens(spec), cacheRead: 0, cacheWrite: 0, output: 0, reasoning: 0 };
    yield { kind: "usage", usage };
    if (word === "slow") await sleep(SLOW_MS, undefined, { signal });
    if (word === "refusal") return yield { kind: "end", stopReason: "refusal", stopSequence: null, usage };

    let made = 0;
    const thinking = (body.thinking ?? {}) as { type?: string; display?: string };
    if (thinking.type === "enabled" || thinking.display === "summarized") {
      const thought = "There is no model here that thinks.";
      yield { kind: "reasoning", text: thought };
      usage.reasoning = Math.ceil(thought.length / 4);
      made += thought.length;
    }

    const calls = callsOf(spec, said);
    let stopReason = calls.length > 0 ? "tool_use" : "end_turn";
    let stopSequence: string | null = null;
    /** Half of it at "stand-in:length" and "stand-in:break", and no more than there is room for. */
    const cut = (answer: string, room: number): string[] => {
      const characters = [...answer];
      const end = word === "length" || word === "break" ? Math.ceil(characters.length / 2) : room;
      if (characters.length > end) [stopReason, stopSequence] = ["max_tokens", null];
      return pieces(characters.slice(0, end));
    };
    for (const [index, t] of calls.entries()) {
      yield { kind: "tool_start", index, id: `toolu_${randomUUID().replaceAll("-", "")}`, name: String(t.name) };
      for (const json of cut(this.fill(t.input_schema as Json), Infinity)) {
        yield { kind: "tool_args", index, json };
        made += json.length;
        await sleep(PAUSE_MS, undefined, { signal });
      }
      if (stopReason === "max_tokens") break;
    }

    if (calls.length === 0) {
      const heard = tool !== undefined ? `The tool answered: ${quote(tool)}` : `You wrote: ${quote(said)}`;
      let answer = `This is a stand-in answer: no model is connected. ${heard}${files > 0 ? ` Files received: ${files}.` : ""}`;
      const form = formOf(spec);
      if (form) answer = this.fill(form);
      else if (spec.system.includes(JSON_INSTRUCTION)) answer = JSON.stringify({ answer });
      for (const stop of body.stop_sequences ?? []) {
        const at = answer.indexOf(stop);
        if (at < 0) continue;
        answer = answer.slice(0, at);
        [stopReason, stopSequence] = ["stop_sequence", stop];
      }
      for (const text of cut(answer, body.max_tokens * 4)) {
        yield { kind: "text", text };
        made += text.length;
        await sleep(PAUSE_MS, undefined, { signal });
      }
    }
    if (word === "break") return yield { kind: "error", status: 500, message: "the stand-in was told to break off" };
    yield { kind: "end", stopReason, stopSequence, usage: { ...usage, output: Math.max(1, Math.ceil(made / 4)) } };
  }
}

function pieces(characters: string[]): string[] {
  const size = Math.max(PIECE_CHARS, Math.ceil(characters.length / PIECES));
  return Array.from({ length: Math.ceil(characters.length / size) }, (_, n) => characters.slice(n * size, (n + 1) * size).join(""));
}
