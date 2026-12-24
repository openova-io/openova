import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, beforeEach, test } from "node:test";
import { MAX_REFERENCES } from "../src/routes/responses.js";
import { LruStore } from "../src/store.js";
import { answer, events, fails, failsLate, HttpError, says, serve, type Server, tool } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says("Hello there");
  s.engine.seen = [];
});

const post = (more: object = {}, headers = {}) => s.post("/v1/responses", { model: "sim-default", input: "hi", ...more }, headers);
const get = (path: string, method = "GET", headers = {}) => fetch(`${s.url}/v1/responses/${path}`, { method, headers });
const messages = (i = 0) => s.engine.seen[i].spec.body.messages.map((m) => ({ role: m.role, content: m.content.map(({ cache_control, ...b }) => b) }));

test("a whole response is the full object", async () => {
  const r = await post({ instructions: "Be kind.", metadata: { a: "b" }, max_output_tokens: 50, user: "u" });
  const { id, created_at, completed_at, output, ...rest } = await r.json();
  assert.match(id, /^resp_[0-9a-f]{48}$/);
  assert.ok(completed_at >= created_at);
  assert.equal(output.length, 1);
  assert.match(output[0].id, /^msg_/);
  assert.deepEqual({ ...output[0], id: 0 }, { id: 0, type: "message", status: "completed", role: "assistant", content: [{ type: "output_text", annotations: [], logprobs: [], text: "Hello there" }] });
  assert.deepEqual(rest, {
    object: "response", status: "completed", background: false, error: null, incomplete_details: null, instructions: "Be kind.", max_output_tokens: 50, max_tool_calls: null,
    model: "sim-default", parallel_tool_calls: true, previous_response_id: null, prompt_cache_key: null, prompt_cache_retention: null, reasoning: { effort: null, summary: null },
    safety_identifier: null, service_tier: "default", store: true, temperature: 1, text: { format: { type: "text" }, verbosity: "medium" }, tool_choice: "auto", tools: [],
    top_logprobs: 0, top_p: 1, truncation: "disabled", user: "u", metadata: { a: "b" },
    usage: { input_tokens: 95, input_tokens_details: { cached_tokens: 80, cache_write_tokens: 5 }, output_tokens: 7, output_tokens_details: { reasoning_tokens: 2 }, total_tokens: 102 },
  });
  assert.equal(s.engine.seen[0].spec.system, "Be kind.");
  assert.equal(s.engine.seen[0].spec.body.max_tokens, 50);
});

test("an error of the provider names the field of this API", async () => {
  for (const [param, here] of [["max_tokens", "max_output_tokens"], ["messages", "input"]]) {
    s.engine.script = () => Promise.reject(new HttpError(400, "invalid_request", "no", undefined, param));
    assert.equal((await (await post()).json()).error.param, here);
  }
});

