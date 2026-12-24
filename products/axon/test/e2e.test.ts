// The whole of Axon through real HTTP: its routes, engine, pool and the real agent kit, on a fake
// provider. No credential and no network.
import { after, before, describe, test } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { loadConfig } from "../src/config.js";
import { DOCUMENT_KEY, KEY_MEMBER } from "../src/credential.js";
import { type Axon, createAxon } from "../src/index.js";
import { KitUpstream } from "../src/upstream.js";
import { AWS_BASE_URL_VAR, BASE_URL_VAR, type FakeProvider, type ProviderRequest, type Reply, startFakeProvider } from "./fake-provider.js";

type Json = Record<string, any>;

// The tests share one provider; each has its own system text, which picks its replies.
let provider: FakeProvider;
let folder: string;
const scripts = new Map<string, (r: ProviderRequest, call: number) => Reply>();
const systemOf = (r: ProviderRequest): string => r.body.system.at(-1).text;
const posts = (system: string) => provider.requests.filter((r) => systemOf(r).startsWith(system));
const tokenOf = (r: ProviderRequest) => String(r.headers.authorization).replace("Bearer tok-", "");
const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));
async function until(what: string, ok: () => boolean, ms = 8000): Promise<void> {
  for (const end = Date.now() + ms; !ok(); await sleep(20)) assert.ok(Date.now() < end, `timed out: ${what}`);
}

/** The processes that live in a folder, whoever their parent is now. */
function processes(home: string): number[] {
  return readdirSync("/proc").filter((p) => /^\d+$/.test(p)).filter((pid) => {
    try { return readFileSync(`/proc/${pid}/environ`, "latin1").includes(`HOME=${home}/`); } catch { return false; }
  }).map(Number);
}

/** An account folder with a login of each name; its access token is tok-<name>. */
function accounts(home: string, names: string[]): string {
  const dir = join(home, "accounts");
  for (const name of names) {
    mkdirSync(join(dir, name), { recursive: true });
    writeFileSync(join(dir, name, ".credentials.json"), JSON.stringify({ [DOCUMENT_KEY]: { accessToken: `tok-${name}`, refreshToken: "r", expiresAt: Date.now() + 4 * 3600000 } }));
  }
  return dir;
}

interface Rig { axon: Axon; url: string; children: string; post(path: string, body: Json, signal?: AbortSignal): Promise<Response>; ask(path: string, body: Json): Promise<Json> }

/** An Axon with logins, children and a folder of its own; when it has stopped nothing of it may remain. */
async function withAxon(o: { logins?: string[]; warm?: number; env?: Record<string, string> }, body: (rig: Rig) => Promise<void>): Promise<void> {
  const home = mkdtempSync(join(folder, "a-"));
  const children = join(home, "children");
  mkdirSync(children);
  const config = { ...loadConfig({ AXON_HOST: "127.0.0.1", AXON_LOGINS_DIR: accounts(home, o.logins ?? ["a"]), ...o.env }), port: 0, adminPort: 0 };
  const axon = await createAxon(config, {
    upstream: new KitUpstream({ warmMax: o.warm ?? 0, warmIdleMs: 60000, baseHome: children }),
    fetch: (async () => Response.json({ five_hour: { utilization: 1 }, seven_day: { utilization: 1 } })) as unknown as typeof fetch,
  });
  await axon.listen();
  const url = `http://127.0.0.1:${(axon.model.server.address() as AddressInfo).port}`;
  const post: Rig["post"] = (path, json, signal) => fetch(url + path, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify(json), signal });
  const ask: Rig["ask"] = async (path, json) => {
    const res = await post(path, json);
    const text = await res.text();
    assert.equal(res.status, 200, text);
    return JSON.parse(text);
  };
  try {
    await body({ axon, url, children, post, ask });
  } finally {
    assert.equal(await axon.stop(), 0);
  }
  assert.deepEqual(processes(children), [], "a child outlived Axon");
  assert.deepEqual(readdirSync(children), [], "a child's folder was left behind");
}

