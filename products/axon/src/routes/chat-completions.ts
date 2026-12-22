import type { FastifyInstance } from "fastify";
import type { Answer, Sink } from "../core.js";
import { MAX_BODY_BYTES } from "../translate.js";
import { bodyOf, callerGone, Events, failStream, fingerprint, honesty, type Json, newId, nowSeconds, type RouteDeps, run, silent, streamOf, toGeneration, tokensOf, usageOf } from "./shared.js";

function choice(index: number, a: Answer): Json {
  const calls = a.toolCalls.map((c) => ({ id: c.id, type: "function", function: { name: c.name, arguments: c.arguments } }));
  return {
    index,
    message: {
      role: "assistant",
      content: a.text === "" && calls.length > 0 ? null : a.text,
      refusal: null,
      annotations: [],
      ...(a.reasoning !== "" && { reasoning_content: a.reasoning, reasoning: a.reasoning }),
      ...(calls.length > 0 && { tool_calls: calls }),
    },
    logprobs: null,
    finish_reason: a.finishReason,
    stop_reason: a.stopReason,
  };
}

/**
 * The chunk stream: per choice a role chunk, its deltas and a finish chunk; then the usage chunk
 * when asked for, and `data: [DONE]`. An error in between ends it with an error event and no [DONE].
 */
class ChunkSink implements Sink {
  private roles = new Set<number>();

  constructor(private events: Events, private base: Json, private includeUsage: boolean, private continuous: boolean) {}

  text(index: number, delta: string): void {
    this.delta(index, { content: delta });
  }

  reasoning(index: number, delta: string): void {
    this.delta(index, { reasoning_content: delta, reasoning: delta });
  }

  toolStart(index: number, tool: number, id: string, name: string): void {
    this.delta(index, { tool_calls: [{ index: tool, id, type: "function", function: { name, arguments: "" } }] });
  }

  toolArgs(index: number, tool: number, json: string): void {
    this.delta(index, { tool_calls: [{ index: tool, function: { arguments: json } }] });
  }

  done(index: number, a: Answer): void {
    this.role(index);
    this.send([{ index, delta: {}, logprobs: null, finish_reason: a.finishReason, stop_reason: a.stopReason }], this.continuous ? usageOf(tokensOf([a])) : null);
  }

  finish(answers: Answer[]): void {
    if (this.includeUsage) this.send([], usageOf(tokensOf(answers)));
    this.events.send("[DONE]");
    this.events.end();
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

  app.post("/v1/chat/completions", { bodyLimit: MAX_BODY_BYTES }, async (request, reply) => {
    const body = bodyOf(request);
    const { stream, includeUsage, continuous } = streamOf(body);
    const g = toGeneration(deps, request, body);
    const model = body.model as string;
    const base = { id: newId("chatcmpl-"), created: nowSeconds(), model, service_tier: "default", system_fingerprint };
    const gone = callerGone(reply);

    if (!stream) {
      const answers = await run(deps, model, g, silent, gone.signal);
      reply.headers(honesty([g]));
      return { ...base, object: "chat.completion", choices: answers.map((a, i) => choice(i, a)), usage: usageOf(tokensOf(answers)) };
    }

    const events = new Events(reply, () => honesty([g]));
    const sink = new ChunkSink(events, { ...base, object: "chat.completion.chunk" }, includeUsage, continuous);
    try {
      sink.finish(await run(deps, model, g, sink, gone.signal));
    } catch (err) {
      failStream(events, err, request, reply);
    }
    return reply;
  });
}
