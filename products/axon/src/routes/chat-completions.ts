import type { FastifyInstance } from "fastify";
import type { Answer, AnswerToolCall, Citation, Sink } from "../core.js";
import { CustomInput, customInput } from "../custom.js";
import { isLegacy } from "../legacy.js";
import { MAX_BODY_BYTES } from "../translate.js";
import { withFiles } from "./files.js";
import { KeptChats, keptChatsRoute } from "./kept-chats.js";
import { bodyOf, callerGone, Events, failStream, fingerprint, flag, honesty, type Json, newId, nowSeconds, type RouteDeps, run, silent, storeOf, streamOf, toGeneration, tokensOf, usageOf } from "./shared.js";

/** The forms in which a call is told. */
interface Forms {
  /** The names of the tools of type "custom". */
  custom: ReadonlySet<string>;
  /** The request came with `functions`: its one call is a `function_call`. */
  legacy: boolean;
}

const reasonOf = (a: Answer, forms: Forms) => (forms.legacy && a.finishReason === "tool_calls" ? "function_call" : a.finishReason);

function callsOf(calls: AnswerToolCall[], forms: Forms): Json {
  if (calls.length === 0) return {};
  if (forms.legacy) return { function_call: { name: calls[0].name, arguments: calls[0].arguments } };
  return {
    tool_calls: calls.map((c) =>
      forms.custom.has(c.name)
        ? { id: c.id, type: "custom", custom: { name: c.name, input: customInput(c.arguments) } }
        : { id: c.id, type: "function", function: { name: c.name, arguments: c.arguments } },
    ),
  };
}

const annotationsOf = (citations: Citation[] = []) =>
  citations.map((c) => ({ type: "url_citation", url_citation: { start_index: c.start, end_index: c.end, title: c.title, url: c.url } }));

function choice(index: number, a: Answer, forms: Forms): Json {
  return {
    index,
    message: {
      role: "assistant",
      content: a.text === "" && a.toolCalls.length > 0 ? null : a.text,
      refusal: null,
      annotations: annotationsOf(a.citations),
      ...(a.reasoning !== "" && { reasoning_content: a.reasoning, reasoning: a.reasoning }),
      ...callsOf(a.toolCalls, forms),
    },
    logprobs: null,
    finish_reason: reasonOf(a, forms),
    stop_reason: a.stopReason,
  };
}

/**
 * The chunk stream: per choice a role chunk, its deltas and a finish chunk; then the usage chunk
 * when asked for, and `data: [DONE]`. An error in between ends it with an error event and no [DONE].
 */
class ChunkSink implements Sink {
  private roles = new Set<number>();
  /** By choice and tool, the calls of custom tools: their text comes out of the JSON as it arrives. */
  private inputs = new Map<string, { id: string; reader: CustomInput }>();

  constructor(private events: Events, private base: Json, private includeUsage: boolean, private continuous: boolean, private forms: Forms) {}

  text(index: number, delta: string): void {
    this.delta(index, { content: delta });
  }

  reasoning(index: number, delta: string): void {
    this.delta(index, { reasoning_content: delta, reasoning: delta });
  }

  toolStart(index: number, tool: number, id: string, name: string): void {
    if (this.forms.legacy) return this.delta(index, { function_call: { name, arguments: "" } });
    if (!this.forms.custom.has(name)) return this.delta(index, { tool_calls: [{ index: tool, id, type: "function", function: { name, arguments: "" } }] });
    this.inputs.set(`${index}/${tool}`, { id, reader: new CustomInput() });
    this.delta(index, { tool_calls: [{ index: tool, id, type: "custom", custom: { name, input: "" } }] });
  }

  toolArgs(index: number, tool: number, json: string): void {
    if (this.forms.legacy) return this.delta(index, { function_call: { arguments: json } });
    const input = this.inputs.get(`${index}/${tool}`);
    if (input) return this.input(index, tool, input.reader.push(json));
    this.delta(index, { tool_calls: [{ index: tool, function: { arguments: json } }] });
  }

  done(index: number, a: Answer): void {
    this.role(index);
    for (const [key, { id, reader }] of this.inputs) {
      const [choice, tool] = key.split("/").map(Number);
      const call = choice === index ? a.toolCalls.find((c) => c.id === id) : undefined;
      if (call) this.input(index, tool, reader.rest(call.arguments));
    }
    if (a.citations) this.delta(index, { annotations: annotationsOf(a.citations) });
    this.send([{ index, delta: {}, logprobs: null, finish_reason: reasonOf(a, this.forms), stop_reason: a.stopReason }], this.continuous ? usageOf(tokensOf([a])) : null);
  }

  finish(answers: Answer[]): void {
    if (this.includeUsage) this.send([], usageOf(tokensOf(answers)));
    this.events.send("[DONE]");
    this.events.end();
  }

  private input(index: number, tool: number, text: string): void {
    if (text !== "") this.delta(index, { tool_calls: [{ index: tool, custom: { input: text } }] });
  }

  private role(index: number): void {
    if (this.roles.has(index)) return;
    this.roles.add(index);
    this.send([{ index, delta: { role: "assistant", content: "", refusal: null }, logprobs: null, finish_reason: null }]);
  }

  private delta(index: number, delta: Json): void {
    this.role(index);
    this.send([{ index, delta, logprobs: null, finish_reason: null }]);
  }

  private send(choices: Json[], usage: Json | null = null): void {
    this.events.send({ ...this.base, choices, ...(this.includeUsage && { usage }) });
  }
}

export async function chatCompletionsRoute(app: FastifyInstance, deps: RouteDeps): Promise<void> {
  const system_fingerprint = fingerprint(deps.ctx.modelMap);
  const kept = new KeptChats(storeOf(deps));
  keptChatsRoute(app, kept);

  app.post("/v1/chat/completions", { bodyLimit: MAX_BODY_BYTES }, async (request, reply) => {
    const body = bodyOf(request);
    const { stream, includeUsage, continuous } = streamOf(body);
    // As the caller wrote them: a file stays an id.
    const asked = flag(body, "store") ? JSON.stringify(body.messages ?? null) : undefined;
    if (asked !== undefined) request.reserve(asked.length);
    await withFiles(deps, request, body.messages);
    const g = toGeneration(deps, request, body);
    const forms: Forms = { custom: new Set(g.custom), legacy: isLegacy(body) };
    const model = body.model as string;
    const base = { id: newId("chatcmpl-"), created: nowSeconds(), model, service_tier: "default", system_fingerprint };
    const gone = callerGone(reply);

    const whole = (answers: Answer[]) => ({ ...base, object: "chat.completion", choices: answers.map((a, i) => choice(i, a, forms)), usage: usageOf(tokensOf(answers)) });
    // Kept before the answer ends: the caller may ask for it at once.
    const keep = async (answers: Answer[]) => {
      if (asked !== undefined) await kept.keep(request, body, asked, whole(answers));
    };

    if (!stream) {
      const answers = await run(deps, model, g, silent, gone.signal);
      await keep(answers);
      reply.headers(honesty([g]));
      return whole(answers);
    }

    const events = new Events(reply, () => honesty([g]));
    const sink = new ChunkSink(events, { ...base, object: "chat.completion.chunk" }, includeUsage, continuous, forms);
    try {
      const answers = await run(deps, model, g, sink, gone.signal);
      await keep(answers);
      sink.finish(answers);
    } catch (err) {
      failStream(events, err, request, reply);
    }
    return reply;
  });
}