/** The data of each event of a stream; "[DONE]" as it is. */
const events = (text: string): any[] =>
  text.split("\n\n").filter((e) => e !== "").map((e) => /^data: (.*)$/m.exec(e)![1]).map((d) => (d === "[DONE]" ? d : JSON.parse(d)));

const uncached = (messages: unknown): string => JSON.stringify(messages, (key, value) => (key === "cache_control" ? undefined : value));
/** A streamed request asks for tool input as it is written, a whole one does not; the provider's cache serves both (measured). */
const offered = (tools: unknown): string => JSON.stringify(tools, (key, value) => (key === "eager_input_streaming" ? undefined : value));

/** What the provider caches: each request repeats the one before it to the byte and adds to it; only the marks move. */
function assertGrows(requests: ProviderRequest[]): void {
  for (const [i, r] of requests.entries()) {
    if (i === 0) continue;
    const before = requests[i - 1].body;
    assert.equal(offered([r.body.tools, r.body.system]), offered([before.tools, before.system]), `request ${i}: tools and system`);
    const prefix = uncached(before.messages).slice(0, -1);
    const now = uncached(r.body.messages);
    assert.ok(now.startsWith(`${prefix},`), `request ${i} does not repeat the one before:\n${prefix}\n${now}`);
    // the end of the request before is marked again, so what was written then is read now
    const last = r.body.messages[before.messages.length - 1].content.at(-1);
    assert.deepEqual(last.cache_control, { type: "ephemeral" }, `request ${i}: no mark at the end of the request before`);
  }
}

const TOOLS = ["weather", "clock"].map((name) => ({ type: "function", function: { name, description: `the ${name}`, parameters: { type: "object", properties: { city: { type: "string" } } } } }));
const chat = (system: string, more: Json = {}): Json => ({ model: "sim-default", messages: [{ role: "system", content: system }, { role: "user", content: "question" }], ...more });

