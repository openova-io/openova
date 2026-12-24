// The legacy text route: each prompt is continued as text by the chat model.
import type { FastifyInstance } from "fastify";
import { type Answer, HttpError, type Sink } from "../core.js";
import { MAX_BODY_BYTES } from "../translate.js";
import { bad, bodyOf, callerGone, Events, failStream, fingerprint, flag, honesty, type Json, newId, nowSeconds, type RouteDeps, run, silent, streamOf, toGeneration, type Tokens, tokensOf, usageOf } from "./shared.js";

const CONTINUE =
  "Continue the text the user gives you, as a text completion engine does. Answer with the continuation only: " +
  "start exactly where the text stops, do not repeat it, do not comment on it and do not address the user. " +
  "If the text is a question or an instruction, the continuation is its answer.";

const INSERT =
  "Fill the gap in a text, as a text completion engine does. The user gives you the text before the gap and the text after it. " +
  "Answer with the missing text only: start exactly where the first part stops and end exactly where the second begins, " +
  "do not repeat either, do not comment and do not address the user.";

/** For a prompt without text: there is nothing to continue. */
const BEGIN = "Write a text of your own, as a text completion engine does. Answer with the text only.";

/** OpenAI's default for this route; a model that thinks would spend it before the first word. */
const DEFAULT_MAX_TOKENS = 16;
const DEFAULT_MAX_TOKENS_THINKING = 1024;
/** Answers of one request (prompts times n), and prompts running at once. */
const MAX_CHOICES = 128;
const AT_ONCE = 4;

/** Chat fields that mean nothing here; what a caller sends in them must not reach the chat rules. */
const CHAT_ONLY = ["messages", "tools", "tool_choice", "parallel_tool_calls", "functions", "function_call", "max_completion_tokens", "store"];
const NOT_OURS = ["prompt", "suffix", "echo", "best_of", "logprobs", "stream", "stream_options", ...CHAT_ONLY];

function promptsOf(prompt: unknown): string[] {
  if (typeof prompt === "string") return [prompt];
  if (prompt === undefined || prompt === null) throw bad("Missing required parameter: 'prompt'.", "prompt");
  if (!Array.isArray(prompt) || prompt.length === 0) throw bad("Invalid 'prompt': expected a string or a non-empty array of strings.", "prompt");
  if (!prompt.every((p) => typeof p === "string")) throw bad("Invalid 'prompt': token arrays are not supported; send the text.", "prompt");
  return prompt;
}

/** The chat rules run on the translated request; the caller sent `prompt`. */
function toPromptError(err: unknown): unknown {
  if (err instanceof HttpError && err.param?.startsWith("messages")) return new HttpError(err.status, err.code, err.message, err.retryAfter, "prompt");
  return err;
}

