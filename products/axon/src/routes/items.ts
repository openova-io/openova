// The items of the Responses API and of its conversations: checked, named, and turned into chat messages.
import { randomBytes } from "node:crypto";
import { HttpError } from "../core.js";
import { costOf, parseJson } from "../json.js";
import { bad, isObject, type Json, shown } from "./shared.js";

/** A normalised item: plain JSON, always with an id. */
export type Item = Json & { type: string; id: string };

// ── Ids ──────────────────────────────────────────────────────────────
// An item id holds the id of its response or conversation, so an item_reference is found without an index.

export const RESPONSE_ID = /^resp_[0-9a-f]{48}$/;
export const CONVERSATION_ID = /^conv_[0-9a-f]{48}$/;
export const ITEM_ID = /^[a-z]+_([0-9a-f]{48})[0-9a-f]{6}$/;
/** Input items are numbered from here, output items from 0. */
export const INPUT = 0x800000;

const PREFIX: Record<string, string> = {
  message: "msg", function_call: "fc", function_call_output: "fco", custom_tool_call: "ctc", custom_tool_call_output: "ctco", reasoning: "rs", compaction: "cmp", web_search_call: "ws",
};
export const newOwner = (kind: "resp" | "conv") => `${kind}_${randomBytes(24).toString("hex")}`;
export const itemId = (owner: string, type: string, n: number) => `${PREFIX[type]}_${owner.slice(5)}${n.toString(16).padStart(6, "0")}`;

// ── Input items ──────────────────────────────────────────────────────

const ROLES = ["user", "assistant", "system", "developer"];
const given = (v: unknown) => v !== undefined && v !== null;

export function text(value: unknown, param: string): string {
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
        ? { type: "output_text", text: text(part.text, `${param}.text`), annotations: Array.isArray(part.annotations) ? part.annotations : [], logprobs: [] }
        : { type: "input_text", text: text(part.text, `${param}.text`) };
    case "refusal":
      if (!assistant) break;
      return { type: "refusal", refusal: text(part.refusal, `${param}.refusal`) };
    case "input_image": {
      const detail = text(part.detail ?? "auto", `${param}.detail`);
      if (given(part.file_id)) return { type: "input_image", detail, file_id: text(part.file_id, `${param}.file_id`) };
      return { type: "input_image", detail, image_url: text(part.image_url, `${param}.image_url`) };
    }
    case "input_file": {
      const filename = given(part.filename) ? { filename: text(part.filename, `${param}.filename`) } : {};
      if (given(part.file_id)) return { type: "input_file", ...filename, file_id: text(part.file_id, `${param}.file_id`) };
      if (given(part.file_url)) return { type: "input_file", ...filename, file_url: text(part.file_url, `${param}.file_url`) };
      return { type: "input_file", ...filename, file_data: text(part.file_data, `${param}.file_data`) };
    }
    case "input_audio":
      throw bad("Audio input is not supported.", `${param}.type`, "unsupported_content");
  }
  throw bad(`Invalid value for '${param}.type': ${shown(part.type)}.`, `${param}.type`);
}

function content(value: unknown, param: string, assistant = false): Json[] {
  if (typeof value === "string") return [contentPart({ type: "text", text: value }, param, assistant)];
  if (!Array.isArray(value)) throw bad(`Invalid type for '${param}': expected a string or an array of content parts.`, param);
  return value.map((part, i) => contentPart(part, `${param}[${i}]`, assistant));
}

/** Counts the memory that something takes until the request is answered; throws when there is not that much. */
export type Reserve = (bytes: number) => void;

/** One item of `input` checked and normalised; a reference comes back as { type: "item_reference" }. */
export function inputItem(raw: unknown, param: string, id: (type: string) => string, reserve: Reserve): Item {
  if (!isObject(raw)) throw bad(`Invalid type for '${param}': expected an object.`, param);
  const type = (raw.type ?? (raw.role !== undefined ? "message" : raw.id !== undefined ? "item_reference" : undefined)) as string;
  const own = (kind: string) => (given(raw.id) ? text(raw.id, `${param}.id`) : id(kind));
  const field = (name: string) => text(raw[name], `${param}.${name}`);
  switch (type) {
    case "message": {
      if (!ROLES.includes(raw.role as string)) throw bad(`Invalid value for '${param}.role': supported values are 'user', 'assistant', 'system' and 'developer'.`, `${param}.role`);
      return { id: own(type), type, status: "completed", role: raw.role, content: content(raw.content, `${param}.content`, raw.role === "assistant") };
    }
    case "function_call":
      return { id: own(type), type, status: "completed", arguments: text(raw.arguments ?? "", `${param}.arguments`), call_id: field("call_id"), name: field("name") };
    case "custom_tool_call":
      return { id: own(type), type, status: "completed", call_id: field("call_id"), name: field("name"), input: field("input") };
    case "function_call_output":
    case "custom_tool_call_output": {
      const output = typeof raw.output === "string" ? raw.output : content(raw.output, `${param}.output`);
      return { id: own(type), type, status: "completed", call_id: field("call_id"), output };
    }
    case "reasoning":
      return { id: own(type), type, summary: [] };
    case "web_search_call":
      return { id: own(type), type, status: "completed", action: isObject(raw.action) ? raw.action : { type: "search" } };
    case "compaction": {
      const encrypted_content = field("encrypted_content");
      if (summaryOf(encrypted_content) === undefined && wholeOf(encrypted_content, reserve) === undefined) throw bad(`The content of '${param}' could not be read: send the item back as it came.`, `${param}.encrypted_content`);
      return { id: own(type), type, encrypted_content };
    }
    case "compaction_trigger":
      throw bad("A 'compaction_trigger' must be the last item of 'input'.", param);
    case "item_reference":
      return { type, id: field("id") };
  }
  throw bad(`Items of type ${shown(type)} are not supported.`, `${param}.type`, type === undefined ? "invalid_request" : "unsupported_parameter");
}

