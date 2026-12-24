import assert from "node:assert/strict";
import { connect } from "node:net";
import { after, before, beforeEach, test } from "node:test";
import { answer, events, failsLate, HttpError, says, serve, type Server, tool, waitsForAbort } from "./fake-engine.js";

let s: Server;
before(async () => void (s = await serve()));
after(() => s.close());
beforeEach(() => {
  s.engine.script = says("Hello there");
  s.engine.seen = [];
});

const req = { model: "sim-default", messages: [{ role: "user", content: "hi" }] };
const chat = (more: object = {}, headers = {}) => s.post("/v1/chat/completions", { ...req, ...more }, headers);
const usage = {
  prompt_tokens: 95, completion_tokens: 7, total_tokens: 102,
  prompt_tokens_details: { cached_tokens: 80, cache_write_tokens: 5, audio_tokens: 0 },
  completion_tokens_details: { reasoning_tokens: 2, audio_tokens: 0, accepted_prediction_tokens: 0, rejected_prediction_tokens: 0 },
};

test("a whole answer is the full chat.completion object", async () => {
  s.engine.script = says("Hello there", { stopReason: "END" });
  const r = await chat({}, { "x-openova-organization": "acme" });
  const { id, created, system_fingerprint, ...rest } = await r.json();
  assert.match(id, /^chatcmpl-/);
  assert.ok(Math.abs(created - Date.now() / 1000) < 5);
  assert.match(system_fingerprint, /^fp_[0-9a-f]{10}$/);
  assert.deepEqual(rest, {
    object: "chat.completion", model: "sim-default", service_tier: "default",
    choices: [{ index: 0, message: { role: "assistant", content: "Hello there", refusal: null, annotations: [] }, logprobs: null, finish_reason: "stop", stop_reason: "END" }],
    usage,
  });
  assert.equal((await (await chat()).json()).system_fingerprint, system_fingerprint);
});

test("tool calls and reasoning, whole", async () => {
  s.engine.script = tool;
  const m = (await (await chat()).json()).choices[0];
  assert.equal(m.finish_reason, "tool_calls");
  assert.equal(m.message.content, "Let me look.");
  assert.equal(m.message.reasoning_content, "Hm. ");
  assert.equal(m.message.reasoning, "Hm. ");
  assert.deepEqual(m.message.tool_calls[0], { id: "toolu_1", type: "function", function: { name: "find", arguments: '{"q":"x"}' } });
  s.engine.script = says("", { finishReason: "tool_calls", toolCalls: [{ id: "toolu_1", name: "f", arguments: "{}" }] });
  assert.equal((await (await chat()).json()).choices[0].message.content, null);
  s.engine.script = says("");
  assert.equal((await (await chat()).json()).choices[0].message.content, "");
});

test("the chunk stream: role, deltas, finish, usage, [DONE]", async () => {
  s.engine.script = tool;
  const r = await chat({ stream: true, stream_options: { include_usage: true } }, { "x-request-id": "abc-123" });
  assert.equal(r.status, 200);
  assert.match(r.headers.get("content-type")!, /^text\/event-stream/);
  assert.equal(r.headers.get("x-request-id"), "abc-123");
  assert.match(r.headers.get("openai-processing-ms")!, /^\d+$/);
  const all = events(await r.text());
  assert.equal(all.pop(), "[DONE]");
  const last = all.pop();
  assert.deepEqual(last.choices, []);
  assert.deepEqual(last.usage, usage);
  for (const c of all) {
    assert.equal(c.usage, null);
    assert.equal(c.object, "chat.completion.chunk");
    assert.equal(c.id, last.id);
  }
  assert.deepEqual(all.map((c) => c.choices[0].delta), [
    { role: "assistant", content: "", refusal: null },
    { reasoning_content: "Hm. ", reasoning: "Hm. " },
    { content: "Let me look." },
    { tool_calls: [{ index: 0, id: "toolu_1", type: "function", function: { name: "find", arguments: "" } }] },
    { tool_calls: [{ index: 0, function: { arguments: '{"q":' } }] },
    { tool_calls: [{ index: 0, function: { arguments: '"x"}' } }] },
    { tool_calls: [{ index: 1, id: "toolu_2", type: "function", function: { name: "now", arguments: "" } }] },
    { tool_calls: [{ index: 1, function: { arguments: "{}" } }] },
    {},
  ]);
  assert.equal(all.at(-1).choices[0].finish_reason, "tool_calls");
});

