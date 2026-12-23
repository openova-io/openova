// The function calls of before `tools`: `functions`, `function_call` and messages of role "function",
// rewritten as the tools they became. An error still names the caller's own field.
import { HttpError } from "./core.js";
import { isObject } from "./schema.js";

type Json = Record<string, unknown>;

const absent = (v: unknown): v is null | undefined => v === undefined || v === null;
const invalid = (param: string, message: string) => new HttpError(400, "invalid_request", message, undefined, param);

/** The old fields are in use, so the answer names its call the old way too. */
export const isLegacy = (body: Json): boolean => !absent(body.functions) || !absent(body.function_call);

/** The old API lets a call go without a result; the provider does not. */
const NO_RESULT = "(no result)";

export interface Modern {
  body: Json;
  /** An error of the rewritten request, in the names and places of the caller's. */
  back(err: unknown): unknown;
  /** A field of the rewritten request, as the caller calls it. */
  field(name: string): string;
}

/** The list with tool calls and tool messages, and for each message the place of the one it comes from. */
function rewrite(list: unknown[]): { messages: unknown[]; origin: number[] } {
  const messages: unknown[] = [];
  const origin: number[] = [];
  /** The call that waits for its result. An id says only its place, so the same history gives the same bytes. */
  let open: { id: string; name: unknown } | undefined;
  const push = (m: unknown, i: number) => {
    messages.push(m);
    origin.push(i);
  };
  const result = (content: unknown, i: number) => {
    push({ role: "tool", tool_call_id: open!.id, content }, i);
    open = undefined;
  };
  const call = (rest: Json, fn: unknown, i: number) => {
    open = { id: `fn_${i}`, name: isObject(fn) ? fn.name : undefined };
    push({ ...rest, tool_calls: [{ id: open.id, type: "function", function: fn }] }, i);
  };
  for (const [i, m] of list.entries()) {
    const role = isObject(m) ? m.role : undefined;
    if (open && !(role === "function" && (m as Json).name === open.name)) result(NO_RESULT, i);
    if (isObject(m) && role === "function") {
      if (!open) call({ role: "assistant", content: null }, { name: m.name, arguments: "{}" }, i);
      result(m.content ?? "", i);
    } else if (isObject(m) && role === "assistant" && !absent(m.function_call)) {
      if (!absent(m.tool_calls)) throw invalid(`messages[${i}].function_call`, `Invalid 'messages[${i}]': 'function_call' and 'tool_calls' cannot be used together.`);
      const { function_call, tool_calls: _, ...rest } = m;
      call(rest, function_call, i);
    } else push(m, i);
  }
  if (open) result(NO_RESULT, list.length - 1);
  return { messages, origin };
}

function choiceOf(v: unknown): unknown {
  if (absent(v) || v === "auto" || v === "none") return v;
  if (isObject(v) && typeof v.name === "string") return { type: "function", function: { name: v.name } };
  throw invalid("function_call", "Invalid 'function_call': expected 'none', 'auto' or an object with the 'name' of a function.");
}

export function modern(req: Json): Modern {
  const list = Array.isArray(req.messages) ? req.messages : [];
  const old = list.some((m) => isObject(m) && (m.role === "function" || !absent(m.function_call)));
  const legacy = isLegacy(req);
  if (!old && !legacy) return { body: req, back: (err) => err, field: (name) => name };

  const body = { ...req };
  let origin: number[] | undefined;
  if (old) ({ messages: body.messages, origin } = rewrite(list));
  if (legacy) {
    if (!absent(req.tools) || !absent(req.tool_choice)) {
      throw invalid(absent(req.functions) ? "function_call" : "functions", "The deprecated 'functions' and 'function_call' cannot be used together with 'tools' and 'tool_choice'.");
    }
    if (!absent(req.functions) && !Array.isArray(req.functions)) throw invalid("functions", "Invalid type for 'functions': expected an array.");
    const functions = (req.functions ?? []) as unknown[];
    delete body.functions;
    delete body.function_call;
    if (functions.length > 0) {
      body.tools = functions.map((f) => ({ type: "function", function: f }));
      // An answer of the old API has room for one call.
      body.parallel_tool_calls = false;
    }
    const choice = choiceOf(req.function_call);
    if (!absent(choice)) body.tool_choice = choice;
  }

  const names = (text: string): string => {
    const placed = text.replace(/\bmessages\[(\d+)\](\.tool_calls\[0\]\.function)?/g, (_all, n: string, call = "") => {
      const i = origin?.[Number(n)] ?? Number(n);
      const m = list[i];
      const place = `messages[${i}]`;
      if (call === "" || !isObject(m)) return place + call;
      return m.role === "function" ? place : absent(m.function_call) ? place + call : `${place}.function_call`;
    });
    if (!legacy) return placed;
    return placed.replace(/\btools\[(\d+)\](\.function)?/g, "functions[$1]").replace(/'tools'/g, "'functions'").replace(/\btool_choice\b/g, "function_call");
  };
  return {
    body,
    field: (name) => (legacy && name === "tool_choice" ? "function_call" : name),
    back: (err) => (err instanceof HttpError ? new HttpError(err.status, err.code, names(err.message), err.retryAfter, err.param === null ? null : names(err.param)) : err),
  };
}