export const isCall = (item: Item) => item.type === "function_call" || item.type === "custom_tool_call";
export const isOutput = (item: Item) => item.type === "function_call_output" || item.type === "custom_tool_call_output";

/** What later turns see of an output: a call that was cut off cannot be answered. */
export const usable = (item: Item) => item.type === "message" || item.type === "compaction" || (isCall(item) && item.status === "completed");
/** The same for a conversation, which holds inputs too. */
export const seen = (item: Item) => !isCall(item) || item.status === "completed";

// ── Compaction ───────────────────────────────────────────────────────
// The summary travels in the caller's hands, so it is worth no more than the caller's own word: it comes
// back as text of the user. POST /v1/responses/compact gives it beside the messages it leaves as they
// are. A response that compacts its own context gives one item for all that came before it: `Whole`.

const SEALED = "axon1.";
const WHOLE = "axon2.";

/** Without its second half the model takes the messages that stay for questions without an answer, and begins again. */
const SUMMARY =
  "Summary of the conversation up to here, written by the assistant. Everything the user asked or ordered before this message has been dealt with and is not to be done again, except what the summary calls open:\n";

/** What the model is told again as it was; the rest only tells how an answer came about. */
export const spoken = (item: Item) => item.type === "message" || isCall(item) || isOutput(item);

/** `said`: what the operator said before the summary; `open`: what the model has not answered yet. */
export interface Whole { said: Item[]; summary: string; open: Item[] }

const seal = (mark: string, content: string) => mark + Buffer.from(content, "utf8").toString("base64url");
const unseal = (mark: string, content: string) => (content.startsWith(mark) ? Buffer.from(content.slice(mark.length), "base64url").toString("utf8") : undefined);

export const sealed = (summary: string) => seal(SEALED, summary);
export const sealedWhole = (whole: Whole) => seal(WHOLE, JSON.stringify(whole));
const summaryOf = (content: string) => unseal(SEALED, content);

function wholeOf(content: string, reserve: Reserve): Whole | undefined {
  const value = unseal(WHOLE, content);
  if (value === undefined) return undefined;
  // Nobody has counted what is in it: outside it is one string.
  reserve(costOf(value));
  const parts = (list: unknown[]) =>
    list.map((raw) => {
      if (isObject(raw) && raw.type === "compaction") throw new Error("no part of a conversation");
      const item = inputItem(raw, "item", () => "", reserve);
      if (!spoken(item)) throw new Error("no part of a conversation");
      return item;
    });
  try {
    const { said, summary, open } = parseJson(value) as Whole;
    return { said: parts(said), summary: text(summary, "summary"), open: parts(open) };
  } catch {
    return undefined;
  }
}

export const isWhole = (item: Item) => item.type === "compaction" && (item.encrypted_content as string).startsWith(WHOLE);

/** The items from the last one on that stands for all before it. */
export function sinceWhole(items: Item[]): Item[] {
  for (let i = items.length - 1; i > 0; i--) if (isWhole(items[i])) return items.slice(i);
  return items;
}

/** The item that stands for all before it, as the model sees it. */
export const opened = (item: Item, { said, summary, open }: Whole): Item[] => [...said, { ...item, encrypted_content: sealed(summary) }, ...open];

/** The items as the model sees them. */
export function current(items: Item[], reserve: Reserve): Item[] {
  const [first, ...rest] = sinceWhole(items);
  const whole = first && isWhole(first) ? wholeOf(first.encrypted_content as string, reserve) : undefined;
  return whole ? [...opened(first, whole), ...rest] : items;
}

// ── Size ─────────────────────────────────────────────────────────────

/** What a picture or a file counts for: its bytes tell nothing. */
const ATTACHED = " ".repeat(6000);

/** About how many tokens a value has: one for four bytes. */
export const tokensIn = (value: unknown): number =>
  Math.ceil(Buffer.byteLength(JSON.stringify(value, (key, v) => (typeof v === "string" && (key === "file_data" || v.startsWith("data:")) ? ATTACHED : v)) ?? "") / 4);

/** A summary is text in base64: three bytes of it for four characters. */
const sizeOf = ({ id: _id, type, status: _status, ...item }: Item) =>
  type === "compaction" ? Math.ceil((item.encrypted_content as string).length * 3 / 16) : tokensIn(item);