test("without include_usage no chunk names usage; continuous stats put it on the finish chunk", async () => {
  const plain = events(await (await chat({ stream: true })).text());
  assert.ok(plain.every((c) => c === "[DONE]" || !("usage" in c)));
  assert.deepEqual(plain.at(-2).choices[0], { index: 0, delta: {}, logprobs: null, finish_reason: "stop", stop_reason: null });
  const more = events(await (await chat({ stream: true, stream_options: { include_usage: true, continuous_usage_stats: true } })).text());
  assert.equal(more.at(-3).usage.completion_tokens, 7);
});

test("n answers: their own index, the prompt counted once", async () => {
  const whole = await (await chat({ n: 3 })).json();
  assert.deepEqual(whole.choices.map((c: any) => c.index), [0, 1, 2]);
  assert.equal(whole.usage.prompt_tokens, 95);
  assert.equal(whole.usage.completion_tokens, 21);
  const all = events(await (await chat({ n: 2, stream: true })).text()).slice(0, -1);
  for (const i of [0, 1]) {
    const mine = all.map((c) => c.choices[0]).filter((c) => c.index === i);
    assert.equal(mine[0].delta.role, "assistant");
    assert.equal(mine.map((c) => c.delta.content ?? "").join(""), "Hello there");
    assert.equal(mine.at(-1).finish_reason, "stop");
  }
});

test("an answer the engine gives only at the end is streamed all the same", async () => {
  s.engine.script = async () => [answer({ text: "held", finishReason: "tool_calls", toolCalls: [{ id: "t", name: "f", arguments: "{}" }] })];
  const d = events(await (await chat({ stream: true })).text()).slice(0, -1).map((c) => c.choices[0].delta);
  assert.equal(d[1].content, "held");
  assert.equal(d[2].tool_calls[0].id, "t");
  assert.equal(d[3].tool_calls[0].function.arguments, "{}");
});

test("the headers name what is emulated or ignored, also what the engine learned before the first delta", async () => {
  s.engine.script = async (g, sink, signal, n) => {
    g.ignored.push("top_k");
    return says("x")(g, sink, signal, n);
  };
  const more = { response_format: { type: "json_object" }, seed: 1 };
  for (const stream of [false, true]) {
    const r = await chat({ ...more, stream });
    assert.equal(r.headers.get("x-openova-emulated"), "response_format");
    assert.equal(r.headers.get("x-openova-ignored"), "seed,top_k");
    await r.text();
  }
});

test("an error before the first delta has its status; one after it is the last event, with no [DONE]", async () => {
  s.engine.script = async () => {
    throw new HttpError(503, "simulation_credential_invalid", "no login");
  };
  const r = await chat({ stream: true });
  assert.equal(r.status, 503);
  assert.equal((await r.json()).error.code, "simulation_credential_invalid");
  s.engine.script = failsLate(new HttpError(502, "backend_error", "broke"));
  const all = events(await (await chat({ stream: true })).text());
  assert.deepEqual(all.at(-1), { error: { message: "broke", type: "server_error", param: null, code: "backend_error" } });
  assert.ok(!all.includes("[DONE]"));
  s.engine.script = failsLate(new Error("secret"));
  assert.doesNotMatch(await (await chat({ stream: true })).text(), /secret/);
});

test("a caller that leaves aborts the engine, before and within the stream", async () => {
  for (const stream of [false, true]) {
    let aborted!: () => void;
    const done = new Promise<void>((r) => (aborted = r));
    s.engine.script = (g, sink, signal, n) => {
      signal.addEventListener("abort", aborted, { once: true });
      if (stream) sink.text(0, "x");
      return waitsForAbort(g, sink, signal, n);
    };
    const c = new AbortController();
    const going = fetch(`${s.url}/v1/chat/completions`, { method: "POST", signal: c.signal, headers: { "content-type": "application/json" }, body: JSON.stringify({ ...req, stream }) }).then((r) => r.text());
    setTimeout(() => c.abort(), 30);
    await assert.rejects(going);
    await done;
  }
});

test("a caller that does not read is cut off instead of filling the memory", async () => {
  const cut = new Promise<number>((resolve) => {
    s.engine.script = async (_g, sink, signal) => {
      const delta = "x".repeat(1024 * 1024);
      let sent = 0;
      while (!signal.aborted && sent < 200) {
        sink.text(0, delta);
        sent++;
        await new Promise((r) => setImmediate(r));
      }
      resolve(sent);
      return [answer()];
    };
  });
  const body = JSON.stringify({ ...req, stream: true });
  const socket = connect(Number(new URL(s.url).port), "127.0.0.1");
  socket.on("error", () => undefined);
  socket.pause();
  socket.write(`POST /v1/chat/completions HTTP/1.1\r\nhost: x\r\ncontent-type: application/json\r\ncontent-length: ${body.length}\r\n\r\n${body}`);
  assert.ok((await cut) < 100);
  socket.destroy();
});