test("the typed event stream, in order, adds up to the final response", async () => {
  s.engine.script = tool;
  const r = await post({ stream: true, reasoning: { effort: "low", summary: "auto" } });
  const text = await r.text();
  assert.match(text, /^event: response\.created\ndata: \{"type":"response\.created"/);
  assert.doesNotMatch(text, /\[DONE\]/);
  const all = events(text);
  assert.deepEqual(all.map((e) => e.sequence_number), all.map((_, i) => i));
  const item = "response.output_item";
  const args = "response.function_call_arguments";
  assert.deepEqual(all.map((e) => e.type), [
    "response.created", "response.in_progress",
    `${item}.added`, "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done", `${item}.done`,
    `${item}.added`, "response.content_part.added", "response.output_text.delta", "response.output_text.done", "response.content_part.done", `${item}.done`,
    `${item}.added`, `${args}.delta`, `${args}.delta`,
    `${item}.added`, `${args}.delta`,
    `${args}.done`, `${item}.done`, `${args}.done`, `${item}.done`,
    "response.completed",
  ]);
  const final = all.at(-1).response;
  assert.deepEqual(final.output.map((o: any) => o.type), ["reasoning", "message", "function_call", "function_call"]);
  assert.deepEqual(all.filter((e) => e.type === `${item}.done`).map((e) => e.item), final.output);
  for (const e of all.filter((x) => "item_id" in x)) assert.equal(e.item_id, final.output[e.output_index].id);
  // what was sent as added is still the empty item, not the one that grew since
  assert.equal(all.find((e) => e.item?.type === "function_call").item.arguments, "");
  assert.deepEqual({ ...final.output[2], id: 0 }, { id: 0, type: "function_call", status: "completed", arguments: '{"q":"x"}', call_id: "toolu_1", name: "find" });
  assert.deepEqual(all[0].response.output, []);
  assert.equal(all[0].response.status, "in_progress");
  assert.deepEqual(await (await get(final.id)).json(), final);
});

test("reasoning without a summary asked for stays an empty item", async () => {
  s.engine.script = tool;
  const body = await (await post({ reasoning: { effort: "low" } })).json();
  assert.deepEqual(body.output[0].summary, []);
  assert.doesNotMatch(JSON.stringify(body), /Hm\./);
});

test("an empty answer still has a message; a cut one is incomplete, and so is its last call", async () => {
  s.engine.script = says("");
  assert.equal((await (await post()).json()).output[0].content[0].text, "");
  s.engine.script = says("Hel", { finishReason: "length" });
  const cut = await (await post()).json();
  assert.equal(cut.status, "incomplete");
  assert.deepEqual(cut.incomplete_details, { reason: "max_output_tokens" });
  assert.equal(cut.output[0].status, "incomplete");
  s.engine.script = async (_g, sink) => {
    sink.toolStart(0, 0, "toolu_9", "f");
    sink.toolArgs(0, 0, '{"a":');
    return [answer({ finishReason: "length" })];
  };
  const all = events(await (await post({ stream: true })).text());
  assert.equal(all.at(-1).type, "response.incomplete");
  assert.equal(all.at(-1).response.output[0].status, "incomplete");
  // the next turn does not see the call that nobody can answer
  s.engine.script = says("ok");
  assert.equal((await post({ previous_response_id: all.at(-1).response.id, input: "go on" })).status, 200);
  assert.doesNotMatch(JSON.stringify(messages(3)), /toolu_9/);
  s.engine.script = says("", { finishReason: "content_filter" });
  assert.deepEqual((await (await post()).json()).incomplete_details, { reason: "content_filter" });
});

test("a chain of turns: each prompt is a prefix of the next, by id and replayed alike", async () => {
  const input = [{ role: "user", content: [{ type: "input_text", text: "find x" }, { type: "input_image", image_url: "https://example.com/a.png" }] }];
  const tools = [{ type: "function", name: "find", parameters: { type: "object", properties: { q: { type: "string" } } } }, { type: "function", name: "now", parameters: null }];
  const more = { instructions: "Be brief.", tools };
  s.engine.script = tool;
  const one = await (await post({ ...more, input })).json();
  assert.deepEqual(one.tools[0], { type: "function", description: null, name: "find", parameters: tools[0].parameters, strict: false });
  assert.equal(one.tools[1].parameters, null);
  const results = [{ type: "function_call_output", call_id: "toolu_1", output: "found" }, { type: "function_call_output", call_id: "toolu_2", output: [{ type: "input_text", text: "noon" }] }];
  s.engine.script = says("It is there.");
  const two = await (await post({ ...more, previous_response_id: one.id, input: results })).json();
  const three = await (await post({ ...more, previous_response_id: two.id, input: "thanks" })).json();
  assert.equal(three.previous_response_id, two.id);
  const [m1, m2, m3] = [messages(0), messages(1), messages(2)];
  assert.deepEqual(m2.slice(0, m1.length), m1);
  assert.deepEqual(m3.slice(0, m2.length), m2);
  assert.deepEqual(m3.map((m) => m.role), ["user", "assistant", "user", "assistant", "user"]);
  assert.deepEqual(m2[1].content.map((b: any) => b.type), ["text", "tool_use", "tool_use"]);
  assert.equal(s.engine.seen[2].affinity[1], s.engine.seen[1].remember[0]);
  // the caller that keeps the conversation itself
  await post({ ...more, store: false, input: [...input, ...one.output, ...results, ...two.output, { role: "user", content: "thanks" }] });
  assert.deepEqual(messages(3), m3);
  assert.deepEqual(s.engine.seen[3].spec.body, s.engine.seen[2].spec.body);
  // and the one that names the items
  const refs = [...one.output.map((o: any) => ({ type: "item_reference", id: o.id })), ...results, { id: two.output[0].id }, { role: "user", content: "thanks" }];
  assert.equal((await post({ ...more, input: [...input, ...refs] })).status, 200);
  assert.deepEqual(messages(4), m3);
  const items = await (await get(`${three.id}/input_items?order=asc`)).json();
  assert.deepEqual(items.data.map((i: any) => i.type), ["message", "message", "function_call", "function_call", "function_call_output", "function_call_output", "message", "message"]);
});

test("missing tool results are named as such", async () => {
  s.engine.script = tool;
  const one = await (await post()).json();
  const r = await post({ previous_response_id: one.id, input: "never mind" });
  assert.equal(r.status, 400);
  assert.deepEqual([(await r.json()).error].map((e) => [e.code, e.param]), [["missing_tool_results", "input"]]);
});

test("input items: normalised, paged, both orders", async () => {
  const input = ["a", "b", "c"].map((t) => ({ role: "user", content: t }));
  const { id } = await (await post({ input })).json();
  const page = async (q = "") => (await get(`${id}/input_items${q}`)).json();
  const all = await page();
  assert.deepEqual(all.data.map((i: any) => i.content[0].text), ["c", "b", "a"]);
  assert.deepEqual([all.object, all.has_more, all.first_id, all.last_id], ["list", false, all.data[0].id, all.data[2].id]);
  const first = await page("?limit=2&order=asc");
  assert.deepEqual([first.data.length, first.has_more], [2, true]);
  assert.deepEqual((await page(`?order=asc&after=${first.last_id}`)).data.map((i: any) => i.content[0].text), ["c"]);
  for (const q of ["?limit=0", "?limit=101", "?limit=x", "?order=up", "?after=msg_x"]) assert.equal((await get(`${id}/input_items${q}`)).status, 400, q);
});

test("kept responses belong to their organization and can be deleted; store false keeps none", async () => {
  const acme = { "x-openova-organization": "acme" };
  const { id, output } = await (await post({}, acme)).json();
  assert.equal((await get(id, "GET", acme)).status, 200);
  assert.equal((await get(id)).status, 404);
  assert.equal((await get(id, "DELETE")).status, 404);
  const stolen = await post({ previous_response_id: id });
  assert.equal(stolen.status, 400);
  assert.deepEqual([(await stolen.json()).error].map((e) => [e.code, e.param]), [["previous_response_not_found", "previous_response_id"]]);
  assert.equal((await post({ input: [{ type: "item_reference", id: output[0].id }] })).status, 404);
  const cancel = await get(`${id}/cancel`, "POST", acme);
  assert.equal(cancel.status, 400);
  // the SDKs send a JSON content type without a body
  const gone = await get(id, "DELETE", { ...acme, "content-type": "application/json" });
  assert.deepEqual(await gone.json(), { id, object: "response.deleted", deleted: true });
  assert.equal((await get(id, "GET", acme)).status, 404);
  const not = await (await post({ store: false })).json();
  assert.equal(not.store, false);
  assert.equal((await get(not.id)).status, 404);
  for (const path of ["resp_x", "..%2f..%2fetc%2fpasswd", "resp_x/input_items"]) assert.equal((await get(path)).status, 404, path);
});

test("with a directory the conversation survives a restart", async () => {
  const dir = mkdtempSync(join(tmpdir(), "axon-responses-"));
  const o = { maxBytes: 1e6, ttlMs: 60000, dir };
  let a = await serve({ store: new LruStore(o) });
  try {
    const { id } = await (await a.post("/v1/responses", { model: "sim-default", input: "first" })).json();
    await a.close();
    a = await serve({ store: new LruStore(o) });
    assert.equal((await a.post("/v1/responses", { model: "sim-default", input: "second", previous_response_id: id })).status, 200);
    assert.match(JSON.stringify(a.engine.seen[0].spec.body.messages), /first.*Hello there.*second/);
  } finally {
    await a.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("an error before the first delta has its status; one after it is response.failed, and is kept", async () => {
  s.engine.script = fails(new HttpError(429, "rate_limit_exceeded", "busy", 9));
  const early = await post({ stream: true });
  assert.equal(early.status, 429);
  assert.equal(early.headers.get("retry-after"), "9");
  s.engine.script = failsLate(new HttpError(502, "backend_error", "broke"));
  const all = events(await (await post({ stream: true })).text());
  const last = all.at(-1);
  assert.equal(last.type, "response.failed");
  assert.equal(last.response.status, "failed");
  assert.deepEqual(last.response.error, { code: "server_error", message: "broke" });
  assert.equal(last.response.output[0].content[0].text, "Hel");
  assert.equal((await (await get(last.response.id)).json()).status, "failed");
});

test("the fields reach the provider, and the headers name the others", async () => {
  const schema = { type: "object", properties: { a: { type: "string" } }, required: ["a"], additionalProperties: false };
  const r = await post({
    text: { format: { type: "json_schema", name: "x", schema, strict: true }, verbosity: "low" }, tools: [{ type: "function", name: "f", parameters: schema, strict: true }], tool_choice: { type: "function", name: "f" },
    parallel_tool_calls: false, temperature: 0.2, truncation: "auto", max_tool_calls: 3, include: ["reasoning.encrypted_content"], prompt_cache_retention: "24h",
  });
  assert.equal(r.status, 200, await r.clone().text());
  const { body, cacheTtl } = s.engine.seen[0].spec;
  assert.deepEqual((body.output_config as any).format.schema.required, ["a"]);
  assert.deepEqual(body.tool_choice, { type: "tool", name: "f", disable_parallel_tool_use: true });
  assert.equal(body.temperature, 0.2);
  assert.equal(cacheTtl, "1h");
  assert.deepEqual(r.headers.get("x-openova-ignored")!.split(",").sort(), ["include"]);
  assert.equal(r.headers.get("x-openova-emulated"), "text.verbosity");
  const echoed = await r.json();
  assert.deepEqual(echoed.text.format.schema, schema);
  assert.deepEqual(echoed.tool_choice, { type: "function", name: "f" });
});

test("what is refused, and under the name it has here", async () => {
  const user = (content: unknown) => [{ role: "user", content }];
  const cases: [object, string | null, string?][] = [
    [{ input: undefined }, "input"], [{ input: 5 }, "input"], [{ input: [] }, "input"], [{ input: [5] }, "input[0]"], [{ input: [{}] }, "input[0].type"],
    [{ input: [{ role: "robot", content: "x" }] }, "input[0].role"], [{ input: user(5) }, "input[0].content"], [{ input: user([{ type: "x" }]) }, "input[0].content[0].type"],
    [{ input: user([{ type: "input_text", text: 1 }]) }, "input[0].content[0].text"],
    [{ input: user([{ type: "input_image", file_id: "f" }]) }, "input", "file_not_found"],
    [{ input: user([{ type: "input_image", image_url: "http://x/a.png" }]) }, "input", "unsupported_content"],
    [{ input: user([{ type: "input_audio" }]) }, "input[0].content[0].type", "unsupported_content"],
    [{ input: [{ type: "function_call", name: "f", arguments: "{}" }] }, "input[0].call_id"], [{ input: [{ type: "function_call_output", call_id: "nope", output: "x" }] }, "input"],
    [{ input: [{ type: "computer_call" }] }, "input[0].type", "unsupported_parameter"], [{ input: [{ role: "user", content: "x", id: 5 }] }, "input[0].id"],
    [{ background: "x" }, "background"], [{ background_options: { completion_window: "9h" } }, "background_options.completion_window"], [{ prompt: { id: "p" } }, "prompt", "unsupported_parameter"],
    [{ tools: [{ type: "file_search" }] }, "tools[0].type", "unsupported_parameter"], [{ tools: {} }, "tools"], [{ tools: [{ type: "function", name: "a b" }] }, "tools[0].name"],
    [{ tools: [{ type: "function", name: "f", parameters: 5 }] }, "tools[0].parameters"], [{ tool_choice: { type: "file_search" } }, "tool_choice", "unsupported_parameter"],
    [{ text: { format: { type: "json_schema", name: "x" } } }, "text.format.schema"], [{ text: { format: { type: "yaml" } } }, "text.format.type"], [{ text: 5 }, "text"], [{ text: { verbosity: "loud" } }, "text.verbosity"],
    [{ reasoning: { effort: "extreme" } }, "reasoning.effort"], [{ reasoning: { summary: "x" } }, "reasoning.summary"], [{ max_output_tokens: 0 }, "max_output_tokens"], [{ temperature: 9 }, "temperature"],
    [{ include: ["message.output_text.logprobs"] }, "include", "unsupported_parameter"], [{ include: "x" }, "include"], [{ include: ["x"] }, "include"], [{ top_logprobs: 2 }, "top_logprobs", "unsupported_parameter"],
    [{ input: user([{ type: "input_image", image_url: "https://x/a.png", detail: 5 }]) }, "input[0].content[0].detail"], [{ input: user([{ type: "input_file", file_url: 5 }]) }, "input[0].content[0].file_url"],
    [{ text: { format: { type: "json_schema", name: 5, schema: {} } } }, "text.format.name"], [{ text: { format: { type: "json_schema", name: "x", strict: "yes", schema: {} } } }, "text.format.strict"],
    [{ user: 5 }, "user"], [{ safety_identifier: 5 }, "safety_identifier"], [{ service_tier: 5 }, "service_tier"], [{ stream_options: { include_obfuscation: 1 } }, "stream_options.include_obfuscation"],
    [{ metadata: { a: 1 } }, "metadata"], [{ metadata: [] }, "metadata"], [{ instructions: 5 }, "instructions"], [{ previous_response_id: 5 }, "previous_response_id"], [{ previous_response_id: "x" }, "previous_response_id", "previous_response_not_found"],
    [{ truncation: "x" }, "truncation"], [{ stream: "x" }, "stream"], [{ store: 1 }, "store"], [{ max_tool_calls: 0 }, "max_tool_calls"],
  ];
  for (const [more, param, code = "invalid_request"] of cases) {
    const r = await post(more);
    const { error } = await r.json();
    assert.deepEqual([r.status, error.param, error.code], [400, param, code], `${JSON.stringify(more)}: ${error.message}`);
  }
  assert.equal(s.engine.seen.length, 0);
  assert.equal((await post({ model: "nope" })).status, 404);
  assert.equal((await post({ store: null, stream: null, tools: null, metadata: null, text: null, reasoning: null, include: null, instructions: null, truncation: null })).status, 200);
});

const call = (id: string) => ({ type: "function_call", call_id: id, name: "f", arguments: "{}" });
const output = (id: string) => ({ type: "function_call_output", call_id: id, output: `out ${id}` });
const said = (role: string, content: string) => ({ role, content });

test("outputs are linked by call_id: what stands between a call and its output comes after it", async () => {
  const shape = async (input: object[]) => {
    s.engine.seen = [];
    const r = await post({ input });
    assert.equal(r.status, 200, await r.text());
    return messages().map((m) => [m.role, ...m.content.map((b: any) => b.text ?? b.id ?? `>${b.tool_use_id}`)]);
  };
  const go = said("user", "go");
  assert.deepEqual(await shape([go, call("a"), said("user", "wait"), output("a")]), [["user", "go"], ["assistant", "a"], ["user", ">a", "wait"]]);
  assert.match(JSON.stringify(await shape([go, call("a"), said("developer", "note"), output("a")])), /">a","<[^>]+>\\nnote/);
  assert.deepEqual(await shape([go, call("a"), call("b"), output("a"), said("user", "wait"), output("b")]), [["user", "go"], ["assistant", "a", "b"], ["user", ">a", ">b", "wait"]]);
  assert.deepEqual(await shape([go, call("a"), call("b"), output("a"), call("c"), output("b"), output("c")]), [["user", "go"], ["assistant", "a", "b"], ["user", ">a", ">b"], ["assistant", "c"], ["user", ">c"]]);
  // an id used again belongs to the nearest call before it
  assert.equal((await shape([go, call("a"), output("a"), call("a"), output("a")])).length, 5);
  for (const [input, code, message] of [
    [[go, call("a"), said("user", "x")], "missing_tool_results", /^No tool output found for function call a\.$/],
    [[go, output("a"), call("a")], "invalid_request", /^No tool call found for function call output with call_id a\.$/],
    [[go, call("a"), output("a"), output("a")], "invalid_request", /^No tool call found/],
  ] as const) {
    const r = await post({ input });
    const { error } = await r.json();
    assert.deepEqual([r.status, error.code, error.param], [400, code, "input"]);
    assert.match(error.message, message);
  }
});

test("a long input takes linear time", async () => {
  // the time of the processor, not of the clock: the machine may be busy with other work
  const start = process.cpuUsage();
  const answers = Array.from({ length: 40000 }, () => said("assistant", "a"));
  const calls = Array.from({ length: 40000 }, (_, i) => call(`c${i}`));
  assert.equal((await post({ store: false, input: [...answers, said("user", "go")] })).status, 200);
  assert.equal((await post({ store: false, input: calls })).status, 400);
  const { user, system } = process.cpuUsage(start);
  // copying the list per item took 8 s for each
  assert.ok(user + system < 8e6, `${(user + system) / 1000} ms`);
});

test("item references: the bytes and the number are bounded, and each response is read once", async () => {
  const store = new LruStore({ maxBytes: 64e6, ttlMs: 60000 });
  let reads = 0;
  const get = store.get.bind(store);
  store.get = (...a) => (reads++, get(...a));
  const t = await serve({ store });
  try {
    const ask = async (input: unknown, more = {}) => {
      const r = await t.post("/v1/responses", { model: "sim-default", input, ...more });
      return [r.status, await r.json()] as const;
    };
    const itemsOf = async (id: string) => (await (await fetch(`${t.url}/v1/responses/${id}/input_items?limit=100`)).json()).data.map((i: any) => i.id);
    const refs = (id: string, n: number) => Array(n).fill({ type: "item_reference", id });
    const [big] = await itemsOf((await ask("x".repeat(2e6)))[1].id);
    const many: string[] = await itemsOf((await ask(Array(100).fill({ role: "user", content: "hi" })))[1].id);
    reads = 0;
    const [status, body] = await ask(refs(big, 2000));
    assert.deepEqual([status, body.error?.code, body.error?.param, reads], [400, "context_length_exceeded", "input", 1]);
    assert.equal((await ask(many.map((id) => ({ type: "item_reference", id }))))[0], 200);
    assert.equal(reads, 2);
    assert.match((await ask(refs(many[0], MAX_REFERENCES + 1)))[1].error?.message, /at most 4096 item references/);
    assert.match((await ask(refs(many[0], 2)))[1].error?.message, /^Duplicate item/);
  } finally {
    await t.close();
  }
});

test("a kept conversation counts to the bytes held at once", async () => {
  const t = await serve({ maxBufferBytes: 600_000 });
  try {
    let previous_response_id: string | undefined;
    const ask = async () => (await t.post("/v1/responses", { model: "sim-default", input: "x".repeat(100_000), previous_response_id })).json();
    for (let turn = 1; turn <= 5; turn++) {
      const r = await ask();
      assert.equal(r.status, "completed", `turn ${turn}`);
      previous_response_id = r.id;
    }
    // with this one it would be six times the text, and what the objects take
    assert.equal((await ask()).error.code, "request_too_large");
  } finally {
    await t.close();
  }
});

test("a tool that does not name strict is strict when its schema allows it", async () => {
  const closed = { type: "object", properties: { q: { type: "string" }, at: { type: "object", properties: { x: { type: "number" } }, required: ["x"] } }, required: ["q", "at"] };
  const f = (name: string, parameters: object, more = {}) => ({ type: "function", name, parameters, ...more });
  const strict = async (tools: object[]) => {
    s.engine.seen = [];
    const r = await post({ tools });
    const body = await r.json();
    assert.equal(r.status, 200, JSON.stringify(body));
    assert.deepEqual(body.tools.map((t: any) => t.strict), s.engine.seen[0].spec.body.tools!.map((t) => t.strict ?? false));
    return body.tools.map((t: any) => t.strict);
  };
  assert.deepEqual(await strict([
    f("a", closed), f("b", closed, { strict: null }), f("c", closed, { strict: false }), f("d", { ...closed, required: ["q"] }), f("e", { type: "object", properties: { m: { type: "object" } }, required: ["m"] }),
    f("g", { type: "object", properties: { m: {} }, required: ["m"] }), f("h", { ...closed, additionalProperties: true }),
    f("i", { type: "object", properties: { n: { $ref: "#/$defs/n" } }, required: ["n"], $defs: { n: { type: "object", properties: { v: { type: "string" } } } } }),
    f("j", { type: "object", properties: { n: { $ref: "#/$defs/n" } }, required: ["n"], $defs: { n: { type: "object", properties: { next: { $ref: "#/$defs/n" } }, required: ["next"] } } }),
  ]), [true, true, false, false, false, false, false, false, false]);
  // past the provider's limits only the tools that asked are strict
  const many = Array.from({ length: 20 }, (_, i) => f(`t${i}`, closed));
  assert.deepEqual(new Set(await strict([...many, f("x", closed, { strict: true })])), new Set([false, true]));
  const unions = { type: "object", properties: Object.fromEntries(Array.from({ length: 17 }, (_, i) => [`p${i}`, { type: ["string", "null"] }])), required: Array.from({ length: 17 }, (_, i) => `p${i}`) };
  assert.deepEqual(await strict([f("u", unions)]), [false]);
});

test("fields without effect are named, under the name they have here", async () => {
  const r = await post({
    service_tier: "scale", moderation: { model: "x" }, prompt_cache_options: { mode: "explicit" }, logit_bias: { 5: 1 }, stream_options: { include_obfuscation: true },
    reasoning: { effort: "low", summary: "detailed" }, temperature: 0.5, text: { format: { type: "json_schema", name: "x", schema: { type: "object", additionalProperties: { type: "string" } } } },
  });
  assert.equal(r.status, 200);
  assert.deepEqual(r.headers.get("x-openova-ignored")!.split(",").sort(), ["logit_bias", "moderation", "prompt_cache_options", "service_tier", "stream_options.include_obfuscation", "temperature"]);
  assert.deepEqual(r.headers.get("x-openova-emulated")!.split(",").sort(), ["reasoning.summary", "text.format"]);
});

test("service_tier and priority reach the queue, and the tier comes back", async () => {
  for (const [path, service_tier, told] of [["", "priority", "priority"], ["", "fast", "priority"], ["", "flex", "flex"], ["/compact", "flex", "flex"], ["/compact", undefined, "default"], ["/input_tokens", "flex", undefined]] as const) {
    const r = await s.post(`/v1/responses${path}`, { model: "sim-default", input: "hi", service_tier, priority: -3 });
    assert.deepEqual([r.status, ((await r.json()) as any).service_tier, r.headers.get("x-openova-ignored")], [200, told, null]);
    const seen = s.engine.seen.at(-1)!;
    assert.deepEqual([seen.tier ?? "default", seen.priority], [told ?? "flex", -3]);
  }
});

test("a response that cannot be kept ends its stream with an error", async () => {
  const store = new LruStore({ maxBytes: 1e6, ttlMs: 1e9 });
  store.put = async () => assert.fail("the disk is full");
  const own = await serve({ store });
  try {
    const all = events(await (await own.post("/v1/responses", { model: "sim-default", input: "hi", stream: true })).text());
    assert.deepEqual([all.at(-1).type, all.at(-1).response.error.code], ["response.failed", "server_error"]);
    assert.equal((await own.post("/v1/responses", { model: "sim-default", input: "hi" })).status, 500);
  } finally {
    await own.close();
  }
});

test("a chain counts by its items: large instructions in every turn do not end it", async () => {
  const instructions = "Follow the rules. ".repeat(60_000);
  let previous_response_id: string | undefined;
  for (let i = 0; i < 40; i++) {
    const r = await post({ instructions, input: `turn ${i}`, previous_response_id });
    assert.equal(r.status, 200, `turn ${i}`);
    previous_response_id = (await r.json()).id;
  }
  assert.equal(messages(39).length, 79);
});

test("the input items of a response whose predecessor was deleted are still listed", async () => {
  const first = await (await post({ input: "one" })).json();
  const second = await (await post({ input: "two", previous_response_id: first.id })).json();
  const listed = async () => (await (await get(`${second.id}/input_items?order=asc`)).json()).data.map((i: any) => i.content[0].text);
  assert.deepEqual(await listed(), ["one", "Hello there", "two"]);
  await get(first.id, "DELETE");
  assert.deepEqual(await listed(), ["two"]);
  assert.equal((await post({ previous_response_id: second.id })).status, 400);
});

test("an item that is there already is refused by its id", async () => {
  const first = await (await post({ input: [{ role: "user", content: "one", id: "mine" }] })).json();
  for (const [more, id] of [
    [{ previous_response_id: first.id, input: [...first.output, { role: "user", content: "two" }] }, first.output[0].id],
    [{ previous_response_id: first.id, input: [{ role: "user", content: "two", id: "mine" }] }, "mine"],
    [{ input: [{ role: "user", content: "a", id: "x" }, { role: "user", content: "b", id: "x" }] }, "x"],
  ] as const) {
    const r = await post(more);
    const { error } = await r.json();
    assert.deepEqual([r.status, error.param, error.message], [400, "input", `Duplicate item found with id ${id}. Remove duplicate items from your input and try again.`]);
  }
});

test("a type that is no string is a 400, wherever it stands", async () => {
  for (const type of [{ toString: 1 }, [["web_search"]], 5, null]) {
    for (const more of [
      { input: [{ type, role: "user" }] }, { input: [{ role: "user", content: [{ type, text: "a" }] }] }, { tools: [{ type, name: "f" }] },
      { tools: [{ type: "web_search" }], tool_choice: { type } }, { tools: [{ type: "web_search" }], tool_choice: { type: "allowed_tools", mode: "auto", tools: [{ type }] } },
    ]) {
      const r = await post(more);
      // null is as good as none for an item with a role
      if (type === null && "input" in more) continue;
      assert.equal(r.status, 400, JSON.stringify(more));
    }
    if (type !== null) assert.equal((await s.post("/v1/conversations", { items: [{ type, role: "user", content: "a" }] })).status, 400);
  }
});