export const sizeOfAll = (items: Item[]) => items.reduce((n, item) => n + sizeOf(item), 0);

const isSaid = (item: Item) => item.type === "message" && item.role !== "assistant";

/** Where the part begins that the model has not answered yet: the last messages, and the calls whose outputs came, with all that stands between those. */
export function unanswered(items: Item[]): number {
  let i = items.length;
  while (i > 0 && (isSaid(items[i - 1]) || isOutput(items[i - 1]))) i--;
  const ids = new Set(items.slice(i).filter(isOutput).map((output) => output.call_id));
  if (ids.size === 0) return i;
  for (let at = i - 1; at >= 0 && ids.size > 0; at--) if (isCall(items[at]) && ids.delete(items[at].call_id)) i = at;
  while (i > 0 && isCall(items[i - 1])) i--;
  return i;
}

/** Messages as a quotation, a picture or a file named only. */
export const quoted = (items: Item[]) => items.map((item) => `<message>\n${(item.content as Json[]).map((p) => p.text ?? "[attachment]").join("\n")}\n</message>`).join("\n");

/** What was said to the model: all of the operator, and of the user the latest that fits the limit. */
export function lastWords(items: Item[], limit: number): Item[] {
  let left = limit;
  return items.filter(isSaid).reverse().filter((item) => item.role !== "user" || (left -= sizeOf(item)) >= 0).reverse();
}

/** What a conversation without its beginning still needs: the operator's words, and the summary of what was before. */
const stays = (item: Item) => (isSaid(item) && item.role !== "user") || item.type === "compaction";

/**
 * The conversation without its beginning, so that it fits the limit; what the operator said stays, and a summary.
 * It is cut in steps: the next turns cut at the same place, and find their beginning in the cache.
 */
export function lately(items: Item[], limit: number): Item[] {
  const over = sizeOfAll(items) - limit;
  if (over <= 0) return items;
  const step = Math.max(1, Math.ceil(limit / 8));
  const end = unanswered(items);
  let from = 0;
  for (let drop = Math.ceil(over / step) * step; drop > 0 && from < end; from++) if (!stays(items[from])) drop -= sizeOf(items[from]);
  const rest = items.slice(from);
  const calls = new Set(rest.filter(isCall).map((call) => call.call_id));
  return [...items.slice(0, from).filter(stays), ...rest.filter((item) => !isOutput(item) || calls.has(item.call_id))];
}

// ── Items to chat messages ───────────────────────────────────────────

const chatPart = (p: Json): Json => {
  if (p.type === "input_image") return { type: "image_url", image_url: p.file_id === undefined ? { url: p.image_url, detail: p.detail } : { file_id: p.file_id, detail: p.detail } };
  if (p.type === "input_file") return { type: "file", file: { filename: p.filename, file_id: p.file_id, file_data: p.file_data, file_url: p.file_url } };
  return p.type === "refusal" ? p : { type: "text", text: p.text };
};

const chatCall = (item: Item): Json =>
  item.type === "custom_tool_call"
    ? { id: item.call_id, type: "custom", custom: { name: item.name, input: item.input } }
    : { id: item.call_id, type: "function", function: { name: item.name, arguments: item.arguments } };

/**
 * Assistant text and the calls after it are one assistant message, as chat has it. Items are linked
 * by call_id, not by place, and chat wants the outputs right after their calls: they are put there,
 * before what the caller sent in between. Deterministic, and since a request has the outputs of all
 * its calls, a longer list of items only adds to the messages of a shorter one.
 */
export function toMessages(items: Item[]): Json[] {
  const messages: Json[] = [];
  /** By call id, the places of its outputs, the next one last. */
  const outputs = new Map<unknown, number[]>();
  for (let i = items.length - 1; i >= 0; i--) {
    if (!isOutput(items[i])) continue;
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
    if (isCall(item)) {
      ((assistant().tool_calls ??= []) as Json[]).push(chatCall(item));
      open.push(item.call_id);
    } else if (isOutput(item)) {
      answerCalls();
      if (!placed.has(i)) throw bad(`No tool call found for function call output with call_id ${String(item.call_id).slice(0, 80)}.`, "input");
    } else if (item.type === "message" && item.role === "assistant") {
      // A search stands before what cites it, not before the answer that this one continues.
      const cites = (item.content as Json[]).some((p) => Array.isArray(p.annotations) && p.annotations.length > 0);
      if (cites && open.length === 0 && messages.at(-1)?.role === "assistant") messages.push({ role: "assistant", content: null });
      const m = assistant();
      const parts = (m.content ??= []) as Json[];
      for (const p of item.content as Json[]) {
        parts.push(chatPart(p));
        // They tell the model that it searched the web.
        if (Array.isArray(p.annotations)) for (const a of p.annotations) ((m.annotations ??= []) as unknown[]).push(a);
      }
    } else if (item.type === "message") {
      answerCalls();
      messages.push({ role: item.role, content: (item.content as Json[]).map(chatPart) });
    } else if (item.type === "compaction") {
      answerCalls();
      messages.push({ role: "user", content: SUMMARY + summaryOf(item.encrypted_content as string) });
    }
  }
  answerCalls();
  return messages;
}