test("bad stream fields are 400 with their param", async () => {
  for (const [more, param] of [
    [{ stream: "yes" }, "stream"],
    [{ stream_options: { include_usage: true } }, "stream_options"],
    [{ stream: true, stream_options: [] }, "stream_options"],
    [{ stream: true, stream_options: { include_usage: 1 } }, "stream_options.include_usage"],
    [{ messages: "x" }, "messages"],
  ] as const) {
    const r = await chat(more);
    assert.equal(r.status, 400);
    assert.equal((await r.json()).error.param, param);
  }
  assert.equal((await chat({ stream: null, stream_options: null })).status, 200);
  assert.equal((await chat({ model: "nope" })).status, 404);
  assert.equal((await chat({ model: "__proto__" })).status, 404);
});

test("service_tier and priority reach the queue, and the tier comes back", async () => {
  const ask = (more: object) => s.post("/v1/chat/completions", { model: "sim-default", messages: [{ role: "user", content: "hi" }], ...more });
  for (const [service_tier, told] of [["priority", "priority"], ["fast", "priority"], ["flex", "flex"], ["default", "default"], ["auto", "default"], [null, "default"]]) {
    const r = await ask({ service_tier, priority: 7 });
    assert.deepEqual([r.status, (await r.json()).service_tier, r.headers.get("x-openova-ignored")], [200, told, null]);
    const seen = s.engine.seen.at(-1)!;
    assert.deepEqual([seen.tier ?? "default", seen.priority], [told, 7]);
  }
  // whom it is for: the gateway names the organization and the key
  await s.post("/v1/chat/completions", { model: "sim-default", messages: [{ role: "user", content: "hi" }] }, { "x-openova-organization": "acme", "x-openova-principal": "talks", "x-openova-principal-kind": "agent" });
  assert.deepEqual([s.engine.seen.at(-1)!.organization, s.engine.seen.at(-1)!.principal], ["acme", "agent/talks"]);
  const chunks = await (await ask({ service_tier: "flex", stream: true })).text();
  assert.ok(chunks.includes('"service_tier":"flex"') && !chunks.includes('"service_tier":"default"'));
  for (const priority of [1.5, "high"]) {
    const r = await ask({ priority });
    assert.deepEqual([r.status, (await r.json()).error.param], [400, "priority"]);
  }
});

test("known fields without effect are named, and the ones no chat rule looks at are checked", async () => {
  const ask = (more: object) => s.post("/v1/chat/completions", { model: "sim-default", messages: [{ role: "user", content: "hi" }], ...more });
  const r = await ask({ moderation: { model: "x" }, prompt_cache_options: { mode: "explicit" }, service_tier: "scale", metadata: { a: "b" }, user: null });
  assert.equal(r.status, 200);
  assert.deepEqual(r.headers.get("x-openova-ignored")!.split(",").sort(), ["moderation", "prompt_cache_options", "service_tier"]);
  for (const [more, param] of [
    [{ user: 5 }, "user"], [{ safety_identifier: {} }, "safety_identifier"], [{ service_tier: 1 }, "service_tier"], [{ metadata: { a: 1 } }, "metadata"],
    [{ stream: true, stream_options: { include_obfuscation: "no" } }, "stream_options.include_obfuscation"],
  ] as const) {
    const refused = await ask(more);
    assert.deepEqual([refused.status, (await refused.json()).error.param], [400, param]);
  }
});

test("the sources of a web search are annotations, whole and streamed", async () => {
  s.engine.script = says("Muscat", { citations: [{ start: 0, end: 6, url: "https://a.example", title: "A" }] });
  const annotations = [{ type: "url_citation", url_citation: { start_index: 0, end_index: 6, title: "A", url: "https://a.example" } }];
  const whole = (await (await chat({ web_search_options: {} })).json()) as { choices: { message: { annotations: unknown } }[] };
  assert.deepEqual(whole.choices[0]!.message.annotations, annotations);
  const text = await (await chat({ web_search_options: {}, stream: true })).text();
  assert.ok(text.includes(JSON.stringify({ annotations })), text);
});