describe("Axon on a fake provider", { concurrency: 4 }, () => {
  before(async () => {
    provider = await startFakeProvider();
    provider.reply((r) => {
      const system = [...scripts.keys()].find((s) => systemOf(r).startsWith(s));
      return system ? scripts.get(system)!(r, posts(system).indexOf(r)) : {};
    });
    folder = mkdtempSync(join(tmpdir(), "axon-e2e-"));
    process.env[BASE_URL_VAR] = provider.url;
    process.env[AWS_BASE_URL_VAR] = provider.url;
  });
  after(async () => {
    delete process.env[BASE_URL_VAR];
    delete process.env[AWS_BASE_URL_VAR];
    await provider.close();
    rmSync(folder, { recursive: true, force: true });
  });

  test("a chat completion, whole and streamed", () =>
    withAxon({}, async ({ post, ask }) => {
      scripts.set("SYS chat", () => ({ blocks: [{ type: "text", chunks: ["Hel", "lo ", "there"] }], usage: { input_tokens: 7, cache_read_input_tokens: 100, cache_creation_input_tokens: 20, output_tokens: 3 } }));
      const usage = { prompt_tokens: 127, completion_tokens: 3, total_tokens: 130 };
      const whole = await ask("/v1/chat/completions", chat("SYS chat", { temperature: 0.3, max_completion_tokens: 50, stop: ["END"] }));
      assert.deepEqual([whole.object, whole.model, whole.choices[0].message.content, whole.choices[0].finish_reason], ["chat.completion", "sim-default", "Hello there", "stop"]);
      assert.deepEqual({ ...usage, ...whole.usage }, whole.usage);
      assert.deepEqual(Object.entries(usage).map(([k]) => whole.usage[k]), Object.values(usage));
      assert.equal(whole.usage.prompt_tokens_details.cached_tokens, 100);
      const sent = posts("SYS chat")[0].body;
      assert.deepEqual([sent.model, sent.temperature, sent.max_tokens, sent.stop_sequences, sent.messages.length], ["claude-sonnet-4-6", 0.3, 50, ["END"], 1]);
      assert.equal(sent.messages[0].content[0].text, "question");

      const res = await post("/v1/chat/completions", chat("SYS chat", { stream: true, stream_options: { include_usage: true } }));
      assert.match(res.headers.get("content-type")!, /^text\/event-stream/);
      const chunks = events(await res.text());
      assert.equal(chunks.pop(), "[DONE]");
      assert.deepEqual(chunks.flatMap((c) => c.choices).map((c) => c.delta.content ?? c.finish_reason), ["", "Hel", "lo ", "there", "stop"]);
      assert.deepEqual([chunks.at(-1).choices, chunks.at(-1).usage.total_tokens], [[], 130]);
      assert.equal(posts("SYS chat").length, 2);
    }));

  test("a tool loop over four turns: ids and results arrive, and each request repeats the one before it", () =>
    // round-robin over two logins: the conversation stays where its cache is
    withAxon({ logins: ["a", "b"], warm: 1, env: { AXON_POOL_STRATEGY: "round-robin" } }, async ({ axon, post, ask }) => {
      const replies: Reply[] = [
        { blocks: [{ type: "text", text: "Let me look. " }, { type: "tool_use", id: "toolu_1", name: "weather", json: ['{"city": ', '"Muscat"}'] }, { type: "tool_use", id: "toolu_2", name: "clock", input: {} }], stop: "tool_use" },
        { blocks: [{ type: "text", text: "  Sunny,\n\nand noon.\n" }] },
        { blocks: [{ type: "tool_use", id: "toolu_3", name: "weather", input: { city: "Sur" } }], stop: "tool_use" },
        { blocks: [{ type: "text", text: "Sunny too." }] },
      ];
      scripts.set("SYS loop", (_r, call) => replies[call]);
      const messages: Json[] = [{ role: "system", content: "SYS loop" }, { role: "user", content: "Weather and time in Muscat?  " }];
      const turn = async (add: Json[]) => {
        messages.push(...add);
        const { choices } = await ask("/v1/chat/completions", { model: "sim-default", messages, tools: TOOLS });
        messages.push(choices[0].message);
        return choices[0];
      };

      // the first turn as a stream, put together as a client does
      const res = await post("/v1/chat/completions", { model: "sim-default", messages, tools: TOOLS, stream: true });
      const first: Json = { role: "assistant", content: "", tool_calls: [] };
      let finish = "";
      for (const chunk of events(await res.text()).slice(0, -1)) {
        const { delta, finish_reason } = chunk.choices[0];
        first.content += delta.content ?? "";
        for (const { index, id, function: f } of delta.tool_calls ?? []) {
          first.tool_calls[index] ??= { id, type: "function", function: { name: f.name, arguments: "" } };
          first.tool_calls[index].function.arguments += f.arguments;
        }
        finish = finish_reason ?? finish;
      }
      assert.equal(finish, "tool_calls");
      assert.deepEqual(first.tool_calls.map((c: Json) => [c.id, c.function.name, JSON.parse(c.function.arguments)]), [["toolu_1", "weather", { city: "Muscat" }], ["toolu_2", "clock", {}]]);
      messages.push(first);

      const second = await turn([{ role: "tool", tool_call_id: "toolu_2", content: "12:00" }, { role: "tool", tool_call_id: "toolu_1", content: "sunny" }]);
      assert.deepEqual([second.finish_reason, second.message.content], ["stop", "  Sunny,\n\nand noon.\n"]);
      const third = await turn([{ role: "user", content: "And in Sur?" }]);
      assert.deepEqual([third.finish_reason, third.message.content, third.message.tool_calls[0].function], ["tool_calls", null, { name: "weather", arguments: '{"city":"Sur"}' }]);
      assert.equal((await turn([{ role: "tool", tool_call_id: "toolu_3", content: "sunny" }])).message.content, "Sunny too.");

      const sent = posts("SYS loop");
      assert.equal(sent.length, 4);
      assertGrows(sent);
      assert.deepEqual(sent[0].body.tools.map((t: Json) => t.name), ["weather", "clock"]);
      const results = sent[1].body.messages[2];
      assert.equal(results.role, "user");
      assert.deepEqual(results.content.map((b: Json) => [b.type, b.tool_use_id]).sort(), [["tool_result", "toolu_1"], ["tool_result", "toolu_2"]]);
      assert.equal(new Set(sent.map(tokenOf)).size, 1, "the conversation changed its login");
      const stats = axon.engine.stats();
      assert.deepEqual([stats.affinityHits, stats.affinityMisses], [3, 1], "the first turn alone knows no login");
      assert.ok(stats.warmHits > 0, "no turn was served by a warm child");
    }));

  test("an answer cut by max_tokens is one provider request, and says length", () =>
    withAxon({}, async ({ post, ask }) => {
      scripts.set("SYS cut", () => ({ blocks: [{ type: "text", text: "Once upon" }], stop: "max_tokens" }));
      const whole = await ask("/v1/chat/completions", chat("SYS cut", { max_tokens: 2 }));
      assert.deepEqual([whole.choices[0].finish_reason, whole.choices[0].message.content], ["length", "Once upon"]);
      assert.equal(posts("SYS cut")[0].body.max_tokens, 2);
      const chunks = events(await (await post("/v1/chat/completions", chat("SYS cut", { max_tokens: 2, stream: true }))).text());
      assert.equal(chunks.at(-2).choices[0].finish_reason, "length");
      await sleep(300);
      assert.equal(posts("SYS cut").length, 2);
    }));

  test("n answers: a provider request each, the later ones once the first has written the cache", () =>
    withAxon({}, async ({ ask }) => {
      scripts.set("SYS n", (_r, call) => ({ blocks: [{ type: "text", text: `answer ${call}` }], usage: { input_tokens: 5, output_tokens: 4 } }));
      const { choices, usage } = await ask("/v1/chat/completions", chat("SYS n", { n: 2 }));
      assert.deepEqual(choices.map((c: Json) => [c.index, c.message.content, c.finish_reason]), [[0, "answer 0", "stop"], [1, "answer 1", "stop"]]);
      assert.deepEqual([usage.prompt_tokens, usage.completion_tokens], [5, 8]);
      const [a, b] = posts("SYS n");
      assert.equal(JSON.stringify(a.body.messages), JSON.stringify(b.body.messages));
      assert.equal(posts("SYS n").length, 2);
    }));

  test("a login at its limit: the other one answers, the caller sees nothing, and the first rests until its reset", () =>
    withAxon({ logins: ["a", "b"], env: { AXON_POOL_STRATEGY: "fill-first" } }, async ({ axon, post, ask }) => {
      const reset = Math.floor(Date.now() / 1000) + 3600;
      const limited: Reply = {
        status: 429, errorType: "rate_limit_error", message: "limit of tok-a",
        headers: {
          "anthropic-ratelimit-unified-status": "rejected", "anthropic-ratelimit-unified-reset": String(reset), "anthropic-ratelimit-unified-representative-claim": "five_hour",
          "anthropic-ratelimit-unified-5h-status": "rejected", "anthropic-ratelimit-unified-5h-reset": String(reset), "anthropic-ratelimit-unified-5h-utilization": "1",
        },
      };
      scripts.set("SYS limit", (r) => (tokenOf(r) === "a" ? limited : {}));
      const res = await post("/v1/chat/completions", chat("SYS limit", { stream: true }));
      assert.deepEqual([res.status, events(await res.text()).at(-1)], [200, "[DONE]"]);
      await ask("/v1/chat/completions", chat("SYS limit"));
      assert.deepEqual(posts("SYS limit").map(tokenOf), ["a", "b", "b"]);
      assert.equal(axon.engine.stats().failovers, 1);
      const [a, b] = axon.pool.report().logins;
      assert.deepEqual([a.name, a.usable, a.reason, a.coolingUntil, a.rateLimited, a.inflight], ["a", false, "rate limited", new Date(reset * 1000).toISOString(), 1, 0]);
      assert.deepEqual([b.name, b.usable, b.rateLimited, b.inflight], ["b", true, 0, 0]);

      // with every login at its limit the caller is told when to come back, and nothing of the logins
      scripts.set("SYS limit", () => limited);
      const none = await post("/v1/chat/completions", chat("SYS limit", { stream: true }));
      const text = await none.text();
      assert.deepEqual([none.status, JSON.parse(text).error.type, JSON.parse(text).error.code], [429, "rate_limit_error", "rate_limit_exceeded"]);
      assert.ok(Number(none.headers.get("retry-after")) > 3000, `retry-after ${none.headers.get("retry-after")}`);
      assert.doesNotMatch(text, /tok-/);
    }));

  test("a key beside a sign-in: it answers while the sign-in is at its limit; alone, it answers everything", async () => {
    const home = mkdtempSync(join(folder, "key-"));
    const file = join(home, "document");
    const aws = { platform: "aws", region: "eu-west-1", workspaceId: "wrkspc_01Ab" };
    writeFileSync(file, JSON.stringify({ [DOCUMENT_KEY]: { accessToken: "tok-a", refreshToken: "r", expiresAt: Date.now() + 4 * 3600000 } }));
    writeFileSync(`${file}-e2`, JSON.stringify({ [KEY_MEMBER]: { key: "key-1", ...aws } }));
    const env = { AXON_LOGINS_DIR: "", AXON_CREDENTIAL_FILE: file };
    const by = (system: string) => posts(system).map((r) => r.headers["x-api-key"] ?? tokenOf(r));
    scripts.set("SYS overflow", (r, call) => (call === 1 && r.headers.authorization ? { status: 429, errorType: "rate_limit_error", message: "limit" } : {}));
    await withAxon({ env: { ...env, AXON_CREDENTIAL_LOGINS: "e1,e2" } }, async ({ axon, ask }) => {
      for (let i = 0; i < 3; i++) assert.equal((await ask("/v1/chat/completions", chat("SYS overflow", { user: `u${i}` }))).choices[0].message.content, "ok");
      assert.deepEqual(by("SYS overflow"), ["a", "a", "key-1", "key-1"]);
      assert.deepEqual(axon.pool.report().logins.map((l) => [l.name, l.key, l.usable]), [["e1", undefined, false], ["e2", "aws", true]]);
    });
    const spent = "You have reached your specified API usage limits. You will regain access on 2099-01-01 at 00:00 UTC.";
    scripts.set("SYS key alone", (_, call) => (call === 1 ? { status: 400, errorType: "invalid_request_error", message: spent } : {}));
    await withAxon({ env: { ...env, AXON_CREDENTIAL_LOGINS: "e2" } }, async ({ ask, post }) => {
      assert.equal((await ask("/v1/chat/completions", chat("SYS key alone"))).choices[0].message.content, "ok");
      const res = await post("/v1/chat/completions", chat("SYS key alone"));
      assert.deepEqual([res.status, res.headers.get("retry-after")], [429, "600"]);
      assert.doesNotMatch(await res.text(), /key-1|2099/);
    });
    assert.deepEqual(by("SYS key alone"), ["key-1", "key-1"]);
  });

  test("a refused field is learned once: the caller gets its answer, and the next request is sent without it", () =>
    withAxon({}, async ({ post }) => {
      scripts.set("SYS learn", (r) => (r.body.temperature === 0.4 ? { status: 400, message: "`temperature` is deprecated for this model." } : {}));
      for (let i = 0; i < 2; i++) {
        const res = await post("/v1/chat/completions", chat("SYS learn", { temperature: 0.4 }));
        assert.deepEqual([res.status, res.headers.get("x-openova-ignored")], [200, "temperature"]);
        await res.arrayBuffer();
      }
      assert.deepEqual(posts("SYS learn").map((r) => r.body.temperature === 0.4), [true, false, false]);
    }));

  test("provider errors in the OpenAI shape, before a stream and within one", () =>
    withAxon({}, async ({ post }) => {
      scripts.set("SYS long", () => ({ status: 400, message: "prompt is too long: 210000 tokens > 200000 maximum" }));
      const long = await post("/v1/chat/completions", chat("SYS long", { stream: true }));
      const { error } = (await long.json()) as Json;
      assert.deepEqual([long.status, error.type, error.code, error.param], [400, "invalid_request_error", "context_length_exceeded", "messages"]);
      scripts.set("SYS broken", () => ({ after: "drop" }));
      const broken = events(await (await post("/v1/chat/completions", chat("SYS broken", { stream: true }))).text());
      assert.deepEqual([broken.at(-1).error.type, broken.at(-1).error.code], ["server_error", "backend_error"]);
      assert.equal(posts("SYS broken").length, 1);
    }));

  test("the legacy completions route", () =>
    withAxon({}, async ({ post, ask }) => {
      scripts.set("Continue the text", (r) => ({ blocks: [{ type: "text", text: ` after ${r.body.messages[0].content[0].text}` }] }));
      const whole = await ask("/v1/completions", { model: "sim-fast", prompt: ["one", "two"], max_tokens: 9 });
      assert.deepEqual([whole.object, whole.choices.map((c: Json) => [c.index, c.text, c.finish_reason])], ["text_completion", [[0, " after one", "stop"], [1, " after two", "stop"]]]);
      const chunks = events(await (await post("/v1/completions", { model: "sim-fast", prompt: "one", stream: true })).text());
      assert.equal(chunks.pop(), "[DONE]");
      assert.equal(chunks.map((c) => c.choices[0]?.text ?? "").join(""), " after one");
      assert.deepEqual(posts("Continue the text").map((r) => [r.body.model, r.body.max_tokens]), [["claude-haiku-4-5-20251001", 9], ["claude-haiku-4-5-20251001", 9], ["claude-haiku-4-5-20251001", 16]]);
    }));

  test("responses: a chain by previous_response_id with a function call, each request on top of the one before", () =>
    withAxon({}, async ({ url, post, ask }) => {
      const replies: Reply[] = [
        { blocks: [{ type: "tool_use", id: "toolu_9", name: "weather", input: { city: "Muscat" } }], stop: "tool_use" },
        { blocks: [{ type: "text", text: "Sunny." }] },
        { blocks: [{ type: "text", chunks: ["You asked ", "about Muscat."] }] },
      ];
      scripts.set("SYS responses", (_r, call) => replies[call]);
      const common = { model: "sim-default", instructions: "SYS responses", tools: TOOLS.map((t) => ({ type: "function", ...t.function })) };
      const first = await ask("/v1/responses", { ...common, input: "Weather in Muscat?" });
      const [call] = first.output;
      assert.deepEqual([first.status, call.type, call.name, call.arguments], ["completed", "function_call", "weather", '{"city":"Muscat"}']);
      const second = await ask("/v1/responses", { ...common, previous_response_id: first.id, input: [{ type: "function_call_output", call_id: call.call_id, output: "sunny" }] });
      assert.deepEqual([second.previous_response_id, second.output[0].content[0].text], [first.id, "Sunny."]);
      const stream = events(await (await post("/v1/responses", { ...common, previous_response_id: second.id, input: "What did I ask?", stream: true })).text());
      assert.deepEqual([stream[0].type, stream.at(-1).type], ["response.created", "response.completed"]);
      assert.deepEqual(stream.map((e) => e.sequence_number), stream.map((_, i) => i));
      assert.equal(stream.filter((e) => e.type === "response.output_text.delta").map((e) => e.delta).join(""), "You asked about Muscat.");
      const kept = (await (await fetch(`${url}/v1/responses/${stream.at(-1).response.id}`)).json()) as Json;
      assert.equal(kept.output[0].content[0].text, "You asked about Muscat.");
      assert.equal(posts("SYS responses").length, 3);
      assertGrows(posts("SYS responses"));
    }));

  test("a caller that leaves in mid-stream ends the provider request and the child, and gives its slot back", () =>
    withAxon({ env: { AXON_MAX_ACTIVE: "1" } }, async ({ axon, children, post, ask }) => {
      scripts.set("SYS leave", (_r, call) => (call === 0 ? { blocks: [{ type: "text", text: "The first word" }], after: "hang" } : {}));
      const caller = new AbortController();
      const res = await post("/v1/chat/completions", chat("SYS leave", { stream: true }), caller.signal);
      const reader = res.body!.getReader();
      for (let text = ""; !text.includes("The first word"); ) text += new TextDecoder().decode((await reader.read()).value);
      assert.equal(processes(children).length, 1);
      caller.abort();
      await reader.read().catch(() => {});
      await until("the provider sees the close", () => posts("SYS leave")[0].aborted);
      await until("the child is gone and the slot is free", () => processes(children).length === 0 && axon.engine.stats().active === 0);
      assert.equal(axon.pool.report().logins[0].inflight, 0);
      assert.equal((await ask("/v1/chat/completions", chat("SYS leave"))).choices[0].message.content, "ok");
      assert.equal(posts("SYS leave").length, 2);
    }));

  test("many callers at once: all are answered, no login is left busy", () =>
    withAxon({ logins: ["a", "b", "c"], warm: 2, env: { AXON_MAX_ACTIVE: "4", AXON_POOL_STRATEGY: "round-robin" } }, async ({ axon, ask }) => {
      scripts.set("SYS many", (r) => ({ blocks: [{ type: "text", text: r.body.messages[0].content[0].text }] }));
      const numbers = Array.from({ length: 12 }, (_, i) => `caller ${i}`);
      const answers = await Promise.all(numbers.map((content) => ask("/v1/chat/completions", { model: "sim-default", messages: [{ role: "system", content: "SYS many" }, { role: "user", content }] })));
      assert.deepEqual(answers.map((a) => a.choices[0].message.content), numbers);
      const share = (name: string) => posts("SYS many").filter((r) => tokenOf(r) === name).length;
      assert.deepEqual([share("a"), share("b"), share("c")], [4, 4, 4]);
      await until("every slot is free", () => axon.engine.stats().active === 0);
      assert.ok(axon.pool.report().logins.every((l) => l.inflight === 0));
    }));

  test("the process itself: it starts from its environment, answers, and SIGTERM ends it with code 0 and no child left", async () => {
    const home = mkdtempSync(join(folder, "main-"));
    const children = join(home, "tmp");
    mkdirSync(children);
    // Only its own fetch is replaced: a test never asks the real usage meter.
    const noMeter = "data:text/javascript,globalThis.fetch=async()=>new Response('',{status:500})";
    const port = await freePort();
    const adminPort = await freePort();
    const child = spawn(process.execPath, ["--import", "tsx", "--import", noMeter, "src/index.ts"], {
      cwd: join(import.meta.dirname, ".."),
      env: { PATH: process.env.PATH, HOME: home, TMPDIR: children, [BASE_URL_VAR]: provider.url, AXON_HOST: "127.0.0.1", AXON_PORT: String(port), AXON_ADMIN_PORT: String(adminPort), AXON_LOGINS_DIR: accounts(home, ["a"]), AXON_STATE_DIR: join(home, "state") },
      stdio: ["ignore", "pipe", "pipe"],
    });
    let out = "";
    for (const s of [child.stdout, child.stderr]) s.on("data", (d) => (out += d));
    const exit = new Promise<[number | null, string | null]>((resolve) => child.once("exit", (code, signal) => resolve([code, signal])));
    try {
      const get = (at: number, path: string) => fetch(`http://127.0.0.1:${at}${path}`);
      for (const end = Date.now() + 15000; !(await get(adminPort, "/health").then((r) => r.ok, () => false)); await sleep(50)) assert.ok(Date.now() < end, `not ready:\n${out}`);
      const res = await fetch(`http://127.0.0.1:${port}/v1/chat/completions`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify(chat("SYS main")) });
      assert.equal(((await res.json()) as Json).choices[0].message.content, "ok");
      const stats = (await (await get(adminPort, "/stats")).json()) as Json;
      assert.deepEqual([stats.credential.state, stats.engine.answered, stats.pool.order], ["valid", 1, ["a"]]);
      // the child for the next request is there; it must go too
      await until("a warm child", () => processes(children).length > 0);
    } finally {
      child.kill("SIGTERM");
    }
    assert.deepEqual(await exit, [0, null], out);
    assert.deepEqual([processes(children), readdirSync(children).filter((f) => f.startsWith("axon-child-"))], [[], []]);
    assert.doesNotMatch(out, /tok-a/);
  });
});

async function freePort(): Promise<number> {
  const { createServer } = await import("node:net");
  const server = createServer();
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address() as AddressInfo;
  await new Promise((resolve) => server.close(resolve));
  return port;
}
