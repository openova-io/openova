// The stand-in behind the real routes and the real engine: what a product meets while no login is
// stored, and that it is gone with the first login.
import { after, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { loadConfig } from "../src/config.js";
import type { RunEvent, Upstream } from "../src/core.js";
import { DOCUMENT_KEY } from "../src/credential.js";
import { type Axon, createAxon } from "../src/index.js";
import { fill, sample, StandIn } from "../src/stand-in.js";

type Json = Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any

const folder = mkdtempSync(join(tmpdir(), "axon-stand-in-"));
after(() => rmSync(folder, { recursive: true, force: true }));

/** A provider that answers "real". */
const provider: Upstream = {
  async *run(): AsyncGenerator<RunEvent> {
    yield { kind: "text", text: "real" };
    yield { kind: "end", stopReason: "end_turn", stopSequence: null, usage: { input: 5, cacheRead: 0, cacheWrite: 0, output: 2, reasoning: 0 } };
  },
  stats: () => ({ warm: 0, warmHits: 0, coldStarts: 0 }),
  async close() {},
};
const nobody = (async () => new Response("", { status: 500 })) as unknown as typeof fetch;

let files = 0;
async function setup(env: Record<string, string> = {}): Promise<{ axon: Axon; file: string }> {
  const file = join(folder, `login-${files++}`);
  writeFileSync(file, "");
  const config = { ...loadConfig({ AXON_HOST: "127.0.0.1", AXON_CREDENTIAL_FILE: file, AXON_STAND_IN: "true", ...env }), port: 0, adminPort: 0 };
  return { axon: await createAxon(config, { upstream: provider, fetch: nobody }), file };
}
const post = (axon: Axon, more: Json = {}) =>
  axon.model.inject({ method: "POST", url: "/v1/chat/completions", payload: { model: "sim-default", messages: [{ role: "user", content: "hello" }], ...more } });
const says = (content: string) => ({ messages: [{ role: "user", content }] });
const strict = (schema: Json) => ({ response_format: { type: "json_schema", json_schema: { name: "form", strict: true, schema } } });
const object = (properties: Json, more: Json = {}) => ({ type: "object", properties, required: Object.keys(properties), additionalProperties: false, ...more });
const events = (body: string): Json[] => body.split("\n").filter((l) => l.startsWith("data: {")).map((l) => JSON.parse(l.slice(6)));

test("a plain question: an answer that says what it is, with its marks and its counts", async () => {
  const { axon } = await setup();
  const res = await post(axon, says("Is anybody there?"));
  assert.equal(res.statusCode, 200);
  assert.equal(res.headers["x-openova-emulated"], "model");
  const { choices: [{ message, finish_reason }], usage, model } = res.json();
  assert.equal(message.content, 'This is a stand-in answer: no model is connected. You wrote: "Is anybody there?"');
  assert.deepEqual([finish_reason, model], ["stop", "sim-default"]);
  assert.ok(usage.prompt_tokens > 0 && usage.completion_tokens === Math.ceil(message.content.length / 4));
  const stats = (await axon.admin.inject({ url: "/stats" })).json();
  assert.deepEqual([stats.credential.state, stats.engine.requests, stats.standIn.answers, stats.standIn.answered], ["absent", 0, true, 1]);
  await axon.stop();
});

test("a stream comes in pieces, with the usage and [DONE] at its end", async () => {
  const { axon } = await setup();
  const res = await post(axon, { ...says("Tell me"), stream: true, stream_options: { include_usage: true } });
  assert.equal(res.headers["x-openova-emulated"], "model");
  const chunks = events(res.body);
  const texts = chunks.map((c) => c.choices[0]?.delta?.content).filter(Boolean);
  assert.ok(texts.length > 5);
  assert.match(texts.join(""), /You wrote: "Tell me"$/);
  assert.ok(chunks.at(-1)!.usage.completion_tokens > 0);
  assert.match(res.body, /data: \[DONE\]\n\n$/);
  await axon.stop();
});

test("a word in the last message brings an error; 429 and 502 are over when the request comes again", async () => {
  const { axon } = await setup();
  const ask = async (word: string) => {
    const res = await post(axon, says(`Please stand-in:${word}, thanks`));
    return [res.statusCode, res.json().error?.code, res.headers["retry-after"]];
  };
  assert.deepEqual([await ask("429"), await ask("429"), await ask("429")], [[429, "rate_limit_exceeded", "2"], [200, undefined, undefined], [429, "rate_limit_exceeded", "2"]]);
  assert.deepEqual([await ask("502"), await ask("502")], [[502, "backend_error", undefined], [200, undefined, undefined]]);
  assert.deepEqual([await ask("quota"), await ask("quota")], Array(2).fill([429, "rate_limit_exceeded", "3600"]));
  assert.deepEqual([await ask("503"), await ask("503")], Array(2).fill([503, "simulation_credential_invalid", undefined]));
  assert.deepEqual(await ask("context"), [400, "context_length_exceeded", undefined]);
  for (const word of ["constructor", "nothing"]) assert.equal((await ask(word))[0], 200, word);
  // only the last message counts
  const later = await post(axon, { messages: [{ role: "user", content: "stand-in:503" }, { role: "assistant", content: "off" }, { role: "user", content: "and now?" }] });
  assert.equal(later.statusCode, 200);
  await axon.stop();
});

test("an answer that breaks, is cut, is refused, or ends at a stop string", async () => {
  const { axon } = await setup();
  const broken = await post(axon, { ...says("stand-in:break"), stream: true });
  const chunks = events(broken.body);
  assert.ok(chunks.some((c) => c.choices?.[0]?.delta?.content));
  assert.deepEqual([chunks.at(-1)!.error.code, broken.body.includes("[DONE]")], ["backend_error", false]);
  assert.equal((await post(axon, says("stand-in:break"))).statusCode, 502);
  const first = async (more: Json) => (await post(axon, more)).json().choices[0];
  const cut = await first(says("stand-in:length"));
  assert.equal(cut.finish_reason, "length");
  assert.ok(cut.message.content.length > 10);
  const refused = await first(says("stand-in:refusal"));
  assert.deepEqual([refused.finish_reason, refused.message.content], ["content_filter", ""]);
  const short = await first({ max_tokens: 3 });
  assert.deepEqual([short.finish_reason, short.message.content], ["length", "This is a st"]);
  const stopped = await first({ stop: ["answer", " is"] });
  assert.deepEqual([stopped.finish_reason, stopped.message.content], ["stop", "This"]);
  await axon.stop();
});

test("JSON by a schema, whether the provider has a grammar for it or not, and without one", async () => {
  const { axon } = await setup();
  const form = async (more: Json) => JSON.parse((await post(axon, more)).json().choices[0].message.content);
  const dimensions = ["Depth", "Clarity", "Pace"];
  const scores = object({ scores: { type: "array", items: object({ dimension: { type: "string", enum: dimensions }, score: { type: ["number", "null"] }, place: { type: "integer" }, evidence: { type: "array", items: { type: "string" } } }) } });
  assert.deepEqual(await form(strict(scores)), { scores: dimensions.map((dimension, i) => ({ dimension, score: 1, place: i + 1, evidence: ["stand-in"] })) });
  // the bounds are in the description of what reaches the provider
  assert.deepEqual(await form(strict(object({ percent: { type: "integer", minimum: 10, maximum: 20 }, code: { type: "string", pattern: "^[A-Z]{3}$", description: "A currency" } }))), { percent: 15, code: "USD" });
  // a map has no grammar: Axon asks for it in words
  assert.deepEqual(await form(strict({ type: "object", properties: { labels: { type: "object" }, title: { type: "string" } }, required: ["labels", "title"] })), { labels: {}, title: "stand-in" });
  assert.match((await form({ response_format: { type: "json_object" } })).answer, /^This is a stand-in answer/);
  assert.equal((await post(axon, { guided_choice: ["yes", "no"] })).json().choices[0].message.content, "yes");
  await axon.stop();
});

test("tools: called when forced or named, never on a guess; the result comes back as text", async () => {
  const { axon } = await setup();
  const tool = (name: string) => ({ type: "function", function: { name, parameters: object({ city: { type: "string" }, days: { type: "integer", minimum: 1 } }) } });
  const tools = [tool("get_weather"), tool("delete_city")];
  const first = async (more: Json) => (await post(axon, { tools, ...more })).json().choices[0];
  const names = (c: Json) => (c.message.tool_calls ?? []).map((t: Json) => t.function.name);
  assert.deepEqual(names(await first(says("How is the weather?"))), []);
  const named = await first(says("Use get_weather now"));
  assert.deepEqual([names(named), named.finish_reason, named.message.content], [["get_weather"], "tool_calls", null]);
  assert.deepEqual(JSON.parse(named.message.tool_calls[0].function.arguments), { city: "stand-in", days: 2 });
  assert.deepEqual(names(await first({ tool_choice: "required" })), ["get_weather"]);
  assert.deepEqual(names(await first({ tool_choice: { type: "function", function: { name: "delete_city" } } })), ["delete_city"]);
  assert.deepEqual(names(await first({ ...says("get_weather and delete_city") })), ["get_weather", "delete_city"]);
  assert.deepEqual(names(await first({ ...says("get_weather and delete_city"), parallel_tool_calls: false })), ["get_weather"]);
  assert.deepEqual(names(await first({ ...says("get_weather"), tool_choice: "none" })), []);
  const after = await first({ messages: [{ role: "user", content: "Use get_weather" }, named.message, { role: "tool", tool_call_id: named.message.tool_calls[0].id, content: "31 degrees" }] });
  assert.match(after.message.content, /The tool answered: "31 degrees"$/);
  // streamed, the pieces join to the same arguments
  const streamed = events((await post(axon, { tools, ...says("Use get_weather"), stream: true })).body).flatMap((c) => c.choices[0]?.delta?.tool_calls ?? []);
  assert.deepEqual(JSON.parse(streamed.map((t) => t.function.arguments).join("")), { city: "stand-in", days: 2 });
  await axon.stop();
});

test("what Axon itself refuses is refused as before", async () => {
  const { axon } = await setup();
  assert.equal((await post(axon, { model: "unknown" })).statusCode, 404);
  assert.equal((await post(axon, { messages: [] })).statusCode, 400);
  assert.equal((await post(axon, { logprobs: true })).statusCode, 400);
  await axon.stop();
});

test("the first login ends it without a restart, and a login that fails is no reason to make answers up", async () => {
  const { axon, file } = await setup({ AXON_CREDENTIAL_LOGINS: "e1,e2" });
  const document = (expiresAt: number) => JSON.stringify({ [DOCUMENT_KEY]: { accessToken: "tok", refreshToken: "ref", expiresAt } });
  assert.match((await post(axon)).json().choices[0].message.content, /stand-in/);
  writeFileSync(file, document(Date.now() + 3600000));
  const next = await setup({ AXON_CREDENTIAL_FILE: file });
  const real = await post(next.axon);
  assert.deepEqual([real.json().choices[0].message.content, real.headers["x-openova-emulated"]], ["real", undefined]);
  assert.equal((await next.axon.admin.inject({ url: "/stats" })).json().standIn.answers, false);
  writeFileSync(file, document(Date.now() - 1000));
  const expired = await setup({ AXON_CREDENTIAL_FILE: file });
  assert.deepEqual([(await post(expired.axon)).statusCode, (await post(expired.axon)).json().error.code], [503, "simulation_credential_invalid"]);
  // what is stored and cannot be used is no reason either
  for (const wrong of ["half a docum", JSON.stringify({ [DOCUMENT_KEY]: { accessToken: "tok", refreshToken: "ref", expiresAt: "soon" } }), '{"apiKey":{"key":"k","platform":"aws"}}']) {
    writeFileSync(file, wrong);
    const { axon: a } = await setup({ AXON_CREDENTIAL_FILE: file });
    assert.deepEqual([(await post(a)).statusCode, (await a.admin.inject({ url: "/stats" })).json().standIn.answers], [503, false], wrong);
    await a.stop();
  }
  const unreadable = await setup({ AXON_CREDENTIAL_FILE: folder });
  assert.equal((await post(unreadable.axon)).statusCode, 503);
  // logins that another party renews are never stood in for, however empty their folder is
  const followed = await setup({ AXON_LOGINS_DIR: join(folder, "none") });
  assert.equal((await post(followed.axon)).statusCode, 503);
  for (const a of [axon, next.axon, expired.axon, unreadable.axon, followed.axon]) await a.stop();
});

test("it is off unless it is asked for", async () => {
  const { axon } = await setup({ AXON_STAND_IN: "" });
  assert.equal((await post(axon)).statusCode, 503);
  assert.throws(() => loadConfig({ AXON_STAND_IN: "yes" }), /AXON_STAND_IN must be one of true, false/);
  await axon.stop();
});

test("a caller who leaves ends the slow answer", async () => {
  const signal = AbortSignal.timeout(50);
  const spec = { model: "m", system: "", cacheTtl: "5m" as const, body: { max_tokens: 100, messages: [{ role: "user" as const, content: [{ type: "text", text: "stand-in:slow" }] }] } };
  const started = Date.now();
  await assert.rejects(async () => {
    for await (const e of new StandIn().run(spec, "", signal)) assert.equal(e.kind, "usage");
  });
  assert.ok(Date.now() - started < 5000);
});

test("values of a form", () => {
  const all: [Json, unknown][] = [
    [{ type: "string", format: "date-time" }, "2026-01-01T00:00:00Z"],
    [{ type: "string", minLength: 12 }, "stand-in...."],
    [{ type: "string", maxLength: 5 }, "stand"],
    [{ type: "string", pattern: "(" }, "stand-in"],
    [{ type: ["null", "string"] }, "stand-in"],
    [{ enum: [null, "b"] }, "b"],
    [{ const: 0 }, 0],
    [{ type: "number", minimum: 0, maximum: 1 }, 0.5],
    [{ type: "integer", exclusiveMinimum: 0, exclusiveMaximum: 2 }, 1],
    [{ type: "integer", exclusiveMinimum: 0, maximum: 1 }, 1],
    [{ type: "integer", minimum: 0, maximum: 1 }, 0],
    [{ type: "integer", minimum: 1, maximum: 10, multipleOf: 5 }, 5],
    [{ type: "number", maximum: -3 }, -4],
    [{ type: "array", items: { type: "integer" } }, []],
    [{ type: "array", items: { type: "array", items: { type: "integer" } } }, []],
    [{ type: "array", items: { type: "integer" }, minItems: 2 }, [1, 2]],
    [{ type: "array", items: { type: "string" }, minItems: 2, uniqueItems: true }, ["stand-in", "stand-in 2"]],
    [{ type: "array", items: { type: "string" }, maxItems: 0 }, []],
    [{ type: "array", prefixItems: [{ type: "string" }, { type: "boolean" }] }, ["stand-in", false]],
    [{ type: "object", properties: { a: { type: "string" }, b: { type: "string" } }, required: ["b"] }, { b: "stand-in" }],
    [{ anyOf: [{ type: "null" }, { $ref: "#/$defs/x" }], $defs: { x: { type: "boolean" } } }, false],
    [{ allOf: [{ properties: { a: { type: "null" } }, required: ["a"] }, { properties: { b: { type: "null" } }, required: ["b"] }], type: "object" }, { a: null, b: null }],
    [{ allOf: [{ allOf: [{ properties: { a: { type: "null" } }, required: ["a"] }] }], type: "object" }, { a: null }],
    [{}, "stand-in"],
  ];
  for (const [schema, value] of all) assert.deepEqual(sample(schema), value, JSON.stringify(schema));
});

test("a form that contains itself comes to an end", () => {
  const node = { type: "object", properties: { next: { anyOf: [{ $ref: "#/$defs/node" }, { type: "null" }] } }, required: ["next"] };
  assert.match(JSON.stringify(sample({ $ref: "#/$defs/node", $defs: { node } })), /"next":null/);
  const tree = { type: "object", properties: { children: { type: "array", items: { $ref: "#" } } }, required: ["children"] };
  assert.match(JSON.stringify(sample(tree)), /"children":\[\]/);
});

test("a form that asks for too much is refused, and soon", async () => {
  const text = { type: "string", minLength: 10000 };
  const list = (items: Json) => ({ type: "array", minItems: 100, items });
  const long = "x".repeat(50000);
  const forms: Json[] = [
    { type: "object", properties: { a: { $ref: "#" }, b: { $ref: "#" } }, required: ["a", "b"] },
    { type: "object", properties: { a: list(list(text)) }, required: ["a"] },
    { type: "string", minLength: 1e12 },
    { type: "array", minItems: 1e12, items: { type: "null" } },
    list({ const: long }),
    list({ type: "object", properties: { [long]: { type: "null" } }, required: [long] }),
    { type: "string", pattern: `^(?:${Array(50).fill(".").join("|")})*!$` },
    { type: "string", pattern: `^${"(.*)".repeat(100)}!$` },
    list(list({ enum: Array.from({ length: 100000 }, (_, i) => i) })),
  ];
  for (const form of forms) {
    const started = Date.now();
    assert.throws(() => fill([form]), { status: 400, code: "invalid_request" }, JSON.stringify(form).slice(0, 80));
    assert.ok(Date.now() - started < 2000);
  }
  assert.deepEqual(fill([{ type: "array", minItems: 3, items: { type: "boolean" } }, { type: "null" }]), ["[false,false,false]", "null"]);
  // together, too
  assert.throws(() => fill(Array(20).fill(text)), { status: 400 });
  const { axon } = await setup();
  const tools = [{ type: "function", function: { name: "f", parameters: forms[1] } }];
  const refused = await post(axon, { tools, tool_choice: "required" });
  assert.deepEqual([refused.statusCode, refused.json().error.code], [400, "invalid_request"]);
  assert.equal((await post(axon, { tools })).statusCode, 200);
  await axon.stop();
});

test("a word counts for a short answer and for a tool call too, and it is looked for in the user's message", async () => {
  const { axon } = await setup();
  const short = strict(object({ a: { type: "integer" } }));
  const tools = [{ type: "function", function: { name: "get_weather", parameters: object({ city: { type: "string" } }) } }];
  assert.equal((await post(axon, { ...says("stand-in:break"), ...short })).statusCode, 502);
  assert.equal((await post(axon, { ...says("stand-in:break"), tools, tool_choice: "required" })).statusCode, 502);
  const cut = (await post(axon, { ...says("stand-in:length"), tools, tool_choice: "required" })).json().choices[0];
  assert.equal(cut.finish_reason, "length");
  await axon.stop();
  // some models take a system message at the end; it is the product's, and the user never sees it
  const spec = { model: "m", system: "", cacheTtl: "5m" as const, body: { max_tokens: 100, messages: [{ role: "user" as const, content: [{ type: "text", text: "Hello" }] }, { role: "system" as const, content: [{ type: "text", text: "secret" }] }] } };
  let text = "";
  for await (const e of new StandIn().run(spec, "", AbortSignal.timeout(5000))) if (e.kind === "text") text += e.text;
  assert.match(text, /You wrote: "Hello"$/);
});
