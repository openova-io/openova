// A scripted Engine behind the real routes, on a real port.
import Fastify, { type FastifyInstance } from "fastify";
import { type Answer, Disconnected, type Engine, type EngineStats, type Generation, HttpError, type Sink, type Usage } from "../src/core.js";
import { HTTP_OPTIONS, type HttpOptions, registerHttp } from "../src/http.js";
import { Metrics, metricsRoute } from "../src/metrics.js";
import { chatCompletionsRoute } from "../src/routes/chat-completions.js";
import { completionsRoute } from "../src/routes/completions.js";
import { filesRoute } from "../src/routes/files.js";
import { healthRoute, modelsRoute, unsupportedRoute } from "../src/routes/models.js";
import { responsesRoute } from "../src/routes/responses.js";
import type { RouteDeps } from "../src/routes/shared.js";

export const USAGE: Usage = { input: 10, cacheRead: 80, cacheWrite: 5, output: 7, reasoning: 2 };

export const answer = (a: Partial<Answer> = {}): Answer => ({ text: "", reasoning: "", toolCalls: [], finishReason: "stop", stopReason: null, usage: USAGE, ...a });

export type Script = (g: Generation, sink: Sink, signal: AbortSignal, call: number) => Promise<Answer[]>;

/** Streams the text in two halves, as many answers as asked for. */
export const says = (text: string, rest: Partial<Answer> = {}): Script => async (g, sink) =>
  Array.from({ length: g.n }, (_, i) => {
    const half = Math.ceil(text.length / 2);
    if (text !== "") sink.text(i, text.slice(0, half));
    if (text.length > half) sink.text(i, text.slice(half));
    const a = answer({ text, ...rest });
    sink.done(i, a);
    return a;
  });

export const waitsForAbort: Script = (_g, _sink, signal) =>
  new Promise((_, reject) => signal.addEventListener("abort", () => reject(new Disconnected()), { once: true }));

export class FakeEngine implements Engine {
  seen: Generation[] = [];
  script: Script = says("Hello there");
  active = 0;
  /** What a request waits for before it has its place. */
  place?: (signal: AbortSignal) => Promise<unknown>;

  async generate(g: Generation, sink?: Sink, signal?: AbortSignal): Promise<Answer[]> {
    this.seen.push(g);
    this.active++;
    try {
      if (this.place) await this.place(signal!);
      sink?.start?.();
      return await this.script(g, sink!, signal!, this.seen.length - 1);
    } finally {
      this.active--;
    }
  }

  stats(): EngineStats {
    return {
      active: this.active, queued: 3, maxActive: 6, warm: 2, warmHits: 5, coldStarts: 1, requests: this.seen.length, answered: 0,
      rejected429: 0, upstreamErrors: 0, failovers: 4, affinityHits: 9, affinityMisses: 1, tokens: USAGE,
    };
  }

  async shutdown(): Promise<void> {}
}

export interface Server { url: string; engine: FakeEngine; app: FastifyInstance; metrics: Metrics; close(): Promise<void>; post(path: string, body: unknown, headers?: Record<string, string>): Promise<Response> }

export async function serve(o: HttpOptions & Partial<Omit<RouteDeps, "engine">> & { logins?: ConstructorParameters<typeof Metrics>[0]["logins"] } = {}): Promise<Server> {
  const engine = new FakeEngine();
  const metrics = new Metrics({ engine, logins: o.logins });
  const app = Fastify({ ...HTTP_OPTIONS, forceCloseConnections: true });
  registerHttp(app, o);
  const deps: RouteDeps = { engine, metrics, store: o.store, maxModelLen: o.maxModelLen, ctx: o.ctx ?? { modelMap: { "sim-default": "claude-opus-4-6", "org/fast": "claude-haiku-4-5" }, cacheTtl: "5m", defaultMaxTokens: 32000 } };
  await chatCompletionsRoute(app, deps);
  await completionsRoute(app, deps);
  await filesRoute(app, deps);
  await responsesRoute(app, deps);
  await modelsRoute(app, deps);
  await healthRoute(app);
  await unsupportedRoute(app);
  await metricsRoute(app, metrics);
  const url = await app.listen({ port: 0, host: "127.0.0.1" });
  return {
    url, engine, app, metrics,
    close: () => app.close(),
    post: (path, body, headers = {}) =>
      fetch(url + path, { method: "POST", headers: { "content-type": "application/json", ...headers }, body: typeof body === "string" ? body : JSON.stringify(body) }),
  };
}

/** The data of each event; "[DONE]" as it is. */
export function events(text: string): any[] {
  return text.split("\n\n").filter((e) => e !== "").map((e) => {
    const data = /^data: (.*)$/ms.exec(e)![1];
    return data === "[DONE]" ? data : JSON.parse(data);
  });
}

export const tool: Script = async (_g, sink) => {
  sink.reasoning(0, "Hm. ");
  sink.text(0, "Let me look.");
  sink.toolStart(0, 0, "toolu_1", "find");
  sink.toolArgs(0, 0, '{"q":');
  sink.toolArgs(0, 0, '"x"}');
  sink.toolStart(0, 1, "toolu_2", "now");
  sink.toolArgs(0, 1, "{}");
  const a = answer({
    reasoning: "Hm. ", text: "Let me look.", finishReason: "tool_calls",
    toolCalls: [{ id: "toolu_1", name: "find", arguments: '{"q":"x"}' }, { id: "toolu_2", name: "now", arguments: "{}" }],
  });
  sink.done(0, a);
  return [a];
};

export const fails = (err: unknown): Script => async () => {
  throw err;
};
export const failsLate = (err: unknown): Script => async (_g, sink) => {
  sink.text(0, "Hel");
  throw err;
};
export { HttpError };
