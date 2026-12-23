// The items of the Responses API and of its conversations: checked, named, and turned into chat messages.
import { randomBytes } from "node:crypto";
import { HttpError } from "../core.js";
import { bad, isObject, type Json } from "./shared.js";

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
  throw bad(`Invalid value for '${param}.type': ${JSON.stringify(String(part.type).slice(0, 64))}.`, `${param}.type`);
}

function content(value: unknown, param: string, assistant = false): Json[] {
  if (typeof value === "string") return [contentPart({ type: "text", text: value }, param, assistant)];
  if (!Array.isArray(value)) throw bad(`Invalid type for '${param}': expected a string or an array of content parts.`, param);
  return value.map((part, i) => contentPart(part, `${param}[${i}]`, assistant));
}

/** One item of `input` checked and normalised; a reference comes back as { type: "item_reference" }. */
export function inputItem(raw: unknown, param: string, id: (type: string) => string): Item {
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
      if (summaryOf(encrypted_content) === undefined) throw bad(`The content of '${param}' could not be read: send back the item as POST /v1/responses/compact gave it.`, `${param}.encrypted_content`);
      return { id: own(type), type, encrypted_content };
    }
    case "item_reference":
      return { type, id: field("id") };
  }
  throw bad(`Items of type ${JSON.stringify(String(type).slice(0, 64))} are not supported.`, `${param}.type`, type === undefined ? "invalid_request" : "unsupported_parameter");
}

const isCall = (item: Item) => item.type === "function_call" || item.type === "custom_tool_call";
const isOutput = (item: Item) => item.type === "function_call_output" || item.type === "custom_tool_call_output";

/** What later turns see of an output: a call that was cut off cannot be answered. */
export const usable = (item: Item) => item.type === "message" || (isCall(item) && item.status === "completed");
/** The same for a conversation, which holds inputs too. */
export const seen = (item: Item) => !isCall(item) || item.status === "completed";

// ── Compaction ───────────────────────────────────────────────────────
// The summary travels in the caller's hands, so it is worth no more than the caller's own word: it comes
// back as text of the user.

const SEALED = "axon1.";

export const sealed = (summary: string) => SEALED + Buffer.from(summary, "utf8").toString("base64url");

function summaryOf(content: string): string | undefined {
  return content.startsWith(SEALED) ? Buffer.from(content.slice(SEALED.length), "base64url").toString("utf8") : undefined;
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
      messages.push({ role: "user", content: `Summary of the conversation up to here, written by the assistant:\n${summaryOf(item.encrypted_content as string)}` });
    }
  }
  answerCalls();
  return messages;
}