export async function completionsRoute(app: FastifyInstance, deps: RouteDeps): Promise<void> {
  const system_fingerprint = fingerprint(deps.ctx.modelMap);

  app.post("/v1/completions", { bodyLimit: MAX_BODY_BYTES }, async (request, reply) => {
    const body = bodyOf(request);
    const { stream, includeUsage, continuous } = streamOf(body);
    const echo = flag(body, "echo");
    const suffix = body.suffix ?? "";
    if (typeof suffix !== "string") throw bad("Invalid type for 'suffix': expected a string.", "suffix");
    if ((body.logprobs ?? false) !== false) throw bad("'logprobs' is not supported with this model.", "logprobs", "unsupported_parameter");
    const n = body.n ?? 1;
    if (body.best_of !== undefined && body.best_of !== null && body.best_of !== n) throw bad("'best_of' is only supported when it equals 'n'.", "best_of", "unsupported_parameter");
    const prompts = promptsOf(body.prompt);

    const rest = Object.fromEntries(Object.entries(body).filter(([key]) => !NOT_OURS.includes(key)));
    const chat = { ...rest, max_tokens: body.max_tokens ?? DEFAULT_MAX_TOKENS };
    const chatOnly = CHAT_ONLY.filter((f) => body[f] !== undefined && body[f] !== null);
    const translate = (prompt: string) => {
      const [system, user] = suffix !== "" ? [INSERT, `<before>${prompt}</before>\n<after>${suffix}</after>`] : prompt.trim() === "" ? [BEGIN, "Write the beginning of a new text."] : [CONTINUE, prompt];
      const g = toGeneration(deps, request, { ...chat, messages: [{ role: "system", content: system }, { role: "user", content: user }] });
      if ((body.max_tokens ?? null) === null && g.spec.body.thinking?.type === "adaptive") {
        g.spec.body.max_tokens = DEFAULT_MAX_TOKENS_THINKING;
        g.emulated.push("max_tokens");
      }
      g.ignored.push(...chatOnly);
      g.emulated.push("completions");
      if (suffix !== "") g.emulated.push("suffix");
      return g;
    };
    let gs: ReturnType<typeof translate>[];
    try {
      const first = translate(prompts[0]);
      if (first.n * prompts.length > MAX_CHOICES) throw bad(`Too many completions: 'prompt' times 'n' may be at most ${MAX_CHOICES}.`, "prompt");
      gs = [first, ...prompts.slice(1).map((prompt) => ({ ...translate(prompt), further: true }))];
    } catch (err) {
      throw toPromptError(err);
    }

    const model = body.model as string;
    const base = { id: newId("cmpl-"), object: "text_completion", created: nowSeconds(), model, system_fingerprint };
    const gone = callerGone(reply);
    const events = stream ? new Events(reply, () => honesty(gs)) : undefined;
    const send = (choices: Json[], usage: Json | null = null) => events?.send({ ...base, choices, ...(includeUsage && { usage }) });

    /** Prompt p's answers are the choices p*n .. p*n+n-1. */
    const sinkOf = (p: number): Sink => {
      if (!events) return silent;
      const echoed = new Set<number>();
      const say = (i: number, text: string, a?: Answer) => {
        const index = p * gs[p].n + i;
        const part = (t: string) => ({ index, text: t, logprobs: null, finish_reason: null, stop_reason: null });
        if (echo && !echoed.has(i)) {
          echoed.add(i);
          if (prompts[p] !== "") send([part(prompts[p])]);
        }
        if (a) send([{ ...part(""), finish_reason: a.finishReason, stop_reason: a.stopReason }], continuous ? usageOf(tokensOf([a])) : null);
        else send([part(text)]);
      };
      return { ...silent, unheard: false, text: (i, delta) => say(i, delta), done: (i, a) => say(i, "", a) };
    };

    // The first failure stops the other prompts and is the one answered.
    const results: Answer[][] = [];
    let failure: { err: unknown } | undefined;
    const waiting = prompts.keys();
    // The other prompts belong to a request that has begun: they ask for a place once the first one has its own.
    let begin = () => {};
    const begun = new Promise<void>((resolve) => (begin = resolve));
    const worker = async (_: unknown, i: number) => {
      if (i > 0) await begun;
      for (const p of waiting) {
        if (failure) return;
        try {
          const sink = sinkOf(p);
          results[p] = await run(deps, model, gs[p], p === 0 ? { ...sink, start: begin } : sink, gone.signal);
        } catch (err) {
          failure ??= { err: toPromptError(err) };
          gone.abort();
        } finally {
          begin();
        }
      }
    };
    await Promise.all(Array.from({ length: Math.min(AT_ONCE, prompts.length) }, worker));
    if (failure) {
      failStream(events, failure.err, request, reply);
      return reply;
    }

    const total: Tokens = { prompt: 0, cached: 0, written: 0, completion: 0, reasoning: 0 };
    for (const t of results.map(tokensOf)) for (const key of Object.keys(total) as (keyof Tokens)[]) total[key] += t[key];
    if (events) {
      if (includeUsage) send([], usageOf(total));
      events.send("[DONE]");
      events.end();
      return reply;
    }
    reply.headers(honesty(gs));
    const choices = results.flatMap((answers, p) =>
      answers.map((a, i) => ({ index: p * gs[p].n + i, text: (echo ? prompts[p] : "") + a.text, logprobs: null, finish_reason: a.finishReason, stop_reason: a.stopReason })),
    );
    return { ...base, choices, usage: usageOf(total) };
  });
}
